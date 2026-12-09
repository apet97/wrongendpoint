package client

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestCapabilityClientSuppressesRedirectsAndAmbientSession(t *testing.T) {
	var forwarded, original atomic.Int32
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { forwarded.Add(1); w.WriteHeader(204) }))
	defer next.Close()
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		original.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") == "" || r.Header.Get("Authorization") == "Bearer workspace" {
			t.Error("wrong credential on capability request")
		}
		http.Redirect(w, r, next.URL, http.StatusTemporaryRedirect)
	}))
	defer base.Close()
	c := New(base.URL, "workspace")
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(base.URL)
	jar.SetCookies(u, []*http.Cookie{{Name: "we_session", Value: "ambient", Path: "/"}})
	c.HTTP.Jar = jar
	_, _ = c.ConnectTunnel(t.Context(), "id", "enrollment", nil)
	_, _ = c.PollTunnel(t.Context(), "id", api.TunnelLease{Token: "agent"})
	_ = c.ReportTunnel(t.Context(), "id", api.TunnelLease{Token: "agent"}, "job", api.TunnelResult{})
	_, _ = c.SubscriberPortal(t.Context(), "portal")
	if original.Load() != 4 || forwarded.Load() != 0 || c.HTTP.Jar != jar || c.HTTP.CheckRedirect != nil || c.Token != "workspace" {
		t.Fatal("capability requests escaped or changed the caller's client")
	}
}
