//go:build unix

package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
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
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestConnectorWireRetryAfterProcessLoss(t *testing.T) {
	if testing.Short() {
		t.Skip("launches a detached API fixture")
	}
	f := connectorTestWithOptions(t, testutil.Options{DetachedRuntime: true})
	var sends atomic.Int32
	accepted := make(chan struct{}, 1)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if sends.Add(1) == 1 {
			accepted <- struct{}{}
		}
		<-r.Context().Done()
	}))
	defer sink.Close()
	b := f.binding("http.post", sink.URL)
	f.c.Post("/connectors", f.proof(b)).Want(201)
	token := f.c.Post("/tokens", map[string]any{"name": "worker-loss runner", "scopes": []string{
		"connectors:read", "connectors:invoke", "connectors:http",
	}}).Want(201).Str("secret")

	bin := filepath.Join(t.TempDir(), "wrongendpoint-server")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/wrongendpoint-server").CombinedOutput(); err != nil {
		t.Fatalf("build detached API: %v %s", err, out)
	}
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	file, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	base := "http://" + ln.Addr().String()
	cmd := exec.CommandContext(t.Context(), bin, "serve", "-listen-fd=3")
	cmd.ExtraFiles = []*os.File{file}
	cmd.Env = append(os.Environ(), "WE_ROLE=api", "WE_DATABASE_URL="+f.env.DBURL, "WE_LISTEN_ADDR="+ln.Addr().String(),
		"WE_CONTINUITY_DIRECTORY="+f.env.Cfg.ContinuityDirectory,
		"WE_BASE_URL="+base, "WE_INGEST_BASE_URL="+base, "WE_OUTBOUND_MODE=trusted", "WE_LOG_LEVEL=warn",
		"WE_DESTINATION_ATTESTATION_KEY="+base64.StdEncoding.EncodeToString(f.key.Public().(ed25519.PublicKey)),
		"WE_SECRET_KEY=KioqKioqKioqKioqKioqKioqKioqKioqKioqKioqKio=")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	httpClient := &http.Client{Timeout: 15 * time.Second}
	testutil.Eventually(t, 12*time.Second, "detached connector API ready", func() bool {
		resp, err := httpClient.Get(base + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	in := api.ConnectorInput{Payload: textValue("accepted before program exits")}
	body, _ := json.Marshal(spec(b, in))
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/api/v1"+invocations(b), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", "detached-connector-test")
	done := make(chan error, 1)
	go func() {
		resp, err := httpClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-accepted:
	case <-done:
		t.Fatal("API returned before the receiver accepted")
	case <-time.After(10 * time.Second):
		t.Fatal("receiver did not accept a request")
	}
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := <-done; err == nil {
		t.Fatal("killed API returned an acknowledgement")
	}
	var id string
	if err := f.env.App.Pool.QueryRow(t.Context(), `UPDATE deliveries SET lease_expires_at=now()-interval '1 second'
		WHERE connector_id=$1 RETURNING id`, b.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, 3*time.Second, "reaper held the accepted invocation", func() bool {
		r, err := f.env.App.Store.ConnectorReceipt(t.Context(), f.c.Workspace, id)
		return err == nil && r.Status == "held"
	})
	again := f.c.WithToken(token)
	again.Headers = map[string]string{"Idempotency-Key": "detached-connector-test"}
	r := again.Post(invocations(b), spec(b, in)).Want(200)
	f.assertReceipt(b, r, "held")
	if r.Str("id") != id || sends.Load() != 1 {
		t.Fatal("recovery sent a second HTTP request")
	}
}
