package signature

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func req(body string, headers map[string]string) Request {
	h := http.Header{}
	for k, v := range headers {
		h.Set(k, v)
	}
	return Request{Header: h.Get, Body: []byte(body)}
}

func one(secret string) []Secret { return []Secret{{ID: "s1", Value: secret}} }

// Vector from the GitHub documentation, "Validating webhook deliveries" (testing section).
func TestGitHubDocumentedVector(t *testing.T) {
	r := req("Hello, World!", map[string]string{"X-Hub-Signature-256": "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"})
	out := Verify(Policy{Provider: GitHub}, one("It's a Secret to Everybody"), r, time.Now())
	if out.Status != StatusValid || out.MatchedSecretID != "s1" {
		t.Fatalf("want valid, got %+v", out)
	}
	out = Verify(Policy{Provider: GitHub}, one("It's a Secret to Everybody"), req("Hello, World?", map[string]string{"X-Hub-Signature-256": "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"}), time.Now())
	if out.Status != StatusInvalid {
		t.Fatalf("tampered body must be invalid, got %+v", out)
	}
}

// Vector from the Standard Webhooks reference test suite, reproduced independently with
// Node.js crypto and OpenSSL (see docs/verification.md).
func TestStandardWebhooksReferenceVector(t *testing.T) {
	headers := map[string]string{"webhook-id": "msg_p5jXN8AQM9LWM0D4loKWxJek", "webhook-timestamp": "1614265330",
		"webhook-signature": "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="}
	secret := one("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	at := time.Unix(1614265330, 0)
	body := `{"test": 2432232314}`
	if out := Verify(Policy{Provider: StandardWebhooks}, secret, req(body, headers), at); out.Status != StatusValid {
		t.Fatalf("want valid, got %+v", out)
	}
	// Negative vector: last character altered.
	headers["webhook-signature"] = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OA="
	if out := Verify(Policy{Provider: StandardWebhooks}, secret, req(body, headers), at); out.Status != StatusInvalid {
		t.Fatalf("want invalid, got %+v", out)
	}
	// Several signatures (rotation) and unknown versions are tolerated.
	headers["webhook-signature"] = "v1a,ZWQyNTUxOQ== v1,AAAA v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
	if out := Verify(Policy{Provider: StandardWebhooks}, secret, req(body, headers), at); out.Status != StatusValid {
		t.Fatalf("want valid with multiple signatures, got %+v", out)
	}
	// Timestamp tolerance in both directions.
	if out := Verify(Policy{Provider: StandardWebhooks}, secret, req(body, headers), at.Add(301*time.Second)); out.Status != StatusExpired {
		t.Fatalf("want expired, got %+v", out)
	}
	if out := Verify(Policy{Provider: StandardWebhooks}, secret, req(body, headers), at.Add(-301*time.Second)); out.Status != StatusInvalid || !strings.Contains(out.Reason, "future") {
		t.Fatalf("want invalid (future), got %+v", out)
	}
	if out := Verify(Policy{Provider: StandardWebhooks, ToleranceSeconds: 600}, secret, req(body, headers), at.Add(301*time.Second)); out.Status != StatusValid {
		t.Fatalf("custom tolerance: want valid, got %+v", out)
	}
	delete(headers, "webhook-id")
	if out := Verify(Policy{Provider: StandardWebhooks}, secret, req(body, headers), at); out.Status != StatusMissing {
		t.Fatalf("want missing, got %+v", out)
	}
}

// Fixture generated with OpenSSL and Node.js:
//
//	printf '1700000000.%s' "$BODY" | openssl dgst -sha256 -hmac whsec_test_secret_for_fixture
func TestStripeFixture(t *testing.T) {
	body := `{"id":"evt_test_webhook","object":"event","type":"payment_intent.succeeded"}`
	const sig = "347356fea7dbdbffe23a2bda1b02a2190ff6706198b0b2a46ac2391938a9bfe9"
	secret := one("whsec_test_secret_for_fixture")
	at := time.Unix(1700000000, 0)
	h := map[string]string{"Stripe-Signature": "t=1700000000,v1=" + sig + ",v0=deadbeef"}
	if out := Verify(Policy{Provider: Stripe}, secret, req(body, h), at.Add(10*time.Second)); out.Status != StatusValid || *out.AgeSeconds != 10 {
		t.Fatalf("want valid, got %+v", out)
	}
	if out := Verify(Policy{Provider: Stripe}, secret, req(body, h), at.Add(6*time.Minute)); out.Status != StatusExpired {
		t.Fatalf("want expired, got %+v", out)
	}
	// Changing the timestamp without re-signing must fail: the timestamp is part of the signed payload.
	if out := Verify(Policy{Provider: Stripe}, secret, req(body, map[string]string{"Stripe-Signature": "t=1700000001,v1=" + sig}), at); out.Status != StatusInvalid {
		t.Fatalf("want invalid, got %+v", out)
	}
	for name, header := range map[string]string{"no timestamp": "v1=" + sig, "no v1": "t=1700000000,v0=" + sig, "garbage": "hello"} {
		if out := Verify(Policy{Provider: Stripe}, secret, req(body, map[string]string{"Stripe-Signature": header}), at); out.Status != StatusInvalid {
			t.Fatalf("%s: want invalid, got %+v", name, out)
		}
	}
	if out := Verify(Policy{Provider: Stripe}, secret, req(body, nil), at); out.Status != StatusMissing {
		t.Fatalf("want missing, got %+v", out)
	}
}

// Fixture: printf '%s' "$BODY" | openssl dgst -sha256 -hmac shpss_fixture_client_secret -binary | base64
func TestShopifyFixture(t *testing.T) {
	body := `{"id":820982911946154508,"email":"sam@example.com"}`
	h := map[string]string{"X-Shopify-Hmac-Sha256": "+AdWXPY50hYeleBRbI6EwELJLhVdYU0JUVjix8njUAE="}
	if out := Verify(Policy{Provider: Shopify}, one("shpss_fixture_client_secret"), req(body, h), time.Now()); out.Status != StatusValid {
		t.Fatalf("want valid, got %+v", out)
	}
	if out := Verify(Policy{Provider: Shopify}, one("another"), req(body, h), time.Now()); out.Status != StatusInvalid {
		t.Fatalf("want invalid, got %+v", out)
	}
}

// Fixture: printf '1700000000.hello' | openssl dgst -sha512 -hmac custom-secret -binary | base64
func TestGenericHMAC(t *testing.T) {
	p := Policy{Provider: HMAC, HMAC: &HMACPolicy{Header: "X-Signature", Algorithm: "sha512", Encoding: "base64", Prefix: "v1=", TimestampHeader: "X-Timestamp"}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	h := map[string]string{"X-Timestamp": "1700000000",
		"X-Signature": "v1=7pcsGoi+XMUgaIdaz8aQnVxP/nkUTc/cKEpsfD/xwBYdXc6AIfjtXzUZY+XBq6Yq/um/C26LEtoc0HdsP175Nw=="}
	if out := Verify(p, one("custom-secret"), req("hello", h), time.Unix(1700000100, 0)); out.Status != StatusValid {
		t.Fatalf("want valid, got %+v", out)
	}
	if out := Verify(p, one("custom-secret"), req("hello", h), time.Unix(1700009999, 0)); out.Status != StatusExpired {
		t.Fatalf("want expired, got %+v", out)
	}
	h["X-Signature"] = "7pcs"
	if out := Verify(p, one("custom-secret"), req("hello", h), time.Unix(1700000100, 0)); out.Status != StatusInvalid {
		t.Fatalf("missing prefix: want invalid, got %+v", out)
	}
	for _, bad := range []Policy{
		{Provider: HMAC},
		{Provider: HMAC, HMAC: &HMACPolicy{Header: "X", Algorithm: "md5", Encoding: "hex"}},
		{Provider: HMAC, HMAC: &HMACPolicy{Header: "X", Algorithm: "sha256", Encoding: "rot13"}},
		{Provider: HMAC, HMAC: &HMACPolicy{Header: "X", Algorithm: "sha256", Encoding: "hex", PayloadTemplate: "{timestamp}.{body}"}},
		{Provider: "paypal"},
	} {
		if bad.Validate() == nil {
			t.Fatalf("policy %+v must be rejected", bad)
		}
	}
}

func TestSecretRotation(t *testing.T) {
	body := "payload"
	headers, err := Sign(Policy{Provider: GitHub}, "new-secret", SignInput{Body: []byte(body)})
	if err != nil {
		t.Fatal(err)
	}
	secrets := []Secret{{ID: "old", Value: "old-secret"}, {ID: "new", Value: "new-secret"}}
	out := Verify(Policy{Provider: GitHub}, secrets, req(body, headers), time.Now())
	if out.Status != StatusValid || out.MatchedSecretID != "new" || out.SecretsTried != 2 {
		t.Fatalf("rotation: got %+v", out)
	}
	if out := Verify(Policy{Provider: GitHub}, nil, req(body, headers), time.Now()); out.Status != StatusError {
		t.Fatalf("no secrets: want error, got %+v", out)
	}
	if out := Verify(Policy{Provider: None}, nil, req(body, nil), time.Now()); out.Status != StatusNone {
		t.Fatalf("none: got %+v", out)
	}
}

func TestStandardWebhooksSecretFormat(t *testing.T) {
	if _, err := Sign(Policy{Provider: StandardWebhooks}, "whsec_not base64!", SignInput{MessageID: "m"}); err == nil {
		t.Fatal("invalid base64 secret must be rejected")
	}
	if _, err := Sign(Policy{Provider: StandardWebhooks}, "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", SignInput{MessageID: "a.b"}); err == nil {
		t.Fatal("message id with a dot must be rejected")
	}
	out := Verify(Policy{Provider: StandardWebhooks}, one("whsec_%%%"), req("x", map[string]string{"webhook-id": "m", "webhook-timestamp": "1", "webhook-signature": "v1,AAAA"}), time.Unix(1, 0))
	if out.Status != StatusError {
		t.Fatalf("undecodable secret: want error, got %+v", out)
	}
}

// Property: for every provider, a request signed by Sign verifies, and any change to the
// body or the secret makes verification fail.
func TestSignVerifyRoundTrip(t *testing.T) {
	policies := []Policy{
		{Provider: GitHub}, {Provider: Stripe}, {Provider: Shopify}, {Provider: StandardWebhooks},
		{Provider: HMAC, HMAC: &HMACPolicy{Header: "X-Sig", Algorithm: "sha256", Encoding: "hex", Prefix: "sha256="}},
		{Provider: HMAC, HMAC: &HMACPolicy{Header: "X-Sig", Algorithm: "sha1", Encoding: "base64url", TimestampHeader: "X-Ts", PayloadTemplate: "{header:X-Id}:{timestamp}:{body}"}},
	}
	rapid.Check(t, func(t *rapid.T) {
		p := policies[rapid.IntRange(0, len(policies)-1).Draw(t, "policy")]
		body := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(t, "body")
		secret := "whsec_" + rapid.StringMatching(`[A-Za-z0-9+/]{32}`).Draw(t, "secret")
		now := time.Unix(rapid.Int64Range(1_600_000_000, 1_900_000_000).Draw(t, "now"), 0)
		static := http.Header{"X-Id": {"evt-1"}}
		headers, err := Sign(p, secret, SignInput{Body: body, Timestamp: now, MessageID: "msg_1", Header: static.Get})
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		h := static.Clone()
		for k, v := range headers {
			h.Set(k, v)
		}
		if out := Verify(p, one(secret), Request{Header: h.Get, Body: body}, now); out.Status != StatusValid {
			t.Fatalf("round trip failed: %+v", out)
		}
		tampered := append(append([]byte{}, body...), 'x')
		if out := Verify(p, one(secret), Request{Header: h.Get, Body: tampered}, now); out.Status != StatusInvalid {
			t.Fatalf("tampered body accepted: %+v", out)
		}
		if out := Verify(p, one(secret+"A"), Request{Header: h.Get, Body: body}, now); out.Status == StatusValid {
			t.Fatalf("wrong secret accepted: %+v", out)
		}
	})
}

func FuzzVerifyNeverPanics(f *testing.F) {
	f.Add("t=1,v1=00", "v1,AAAA", "sha256=zz", "body")
	f.Fuzz(func(t *testing.T, stripe, std, gh, body string) {
		h := http.Header{}
		h.Set("Stripe-Signature", stripe)
		h.Set("webhook-signature", std)
		h.Set("webhook-id", "x")
		h.Set("webhook-timestamp", stripe)
		h.Set("X-Hub-Signature-256", gh)
		h.Set("X-Shopify-Hmac-Sha256", std)
		for _, p := range []string{GitHub, Stripe, Shopify, StandardWebhooks} {
			out := Verify(Policy{Provider: p}, one("whsec_c2VjcmV0"), Request{Header: h.Get, Body: []byte(body)}, time.Now())
			if out.Status == StatusValid {
				t.Fatalf("random input verified for %s", p)
			}
		}
	})
}
