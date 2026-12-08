package signature

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	Slack    = "slack"
	Twilio   = "twilio"
	Paddle   = "paddle"
	Square   = "square"
	Discord  = "discord"
	SendGrid = "sendgrid"
)

func URLBound(provider string) bool { return provider == Twilio || provider == Square }
func URLDigest(raw string) string   { h := sha256.Sum256([]byte(raw)); return hex.EncodeToString(h[:]) }
func publicKey(provider, text string) (any, error) {
	switch provider {
	case Discord:
		raw, err := hex.DecodeString(text)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, errors.New("Discord needs a 32-byte hex application public key")
		}
		return ed25519.PublicKey(raw), nil
	case SendGrid:
		der, err := base64.StdEncoding.DecodeString(text)
		if err == nil {
			p, err := x509.ParsePKIXPublicKey(der)
			if key, ok := p.(*ecdsa.PublicKey); err == nil && ok && key.Curve == elliptic.P256() {
				return key, nil
			}
		}
		return nil, errors.New("SendGrid needs a base64 PKIX P-256 public key")
	}
	return nil, errors.New("not a public-key scheme")
}
func ValidateVerificationKey(provider, text string) error {
	if provider == Discord || provider == SendGrid {
		_, err := publicKey(provider, text)
		return err
	}
	return nil
}
func validNotificationURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" {
		return nil, errors.New("an absolute notification URL without credentials or fragment is required")
	}
	return u, nil
}
func twilioPayload(raw, ct string, body []byte) ([]byte, error) {
	u, err := validNotificationURL(raw)
	if err != nil {
		return nil, err
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("invalid notification query")
	}
	typ, _, _ := mime.ParseMediaType(ct)
	if typ == "application/json" || params.Has("bodySHA256") {
		if hashes := params["bodySHA256"]; len(hashes) != 1 || hashes[0] != URLDigest(string(body)) {
			return nil, errors.New("bodySHA256 must match the raw body")
		}
		return []byte(raw), nil
	}
	if len(body) == 0 {
		return []byte(raw), nil
	}
	if typ != "application/x-www-form-urlencoded" {
		return nil, errors.New("Twilio requires form data or a bodySHA256 query")
	}
	v, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, errors.New("invalid Twilio form")
	}
	keys := make([]string, 0, len(v))
	for k, values := range v {
		if len(values) != 1 {
			return nil, errors.New("repeated Twilio form names are not supported")
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var data bytes.Buffer
	data.WriteString(raw)
	for _, k := range keys {
		data.WriteString(k)
		data.WriteString(v.Get(k))
	}
	return data.Bytes(), nil
}

type providerSpec struct{ header, clock, algorithm string }

var schemes = map[string]providerSpec{Slack: {"X-Slack-Signature", "X-Slack-Request-Timestamp", "hmac-sha256"}, Paddle: {"Paddle-Signature", "", "hmac-sha256"}, Square: {"X-Square-Hmacsha256-Signature", "", "hmac-sha256"}, Twilio: {"X-Twilio-Signature", "", "hmac-sha1"}, Discord: {"X-Signature-Ed25519", "X-Signature-Timestamp", "ed25519"}, SendGrid: {"X-Twilio-Email-Event-Webhook-Signature", "X-Twilio-Email-Event-Webhook-Timestamp", "ecdsa-p256-sha256"}}

func payloadFor(provider, raw, ct, stamp string, body []byte) ([]byte, error) {
	switch provider {
	case Slack:
		return append([]byte("v0:"+stamp+":"), body...), nil
	case Paddle:
		return append([]byte(stamp+":"), body...), nil
	case Discord, SendGrid:
		return append([]byte(stamp), body...), nil
	case Square:
		if _, err := validNotificationURL(raw); err != nil {
			return nil, err
		}
		return append([]byte(raw), body...), nil
	case Twilio:
		return twilioPayload(raw, ct, body)
	}
	return nil, errors.New("unknown signing provider")
}
func verifyProvider(cfg Policy, keys []Secret, req Request, now time.Time, s providerSpec) Outcome {
	r := Outcome{Provider: cfg.Provider, Header: s.header, Algorithm: s.algorithm, SecretsTried: len(keys)}
	if URLBound(cfg.Provider) {
		r.URLDigest = URLDigest(req.URL)
	}
	fail := func(status, msg string) Outcome { r.Status = status; r.Reason = msg; return r }
	if len(keys) == 0 {
		return fail(StatusError, "no verification key is configured")
	}
	value := req.Header(s.header)
	if value == "" {
		return fail(StatusMissing, "the signature header is absent")
	}
	stamp := ""
	if s.clock != "" {
		stamp = req.Header(s.clock)
		if stamp == "" {
			return fail(StatusMissing, "the timestamp header is absent")
		}
	}
	var sigs [][]byte
	switch cfg.Provider {
	case Paddle:
		for _, item := range strings.Split(value, ";") {
			k, v, _ := strings.Cut(strings.TrimSpace(item), "=")
			switch k {
			case "ts":
				if stamp != "" || v == "" {
					return fail(StatusInvalid, "invalid Paddle timestamp")
				}
				stamp = v
			case "h1":
				if sig, err := hex.DecodeString(v); err == nil && len(sig) == 32 {
					sigs = append(sigs, sig)
				}
			}
		}
		if stamp == "" {
			return fail(StatusInvalid, "missing Paddle timestamp")
		}
	case Slack, Discord:
		if cfg.Provider == Slack {
			var ok bool
			value, ok = strings.CutPrefix(value, "v0=")
			if !ok {
				return fail(StatusInvalid, "unrecognized Slack signature version")
			}
		}
		if b, err := hex.DecodeString(value); err == nil {
			sigs = append(sigs, b)
		}
	default:
		if b, err := base64.StdEncoding.DecodeString(value); err == nil {
			sigs = append(sigs, b)
		}
	}
	if len(sigs) == 0 {
		return fail(StatusInvalid, "malformed signature")
	}
	var ts int64
	if stamp != "" {
		v, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil || v <= 0 || strconv.FormatInt(v, 10) != stamp {
			return fail(StatusInvalid, "expected a positive Unix timestamp in seconds")
		}
		ts = v
	}
	message, err := payloadFor(cfg.Provider, req.URL, req.Header("Content-Type"), stamp, req.Body)
	if err != nil {
		return fail(StatusInvalid, err.Error())
	}
	usable := false
	for _, key := range keys {
		var expected []byte
		var pub any
		switch cfg.Provider {
		case Discord, SendGrid:
			pub, err = publicKey(cfg.Provider, key.Value)
			if err != nil {
				continue
			}
		case Twilio:
			expected = mac(sha1.New, []byte(key.Value), message)
		default:
			expected = mac(sha256.New, []byte(key.Value), message)
		}
		usable = true
		for _, sig := range sigs {
			valid := false
			switch p := pub.(type) {
			case ed25519.PublicKey:
				valid = ed25519.Verify(p, message, sig)
			case *ecdsa.PublicKey:
				h := sha256.Sum256(message)
				valid = ecdsa.VerifyASN1(p, h[:], sig)
			default:
				valid = hmac.Equal(expected, sig)
			}
			if valid && r.Status != StatusValid {
				r.Status = StatusValid
				r.MatchedSecretID = key.ID
				r.MatchedSecretUseClass = key.UseClass
				r.MatchedSecretGeneration = key.Generation
				r.MatchedSecretExpiresAt = key.ExpiresAt
			}
		}
	}
	if !usable {
		return fail(StatusError, "no usable verification key is configured")
	}
	if r.Status != StatusValid {
		return fail(StatusInvalid, "the signature does not match the request")
	}
	if stamp != "" {
		age := now.Unix() - ts
		tol := cfg.tolerance()
		r.Timestamp, r.AgeSeconds, r.Tolerance = &ts, &age, tol
		if age > int64(tol) {
			return fail(StatusExpired, "the authentic signature has expired")
		}
		if ts > now.Unix()+int64(tol) {
			return fail(StatusInvalid, "the signature timestamp is in the future")
		}
	}
	return r
}
func signProvider(cfg Policy, key string, in SignInput, stamp string, s providerSpec) (map[string]string, error) {
	if cfg.Provider == Discord || cfg.Provider == SendGrid {
		return nil, errors.New("verification-only provider: the provider owns the private key")
	}
	ct := ""
	if in.Header != nil {
		ct = in.Header("Content-Type")
	}
	data, err := payloadFor(cfg.Provider, in.URL, ct, stamp, in.Body)
	if err != nil {
		return nil, err
	}
	result := map[string]string{}
	switch cfg.Provider {
	case Paddle:
		result[s.header] = fmt.Sprintf("ts=%s;h1=%x", stamp, mac(sha256.New, []byte(key), data))
	case Slack:
		result[s.header] = "v0=" + hex.EncodeToString(mac(sha256.New, []byte(key), data))
		result[s.clock] = stamp
	case Twilio:
		result[s.header] = base64.StdEncoding.EncodeToString(mac(sha1.New, []byte(key), data))
	case Square:
		result[s.header] = base64.StdEncoding.EncodeToString(mac(sha256.New, []byte(key), data))
	}
	return result, nil
}
