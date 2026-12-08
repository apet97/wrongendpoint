package client

import (
	"context"
	"net/http"

	"github.com/apet97/wrongendpoint/pkg/api"
)

func (c *Client) ConnectTunnel(ctx context.Context, id, credential string, consent []api.TunnelConsent) (lease api.TunnelLease, err error) {
	agent := *c
	agent.Token, agent.authorizationScheme = credential, "Tunnel-Enrollment"
	err = agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/connect", nil, api.TunnelConnect{Bindings: consent}, &lease)
	return
}

func (c *Client) PollTunnel(ctx context.Context, id string, lease api.TunnelLease) (poll api.TunnelPoll, err error) {
	agent := *c
	agent.Token, agent.authorizationScheme = lease.Token, "Tunnel-Session"
	err = agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/poll", nil, struct {
		Generation int64 `json:"generation"`
	}{lease.Generation}, &poll)
	return
}

func (c *Client) ReportTunnel(ctx context.Context, id string, lease api.TunnelLease, job string, result api.TunnelResult) error {
	agent := *c
	agent.Token, agent.authorizationScheme = lease.Token, "Tunnel-Session"
	return agent.Do(ctx, http.MethodPost, "/tunnel-agent/"+id+"/jobs/"+job+"/report", nil, result, nil)
}
