package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/testkit"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

func (a *app) readData(v string) (string, error) {
	switch {
	case v == "-":
		raw, err := io.ReadAll(io.LimitReader(a.in, 64<<20))
		return string(raw), err
	case strings.HasPrefix(v, "@"):
		raw, err := os.ReadFile(v[1:])
		return string(raw), err
	}
	return v, nil
}

func parseHeaders(list []string) ([]api.Header, error) {
	var out []api.Header
	for _, h := range list {
		k, v, ok := strings.Cut(h, ":")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, &exitError{ExitUsage, fmt.Sprintf("header %q must be 'Name: value'", h)}
		}
		out = append(out, api.Header{Name: strings.TrimSpace(k), Value: strings.TrimSpace(v)})
	}
	return out, nil
}

func encodeBody(body string) (string, string) {
	if utf8.ValidString(body) {
		return body, ""
	}
	return base64.StdEncoding.EncodeToString([]byte(body)), "base64"
}

func (a *app) sendCmd() *cobra.Command {
	var data, template, method, path, provider, secret string
	var headers []string
	var sign bool
	cmd := &cobra.Command{
		Use:   "send <endpoint>",
		Short: "Submit a payload to an endpoint",
		Long: `Submit a request to one of your endpoints through the complete ingest pipeline:
signature verification, schema validation, routing and storage.

The body comes from --data (text, @file, or - for standard input) or from a sample
--template. With --sign the request is signed with the endpoint's verification policy
and stored secret; with --provider and --secret it is signed with a secret you supply.`,
		Example: `  wrongendpoint send "Stripe test" --template stripe.payment_intent.succeeded --sign
  wrongendpoint send github --data @push.json --header 'X-GitHub-Event: push' --provider github --secret "$GITHUB_SECRET"
  cat payload.json | wrongendpoint send orders --data - -o json`,
		Args: exactArgs(1, "<endpoint id or name>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			id, err := resolveEndpoint(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			in := api.SendInput{Method: strings.ToUpper(method), Path: path}
			if template != "" {
				templates, err := c.Templates(cmd.Context())
				if err != nil {
					return err
				}
				found := false
				for _, t := range templates {
					if t.ID == template {
						in.Method, in.Headers, in.Body, found = t.Method, t.Headers, t.Body, true
					}
				}
				if !found {
					return &exitError{ExitNotFound, fmt.Sprintf("no template %q; run `wrongendpoint templates list`", template)}
				}
			}
			if data != "" {
				body, err := a.readData(data)
				if err != nil {
					return err
				}
				in.Body, in.BodyEncoding = encodeBody(body)
			}
			extra, err := parseHeaders(headers)
			if err != nil {
				return err
			}
			in.Headers = append(in.Headers, extra...)
			switch {
			case provider != "":
				if secret == "" {
					secret = os.Getenv("WRONGENDPOINT_SIGNING_SECRET")
				}
				in.Signing = &api.SigningSpec{Provider: provider, Secret: secret}
			case sign:
				in.Signing = &api.SigningSpec{Provider: "none", UseEndpointPolicy: true}
			}
			res, err := c.Send(cmd.Context(), id, in)
			if err != nil {
				return err
			}
			return a.render(res, func(w *tabwriter.Writer) {
				fmt.Fprintf(w, "Event:\t%s\nResponse:\t%d\nSignature:\t%s\nSchema:\t%s\nDeliveries scheduled:\t%d\n", res.EventID, res.ResponseStatus, verificationMark(res.VerificationStatus), res.SchemaStatus, res.RouteCount)
			})
		},
	}
	f := cmd.Flags()
	f.StringVarP(&data, "data", "d", "", "request body: text, @file, or - for standard input")
	f.StringVar(&template, "template", "", "sample payload id (see `templates list`)")
	f.StringVarP(&method, "method", "X", "", "HTTP method (default POST)")
	f.StringVar(&path, "path", "", "path below the endpoint URL")
	f.StringArrayVarP(&headers, "header", "H", nil, "request header 'Name: value' (repeatable)")
	f.BoolVar(&sign, "sign", false, "sign with the endpoint's verification policy and stored secret")
	f.StringVar(&provider, "provider", "", "sign as this provider: github, stripe, shopify, standard_webhooks, slack, twilio, paddle, square")
	f.StringVar(&secret, "secret", "", "secret for --provider (or WRONGENDPOINT_SIGNING_SECRET)")
	return cmd
}

func (a *app) signCmd() *cobra.Command {
	var provider, secret, data, messageID, rawURL, contentType string
	var timestamp int64
	cmd := &cobra.Command{
		Use:   "sign",
		Short: "Compute webhook signature headers locally",
		Long: `Compute the signature headers a provider would send for a payload and a secret.
The computation happens on your machine; nothing is sent to the server.`,
		Example: `  wrongendpoint sign --provider github --secret "$SECRET" --data @payload.json
  curl -X POST http://localhost:3000/webhooks -d @payload.json $(wrongendpoint sign --provider stripe --secret whsec_x --data @payload.json -o json | jq -r '.[] | "-H \(.name):\(.value)"')`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if secret == "" {
				secret = os.Getenv("WRONGENDPOINT_SIGNING_SECRET")
			}
			if provider == "" || secret == "" {
				return &exitError{ExitUsage, "--provider and --secret (or WRONGENDPOINT_SIGNING_SECRET) are required"}
			}
			body, err := a.readData(data)
			if err != nil {
				return err
			}
			in := signature.SignInput{URL: rawURL, Header: func(name string) string {
				if name == "Content-Type" {
					return contentType
				}
				return ""
			}, Body: []byte(body), MessageID: messageID}
			if timestamp > 0 {
				in.Timestamp = time.Unix(timestamp, 0)
			}
			if in.MessageID == "" {
				in.MessageID = "msg_" + ids.Token(12)
			}
			headers, err := signature.Sign(signature.Policy{Provider: provider}, secret, in)
			if err != nil {
				return &exitError{ExitUsage, err.Error()}
			}
			var list []api.Header
			for _, name := range sortedKeys(headers) {
				list = append(list, api.Header{Name: name, Value: headers[name]})
			}
			return a.render(list, func(w *tabwriter.Writer) {
				for _, h := range list {
					fmt.Fprintf(w, "%s: %s\n", h.Name, h.Value)
				}
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&provider, "provider", "", "github, stripe, shopify, standard_webhooks, slack, twilio, paddle or square")
	f.StringVar(&rawURL, "notification-url", "", "exact public URL for Twilio or Square")
	f.StringVar(&contentType, "content-type", "application/json", "body media type for Twilio")
	f.StringVar(&secret, "secret", "", "signing secret (or WRONGENDPOINT_SIGNING_SECRET)")
	f.StringVarP(&data, "data", "d", "-", "payload: text, @file, or - for standard input")
	f.Int64Var(&timestamp, "timestamp", 0, "Unix timestamp to sign (default: now)")
	f.StringVar(&messageID, "message-id", "", "webhook-id for Standard Webhooks (default: random)")
	return cmd
}

func (a *app) templatesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "templates", Aliases: []string{"template"}, Short: "Sample webhook payloads"}
	cmd.AddCommand(&cobra.Command{Use: "list", Short: "List sample payloads", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		list, err := c.Templates(cmd.Context())
		if err != nil {
			return err
		}
		return a.render(list, func(w *tabwriter.Writer) {
			fmt.Fprintln(w, "ID\tPROVIDER\tDESCRIPTION")
			for _, t := range list {
				fmt.Fprintf(w, "%s\t%s\t%s\n", t.ID, t.Provider, t.Description)
			}
		})
	}}, &cobra.Command{Use: "show <id>", Short: "Print the body of a sample payload", Args: exactArgs(1, "<template id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		list, err := c.Templates(cmd.Context())
		if err != nil {
			return err
		}
		for _, t := range list {
			if t.ID == args[0] {
				if a.json() {
					return a.render(t, nil)
				}
				fmt.Fprintln(a.out, t.Body)
				return nil
			}
		}
		return &exitError{ExitNotFound, fmt.Sprintf("no template %q", args[0])}
	}})
	return cmd
}

func localPolicy(raw string, allowPrivate bool) outbound.Policy {
	mode := "local"
	if allowPrivate {
		mode = "local-private"
	}
	return outbound.Policy{Mode: mode, Origin: raw}
}

func forwardTarget(raw string, allowPrivate bool) (*url.URL, error) {
	policy := localPolicy(raw, allowPrivate)
	client := outbound.NewClient(policy, "WrongEndpoint CLI")
	if err := client.Resolve(context.Background(), raw); err != nil {
		return nil, &exitError{ExitUsage, "forwarding requires an approved local HTTP(S) URL: " + err.Error()}
	}
	return policy.CheckURL(raw)
}

type forwarder struct {
	target      *url.URL
	forwardPath bool
	http        *http.Client
	slots       chan struct{}
}

func dropMaskedQueryParams(rawQuery string) string {
	parts := strings.Split(rawQuery, "&")
	kept := parts[:0]
	for _, part := range parts {
		_, value, _ := strings.Cut(part, "=")
		if decoded, err := url.QueryUnescape(value); err == nil && decoded == redact.Mask {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, "&")
}

func newForwarder(target *url.URL, forwardPath, allowPrivate bool, timeout time.Duration) *forwarder {
	client := outbound.NewClient(localPolicy(target.String(), allowPrivate), "WrongEndpoint CLI")
	return &forwarder{target: target, forwardPath: forwardPath, slots: make(chan struct{}, 4), http: client.HTTPClient(timeout)}
}

const maxForwardBody = 32 << 20

func (f *forwarder) forward(ctx context.Context, ev *api.EventDetail, body []byte, revealed bool) (int, time.Duration, error) {
	if len(body) > maxForwardBody {
		return 0, 0, fmt.Errorf("body of %d bytes exceeds the forwarding limit", len(body))
	}
	u := *f.target
	if f.forwardPath && ev.Path != "" && ev.Path != "/" {
		u.Path = strings.TrimRight(u.Path, "/") + ev.Path
	}
	query := ev.Query
	if !revealed {
		query = dropMaskedQueryParams(query)
	}
	if query != "" {
		if u.RawQuery != "" {
			u.RawQuery += "&"
		}
		u.RawQuery += query
	}
	req, err := http.NewRequestWithContext(ctx, ev.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	for _, h := range ev.Headers {
		canon := http.CanonicalHeaderKey(h.Name)
		if outbound.IsHopHeader(canon) || canon == "Accept-Encoding" || (!revealed && h.Value == redact.Mask) {
			continue
		}
		req.Header.Add(canon, h.Value)
	}
	req.Header.Set("X-Wrongendpoint-Event-Id", ev.ID)
	start := time.Now()
	resp, err := f.http.Do(req)
	if err != nil {
		return 0, time.Since(start), err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)) //nolint:errcheck
	return resp.StatusCode, time.Since(start), nil
}

func (a *app) listenCmd() *cobra.Command {
	var forwardTo, bindings string
	var namedTunnel, takeover bool
	var forwardPath, allowPrivate, printBody bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "listen <endpoint or tunnel ID>",
		Short: "Watch events live and optionally forward them to a local service",
		Long: `Open an authenticated outbound connection to WrongEndpoint, print every event that
arrives at the endpoint, and optionally forward each one to a service on this machine.

No inbound port is opened: your machine connects out to the server and receives events
over that stream. With --forward-to, each event is sent to that single URL with its
original method, headers and body bytes, so signature verification in your application
works as in production.

Safety limits: the target must resolve to a loopback address (or to a private network
address with --allow-private-network), redirects are not followed, bodies above 32 MiB
are skipped, and at most 4 requests are in flight. Events that arrived while the
connection was interrupted are fetched and forwarded after reconnecting.

The API token needs the events:read scope, and events:reveal to forward credential
headers such as Authorization (without it those headers are omitted).

For a named tunnel, use --tunnel with its ID. Save the approved manifest
locally and set WRONGENDPOINT_TUNNEL_ENROLLMENT to its issued credential.
The agent connects out and only runs bindings reviewed in --bindings.`,
		Example: `  wrongendpoint listen "Stripe test"
  wrongendpoint listen "Stripe test" --forward-to http://localhost:3000/webhooks/stripe
  wrongendpoint listen --tunnel 0192... --bindings consent.json`,
		Args: exactArgs(1, "<endpoint or tunnel ID>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if namedTunnel {
				if forwardTo != "" || forwardPath || allowPrivate || printBody || cmd.Flags().Changed("timeout") {
					return &exitError{ExitUsage, "named tunnels use only their consented bindings"}
				}
				return a.listenTunnel(cmd.Context(), args[0], bindings, takeover)
			}
			if bindings != "" || takeover {
				return &exitError{ExitUsage, "--bindings and --takeover require --tunnel"}
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			endpointID, err := resolveEndpoint(ctx, c, args[0])
			if err != nil {
				return err
			}
			ep, err := c.GetEndpoint(ctx, endpointID)
			if err != nil {
				return err
			}
			var fwd *forwarder
			if forwardTo != "" {
				target, err := forwardTarget(forwardTo, allowPrivate)
				if err != nil {
					return err
				}
				fwd = newForwarder(target, forwardPath, allowPrivate, timeout)
			}
			if !a.json() {
				fmt.Fprintf(a.errOut, "Listening on %s\n", ep.URL)
				if fwd != nil {
					fmt.Fprintf(a.errOut, "Forwarding to %s\n", fwd.target)
				}
				fmt.Fprintln(a.errOut, "Press Ctrl+C to stop.")
			}

			var mu sync.Mutex
			var wg sync.WaitGroup
			seen := map[string]bool{}
			last := ""
			if page, err := c.ListEvents(ctx, client.EventQuery{EndpointID: endpointID, ListOptions: client.ListOptions{Limit: 1}}); err == nil && len(page.Items) > 0 {
				last = page.Items[0].ID
			}
			var revealOK atomic.Bool
			revealOK.Store(true)
			emit := func(v map[string]any, line string) {
				mu.Lock()
				defer mu.Unlock()
				if a.json() {
					json.NewEncoder(a.out).Encode(v) //nolint:errcheck
				} else {
					fmt.Fprintln(a.out, line)
				}
			}
			process := func(ev api.Event) {
				mu.Lock()
				if seen[ev.ID] {
					mu.Unlock()
					return
				}
				seen[ev.ID] = true
				if ev.ID > last {
					last = ev.ID
				}
				mu.Unlock()
				line := fmt.Sprintf("%s  %-6s %s  %d B  %s", ev.ReceivedAt.Local().Format("15:04:05"), ev.Method, ev.Path, ev.BodySize, verificationMark(ev.VerificationStatus))
				record := map[string]any{"event": ev}
				if fwd == nil && !printBody {
					emit(record, line)
					return
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					if fwd != nil {
						fwd.slots <- struct{}{}
						defer func() { <-fwd.slots }()
					}
					reveal := revealOK.Load()
					detail, err := c.GetEvent(ctx, ev.ID, reveal)
					var apiErr *client.Error
					if reveal && errors.As(err, &apiErr) && apiErr.Code == "reveal_not_permitted" {
						if revealOK.CompareAndSwap(true, false) {
							fmt.Fprintln(a.errOut, "note: reveal is not permitted; masked headers and credential-like query parameters are left out")
						}
						reveal = false
						detail, err = c.GetEvent(ctx, ev.ID, reveal)
					}
					if err != nil {
						emit(map[string]any{"event": ev, "error": err.Error()}, line+"  -> cannot load event: "+err.Error())
						return
					}
					if printBody && detail.Body.Encoding == "utf8" {
						line += "\n" + detail.Body.Data
					}
					if fwd == nil {
						emit(record, line)
						return
					}
					var body []byte
					if reveal {
						body, err = c.EventBody(ctx, ev.ID)
					} else if detail.Body.Encoding == "utf8" && !detail.Body.Redacted && !detail.Body.Truncated {
						body = []byte(detail.Body.Data)
					} else {
						err = errors.New("the original body needs the events:reveal scope")
					}
					if err != nil {
						emit(map[string]any{"event": ev, "error": err.Error()}, line+"  -> not forwarded: "+err.Error())
						return
					}
					status, took, err := fwd.forward(ctx, &detail, body, reveal)
					if err != nil {
						emit(map[string]any{"event": ev, "forward_error": err.Error()}, line+"  -> forward failed: "+err.Error())
						return
					}
					emit(map[string]any{"event": ev, "forward_status": status, "forward_ms": took.Milliseconds()}, fmt.Sprintf("%s  -> %d in %d ms", line, status, took.Milliseconds()))
				}()
			}
			catchUp := func() {
				mu.Lock()
				after := last
				mu.Unlock()
				if after == "" {
					return
				}
				for {
					page, err := c.ListEvents(ctx, client.EventQuery{EndpointID: endpointID, After: after, ListOptions: client.ListOptions{Limit: 200}})
					if err != nil || len(page.Items) == 0 {
						return
					}
					for _, ev := range page.Items {
						process(ev)
						after = ev.ID
					}
					if !page.HasMore {
						return
					}
				}
			}
			backoff := time.Second
			for ctx.Err() == nil {
				err := c.Stream(ctx, endpointID, "event,resync", func() { backoff = time.Second; catchUp() }, func(m client.StreamMessage) {
					switch m.Type {
					case "event":
						var ev api.Event
						if json.Unmarshal(m.Data, &ev) == nil {
							process(ev)
						}
					case "resync":
						catchUp()
					}
				})
				if ctx.Err() != nil {
					break
				}
				var apiErr *client.Error
				if errors.As(err, &apiErr) && (apiErr.Status == 401 || apiErr.Status == 403 || apiErr.Status == 404) {
					return err
				}
				fmt.Fprintf(a.errOut, "connection lost (%v); reconnecting in %s\n", err, backoff)
				select {
				case <-ctx.Done():
				case <-time.After(backoff):
				}
				backoff = min(backoff*2, 30*time.Second)
			}
			wg.Wait()
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&namedTunnel, "tunnel", false, "connect a named tunnel using its enrollment credential")
	f.BoolVar(&takeover, "takeover", false, "explicitly replace an active named tunnel session")
	f.StringVar(&bindings, "bindings", "", "JSON file of locally consented service bindings for --tunnel")
	f.StringVar(&forwardTo, "forward-to", "", "local URL that receives every event, for example http://localhost:3000/webhooks")
	f.BoolVar(&forwardPath, "forward-path", false, "append the path the event was received on to the target URL")
	f.BoolVar(&allowPrivate, "allow-private-network", false, "also allow targets on private (RFC 1918) addresses")
	f.BoolVar(&printBody, "print-body", false, "print text bodies")
	f.DurationVar(&timeout, "timeout", 30*time.Second, "timeout for forwarded requests")
	return cmd
}

type junitSuites struct {
	XMLName  xml.Name `xml:"testsuites"`
	Tests    int      `xml:"tests,attr"`
	Failures int      `xml:"failures,attr"`
	Errors   int      `xml:"errors,attr"`
	Time     string   `xml:"time,attr"`
	Suite    struct {
		Name     string      `xml:"name,attr"`
		Tests    int         `xml:"tests,attr"`
		Failures int         `xml:"failures,attr"`
		Errors   int         `xml:"errors,attr"`
		Time     string      `xml:"time,attr"`
		Cases    []junitCase `xml:"testcase"`
	} `xml:"testsuite"`
}

type junitCase struct {
	Name      string        `xml:"name,attr"`
	Classname string        `xml:"classname,attr"`
	Time      string        `xml:"time,attr"`
	Failure   *junitMessage `xml:"failure,omitempty"`
	Error     *junitMessage `xml:"error,omitempty"`
}

type junitMessage struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

func failureText(run api.TestRun) string {
	var sb strings.Builder
	for _, r := range run.Results {
		if !r.Passed {
			fmt.Fprintf(&sb, "%s %s: %s\n", r.Assertion.Type, r.Assertion.Name, r.Message)
		}
	}
	return sb.String()
}

func runLocal(ctx context.Context, c *client.Client, tc api.TestCase, target, secret string) api.TestRunReport {
	rep := api.TestRunReport{TestCaseID: tc.ID, TargetLabel: target, Results: []api.AssertionResult{}}
	fail := func(msg string) api.TestRunReport { rep.Status, rep.Error = "error", msg; return rep }
	policy := localPolicy(target, false)
	u, err := policy.CheckURL(target)
	if err != nil {
		return fail("the target must be an explicitly approved loopback HTTP(S) URL")
	}
	if tc.Request.Path != "" && tc.Request.Path != "/" {
		u.Path = strings.TrimRight(u.Path, "/") + tc.Request.Path
	}
	if tc.Request.Query != "" {
		u.RawQuery = tc.Request.Query
	}
	body := []byte(tc.Request.Body)
	if tc.Request.BodyEncoding == "base64" {
		if body, err = base64.StdEncoding.DecodeString(tc.Request.Body); err != nil {
			return fail("the saved body is not valid base64")
		}
	}
	req, err := http.NewRequestWithContext(ctx, tc.Request.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		return fail(err.Error())
	}
	for _, h := range tc.Request.Headers {
		req.Header.Add(h.Name, h.Value)
	}
	if req.Header.Get("Content-Type") == "" && len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if tc.Signing != nil {
		policy := signature.Policy{Provider: tc.Signing.Provider, HMAC: tc.Signing.HMAC}
		if tc.Signing.UseEndpointPolicy && tc.Target.Type == "endpoint" {
			ep, err := c.GetEndpoint(ctx, tc.Target.ID)
			if err != nil {
				return fail("cannot load the endpoint policy: " + err.Error())
			}
			policy = ep.Verification
		}
		if policy.Provider != "" && policy.Provider != signature.None {
			if secret == "" {
				return fail("this test signs its request: pass --secret or set WRONGENDPOINT_SIGNING_SECRET")
			}
			in := signature.SignInput{URL: req.URL.String(), Body: body, MessageID: "msg_" + ids.Token(12), Header: req.Header.Get}
			if tc.Signing.Timestamp != nil {
				in.Timestamp = *tc.Signing.Timestamp
			}
			headers, err := signature.Sign(policy, secret, in)
			if err != nil {
				return fail(err.Error())
			}
			for k, v := range headers {
				req.Header.Set(k, v)
			}
		}
	}
	httpClient := outbound.NewClient(policy, "WrongEndpoint CLI").HTTPClient(30 * time.Second)
	start := time.Now()
	resp, err := httpClient.Do(req)
	rep.DurationMs = int(time.Since(start).Milliseconds())
	if err != nil {
		return fail("the request failed: " + err.Error())
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	obs := testkit.Observation{Status: resp.StatusCode, Body: respBody, DurationMs: rep.DurationMs, SkipEventAssertions: true}
	for name, values := range resp.Header {
		for _, v := range values {
			obs.Headers = append(obs.Headers, api.Header{Name: name, Value: v})
		}
	}
	rep.Results = testkit.Evaluate(tc.Assertions, obs)
	rep.Status = "passed"
	if !testkit.Passed(rep.Results) {
		rep.Status = "failed"
	}
	view := api.EventBody{Encoding: "utf8", Size: len(respBody)}
	if utf8.Valid(respBody) {
		view.Data = string(respBody[:min(len(respBody), 64<<10)])
		view.Truncated = len(respBody) > 64<<10
	} else {
		view.Encoding, view.Data = "base64", base64.StdEncoding.EncodeToString(respBody[:min(len(respBody), 48<<10)])
	}
	if obs.Headers == nil {
		obs.Headers = []api.Header{}
	}
	rep.Response = &api.TestResponse{Status: resp.StatusCode, Headers: obs.Headers, Body: view, DurationMs: rep.DurationMs}
	return rep
}

func (a *app) testCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "test", Aliases: []string{"tests"}, Short: "List and run saved integration tests"}
	cmd.AddCommand(&cobra.Command{Use: "list", Short: "List saved test cases", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		items, err := client.All(cmd.Context(), 1000, func(cur string) (api.Page[api.TestCase], error) {
			return c.ListTestCases(cmd.Context(), client.ListOptions{Cursor: cur, Limit: 200})
		})
		if err != nil {
			return err
		}
		return a.render(items, func(w *tabwriter.Writer) {
			fmt.Fprintln(w, "ID\tNAME\tTARGET\tASSERTIONS\tLAST RUN")
			for _, t := range items {
				last := "-"
				if t.LastRun != nil {
					last = t.LastRun.Status + " " + age(t.LastRun.CreatedAt) + " ago"
				}
				target := t.Target.Type
				if t.Target.URL != "" {
					target += " " + t.Target.URL
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", t.ID, t.Name, target, len(t.Assertions), last)
			}
		})
	}})

	var all, noReport bool
	var targetURL, secret, format, suiteID, suiteKey string
	var suiteRevision int64
	run := &cobra.Command{
		Use:   "run [test-case-id...]",
		Short: "Run test cases and exit non-zero when any fails",
		Long: `Run saved test cases.

Test cases that target an endpoint, a mock or a destination run on the server by
default. Use --target-url to authorize a loopback HTTP(S) origin for a local run.
The CLI evaluates assertions locally and reports the result to the server
(disable with --no-report). Saved URL targets require --target-url as well.

Formats: text (default), json, junit. The exit code is 1 when a test fails, errors, or is incomplete.`,
		Example: `  wrongendpoint test run --all --format junit > wrongendpoint.xml
  wrongendpoint test run 0192... --target-url http://localhost:3000/webhooks --secret "$STRIPE_SECRET"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && !all && suiteID == "" {
				return &exitError{ExitUsage, "name test cases to run, or pass --all or --suite"}
			}
			if a.json() && format == "text" {
				format = "json"
			}
			if format != "text" && format != "json" && format != "junit" {
				return &exitError{ExitUsage, "--format must be text, json or junit"}
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if suiteID != "" {
				if !ids.Valid(suiteID) || suiteRevision < 1 || len(args) != 0 || all || targetURL != "" || secret != "" || noReport {
					return &exitError{ExitUsage, "Use --suite with a suite ID, --revision and an optional --key and --format."}
				}
				if suiteKey == "" {
					suiteKey = ids.New()
				}
				return a.runMatrix(ctx, c, suiteID, suiteRevision, suiteKey, format)
			}
			if suiteRevision != 0 || suiteKey != "" {
				return &exitError{ExitUsage, "--revision and --key require --suite"}
			}
			if secret == "" {
				secret = os.Getenv("WRONGENDPOINT_SIGNING_SECRET")
			}
			var cases []api.TestCase
			if all {
				if cases, err = client.All(ctx, 1000, func(cur string) (api.Page[api.TestCase], error) {
					return c.ListTestCases(ctx, client.ListOptions{Cursor: cur, Limit: 200})
				}); err != nil {
					return err
				}
				for i, j := 0, len(cases)-1; i < j; i, j = i+1, j-1 {
					cases[i], cases[j] = cases[j], cases[i]
				}
			} else {
				for _, id := range args {
					tc, err := c.GetTestCase(ctx, id)
					if err != nil {
						return err
					}
					cases = append(cases, tc)
				}
			}
			suite := api.TestSuiteResult{Status: "passed", Runs: []api.TestRun{}}
			type incompleteCase struct{ name, detail string }
			var incomplete []incompleteCase
			start := time.Now()
			for _, tc := range cases {
				suite.Total++
				var run api.TestRun
				local := targetURL != "" || tc.Target.Type == "url"
				if local {
					if targetURL == "" {
						return &exitError{ExitUsage, "Pass --target-url to authorize the local service. Running original requests also requires events:reveal."}
					}
					var prepared api.TestCase
					if tc.CaptureInput == "projected" {
						prepared, err = c.GetTestCase(ctx, tc.ID)
					} else {
						prepared, err = c.GetTestCaseRevealed(ctx, tc.ID)
					}
					if err != nil {
						var apiErr *client.Error
						if errors.As(err, &apiErr) && apiErr.Code == "reveal_not_permitted" {
							return &exitError{ExitUsage, fmt.Sprintf("running test case %q on this machine needs the original request; use a token with the member role and the events:reveal scope", tc.Name)}
						}
						return err
					}
					tc = prepared
					rep := runLocal(ctx, c, tc, targetURL, secret)
					run = api.TestRun{TestCaseID: &tc.ID, TestName: tc.Name, Status: rep.Status, Runner: "cli", TargetLabel: rep.TargetLabel,
						DurationMs: rep.DurationMs, Results: rep.Results, Response: rep.Response, Error: rep.Error, CreatedAt: time.Now()}
					if !noReport {
						if saved, err := c.ReportTestRun(ctx, rep); err == nil {
							run.ID = saved.ID
						} else {
							fmt.Fprintf(a.errOut, "warning: the result of %q was not recorded on the server: %v\n", tc.Name, err)
						}
					}
				} else if run, err = c.RunTestCase(ctx, tc.ID, secret); err != nil {
					var recovery *client.TestRunRecoveryError
					if !errors.As(err, &recovery) {
						return err
					}
					suite.Recoveries = append(suite.Recoveries, recovery.TestRunRecovery)
					incomplete = append(incomplete, incompleteCase{name: tc.Name, detail: recovery.Error()})
					continue
				}
				suite.Runs = append(suite.Runs, run)
				switch run.Status {
				case "passed":
					suite.Passed++
				case "failed":
					suite.Failed++
				default:
					suite.Errors++
				}
			}
			suite.DurationMs = int(time.Since(start).Milliseconds())
			if suite.Failed+suite.Errors > 0 {
				suite.Status = "failed"
			} else if len(incomplete) > 0 {
				suite.Status = "incomplete"
			}
			switch format {
			case "json":
				enc := json.NewEncoder(a.out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(suite); err != nil {
					return err
				}
			case "junit":
				var doc junitSuites
				doc.Tests, doc.Failures, doc.Errors = suite.Total, suite.Failed, suite.Errors+len(incomplete)
				doc.Time = fmt.Sprintf("%.3f", float64(suite.DurationMs)/1000)
				doc.Suite.Name, doc.Suite.Tests, doc.Suite.Failures, doc.Suite.Errors, doc.Suite.Time = "wrongendpoint", doc.Tests, doc.Failures, doc.Errors, doc.Time
				for _, r := range suite.Runs {
					jc := junitCase{Name: r.TestName, Classname: "wrongendpoint." + r.Runner, Time: fmt.Sprintf("%.3f", float64(r.DurationMs)/1000)}
					switch r.Status {
					case "failed":
						jc.Failure = &junitMessage{Message: "assertions failed", Text: failureText(r)}
					case "error":
						jc.Error = &junitMessage{Message: r.Error, Text: r.Error}
					}
					doc.Suite.Cases = append(doc.Suite.Cases, jc)
				}
				for _, r := range incomplete {
					doc.Suite.Cases = append(doc.Suite.Cases, junitCase{
						Name: r.name, Classname: "wrongendpoint.server", Time: "0.000",
						Error: &junitMessage{Message: "test result unavailable", Text: r.detail},
					})
				}
				if err := writeJUnit(a.out, doc); err != nil {
					return err
				}
			default:
				for _, r := range suite.Runs {
					mark := map[string]string{"passed": "PASS", "failed": "FAIL", "error": "ERROR"}[r.Status]
					fmt.Fprintf(a.out, "%-5s %s (%d ms, %s)\n", mark, r.TestName, r.DurationMs, r.TargetLabel)
					if r.Error != "" {
						fmt.Fprintf(a.out, "      %s\n", r.Error)
					}
					for _, res := range r.Results {
						if !res.Passed {
							fmt.Fprintf(a.out, "      ✗ %s %s: %s\n", res.Assertion.Type, res.Assertion.Name, res.Message)
						}
					}
				}
				for _, r := range incomplete {
					fmt.Fprintf(a.out, "INCOMPLETE %s\n      %s\n", r.name, r.detail)
				}
				fmt.Fprintf(a.out, "\n%d passed, %d failed, %d errors", suite.Passed, suite.Failed, suite.Errors)
				if len(incomplete) > 0 {
					fmt.Fprintf(a.out, ", %d incomplete", len(incomplete))
				}
				fmt.Fprintf(a.out, " in %d ms\n", suite.DurationMs)
			}
			if suite.Status != "passed" {
				return &exitError{ExitFailure, ""}
			}
			return nil
		},
	}
	rf := run.Flags()
	rf.BoolVar(&all, "all", false, "run every test case of the workspace")
	rf.StringVar(&suiteID, "suite", "", "run a versioned integration suite")
	rf.Int64Var(&suiteRevision, "revision", 0, "suite revision to run")
	rf.StringVar(&suiteKey, "key", "", "idempotency key for CI recovery")
	rf.StringVar(&targetURL, "target-url", "", "authorize a loopback HTTP(S) target and run the tests from this machine")
	rf.StringVar(&secret, "secret", "", "signing secret for tests that sign their request (or WRONGENDPOINT_SIGNING_SECRET)")
	rf.StringVar(&format, "format", "text", "output format: text, json or junit")
	rf.BoolVar(&noReport, "no-report", false, "do not record locally executed runs on the server")
	cmd.AddCommand(run)
	return cmd
}

func writeJUnit(w io.Writer, doc junitSuites) error {
	if _, err := fmt.Fprint(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w)
	return err
}

func (a *app) runMatrix(ctx context.Context, c *client.Client, id string, revision int64, key, format string) error {
	ctx, cancel := context.WithTimeout(ctx, 36*time.Minute)
	defer cancel()
	result, err := c.RunTestMatrix(ctx, id, revision, key)
	if err != nil {
		return err
	}
	result, err = c.WaitTestMatrix(ctx, result)
	if err != nil {
		return fmt.Errorf("waiting for suite run %s: %w", result.ID, err)
	}
	switch format {
	case "json":
		if err := json.NewEncoder(a.out).Encode(result); err != nil {
			return err
		}
	case "junit":
		suite, err := c.TestSuite(ctx, id, revision)
		if err != nil {
			return err
		}
		if err := writeJUnit(a.out, matrixJUnit(result, suite)); err != nil {
			return err
		}
	default:
		for _, item := range result.Cases {
			fmt.Fprintf(a.out, "%s %s / %s", strings.ToUpper(item.Status), item.Row, item.Name)
			if item.Failure != "" {
				fmt.Fprintf(a.out, " · %s", item.Failure)
			}
			fmt.Fprintln(a.out)
		}
		fmt.Fprintf(a.out, "%s · %d of %d cases recorded\n", result.Status, len(result.Cases), result.Total)
	}
	if result.Status != "passed" {
		return &exitError{ExitFailure, ""}
	}
	return nil
}

func matrixJUnit(run api.TestMatrixRun, suite api.TestSuite) junitSuites {
	var doc junitSuites
	results := make(map[[2]string]api.SuiteCaseResult, len(run.Cases))
	for _, item := range run.Cases {
		results[[2]string{item.Row, item.Name}] = item
	}
	rows := suite.Rows
	if len(rows) == 0 {
		rows = []api.TestMatrixRow{{Name: "default"}}
	}
	for _, row := range rows {
		for _, spec := range suite.Cases {
			item := results[[2]string{row.Name, spec.Name}]
			jc := junitCase{Name: spec.Name, Classname: suite.Name + "." + row.Name, Time: "0.000"}
			switch item.Status {
			case "passed":
			case "failed":
				message := item.Failure
				if item.Snapshot == "different" {
					message += " Expected " + item.ExpectedSHA256 + " and observed " + item.ActualSHA256 + "."
				}
				jc.Failure = &junitMessage{Message: message}
				doc.Failures++
			default:
				message := item.Failure
				if message == "" {
					message = "No retained result for this case."
				}
				jc.Error = &junitMessage{Message: message}
				doc.Errors++
			}
			doc.Suite.Cases = append(doc.Suite.Cases, jc)
		}
	}
	doc.Tests, doc.Time = len(doc.Suite.Cases), "0.000"
	doc.Suite.Name, doc.Suite.Tests, doc.Suite.Failures, doc.Suite.Errors, doc.Suite.Time = suite.Name, doc.Tests, doc.Failures, doc.Errors, doc.Time
	return doc
}

func copyExport(dst io.Writer, src io.Reader) (int, error) {
	return client.CopyExport(dst, src)
}

func (a *app) exportCmd() *cobra.Command {
	var typ string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export workspace data as NDJSON and verify that the stream is complete",
		Long: `Stream a workspace export to standard output.

The server ends a complete export with the line {"kind":"end","complete":true,"count":N}.
The command verifies that line and counts the data lines. When the end line is missing,
or reports complete false, or its count does not match, the export is incomplete and the
exit code is 1. Discard the output in that case.`,
		Example: `  wrongendpoint export --type events > events.ndjson
  wrongendpoint export --type configuration > config.ndjson`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch typ {
			case "events", "deliveries", "audit_log", "configuration":
			default:
				return &exitError{ExitUsage, "--type must be events, deliveries, audit_log or configuration"}
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			c.HTTP.Timeout = 0
			stream, err := c.ExportStream(cmd.Context(), typ, nil)
			if err != nil {
				return err
			}
			defer stream.Close()
			dataLines, err := copyExport(a.out, stream)
			if err != nil {
				return err
			}
			if !a.json() {
				fmt.Fprintf(a.errOut, "Export complete: %d lines.\n", dataLines)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&typ, "type", "events", "what to export: events, deliveries, audit_log or configuration")
	return cmd
}
