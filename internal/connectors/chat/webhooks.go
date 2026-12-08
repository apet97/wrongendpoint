package chat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func Slack() connectors.Driver {
	return webhook("slack", "Slack", func(u *url.URL) bool {
		return (u.Hostname() == "hooks.slack.com" || u.Hostname() == "hooks.slack-gov.com") && strings.HasPrefix(u.Path, "/services/")
	}, "application/json", func(text string) any { return map[string]any{"text": text, "mrkdwn": false} })
}

func Pumble() connectors.Driver {
	return webhook("pumble", "Pumble", func(u *url.URL) bool {
		parts := strings.Split(u.Path, "/")
		return u.Hostname() == "api.pumble.com" && len(parts) == 6 && parts[1] == "workspaces" &&
			parts[2] != "" && parts[3] == "incomingWebhooks" && parts[4] == "postMessage" && parts[5] != ""
	}, "application/x-www-form-urlencoded", func(text string) any { return map[string]any{"text": text} })
}

func Teams() connectors.Driver {
	return webhook("teams", "Microsoft Teams", func(u *url.URL) bool {
		return strings.HasSuffix(u.Hostname(), ".webhook.office.com") ||
			strings.HasSuffix(u.Hostname(), ".logic.azure.com") ||
			strings.HasSuffix(u.Hostname(), ".api.powerplatform.com")
	}, "application/json", func(text string) any {
		return map[string]any{"type": "message", "attachments": []any{map[string]any{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"content": map[string]any{"type": "AdaptiveCard", "version": "1.2", "body": []any{
				map[string]any{"type": "TextBlock", "text": text, "wrap": true},
			}},
		}}}
	})
}

func Discord() connectors.Driver {
	return webhook("discord", "Discord", func(u *url.URL) bool {
		return u.Hostname() == "discord.com" && strings.HasPrefix(u.Path, "/api/webhooks/")
	}, "application/json", func(text string) any {
		return map[string]any{"content": text, "allowed_mentions": map[string]any{"parse": []string{}}}
	})
}

func webhook(id, label string, hosted func(*url.URL) bool, contentType string, body func(string) any) connectors.Driver {
	return connectors.Driver{
		ConnectorAction: connectors.Required(connectors.Action(id+".webhook", label+" webhook", "The webhook endpoint returned HTTP 2xx. Channel delivery is independent.", connectors.Payload("Message", 2000))),
		ValidateBinding: func(b connectors.Binding, p *outbound.Policy) bool {
			u, err := url.Parse(b.Target)
			return err == nil && (u.Path == "" || u.Path == "/") && u.RawPath == "" && u.RawQuery == "" && !u.ForceQuery &&
				connectors.HTTP(b, p) && (hosted(u) || b.Addr().IsLoopback()) &&
				b.Resource != "" && len(b.TargetDigest) == 64 && b.Qualifier == ""
		},
		CheckCredential: func(b connectors.Binding, a *api.DestinationAuth, p *outbound.Policy) bool {
			if a == nil || a.Type != "bearer" || connectors.Digest(a.Token) != b.TargetDigest ||
				outbound.OriginOf(a.Token) != outbound.OriginOf(b.Target) || p.CheckPinnedHTTP(a.Token, b.Addr()) != nil {
				return false
			}
			u, _ := url.Parse(a.Token)
			return u.Path != "" && u.Path != "/" && (hosted(u) || b.Addr().IsLoopback())
		},
		Prepare: func(b connectors.Binding, in api.ConnectorInput) (connectors.Send, error) {
			text := connectors.Text(in.Payload)
			if text == "" {
				return nil, connectors.ErrInput
			}
			data, err := json.Marshal(body(text))
			if err != nil {
				return nil, connectors.ErrInput
			}
			if contentType == "application/x-www-form-urlencoded" {
				data = []byte(url.Values{"payload": {string(data)}}.Encode())
			}
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) connectors.Status {
				return connectors.SendHTTP(ctx, c, b, a.Token, http.MethodPost, [][2]string{{"Content-Type", contentType}}, data)
			}, nil
		},
	}
}
