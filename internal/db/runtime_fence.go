package db

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/jackc/pgx/v5"
)

// PrimaryAuthority is signed and distributed outside PostgreSQL and its backups.
// The direct peer and postmaster incarnation distinguish a live connection from
// a standby, a redirected host, or a database restarted around a restored copy.
type PrimaryAuthority struct {
	Generation        string    `json:"generation"`
	ClusterID         string    `json:"cluster_id"`
	Timeline          string    `json:"timeline"`
	DatabaseOID       uint32    `json:"database_oid"`
	Continuity        string    `json:"continuity"`
	Schema            string    `json:"schema"`
	Peer              string    `json:"peer"`
	PostmasterStarted time.Time `json:"postmaster_started"`
	ExpiresAt         time.Time `json:"expires_at"`
	Phase             string    `json:"phase"`
}

type RuntimeFence struct {
	path    string
	key     ed25519.PublicKey
	primary PrimaryAuthority
	peer    netip.AddrPort
	closed  atomic.Bool
	// verified caches the identity and expiry of the last authenticated
	// document so unchanged files are not re-read and re-verified per I/O.
	verified atomic.Pointer[verifiedAuthority]
	memo     continuityMemo
}

// fenceCacheWindow bounds how long an unchanged file observation is trusted
// without re-reading and re-verifying the signed document. It covers in-place
// rewrites that preserve inode, size, mode and mtime.
const fenceCacheWindow = time.Second

type verifiedAuthority struct {
	file    os.FileInfo
	expires time.Time
}

func NewRuntimeFence(path string, key ed25519.PublicKey, generation string) (*RuntimeFence, error) {
	if !filepath.IsAbs(path) || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("primary authority requires an absolute path and independent Ed25519 key")
	}
	f := &RuntimeFence{path: path, key: key}
	v, _, err := f.read()
	peer, peerErr := netip.ParseAddrPort(v.Peer)
	id, idErr := uuid.Parse(v.Generation)
	if err != nil || peerErr != nil || !peer.IsValid() || peer.Port() == 0 || v.Phase != "active" ||
		idErr != nil || id == uuid.Nil || id.String() != generation || v.PostmasterStarted.IsZero() ||
		v.ClusterID == "" || v.Timeline == "" || v.Schema == "" || v.DatabaseOID == 0 || len(v.Continuity) != 64 {
		return nil, ErrCutoverClosed
	}
	f.primary, f.peer = v, peer
	return f, nil
}

func (f *RuntimeFence) read() (PrimaryAuthority, os.FileInfo, error) {
	var v PrimaryAuthority
	file, err := os.Open(f.path)
	if err != nil {
		return v, nil, ErrCutoverClosed
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return v, nil, ErrCutoverClosed
	}
	raw, err := io.ReadAll(io.LimitReader(file, (16<<10)+1))
	if err != nil || VerifySignedDocument(raw, f.key, &v) != nil ||
		!v.ExpiresAt.After(time.Now()) || v.ExpiresAt.After(time.Now().Add(15*time.Minute)) {
		return v, nil, ErrCutoverClosed
	}
	v.PostmasterStarted = v.PostmasterStarted.UTC()
	return v, info, nil
}

// Check permanently closes this process when the external fence is withdrawn,
// becomes unreadable, or names a different primary. An unchanged signature may
// be renewed with a new expiry. A closed process needs fresh startup validation.
func (f *RuntimeFence) Check() error {
	if f == nil {
		return nil
	}
	if f.closed.Load() {
		return ErrCutoverClosed
	}
	// The path resolves to the same unmodified document, which is still
	// within the expiry it carried when authenticated and the cache window.
	if seen := f.verified.Load(); seen != nil && time.Now().Before(seen.expires) {
		if info, err := os.Stat(f.path); err == nil && sameRecord(info, seen.file) {
			return nil
		}
	}
	v, info, err := f.read()
	expires := v.ExpiresAt
	v.ExpiresAt = f.primary.ExpiresAt
	if err != nil || v != f.primary {
		f.closed.Store(true)
	}
	if f.closed.Load() {
		return ErrCutoverClosed
	}
	if bound := time.Now().Add(fenceCacheWindow); bound.Before(expires) {
		expires = bound
	}
	f.verified.Store(&verifiedAuthority{file: info, expires: expires})
	return nil
}

func (f *RuntimeFence) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	if err := f.Check(); err != nil {
		return nil, err
	}
	peer, err := netip.ParseAddrPort(address)
	if err != nil || peer != f.peer || (network != "tcp" && network != "tcp4" && network != "tcp6") {
		return nil, ErrCutoverClosed
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return netutil.GuardConnection(conn, f.Check), nil
}

func (f *RuntimeFence) VerifyConnection(ctx context.Context, conn *pgx.Conn) error {
	if err := f.Check(); err != nil {
		return err
	}
	var observed PrimaryAuthority
	err := conn.QueryRow(ctx, `SELECT p.cluster_id,p.timeline,
		(SELECT oid FROM pg_database WHERE datname=current_database()),current_schema(),pg_postmaster_start_time()
		FROM execution_primary() p WHERE NOT pg_is_in_recovery()`).Scan(&observed.ClusterID, &observed.Timeline,
		&observed.DatabaseOID, &observed.Schema, &observed.PostmasterStarted)
	if err != nil {
		return verifyPrimaryContinuity(&f.closed, "", "", err)
	}
	v := f.primary
	if v.ClusterID != observed.ClusterID || v.Timeline != observed.Timeline || v.DatabaseOID != observed.DatabaseOID ||
		v.Schema != observed.Schema || !v.PostmasterStarted.Equal(observed.PostmasterStarted) {
		f.closed.Store(true)
		return ErrCutoverClosed
	}
	if err := f.VerifyContinuity(ctx, conn); err != nil {
		return err
	}
	_, err = ExecutionAccess(ctx, conn, v.Generation)
	if errors.Is(err, ErrCutoverClosed) {
		f.closed.Store(true)
	}
	return err
}

func (f *RuntimeFence) VerifyContinuity(ctx context.Context, q continuityQuery) error {
	if err := f.Check(); err != nil {
		return err
	}
	observed, err := f.memo.witness(ctx, q, f.primary.Continuity)
	return verifyPrimaryContinuity(&f.closed, f.primary.Continuity, observed, err)
}
