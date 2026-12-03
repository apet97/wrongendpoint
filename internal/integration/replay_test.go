package integration

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/testutil"
)

func TestReplaySemantics(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	primary, other := newSink(t), newSink(t)
	epID, epURL := f.endpoint(nil)
	destPrimary := f.destination("primary", primary.URL, nil)
	destOther := f.destination("other", other.URL+"/replayed", nil)
	f.route(epID, []string{destPrimary}, map[string]any{"transform": map[string]any{"set_headers": map[string]string{"X-Routed": "1"}}})

	original := `{"order":1,"total":100}`
	_, eventID := send(t, epURL, original, map[string]string{"X-Source": "orig"})
	first := f.waitDeliveries("&event_id="+eventID, "succeeded", 1, 10*time.Second)[0]

	// Preview: nothing is sent or stored.
	pre := f.c.Post("/replays/preview", map[string]any{"event_ids": []string{eventID}}).Want(200).Map()
	if pre["delivery_count"] != float64(1) || pre["requires_confirmation"] != false || primary.Count() != 1 {
		t.Fatalf("preview: %v (requests %d)", pre, primary.Count())
	}
	item := pre["items"].([]any)[0].(map[string]any)
	if item["destination_name"] != "primary" || item["request"].(map[string]any)["url"] != primary.URL {
		t.Fatalf("preview item: %v", item)
	}

	// 1. Replay through the current routes: a NEW delivery for the SAME event.
	r1 := f.c.Post("/replays", map[string]any{"event_ids": []string{eventID}, "note": "after fix"}).Want(201).Map()
	if r1["kind"] != "events" || r1["target"] != "routes" || r1["delivery_count"] != float64(1) || r1["modified"] != false || r1["actor_label"] != "owner@example.com" {
		t.Fatalf("replay record: %v", r1)
	}
	d1 := f.waitDeliveries("&replay_id="+r1["id"].(string), "succeeded", 1, 10*time.Second)[0]
	if d1["id"] == first["id"] || d1["event_id"] != eventID || d1["trigger"] != "replay" || d1["attempt_count"] != float64(1) {
		t.Fatalf("a replay must create a new delivery of the same event: %v", d1)
	}
	if first["trigger"] != "route" {
		t.Fatalf("original delivery trigger: %v", first["trigger"])
	}
	reqs := primary.Requests()
	if len(reqs) != 2 || string(reqs[1].Body) != original || reqs[1].Header.Get("X-Routed") != "1" || reqs[1].DeliveryID == reqs[0].DeliveryID {
		t.Fatalf("replayed request must equal the original with a new delivery id: %+v", reqs)
	}

	// 2. Replay to another destination with explicit edits.
	edited := `{"order":1,"total":999}`
	r2 := f.c.Post("/replays", map[string]any{"event_ids": []string{eventID}, "target": "destination", "destination_id": destOther,
		"modifications": map[string]any{"method": "PUT", "body": edited, "set_headers": []map[string]string{{"name": "X-Source", "value": "edited"}, {"name": "X-New", "value": "1"}},
			"remove_headers": []string{"User-Agent"}}}).Want(201).Map()
	if r2["modified"] != true || r2["target"] != "destination" || r2["modifications"].(map[string]any)["body"] != edited {
		t.Fatalf("replay with edits: %v", r2)
	}
	d2 := f.waitDeliveries("&replay_id="+r2["id"].(string), "succeeded", 1, 10*time.Second)[0]
	if d2["modified"] != true || d2["destination_id"] != destOther {
		t.Fatalf("edited delivery: %v", d2)
	}
	got := other.Requests()[0]
	if got.Method != "PUT" || string(got.Body) != edited || got.Header.Get("X-Source") != "edited" || got.Header.Get("X-New") != "1" || got.Path != "/replayed" {
		t.Fatalf("edited request: %s %s %v", got.Method, got.Body, got.Header)
	}
	if got.Header.Get("X-Routed") != "" {
		t.Fatal("a direct replay must not apply route transformations")
	}
	// The original event record is immutable.
	ev := f.c.Get("/events/" + eventID).Want(200).Map()
	if ev["body"].(map[string]any)["data"] != original || ev["method"] != "POST" {
		t.Fatalf("the original event was modified: %v", ev["body"])
	}
	// The rendered request of the edited delivery is inspectable.
	rendered := f.c.Get("/deliveries/" + d2["id"].(string) + "/request").Want(200).Map()
	if rendered["body"].(map[string]any)["data"] != edited || rendered["body_modified"] != true {
		t.Fatalf("delivery request preview: %v", rendered)
	}

	// 3. Replay a delivery: new delivery, same destination and request, provenance kept.
	r3 := f.c.Post("/replays", map[string]any{"delivery_ids": []string{d2["id"].(string)}}).Want(201).Map()
	d3 := f.waitDeliveries("&replay_id="+r3["id"].(string), "succeeded", 1, 10*time.Second)[0]
	if d3["source_delivery_id"] != d2["id"] || d3["id"] == d2["id"] || r3["kind"] != "deliveries" || r3["target"] != "original" {
		t.Fatalf("delivery replay provenance: %v", d3)
	}
	if reqs := other.Requests(); len(reqs) != 2 || string(reqs[1].Body) != edited || reqs[1].Method != "PUT" {
		t.Fatalf("a replayed delivery repeats the request it was created with: %+v", reqs)
	}

	// 4. Replay history.
	history := f.c.Get("/replays").Want(200).Items()
	if len(history) != 3 || history[0]["id"] != r3["id"] {
		t.Fatalf("history: %d", len(history))
	}
	f.c.Get("/replays/" + r1["id"].(string)).Want(200)
	if n := len(f.deliveries("&event_id=" + eventID)); n != 4 {
		t.Fatalf("the event must now have 4 deliveries, got %d", n)
	}

	// Validation.
	f.c.Post("/replays", map[string]any{}).Want(422)
	f.c.Post("/replays", map[string]any{"event_ids": []string{eventID}, "delivery_ids": []string{d1["id"].(string)}}).Want(422)
	f.c.Post("/replays", map[string]any{"event_ids": []string{eventID, eventID}}).Want(422)
	f.c.Post("/replays", map[string]any{"event_ids": []string{eventID}, "target": "destination"}).Want(422)
	f.c.Post("/replays", map[string]any{"event_ids": []string{"01900000-0000-7000-8000-000000000000"}}).Want(404)
	f.c.Post("/replays", map[string]any{"event_ids": []string{eventID}, "modifications": map[string]any{"set_headers": []map[string]string{{"name": "Host", "value": "evil"}}}}).Want(422)
	// A viewer cannot replay.
	viewer := invite(t, f.env, f.c, "viewer@example.com", "viewer")
	viewer.Post("/replays", map[string]any{"event_ids": []string{eventID}}).Want(403)
	viewer.Get("/replays").Want(200)
	tok := f.c.Post("/tokens", map[string]any{"name": "no-replay", "scopes": []string{"events:read", "deliveries:write"}}).Want(201).Str("secret")
	f.c.WithToken(tok).Post("/replays", map[string]any{"event_ids": []string{eventID}}).Want(403)
}

func TestBulkReplayRequiresConfirmationAndRespectsDestinationState(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	epID, epURL := f.endpoint(nil)
	dest := f.destination("d", sink.URL, map[string]any{"max_concurrency": 2})
	matching := f.route(epID, []string{dest}, map[string]any{"filter": map[string]any{"body": []map[string]any{{"name": "kind", "op": "equals", "value": "keep"}}}})
	var all, keep []string
	for i := 0; i < 40; i++ {
		kind := "keep"
		if i%4 == 0 {
			kind = "skip"
		}
		_, id := send(t, epURL, fmt.Sprintf(`{"kind":"%s","i":%d}`, kind, i), nil)
		all = append(all, id)
		if kind == "keep" {
			keep = append(keep, id)
		}
	}
	f.waitDeliveries("", "succeeded", 30, 15*time.Second)
	base := sink.Count()

	// Modifications are refused for bulk replays.
	f.c.Post("/replays", map[string]any{"event_ids": all, "modifications": map[string]any{"body": "{}"}}).Want(422)
	// Preview: only events that match a route produce deliveries; the rest are listed as skipped.
	pre := f.c.Post("/replays/preview", map[string]any{"event_ids": all}).Want(200).Map()
	if pre["event_count"] != float64(40) || pre["delivery_count"] != float64(30) || pre["requires_confirmation"] != true {
		t.Fatalf("bulk preview: events %v deliveries %v confirm %v", pre["event_count"], pre["delivery_count"], pre["requires_confirmation"])
	}
	skipped := 0
	for _, it := range pre["items"].([]any) {
		if it.(map[string]any)["skipped"] != nil && it.(map[string]any)["skipped"] != "" {
			skipped++
		}
	}
	if skipped != 10 {
		t.Fatalf("want 10 skipped items, got %d", skipped)
	}
	// Without confirmation a large replay is refused and nothing is scheduled.
	if code := f.c.Post("/replays", map[string]any{"event_ids": all}).Want(409).Code(); code != "confirmation_required" {
		t.Fatalf("confirmation: %s", code)
	}
	if n := len(f.c.Get("/replays").Want(200).Items()); n != 0 {
		t.Fatal("an unconfirmed replay must not be recorded")
	}
	// Paused destination: the confirmed replay queues but does not send.
	f.c.Patch("/destinations/"+dest, map[string]any{"paused": true}).Want(200)
	r := f.c.Post("/replays", map[string]any{"event_ids": all, "confirm": true}).Want(201).Map()
	if r["delivery_count"] != float64(30) || r["event_count"] != float64(40) {
		t.Fatalf("bulk replay: %v", r)
	}
	time.Sleep(400 * time.Millisecond)
	if sink.Count() != base {
		t.Fatal("replays must respect a paused destination")
	}
	f.c.Patch("/destinations/"+dest, map[string]any{"paused": false}).Want(200)
	f.waitDeliveries("&replay_id="+r["id"].(string), "succeeded", 30, 15*time.Second)
	if sink.maxInFlight.Load() > 2 {
		t.Fatalf("replays must respect the destination concurrency limit, saw %d", sink.maxInFlight.Load())
	}
	// Replaying only failed (dead) deliveries.
	sink.Handle = func(int, received) (int, string, time.Duration) { return 500, "down", 0 }
	_, failing := send(t, epURL, `{"kind":"keep","fail":true}`, nil)
	dead := f.waitDeliveries("&event_id="+failing, "dead", 1, 10*time.Second)[0]
	sink.Handle = nil
	rr := f.c.Post("/replays", map[string]any{"delivery_ids": []string{dead["id"].(string)}}).Want(201).Map()
	nd := f.waitDeliveries("&replay_id="+rr["id"].(string), "succeeded", 1, 10*time.Second)[0]
	if nd["source_delivery_id"] != dead["id"] {
		t.Fatalf("failed-delivery replay provenance: %v", nd)
	}
	if still := f.c.Get("/deliveries/" + dead["id"].(string)).Want(200).Map(); still["status"] != "dead" {
		t.Fatal("replaying a dead delivery must not change the original delivery")
	}

	// A route that no longer matches produces nothing; archived destinations refuse replays.
	f.c.Patch("/routes/"+matching, map[string]any{"enabled": false}).Want(200)
	if code := f.c.Post("/replays", map[string]any{"event_ids": keep[:2]}).Want(422).Code(); code != "nothing_to_replay" {
		t.Fatalf("no matching route: %s", code)
	}
	f.c.Patch("/destinations/"+dest, map[string]any{"archived": true}).Want(200)
	if code := f.c.Post("/replays", map[string]any{"event_ids": keep[:1], "target": "destination", "destination_id": dest}).Want(409).Code(); code != "destination_unusable" {
		t.Fatalf("archived destination: %s", code)
	}
	if code := f.c.Post("/deliveries/"+dead["id"].(string)+"/retry", nil).Want(409).Code(); code != "destination_unusable" {
		t.Fatalf("retry to archived destination: %s", code)
	}
	_ = json.Marshal
	_ = strings.Contains
}

func TestRoutePreviewAndRoutingRules(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	epID, epURL := f.endpoint(nil)
	dest := f.destination("d", sink.URL+"/base", map[string]any{"auth": map[string]any{"type": "header", "header": "X-Api-Key", "value": "destination-key-1234"}})
	_, eventID := send(t, epURL+"/v1/hook?a=1", `{"type":"invoice.paid","amount":120,"customer":{"id":"c1"}}`, map[string]string{"X-Kind": "billing"})

	// Dry run of an unsaved route.
	pre := f.c.Post("/routes/preview", map[string]any{"event_id": eventID, "destination_id": dest,
		"filter":    map[string]any{"methods": []string{"POST"}, "headers": []map[string]any{{"name": "X-Kind", "op": "equals", "value": "billing"}}, "expression": "body.amount >= 100"},
		"transform": map[string]any{"forward_path": true, "forward_query": true, "set_headers": map[string]string{"X-Customer": "{{ body.customer.id }}"}, "body_template": map[string]any{"kind": "{{ body.type }}", "cents": "{{ body.amount * 100 }}"}}}).Want(200).Map()
	if pre["matched"] != true || len(pre["steps"].([]any)) != 3 {
		t.Fatalf("preview: %v", pre)
	}
	req := pre["request"].(map[string]any)
	if req["url"] != sink.URL+"/base/v1/hook?a=1" || req["body"].(map[string]any)["data"] != `{"cents":12000,"kind":"invoice.paid"}` || req["body_modified"] != true {
		t.Fatalf("rendered request: %v", req)
	}
	raw, _ := json.Marshal(req["headers"])
	if strings.Contains(string(raw), "destination-key-1234") || !strings.Contains(string(raw), `"X-Customer","value":"c1"`) {
		t.Fatalf("preview headers must mask credentials: %s", raw)
	}
	if sink.Count() != 0 {
		t.Fatal("a preview must not send anything")
	}
	// A non-matching filter explains why.
	miss := f.c.Post("/routes/preview", map[string]any{"event_id": eventID, "filter": map[string]any{"expression": "body.amount > 1000", "methods": []string{"GET"}}}).Want(200).Map()
	if miss["matched"] != false || miss["request"] != nil {
		t.Fatalf("non-matching preview: %v", miss)
	}
	for _, s := range miss["steps"].([]any) {
		if s.(map[string]any)["matched"] != false {
			t.Fatalf("every step should be reported as not matched: %v", s)
		}
	}
	// A transformation that fails at run time is reported, not hidden.
	broken := f.c.Post("/routes/preview", map[string]any{"event_id": eventID, "destination_id": dest, "transform": map[string]any{"body_expression": "body.missing.field"}}).Want(200).Map()
	if broken["error"] == nil || broken["error"] == "" {
		t.Fatalf("transform error must be reported: %v", broken)
	}
	// Invalid rules are rejected when saved.
	for name, body := range map[string]map[string]any{
		"bad expression":   {"filter": map[string]any{"expression": "1 +"}},
		"non-bool":         {"filter": map[string]any{"expression": "'x'"}},
		"bad regex":        {"filter": map[string]any{"headers": []map[string]any{{"name": "X", "op": "regex", "value": "("}}}},
		"bad transform":    {"transform": map[string]any{"body_expression": "nope("}},
		"forbidden header": {"transform": map[string]any{"set_headers": map[string]string{"Host": "x"}}},
	} {
		body["endpoint_id"], body["name"], body["destination_ids"] = epID, name, []string{dest}
		f.c.Post("/routes", body).Want(422)
	}
	f.c.Post("/routes", map[string]any{"endpoint_id": epID, "name": "x", "destination_ids": []string{}}).Want(422)

	// Conditional routing with several routes and destinations; disabled routes do not fire.
	second := newSink(t)
	dest2 := f.destination("d2", second.URL, nil)
	f.route(epID, []string{dest, dest2}, map[string]any{"name": "paid", "filter": map[string]any{"body": []map[string]any{{"name": "type", "op": "equals", "value": "invoice.paid"}}}})
	f.route(epID, []string{dest2}, map[string]any{"name": "big", "filter": map[string]any{"expression": "body.amount > 1000"}})
	off := f.route(epID, []string{dest2}, map[string]any{"name": "off", "enabled": false})
	_, small := send(t, epURL, `{"type":"invoice.paid","amount":5}`, nil)
	_, big := send(t, epURL, `{"type":"invoice.paid","amount":5000}`, nil)
	_, none := send(t, epURL, `{"type":"other","amount":1}`, nil)
	f.waitDeliveries("&event_id="+small, "succeeded", 2, 10*time.Second)
	f.waitDeliveries("&event_id="+big, "succeeded", 3, 10*time.Second)
	if n := len(f.deliveries("&event_id=" + none)); n != 0 {
		t.Fatalf("unmatched event must not be routed, got %d deliveries", n)
	}
	if ev := f.c.Get("/events/" + big).Want(200).Map(); ev["route_count"] != float64(3) {
		t.Fatalf("route_count: %v", ev["route_count"])
	}
	// A transform that fails at delivery time dead-letters with a clear error and no request.
	f.c.Patch("/routes/"+off, map[string]any{"enabled": true, "filter": map[string]any{"body": []map[string]any{{"name": "type", "op": "equals", "value": "broken"}}},
		"transform": map[string]any{"body_expression": "body.does.not.exist"}}).Want(200)
	before := second.Count()
	_, brokenEvent := send(t, epURL, `{"type":"broken"}`, nil)
	dead := f.waitDeliveries("&event_id="+brokenEvent, "dead", 1, 10*time.Second)[0]
	if dead["last_error_kind"] != "transform" || dead["attempt_count"] != float64(1) || second.Count() != before {
		t.Fatalf("transform failure: %v", dead)
	}
	// Destination health reflects outcomes.
	h := f.c.Get("/destinations/" + dest2).Want(200).Map()["health"].(map[string]any)
	if h["state"] != "degraded" || h["consecutive_failures"] != float64(1) || h["dead"] != float64(1) {
		t.Fatalf("health: %v", h)
	}
	if listed := f.deliveries("&status=dead&destination_id=" + dest2); len(listed) != 1 {
		t.Fatalf("dead-letter listing: %d", len(listed))
	}
}

// A route that forwards to its own endpoint cannot loop forever.
func TestForwardingLoopProtection(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	epID, epURL := f.endpoint(nil)
	self := f.destination("self", epURL, nil)
	f.route(epID, []string{self}, nil)
	send(t, epURL, `{"loop":true}`, nil)
	testutil.Eventually(t, 15*time.Second, "loop to be cut", func() bool {
		events := f.c.Get("/events?limit=200").Want(200).Items()
		for _, e := range events {
			if e["response_status"] == float64(508) {
				return true
			}
		}
		return false
	})
	time.Sleep(500 * time.Millisecond)
	events := f.c.Get("/events?limit=200").Want(200).Items()
	if len(events) != 6 {
		t.Fatalf("the loop must stop after 5 hops (6 events), got %d", len(events))
	}
}
