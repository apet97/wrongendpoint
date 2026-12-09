package client

import (
	"context"
	"net/http"

	"github.com/apet97/wrongendpoint/pkg/api"
)

func (c *Client) ConnectTunnel(ctx context.Context, id, credential string, consent []api.TunnelConsent) (lease api.TunnelLease, err error) {
	return c.OpenTunnel(ctx, id, credential, consent, 0, true)
}

// OpenTunnel makes takeover explicit and fences recovery to the expected generation.
func (c *Client) OpenTunnel(ctx context.Context, id, credential string, consent []api.TunnelConsent, generation int64, takeover bool) (lease api.TunnelLease, err error) {
	agent := c.withCapability("Tunnel-Enrollment", credential)
	err = agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/connect", nil, api.TunnelConnect{Bindings: consent, ExpectedGeneration: generation, Takeover: takeover}, &lease)
	return
}

func (c *Client) PollTunnel(ctx context.Context, id string, lease api.TunnelLease) (poll api.TunnelPoll, err error) {
	agent := c.withCapability("Tunnel-Session", lease.Token)
	err = agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/poll", nil, struct {
		Generation int64 `json:"generation"`
	}{lease.Generation}, &poll)
	return
}

func (c *Client) ReportTunnel(ctx context.Context, id string, lease api.TunnelLease, job string, result api.TunnelResult) error {
	agent := c.withCapability("Tunnel-Session", lease.Token)
	return agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/jobs/"+job+"/report", nil, result, nil)
}
