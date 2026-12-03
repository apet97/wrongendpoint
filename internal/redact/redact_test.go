package redact

import (
	"strings"
	"testing"

	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

func TestHeaders(t *testing.T) {
	in := []api.Header{{Name: "authorization", Value: "Bearer abc"}, {Name: "Cookie", Value: "sid=1"}, {Name: "X-Api-Key", Value: "k"},
		{Name: "X-Custom", Value: "keep"}, {Name: "X-Internal", Value: "hide"}, {Name: "X-Client-Secret", Value: "s"}, {Name: "Stripe-Signature", Value: "t=1,v1=aa"}}
	out, fields := Headers(in, []string{"x-internal"})
	want := map[string]string{"authorization": Mask, "Cookie": Mask, "X-Api-Key": Mask, "X-Custom": "keep", "X-Internal": Mask, "X-Client-Secret": Mask, "Stripe-Signature": "t=1,v1=aa"}
	for _, h := range out {
		if want[h.Name] != h.Value {
			t.Errorf("%s = %q, want %q", h.Name, h.Value, want[h.Name])
		}
	}
	if len(fields) != 5 {
		t.Errorf("fields: %v", fields)
	}
	if in[0].Value != "Bearer abc" {
		t.Fatal("the input must not be modified")
	}
}

func TestQuery(t *testing.T) {
	out, fields := Query("a=1&access_token=xyz&API_KEY=k&key=z&q=hello%20world", false)
	got := map[string]string{}
	for _, p := range out {
		got[p.Name] = p.Value
	}
	if got["a"] != "1" || got["access_token"] != Mask || got["API_KEY"] != Mask || got["key"] != Mask || got["q"] != "hello world" || len(fields) != 3 {
		t.Fatalf("query: %v %v", got, fields)
	}
	if raw := RawQuery("a=1&token=secret"); strings.Contains(raw, "secret") || !strings.Contains(raw, "a=1") {
		t.Fatalf("raw query: %s", raw)
	}
	revealed, _ := Query("token=secret", true)
	if revealed[0].Value != "secret" {
		t.Fatal("reveal must return the original value")
	}
}

func TestBody(t *testing.T) {
	doc := []byte(`{"user":{"email":"a@example.com","password":"hunter2","card":{"number":"4242 4242 4242 4242","cvc":"123"}},"note":"mail bob@example.org or use Bearer abcdefgh12345","items":[{"password":"x"}],"n":1234567890123}`)
	orig := string(doc)
	out, fields, changed := Body(doc, api.Redaction{JSONFields: []string{"password", "user.card.cvc"}, Patterns: []string{"email", "credit_card", "bearer_token"}})
	if !changed || string(doc) != orig {
		t.Fatal("body must change and the input must stay intact")
	}
	s := string(out)
	for _, leaked := range []string{"hunter2", "a@example.com", "bob@example.org", "4242 4242", "abcdefgh12345", `"123"`} {
		if strings.Contains(s, leaked) {
			t.Errorf("%q leaked: %s", leaked, s)
		}
	}
	if !strings.Contains(s, "1234567890123") {
		t.Error("numbers that are not card numbers must stay")
	}
	if len(fields) < 5 {
		t.Errorf("fields: %v", fields)
	}
	// No configuration: bytes are returned untouched.
	if out, _, changed := Body(doc, api.Redaction{}); changed || &out[0] != &doc[0] {
		t.Error("unconfigured redaction must be the identity")
	}
	// Non-JSON text uses the detectors.
	out, _, changed = Body([]byte("contact: carol@example.com"), api.Redaction{Patterns: []string{"email"}})
	if !changed || strings.Contains(string(out), "carol") {
		t.Errorf("text redaction: %s", out)
	}
	// A number that fails the Luhn check is not a card number.
	out, _, changed = Body([]byte("order 1234 5678 9012 3456"), api.Redaction{Patterns: []string{"credit_card"}})
	if changed {
		t.Errorf("non-Luhn digits were redacted: %s", out)
	}
}
