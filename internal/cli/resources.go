package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

func (a *app) endpointsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "endpoints", Aliases: []string{"endpoint", "ep"}, Short: "Manage webhook endpoints"}

	var all bool
	list := &cobra.Command{Use: "list", Short: "List endpoints", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		items, err := client.All(cmd.Context(), 1000, func(cur string) (api.Page[api.Endpoint], error) {
			return c.ListEndpoints(cmd.Context(), client.ListOptions{Cursor: cur, Limit: 200}, all)
		})
		if err != nil {
			return err
		}
		return a.render(items, func(w *tabwriter.Writer) {
			fmt.Fprintln(w, "ID\tNAME\tVERIFICATION\tSTATE\tURL")
			for _, e := range items {
				state := "active"
				switch {
				case e.ArchivedAt != nil:
					state = "archived"
				case e.Paused:
					state = "paused"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", short(e.ID), e.Name, e.Verification.Provider, state, e.URL)
			}
		})
	}}
	list.Flags().BoolVar(&all, "all", false, "include archived endpoints")

	var provider, secret, body, secretUseClass string
	var status, delay int
	create := &cobra.Command{Use: "create <name>", Short: "Create an endpoint and print its ingest URL", Args: exactArgs(1, "<name>"),
		Example: `  wrongendpoint endpoints create "Stripe test" --provider stripe --secret whsec_...
  wrongendpoint endpoints create ci-run-$CI_JOB_ID -o json | jq -r .url`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			in := api.EndpointInput{Name: args[0], ResponseStatus: status, ResponseBody: body, ResponseDelayMs: delay, Secret: secret, SecretUseClass: secretUseClass}
			if provider != "" {
				in.Verification = &signature.Policy{Provider: provider}
			}
			e, err := c.CreateEndpoint(cmd.Context(), in)
			if err != nil {
				return err
			}
			return a.render(e, func(w *tabwriter.Writer) {
				fmt.Fprintf(w, "Created endpoint %s\nID:\t%s\nURL:\t%s\nVerification:\t%s\n", e.Name, e.ID, e.URL, e.Verification.Provider)
			})
		}}
	create.Flags().StringVar(&provider, "provider", "", "signature provider: github, stripe, shopify, standard_webhooks, slack, twilio, paddle, square, discord, sendgrid")
	create.Flags().StringVar(&secret, "secret", "", "signing secret for verification")
	create.Flags().StringVar(&secretUseClass, "secret-use-class", "", "Key purpose: verification_only (default) or test_signing")
	create.Flags().IntVar(&status, "status", 0, "response status (default 200)")
	create.Flags().StringVar(&body, "body", "", "response body")
	create.Flags().IntVar(&delay, "delay", 0, "response delay in milliseconds")

	get := &cobra.Command{Use: "get <endpoint>", Short: "Show an endpoint", Args: exactArgs(1, "<endpoint id or name>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		id, err := resolveEndpoint(cmd.Context(), c, args[0])
		if err != nil {
			return err
		}
		e, err := c.GetEndpoint(cmd.Context(), id)
		if err != nil {
			return err
		}
		return a.render(e, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "Name:\t%s\nID:\t%s\nURL:\t%s\nVerification:\t%s (%d secret(s), reject invalid: %v)\nResponse:\t%d after %d ms\nPaused:\t%v\nCreated:\t%s\n",
				e.Name, e.ID, e.URL, e.Verification.Provider, e.SecretCount, e.RejectInvalid, e.ResponseStatus, e.ResponseDelayMs, e.Paused, e.CreatedAt.Format(time.RFC3339))
		})
	}}

	patch := func(use, shortDesc string, p api.EndpointPatch, done string) *cobra.Command {
		return &cobra.Command{Use: use + " <endpoint>", Short: shortDesc, Args: exactArgs(1, "<endpoint id or name>"), RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			id, err := resolveEndpoint(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			e, err := c.UpdateEndpoint(cmd.Context(), id, p)
			if err != nil {
				return err
			}
			return a.render(e, func(w *tabwriter.Writer) { fmt.Fprintf(w, "%s %s.\n", done, e.Name) })
		}}
	}
	yes, no := true, false

	var force bool
	del := &cobra.Command{Use: "delete <endpoint>", Short: "Delete an endpoint with its events (irreversible)", Args: exactArgs(1, "<endpoint id or name>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !force {
				return &exitError{ExitUsage, "deleting an endpoint removes its events, routes and deliveries; repeat with --yes to confirm, or use `endpoints archive`"}
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			id, err := resolveEndpoint(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			if err := c.DeleteEndpoint(cmd.Context(), id); err != nil {
				return err
			}
			return a.render(map[string]string{"deleted": id}, func(w *tabwriter.Writer) { fmt.Fprintf(w, "Deleted endpoint %s.\n", id) })
		}}
	del.Flags().BoolVar(&force, "yes", false, "confirm the deletion")

	cmd.AddCommand(list, create, get, del,
		patch("pause", "Pause an endpoint (requests are answered with 503)", api.EndpointPatch{Paused: &yes}, "Paused"),
		patch("resume", "Resume a paused endpoint", api.EndpointPatch{Paused: &no}, "Resumed"),
		patch("archive", "Archive an endpoint (requests are answered with 410; history is kept)", api.EndpointPatch{Archived: &yes}, "Archived"),
		patch("unarchive", "Restore an archived endpoint", api.EndpointPatch{Archived: &no}, "Restored"))
	return cmd
}

func verificationMark(s string) string {
	switch s {
	case "valid":
		return "✓ valid"
	case "none":
		return "-"
	}
	return "✗ " + s
}

func (a *app) eventsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "events", Aliases: []string{"event"}, Short: "Retrieve and inspect captured events"}

	var endpoint, search, verification, method, since string
	var limit int
	list := &cobra.Command{Use: "list", Short: "List events, newest first", Args: cobra.NoArgs,
		Example: `  wrongendpoint events list --endpoint "Stripe test" --verification invalid
  wrongendpoint events list --search evt_123 --since 2h -o json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			q := client.EventQuery{Search: search, Verification: verification, Method: method}
			if endpoint != "" {
				if q.EndpointID, err = resolveEndpoint(cmd.Context(), c, endpoint); err != nil {
					return err
				}
			}
			if since != "" {
				d, err := time.ParseDuration(since)
				if err != nil {
					return &exitError{ExitUsage, "--since must be a duration such as 30m or 24h"}
				}
				q.Since = time.Now().Add(-d)
			}
			items, err := client.All(cmd.Context(), limit, func(cur string) (api.Page[api.Event], error) {
				q.ListOptions = client.ListOptions{Cursor: cur, Limit: min(limit, 200)}
				return c.ListEvents(cmd.Context(), q)
			})
			if err != nil {
				return err
			}
			return a.render(items, func(w *tabwriter.Writer) {
				fmt.Fprintln(w, "ID\tAGE\tMETHOD\tPATH\tSIZE\tSIGNATURE\tSTATUS\tROUTED")
				for _, e := range items {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%d\t%d\n", e.ID, age(e.ReceivedAt), e.Method, truncate(e.Path, 40), e.BodySize, verificationMark(e.VerificationStatus), e.ResponseStatus, e.RouteCount)
				}
			})
		}}
	list.Flags().StringVar(&endpoint, "endpoint", "", "endpoint id or name")
	list.Flags().StringVar(&search, "search", "", "text to find in body, path, query or headers")
	list.Flags().StringVar(&verification, "verification", "", "signature outcome: valid, invalid, missing, expired, error, none")
	list.Flags().StringVar(&method, "method", "", "HTTP method")
	list.Flags().StringVar(&since, "since", "", "only events newer than this duration (for example 2h)")
	list.Flags().IntVar(&limit, "limit", 50, "maximum number of events")

	var reveal bool
	get := &cobra.Command{Use: "get <event-id>", Short: "Show an event with headers and body", Args: exactArgs(1, "<event-id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		e, err := c.GetEvent(cmd.Context(), args[0], reveal)
		if err != nil {
			return err
		}
		return a.render(e, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "%s %s", e.Method, e.Path)
			if e.Query != "" {
				fmt.Fprintf(w, "?%s", e.Query)
			}
			fmt.Fprintf(w, "\nReceived:\t%s (%s ago) from %s\nSignature:\t%s", e.ReceivedAt.Format(time.RFC3339), age(e.ReceivedAt), e.RemoteAddr, verificationMark(e.VerificationStatus))
			if e.Verification != nil && e.Verification.Reason != "" {
				fmt.Fprintf(w, " — %s", e.Verification.Reason)
			}
			fmt.Fprintf(w, "\nResponse:\t%d\nDeliveries:\t%d scheduled\n\nHeaders:\n", e.ResponseStatus, e.RouteCount)
			for _, h := range e.Headers {
				fmt.Fprintf(w, "  %s:\t%s\n", h.Name, h.Value)
			}
			fmt.Fprintf(w, "\nBody (%d bytes", e.Body.Size)
			if e.Body.Redacted {
				fmt.Fprint(w, ", redacted")
			}
			fmt.Fprintln(w, "):")
			w.Flush()
			if e.Body.Encoding == "utf8" {
				text := e.Body.Data
				var pretty any
				if json.Unmarshal([]byte(text), &pretty) == nil {
					if b, err := json.MarshalIndent(pretty, "", "  "); err == nil {
						text = string(b)
					}
				}
				fmt.Fprintln(a.out, text)
			} else {
				fmt.Fprintf(a.out, "[binary, %d bytes; use `wrongendpoint events body %s > file`]\n", e.Body.Size, e.ID)
			}
		})
	}}
	get.Flags().BoolVar(&reveal, "reveal", false, "show original values instead of the redacted representation (audited; needs events:reveal)")

	bodyCmd := &cobra.Command{Use: "body <event-id>", Short: "Write the original request body to standard output", Args: exactArgs(1, "<event-id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		raw, err := c.EventBody(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		if a.json() {
			return a.render(map[string]any{"encoding": "base64", "data": raw}, nil)
		}
		_, err = a.out.Write(raw)
		return err
	}}

	var includeSensitive bool
	var baseURL string
	curl := &cobra.Command{Use: "curl <event-id>", Short: "Print the event as a cURL command", Args: exactArgs(1, "<event-id>"),
		Example: `  wrongendpoint events curl 0192... --base-url http://localhost:3000/webhooks | sh`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			out, err := c.EventCurl(cmd.Context(), args[0], includeSensitive, baseURL)
			if err != nil {
				return err
			}
			if a.json() {
				return a.render(out, nil)
			}
			fmt.Fprintln(a.out, out.Command)
			if len(out.OmittedHeaders) > 0 {
				fmt.Fprintf(a.errOut, "# omitted sensitive headers: %s (use --include-sensitive)\n", strings.Join(out.OmittedHeaders, ", "))
			}
			return nil
		}}
	curl.Flags().BoolVar(&includeSensitive, "include-sensitive", false, "include credential headers")
	curl.Flags().StringVar(&baseURL, "base-url", "", "target URL to use instead of the ingest URL")

	compare := &cobra.Command{Use: "compare <event-id> <event-id>", Short: "Show structural differences between two events", Args: exactArgs(2, "<event-id> <event-id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		d, err := c.CompareEvents(cmd.Context(), args[0], args[1])
		if err != nil {
			return err
		}
		return a.render(d, func(w *tabwriter.Writer) {
			if d.Identical {
				fmt.Fprintln(w, "The events are identical.")
				return
			}
			printDiff := func(title string, entries []api.DiffEntry) {
				if len(entries) == 0 {
					return
				}
				fmt.Fprintf(w, "%s:\n", title)
				for _, e := range entries {
					l, _ := json.Marshal(e.Left)
					r, _ := json.Marshal(e.Right)
					switch e.Kind {
					case "added":
						fmt.Fprintf(w, "  + %s\t%s\n", e.Path, truncate(string(r), 80))
					case "removed":
						fmt.Fprintf(w, "  - %s\t%s\n", e.Path, truncate(string(l), 80))
					default:
						fmt.Fprintf(w, "  ~ %s\t%s -> %s\n", e.Path, truncate(string(l), 60), truncate(string(r), 60))
					}
				}
			}
			if d.Method != nil {
				fmt.Fprintf(w, "Method:\t%v -> %v\n", d.Method.Left, d.Method.Right)
			}
			if d.Path != nil {
				fmt.Fprintf(w, "Path:\t%v -> %v\n", d.Path.Left, d.Path.Right)
			}
			printDiff("Headers", d.Headers)
			printDiff("Query", d.Query)
			printDiff("Body ("+d.BodyKind+")", d.Body)
		})
	}}

	del := &cobra.Command{Use: "delete <event-id>", Short: "Delete an event", Args: exactArgs(1, "<event-id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		if err := c.DeleteEvent(cmd.Context(), args[0]); err != nil {
			return err
		}
		return a.say("Deleted event %s.", args[0])
	}}

	var name string
	toTest := &cobra.Command{Use: "save-test <event-id>", Short: "Create a reproducible test case from an event", Args: exactArgs(1, "<event-id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		t, err := c.CreateTestCaseFromEvent(cmd.Context(), args[0], api.TestFromEventInput{Name: name})
		if err != nil {
			return err
		}
		return a.render(t, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "Created test case %s\nID:\t%s\nRun it with:\twrongendpoint test run %s\n", t.Name, t.ID, t.ID)
		})
	}}
	toTest.Flags().StringVar(&name, "name", "", "name of the test case")

	cmd.AddCommand(list, get, bodyCmd, curl, compare, del, toTest)
	return cmd
}

func (a *app) destinationsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "destinations", Aliases: []string{"destination", "dest"}, Short: "Manage forwarding destinations"}
	resolve := func(cmd *cobra.Command, c *client.Client, ref string) (string, error) {
		page, err := c.ListDestinations(cmd.Context(), client.ListOptions{Limit: 200})
		if err != nil {
			return "", err
		}
		return resolveByName(ref, "destination", page.Items, func(d api.Destination) string { return d.Name }, func(d api.Destination) string { return d.ID })
	}
	list := &cobra.Command{Use: "list", Short: "List destinations with health", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		page, err := c.ListDestinations(cmd.Context(), client.ListOptions{Limit: 200})
		if err != nil {
			return err
		}
		return a.render(page.Items, func(w *tabwriter.Writer) {
			fmt.Fprintln(w, "ID\tNAME\tHEALTH\tPENDING\tDEAD\tVERIFIED\tURL")
			for _, d := range page.Items {
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%v\t%s\n", d.ID, d.Name, d.Health.State, d.Health.Pending, d.Health.Dead, d.Verified, d.URL)
			}
		})
	}}
	var bearer string
	var maxAttempts, concurrency int
	var rate float64
	create := &cobra.Command{Use: "create <name> <url>", Short: "Create a destination", Args: exactArgs(2, "<name> <url>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		in := api.DestinationInput{Name: args[0], URL: args[1], MaxConcurrency: concurrency, RateLimitPerSec: rate}
		if bearer != "" {
			in.Auth = &api.DestinationAuth{Type: "bearer", Token: bearer}
		}
		if maxAttempts > 0 {
			in.RetryPolicy = &api.RetryPolicyInput{MaxAttempts: maxAttempts}
		}
		d, err := c.CreateDestination(cmd.Context(), in)
		if err != nil {
			return err
		}
		return a.render(d, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "Created destination %s\nID:\t%s\nVerified:\t%v\n", d.Name, d.ID, d.Verified)
			if !d.Verified {
				fmt.Fprintf(w, "Verification code:\t%s\nThe destination must return this code; then run: wrongendpoint destinations verify %s\n", d.VerificationCode, d.ID)
			}
		})
	}}
	create.Flags().StringVar(&bearer, "bearer-token", "", "bearer token sent with every delivery")
	create.Flags().IntVar(&maxAttempts, "max-attempts", 0, "maximum delivery attempts (default 8)")
	create.Flags().IntVar(&concurrency, "max-concurrency", 0, "concurrent deliveries (default 5)")
	create.Flags().Float64Var(&rate, "rate-limit", 0, "deliveries per second (0 = unlimited)")

	setPaused := func(use, desc string, paused bool) *cobra.Command {
		return &cobra.Command{Use: use + " <destination>", Short: desc, Args: exactArgs(1, "<destination id or name>"), RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			id, err := resolve(cmd, c, args[0])
			if err != nil {
				return err
			}
			d, err := c.UpdateDestination(cmd.Context(), id, api.DestinationPatch{Paused: &paused})
			if err != nil {
				return err
			}
			return a.render(d, func(w *tabwriter.Writer) {
				fmt.Fprintf(w, "%s is now %s (%d pending).\n", d.Name, d.Health.State, d.Health.Pending)
			})
		}}
	}
	verify := &cobra.Command{Use: "verify <destination>", Short: "Verify ownership of a destination", Args: exactArgs(1, "<destination id or name>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		id, err := resolve(cmd, c, args[0])
		if err != nil {
			return err
		}
		v, err := c.VerifyDestination(cmd.Context(), id)
		if err != nil {
			return err
		}
		if err := a.render(v, func(w *tabwriter.Writer) { fmt.Fprintf(w, "Verified: %v\n%s\n", v.Verified, v.Detail) }); err != nil {
			return err
		}
		if !v.Verified {
			return &exitError{ExitFailure, ""}
		}
		return nil
	}}
	cmd.AddCommand(list, create, verify, setPaused("pause", "Pause deliveries to a destination (they stay queued)", true), setPaused("resume", "Resume deliveries to a destination", false))
	return cmd
}

func (a *app) routesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "routes", Aliases: []string{"route"}, Short: "Manage routes from endpoints to destinations"}
	var endpoint string
	list := &cobra.Command{Use: "list", Short: "List routes", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		epID := ""
		if endpoint != "" {
			if epID, err = resolveEndpoint(cmd.Context(), c, endpoint); err != nil {
				return err
			}
		}
		page, err := c.ListRoutes(cmd.Context(), epID, client.ListOptions{Limit: 200})
		if err != nil {
			return err
		}
		return a.render(page.Items, func(w *tabwriter.Writer) {
			fmt.Fprintln(w, "ID\tNAME\tENABLED\tENDPOINT\tDESTINATIONS\tFILTER\tTRANSFORM")
			for _, r := range page.Items {
				filter, _ := json.Marshal(r.Filter)
				fmt.Fprintf(w, "%s\t%s\t%v\t%s\t%d\t%s\t%v\n", r.ID, r.Name, r.Enabled, r.EndpointID, len(r.DestinationIDs), truncate(string(filter), 50), !r.Transform.IsZero())
			}
		})
	}}
	list.Flags().StringVar(&endpoint, "endpoint", "", "endpoint id or name")

	var expr, bodyExpr, name string
	var dests []string
	create := &cobra.Command{Use: "create <endpoint>", Short: "Route events of an endpoint to destinations", Args: exactArgs(1, "<endpoint id or name>"),
		Example: `  wrongendpoint routes create "Stripe test" --to billing --filter 'body.type.startsWith("invoice.")'
  wrongendpoint routes create github --to ci --body '{"repo": body.repository.full_name, "sha": body.after}'`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			epID, err := resolveEndpoint(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			if len(dests) == 0 {
				return &exitError{ExitUsage, "at least one --to <destination> is required"}
			}
			page, err := c.ListDestinations(cmd.Context(), client.ListOptions{Limit: 200})
			if err != nil {
				return err
			}
			in := api.RouteInput{EndpointID: epID, Name: name}
			for _, ref := range dests {
				id, err := resolveByName(ref, "destination", page.Items, func(d api.Destination) string { return d.Name }, func(d api.Destination) string { return d.ID })
				if err != nil {
					return err
				}
				in.DestinationIDs = append(in.DestinationIDs, id)
			}
			if in.Name == "" {
				in.Name = "to " + strings.Join(dests, ", ")
			}
			if expr != "" {
				in.Filter = &ruleFilter{Expression: expr}
			}
			if bodyExpr != "" {
				in.Transform = &ruleTransform{BodyExpression: bodyExpr}
			}
			r, err := c.CreateRoute(cmd.Context(), in)
			if err != nil {
				return err
			}
			return a.render(r, func(w *tabwriter.Writer) { fmt.Fprintf(w, "Created route %s (%s).\n", r.Name, r.ID) })
		}}
	create.Flags().StringArrayVar(&dests, "to", nil, "destination id or name (repeatable)")
	create.Flags().StringVar(&expr, "filter", "", "CEL expression that must be true for an event to be routed")
	create.Flags().StringVar(&bodyExpr, "body", "", "CEL expression that produces the forwarded JSON body")
	create.Flags().StringVar(&name, "name", "", "route name")

	del := &cobra.Command{Use: "delete <route-id>", Short: "Delete a route", Args: exactArgs(1, "<route-id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		if err := c.DeleteRoute(cmd.Context(), args[0]); err != nil {
			return err
		}
		return a.say("Deleted route %s.", args[0])
	}}

	var routeID, event string
	preview := &cobra.Command{Use: "preview", Short: "Dry-run a route against a captured event (nothing is sent)", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if routeID == "" || event == "" {
			return &exitError{ExitUsage, "--route and --event are required"}
		}
		c, err := a.client()
		if err != nil {
			return err
		}
		p, err := c.PreviewRoute(cmd.Context(), api.RoutePreviewInput{EventID: event, RouteID: routeID})
		if err != nil {
			return err
		}
		return a.render(p, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "Matched: %v\n", p.Matched)
			for _, s := range p.Steps {
				mark := "✗"
				if s.Matched {
					mark = "✓"
				}
				fmt.Fprintf(w, "  %s %s\t%s\n", mark, s.Condition, truncate(s.Detail, 60))
			}
			if p.Error != "" {
				fmt.Fprintf(w, "Transformation error: %s\n", p.Error)
			}
			if p.Request != nil {
				fmt.Fprintf(w, "\n%s %s\n", p.Request.Method, p.Request.URL)
				for _, h := range p.Request.Headers {
					fmt.Fprintf(w, "  %s:\t%s\n", h.Name, h.Value)
				}
				fmt.Fprintf(w, "\n%s\n", truncate(p.Request.Body.Data, 2000))
			}
		})
	}}
	preview.Flags().StringVar(&routeID, "route", "", "route id")
	preview.Flags().StringVar(&event, "event", "", "event id")
	cmd.AddCommand(list, create, del, preview)
	return cmd
}

func (a *app) deliveriesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "deliveries", Aliases: []string{"delivery"}, Short: "Inspect, retry and cancel deliveries"}
	var status, event, dest string
	var limit int
	list := &cobra.Command{Use: "list", Short: "List deliveries", Args: cobra.NoArgs,
		Example: `  wrongendpoint deliveries list --status dead      # the dead-letter queue`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			items, err := client.All(cmd.Context(), limit, func(cur string) (api.Page[api.Delivery], error) {
				return c.ListDeliveries(cmd.Context(), client.DeliveryQuery{ListOptions: client.ListOptions{Cursor: cur, Limit: min(limit, 200)}, Status: status, EventID: event, DestinationID: dest})
			})
			if err != nil {
				return err
			}
			return a.render(items, func(w *tabwriter.Writer) {
				fmt.Fprintln(w, "ID\tAGE\tDESTINATION\tSTATUS\tATTEMPTS\tLAST\tTRIGGER\tERROR")
				for _, d := range items {
					last := "-"
					if d.LastStatusCode != nil {
						last = fmt.Sprint(*d.LastStatusCode)
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d/%d\t%s\t%s\t%s\n", d.ID, age(d.CreatedAt), d.DestinationName, d.Status, d.AttemptCount, d.MaxAttempts, last, d.Trigger, truncate(d.LastError, 50))
				}
			})
		}}
	list.Flags().StringVar(&status, "status", "", "pending, running, succeeded, dead or cancelled")
	list.Flags().StringVar(&event, "event", "", "event id")
	list.Flags().StringVar(&dest, "destination", "", "destination id")
	list.Flags().IntVar(&limit, "limit", 50, "maximum number of deliveries")

	get := &cobra.Command{Use: "get <delivery-id>", Short: "Show a delivery with every attempt", Args: exactArgs(1, "<delivery-id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		d, err := c.GetDelivery(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return a.render(d, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "Delivery:\t%s\nEvent:\t%s\nDestination:\t%s\nStatus:\t%s (%d of %d attempts)\nTrigger:\t%s\n", d.ID, d.EventID, d.DestinationName, d.Status, d.AttemptCount, d.MaxAttempts, d.Trigger)
			if d.Status == "pending" {
				fmt.Fprintf(w, "Next attempt:\t%s\n", d.NextAttemptAt.Format(time.RFC3339))
			}
			for _, at := range d.Attempts {
				fmt.Fprintf(w, "\nAttempt %d — %s", at.Attempt, at.Status)
				if at.ResponseStatus != nil {
					fmt.Fprintf(w, " — HTTP %d", *at.ResponseStatus)
				}
				if at.DurationMs != nil {
					fmt.Fprintf(w, " in %d ms", *at.DurationMs)
				}
				fmt.Fprintf(w, "\n  %s %s\n", at.RequestMethod, at.RequestURL)
				if at.ErrorMessage != "" {
					fmt.Fprintf(w, "  error (%s): %s\n", at.ErrorKind, at.ErrorMessage)
				}
				if at.ResponseBody != nil && at.ResponseBody.Data != "" {
					fmt.Fprintf(w, "  response: %s\n", truncate(at.ResponseBody.Data, 300))
				}
			}
		})
	}}
	action := func(use, desc string, fn func(*client.Client, *cobra.Command, string) (api.Delivery, error)) *cobra.Command {
		return &cobra.Command{Use: use + " <delivery-id>", Short: desc, Args: exactArgs(1, "<delivery-id>"), RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			d, err := fn(c, cmd, args[0])
			if err != nil {
				return err
			}
			return a.render(d, func(w *tabwriter.Writer) { fmt.Fprintf(w, "Delivery %s is now %s.\n", d.ID, d.Status) })
		}}
	}
	cmd.AddCommand(list, get,
		action("retry", "Retry a dead or cancelled delivery (same delivery, new attempts)", func(c *client.Client, cmd *cobra.Command, id string) (api.Delivery, error) {
			return c.RetryDelivery(cmd.Context(), id)
		}),
		action("cancel", "Cancel a pending or running delivery", func(c *client.Client, cmd *cobra.Command, id string) (api.Delivery, error) {
			return c.CancelDelivery(cmd.Context(), id)
		}))
	return cmd
}

func (a *app) replayCmd() *cobra.Command {
	var events, deliveries []string
	var to, note, body, bodyFile, method string
	var headers []string
	var yes, previewOnly bool
	cmd := &cobra.Command{
		Use:   "replay",
		Short: "Replay events or deliveries as new deliveries",
		Long: `Replay creates NEW deliveries for existing events. The stored events are never changed.

  --event     replay events through the current routes of their endpoint,
              or to one destination with --to
  --delivery  replay deliveries to their destination with the request they were created with

Use --body, --method and --header to edit a single replayed request. A replay that creates
more than 25 deliveries asks for confirmation (--yes). To continue a failed delivery under
its own identifier instead, use "wrongendpoint deliveries retry".`,
		Example: `  wrongendpoint replay --event 0192... --preview
  wrongendpoint replay --event 0192... --to staging --header 'X-Debug: 1' --body @fixed.json
  wrongendpoint deliveries list --status dead -o json | jq -r '.[].id' | xargs -I{} wrongendpoint replay --delivery {} --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			in := api.ReplayInput{EventIDs: events, DeliveryIDs: deliveries, Note: note}
			if to != "" {
				page, err := c.ListDestinations(cmd.Context(), client.ListOptions{Limit: 200})
				if err != nil {
					return err
				}
				if in.DestinationID, err = resolveByName(to, "destination", page.Items, func(d api.Destination) string { return d.Name }, func(d api.Destination) string { return d.ID }); err != nil {
					return err
				}
				in.Target = "destination"
			}
			if body != "" || bodyFile != "" || method != "" || len(headers) > 0 {
				mods := &api.ReplayModifications{Method: strings.ToUpper(method)}
				if strings.HasPrefix(body, "@") {
					bodyFile, body = body[1:], ""
				}
				if bodyFile != "" {
					raw, err := os.ReadFile(bodyFile)
					if err != nil {
						return err
					}
					body = string(raw)
				}
				if body != "" {
					mods.Body = &body
				}
				for _, h := range headers {
					k, v, ok := strings.Cut(h, ":")
					if !ok {
						return &exitError{ExitUsage, "--header must be 'Name: value'"}
					}
					mods.SetHeaders = append(mods.SetHeaders, api.Header{Name: strings.TrimSpace(k), Value: strings.TrimSpace(v)})
				}
				in.Modifications = mods
			}
			preview, err := c.PreviewReplay(cmd.Context(), in)
			if err != nil {
				return err
			}
			showPreview := func(w *tabwriter.Writer) {
				fmt.Fprintf(w, "%d event(s) -> %d new deliver%s\n", preview.EventCount, preview.DeliveryCount, map[bool]string{true: "y", false: "ies"}[preview.DeliveryCount == 1])
				for _, it := range preview.Items {
					if it.Skipped != "" {
						fmt.Fprintf(w, "  skip\t%s\t%s\n", it.EventID, it.Skipped)
					} else {
						fmt.Fprintf(w, "  send\t%s\t-> %s\n", it.EventID, it.DestinationName)
					}
				}
				if preview.ItemsTruncated {
					fmt.Fprintln(w, "  …")
				}
			}
			if previewOnly {
				return a.render(preview, showPreview)
			}
			if preview.RequiresConfirmation && !yes {
				if !a.json() {
					w := tabwriter.NewWriter(a.errOut, 2, 8, 2, ' ', 0)
					showPreview(w)
					w.Flush()
				}
				return &exitError{ExitUsage, fmt.Sprintf("this replay creates %d deliveries; repeat with --yes to confirm", preview.DeliveryCount)}
			}
			in.Confirm = yes || !preview.RequiresConfirmation
			ctx := cmd.Context()
			if nonce := os.Getenv("WRONGENDPOINT_APPROVAL_NONCE"); nonce != "" {
				ctx = client.WithApproval(ctx, nonce)
			} else if preview.RequiresConfirmation {
				return &exitError{ExitUsage, "This replay requires a single-use WRONGENDPOINT_APPROVAL_NONCE from another administrator."}
			}
			r, err := c.CreateReplay(ctx, in, "")
			if err != nil {
				return err
			}
			return a.render(r, func(w *tabwriter.Writer) {
				fmt.Fprintf(w, "Replay %s created %d deliver%s.\nFollow with: wrongendpoint deliveries list --limit %d\n", r.ID, r.DeliveryCount, map[bool]string{true: "y", false: "ies"}[r.DeliveryCount == 1], max(r.DeliveryCount, 1))
			})
		},
	}
	f := cmd.Flags()
	f.StringArrayVar(&events, "event", nil, "event id to replay (repeatable)")
	f.StringArrayVar(&deliveries, "delivery", nil, "delivery id to replay (repeatable)")
	f.StringVar(&to, "to", "", "destination id or name (for --event)")
	f.StringVar(&note, "note", "", "reason, stored in the replay history")
	f.StringVar(&body, "body", "", "replacement body, or @file")
	f.StringVar(&bodyFile, "body-file", "", "file with the replacement body")
	f.StringVar(&method, "method", "", "replacement HTTP method")
	f.StringArrayVar(&headers, "header", nil, "header to set, 'Name: value' (repeatable)")
	f.BoolVar(&yes, "yes", false, "confirm a replay that creates more than 25 deliveries")
	f.BoolVar(&previewOnly, "preview", false, "show what would be replayed and send nothing")
	return cmd
}

func (a *app) mocksCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "mocks", Aliases: []string{"mock"}, Short: "Manage mock HTTP endpoints"}
	resolve := func(cmd *cobra.Command, c *client.Client, ref string) (string, error) {
		page, err := c.ListMocks(cmd.Context(), client.ListOptions{Limit: 200})
		if err != nil {
			return "", err
		}
		return resolveByName(ref, "mock", page.Items, func(m api.Mock) string { return m.Name }, func(m api.Mock) string { return m.ID })
	}
	list := &cobra.Command{Use: "list", Short: "List mocks", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		page, err := c.ListMocks(cmd.Context(), client.ListOptions{Limit: 200})
		if err != nil {
			return err
		}
		return a.render(page.Items, func(w *tabwriter.Writer) {
			fmt.Fprintln(w, "ID\tNAME\tRULES\tENABLED\tURL")
			for _, m := range page.Items {
				fmt.Fprintf(w, "%s\t%s\t%d\t%v\t%s\n", m.ID, m.Name, m.RuleCount, m.Enabled, m.URL)
			}
		})
	}}
	create := &cobra.Command{Use: "create <name>", Short: "Create a mock and print its base URL", Args: exactArgs(1, "<name>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		m, err := c.CreateMock(cmd.Context(), api.MockInput{Name: args[0]})
		if err != nil {
			return err
		}
		return a.render(m, func(w *tabwriter.Writer) { fmt.Fprintf(w, "Created mock %s\nID:\t%s\nURL:\t%s\n", m.Name, m.ID, m.URL) })
	}}
	var force bool
	del := &cobra.Command{Use: "delete <mock>", Short: "Delete a mock and its request history", Args: exactArgs(1, "<mock id or name>"), RunE: func(cmd *cobra.Command, args []string) error {
		if !force {
			return &exitError{ExitUsage, "repeat with --yes to delete the mock and its recorded requests"}
		}
		c, err := a.client()
		if err != nil {
			return err
		}
		id, err := resolve(cmd, c, args[0])
		if err != nil {
			return err
		}
		if err := c.DeleteMock(cmd.Context(), id); err != nil {
			return err
		}
		return a.say("Deleted mock %s.", id)
	}}
	del.Flags().BoolVar(&force, "yes", false, "confirm the deletion")

	rules := &cobra.Command{Use: "rules <mock>", Short: "List the rules of a mock in resolution order", Args: exactArgs(1, "<mock id or name>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		id, err := resolve(cmd, c, args[0])
		if err != nil {
			return err
		}
		list, err := c.ListMockRules(cmd.Context(), id)
		if err != nil {
			return err
		}
		return a.render(list, func(w *tabwriter.Writer) {
			fmt.Fprintln(w, "ORDER\tID\tMETHOD\tPATH\tPRIORITY\tRESPONSES\tHITS\tNAME")
			for i, r := range list {
				var codes []string
				for _, resp := range r.Responses {
					codes = append(codes, fmt.Sprint(resp.Status))
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d\t%s\t%d\t%s\n", i+1, r.ID, r.Method, r.Path, r.Priority, strings.Join(codes, ","), r.HitCount, r.Name)
			}
		})
	}}
	var method, path, body, jsonBody, name string
	var status, delay, priority int
	addRule := &cobra.Command{Use: "add-rule <mock>", Short: "Add a rule to a mock", Args: exactArgs(1, "<mock id or name>"),
		Example: `  wrongendpoint mocks add-rule payments --method GET --path '/v1/customers/{id}' --json '{"id":"{{ params.id }}","object":"customer"}'
  wrongendpoint mocks add-rule payments --method POST --path /v1/charges --status 402 --json '{"error":"card_declined"}' --delay 300`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			id, err := resolve(cmd, c, args[0])
			if err != nil {
				return err
			}
			resp := api.MockResponse{Status: status, Body: body, DelayMs: delay, Template: true}
			if jsonBody != "" {
				if err := json.Unmarshal([]byte(jsonBody), &resp.JSON); err != nil {
					return &exitError{ExitUsage, "--json is not valid JSON: " + err.Error()}
				}
			}
			r, err := c.CreateMockRule(cmd.Context(), id, api.MockRuleInput{Name: name, Method: method, Path: path, Priority: priority, Responses: []api.MockResponse{resp}})
			if err != nil {
				return err
			}
			return a.render(r, func(w *tabwriter.Writer) { fmt.Fprintf(w, "Added rule %s %s (%s).\n", r.Method, r.Path, r.ID) })
		}}
	af := addRule.Flags()
	af.StringVar(&method, "method", "*", "HTTP method, or * for any")
	af.StringVar(&path, "path", "", "path pattern, for example /users/{id} or /files/*")
	af.IntVar(&status, "status", 200, "response status")
	af.StringVar(&body, "body", "", "response body text")
	af.StringVar(&jsonBody, "json", "", "response body as JSON; strings may contain {{ expression }} placeholders")
	af.IntVar(&delay, "delay", 0, "simulated latency in milliseconds")
	af.IntVar(&priority, "priority", 0, "higher priority wins among overlapping rules")
	af.StringVar(&name, "name", "", "rule name")
	_ = addRule.MarkFlagRequired("path")

	var replace bool
	importCmd := &cobra.Command{Use: "import-openapi <mock> <file>", Short: "Create rules from an OpenAPI 3 document", Args: exactArgs(2, "<mock id or name> <file>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		id, err := resolve(cmd, c, args[0])
		if err != nil {
			return err
		}
		doc, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		res, err := c.ImportMockOpenAPI(cmd.Context(), id, api.MockImportInput{Document: string(doc), Replace: replace})
		if err != nil {
			return err
		}
		return a.render(res, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "Created %d rule(s).\n", res.Created)
			for _, warn := range res.Warnings {
				fmt.Fprintf(w, "warning: %s\n", warn)
			}
		})
	}}
	importCmd.Flags().BoolVar(&replace, "replace", false, "delete the existing rules first")

	var vMethod, vPath string
	var exactly, atLeast int
	verify := &cobra.Command{Use: "verify <mock>", Short: "Check that expected requests reached a mock (exit 1 when not)", Args: exactArgs(1, "<mock id or name>"),
		Example: `  wrongendpoint mocks verify payments --method POST --path /v1/charges --exactly 1`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			id, err := resolve(cmd, c, args[0])
			if err != nil {
				return err
			}
			in := api.MockVerifyInput{Method: vMethod, Path: vPath}
			if cmd.Flags().Changed("exactly") {
				in.Exactly = &exactly
			}
			if cmd.Flags().Changed("at-least") {
				in.AtLeast = &atLeast
			}
			res, err := c.VerifyMock(cmd.Context(), id, in)
			if err != nil {
				return err
			}
			if err := a.render(res, func(w *tabwriter.Writer) {
				mark := "PASS"
				if !res.Passed {
					mark = "FAIL"
				}
				fmt.Fprintf(w, "%s: %d matching request(s), expected %s\n", mark, res.Count, res.Expected)
			}); err != nil {
				return err
			}
			if !res.Passed {
				return &exitError{ExitFailure, ""}
			}
			return nil
		}}
	verify.Flags().StringVar(&vMethod, "method", "", "HTTP method")
	verify.Flags().StringVar(&vPath, "path", "", "path pattern")
	verify.Flags().IntVar(&exactly, "exactly", 0, "expected exact number of requests")
	verify.Flags().IntVar(&atLeast, "at-least", 1, "expected minimum number of requests")

	var clear bool
	reset := &cobra.Command{Use: "reset <mock>", Short: "Restart response sequences (and optionally clear history)", Args: exactArgs(1, "<mock id or name>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		id, err := resolve(cmd, c, args[0])
		if err != nil {
			return err
		}
		if err := c.ResetMock(cmd.Context(), id, clear); err != nil {
			return err
		}
		return a.say("Reset mock %s.", id)
	}}
	reset.Flags().BoolVar(&clear, "clear-requests", false, "also delete the recorded requests")

	cmd.AddCommand(list, create, del, rules, addRule, importCmd, verify, reset)
	return cmd
}
