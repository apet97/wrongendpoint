package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type issuerRuntime struct {
	mu       sync.Mutex
	client   *http.Client
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
}

func (s *Server) issuer(ctx context.Context) (*issuerRuntime, error) {
	r := &s.oidc
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.verifier != nil {
		return r, nil
	}
	cfg := s.cfg.OIDC
	issuerURL, err := url.Parse(cfg.Issuer)
	if err != nil || !config.OIDCURLAllowed(cfg.Issuer, true) {
		return nil, newError(503, "oidc_unavailable", "The configured identity provider URL is invalid.")
	}
	policy := outbound.Policy{Origin: cfg.Issuer, RequireHTTPS: issuerURL.Scheme == "https", AllowCIDRs: cfg.AllowCIDRs, DenyCIDRs: s.cfg.Outbound.DenyCIDRs}
	ip, _ := netip.ParseAddr(issuerURL.Hostname())
	if ip.IsLoopback() || issuerURL.Hostname() == "localhost" {
		policy.Mode = "local"
	}
	client := outbound.NewClient(policy, "WrongEndpoint/"+config.Version).HTTPClient(8 * time.Second)
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, client), cfg.Issuer)
	if err != nil {
		return nil, newError(503, "oidc_unavailable", "The configured identity provider could not be reached or validated.")
	}
	var meta struct {
		Keys string `json:"jwks_uri"`
	}
	end := p.Endpoint()
	if p.Claims(&meta) != nil {
		return nil, newError(503, "oidc_unavailable", "The configured provider advertised an invalid endpoint.")
	}
	for _, raw := range []string{meta.Keys, end.AuthURL, end.TokenURL} {
		if _, err := policy.CheckURL(raw); err != nil {
			return nil, newError(503, "oidc_unavailable", "The configured provider advertised an endpoint outside its approved origin.")
		}
	}
	// An authorization code exchange has one transmission. Disable oauth2's
	// fallback that may submit the same code a second time with a different
	// client authentication style.
	end.AuthStyle = oauth2.AuthStyleInHeader
	if cfg.ClientSecret == "" {
		end.AuthStyle = oauth2.AuthStyleInParams
	}
	r.oauth = oauth2.Config{ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, Endpoint: end, RedirectURL: strings.TrimRight(s.cfg.BaseURL.String(), "/") + "/oidc/callback", Scopes: []string{oidc.ScopeOpenID, "email", "profile"}}
	r.client = client
	r.verifier = p.VerifierContext(oidc.ClientContext(context.Background(), client), &oidc.Config{ClientID: cfg.ClientID, SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256}})
	return r, nil
}

const oidcCookie = config.OIDCCookie

func invalidIdentity() error {
	return newError(401, "invalid_oidc", "The identity response is invalid, expired or not verified.")
}
func (s *Server) registerOIDC() {
	if s.cfg.OIDC.Issuer == "" {
		return
	}
	type beginOut struct {
		SetCookie http.Cookie `header:"Set-Cookie"`
		Body      struct {
			URL string `json:"authorization_url"`
		}
	}
	reg(s, http.MethodPost, "/auth/oidc/start", "start-oidc", "Authentication", "Start OpenID Connect sign-in", permPublic, func(ctx context.Context, _ *struct{}) (*beginOut, error) {
		if !s.loginLimiter.Allow("oidc:" + infoFrom(ctx).IP) {
			return nil, newError(429, "rate_limited", "Too many sign-in attempts.")
		}
		complete, e := store.SetupComplete(ctx, s.store.Pool)
		if e != nil {
			return nil, s.mapStoreErr(e, "setup")
		}
		if !complete {
			return nil, errForbidden("Complete instance setup before using single sign-on.")
		}
		r, e := s.issuer(ctx)
		if e != nil {
			return nil, e
		}
		state, browser, nonce, verifier := ids.Token(32), ids.Token(32), ids.Token(32), oauth2.GenerateVerifier()
		if e = s.store.SaveOIDCLogin(ctx, state, browser, nonce, verifier); e != nil {
			return nil, s.mapStoreErr(e, "login")
		}
		result := &beginOut{SetCookie: http.Cookie{Name: oidcCookie, Value: browser, Path: "/api/v1/auth/oidc", MaxAge: 300, HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode}}
		result.Body.URL = r.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce))
		return result, nil
	})
	type completeIn struct {
		Browser string `cookie:"we_oidc_browser"`
		Body    struct {
			State string `json:"state" minLength:"1" maxLength:"128"`
			Code  string `json:"code" minLength:"1" maxLength:"4096"`
		}
	}
	reg(s, http.MethodPost, "/auth/oidc/complete", "complete-oidc", "Authentication", "Validate an authorization code and sign in", permPublic, func(ctx context.Context, in *completeIn) (*sessionOut, error) {
		if in.Browser == "" {
			return nil, invalidIdentity()
		}
		nonce, proof, e := s.store.TakeOIDCLogin(ctx, in.Body.State, in.Browser)
		if errors.Is(e, store.ErrNotFound) {
			return nil, invalidIdentity()
		}
		if e != nil {
			return nil, s.mapStoreErr(e, "login")
		}
		r, e := s.issuer(ctx)
		if e != nil {
			return nil, e
		}
		tok, e := r.oauth.Exchange(oidc.ClientContext(ctx, r.client), in.Body.Code, oauth2.VerifierOption(proof))
		if e != nil {
			return nil, invalidIdentity()
		}
		raw, ok := tok.Extra("id_token").(string)
		if !ok {
			return nil, invalidIdentity()
		}
		id, e := r.verifier.Verify(ctx, raw)
		if e != nil || id.Issuer != s.cfg.OIDC.Issuer || subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(nonce)) != 1 || id.Subject == "" || len(id.Subject) > 255 {
			return nil, invalidIdentity()
		}
		var claims struct {
			Email    string `json:"email"`
			Verified bool   `json:"email_verified"`
			Name     string `json:"name"`
			Party    string `json:"azp"`
		}
		if id.Claims(&claims) != nil || !claims.Verified || ((len(id.Audience) > 1 || claims.Party != "") && claims.Party != s.cfg.OIDC.ClientID) {
			return nil, invalidIdentity()
		}
		email, e := normalizeEmail(claims.Email)
		if e != nil {
			return nil, invalidIdentity()
		}
		name := strings.TrimSpace(claims.Name)
		if utf8.RuneCountInString(name) > 100 {
			name = string([]rune(name)[:100])
		}
		user, e := s.store.LinkOIDC(ctx, id.Issuer, id.Subject, email, name, s.cfg.OIDC.AllowSignup && !s.cfg.SingleUser)
		if errors.Is(e, store.ErrNotFound) || errors.Is(e, store.ErrConflict) {
			return nil, newError(403, "oidc_account_unavailable", "This verified identity cannot be linked on this installation.")
		}
		if e != nil {
			return nil, s.mapStoreErr(e, "identity")
		}
		return s.startSession(ctx, user, sessionTTL)
	})
}
