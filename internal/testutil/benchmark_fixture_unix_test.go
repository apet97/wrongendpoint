//go:build unix

package testutil

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestFixtureBenchmarkEntryPoints(t *testing.T) {
	const password = "private-help-value"
	var requests atomic.Int64
	competitor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer competitor.Close()
	_, port, err := net.SplitHostPort(competitor.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".we-fixture-owner"), []byte("guard\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WE_FIXTURE_CONTAINER_ID", "")
	t.Setenv("WE_FIXTURE_API_PORT", port)
	t.Setenv("WE_FIXTURE_OUTPUT_DIR", dir)
	t.Setenv("WE_FIXTURE_OWNER", "guard")
	t.Setenv("WE_FIXTURE_DATABASE", "we_fixture_cli")
	t.Setenv("WE_TEST_DATABASE_URL", "postgres://fixture:"+password+"@127.0.0.1:1/we_fixture_cli?sslmode=disable")
	for _, tool := range []string{"chaos", "loadtest"} {
		t.Run(tool, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), tool)
			if err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../bench/cmd/"+tool).Run(); err != nil {
				t.Fatal(err)
			}
			for _, arg := range []string{"-h", "-invalid-option"} {
				output, err := exec.CommandContext(t.Context(), binary, arg).CombinedOutput()
				if (err == nil) != (arg == "-h") || !bytes.Contains(output, []byte("-db")) || bytes.Contains(output, []byte(password)) {
					t.Fatal("benchmark help or parse error exposed credentials or failed to show usage")
				}
			}
			output, err := exec.CommandContext(t.Context(), binary).CombinedOutput()
			if err == nil || !bytes.Contains(output, []byte("allocated listener port is occupied")) || requests.Load() != 0 {
				t.Fatal("benchmark did not reject the occupied allocation before making requests")
			}
		})
	}
}
