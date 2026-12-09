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

func sdkTestTools(t *testing.T) (dir, pnpm string) {
	t.Helper()
	if testing.Short() {
		t.Skip("runs the TypeScript test suite")
	}
	missing := func(message string) {
		t.Helper()
		if os.Getenv("WE_REQUIRE_SDK_TESTS") == "1" {
			t.Fatal(message)
		}
		t.Skip(message)
	}
	dir, err := filepath.Abs("../../sdk/typescript")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "vitest", "package.json")); err != nil {
		missing("SDK dependencies are not installed; run `pnpm install`")
	}
	pnpm, err = exec.LookPath("pnpm")
	if err != nil {
		missing("pnpm is not installed")
	}
	return dir, pnpm
}

func TestTypeScriptSDK(t *testing.T) {
	sdkDir, pnpm := sdkTestTools(t)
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
	sdkDir, pnpm := sdkTestTools(t)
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
		if r.Header.Get("X-Test-Response") == "json" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `["receiver",42]`)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			data, err := io.ReadAll(r.Body)
			if err != nil || len(data) != 0 {
				t.Error("a body reached the receiver for a bodyless request")
			}
			w.Header().Set("X-Receiver-Result", r.Method)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("X-Receiver-Result", "binary")
		w.WriteHeader(418)
		_, _ = io.Copy(w, r.Body)
	})
	shadow, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		mirrored.Add(1)
		w.WriteHeader(204)
	})
	route := createProxy(f, api.ProxySettings{DestinationID: dest, ShadowDestinationID: shadow})
	get := createProxy(f, api.ProxySettings{Method: http.MethodGet, DestinationID: dest})
	head := createProxy(f, api.ProxySettings{Method: http.MethodHead, DestinationID: dest})
	token := proxyToken(f, "proxy:forward", "proxy:raw", "proxy:read", "proxy:mirror", "proxy:mutate")
	cmd := exec.CommandContext(t.Context(), pnpm, "exec", "vitest", "run", "test/proxy-live.test.ts")
	cmd.Dir = sdkDir
	cmd.Env = append(os.Environ(), "WRONGENDPOINT_TEST_URL="+f.env.BaseURL, "WRONGENDPOINT_TEST_INGEST_URL="+ingest.URL,
		"WRONGENDPOINT_TEST_TOKEN="+token, "WRONGENDPOINT_TEST_PROXY_ROUTE="+route.Str("id"),
		"WRONGENDPOINT_TEST_PROXY_GET="+get.Str("id"), "WRONGENDPOINT_TEST_PROXY_HEAD="+head.Str("id"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("separate-origin SDK test failed: %v\n%s", err, out)
	}
	if primary.Load() != 5 || mirrored.Load() != 1 {
		t.Fatal("SDK replay or explicit shadow did not respect the physical send boundary")
	}
}
