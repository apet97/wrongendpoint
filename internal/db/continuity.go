package db

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type continuityQuery interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

const signedContinuityMigration = 76

// servingProof separates the database write capability from the application
// key and binds it to the approved generation. PostgreSQL stores only its hash.
func servingProof(key []byte, generation string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("wrongendpoint.serving-write.v1\x00" + generation))
	return hex.EncodeToString(mac.Sum(nil))
}

func servingWriteVerifier(key []byte, generation string) string {
	digest := sha256.Sum256([]byte(servingProof(key, generation)))
	return hex.EncodeToString(digest[:])
}

func CheckServingWriteAuthority(ctx context.Context, q continuityQuery) error {
	var allowed bool
	err := q.QueryRow(ctx, `SELECT serving_write_authorized(c) FROM execution_cutover c`).Scan(&allowed)
	if err != nil || !allowed {
		return errors.Join(ErrCutoverClosed, err)
	}
	return nil
}

type primaryContinuity struct {
	Cluster, Timeline, Database, Schema, Relations, State, Protection string
	Started                                                           time.Time
}

// PrimaryContinuity binds serving authority to the primary, protected relation
// incarnations and database-assigned rewind evidence. Protection includes the
// catalog tuple identities so disabling and re-enabling triggers is observable.
func PrimaryContinuity(ctx context.Context, q continuityQuery) (installation, witness string, err error) {
	c, err := readPrimaryContinuity(ctx, q)
	if err != nil {
		return "", "", err
	}
	return c.identity()
}

func readPrimaryContinuity(ctx context.Context, q continuityQuery) (c primaryContinuity, err error) {
	// Reuse the trigger inventory and look up each handler once. The
	// witness still records the individual trigger and relation identities.
	// Each checkout runs this query, so resolve the protected relations by
	// OID rather than hashing every relation in the database.
	err = q.QueryRow(ctx, `WITH protected AS MATERIALIZED (
		SELECT t.tgrelid,t.tgname,t.oid,t.xmin,t.tgenabled,t.tgfoid,r.relname
		FROM pg_trigger t CROSS JOIN LATERAL (SELECT r.relname FROM pg_class r WHERE r.oid=t.tgrelid
			AND r.relnamespace=(SELECT oid FROM pg_namespace WHERE nspname=current_schema()) OFFSET 0) r
		WHERE t.tgname IN ('installation_continuity_write','installation_continuity_owner')
	), handlers AS MATERIALIZED (
		SELECT f.oid,f.xmin FROM (SELECT DISTINCT tgfoid FROM protected) t JOIN pg_proc f ON f.oid=t.tgfoid
	), relations AS (
		SELECT tgrelid AS oid,relname FROM protected WHERE tgname='installation_continuity_write'
		UNION
		SELECT r.oid,r.relname FROM pg_namespace n JOIN pg_class r ON r.relnamespace=n.oid
		WHERE n.nspname=current_schema() AND r.relname IN ('installation_continuity','installation_audit')
	)
	SELECT p.cluster_id,p.timeline,d.oid::text,current_schema(),
		pg_postmaster_start_time(),(SELECT string_agg(format('%s:%s:%s',r.relname,r.oid,pg_relation_filenode(r.oid)),',' ORDER BY r.relname)
		FROM relations r),
		g.marker::text||':'||g.xmin::text,
		coalesce((SELECT string_agg(format('%s:%s:%s:%s:%s:%s',t.oid,t.xmin,t.tgenabled,f.oid,f.xmin,t.relname),',' ORDER BY t.oid)
		FROM protected t JOIN handlers f ON f.oid=t.tgfoid),'')
		||':'||(SELECT xmin::text FROM pg_proc WHERE oid='serving_write_authorized(execution_cutover)'::regprocedure)
		FROM execution_primary() p CROSS JOIN pg_database d CROSS JOIN installation_continuity g
		WHERE d.datname=current_database() AND NOT pg_is_in_recovery()`).
		Scan(&c.Cluster, &c.Timeline, &c.Database, &c.Schema, &c.Started, &c.Relations, &c.State, &c.Protection)
	c.Started = c.Started.UTC()
	return c, err
}

func (c primaryContinuity) identity() (installation, witness string, err error) {
	key := sha256.Sum256([]byte(c.Cluster + "\x00" + c.Database + "\x00" + c.Schema))
	raw, err := json.Marshal(c)
	if err != nil {
		return "", "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(key[:]), hex.EncodeToString(digest[:]), nil
}

// continuityMemo remembers the observation that matched the expected witness.
// Every checkout reads the witness inputs; identical inputs produce the same
// digest, so only a changed observation is encoded and hashed again.
type continuityMemo struct {
	matched atomic.Pointer[matchedContinuity]
}

type matchedContinuity struct {
	observed primaryContinuity
	witness  string
}

func (m *continuityMemo) witness(ctx context.Context, q continuityQuery, want string) (string, error) {
	c, err := readPrimaryContinuity(ctx, q)
	if err != nil {
		return "", err
	}
	if last := m.matched.Load(); last != nil && last.witness == want && last.observed == c {
		return want, nil
	}
	_, got, err := c.identity()
	if err == nil && got == want {
		m.matched.Store(&matchedContinuity{observed: c, witness: want})
	}
	return got, err
}

// ContinuityLatch applies the locally registered witness to subsequent
// checkouts from a surviving pool as well as to the next startup.
type ContinuityLatch struct {
	local  atomic.Pointer[localContinuity]
	closed atomic.Bool
	// fresh is the monotonic deadline until which the last matching
	// observation of the record path is relied on. Zero requires a new one.
	fresh   atomic.Int64
	observe sync.Mutex
	memo    continuityMemo
}

type localContinuity struct {
	witness, path string
	file          os.FileInfo
	// stopped is shared by every latch on this record in the process.
	stopped *atomic.Bool
}

// recordObservation bounds how long a process relies on its last look at the
// shared record path. Checks guard every database, outbound and listener
// socket read and write, so resolving the path each time dominated worker
// CPU. Stops published in this process apply immediately through the shared
// flag. Each checkout still verifies the database witness synchronously.
const recordObservation = 5 * time.Millisecond

var (
	continuityEpoch = time.Now()
	processStops    sync.Map // record path -> *atomic.Bool
)

func monotonicNow() int64 { return int64(time.Since(continuityEpoch)) }

// sameRecord reports whether a later observation shows the verified file
// unchanged.
func sameRecord(info, verified os.FileInfo) bool {
	return os.SameFile(info, verified) && info.ModTime().Equal(verified.ModTime()) &&
		info.Size() == verified.Size() && info.Mode() == verified.Mode()
}

func (l *ContinuityLatch) Check() error {
	if l == nil {
		return nil
	}
	if l.closed.Load() {
		return ErrCutoverClosed
	}
	local := l.local.Load()
	if local == nil {
		return nil
	}
	if local.stopped.Load() {
		l.closed.Store(true)
		return ErrCutoverClosed
	}
	// Take the time before looking so the deadline never outlasts the
	// observation it relies on.
	now := monotonicNow()
	if fresh := l.fresh.Load(); fresh != 0 && now < fresh {
		return nil
	}
	// One caller observes the path; the others rely on its result.
	l.observe.Lock()
	defer l.observe.Unlock()
	if l.closed.Load() || local.stopped.Load() {
		l.closed.Store(true)
		return ErrCutoverClosed
	}
	now = monotonicNow()
	if fresh := l.fresh.Load(); fresh != 0 && now < fresh {
		return nil
	}
	info, err := os.Lstat(local.path)
	if err != nil || !sameRecord(info, local.file) {
		l.closed.Store(true)
		local.stopped.Store(true)
		return ErrCutoverClosed
	}
	l.fresh.Store(now + int64(recordObservation))
	return nil
}

func (l *ContinuityLatch) Verify(ctx context.Context, q continuityQuery) error {
	if l == nil {
		return nil
	}
	if err := l.Check(); err != nil {
		return err
	}
	local := l.local.Load()
	if local == nil {
		return nil
	}
	got, err := l.memo.witness(ctx, q, local.witness)
	result := verifyPrimaryContinuity(&l.closed, local.witness, got, err)
	if errors.Is(result, ErrCutoverClosed) {
		return l.stop()
	}
	if result != nil {
		return result
	}
	return l.Check()
}

// Publish confirmed primary changes before returning a refused checkout. The
// local latch and the shared witness guard roles that still hold work.
func (l *ContinuityLatch) stop() error {
	if l != nil {
		l.closed.Store(true)
		if local := l.local.Load(); local != nil {
			local.stopped.Store(true)
			return errors.Join(ErrCutoverClosed, publishContinuityStop(local.path))
		}
	}
	return ErrCutoverClosed
}

func publishContinuityStop(path string) error {
	if err := os.Rename(path, path+".closed"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncContinuityDirectory(filepath.Dir(path))
}

func verifyPrimaryContinuity(closed *atomic.Bool, want, got string, err error) error {
	var pgErr *pgconn.PgError
	switch {
	case err == nil:
		if got != want {
			closed.Store(true)
		}
	case errors.Is(err, pgx.ErrNoRows):
		closed.Store(true)
	case errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703" || pgErr.Code == "42883"):
		closed.Store(true)
	}
	if closed.Load() {
		return ErrCutoverClosed
	}
	return err
}

// Establish uses a persistent operator-owned directory outside PG.
// Only an empty installation may establish its first local record without
// signed authority. A missing or mismatched record on an existing installation
// requires operator-directed recovery.
func (l *ContinuityLatch) Establish(ctx context.Context, q continuityQuery, dir string) (result error) {
	if !filepath.IsAbs(dir) {
		return ErrCutoverClosed
	}
	id, fingerprint, err := PrimaryContinuity(ctx, q)
	if err != nil {
		return errors.Join(ErrCutoverClosed, err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return ErrCutoverClosed
	}
	path := filepath.Join(dir, id+".primary")
	shared, _ := processStops.LoadOrStore(path, new(atomic.Bool))
	local := &localContinuity{witness: fingerprint, path: path, stopped: shared.(*atomic.Bool)}
	if _, err := os.Lstat(path + ".closed"); !errors.Is(err, os.ErrNotExist) || local.stopped.Load() {
		return ErrCutoverClosed
	}
	defer func() {
		if result == nil {
			if _, err := os.Lstat(path + ".closed"); !errors.Is(err, os.ErrNotExist) {
				result = ErrCutoverClosed
				return
			}
			l.fresh.Store(0)
			l.local.Store(local)
			result = l.Check()
		}
	}()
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
		local.file = info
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
	if err := syncContinuityDirectory(dir); err != nil {
		return err
	}
	return read()
}

func syncContinuityDirectory(dir string) error {
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}
