package integration

import (
	"context"
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// legacyUpgradeFixture provides a historical schema to seed before starting
// the application through the signed forward cutover.
func legacyUpgradeFixture(t *testing.T, version int) (*pgx.Conn, func() *testutil.Env) {
	t.Helper()
	ctx := t.Context()
	migrator, baseline, runtime := "we_upgrade_m_"+ids.Token(8), "we_upgrade_b_"+ids.Token(8), "we_upgrade_r_"+ids.Token(8)
	roles := newCutoverRoles(t, migrator, baseline, runtime)
	move := cutoverFixtureConn(t, ctx, roles.url(migrator, ""))
	t.Cleanup(func() { _ = move.Close(context.Background()) })
	migrations, err := db.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, move, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE TABLE schema_migrations(version integer PRIMARY KEY,name text NOT NULL,applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		for _, migration := range migrations[:version] {
			if _, err := tx.Exec(ctx, migration.SQL); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version,name) VALUES($1,$2)`, migration.Version, migration.Name); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE execution_cutover SET bootstrap_generation=gen_random_uuid()`)
		return err
	}); err != nil {
		t.Fatalf("install historical schema %04d: %v", version, err)
	}

	return move, func() *testutil.Env {
		t.Helper()
		// The historical schema is seeded without a baseline process, ingress,
		// or sends. Revoke its login and close the admin connection before
		// presenting the fixture's signed fence to the migrator.
		admin := cutoverFixtureConn(t, ctx, roles.uri)
		defer admin.Close(context.Background())
		cutoverSQL(t, admin, "ALTER ROLE "+sqlRole(baseline)+" NOLOGIN PASSWORD NULL")
		if err := admin.Close(ctx); err != nil {
			t.Fatal(err)
		}
		pub, signing, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		fence := db.Fence{Controls: observedCutoverControls, Generation: ids.New(), Schema: roles.schema,
			Migrator: migrator, BaselineRoles: []string{baseline}, RuntimeRoles: []string{runtime}, ExpiresAt: time.Now().Add(5 * time.Minute)}
		cutoverPrimary(t, move, &fence)
		runtimeURL := roles.url(runtime, "")
		key := testutil.BaseConfig(runtimeURL).SecretKey
		for _, phase := range []string{"close", "migrate", "activate"} {
			if phase == "activate" {
				grantCutoverRuntime(t, move, roles.schema, runtime, true)
			}
			fence.Phase = phase
			if err := db.ApplyCutover(ctx, move, signedM10(t, signing, fence), pub, key); err != nil {
				t.Fatalf("fixture cutover %s from schema %04d: %v", phase, version, err)
			}
		}
		authority := forwardAuthority(t, move, runtimeURL, fence, signing)
		if err := move.Close(ctx); err != nil {
			t.Fatal(err)
		}
		return testutil.Start(t, testutil.Options{DBURL: runtimeURL, Config: func(c *testutilConfig) {
			c.SecretKey = key
			c.CutoverGeneration, c.PrimaryAuthorityFile, c.PrimaryAuthorityKey = fence.Generation, authority, pub
		}})
	}
}
