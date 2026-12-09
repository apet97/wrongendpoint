package integration

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestTypeScriptSDK(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the TypeScript test suite")
	}
	sdkDir, _ := filepath.Abs("../../sdk/typescript")
	if _, err := os.Stat(filepath.Join(sdkDir, "node_modules")); err != nil {
		t.Skip("SDK dependencies are not installed; run `pnpm install`")
	}
	pnpm, err := exec.LookPath("pnpm")
	if err != nil {
		t.Skip("pnpm is not installed")
	}
	f := newFixture(t, testutil.Options{})
	token := f.c.Post("/tokens", map[string]any{"name": "sdk", "scopes": []string{"*"}}).Want(201).Str("secret")
	cmd := exec.Command(pnpm, "exec", "vitest", "run", "test/integration.test.ts")
	cmd.Dir = sdkDir
	cmd.Env = append(os.Environ(), "WRONGENDPOINT_TEST_URL="+f.env.BaseURL, "WRONGENDPOINT_TEST_TOKEN="+token)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("SDK integration tests failed: %v\n%s", err, out)
	}
	t.Logf("%s", out[max(0, len(out)-400):])
}

func TestRecordingProxySDKSeparateOrigins(t *testing.T) {
	sdkDir, _ := filepath.Abs("../../sdk/typescript")
	if _, err := os.Stat(filepath.Join(sdkDir, "node_modules")); err != nil {
		t.Fatal("SDK dependencies must be installed for the separate-origin proxy regression")
	}
	var backend atomic.Pointer[httputil.ReverseProxy]
	ingest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend.Load().ServeHTTP(w, r)
	}))
	defer ingest.Close()
	ingestURL, _ := url.Parse(ingest.URL)
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.IngestBaseURL = ingestURL }})
	appURL, _ := url.Parse(f.env.BaseURL)
	backend.Store(httputil.NewSingleHostReverseProxy(appURL))
	var primary, mirrored atomic.Int32
	dest, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		primary.Add(1)
		w.Header().Set("X-Receiver-Result", "binary")
		w.WriteHeader(418)
		_, _ = io.Copy(w, r.Body)
	})
	shadow, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		mirrored.Add(1)
		w.WriteHeader(204)
	})
	route := createProxy(f, api.ProxySettings{DestinationID: dest, ShadowDestinationID: shadow})
	token := proxyToken(f, "proxy:forward", "proxy:raw", "proxy:read", "proxy:mirror", "proxy:mutate")
	cmd := exec.CommandContext(t.Context(), "pnpm", "exec", "vitest", "run", "test/proxy-live.test.ts")
	cmd.Dir = sdkDir
	cmd.Env = append(os.Environ(), "WRONGENDPOINT_TEST_URL="+f.env.BaseURL, "WRONGENDPOINT_TEST_INGEST_URL="+ingest.URL,
		"WRONGENDPOINT_TEST_TOKEN="+token, "WRONGENDPOINT_TEST_PROXY_ROUTE="+route.Str("id"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("separate-origin SDK test failed: %v\n%s", err, out)
	}
	if primary.Load() != 2 || mirrored.Load() != 1 {
		t.Fatal("SDK replay or explicit shadow did not respect the physical send boundary")
	}
}
