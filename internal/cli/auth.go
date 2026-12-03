package cli

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/mcpserver"
	"github.com/wrongendpoint/wrongendpoint/pkg/client"
)

func (a *app) loginCmd() *cobra.Command {
	var tokenStdin bool
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Save an installation URL and API token",
		Long: `Save the URL of a WrongEndpoint installation and an API token in a profile.

Create a token in the web application under Settings > API tokens. A token belongs
to one workspace, so one profile selects one workspace. Use --profile to keep several
workspaces or installations side by side.

The token is read from --token, from standard input with --token-stdin, or from an
interactive prompt. It is stored in the configuration file with owner-only permissions.`,
		Example: `  wrongendpoint login --url https://hooks.example.com
  echo "$TOKEN" | wrongendpoint login --url https://hooks.example.com --token-stdin --profile staging`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			url := a.urlFlag
			if url == "" {
				url = os.Getenv("WRONGENDPOINT_URL")
			}
			if url == "" {
				return &exitError{ExitUsage, "--url is required"}
			}
			token := a.tokenFlag
			switch {
			case token != "":
			case tokenStdin:
				line, _ := bufio.NewReader(a.in).ReadString('\n')
				token = strings.TrimSpace(line)
			default:
				f, ok := a.in.(*os.File)
				if !ok || !term.IsTerminal(int(f.Fd())) {
					return &exitError{ExitUsage, "no terminal: pass --token or --token-stdin"}
				}
				fmt.Fprint(a.errOut, "API token: ")
				raw, err := term.ReadPassword(int(f.Fd()))
				fmt.Fprintln(a.errOut)
				if err != nil {
					return err
				}
				token = strings.TrimSpace(string(raw))
			}
			if token == "" {
				return &exitError{ExitUsage, "the token is empty"}
			}
			c := client.New(url, token)
			ws, err := c.Workspace(cmd.Context())
			if err != nil {
				return fmt.Errorf("the token was not accepted by %s: %w", url, err)
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			name := a.profileName(cfg)
			cfg.Profiles[name] = Profile{URL: c.BaseURL, Token: token}
			cfg.Current = name
			if err := a.saveConfig(cfg); err != nil {
				return err
			}
			return a.render(map[string]any{"profile": name, "url": c.BaseURL, "workspace": ws.Name, "role": ws.Role}, func(w *tabwriter.Writer) {
				fmt.Fprintf(w, "Logged in to %s\nWorkspace:\t%s (role %s)\nProfile:\t%s\n", c.BaseURL, ws.Name, ws.Role, name)
			})
		},
	}
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "read the token from standard input")
	return cmd
}

func (a *app) logoutCmd() *cobra.Command {
	return &cobra.Command{
		Use: "logout", Short: "Remove the saved credentials of the profile", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			name := a.profileName(cfg)
			delete(cfg.Profiles, name)
			if cfg.Current == name {
				cfg.Current = ""
				for _, k := range sortedKeys(cfg.Profiles) {
					cfg.Current = k
					break
				}
			}
			if err := a.saveConfig(cfg); err != nil {
				return err
			}
			a.say("Removed profile %s.", name)
			return nil
		},
	}
}

func (a *app) whoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use: "whoami", Short: "Show the installation, workspace and role in use", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			ws, err := c.Workspace(cmd.Context())
			if err != nil {
				return err
			}
			return a.render(map[string]any{"url": c.BaseURL, "workspace": ws}, func(w *tabwriter.Writer) {
				fmt.Fprintf(w, "Installation:\t%s\nWorkspace:\t%s\nWorkspace ID:\t%s\nRole:\t%s\nRetention:\t%d days\n", c.BaseURL, ws.Name, ws.ID, ws.Role, ws.RetentionDays)
			})
		},
	}
}

func (a *app) profilesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "profiles", Aliases: []string{"workspace", "workspaces"}, Short: "List saved profiles and select the workspace to use",
		Long: "A profile is an installation URL with an API token. Tokens are bound to one workspace, so selecting a profile selects a workspace."}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List profiles", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			type row struct {
				Name    string `json:"name"`
				URL     string `json:"url"`
				Current bool   `json:"current"`
			}
			var rows []row
			for _, name := range sortedKeys(cfg.Profiles) {
				rows = append(rows, row{name, cfg.Profiles[name].URL, name == cfg.Current})
			}
			return a.render(rows, func(w *tabwriter.Writer) {
				fmt.Fprintln(w, "CURRENT\tPROFILE\tURL")
				for _, r := range rows {
					mark := ""
					if r.Current {
						mark = "*"
					}
					fmt.Fprintf(w, "%s\t%s\t%s\n", mark, r.Name, r.URL)
				}
			})
		},
	}, &cobra.Command{
		Use: "use <profile>", Short: "Make a profile (and its workspace) the default", Args: exactArgs(1, "<profile>"),
		RunE: func(_ *cobra.Command, args []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			if _, ok := cfg.Profiles[args[0]]; !ok {
				return &exitError{ExitNotFound, fmt.Sprintf("no profile named %q; run `wrongendpoint profiles list`", args[0])}
			}
			cfg.Current = args[0]
			if err := a.saveConfig(cfg); err != nil {
				return err
			}
			a.say("Now using profile %s.", args[0])
			return nil
		},
	})
	return cmd
}

func (a *app) statusCmd() *cobra.Command {
	var window string
	cmd := &cobra.Command{
		Use: "status", Short: "Show ingestion, delivery and queue statistics", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			o, err := c.Overview(cmd.Context(), window)
			if err != nil {
				return err
			}
			return a.render(o, func(w *tabwriter.Writer) {
				fmt.Fprintf(w, "Window:\t%s\nEvents received:\t%d\nInvalid signatures:\t%d\n", window, o.Events, o.InvalidSignatures)
				fmt.Fprintf(w, "Delivery attempts:\t%d (%d succeeded, %d failed, %d lost)\nRetries:\t%d\nDead-lettered:\t%d\n", o.Attempts, o.Succeeded, o.Failed, o.Lost, o.Retries, o.DeadLettered)
				fmt.Fprintf(w, "Latency p50/p90/p99:\t%.0f / %.0f / %.0f ms\n", o.Latency.P50, o.Latency.P90, o.Latency.P99)
				fmt.Fprintf(w, "Queue:\t%d pending (%d due), %d running, %d dead\n", o.Queue.Pending, o.Queue.Due, o.Queue.Running, o.Queue.Dead)
				if o.Queue.OldestDueSeconds != nil {
					fmt.Fprintf(w, "Oldest due delivery:\t%.0f s\n", *o.Queue.OldestDueSeconds)
				}
			})
		},
	}
	cmd.Flags().StringVar(&window, "window", "24h", "time window: 1h, 6h, 24h or 7d")
	return cmd
}

func (a *app) mcpCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Run the Model Context Protocol server on standard input and output",
		Long: `Run a Model Context Protocol (MCP) server that lets an AI assistant inspect events and
deliveries, manage endpoints and mocks, and run tests in your workspace.

The server speaks MCP over standard input and output and calls the WrongEndpoint API with
the token of the selected profile (or WRONGENDPOINT_URL and WRONGENDPOINT_TOKEN). The
token's scopes limit what the assistant can do: use a read-only token for inspection only.
Operations that send requests to other systems require an explicit confirmation argument.`,
		Example: `  # Claude Desktop, Cursor and other clients: add to the MCP server configuration
  { "mcpServers": { "wrongendpoint": { "command": "wrongendpoint", "args": ["mcp"],
      "env": { "WRONGENDPOINT_URL": "https://hooks.example.com", "WRONGENDPOINT_TOKEN": "we_..." } } } }`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			c.UserAgent = "wrongendpoint-mcp/" + config.Version
			return mcpserver.Run(cmd.Context(), c, config.Version)
		},
	}
}
