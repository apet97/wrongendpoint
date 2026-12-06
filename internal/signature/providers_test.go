package signature

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestIndependentProviderVectors(t *testing.T) {
	var vectors []struct {
		Provider, Key, URL, Body string
		Headers                  map[string]string
	}
	raw, err := os.ReadFile("testdata/providers.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1700000000, 0)
	seen := map[string]int{}
	for _, v := range vectors {
		seen[v.Provider]++
		t.Run(v.Provider, func(t *testing.T) {
			h := http.Header{}
			for k, val := range v.Headers {
				h.Set(k, val)
			}
			cfg := Policy{Provider: v.Provider}
			req := Request{Header: h.Get, URL: v.URL, Body: []byte(v.Body)}
			keys := []Secret{{ID: "unused", Value: "not-a-key"}, {ID: "fixture", Value: v.Key}}
			expect := func(want string, r Request, now time.Time) {
				t.Helper()
				out := Verify(cfg, keys, r, now)
				if out.Status != want {
					t.Fatalf("%s: %s want %s (%s)", v.Provider, out.Status, want, out.Reason)
				}
				if want == StatusValid && out.MatchedSecretID != "fixture" {
					t.Fatal("wrong matched key")
				}
			}
			expect(StatusValid, req, at)
			bad := req
			bad.Body = []byte(v.Body + "!")
			expect(StatusInvalid, bad, at)
			if URLBound(v.Provider) {
				bad = req
				bad.URL = req.URL + "&extra=1"
				expect(StatusInvalid, bad, at)
			} else {
				expect(StatusExpired, req, at.Add(301*time.Second))
				expect(StatusInvalid, req, at.Add(-301*time.Second))
			}
			if v.Provider == Paddle {
				expect(StatusExpired, req, at.Add(6*time.Second))
				h.Set("Paddle-Signature", h.Get("Paddle-Signature")+";ts=1700000000")
				expect(StatusInvalid, req, at)
				return
			}
			spec := schemes[v.Provider]
			if v.Provider == Discord || v.Provider == SendGrid {
				if _, err := Sign(cfg, v.Key, SignInput{Body: req.Body, Timestamp: at}); err == nil {
					t.Fatal("verification key used to sign")
				}
			} else {
				headers, err := Sign(cfg, v.Key, SignInput{URL: v.URL, Body: req.Body, Header: h.Get, Timestamp: at})
				if err != nil || headers[spec.header] != h.Get(spec.header) {
					t.Fatal("signing differs from independent vector", err)
				}
			}
			h.Del(spec.header)
			expect(StatusMissing, req, at)
		})
	}
	for _, provider := range []string{Slack, Twilio, Paddle, Square, Discord, SendGrid} {
		if seen[provider] < 1 {
			t.Fatal("missing fixture", provider)
		}
	}
	if seen[Twilio] != 2 {
		t.Fatal("Twilio requires form and JSON fixtures")
	}
}
func TestVerificationOnlyKeysArePublicAndCurveSpecific(t *testing.T) {
	p, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&p.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if ValidateVerificationKey(SendGrid, base64.StdEncoding.EncodeToString(der)) == nil || ValidateVerificationKey(Discord, "short") == nil {
		t.Fatal("invalid verifying key accepted")
	}
}
