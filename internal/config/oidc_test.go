package config

import "testing"

func TestOIDCConfigurationRejectsPartialOrInsecureIssuer(t *testing.T) {
	for _, tt := range []struct {
		name, issuer, client, signup string
		valid                        bool
	}{{"off", "", "", "false", true}, {"https", "https://id.example.org/tenant", "client", "true", true}, {"loopback", "http://127.0.0.1:9000", "client", "false", true}, {"insecure", "http://id.example.org", "client", "false", false}, {"partial", "https://id.example.org", "", "false", false}, {"implicit-signup", "", "", "true", false}, {"query", "https://id.example.org?tenant=extra", "client", "false", false}, {"user-info", "https://secret@id.example.org", "client", "false", false}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WE_OIDC_ISSUER", tt.issuer)
			t.Setenv("WE_OIDC_CLIENT_ID", tt.client)
			t.Setenv("WE_OIDC_CLIENT_SECRET", "")
			t.Setenv("WE_OIDC_ALLOW_SIGNUP", tt.signup)
			_, e := loadOIDC()
			if (e == nil) != tt.valid {
				t.Fatalf("valid=%v error=%v", tt.valid, e)
			}
		})
	}
}
