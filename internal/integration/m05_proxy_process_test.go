//go:build unix

package integration

import (
	"bytes"
	"crypto/ed25519"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestProxyPostAcceptCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("requires a separately launched API process")
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) {
		c.Role, c.DestinationVerification, c.EffectReceiptKey = "api", "required", pub
	}})
	accepted := make(chan http.Header, 4)
	var sends atomic.Int32
	destination, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		sends.Add(1)
		accepted <- r.Header.Clone()
		<-r.Context().Done()
	})
	route := createProxy(f, api.ProxySettings{DestinationID: destination})
	token := proxyToken(f, "proxy:forward", "proxy:raw")

	bin := filepath.Join(t.TempDir(), "wrongendpoint-server")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/wrongendpoint-server").CombinedOutput(); err != nil {
		t.Fatalf("build fixture API: %v %s", err, out)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fd, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	base := "http://" + listener.Addr().String()
	proc := exec.CommandContext(t.Context(), bin, "serve", "-listen-fd=3")
	proc.ExtraFiles = []*os.File{fd}
	proc.Env = append(os.Environ(), "WE_ROLE=api", "WE_DATABASE_URL="+f.env.DBURL, "WE_LISTEN_ADDR="+listener.Addr().String(),
		"WE_BASE_URL="+base, "WE_INGEST_BASE_URL="+base, "WE_OUTBOUND_MODE=trusted", "WE_DESTINATION_VERIFICATION=required",
		"WE_SECRET_KEY=KioqKioqKioqKioqKioqKioqKioqKioqKioqKioqKio=", "WE_LOG_LEVEL=warn")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if proc.ProcessState == nil {
			_ = proc.Process.Kill()
			_ = proc.Wait()
		}
	})
	client := &http.Client{Timeout: 20 * time.Second}
	testutil.Eventually(t, 12*time.Second, "subprocess proxy ready", func() bool {
		resp, err := client.Get(base + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	const key = "crash-after-acceptance"
	body := []byte("remote change")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/proxy/"+route.Str("id")+"/forward", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range proxyHeaders(token, key, "raw") {
		req.Header.Set(k, v)
	}
	req.Header.Set("X-Idempotency-Key", "untrusted replay claim")
	done := make(chan error, 1)
	go func() {
		r, err := client.Do(req)
		if r != nil {
			r.Body.Close()
		}
		done <- err
	}()
	var wire http.Header
	select {
	case wire = <-accepted:
	case err := <-done:
		t.Fatalf("proxy completed before the external effect: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("independent receiver did not observe the physical send")
	}
	effect := wire.Get("X-Wrongendpoint-Effect-Id")
	if effect == "" || countRows(f, `SELECT count(*) FROM proxy_exchanges WHERE id=$1 AND upstream_state='pending'`, effect) != 1 {
		t.Fatal("receiver accepted before a durable pending exchange")
	}
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = proc.Wait()
	if err := <-done; err == nil {
		t.Fatal("the terminated API replied after the upstream acceptance")
	}
	sqlExec(f, `UPDATE deliveries SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, effect)
	reaped, err := f.env.App.Store.ReapExpiredLeases(t.Context(), 10)
	if err != nil || len(reaped) != 1 || reaped[0].Status != "held" {
		t.Fatalf("process loss did not hold the exchange: %v %v", reaped, err)
	}
	verifyHeldProxy(t, f, effect, wire, route.Str("url"), token, key, body, 1, &sends, priv)
}
