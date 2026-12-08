package integration

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestWorkerHealthIsPrivateAndChecksDatabase(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	// Darwin limits AF_UNIX paths independently of filesystem path length.
	dir, err := os.MkdirTemp("/tmp", "we-health-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	path := filepath.Join(dir, "h")
	worker := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) {
		c.Role, c.WorkerHealthSocket = "worker", path
	}})
	readHealth := func() byte {
		c, err := net.DialTimeout("unix", path, 2*time.Second)
		if err != nil {
			return 2
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var reply [1]byte
		if _, err := c.Read(reply[:]); err != nil {
			return 2
		}
		return reply[0]
	}
	testutil.Eventually(t, 5*time.Second, "worker health on its own socket", func() bool { return readHealth() == 1 })
	tx, err := f.env.App.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), "LOCK TABLE deliveries IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	if readHealth() != 0 {
		t.Fatal("worker reported ready while it could not access deliveries")
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, 5*time.Second, "worker health after database access is restored", func() bool { return readHealth() == 1 })
	worker.Stop()
	if readHealth() != 2 {
		t.Fatal("the stopped worker's process socket is still serving")
	}
}
