package client

import (
	"context"
	"net/http"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (c *Client) ConnectTunnel(ctx context.Context, id, credential string, consent []api.TunnelConsent) (lease api.TunnelLease, err error) {
	return c.OpenTunnel(ctx, id, credential, consent, 0, false)
}

// OpenTunnel makes takeover explicit and fences recovery to the expected generation.
func (c *Client) OpenTunnel(ctx context.Context, id, credential string, consent []api.TunnelConsent, generation int64, takeover bool) (lease api.TunnelLease, err error) {
	return c.ConnectTunnelRequest(ctx, id, credential, NewTunnelConnect(consent, generation, takeover))
}

// NewTunnelConnect creates a connection request whose identity can be reused after a lost response.
func NewTunnelConnect(consent []api.TunnelConsent, generation int64, takeover bool) api.TunnelConnect {
	return api.TunnelConnect{Nonce: "we_connect_" + ids.Token(32), Bindings: consent, ExpectedGeneration: generation, Takeover: takeover}
}

// ConnectTunnelRequest replays the same connection when called again with the original request.
func (c *Client) ConnectTunnelRequest(ctx context.Context, id, credential string, req api.TunnelConnect) (lease api.TunnelLease, err error) {
	agent := c.withCapability("Tunnel-Enrollment", credential)
	err = agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/connect", nil, req, &lease)
	return
}

func (c *Client) PollTunnel(ctx context.Context, id string, lease api.TunnelLease) (poll api.TunnelPoll, err error) {
	agent := c.withCapability("Tunnel-Session", lease.Token)
	err = agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/poll", nil, struct {
		Generation int64 `json:"generation"`
	}{lease.Generation}, &poll)
	return
}

func (c *Client) CheckTunnelDispatch(ctx context.Context, id string, lease api.TunnelLease, d api.TunnelDispatch) error {
	agent := c.withCapability("Tunnel-Session", lease.Token)
	return agent.Do(ctx, http.MethodPost,
		"/tunnel-agent/"+id+"/dispatch-check", nil, api.TunnelDispatchCheck{
			AttemptID: d.AttemptID, Generation: lease.Generation, InstallationGeneration: lease.InstallationGeneration,
		}, nil)
}

func (c *Client) ReportTunnel(ctx context.Context, id string, lease api.TunnelLease, job string, result api.TunnelResult) error {
	agent := c.withCapability("Tunnel-Session", lease.Token)
	return agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/jobs/"+job+"/report", nil, result, nil)
}
