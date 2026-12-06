package client

import (
	"context"
	"github.com/apet97/wrongendpoint/pkg/api"
	"net/http"
)

func (c *Client) AlertRules(ctx context.Context, o ListOptions) (out api.Page[api.AlertRule], err error) {
	return out, c.get(ctx, "/alert-rules", o.values(), &out)
}
func (c *Client) AlertHistory(ctx context.Context, o ListOptions) (out api.Page[api.AlertFiring], err error) {
	return out, c.get(ctx, "/alert-history", o.values(), &out)
}
func (c *Client) AlertRule(ctx context.Context, id string) (out api.AlertRule, err error) {
	return out, c.get(ctx, "/alert-rules/"+id, nil, &out)
}
func (c *Client) CreateAlertRule(ctx context.Context, b api.AlertInput) (out api.AlertRule, err error) {
	return out, c.Do(ctx, http.MethodPost, "/alert-rules", nil, b, &out)
}
func (c *Client) ReplaceAlertRule(ctx context.Context, id string, b api.AlertInput) (out api.AlertRule, err error) {
	return out, c.Do(ctx, http.MethodPut, "/alert-rules/"+id, nil, b, &out)
}
func (c *Client) DeleteAlertRule(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodDelete, "/alert-rules/"+id, nil, nil, nil)
}
