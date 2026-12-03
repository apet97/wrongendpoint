// Package signature verifies and generates webhook signatures.
//
// Provider behavior follows the official specifications:
//   - GitHub:   X-Hub-Signature-256 = "sha256=" + hex(HMAC-SHA256(secret, body))
//   - Stripe:   Stripe-Signature "t=<unix>,v1=<hex>"; signed payload "<t>.<body>"
//   - Shopify:  X-Shopify-Hmac-Sha256 = base64(HMAC-SHA256(secret, body))
//   - Standard Webhooks: webhook-id / webhook-timestamp / webhook-signature "v1,<base64>";
//     signed payload "<id>.<timestamp>.<body>"; key = base64-decoded secret without "whsec_".
//
// All comparisons use crypto/hmac.Equal (constant time). Verification always runs on the
// original request bytes.
package signature

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // offered only for legacy custom integrations
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"strings"
	"time"
)

// Provider names.
const (
	None             = "none"
	GitHub           = "github"
	Stripe           = "stripe"
	Shopify          = "shopify"
	StandardWebhooks = "standard_webhooks"
	HMAC             = "hmac"
)

// Outcome values.
const (
	StatusNone    = "none"
	StatusValid   = "valid"
	StatusInvalid = "invalid"
	StatusMissing = "missing"
	StatusExpired = "expired"
	StatusError   = "error"
)

// DefaultTolerance is the timestamp tolerance used by Stripe and the Standard Webhooks
// reference libraries.
const DefaultTolerance = 300

// Policy is a verification policy.
type Policy struct {
	Provider         string      `json:"provider" enum:"none,github,stripe,shopify,standard_webhooks,hmac" doc:"Signature scheme."`
	ToleranceSeconds int         `json:"tolerance_seconds,omitempty" minimum:"0" maximum:"86400" doc:"Accepted timestamp age. 0 selects the provider default (300 s)."`
	HMAC             *HMACPolicy `json:"hmac,omitempty" doc:"Settings for the generic HMAC scheme."`
}

// HMACPolicy describes a custom HMAC scheme.
type HMACPolicy struct {
	Header          string `json:"header" minLength:"1" maxLength:"100" doc:"Header that carries the signature."`
	Algorithm       string `json:"algorithm" enum:"sha256,sha512,sha1" doc:"Hash function."`
	Encoding        string `json:"encoding" enum:"hex,base64,base64url" doc:"Signature encoding."`
	Prefix          string `json:"prefix,omitempty" maxLength:"32" doc:"Literal prefix before the signature, for example sha256=."`
	TimestampHeader string `json:"timestamp_header,omitempty" maxLength:"100" doc:"Header with a Unix timestamp. Enables replay protection."`
	PayloadTemplate string `json:"payload_template,omitempty" maxLength:"200" doc:"Signed content. Placeholders: {body}, {timestamp}, {header:Name}. Default {body}, or {timestamp}.{body} when a timestamp header is set."`
	SecretEncoding  string `json:"secret_encoding,omitempty" enum:"utf8,base64,hex" doc:"How the stored secret text maps to key bytes. Default utf8."`
}

// Secret is one candidate signing secret. Several can be active during rotation.
type Secret struct {
	ID    string
	Value string
}

// Request is the part of an HTTP request that signature schemes read.
type Request struct {
	Header func(name string) string // case-insensitive lookup; "" when absent
	Body   []byte
}

// Outcome is the outcome of one verification.
type Outcome struct {
	Status          string `json:"status" enum:"none,valid,invalid,missing,expired,error"`
	Provider        string `json:"provider"`
	Reason          string `json:"reason,omitempty" doc:"Human-readable explanation of a non-valid outcome."`
	Header          string `json:"header,omitempty" doc:"Signature header that was inspected."`
	Algorithm       string `json:"algorithm,omitempty"`
	Timestamp       *int64 `json:"timestamp,omitempty" doc:"Signed Unix timestamp, when the scheme has one."`
	AgeSeconds      *int64 `json:"age_seconds,omitempty" doc:"Age of the signed timestamp at verification time."`
	Tolerance       int    `json:"tolerance_seconds,omitempty"`
	MatchedSecretID string `json:"matched_secret_id,omitempty" doc:"Identifier of the secret that produced a matching signature."`
	SecretsTried    int    `json:"secrets_tried,omitempty"`
}

// Validate checks a policy for internal consistency.
func (c Policy) Validate() error {
	switch c.Provider {
	case None, "", GitHub, Stripe, Shopify, StandardWebhooks:
		return nil
	case HMAC:
		h := c.HMAC
		if h == nil {
			return errors.New("hmac settings are required for the hmac provider")
		}
		if strings.TrimSpace(h.Header) == "" {
			return errors.New("hmac.header is required")
		}
		if _, err := hashFor(h.Algorithm); err != nil {
			return err
		}
		switch h.Encoding {
		case "hex", "base64", "base64url":
		default:
			return fmt.Errorf("hmac.encoding %q is not supported", h.Encoding)
		}
		switch h.SecretEncoding {
		case "", "utf8", "base64", "hex":
		default:
			return fmt.Errorf("hmac.secret_encoding %q is not supported", h.SecretEncoding)
		}
		if strings.Contains(h.PayloadTemplate, "{timestamp}") && h.TimestampHeader == "" {
			return errors.New("hmac.payload_template uses {timestamp} but hmac.timestamp_header is empty")
		}
		return nil
	default:
		return fmt.Errorf("provider %q is not supported", c.Provider)
	}
}

func (c Policy) tolerance() int {
	if c.ToleranceSeconds > 0 {
		return c.ToleranceSeconds
	}
	return DefaultTolerance
}

func hashFor(alg string) (func() hash.Hash, error) {
	switch alg {
	case "sha256", "":
		return sha256.New, nil
	case "sha512":
		return sha512.New, nil
	case "sha1":
		return sha1.New, nil
	}
	return nil, fmt.Errorf("hmac.algorithm %q is not supported", alg)
}

func mac(h func() hash.Hash, key []byte, parts ...[]byte) []byte {
	m := hmac.New(h, key)
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

func decodeSig(encoding, s string) ([]byte, error) {
	switch encoding {
	case "hex":
		return hex.DecodeString(s)
	case "base64":
		if b, err := base64.StdEncoding.DecodeString(s); err == nil {
			return b, nil
		}
		return base64.RawStdEncoding.DecodeString(s)
	case "base64url":
		if b, err := base64.URLEncoding.DecodeString(s); err == nil {
			return b, nil
		}
		return base64.RawURLEncoding.DecodeString(s)
	}
	return nil, fmt.Errorf("unknown encoding %q", encoding)
}

func encodeSig(encoding string, b []byte) string {
	switch encoding {
	case "base64":
		return base64.StdEncoding.EncodeToString(b)
	case "base64url":
		return base64.RawURLEncoding.EncodeToString(b)
	default:
		return hex.EncodeToString(b)
	}
}

// standardWebhooksKey decodes a Standard Webhooks secret ("whsec_" + base64).
func standardWebhooksKey(secret string) ([]byte, error) {
	raw := strings.TrimPrefix(secret, "whsec_")
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(raw)
	}
	if err != nil {
		return nil, errors.New("secret is not valid base64 (Standard Webhooks secrets are whsec_<base64>)")
	}
	if len(key) == 0 {
		return nil, errors.New("secret is empty")
	}
	return key, nil
}

func hmacKey(h *HMACPolicy, secret string) ([]byte, error) {
	switch h.SecretEncoding {
	case "base64":
		return decodeSig("base64", secret)
	case "hex":
		return hex.DecodeString(secret)
	default:
		return []byte(secret), nil
	}
}

// parseTimestamp accepts Unix seconds or milliseconds.
func parseTimestamp(s string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.New("timestamp is not a positive integer")
	}
	if n > 100_000_000_000 { // later than year 5138 in seconds: treat as milliseconds
		n /= 1000
	}
	return n, nil
}

func hmacPayload(h *HMACPolicy, req Request, timestamp string) []byte {
	tpl := h.PayloadTemplate
	if tpl == "" {
		if h.TimestampHeader != "" {
			tpl = "{timestamp}.{body}"
		} else {
			tpl = "{body}"
		}
	}
	var out []byte
	for len(tpl) > 0 {
		i := strings.IndexByte(tpl, '{')
		if i < 0 {
			out = append(out, tpl...)
			break
		}
		out = append(out, tpl[:i]...)
		tpl = tpl[i:]
		j := strings.IndexByte(tpl, '}')
		if j < 0 {
			out = append(out, tpl...)
			break
		}
		token := tpl[1:j]
		switch {
		case token == "body":
			out = append(out, req.Body...)
		case token == "timestamp":
			out = append(out, timestamp...)
		case strings.HasPrefix(token, "header:"):
			out = append(out, req.Header(strings.TrimPrefix(token, "header:"))...)
		default:
			out = append(out, tpl[:j+1]...)
		}
		tpl = tpl[j+1:]
	}
	return out
}

// Verify checks req against the policy with every candidate secret.
//
// Evaluation order: missing header, malformed header, signature mismatch, then timestamp
// tolerance. "expired" therefore always means an authentic request with a stale timestamp.
func Verify(cfg Policy, secrets []Secret, req Request, now time.Time) Outcome {
	res := Outcome{Provider: cfg.Provider, Status: StatusNone}
	if cfg.Provider == "" || cfg.Provider == None {
		res.Provider = None
		return res
	}
	res.SecretsTried = len(secrets)
	fail := func(status, reason string) Outcome {
		res.Status, res.Reason = status, reason
		return res
	}
	if len(secrets) == 0 {
		return fail(StatusError, "no signing secret is configured for this endpoint")
	}

	// candidates: decoded signatures presented by the sender.
	var candidates [][]byte
	var timestamp string
	var expected func(secret string) ([]byte, error)
	checkFuture := false

	switch cfg.Provider {
	case GitHub:
		res.Header, res.Algorithm = "X-Hub-Signature-256", "hmac-sha256"
		v := req.Header(res.Header)
		if v == "" {
			return fail(StatusMissing, "the X-Hub-Signature-256 header is absent")
		}
		hexSig, ok := strings.CutPrefix(v, "sha256=")
		if !ok {
			return fail(StatusInvalid, "the signature header does not start with sha256=")
		}
		sig, err := hex.DecodeString(hexSig)
		if err != nil {
			return fail(StatusInvalid, "the signature is not valid hex")
		}
		candidates = [][]byte{sig}
		expected = func(secret string) ([]byte, error) { return mac(sha256.New, []byte(secret), req.Body), nil }

	case Shopify:
		res.Header, res.Algorithm = "X-Shopify-Hmac-Sha256", "hmac-sha256"
		v := req.Header(res.Header)
		if v == "" {
			return fail(StatusMissing, "the X-Shopify-Hmac-Sha256 header is absent")
		}
		sig, err := decodeSig("base64", v)
		if err != nil {
			return fail(StatusInvalid, "the signature is not valid base64")
		}
		candidates = [][]byte{sig}
		expected = func(secret string) ([]byte, error) { return mac(sha256.New, []byte(secret), req.Body), nil }

	case Stripe:
		res.Header, res.Algorithm = "Stripe-Signature", "hmac-sha256"
		v := req.Header(res.Header)
		if v == "" {
			return fail(StatusMissing, "the Stripe-Signature header is absent")
		}
		for _, part := range strings.Split(v, ",") {
			k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok {
				continue
			}
			switch k {
			case "t":
				timestamp = val
			case "v1":
				if sig, err := hex.DecodeString(val); err == nil {
					candidates = append(candidates, sig)
				}
			}
		}
		if timestamp == "" {
			return fail(StatusInvalid, "the Stripe-Signature header has no t= timestamp")
		}
		if len(candidates) == 0 {
			return fail(StatusInvalid, "the Stripe-Signature header has no usable v1= signature")
		}
		ts := timestamp
		expected = func(secret string) ([]byte, error) {
			return mac(sha256.New, []byte(secret), []byte(ts), []byte("."), req.Body), nil
		}

	case StandardWebhooks:
		res.Header, res.Algorithm = "webhook-signature", "hmac-sha256"
		id, sigs := req.Header("webhook-id"), req.Header("webhook-signature")
		timestamp = req.Header("webhook-timestamp")
		if id == "" || sigs == "" || timestamp == "" {
			var missing []string
			for name, v := range map[string]string{"webhook-id": id, "webhook-timestamp": timestamp, "webhook-signature": sigs} {
				if v == "" {
					missing = append(missing, name)
				}
			}
			return fail(StatusMissing, "required headers are absent: "+strings.Join(sorted(missing), ", "))
		}
		for _, entry := range strings.Fields(sigs) {
			ver, b64, ok := strings.Cut(entry, ",")
			if !ok || ver != "v1" {
				continue // other versions (for example asymmetric v1a) are not HMAC signatures
			}
			if sig, err := decodeSig("base64", b64); err == nil {
				candidates = append(candidates, sig)
			}
		}
		if len(candidates) == 0 {
			return fail(StatusInvalid, "the webhook-signature header has no usable v1 signature")
		}
		ts := timestamp
		checkFuture = true
		expected = func(secret string) ([]byte, error) {
			key, err := standardWebhooksKey(secret)
			if err != nil {
				return nil, err
			}
			return mac(sha256.New, key, []byte(id), []byte("."), []byte(ts), []byte("."), req.Body), nil
		}

	case HMAC:
		h := cfg.HMAC
		if err := cfg.Validate(); err != nil {
			return fail(StatusError, err.Error())
		}
		hf, _ := hashFor(h.Algorithm)
		alg := h.Algorithm
		if alg == "" {
			alg = "sha256"
		}
		res.Header, res.Algorithm = h.Header, "hmac-"+alg
		v := req.Header(h.Header)
		if v == "" {
			return fail(StatusMissing, "the "+h.Header+" header is absent")
		}
		if h.Prefix != "" {
			var ok bool
			if v, ok = strings.CutPrefix(v, h.Prefix); !ok {
				return fail(StatusInvalid, "the signature header does not start with "+h.Prefix)
			}
		}
		sig, err := decodeSig(h.Encoding, strings.TrimSpace(v))
		if err != nil {
			return fail(StatusInvalid, "the signature is not valid "+h.Encoding)
		}
		candidates = [][]byte{sig}
		if h.TimestampHeader != "" {
			timestamp = req.Header(h.TimestampHeader)
			if timestamp == "" {
				return fail(StatusMissing, "the "+h.TimestampHeader+" header is absent")
			}
			checkFuture = true
		}
		payload := hmacPayload(h, req, timestamp)
		expected = func(secret string) ([]byte, error) {
			key, err := hmacKey(h, secret)
			if err != nil {
				return nil, errors.New("the secret does not match the configured secret encoding")
			}
			return mac(hf, key, payload), nil
		}

	default:
		return fail(StatusError, "unsupported provider "+cfg.Provider)
	}

	// Compare every presented signature against every active secret. All secrets are always
	// evaluated so that timing does not reveal which one matched.
	var secretErr error
	for _, s := range secrets {
		want, err := expected(s.Value)
		if err != nil {
			secretErr = err
			continue
		}
		for _, got := range candidates {
			if hmac.Equal(want, got) && res.MatchedSecretID == "" {
				res.MatchedSecretID = s.ID
				res.Status = StatusValid
			}
		}
	}
	if res.Status != StatusValid {
		if secretErr != nil {
			return fail(StatusError, secretErr.Error())
		}
		return fail(StatusInvalid, "the signature does not match the request body and any active secret")
	}

	if timestamp != "" {
		ts, err := parseTimestamp(timestamp)
		if err != nil {
			return fail(StatusInvalid, "the signed timestamp is not a Unix timestamp")
		}
		age := now.Unix() - ts
		tol := cfg.tolerance()
		res.Timestamp, res.AgeSeconds, res.Tolerance = &ts, &age, tol
		if age > int64(tol) {
			return fail(StatusExpired, fmt.Sprintf("the signature is authentic but its timestamp is %d s old (tolerance %d s)", age, tol))
		}
		if checkFuture && -age > int64(tol) {
			return fail(StatusInvalid, fmt.Sprintf("the signed timestamp is %d s in the future (tolerance %d s)", -age, tol))
		}
	}
	return res
}

func sorted(s []string) []string {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s
}

// SignInput is the data needed to produce signature headers.
type SignInput struct {
	Body      []byte
	Timestamp time.Time
	MessageID string                   // Standard Webhooks webhook-id
	Header    func(name string) string // used by custom payload templates; may be nil
}

// Sign returns the headers a sender following the policy would attach.
// It exists so that users can produce correctly signed test requests for their own endpoints.
func Sign(cfg Policy, secret string, in SignInput) (map[string]string, error) {
	if in.Timestamp.IsZero() {
		in.Timestamp = time.Now()
	}
	ts := strconv.FormatInt(in.Timestamp.Unix(), 10)
	switch cfg.Provider {
	case GitHub:
		return map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(mac(sha256.New, []byte(secret), in.Body))}, nil
	case Shopify:
		return map[string]string{"X-Shopify-Hmac-Sha256": base64.StdEncoding.EncodeToString(mac(sha256.New, []byte(secret), in.Body))}, nil
	case Stripe:
		sig := mac(sha256.New, []byte(secret), []byte(ts), []byte("."), in.Body)
		return map[string]string{"Stripe-Signature": "t=" + ts + ",v1=" + hex.EncodeToString(sig)}, nil
	case StandardWebhooks:
		key, err := standardWebhooksKey(secret)
		if err != nil {
			return nil, err
		}
		if in.MessageID == "" {
			return nil, errors.New("a message id is required for Standard Webhooks signatures")
		}
		if strings.Contains(in.MessageID, ".") {
			return nil, errors.New("the message id must not contain a dot")
		}
		sig := mac(sha256.New, key, []byte(in.MessageID), []byte("."), []byte(ts), []byte("."), in.Body)
		return map[string]string{
			"webhook-id":        in.MessageID,
			"webhook-timestamp": ts,
			"webhook-signature": "v1," + base64.StdEncoding.EncodeToString(sig),
		}, nil
	case HMAC:
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
		h := cfg.HMAC
		hf, _ := hashFor(h.Algorithm)
		key, err := hmacKey(h, secret)
		if err != nil {
			return nil, errors.New("the secret does not match the configured secret encoding")
		}
		out := map[string]string{}
		header := in.Header
		if header == nil {
			header = func(string) string { return "" }
		}
		timestamp := ""
		if h.TimestampHeader != "" {
			timestamp = ts
			out[h.TimestampHeader] = ts
		}
		payload := hmacPayload(h, Request{Header: header, Body: in.Body}, timestamp)
		out[h.Header] = h.Prefix + encodeSig(h.Encoding, mac(hf, key, payload))
		return out, nil
	case None, "":
		return map[string]string{}, nil
	}
	return nil, fmt.Errorf("provider %q is not supported", cfg.Provider)
}
