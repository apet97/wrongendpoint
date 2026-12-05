package integration

import (
	"encoding/base64"
	"testing"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestOIDCDiscoveryUsesConfiguredIssuer(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) {
		t.Setenv("WE_OIDC_ISSUER", "https://issuer.example.invalid")
		t.Setenv("WE_OIDC_CLIENT_ID", "fixture-client")
		t.Setenv("WE_DATABASE_URL", c.DatabaseURL)
		t.Setenv("WE_BASE_URL", c.BaseURL.String())
		t.Setenv("WE_SECRET_KEY", base64.StdEncoding.EncodeToString(c.SecretKey))
		t.Setenv("WE_SETUP_TOKEN", c.SetupToken)
		loaded, e := config.Load()
		if e != nil {
			t.Fatal(e)
		}
		loaded.ListenAddr = c.ListenAddr
		*c = *loaded
	}})
	if enabled := f.c.Get("/instance").Want(200).Map()["oidc_enabled"]; enabled != true {
		t.Fatal("configured installation did not advertise single sign-on")
	}
}
