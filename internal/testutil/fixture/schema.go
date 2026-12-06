package fixture

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
)

// Schema creates a test's application tables under a private search path.
// Only the shared pg_trgm extension lives in public, outside the cleanup scope.
func Schema(ctx context.Context, raw string) (string, func(context.Context) error, error) {
	c, err := Open(ctx, raw, true)
	if err != nil {
		return "", nil, err
	}
	defer c.Close(ctx)
	name := "we_test_" + ids.Token(10)
	owner := os.Getenv("WE_FIXTURE_OWNER")
	marker := "we-fixture:" + owner + ":" + name
	err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		// Serialize extension installation across go test packages.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(818561)"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public; CREATE SCHEMA "+name+"; COMMENT ON SCHEMA "+name+" IS '"+marker+"'")
		return err
	})
	if err != nil {
		return "", nil, err
	}
	cleanup := func(ctx context.Context) error {
		if owner != os.Getenv("WE_FIXTURE_OWNER") {
			return errors.New("fixture owner changed before cleanup")
		}
		c, err := Open(ctx, raw, false)
		if err != nil {
			return err
		}
		defer c.Close(ctx)
		return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			var ok bool
			err := tx.QueryRow(ctx, "SELECT obj_description(oid,'pg_namespace')=$2 FROM pg_namespace WHERE nspname=$1", name, marker).Scan(&ok)
			if err != nil || !ok {
				return errors.New("fixture schema ownership mismatch")
			}
			_, err = tx.Exec(ctx, "DROP SCHEMA "+name+" CASCADE")
			return err
		})
	}
	u, _ := url.Parse(raw)
	q := u.Query()
	q.Set("search_path", name+",public")
	u.RawQuery = q.Encode()
	return u.String(), cleanup, nil
}

// CheckApplicationURL revalidates an existing test schema when another app or
// worker reuses it. Unscoped callers must supply a fresh marked database.
func CheckApplicationURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("invalid fixture URL")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return errors.New("invalid fixture URL options")
	}
	path := q.Get("search_path")
	if path == "" {
		c, err := Open(ctx, raw, true)
		if err != nil {
			return err
		}
		return c.Close(ctx)
	}
	m := schemaPath.FindStringSubmatch(path)
	if m == nil || len(q["search_path"]) != 1 || q.Encode() != u.RawQuery {
		return errors.New("invalid fixture search path")
	}
	q.Del("search_path")
	u.RawQuery = q.Encode()
	c, err := Open(ctx, u.String(), true)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	var owned bool
	err = c.QueryRow(ctx, "SELECT obj_description(oid,'pg_namespace')=$2 FROM pg_namespace WHERE nspname=$1", m[1], "we-fixture:"+os.Getenv("WE_FIXTURE_OWNER")+":"+m[1]).Scan(&owned)
	if err != nil || !owned {
		return errors.New("fixture schema ownership mismatch")
	}
	return nil
}

var schemaPath = regexp.MustCompile(`^(we_test_[a-z2-7]{16}),public$`)
