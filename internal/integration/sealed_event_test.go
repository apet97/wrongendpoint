package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"strings"
	"testing"
	"time"
)

func TestSealedEventsReadDeliverExportAndSearch(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "sealed-admin@example.org", "admin")
	admin.Patch("/workspace", map[string]bool{"encrypt_events": true}).Want(403)
	ep, epURL := f.endpoint(nil)
	sink := newSink(t)
	dest := f.destination("sealed sink", sink.URL, nil)
	f.route(ep, []string{dest}, nil)
	_, plain := send(t, epURL+"/plain", "plain-search-token", nil)
	set := func(v bool) {
		t.Helper()
		r := f.c.Patch("/workspace", map[string]bool{"encrypt_events": v}).Want(200)
		if r.Map()["encrypt_events"] != v {
			t.Fatal("workspace setting not saved")
		}
	}
	set(true)
	body := []byte("\x00\xfeprivate-body-marker")
	status, id := send(t, epURL+"/Searchable-Path?search=private-query-marker", string(body), map[string]string{"X-Label": "private-header-marker", "Authorization": "private-auth-marker", "User-Agent": "private-agent-marker"})
	if status != 200 {
		t.Fatalf("capture status %d", status)
	}
	f.waitDeliveries("&event_id="+id, "succeeded", 1, 8*time.Second)
	found := false
	for _, r := range sink.Requests() {
		if bytes.Equal(r.Body, body) && r.Header.Get("X-Label") == "private-header-marker" {
			found = true
		}
	}
	if !found {
		t.Fatal("delivery did not receive original body and header")
	}
	ctx := context.Background()
	var row, search string
	var stored []byte
	var size int
	if err := f.env.App.Pool.QueryRow(ctx, `select to_jsonb(e)::text,search_text,body,body_size from events e where id=$1`, id).Scan(&row, &search, &stored, &size); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row, "private-") || bytes.Contains(stored, []byte("private-")) || search != f.env.Cfg.PublicSearchVersion()+"/searchable-path" || size != len(body) {
		t.Fatal("clear data or incorrect size in sealed row")
	}
	if n := len(f.c.Get("/events?q=private-").Want(200).Items()); n != 0 {
		t.Fatal("sealed fields are searchable")
	}
	if n := len(f.c.Get("/events?q=searchable-path").Want(200).Items()); n != 1 {
		t.Fatal("path should be searchable")
	}
	if n := len(f.c.Get("/events?q=plain-search-token").Want(200).Items()); n != 1 {
		t.Fatal("preexisting event lost its index")
	}
	list := f.c.Get("/events?fields=id,query,payload_sealed&q=searchable-path").Want(200).Items()[0]
	if list["query"] != "search=private-query-marker" || list["payload_sealed"] != true {
		t.Fatal("sealed summary did not round trip")
	}
	if !bytes.Equal(f.c.Get("/events/"+id+"/body").Want(200).Raw, body) {
		t.Fatal("original bytes changed")
	}
	display := f.c.Get("/events/" + id).Want(200)
	if strings.Contains(string(display.Raw), "private-auth-marker") {
		t.Fatal("decryption bypassed display masking")
	}
	export := string(f.c.Get("/export?type=events").Want(200).Raw)
	if !strings.Contains(export, "private-auth-marker") || !strings.Contains(export, base64.StdEncoding.EncodeToString(body)) || !strings.Contains(export, `"complete":true`) {
		t.Fatal("export did not decrypt completely")
	}
	set(false)
	_, unsealed := send(t, epURL, "new-clear-event", nil)
	if f.c.Get("/events/" + unsealed).Want(200).Map()["payload_sealed"] != false || f.c.Get("/events/" + plain).Want(200).Map()["payload_sealed"] != false {
		t.Fatal("non-retroactive setting changed old or later events")
	}
	set(true)
	_, other := send(t, epURL, "other-sealed", nil)
	if _, err := f.env.App.Pool.Exec(ctx, `update events set sealed_details=(select sealed_details from events where id=$1) where id=$2`, other, id); err != nil {
		t.Fatal(err)
	}
	f.c.Get("/events/" + id).Want(500)
}
