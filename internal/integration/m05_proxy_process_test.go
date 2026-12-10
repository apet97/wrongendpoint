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
	testProxyProcessLoss(t, false, false)
}

func TestProxyPostAcceptCrashAfterUpstreamSettlement(t *testing.T) {
	testProxyProcessLoss(t, true, false)
}

func TestProxyUnknownObservationAfterReceiverAcceptance(t *testing.T) {
	testProxyProcessLoss(t, false, true)
}

func TestProxyCustomerOpenAPIAfterRetainedSettlement(t *testing.T) {
	testProxyProcessLoss(t, true, true)
}

func testProxyProcessLoss(t *testing.T, settled, observeContract bool) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires a separately launched API process")
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{DetachedRuntime: true, Config: func(c *testutilConfig) {
		c.Role, c.DestinationVerification, c.EffectReceiptKey = "api", "required", pub
	}})
	accepted := make(chan http.Header, 4)
	var sends atomic.Int32
	destination, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		sends.Add(1)
		accepted <- r.Header.Clone()
		if settled {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "completed upstream")
			return
		}
		<-r.Context().Done()
	})
	route := createProxy(f, api.ProxySettings{DestinationID: destination, DelayMs: 2000})
	token := proxyToken(f, "proxy:forward", "proxy:raw", "proxy:mutate")
	var contract string
	if observeContract {
		contract = importCustomer(t, f, customerDocument("POST", "/exact", 202, "application/json"))
		bindCustomer(f, contract, "proxy", route.Str("id"))
	}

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
		"WE_CONTINUITY_DIRECTORY="+f.env.Cfg.ContinuityDirectory,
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
	options := []string{"raw"}
	if settled {
		options = append(options, "mutate")
	}
	for k, v := range proxyHeaders(token, key, options...) {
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
	if effect == "" {
		t.Fatal("receiver accepted before a durable exchange")
	}
	if settled {
		testutil.Eventually(t, 2*time.Second, "settlement before client observation", func() bool {
			return countRows(f, `SELECT count(*) FROM proxy_exchanges x JOIN deliveries d USING(workspace_id,id)
				WHERE x.id=$1 AND x.upstream_state='complete' AND x.client_state='pending' AND d.completed_at IS NOT NULL`, effect) == 1
		})
	} else if countRows(f, `SELECT count(*) FROM proxy_exchanges WHERE id=$1 AND upstream_state='pending'`, effect) != 1 {
		t.Fatal("receiver accepted before a durable pending exchange")
	}
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = proc.Wait()
	if err := <-done; err == nil {
		t.Fatal("the terminated API replied after the upstream acceptance")
	}
	checkFinding := func(want string) {
		t.Helper()
		if contract == "" {
			return
		}
		worker := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
		for range 3 {
			worker.App.Notifier.EventCommitted(f.c.Workspace, effect)
		}
		rows := contractHistory(f, contract, "proxy", 2)
		finding := findObservation(t, rows, effect, "response").Finding
		if finding.Outcome != want || sends.Load() != 1 {
			t.Fatalf("recovery produced %+v after %d remote effects", finding, sends.Load())
		}
		if n := countRows(f, "SELECT count(*) FROM customer_contract_observations WHERE evidence_id=$1 AND direction='response'", effect); n != 1 {
			t.Fatal(n)
		}
	}
	if settled {
		checkFinding("violation")
		sqlExec(f, `UPDATE proxy_exchanges SET expires_at=now()-interval '1 hour' WHERE id=$1`, effect)
		sqlExec(f, `UPDATE deliveries SET completed_at=now()-interval '25 hours' WHERE id=$1`, effect)
		sqlExec(f, `UPDATE idempotency_keys SET created_at=now()-interval '25 hours',finished_at=now()-interval '25 hours' WHERE effect_id=$1`, effect)
		if _, err := f.env.App.Store.Housekeeping(t.Context(), 72*time.Hour, 72*time.Hour); err != nil {
			t.Fatal(err)
		}
		f.c.Post("/proxy/exchanges/"+effect+"/reveal", nil).Want(404)
		headers := proxyHeaders(token, key, options...)
		retry, _ := raw(t, "POST", route.Str("url"), body, headers)
		conflict, _ := raw(t, "POST", route.Str("url"), []byte("changed"), headers)
		if retry.StatusCode != 202 || proxyOperation(retry) != effect || conflict.StatusCode != 409 || sends.Load() != 1 ||
			countRows(f, `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1 AND transmission_reserved_at IS NOT NULL`, effect) != 1 {
			t.Fatal("cleanup allowed a second send after losing the client response")
		}
		return
	}
	sqlExec(f, `UPDATE deliveries SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, effect)
	reaped, err := f.env.App.Store.ReapExpiredLeases(t.Context(), 10)
	if err != nil || len(reaped) != 1 || reaped[0].Status != "held" {
		t.Fatalf("process loss did not hold the exchange: %v %v", reaped, err)
	}
	checkFinding("indeterminate")
	verifyHeldProxy(t, f, effect, wire, route.Str("url"), token, key, body, 1, &sends, priv)
}
