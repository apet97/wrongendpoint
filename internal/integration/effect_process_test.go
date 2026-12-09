//go:build unix

package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestNonEventEffectProcessLossPreservesAmbiguity(t *testing.T) {
	if testing.Short() {
		t.Skip("launches and kills the server binary")
	}
	f := newFixture(t, testutil.Options{DetachedRuntime: true, Config: func(c *testutilConfig) { c.Role = "api"; c.DestinationVerification = "required" }})
	var code atomic.Value
	var sends atomic.Int32
	accepted := make(chan string, 1)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", code.Load().(string))
			w.WriteHeader(204)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if sends.Add(1) == 1 {
			accepted <- r.Header.Get("X-Wrongendpoint-Effect-Id")
		}
		<-r.Context().Done()
	}))
	defer sink.Close()
	dest := f.destination("crash receiver", sink.URL, map[string]any{"timeout_ms": 15000})
	pd := "/destinations/" + dest
	code.Store(f.c.Get(pd).Want(200).Str("verification_code"))
	f.c.Post(pd+"/verify", nil).Want(200)
	env := f.c.Post("/environments", map[string]string{"name": "Crash test"}).Want(201).Str("id")
	ref := f.c.Post("/environment-secrets", map[string]any{"name": "Crash credential", "environment_id": env,
		"auth": map[string]string{"type": "bearer", "token": "fixture-crash-secret"}}).Want(201).Str("id")
	profile := f.c.Post("/auth-profiles", map[string]any{"name": "Crash test", "origin": sink.URL, "environment_id": env, "secret_id": ref, "secret_revision": 1}).Want(201).Str("id")
	token := f.c.Post("/tokens", map[string]any{"name": "crash sender", "scopes": []string{"auth-profiles:use", "destinations:write"}}).Want(201).Str("secret")

	dir := t.TempDir()
	bin := filepath.Join(dir, "wrongendpoint-server")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/wrongendpoint-server").CombinedOutput(); err != nil {
		t.Fatalf("build fixture server: %v %s", err, out)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	file, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	base := "http://" + listener.Addr().String()
	proc := exec.CommandContext(t.Context(), bin, "serve", "-listen-fd=3")
	proc.ExtraFiles = []*os.File{file}
	proc.Env = append(os.Environ(), "WE_ROLE=api", "WE_DATABASE_URL="+f.env.DBURL, "WE_LISTEN_ADDR="+listener.Addr().String(),
		"WE_CONTINUITY_DIRECTORY="+f.env.Cfg.ContinuityDirectory,
		"WE_BASE_URL="+base, "WE_INGEST_BASE_URL="+base, "WE_OUTBOUND_MODE=trusted", "WE_DESTINATION_VERIFICATION=required",
		"WE_SECRET_KEY=KioqKioqKioqKioqKioqKioqKioqKioqKioqKioqKio=", "WE_LOG_LEVEL=warn")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = proc.Process.Kill()
			_ = proc.Wait()
		}
	}()
	httpClient := &http.Client{Timeout: 20 * time.Second}
	testutil.Eventually(t, 12*time.Second, "detached API started", func() bool {
		resp, err := httpClient.Get(base + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	path := "/auth-profiles/" + profile + "/test-destination"
	key := "profile-crash-fixture-operation"
	req, err := http.NewRequestWithContext(context.Background(), "POST", base+"/api/v1"+path,
		bytes.NewReader([]byte(fmt.Sprintf(`{"destination_id":%q,"revision":1}`, dest))))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("X-Wrongendpoint-Workspace", f.c.Workspace)
	done := make(chan error, 1)
	go func() {
		resp, err := httpClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	var effect string
	select {
	case effect = <-accepted:
	case err := <-done:
		t.Fatalf("API returned before the receiver accepted: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("receiver did not observe the effect")
	}
	if effect == "" {
		t.Fatal("receiver did not get the effect identity")
	}
	if err := proc.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = proc.Wait()
	stopped = true
	if err := <-done; err == nil {
		t.Fatal("killed API acknowledged the request")
	}
	sqlExec(f, `UPDATE deliveries SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, effect)
	if reaped, err := f.env.App.Store.ReapExpiredLeases(t.Context(), 10); err != nil || len(reaped) != 1 || reaped[0].Status != "held" {
		t.Fatalf("lost claimed effect was not held: %v %v", reaped, err)
	}
	retry := f.c.WithToken(token)
	retry.Headers = map[string]string{"Idempotency-Key": key}
	res := retry.Post(path, map[string]any{"destination_id": dest, "revision": 1}).Want(200)
	if res.Str("id") != effect || res.Str("outcome") != "held" || sends.Load() != 1 {
		t.Fatal("a replacement API repeated the possibly accepted request")
	}
}
