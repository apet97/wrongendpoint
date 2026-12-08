package integration

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/jackc/pgx/v5"
)

func TestQuiescedMigrationRequiresRevokedBaselineAndIndependentFence(t *testing.T) {
	ctx := t.Context()
	dbURL := testutil.NewDatabase(t)
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := strings.Split(u.Query().Get("search_path"), ",")[0]
	migrator, baseline, runtime := "we_migrator_"+ids.Token(8), "we_baseline_"+ids.Token(8), "we_runtime_"+ids.Token(8)
	password := ids.Token(24)
	quoted := func(s string) string { return pgx.Identifier{s}.Sanitize() }
	admin := cutoverFixtureConn(t, ctx, dbURL)
	defer admin.Close(context.Background())
	for _, role := range []string{migrator, baseline, runtime} {
		_, err = admin.Exec(ctx, "CREATE ROLE "+quoted(role)+" LOGIN PASSWORD '"+password+"'")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c := cutoverFixtureConn(t, ctx, dbURL)
			defer c.Close(ctx)
			if _, err := c.Exec(ctx, "REASSIGN OWNED BY "+quoted(role)+" TO CURRENT_USER; DROP OWNED BY "+quoted(role)); err != nil {
				t.Error(err)
			}
			if _, err := c.Exec(ctx, "DROP ROLE "+quoted(role)); err != nil {
				t.Error(err)
			}
		})
	}
	// The fixture administrator owns the role allocation. Only the dedicated
	// migrator owns the product schema and fence tables.
	if _, err := admin.Exec(ctx, "ALTER SCHEMA "+quoted(schema)+" OWNER TO "+quoted(migrator)+"; GRANT USAGE ON SCHEMA "+quoted(schema)+" TO "+quoted(runtime)); err != nil {
		t.Fatal(err)
	}
	// execution_primary is SECURITY DEFINER and calls the control functions
	// as its owner. Grant the migrator just the needed inspection functions.
	if _, err := admin.Exec(ctx, "GRANT EXECUTE ON FUNCTION pg_control_system() TO "+quoted(migrator)+"; GRANT pg_read_all_stats TO "+quoted(migrator)); err != nil {
		t.Fatal(err)
	}
	roleURL := func(role string) string {
		clone := *u
		clone.User = url.UserPassword(role, password)
		return clone.String()
	}
	pool, err := db.Connect(ctx, roleURL(migrator), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()
	move := cutoverFixtureConn(t, ctx, roleURL(migrator))
	defer move.Close(context.Background())
	old := cutoverFixtureConn(t, ctx, roleURL(baseline))
	defer old.Close(context.Background())
	if _, err := move.Exec(ctx, "GRANT SELECT ON execution_cutover TO "+quoted(runtime)); err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := db.Fence{Phase: "close", Schema: schema, Generation: ids.New(), Migrator: migrator,
		BaselineRoles: []string{baseline}, RuntimeRoles: []string{runtime}, ExpiresAt: time.Now().Add(5 * time.Minute)}
	if err := move.QueryRow(ctx, `SELECT p.cluster_id,p.timeline,d.oid FROM execution_primary() p CROSS JOIN pg_database d WHERE d.datname=current_database()`).
		Scan(&f.ClusterID, &f.Timeline, &f.DatabaseOID); err != nil {
		t.Fatal(err)
	}
	proof := func(f db.Fence, k ed25519.PrivateKey) []byte {
		p, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(map[string][]byte{"payload": p, "signature": ed25519.Sign(k, p)})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	_, rogue, _ := ed25519.GenerateKey(nil)
	if err := db.ApplyCutover(ctx, move, proof(f, rogue), pub); err == nil {
		t.Fatal("accepted an untrusted fence")
	}
	if _, err := admin.Exec(ctx, "ALTER ROLE "+quoted(baseline)+" NOLOGIN PASSWORD NULL"); err != nil {
		t.Fatal(err)
	}
	admin.Close(ctx)
	if err := db.ApplyCutover(ctx, move, proof(f, key), pub); err == nil {
		t.Fatal("cutover proceeded with an established baseline connection")
	}
	old.Close(ctx)
	if err := db.ApplyCutover(ctx, move, proof(f, key), pub); err != nil {
		t.Fatalf("close after draining the roles: %v", err)
	}
	if _, err := db.ExecutionAccess(ctx, move, ""); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatalf("closed execution was accessible: %v", err)
	}
	bad := f
	bad.Phase, bad.Generation = "activate", ids.New()
	if err := db.ApplyCutover(ctx, move, proof(bad, key), pub); err == nil {
		t.Fatal("accepted another generation")
	}
	if _, err := db.ExecutionAccess(ctx, move, ""); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatal("failed reconciliation reopened execution")
	}
	f.Phase = "migrate"
	if err := db.ApplyCutover(ctx, move, proof(f, key), pub); err != nil {
		t.Fatal(err)
	}
	f.Phase = "activate"
	if err := db.ApplyCutover(ctx, move, proof(f, key), pub); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecutionAccess(ctx, move, f.Generation); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatal("migration credential could run the data plane")
	}
	node := cutoverFixtureConn(t, ctx, roleURL(runtime))
	defer node.Close(context.Background())
	if active, err := db.ExecutionAccess(ctx, node, f.Generation); err != nil || !active {
		t.Fatalf("the approved runtime is closed: %v", err)
	}
	if _, err := db.ExecutionAccess(ctx, node, ids.New()); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatal("a stale runtime generation was admitted")
	}
}

func cutoverFixtureConn(t *testing.T, ctx context.Context, raw string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal("cutover fixture connection failed")
	}
	return c
}
