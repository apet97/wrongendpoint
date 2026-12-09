package connectors

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func HTTPAction() Driver {
	return Driver{
		ConnectorAction: Action("http.post", "HTTP request", "The receiver returned an HTTP 2xx response.", Payload("Request body", MaxPayload),
			api.ConnectorField{Name: "idempotency_key", Label: "Receiver Idempotency-Key", MaxBytes: 200},
			api.ConnectorField{Name: "x_idempotency_key", Label: "Receiver X-Idempotency-Key", MaxBytes: 200}),
		ValidateBinding: func(b Binding, p *outbound.Policy) bool { return HTTP(b, p) && b.Resource == "" && b.Qualifier == "" },
		CheckCredential: func(_ Binding, a *api.DestinationAuth, _ *outbound.Policy) bool {
			return a == nil || Basic(a) && !strings.Contains(a.Username, ":") ||
				a != nil && a.Type == "bearer" && a.Token != "" && HeaderValue(a.Token)
		},
		Prepare: func(b Binding, in api.ConnectorInput) (Send, error) {
			headers := [][2]string{{"Content-Type", "application/octet-stream"}}
			for _, h := range [][2]string{{"Idempotency-Key", Text(in.ReplayHeader)}, {"X-Idempotency-Key", Text(in.XReplayHeader)}} {
				if !HeaderValue(h[1]) {
					return nil, ErrInput
				}
				if h[1] != "" {
					headers = append(headers, h)
				}
			}
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) Status {
				if a != nil {
					value := "Bearer " + a.Token
					if a.Type == "basic" {
						value = "Basic " + base64.StdEncoding.EncodeToString([]byte(a.Username+":"+a.Password))
					}
					headers = append(headers, [2]string{"Authorization", value})
				}
				return SendHTTP(ctx, c, b, b.Target, http.MethodPost, headers, []byte(Text(in.Payload)))
			}, nil
		},
	}
}

func HeaderValue(s string) bool {
	for _, r := range s {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

func SendHTTP(ctx context.Context, c *outbound.Client, b Binding, target, method string, headers [][2]string, body []byte) Status {
	resp, err := c.DoPinned(ctx, outbound.Request{Method: method, URL: target, Headers: headers, Body: body, Timeout: Timeout, MaxResponseBytes: 1}, b.Addr())
	if err != nil {
		if outbound.IsBlocked(err) {
			return Rejected
		}
		return Ambiguous
	}
	if resp.Status >= 200 && resp.Status < 300 {
		return Acknowledged
	}
	// Servers can commit an effect before reporting a 5xx error.
	if resp.Status >= 500 || resp.Status == http.StatusRequestTimeout || resp.Status == http.StatusSwitchingProtocols {
		return Ambiguous
	}
	return Rejected
}
