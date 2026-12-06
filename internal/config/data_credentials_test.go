package config

import (
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/ids"
)

func TestDataOriginConfiguration(t *testing.T) {
	t.Setenv("WE_SECRET_KEY", "ZTJlLW9ubHkta2V5LWRvLW5vdC11c2UtaW4tcHJvZCE=")
	t.Setenv("WE_DATABASE_URL", "unused")
	t.Setenv("WE_BASE_URL", "https://app.example")
	for _, tc := range []struct {
		ingest          string
		valid, separate bool
	}{
		{"https://APP.example:443", true, false}, {"https://data.example", true, true},
		{"http://app.example", false, false}, {"https://app.example:8443", false, false},
		{"https://name:secret@data.example", false, false}, {"https://data.example?key=secret", false, false},
	} {
		t.Setenv("WE_INGEST_BASE_URL", tc.ingest)
		cfg, err := Load()
		if (err == nil) != tc.valid || (err == nil && cfg.SeparateIngestOrigin() != tc.separate) {
			t.Fatal("incorrect data origin classification")
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Fatal("origin diagnostic contains credentials")
		}
	}
}

func FuzzPublicCookie(f *testing.F) {
	for _, line := range []string{"a=1; we_session=value; a=2", "we_oidc_browser=\"abc\"", "a=1, we_session=value"} {
		f.Add(line)
	}
	f.Fuzz(func(t *testing.T, line string) {
		c := DataCredentials{}
		clean, ok := c.PublicHeader("Cookie", line+"; we_session=private-cookie-value")
		if ok {
			cookies, err := http.ParseCookie(clean)
			if err != nil {
				t.Fatal("invalid public cookie field")
			}
			for _, cookie := range cookies {
				if platformCookie(cookie.Name) {
					t.Fatal("platform cookie survived")
				}
			}
		}
		again, ok2 := c.PublicHeader("Cookie", clean)
		if clean != again || ok != ok2 {
			t.Fatal("cookie projection is not idempotent")
		}

		// The hyphen and hex suffix cannot encode an issued token. Whatever
		// bytes the fuzzer supplies, both producer pairs must survive in order.
		producer := "team=we_design-" + hex.EncodeToString([]byte(line))
		got, kept := c.PublicHeader("Cookie", producer+"; we_session=private-cookie-value; team=dispatch")
		if !kept || got != producer+"; team=dispatch" {
			t.Fatal("public cookie lost or changed a producer pair")
		}
	})
}

func TestOperatorCredentialFields(t *testing.T) {
	c := (&Config{SetupToken: "setup value", MetricsToken: "metrics, value"}).DataCredentials()
	for _, value := range []string{"Bearer setup value", "Bearer metrics, value", "Basic producer, BEARER\tmetrics, value, Basic another"} {
		if _, ok := c.PublicHeader("Authorization", value); ok {
			t.Fatal("operator authorization survived")
		}
	}
	const producer = "Bearer setup values"
	if value, ok := c.PublicHeader("Authorization", producer); !ok || value != producer {
		t.Fatal("unrelated producer authorization changed")
	}
}

func TestProducerCredentialRecognition(t *testing.T) {
	issued := ids.APIToken()
	c := (&Config{SetupToken: "we_operator-secret"}).DataCredentials()
	for _, producer := range []string{
		"we_received 2 parcels", "we_design-v2", "Bearer we_design-v2", issued[:len(issued)-1],
		issued[:len(issued)-1] + "0", issued[:len(issued)-1] + "A",
	} {
		if got, ok := c.PublicHeader("X-Producer", producer); !ok || got != producer {
			t.Fatal("ordinary field was changed")
		}
	}
	for _, protected := range []string{issued, "Bearer " + issued, issued + "; note", issued + "a", "we_" + issued, "we_operator-secret"} {
		if _, ok := c.PublicHeader("X-Producer", protected); ok {
			t.Fatal("credential survived in producer field")
		}
	}
	for _, name := range []string{"Authorization", "Proxy-Authorization"} {
		if _, ok := c.PublicHeader(name, "Bearer we_reserved"); ok {
			t.Fatal("reserved bearer was admitted")
		}
	}
}

func TestCookieAliasesAcrossFields(t *testing.T) {
	const secret = "opaque-browser-value"
	for _, line := range []string{"we_session=" + secret, "we_session  =" + secret, "we_oidc_browser=\"" + secret + "\""} {
		c := DataCredentials{}.WithCookies([]string{"earlier=" + secret, line})
		if _, ok := c.PublicHeader("X-Producer", "copy "+secret); ok {
			t.Fatal("cookie alias survived in a header")
		}
		if got, ok := c.PublicHeader("Cookie", "keep=first; alias="+secret+"; keep=last"); !ok || got != "keep=first; keep=last" {
			t.Fatal("cookie projection lost its field boundaries")
		}
	}
}
