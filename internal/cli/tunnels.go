package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/testkit"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

func (a *app) listenTunnel(ctx context.Context, id, manifest string, takeover bool) error {
	if !ids.Valid(id) || manifest == "" {
		return &exitError{ExitUsage, "provide a tunnel ID and --bindings <consent.json>"}
	}
	credential := os.Getenv("WRONGENDPOINT_TUNNEL_ENROLLMENT")
	if credential == "" {
		return &exitError{ExitAuth, "set WRONGENDPOINT_TUNNEL_ENROLLMENT to the issued enrollment credential"}
	}
	server := a.urlFlag
	if server == "" {
		server = os.Getenv("WRONGENDPOINT_URL")
	}
	if server == "" {
		cfg, err := a.loadConfig()
		if err != nil {
			return err
		}
		server = cfg.Profiles[a.profileName(cfg)].URL
	}
	origin, err := url.Parse(server)
	if err != nil || origin == nil || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.ForceQuery ||
		origin.Fragment != "" || (origin.Path != "" && origin.Path != "/") {
		return &exitError{ExitUsage, "provide the installation origin with --url or WRONGENDPOINT_URL"}
	}
	addr, _ := netip.ParseAddr(origin.Hostname())
	if origin.Scheme != "https" && !(origin.Scheme == "http" && addr.IsLoopback()) {
		return &exitError{ExitUsage, "use HTTPS for the installation, or HTTP on a numeric loopback address"}
	}
	services, err := readTunnelConsent(manifest, origin)
	if err != nil {
		return err
	}
	policy := outbound.Policy{Mode: "trusted", Origin: origin.String()}
	transport := outbound.NewClient(policy, "WrongEndpoint tunnel agent")
	defer transport.Close()
	c := client.New(origin.String(), "")
	c.HTTP = transport.HTTPClient(6 * time.Second)
	manifestBindings := make([]api.TunnelConsent, 0, len(services))
	for _, b := range services {
		manifestBindings = append(manifestBindings, b)
	}
	var lease api.TunnelLease
	connect := client.NewTunnelConnect(manifestBindings, 0, takeover)
	for ctx.Err() == nil {
		if lease.Token == "" {
			var err error
			lease, err = c.ConnectTunnelRequest(ctx, id, credential, connect)
			if err != nil {
				var apiErr *client.Error
				if errors.As(err, &apiErr) && apiErr.Status < 500 && apiErr.Status != 429 && apiErr.Code != "transmission_active" {
					if apiErr.Code == "tunnel_session_active" {
						return &exitError{ExitAuth, "an agent is already connected. Use --takeover to replace it"}
					}
					return &exitError{ExitAuth, "named tunnel enrollment was denied"}
				}
				if !waitTunnel(ctx) {
					break
				}
				continue
			}
			fmt.Fprintf(a.errOut, "Connected named tunnel %s (generation %d)\n", id, lease.Generation)
		}
		start := time.Now()
		poll, err := c.PollTunnel(ctx, id, lease)
		if err != nil {
			var apiErr *client.Error
			if errors.As(err, &apiErr) && apiErr.Status == 401 {
				if apiErr.Code != "tunnel_lease_expired" {
					return &exitError{ExitAuth, "named tunnel session was replaced or revoked"}
				}
				connect, lease = client.NewTunnelConnect(manifestBindings, lease.Generation, false), api.TunnelLease{}
			}
			if !waitTunnel(ctx) {
				break
			}
			continue
		}
		if d := poll.Dispatch; d != nil {
			result := dispatchTunnel(ctx, *d, lease, services, start, func(ctx context.Context) error {
				return c.CheckTunnelDispatch(ctx, id, lease, *d)
			})
			if err := c.ReportTunnel(ctx, id, lease, d.JobID, result); err != nil {
				fmt.Fprintf(a.errOut, "Settlement could not be confirmed for %s\n", d.JobID)
			} else if a.json() {
				if err := json.NewEncoder(a.out).Encode(result); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(a.out, "%s %s\n", d.JobID, result.Outcome)
			}
		}
		if !waitTunnel(ctx) {
			break
		}
	}
	return nil
}

func waitTunnel(ctx context.Context) bool {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func readTunnelConsent(file string, server *url.URL) (map[string]api.TunnelConsent, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var consents []api.TunnelConsent
	decoder := json.NewDecoder(io.LimitReader(f, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&consents); err != nil || decoder.Decode(new(any)) != io.EOF || len(consents) == 0 || len(consents) > 16 {
		return nil, &exitError{ExitUsage, "supply a JSON array of one to sixteen service bindings"}
	}
	services := make(map[string]api.TunnelConsent, len(consents))
	for _, b := range consents {
		if _, exists := services[b.ID]; exists || !ids.Valid(b.ID) || !ids.Valid(b.SourceID) || (b.Action != "execute" && b.Action != "mirror" && b.Action != "return") || !validTunnelMethod(b.Method) {
			return nil, &exitError{ExitUsage, "the manifest contains an invalid or duplicate binding"}
		}
		if b.Action == "return" {
			if _, err := outbound.AgentReturnTarget(b.LocalURL); err != nil {
				return nil, &exitError{ExitUsage, "use the exact designated return URL"}
			}
		} else if _, err := outbound.AgentServicePolicy(b.LocalURL); err != nil || outbound.OriginOf(server.String()) == outbound.OriginOf(b.LocalURL) {
			return nil, &exitError{ExitUsage, "bind each service to an exact loopback URL outside the installation origin"}
		}
		names, err := outbound.AgentConsentHeaders(b.AllowedHeaders)
		if err != nil || (b.Action == "return" && len(names) > 0) {
			return nil, &exitError{ExitUsage, "the manifest has invalid application header consent"}
		}
		b.AllowedHeaders = names
		services[b.ID] = b
	}
	return services, nil
}

func validTunnelMethod(method string) bool {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE":
		return true
	}
	return false
}

func dispatchTunnel(ctx context.Context, d api.TunnelDispatch, lease api.TunnelLease, services map[string]api.TunnelConsent, started time.Time, check func(context.Context) error) api.TunnelResult {
	r := api.TunnelResult{AttemptID: d.AttemptID, Generation: lease.Generation, Outcome: "denied"}
	consent, ok := services[d.Binding.ID]
	deadline := started.Add(5 * time.Second)
	if d.ExpiresAt.Before(deadline) {
		deadline = d.ExpiresAt
	}
	if !ok || !equalTunnelConsent(consent, d.Binding) || d.Generation != lease.Generation || lease.InstallationGeneration == "" ||
		d.InstallationGeneration != lease.InstallationGeneration || len(d.Body) > 64<<10 || !time.Now().Before(deadline) || ctx.Err() != nil {
		return r
	}
	policy, err := outbound.AgentServicePolicy(consent.LocalURL)
	if consent.Action == "return" && len(d.ReturnEnvelope) == 52 {
		policy, err = outbound.AgentReturnPolicy(consent.LocalURL, d.ReturnPolicy)
	} else if d.ReturnEnvelope != "" {
		return r
	}
	if err != nil {
		return r
	}
	c := outbound.NewClient(policy, "WrongEndpoint tunnel agent")
	defer c.Close()
	headers := [][2]string{{"X-Wrongendpoint-Transmission-Id", d.AttemptID}}
	totalHeaderBytes := 0
	for _, h := range d.Headers {
		totalHeaderBytes += len(h.Name) + len(h.Value)
		if h.Sensitive || !outbound.AgentHeaderAllowed(h.Name, h.Value, consent.AllowedHeaders) || len(d.Headers) > 100 || totalHeaderBytes > 16<<10 {
			return r
		}
		headers = append(headers, [2]string{h.Name, h.Value})
	}

	if d.ContentType != "" {
		if len(d.ContentType) > 1024 || !outbound.AgentHeaderAllowed("Content-Type", d.ContentType, nil) {
			return r
		}
		headers = append(headers, [2]string{"Content-Type", d.ContentType})
	}
	wire, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	if err := check(wire); err != nil {
		return r
	}
	response, err := c.Do(wire, outbound.Request{URL: consent.LocalURL, Method: consent.Method,
		Body: d.Body, Headers: headers, Timeout: 5 * time.Second, MaxResponseBytes: 64 << 10, ReturnEnvelope: d.ReturnEnvelope})
	if err != nil {
		r.Outcome = "ambiguous"
		return r
	}
	r.ResponseStatus = response.Status
	r.Outcome = "failed"
	if consent.Action == "execute" && len(d.Assertions) > 0 {
		obs := testkit.Observation{Status: response.Status, Body: response.Body, DurationMs: int(response.Duration.Milliseconds()), SkipEventAssertions: true}
		for _, h := range response.Headers {
			obs.Headers = append(obs.Headers, api.Header{Name: h[0], Value: h[1]})
		}
		if !response.Truncated && testkit.Passed(testkit.Evaluate(d.Assertions, obs)) {
			r.Outcome = "succeeded"
		}
	} else if response.Status >= 200 && response.Status < 300 {
		r.Outcome = "succeeded"
	}
	return r
}

func equalTunnelConsent(a, b api.TunnelConsent) bool {
	return a.ID == b.ID && a.LocalURL == b.LocalURL && a.Method == b.Method && a.Action == b.Action &&
		a.SourceID == b.SourceID && slices.Equal(a.AllowedHeaders, b.AllowedHeaders)
}
