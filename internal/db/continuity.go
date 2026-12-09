package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

type continuityQuery interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type primaryContinuity struct {
	Cluster, Timeline, Database, Schema, Relations string
	Started                                        time.Time
}

// PrimaryContinuity binds serving authority to physical relation incarnations.
// A logical restore can keep the database and schema names and still replace
// the relations. Each listed relation owns durable authorization or effects.
func PrimaryContinuity(ctx context.Context, q continuityQuery) (installation, witness string, err error) {
	var c primaryContinuity
	err = q.QueryRow(ctx, `SELECT p.cluster_id,p.timeline,d.oid::text,current_schema(),
		pg_postmaster_start_time(),(SELECT string_agg(format('%s:%s:%s',r.relname,r.oid,pg_relation_filenode(r.oid)),',' ORDER BY r.relname)
		FROM pg_class r JOIN pg_namespace n ON n.oid=r.relnamespace WHERE n.nspname=current_schema()
		AND r.relname IN ('execution_cutover','api_tokens','sessions','users','memberships','invitations',
			'delivery_attempts','deliveries','connector_bindings','named_tunnels','tunnel_jobs','user_mfa','oidc_identities',
			'performance_grants','workflow_schedules','mfa_recovery_codes','installation_audit'))
		FROM execution_primary() p CROSS JOIN pg_database d WHERE d.datname=current_database() AND NOT pg_is_in_recovery()`).
		Scan(&c.Cluster, &c.Timeline, &c.Database, &c.Schema, &c.Started, &c.Relations)
	if err != nil {
		return "", "", ErrCutoverClosed
	}
	c.Started = c.Started.UTC()
	key := sha256.Sum256([]byte(c.Cluster + "\x00" + c.Database + "\x00" + c.Schema))
	raw, err := json.Marshal(c)
	if err != nil {
		return "", "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(key[:]), hex.EncodeToString(digest[:]), nil
}

// ContinuityLatch applies the locally registered witness to subsequent
// checkouts from a surviving pool as well as to the next startup.
type ContinuityLatch struct {
	witness atomic.Pointer[string]
	closed  atomic.Bool
}

func (l *ContinuityLatch) Verify(ctx context.Context, q continuityQuery) error {
	if l == nil {
		return nil
	}
	if l.closed.Load() {
		return ErrCutoverClosed
	}
	want := l.witness.Load()
	if want == nil {
		return nil
	}
	_, got, err := PrimaryContinuity(ctx, q)
	if err != nil {
		return err
	}
	if got != *want {
		l.closed.Store(true)
		return ErrCutoverClosed
	}
	return nil
}

// CheckLocalContinuity uses a persistent operator-owned directory outside PG.
// Only an empty installation may establish its first local record without
// signed authority. A missing or mismatched record on an existing installation
// requires operator-directed recovery.
func (l *ContinuityLatch) Establish(ctx context.Context, q continuityQuery, dir string) (result error) {
	if !filepath.IsAbs(dir) {
		return ErrCutoverClosed
	}
	id, fingerprint, err := PrimaryContinuity(ctx, q)
	if err != nil {
		return err
	}
	defer func() {
		if result == nil {
			l.witness.Store(&fingerprint)
		}
	}()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return ErrCutoverClosed
	}
	path := filepath.Join(dir, id+".primary")
	want := []byte(fingerprint + "\n")
	read := func() error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
			return ErrCutoverClosed
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		got, err := io.ReadAll(io.LimitReader(f, 128))
		if err != nil || !bytes.Equal(want, got) {
			return ErrCutoverClosed
		}
		return nil
	}
	if err := read(); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var empty bool
	if err := q.QueryRow(ctx, `SELECT phase='legacy' AND NOT EXISTS(SELECT FROM users)
		AND NOT EXISTS(SELECT FROM workspaces) AND NOT EXISTS(SELECT FROM deliveries)
		FROM execution_cutover`).Scan(&empty); err != nil {
		return ErrCutoverClosed
	}
	if !empty {
		// Another role can provision the record and admit first use while we
		// check for an empty installation.
		if read() == nil {
			return nil
		}
		return ErrCutoverClosed
	}
	file, err := os.CreateTemp(dir, ".primary-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(want)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return err
	}
	return read()
}
