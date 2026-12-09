package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestAgentBindingRejectsBridgeAndStaleGrant(t *testing.T) {
	var read atomic.Int32
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read.Add(1)
		w.WriteHeader(204)
	}))
	defer secondary.Close()
	t.Setenv("HTTP_PROXY", secondary.URL)
	t.Setenv("HTTPS_PROXY", secondary.URL)
	var requests atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.URL.RequestURI() != "/bound" || string(body) != "approved" || r.Method != http.MethodPost || len(r.Header.Values("X-Approved")) != 2 {
			t.Error("unexpected local wire request")
		}
		http.Redirect(w, r, secondary.URL+"/unbound", http.StatusTemporaryRedirect)
	}))
	defer local.Close()
	b := api.TunnelConsent{ID: ids.New(), LocalURL: local.URL + "/bound", Method: "POST", SourceID: ids.New(), Action: "mirror", AllowedHeaders: []string{"X-Approved"}}
	consents := map[string]api.TunnelConsent{b.ID: b}
	req := api.TunnelDispatch{JobID: ids.New(), AttemptID: ids.New(), Binding: b, Generation: 9, Body: []byte("approved"), Headers: []api.Header{{Name: "X-Approved", Value: "a"}, {Name: "X-Approved", Value: "b"}}}
	for _, change := range []func(*api.TunnelDispatch){
		func(d *api.TunnelDispatch) { d.Generation-- },
		func(d *api.TunnelDispatch) { d.Binding.LocalURL = secondary.URL + "/bridge" },
		func(d *api.TunnelDispatch) { d.Binding.Method = "DELETE" },
		func(d *api.TunnelDispatch) { d.Binding.SourceID = ids.New() },
		func(d *api.TunnelDispatch) { d.ReturnEnvelope = ids.Token(32) },
		func(d *api.TunnelDispatch) {
			d.Headers = append(d.Headers, api.Header{Name: "Forwarded", Value: "for=127.0.0.1"})
		},
		func(d *api.TunnelDispatch) {
			d.Headers = append(d.Headers, api.Header{Name: "X-HTTP-Method-Override", Value: "DELETE"})
		},
		func(d *api.TunnelDispatch) { d.Binding.AllowedHeaders = []string{"X-Other"} },
	} {
		attempt := req
		change(&attempt)
		if result := dispatchTunnel(t.Context(), attempt, 9, consents, time.Now()); result.Outcome != "denied" {
			t.Fatal(result.Outcome)
		}
	}
	if result := dispatchTunnel(t.Context(), req, 9, consents, time.Now().Add(-6*time.Second)); result.Outcome != "denied" {
		t.Fatal(result.Outcome)
	}
	if requests.Load() != 0 || read.Load() != 0 {
		t.Fatal("a stale or unbound request reached a receiver")
	}
	res := dispatchTunnel(t.Context(), req, 9, consents, time.Now())
	if res.ResponseStatus != 307 || requests.Load() != 1 || read.Load() != 0 {
		t.Fatal("the agent substituted the destination or followed a redirect")
	}
}
