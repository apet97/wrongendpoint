package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/apet97/wrongendpoint/pkg/api"
)

// PublishWebhook sends a catalog event. Persist key with the initiating
// operation and reuse it to recover a receipt after an uncertain response.
func (c *Client) PublishWebhook(ctx context.Context, app, topic string, payload json.RawMessage, key string) (api.Publication, error) {
	var publication api.Publication
	if key == "" {
		return publication, errors.New("publishing requires an idempotency key")
	}
	body := struct {
		Topic   string `json:"topic"`
		Payload string `json:"payload"`
	}{topic, string(payload)}
	err := c.do(ctx, http.MethodPost, "/publishers/"+app+"/publications", nil, body, &publication, key)
	return publication, err
}

// SubscriberPortal authenticates the customer capability independently of
// the client's workspace token.
func (c *Client) SubscriberPortal(ctx context.Context, capability string) (analytics api.SubscriberAnalytics, err error) {
	portal := *c
	portal.Token, portal.authorizationScheme = capability, "Subscriber"
	err = portal.Do(ctx, http.MethodGet, "/subscriber-portal", nil, nil, &analytics)
	return
}
