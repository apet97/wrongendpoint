// Package fixture verifies resources supplied by the operator of a product test.
// It never creates databases, stamps an ownership marker, or discovers containers.
package fixture

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ownerPattern    = regexp.MustCompile("^[a-zA-Z0-9_-]{1,96}$")
	databasePattern = regexp.MustCompile("^we_(wt|fixture)_[a-z0-9_]{1,50}$")
)

func Owner() (string, error) {
	owner := os.Getenv("WE_FIXTURE_OWNER")
	if !ownerPattern.MatchString(owner) {
		return "", errors.New("explicit fixture owner required")
	}
	return owner, nil
}

// URL admits only a single, explicit loopback peer. Query options such as
// host, dbname, service, and options can override the apparent URI authority.
func URL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	name := os.Getenv("WE_FIXTURE_DATABASE")
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.Hostname() != "127.0.0.1" || u.User.Username() == "" ||
		u.Fragment != "" || u.RawPath != "" || u.RawQuery != "sslmode=disable" ||
		!databasePattern.MatchString(name) || u.Path != "/"+name {
		return nil, errors.New("expected the allocated loopback fixture database URL and name")
	}
	if _, err := Port(u.Port()); err != nil {
		return nil, err
	}
	for _, key := range []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGDATABASE", "PGSERVICE", "PGSERVICEFILE", "PGOPTIONS", "PGTARGETSESSIONATTRS", "PGSSLMODE"} {
		if os.Getenv(key) != "" {
			return nil, errors.New("ambient PostgreSQL connection settings are not supported for fixtures")
		}
	}
	return u, nil
}

func Port(port string) (string, error) {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", errors.New("explicit numeric fixture port required")
	}
	return net.JoinHostPort("127.0.0.1", port), nil
}

// Open checks the independent, allocator-written database comment on the
// actual connection. Fresh fixtures refuse to reuse an initialized database.
func Open(ctx context.Context, raw string, fresh bool) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := URL(raw); err != nil {
		return nil, err
	}
	owner, err := Owner()
	if err != nil {
		return nil, err
	}
	c, err := pgx.Connect(ctx, raw)
	if err != nil {
		return nil, errors.New("cannot connect to fixture database")
	}
	var ok bool
	err = c.QueryRow(ctx, `SELECT current_database()=$1 AND current_schema()='public' AND
 coalesce(shobj_description(oid,'pg_database'),'')='we-fixture:' || $2
 FROM pg_database WHERE datname=current_database()`, os.Getenv("WE_FIXTURE_DATABASE"), owner).Scan(&ok)
	if err != nil || !ok {
		c.Close(ctx)
		return nil, errors.New("fixture database ownership mismatch")
	}
	if fresh {
		err = c.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind IN ('r','p','v','m','f','S'))`).Scan(&ok)
		if err != nil || !ok {
			c.Close(ctx)
			return nil, errors.New("fixture requires an empty application schema")
		}
	}
	return c, nil
}

// OutputOwner verifies the directory assigned to this run.
func OutputOwner(dir string) error {
	owner, err := Owner()
	if err != nil {
		return err
	}
	if !filepath.IsAbs(dir) || dir != os.Getenv("WE_FIXTURE_OUTPUT_DIR") {
		return errors.New("expected the allocated absolute output directory")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("invalid fixture output directory")
	}
	marker := filepath.Join(dir, ".we-fixture-owner")
	info, err = os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(owner)+1) {
		return errors.New("invalid fixture owner marker")
	}
	b, err := os.ReadFile(marker)
	if err != nil || string(b) != owner+"\n" {
		return errors.New("fixture output ownership mismatch")
	}
	return nil
}

// Output checks that benchmark writers can create reports without replacing
// any previous output.
func Output(dir string) error {
	if err := OutputOwner(dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		return errors.New("fixture output must contain only its owner marker")
	}
	return nil
}

// AvailablePort detects a stale or conflicting allocation before the fixture starts.
func AvailablePort(port string) (string, error) {
	addr, err := Port(port)
	if err != nil {
		return "", err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", errors.New("allocated listener port is occupied")
	}
	return addr, ln.Close()
}

// DedicatedCluster guards cluster-wide faults against a container that has
// also been used to host an unrelated database.
func DedicatedCluster(ctx context.Context, raw string) error {
	c, err := Open(ctx, raw, false)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	var exclusive bool
	err = c.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM pg_database WHERE datname NOT IN (current_database(),'template0','template1','postgres'))`).Scan(&exclusive)
	if err != nil || !exclusive {
		return errors.New("fixture container must serve a dedicated database cluster")
	}
	return nil
}

// WriteReport creates a private file once. A stale file or symlink appearing
// after preflight must never be followed or truncated.
func WriteReport(dir, name string, data []byte) error {
	if err := OutputOwner(dir); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close())
}
