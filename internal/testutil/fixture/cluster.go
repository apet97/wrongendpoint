package fixture

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var errSharedCluster = errors.New("fixture container must serve a dedicated database cluster")

// The catalog of the fixture database cannot describe relations in another
// database. Inspect every connectable maintenance database on the verified peer.
func DedicatedCluster(ctx context.Context, raw string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := Open(ctx, raw, false)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	rows, err := c.Query(ctx, `SELECT datname, datistemplate, datallowconn, oid=4 FROM pg_catalog.pg_database
        WHERE datname <> current_database() ORDER BY datname`)
	if err != nil {
		return errSharedCluster
	}
	var maintenance []string
	for rows.Next() {
		var name string
		var template, connects, originalTemplate0 bool
		if err := rows.Scan(&name, &template, &connects, &originalTemplate0); err != nil {
			rows.Close()
			return errSharedCluster
		}
		switch {
		case name == "template0" && originalTemplate0 && template && !connects:
		case name == "postgres" && !template && connects, name == "template1" && template && connects:
			maintenance = append(maintenance, name)
		default:
			rows.Close()
			return errSharedCluster
		}
	}
	if rows.Err() != nil {
		return errSharedCluster
	}
	inspectorPIDs := make([]int32, 0, len(maintenance))
	for _, name := range maintenance {
		cfg := c.Config()
		cfg.Database = name
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
		cfg.RuntimeParams["search_path"] = "pg_catalog"
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			return errSharedCluster
		}
		defer conn.Close(ctx)
		inspectorPIDs = append(inspectorPIDs, int32(conn.PgConn().PID()))
		if err := checkMaintenance(ctx, conn, name); err != nil {
			return err
		}
	}
	// Keep the inspection connections open so their PIDs cannot be reused.
	var idle bool
	if err := c.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM pg_catalog.pg_stat_activity
        WHERE datname IS NOT NULL AND datname <> current_database() AND pid <> ALL($1::int[]))`, inspectorPIDs).Scan(&idle); err != nil || !idle {
		return errSharedCluster
	}
	return nil
}

func checkMaintenance(ctx context.Context, conn *pgx.Conn, name string) error {
	// PostgreSQL reserves OIDs below FirstNormalObjectId (16384) for stock objects.
	var empty bool
	err := conn.QueryRow(ctx, `SELECT current_database()=$1
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid())
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_namespace WHERE nspname NOT IN ('pg_catalog','pg_toast','information_schema','public'))
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend WHERE refclassid='pg_catalog.pg_namespace'::regclass AND refobjid='public'::regnamespace)
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_class WHERE oid>=16384)
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend WHERE objid>=16384)
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_prepared_xacts WHERE database=current_database())
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_extension WHERE extname <> 'plpgsql')
        AND NOT EXISTS (SELECT FROM pg_catalog.pg_largeobject_metadata)`, name).Scan(&empty)
	if err != nil || !empty {
		return errSharedCluster
	}
	return nil
}
