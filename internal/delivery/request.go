package delivery

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/internal/signature"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// Headers that identify a delivery to the destination.
const (
	HeaderEventID    = "X-Wrongendpoint-Event-Id"
	HeaderDeliveryID = "X-Wrongendpoint-Delivery-Id"
	HeaderAttempt    = "X-Wrongendpoint-Attempt"
	HeaderHops       = "X-Wrongendpoint-Hops"
)

// MaxHops bounds forwarding chains between WrongEndpoint endpoints so that a route that
// (directly or indirectly) targets its own endpoint cannot loop forever.
const MaxHops = 5

// Hops returns the forwarding depth recorded on an inbound request.
func Hops(header func(string) string) int {
	n, err := strconv.Atoi(header(HeaderHops))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ApplyOverride returns the rule input for an event with the explicit edits of a replay
// applied. The stored event is not modified.
func ApplyOverride(ev *store.EventRow, ov *store.RequestOverride, bodyOverride []byte) *rules.Input {
	in := ev.Input()
	if ov == nil {
		return in
	}
	if ov.Method != "" {
		in.Method = ov.Method
	}
	if len(ov.RemoveHeaders) > 0 || len(ov.SetHeaders) > 0 {
		drop := map[string]bool{}
		for _, name := range ov.RemoveHeaders {
			drop[http.CanonicalHeaderKey(name)] = true
		}
		for _, h := range ov.SetHeaders {
			drop[http.CanonicalHeaderKey(h.Name)] = true
		}
		kept := in.Headers[:0:0]
		for _, h := range in.Headers {
			if !drop[http.CanonicalHeaderKey(h[0])] {
				kept = append(kept, h)
			}
		}
		for _, h := range ov.SetHeaders {
			kept = append(kept, [2]string{h.Name, h.Value})
			if http.CanonicalHeaderKey(h.Name) == "Content-Type" {
				in.ContentType = h.Value
			}
		}
		in.Headers = kept
	}
	if ov.HasBody {
		in.Body = bodyOverride
		if in.Body == nil {
			in.Body = []byte{}
		}
	}
	return in
}

// BuildRequest renders the outbound request of a delivery: event (with replay edits)
// transformed by the route transform snapshot, addressed to the destination URL.
// It is deterministic, so every retry of a delivery sends the same request.
func BuildRequest(ctx context.Context, ev *store.EventRow, transform *rules.Transform, ov *store.RequestOverride, bodyOverride []byte, destURL string) (*rules.OutRequest, error) {
	in := ApplyOverride(ev, ov, bodyOverride)
	var t rules.Transform
	if transform != nil {
		t = *transform
	}
	compiled, err := rules.CompileTransform(t)
	if err != nil {
		return nil, err
	}
	out, err := compiled.Apply(ctx, in, destURL)
	if err != nil {
		return nil, err
	}
	if ov != nil && ov.HasBody {
		out.BodyModified = true
	}
	return out, nil
}

// DeliveryIdentity is added to every outbound delivery request.
type DeliveryIdentity struct {
	EventID    string
	DeliveryID string
	Attempt    int
	Hops       int
}

func setHeader(headers [][2]string, name, value string) [][2]string {
	canon := http.CanonicalHeaderKey(name)
	out := headers[:0:0]
	for _, h := range headers {
		if http.CanonicalHeaderKey(h[0]) != canon {
			out = append(out, h)
		}
	}
	return append(out, [2]string{canon, value})
}

// Finalize adds identity headers and destination authentication to a rendered request.
// It returns the headers to send and a masked copy that is safe to store and display.
func Finalize(req *rules.OutRequest, id DeliveryIdentity, auth *api.DestinationAuth, now time.Time) (send [][2]string, display []api.Header, err error) {
	h := req.Headers
	if id.DeliveryID != "" {
		h = setHeader(h, HeaderEventID, id.EventID)
		h = setHeader(h, HeaderDeliveryID, id.DeliveryID)
		h = setHeader(h, HeaderAttempt, strconv.Itoa(id.Attempt))
	}
	h = setHeader(h, HeaderHops, strconv.Itoa(id.Hops+1))
	masked := map[string]string{}
	if auth != nil {
		switch auth.Type {
		case "bearer":
			h = setHeader(h, "Authorization", "Bearer "+auth.Token)
			masked["Authorization"] = "Bearer ••••••••"
		case "basic":
			cred := base64.StdEncoding.EncodeToString([]byte(auth.Username + ":" + auth.Password))
			h = setHeader(h, "Authorization", "Basic "+cred)
			masked["Authorization"] = "Basic ••••••••"
		case "header":
			if !rules.ValidHeaderName(auth.Header) || !rules.ValidHeaderValue(auth.Value) {
				return nil, nil, fmt.Errorf("destination authentication header is invalid")
			}
			h = setHeader(h, auth.Header, auth.Value)
			masked[http.CanonicalHeaderKey(auth.Header)] = "••••••••"
		case "hmac":
			msgID := id.DeliveryID
			if msgID == "" {
				msgID = "test_" + strconv.FormatInt(now.UnixNano(), 36)
			}
			signed, err := signature.Sign(signature.Policy{Provider: signature.StandardWebhooks}, auth.Secret,
				signature.SignInput{Body: req.Body, Timestamp: now, MessageID: msgID})
			if err != nil {
				return nil, nil, fmt.Errorf("destination signing secret is invalid: %w", err)
			}
			for _, name := range []string{"webhook-id", "webhook-timestamp", "webhook-signature"} {
				h = setHeader(h, name, signed[name])
			}
		}
	}
	display = make([]api.Header, 0, len(h))
	for _, x := range h {
		v := x[1]
		if m, ok := masked[http.CanonicalHeaderKey(x[0])]; ok {
			v = m
		} else if IsSensitiveHeader(x[0]) {
			v = "••••••••"
		}
		display = append(display, api.Header{Name: x[0], Value: v})
	}
	return h, display, nil
}

var sensitiveHeaders = map[string]bool{
	"Authorization": true, "Proxy-Authorization": true, "Cookie": true, "Set-Cookie": true, "X-Api-Key": true,
	"X-Auth-Token": true, "X-Amz-Security-Token": true, "X-Csrf-Token": true, "Api-Key": true, "X-Access-Token": true,
}

// IsSensitiveHeader reports whether a header normally carries credentials.
func IsSensitiveHeader(name string) bool {
	c := http.CanonicalHeaderKey(name)
	if sensitiveHeaders[c] {
		return true
	}
	l := strings.ToLower(name)
	return strings.Contains(l, "secret") || strings.Contains(l, "password") || strings.HasSuffix(l, "-token") || strings.HasSuffix(l, "-api-key")
}
