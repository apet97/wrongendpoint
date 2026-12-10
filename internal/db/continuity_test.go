package db

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func latchOnRecord(t *testing.T, path string, shared *atomic.Bool) *ContinuityLatch {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	l := new(ContinuityLatch)
	l.local.Store(&localContinuity{witness: "w", path: path, file: info, stopped: shared})
	if err := l.Check(); err != nil {
		t.Fatalf("fresh record refused: %v", err)
	}
	return l
}

func writeRecord(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "installation.primary")
	if err := os.WriteFile(path, []byte("w\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A role publishing a stop closes every role in its process on their very
// next check, even inside the window that relies on the last observation.
func TestContinuityLatchProcessStopIsImmediate(t *testing.T) {
	path := writeRecord(t)
	shared := new(atomic.Bool)
	observer, other := latchOnRecord(t, path, shared), latchOnRecord(t, path, shared)
	// Hold the other role inside its observation window.
	other.fresh.Store(monotonicNow() + int64(time.Hour))
	if err := observer.stop(); !errors.Is(err, ErrCutoverClosed) {
		t.Fatalf("stop returned %v", err)
	}
	if err := other.Check(); !errors.Is(err, ErrCutoverClosed) {
		t.Fatalf("a role in the same process kept authority after a published stop: %v", err)
	}
	if _, err := os.Lstat(path + ".closed"); err != nil {
		t.Fatalf("stop was not published to other processes: %v", err)
	}
}

// Another process observes an external withdrawal within the bounded window,
// and the latch stays closed if the record reappears.
func TestContinuityLatchObservesExternalWithdrawal(t *testing.T) {
	path := writeRecord(t)
	l := latchOnRecord(t, path, new(atomic.Bool))
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(recordObservation + time.Millisecond)
	if err := l.Check(); !errors.Is(err, ErrCutoverClosed) {
		t.Fatalf("withdrawal was not observed after the window: %v", err)
	}
	if err := os.Rename(path+".moved", path); err != nil {
		t.Fatal(err)
	}
	time.Sleep(recordObservation + time.Millisecond)
	if err := l.Check(); !errors.Is(err, ErrCutoverClosed) {
		t.Fatal("restoring the record reopened a closed latch")
	}
}

func writeAuthority(t *testing.T, path string, key ed25519.PrivateKey, v PrimaryAuthority) {
	t.Helper()
	payload, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string][]byte{"payload": payload, "signature": ed25519.Sign(key, payload)})
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// The cached verification still follows renewal, replacement, in-place
// rewrite, withdrawal and expiry of the signed authority file.
func TestRuntimeFenceCachedVerification(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	doc := PrimaryAuthority{Generation: uuid.NewString(), ClusterID: "7", Timeline: "00000001", DatabaseOID: 5,
		Continuity: strings.Repeat("a", 64), Schema: "public", Peer: "127.0.0.1:5432", Phase: "active",
		PostmasterStarted: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), ExpiresAt: time.Now().Add(10 * time.Minute)}
	open := func(t *testing.T, mutate func(path string)) error {
		t.Helper()
		path := filepath.Join(t.TempDir(), "authority.json")
		writeAuthority(t, path, private, doc)
		f, err := NewRuntimeFence(path, public, doc.Generation)
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if err := f.Check(); err != nil {
				t.Fatalf("unchanged authority refused: %v", err)
			}
		}
		mutate(path)
		return f.Check()
	}
	t.Run("renewal", func(t *testing.T) {
		if err := open(t, func(path string) {
			renewed := doc
			renewed.ExpiresAt = time.Now().Add(14 * time.Minute)
			writeAuthority(t, path, private, renewed)
		}); err != nil {
			t.Fatalf("renewal for the same primary was refused: %v", err)
		}
	})
	t.Run("replaced primary", func(t *testing.T) {
		if err := open(t, func(path string) {
			other := doc
			other.Timeline = "00000002"
			writeAuthority(t, path, private, other)
		}); !errors.Is(err, ErrCutoverClosed) {
			t.Fatalf("a different primary was accepted: %v", err)
		}
	})
	t.Run("in-place rewrite", func(t *testing.T) {
		if err := open(t, func(path string) {
			if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}); !errors.Is(err, ErrCutoverClosed) {
			t.Fatalf("an in-place rewrite was accepted: %v", err)
		}
	})
	t.Run("metadata-preserving rewrite", func(t *testing.T) {
		if err := open(t, func(path string) {
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			other := doc
			other.Timeline = "00000002"
			payload, err := json.Marshal(other)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(map[string][]byte{"payload": payload, "signature": ed25519.Sign(private, payload)})
			if err != nil {
				t.Fatal(err)
			}
			if int64(len(raw)) != before.Size() {
				t.Fatalf("rewrite size %d differs from %d", len(raw), before.Size())
			}
			if err := os.WriteFile(path, raw, before.Mode()); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(fenceCacheWindow + 100*time.Millisecond)
		}); !errors.Is(err, ErrCutoverClosed) {
			t.Fatalf("a rewrite preserving file metadata stayed cached: %v", err)
		}
	})
	t.Run("withdrawal", func(t *testing.T) {
		if err := open(t, func(path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}); !errors.Is(err, ErrCutoverClosed) {
			t.Fatalf("a withdrawn authority was accepted: %v", err)
		}
	})
	t.Run("expiry", func(t *testing.T) {
		short := doc
		short.ExpiresAt = time.Now().Add(300 * time.Millisecond)
		path := filepath.Join(t.TempDir(), "authority.json")
		writeAuthority(t, path, private, short)
		f, err := NewRuntimeFence(path, public, short.Generation)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Check(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond)
		if err := f.Check(); !errors.Is(err, ErrCutoverClosed) {
			t.Fatalf("an expired authority stayed cached: %v", err)
		}
	})
}

type witnessRow struct{ c *primaryContinuity }

func (r witnessRow) Scan(dest ...any) error {
	for i, v := range []string{r.c.Cluster, r.c.Timeline, r.c.Database, r.c.Schema} {
		*dest[i].(*string) = v
	}
	*dest[4].(*time.Time) = r.c.Started
	for i, v := range []string{r.c.Relations, r.c.State, r.c.Protection} {
		*dest[5+i].(*string) = v
	}
	return nil
}

type witnessSource struct{ c *primaryContinuity }

func (s witnessSource) QueryRow(context.Context, string, ...any) pgx.Row { return witnessRow(s) }

// The memo reuses a matched digest only for an identical observation. Any
// changed input is hashed again and refused.
func TestContinuityMemoFollowsEveryObservation(t *testing.T) {
	c := primaryContinuity{Cluster: "7", Timeline: "00000001", Database: "5", Schema: "public", Relations: "r:1:1",
		State: "m:1", Protection: "p", Started: time.Date(2026, 1, 2, 3, 4, 5, 6000, time.Local)}
	src := witnessSource{&c}
	_, want, err := PrimaryContinuity(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	var memo continuityMemo
	for range 2 {
		if got, err := memo.witness(t.Context(), src, want); err != nil || got != want {
			t.Fatalf("unchanged observation refused: %v", err)
		}
	}
	if memo.matched.Load() == nil {
		t.Fatal("matched observation was not remembered")
	}
	for _, change := range []func(){
		func() { c.State = "m:2" },
		func() { c.Protection = "q" },
		func() { c.Started = c.Started.Add(time.Microsecond) },
	} {
		saved := c
		change()
		got, err := memo.witness(t.Context(), src, want)
		if err != nil || got == want {
			t.Fatalf("changed observation matched the remembered witness: %v", err)
		}
		_, direct, _ := PrimaryContinuity(t.Context(), src)
		if got != direct {
			t.Fatal("memo witness differs from the direct witness")
		}
		c = saved
	}
}
