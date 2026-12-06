package fixture

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
)

// Schema creates a test's application tables under a private search path.
// Only the shared pg_trgm extension lives in public, outside the cleanup scope.
func Schema(ctx context.Context, raw string) (string, func(context.Context) error, error) {
	u, err := URL(raw)
	if err != nil {
		return "", nil, err
	}
	raw = u.String()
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
	q := u.Query()
	q.Set("search_path", name+",public")
	u.RawQuery = q.Encode()
	return u.String(), cleanup, nil
}

// ApplicationURL returns the canonical URL after validating the database and
// any schema allocation. Reused workers must pass the same ownership check.
func ApplicationURL(ctx context.Context, raw string) (string, error) {
	base, query, _ := strings.Cut(raw, "?")
	q, err := url.ParseQuery(query)
	if err != nil || q.Encode() != query {
		return "", errors.New("invalid fixture URL options")
	}
	path := q.Get("search_path")
	var schema string
	if _, scoped := q["search_path"]; scoped {
		m := schemaPath.FindStringSubmatch(path)
		if m == nil || len(q["search_path"]) != 1 {
			return "", errors.New("invalid fixture search path")
		}
		schema = m[1]
		q.Del("search_path")
	}
	u, err := URL(base + "?" + q.Encode())
	if err != nil {
		return "", err
	}
	conn, err := Open(ctx, u.String(), true)
	if err != nil {
		return "", err
	}
	defer conn.Close(ctx)
	if schema != "" {
		var owned bool
		err = conn.QueryRow(ctx, `SELECT pg_catalog.obj_description(oid,'pg_namespace')=$2 FROM pg_catalog.pg_namespace WHERE nspname=$1`, schema, "we-fixture:"+os.Getenv("WE_FIXTURE_OWNER")+":"+schema).Scan(&owned)
		if err != nil || !owned {
			return "", errors.New("fixture schema ownership mismatch")
		}
		q.Set("search_path", path)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func CheckApplicationURL(ctx context.Context, raw string) error {
	_, err := ApplicationURL(ctx, raw)
	return err
}

var schemaPath = regexp.MustCompile(`^(we_test_[a-z2-7]{16}),public$`)
