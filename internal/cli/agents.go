package cli

import (
	"fmt"
	"github.com/apet97/wrongendpoint/pkg/client"
	"github.com/spf13/cobra"
	"strings"
	"text/tabwriter"
)

func (a *app) permissionsCmd() *cobra.Command {
	return &cobra.Command{Use: "permissions", Short: "List effective workspace permissions", Args: exactArgs(0, ""), RunE: func(cmd *cobra.Command, _ []string) error {
		c, e := a.client()
		if e != nil {
			return e
		}
		v, e := c.Permissions(cmd.Context())
		if e != nil {
			return e
		}
		return a.render(v, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "Role\t%s\nScopes\t%s\nOperations\t%s\n", v.Role, strings.Join(v.Scopes, ", "), strings.Join(v.OperationIDs, ", "))
		})
	}}
}
func (a *app) explainCmd() *cobra.Command {
	return &cobra.Command{Use: "explain <delivery-id>", Short: "Explain the last failure or claim gate", Args: exactArgs(1, "<delivery-id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, e := a.client()
		if e != nil {
			return e
		}
		v, e := c.DiagnoseDelivery(cmd.Context(), args[0])
		if e != nil {
			return e
		}
		return a.render(v, func(w *tabwriter.Writer) {
			fmt.Fprintf(w, "Delivery\t%s\nDiagnosis\t%s\n", v.DeliveryID, v.Classification)
			for _, n := range v.NextActions {
				fmt.Fprintf(w, "Next\t%s %s\n", n.OperationID, n.Parameters["id"])
			}
		})
	}}
}
func (a *app) waitCmd() *cobra.Command {
	var seconds int
	var after, ep string
	root := &cobra.Command{Use: "wait", Short: "Wait for an event or a final delivery"}
	root.PersistentFlags().IntVar(&seconds, "seconds", 30, "maximum seconds to wait (0 to 60)")
	connection := func() (*client.Client, error) {
		if seconds < 0 || seconds > 60 {
			return nil, &exitError{ExitUsage, "--seconds must be between 0 and 60"}
		}
		return a.client()
	}
	event := &cobra.Command{Use: "event", Short: "Wait for a new matching event", Args: exactArgs(0, ""), RunE: func(cmd *cobra.Command, _ []string) error {
		c, e := connection()
		if e != nil {
			return e
		}
		q := client.EventQuery{ListOptions: client.ListOptions{Limit: 1}, EndpointID: ep, After: after}
		if q.After == "" {
			p, e := c.ListEvents(cmd.Context(), q)
			if e != nil {
				return e
			}
			if len(p.Items) > 0 {
				q.After = p.Items[0].ID
			}
		}
		q.Wait = seconds
		p, e := c.ListEvents(cmd.Context(), q)
		if e != nil {
			return e
		}
		if len(p.Items) == 0 {
			return &exitError{ExitWaitTimeout, "no matching event before timeout"}
		}
		v := p.Items[0]
		return a.render(v, func(w *tabwriter.Writer) { fmt.Fprintf(w, "%s\t%s\t%s\n", v.ID, v.Method, v.Path) })
	}}
	event.Flags().StringVar(&after, "after", "", "only events newer than this ID (default: start now)")
	event.Flags().StringVar(&ep, "endpoint-id", "", "restrict to this endpoint")
	d := &cobra.Command{Use: "delivery <id>", Short: "Wait for succeeded, dead or cancelled", Args: exactArgs(1, "<id>"), RunE: func(cmd *cobra.Command, args []string) error {
		c, e := connection()
		if e != nil {
			return e
		}
		v, e := c.WaitDelivery(cmd.Context(), args[0], seconds)
		if e != nil {
			return e
		}
		if e = a.render(v, func(w *tabwriter.Writer) { fmt.Fprintf(w, "%s\t%s\n", v.ID, v.Status) }); e != nil {
			return e
		}
		if v.Status == "pending" || v.Status == "running" {
			return &exitError{ExitWaitTimeout, "delivery is not final"}
		}
		return nil
	}}
	root.AddCommand(event, d)
	return root
}
