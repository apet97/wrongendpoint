package delivery

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const (
	HeaderEventID    = "X-Wrongendpoint-Event-Id"
	HeaderDeliveryID = "X-Wrongendpoint-Delivery-Id"
	HeaderAttempt    = "X-Wrongendpoint-Attempt"
	HeaderHops       = "X-Wrongendpoint-Hops"
)

const MaxHops = 5

func Hops(header func(string) string) int {
	n, err := strconv.Atoi(header(HeaderHops))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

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

// ProjectRequest applies edits before masking, including historical overrides.
func ProjectRequest(ev *store.EventRow, ov *store.RequestOverride, body []byte, policy api.Redaction) *store.EventRow {
	input := ApplyOverride(ev, ov, body)
	projected := *ev
	projected.Method, projected.ContentType, projected.Body = input.Method, input.ContentType, input.Body
	projected.Headers = make([]api.Header, len(input.Headers))
	for i, h := range input.Headers {
		projected.Headers[i] = api.Header{Name: h[0], Value: h[1]}
	}
	projected.Project(policy)
	return &projected
}

func BuildRequest(ctx context.Context, ev *store.EventRow, transform *rules.Transform, ov *store.RequestOverride, bodyOverride []byte, destURL string) (*rules.OutRequest, error) {
	return BuildRequestWithMapping(ctx, nil, ev, transform, ov, bodyOverride, destURL, false)
}

func BuildRequestWithMapping(ctx context.Context, st *store.Store, ev *store.EventRow, transform *rules.Transform, ov *store.RequestOverride, bodyOverride []byte, destURL string, protected bool) (*rules.OutRequest, error) {
	in := ApplyOverride(ev, ov, bodyOverride)
	var t rules.Transform
	if transform != nil {
		t = *transform
	}
	compiled, err := rules.CompileTransformProfile(t, rules.LegacyRouteCEL)
	if err != nil {
		return nil, err
	}
	out, err := compiled.Apply(ctx, in, destURL)
	if err != nil {
		return nil, err
	}
	if t.Mapping != nil {
		if st == nil {
			return nil, fmt.Errorf("a mapping revision could not be loaded")
		}
		profile, err := st.MappingProfile(ctx, ev.WorkspaceID, t.Mapping.ID, t.Mapping.Revision)
		if err != nil {
			return nil, fmt.Errorf("the pinned mapping revision is unavailable")
		}
		mapping, err := schema.CompileMapping(profile.Definition)
		if err != nil {
			return nil, fmt.Errorf("the pinned mapping revision is invalid")
		}
		result, err := mapping.EvaluateWithProvenance(ctx, in.Body, in.Vars(), schema.PinnedInputs{Clock: &ev.ReceivedAt, ID: ev.ID}, protected)
		if err != nil {
			return nil, fmt.Errorf("the pinned mapping could not process the request")
		}
		out.Body, out.BodyModified, out.Protected = []byte(result.Output), true, result.Protected
		out.Headers = slices.DeleteFunc(out.Headers, func(h [2]string) bool {
			switch strings.ToLower(h[0]) {
			case "content-type", "content-encoding", "content-md5", "digest", "content-digest":
				return true
			default:
				return false
			}
		})
		contentType := map[string]string{"json": "application/json", "xml": "application/xml", "csv": "text/csv", "form": "application/x-www-form-urlencoded"}
		out.Headers = append(out.Headers, [2]string{"Content-Type", contentType[result.Format]})
	}
	if ov != nil && ov.HasBody {
		out.BodyModified = true
	}
	return out, nil
}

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

func IsSensitiveHeader(name string) bool { return redact.IsSensitiveHeader(name) }

// PublisherSignature signs the final stored body once per current or overlap
// key. The logical delivery ID stays unchanged across physical attempts.
func PublisherSignature(body []byte, deliveryID string, keys []string, now time.Time) ([][2]string, error) {
	signatures := make([]string, 0, len(keys))
	for _, key := range keys {
		h, err := signature.Sign(signature.Policy{Provider: signature.StandardWebhooks}, key,
			signature.SignInput{Body: body, MessageID: deliveryID, Timestamp: now})
		if err != nil {
			return nil, err
		}
		signatures = append(signatures, h["webhook-signature"])
	}
	return [][2]string{{"Content-Type", "application/json"}, {"webhook-id", deliveryID},
		{"webhook-timestamp", strconv.FormatInt(now.Unix(), 10)}, {"webhook-signature", strings.Join(signatures, " ")},
		{HeaderDeliveryID, deliveryID}}, nil
}
