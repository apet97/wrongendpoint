package config

import (
	"errors"
	"net/netip"
	"net/url"
)

type OIDCConfig struct {
	Issuer, ClientID, ClientSecret string
	AllowSignup                    bool
	AllowCIDRs                     []netip.Prefix
}

func OIDCURLAllowed(raw string, allowLoopback bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	return allowLoopback && u.Scheme == "http" && (ip.IsLoopback() || u.Hostname() == "localhost")
}
func loadOIDC() (OIDCConfig, error) {
	c := OIDCConfig{Issuer: env("WE_OIDC_ISSUER", ""), ClientID: env("WE_OIDC_CLIENT_ID", ""), ClientSecret: env("WE_OIDC_CLIENT_SECRET", "")}
	var e error
	c.AllowSignup, e = envBool("WE_OIDC_ALLOW_SIGNUP", false)
	if e != nil {
		return c, e
	}
	c.AllowCIDRs, e = envPrefixes("WE_OIDC_ALLOW_CIDRS")
	if e != nil {
		return c, e
	}
	if c.Issuer == "" && c.ClientID == "" && c.ClientSecret == "" && !c.AllowSignup {
		return c, nil
	}
	u, e := url.Parse(c.Issuer)
	if !OIDCURLAllowed(c.Issuer, true) || e != nil || u.RawQuery != "" || c.ClientID == "" {
		return c, errors.New("set WE_OIDC_ISSUER to an HTTPS issuer (HTTP only on loopback) and set WE_OIDC_CLIENT_ID")
	}
	return c, nil
}
