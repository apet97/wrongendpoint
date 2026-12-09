package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

const migrationLockKey int64 = 0x57456e64706f696e
const lastBaselineMigration = 19
const earliestFencedBaselineMigration = 14

func Connect(ctx context.Context, url string, maxConns int) (*pgxpool.Pool, error) {
	return connect(ctx, url, maxConns, false, nil, nil, nil)
}

func ConnectRuntime(ctx context.Context, url string, maxConns int, fence *RuntimeFence, local *ContinuityLatch, key []byte) (*pgxpool.Pool, error) {
	return connect(ctx, url, maxConns, true, fence, local, key)
}

func connect(ctx context.Context, url string, maxConns int, runtime bool, fence *RuntimeFence, local *ContinuityLatch, key []byte) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if maxConns < 1 || maxConns > 1<<31-1 {
		return nil, fmt.Errorf("invalid pool size %d", maxConns)
	}
	cfg.MaxConns = int32(maxConns)
	cfg.MinConns = 1
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.MaxConnLifetime = time.Hour
	cfg.HealthCheckPeriod = 30 * time.Second
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	if cfg.ConnConfig.RuntimeParams["application_name"] == "" {
		cfg.ConnConfig.RuntimeParams["application_name"] = "wrongendpoint"
	}
	if runtime && len(key) == 32 {
		generation := ""
		if fence != nil {
			generation = fence.primary.Generation
		}
		cfg.ConnConfig.RuntimeParams["wrongendpoint.serving_proof"] = servingProof(key, generation)
	}
	if _, ok := cfg.ConnConfig.RuntimeParams["statement_timeout"]; !ok {
		cfg.ConnConfig.RuntimeParams["statement_timeout"] = "30000"
	}
	if _, ok := cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"]; !ok {
		cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "60000"
	}
	if fence != nil {
		if len(cfg.ConnConfig.Fallbacks) != 0 ||
			(cfg.ConnConfig.TLSConfig == nil && !fence.peer.Addr().IsLoopback()) ||
			(cfg.ConnConfig.TLSConfig != nil && cfg.ConnConfig.TLSConfig.InsecureSkipVerify) {
			return nil, ErrCutoverClosed
		}
		cfg.ConnConfig.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
			if err := fence.Check(); err != nil {
				return nil, err
			}
			if net.JoinHostPort(host, fmt.Sprint(cfg.ConnConfig.Port)) != fence.peer.String() {
				return nil, ErrCutoverClosed
			}
			return []string{host}, nil
		}
		cfg.ConnConfig.DialFunc = fence.Dial
		cfg.AfterConnect = fence.VerifyConnection
		cfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
			err := fence.VerifyContinuity(ctx, conn)
			return err == nil, err
		}
	} else if runtime {
		if err := pinConnectionContinuity(cfg, local); err != nil {
			return nil, err
		}
		if local != nil {
			dial := cfg.ConnConfig.DialFunc
			cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
				if err := local.Check(); err != nil {
					return nil, err
				}
				conn, err := dial(ctx, network, address)
				if err != nil {
					return nil, err
				}
				return netutil.GuardConnection(conn, local.Check), nil
			}
			cfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
				err := local.Verify(ctx, conn)
				return err == nil, err
			}
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// An ordinary installation can reconnect to its existing primary process.
// Multiple hosts and postmaster changes need a new operator-directed startup.
func pinConnectionContinuity(cfg *pgxpool.Config, local *ContinuityLatch) error {
	for _, candidate := range cfg.ConnConfig.Fallbacks {
		if candidate.Host != cfg.ConnConfig.Host || candidate.Port != cfg.ConnConfig.Port {
			return ErrCutoverClosed
		}
	}
	var mu sync.Mutex
	var peer string
	var started time.Time
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		allowed := peer == "" || peer == address
		mu.Unlock()
		if !allowed {
			return nil, ErrCutoverClosed
		}
		return dial(ctx, network, address)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		var timeOnServer time.Time
		var standby bool
		if err := conn.QueryRow(ctx, `SELECT pg_postmaster_start_time(),pg_is_in_recovery()`).Scan(&timeOnServer, &standby); err != nil {
			return err
		}
		if standby {
			return local.stop()
		}
		remote := conn.PgConn().Conn().RemoteAddr().String()
		mu.Lock()
		if peer == "" {
			peer, started = remote, timeOnServer
		}
		matches := peer == remote && started.Equal(timeOnServer)
		mu.Unlock()
		if !matches {
			return local.stop()
		}
		return nil
	}
	return nil
}

// ConnectDedicated keeps a long-lived LISTEN or advisory-lock connection
// outside the pool while inheriting its dial and primary continuity checks.
func ConnectDedicated(ctx context.Context, pool *pgxpool.Pool) (*pgx.Conn, error) {
	cfg := pool.Config()
	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig)
	if err != nil {
		return nil, err
	}
	if cfg.AfterConnect != nil {
		if err := cfg.AfterConnect(ctx, conn); err != nil {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, err
		}
	}
	if cfg.PrepareConn != nil {
		ok, err := cfg.PrepareConn(ctx, conn)
		if err != nil || !ok {
			_ = conn.Close(context.WithoutCancel(ctx))
			if err == nil {
				err = ErrCutoverClosed
			}
			return nil, err
		}
	}
	return conn, nil
}

type Migration struct {
	Version int
	Name    string
	SQL     string
}

func Migrations() ([]Migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		var version int
		if _, err := fmt.Sscanf(name, "%04d_", &version); err != nil {
			return nil, fmt.Errorf("migration %q: name must start with a 4-digit version", name)
		}
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, err
		}
		out = append(out, Migration{Version: version, Name: strings.TrimSuffix(name, ".sql"), SQL: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	for i, m := range out {
		if m.Version != i+1 {
			return nil, fmt.Errorf("migration versions must be contiguous: found %d at position %d", m.Version, i+1)
		}
	}
	return out, nil
}

func Migrate(ctx context.Context, pool *pgxpool.Pool, key []byte) (applied []string, err error) {
	migrations, err := Migrations()
	if err != nil {
		return nil, err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SET statement_timeout = 0"); err != nil {
		return nil, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), "RESET statement_timeout") //nolint:errcheck
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockKey); err != nil {
		return nil, fmt.Errorf("acquire migration lock: %w", err)
	}
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrationLockKey) //nolint:errcheck

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version integer PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	var current int
	if err := conn.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM schema_migrations").Scan(&current); err != nil {
		return nil, err
	}
	if current > len(migrations) {
		return nil, fmt.Errorf("database schema version %d is newer than this binary (%d); upgrade the binary", current, len(migrations))
	}
	// Both the initial witness and the authenticated write exemption change
	// the serving boundary. Only ApplyCutover may advance an existing schema across them.
	if current > 0 && current < signedContinuityMigration {
		return nil, ErrCutoverClosed
	}
	if current > 0 && current < len(migrations) {
		if _, err := ExecutionAccess(ctx, conn, ""); err != nil {
			return nil, err
		}
	}
	// Fresh provisioning is all-or-nothing. A failed install can safely
	// retry without mistaking an intermediate schema for a live upgrade.
	if current < len(migrations) {
		if current == 0 && len(key) != 32 {
			return nil, fmt.Errorf("fresh migration requires the installation key")
		}
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			for _, m := range migrations[current:] {
				if _, err := tx.Exec(ctx, m.SQL); err != nil {
					return fmt.Errorf("migration %s: %w", m.Name, err)
				}
				if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations(version,name) VALUES($1,$2)", m.Version, m.Name); err != nil {
					return err
				}
				applied = append(applied, m.Name)
			}
			if current == 0 {
				_, err := tx.Exec(ctx, `UPDATE execution_cutover SET bootstrap_generation=gen_random_uuid(),
					bootstrap_write_role=session_user,serving_write_verifier=$1`, servingWriteVerifier(key, ""))
				return err
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return applied, nil
}

func SchemaVersion(ctx context.Context, pool *pgxpool.Pool) (current, expected int, err error) {
	migrations, err := Migrations()
	if err != nil {
		return 0, 0, err
	}
	err = pool.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM schema_migrations").Scan(&current)
	return current, len(migrations), err
}

func InTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
