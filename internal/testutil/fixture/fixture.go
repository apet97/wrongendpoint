// Package fixture verifies resources supplied by the operator of a product test.
// It never creates databases, stamps an ownership marker, or discovers containers.
package fixture

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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
	u, _, err := connection(raw)
	return u, err
}

// Compare the driver's effective target and credentials before it can dial.
// Only an unambiguous authority can be passed on to another URI consumer.
func connection(raw string) (*url.URL, *pgx.ConnConfig, error) {
	invalid := errors.New("expected the allocated loopback fixture database URL and name")
	u, err := url.Parse(raw)
	name := os.Getenv("WE_FIXTURE_DATABASE")
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.Hostname() != "127.0.0.1" || u.User.Username() == "" || strings.Count(raw, "@") != 1 ||
		u.Fragment != "" || u.RawPath != "" || u.RawQuery != "sslmode=disable" ||
		!databasePattern.MatchString(name) || u.Path != "/"+name {
		return nil, nil, invalid
	}
	addr, err := Port(u.Port())
	if err != nil || addr != u.Host {
		return nil, nil, invalid
	}
	for _, key := range []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGDATABASE", "PGSERVICE", "PGSERVICEFILE", "PGOPTIONS", "PGTARGETSESSIONATTRS", "PGSSLMODE"} {
		if os.Getenv(key) != "" {
			return nil, nil, errors.New("ambient PostgreSQL connection settings are not supported for fixtures")
		}
	}
	cfg, err := pgx.ParseConfig(raw)
	password, hasPassword := u.User.Password()
	if err != nil || cfg.Host != u.Hostname() || strconv.Itoa(int(cfg.Port)) != u.Port() ||
		cfg.Database != name || cfg.User != u.User.Username() || cfg.Password != password ||
		len(cfg.Fallbacks) != 0 || cfg.TLSConfig != nil || strings.ContainsRune(cfg.User+cfg.Password, 0) {
		return nil, nil, invalid
	}
	user := url.User(cfg.User)
	if hasPassword {
		user = url.UserPassword(cfg.User, cfg.Password)
	}
	canonical := &url.URL{Scheme: u.Scheme, User: user, Host: net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))), Path: "/" + cfg.Database, RawQuery: "sslmode=disable"}
	return canonical, cfg, nil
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
	_, cfg, err := connection(raw)
	if err != nil {
		return nil, err
	}
	owner, err := Owner()
	if err != nil {
		return nil, err
	}
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("cannot connect to fixture database")
	}
	var ok bool
	err = c.QueryRow(ctx, `SELECT current_database()=$1 AND current_schema()='public' AND
 coalesce(shobj_description(oid,'pg_database'),'')='we-fixture:' || $2
 FROM pg_catalog.pg_database WHERE datname=current_database()`, os.Getenv("WE_FIXTURE_DATABASE"), owner).Scan(&ok)
	if err != nil || !ok {
		c.Close(ctx)
		return nil, errors.New("fixture database ownership mismatch")
	}
	if fresh {
		err = c.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM pg_catalog.pg_class WHERE relnamespace='public'::regnamespace AND relkind IN ('r','p','v','m','f','S'))`).Scan(&ok)
		if err != nil || !ok {
			c.Close(ctx)
			return nil, errors.New("fixture requires an empty application schema")
		}
	}
	return c, nil
}

// OutputOwner verifies the directory assigned to this run.
func OutputOwner(dir string) error {
	root, err := openOutput(dir)
	if err != nil {
		return err
	}
	return root.Close()
}

// Pin the directory while checking its marker and creating an output file.
func openOutput(dir string) (*os.Root, error) {
	owner, err := Owner()
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(dir) || dir != os.Getenv("WE_FIXTURE_OUTPUT_DIR") {
		return nil, errors.New("expected the allocated absolute output directory")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil, errors.New("invalid fixture output directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, errors.New("fixture output directory changed")
	}
	const marker = ".we-fixture-owner"
	marked, err := root.Lstat(marker)
	if err != nil || !marked.Mode().IsRegular() || marked.Size() != int64(len(owner)+1) {
		root.Close()
		return nil, errors.New("invalid fixture owner marker")
	}
	f, err := root.Open(marker)
	if err != nil {
		root.Close()
		return nil, errors.New("invalid fixture owner marker")
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(marked, actual) {
		root.Close()
		return nil, errors.New("fixture owner marker changed")
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(owner)+2)))
	if err != nil || string(data) != owner+"\n" {
		root.Close()
		return nil, errors.New("fixture output ownership mismatch")
	}
	return root, nil
}

// Output checks that benchmark writers can create reports without replacing
// any previous output.
func Output(dir string) error {
	root, err := openOutput(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil || len(entries) != 1 {
		return errors.New("fixture output must contain only its owner marker")
	}
	return nil
}

// ListenerFile keeps the supplied port bound even while a child restarts.
func ListenerFile(port string) (*os.File, string, error) {
	addr, err := Port(port)
	if err != nil {
		return nil, "", err
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return nil, "", errors.New("allocated listener port is occupied")
	}
	defer ln.Close()
	file, err := ln.(*net.TCPListener).File()
	return file, addr, err
}

// WriteReport creates a private file once. A stale file or symlink appearing
// after preflight must never be followed or truncated.
func WriteReport(dir, name string, data []byte) error {
	if !filepath.IsLocal(name) || name != filepath.Base(name) || name == "." {
		return errors.New("invalid fixture report name")
	}
	root, err := openOutput(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close())
}
