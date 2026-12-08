package oidcfixture

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	jose "github.com/go-jose/go-jose/v4"
)

type Options struct {
	Email, Subject, Name, Algorithm, Issuer, Audience, Nonce string
	Unverified, Expired, OtherKey                            bool
	PublishedKey                                             bool
}
type approval struct {
	nonce, challenge, redirect string
	options                    Options
}
type Issuer struct {
	server             *httptest.Server
	mu                 sync.Mutex
	options            Options
	codes              map[string]approval
	rsa                *rsa.PrivateKey
	ec                 *ecdsa.PrivateKey
	other              *ecdsa.PrivateKey
	URL                string
	registeredRedirect string
	discoveryCalls     atomic.Int32
	tokenCalls         atomic.Int32
	keyCalls           atomic.Int32
}

func (s *Issuer) Calls() (discovery, tokens, keys int32) {
	return s.discoveryCalls.Load(), s.tokenCalls.Load(), s.keyCalls.Load()
}

func Start() (*Issuer, error) {
	r, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		return nil, e
	}
	ec, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return nil, e
	}
	other, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return nil, e
	}
	s := &Issuer{rsa: r, ec: ec, other: other, codes: map[string]approval{}}
	s.server = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.URL = "http://" + s.server.Listener.Addr().String()
	s.server.Start()
	return s, nil
}
func (s *Issuer) Close() { s.server.Close() }
func (s *Issuer) SetRedirect(raw string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registeredRedirect = raw
}
func (s *Issuer) Set(o Options) { s.mu.Lock(); defer s.mu.Unlock(); s.options = o }
func (s *Issuer) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		s.discoveryCalls.Add(1)
		write(map[string]any{"issuer": s.URL, "authorization_endpoint": s.URL + "/authorize", "token_endpoint": s.URL + "/token", "jwks_uri": s.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256", "ES256"}})
	case "/keys":
		s.keyCalls.Add(1)
		s.mu.Lock()
		publish := s.options.PublishedKey
		s.mu.Unlock()
		keys := []jose.JSONWebKey{{Key: &s.rsa.PublicKey, KeyID: "rsa", Use: "sig", Algorithm: "RS256"}, {Key: &s.ec.PublicKey, KeyID: "ec", Use: "sig", Algorithm: "ES256"}}
		if publish {
			keys = append(keys, jose.JSONWebKey{Key: &s.other.PublicKey, KeyID: "ec-next", Use: "sig", Algorithm: "ES256"})
		}
		write(jose.JSONWebKeySet{Keys: keys})
	case "/authorize":
		s.mu.Lock()
		redirect := s.registeredRedirect
		s.mu.Unlock()
		q := r.URL.Query()
		u, e := url.Parse(q.Get("redirect_uri"))
		if e != nil || u.String() != redirect || q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" || q.Get("state") == "" || q.Get("client_id") != "fixture-client" || q.Get("response_type") != "code" {
			http.Error(w, "invalid authorization", 400)
			return
		}
		code := ids.Token(32)
		s.mu.Lock()
		s.codes[code] = approval{q.Get("nonce"), q.Get("code_challenge"), u.String(), s.options}
		s.mu.Unlock()
		u.RawQuery = url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
		http.Redirect(w, r, u.String(), 302)
	case "/token":
		s.tokenCalls.Add(1)
		s.mu.Lock()
		a, ok := s.codes[r.FormValue("code")]
		delete(s.codes, r.FormValue("code"))
		s.mu.Unlock()
		client, secret, _ := r.BasicAuth()
		proof := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if !ok || client != "fixture-client" || secret != "fixture-secret" || r.FormValue("redirect_uri") != a.redirect || base64.RawURLEncoding.EncodeToString(proof[:]) != a.challenge {
			http.Error(w, "invalid grant", 400)
			return
		}
		o := a.options
		pick := func(s, def string) string {
			if s != "" {
				return s
			}
			return def
		}
		claims := map[string]any{"iss": pick(o.Issuer, s.URL), "aud": pick(o.Audience, "fixture-client"), "sub": pick(o.Subject, "fixture-subject"), "name": pick(o.Name, "Fixture person"), "email": pick(o.Email, "owner@example.com"), "email_verified": !o.Unverified, "nonce": pick(o.Nonce, a.nonce), "exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix()}
		if o.Expired {
			claims["exp"] = time.Now().Add(-time.Hour).Unix()
		}
		alg := jose.SignatureAlgorithm(pick(o.Algorithm, "RS256"))
		var key any = s.rsa
		kid := "rsa"
		if alg == jose.ES256 {
			key = s.ec
			kid = "ec"
			if o.OtherKey {
				key = s.other
			}
			if o.PublishedKey {
				key, kid = s.other, "ec-next"
			}
		}
		if alg == jose.HS256 {
			key = []byte("independent local fixture key 12345678901234567890")
			kid = "other"
		}
		sgr, e := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", kid))
		if e != nil {
			http.Error(w, "fixture sign", 500)
			return
		}
		b, _ := json.Marshal(claims)
		sig, e := sgr.Sign(b)
		if e != nil {
			http.Error(w, "fixture sign", 500)
			return
		}
		raw, e := sig.CompactSerialize()
		if e != nil {
			http.Error(w, "fixture serialize", 500)
			return
		}
		write(map[string]any{"access_token": "fixture-access", "token_type": "Bearer", "id_token": raw})
	default:
		http.NotFound(w, r)
	}
}
