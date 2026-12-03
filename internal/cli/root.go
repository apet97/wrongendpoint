// Package cli implements the wrongendpoint command-line client.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/pkg/client"
)

// Exit codes.
const (
	ExitOK          = 0
	ExitFailure     = 1 // general failure, including failed tests
	ExitUsage       = 2
	ExitAuth        = 3 // authentication or permission problem
	ExitNotFound    = 4
	ExitUnavailable = 5 // network problem or server unavailable
)

// exitError carries an exit code without printing an extra message.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

// Profile is one saved installation and credential.
type Profile struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// Config is the content of the CLI configuration file.
type Config struct {
	Current  string             `json:"current"`
	Profiles map[string]Profile `json:"profiles"`
}

type app struct {
	out, errOut io.Writer
	in          io.Reader
	output      string
	profile     string
	urlFlag     string
	tokenFlag   string
	configPath  string
}

func (a *app) configFile() string {
	if a.configPath != "" {
		return a.configPath
	}
	if p := os.Getenv("WRONGENDPOINT_CONFIG"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "wrongendpoint", "config.json")
}

func (a *app) loadConfig() (*Config, error) {
	cfg := &Config{Profiles: map[string]Profile{}}
	raw, err := os.ReadFile(a.configFile())
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("configuration file %s is not valid JSON: %w", a.configFile(), err)
	}
	if cfg.Profiles == nil {
		cfg.Profiles = map[string]Profile{}
	}
	return cfg, nil
}

func (a *app) saveConfig(cfg *Config) error {
	path := a.configFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	// The file contains an API token: owner-only permissions.
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

func (a *app) profileName(cfg *Config) string {
	switch {
	case a.profile != "":
		return a.profile
	case os.Getenv("WRONGENDPOINT_PROFILE") != "":
		return os.Getenv("WRONGENDPOINT_PROFILE")
	case cfg.Current != "":
		return cfg.Current
	}
	return "default"
}

// client resolves the installation URL and token: flags, then environment, then profile.
func (a *app) client() (*client.Client, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	p := cfg.Profiles[a.profileName(cfg)]
	url, token := p.URL, p.Token
	if v := os.Getenv("WRONGENDPOINT_URL"); v != "" {
		url = v
	}
	if v := os.Getenv("WRONGENDPOINT_TOKEN"); v != "" {
		token = v
	}
	if a.urlFlag != "" {
		url = a.urlFlag
	}
	if a.tokenFlag != "" {
		token = a.tokenFlag
	}
	if url == "" || token == "" {
		return nil, &exitError{ExitAuth, "not logged in: run `wrongendpoint login --url <installation URL>` or set WRONGENDPOINT_URL and WRONGENDPOINT_TOKEN"}
	}
	c := client.New(url, token)
	c.UserAgent = "wrongendpoint-cli/" + config.Version
	return c, nil
}

func (a *app) json() bool { return a.output == "json" }

// render prints v as JSON, or as a table built by table().
func (a *app) render(v any, table func(w *tabwriter.Writer)) error {
	if a.json() {
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(v)
	}
	w := tabwriter.NewWriter(a.out, 2, 8, 2, ' ', 0)
	table(w)
	return w.Flush()
}

func (a *app) say(format string, args ...any) {
	if !a.json() {
		fmt.Fprintf(a.out, format+"\n", args...)
	}
}

func short(id string) string { return id }

func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\t", " ")
	if len(s) > n {
		return s[:n-1] + "…"
	}
	return s
}

// resolveEndpoint accepts an endpoint identifier or an exact (case-insensitive) name.
func resolveEndpoint(ctx context.Context, c *client.Client, ref string) (string, error) {
	if ids.Valid(ref) {
		return ref, nil
	}
	page, err := c.ListEndpoints(ctx, client.ListOptions{Limit: 200}, true)
	if err != nil {
		return "", err
	}
	var matches []string
	for _, e := range page.Items {
		if strings.EqualFold(e.Name, ref) {
			matches = append(matches, e.ID)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", &exitError{ExitNotFound, fmt.Sprintf("no endpoint named %q", ref)}
	}
	return "", &exitError{ExitUsage, fmt.Sprintf("%d endpoints are named %q; use the identifier", len(matches), ref)}
}

func resolveByName[T any](ref, kind string, items []T, name func(T) string, id func(T) string) (string, error) {
	if ids.Valid(ref) {
		return ref, nil
	}
	var matches []string
	for _, it := range items {
		if strings.EqualFold(name(it), ref) {
			matches = append(matches, id(it))
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", &exitError{ExitNotFound, fmt.Sprintf("no %s named %q", kind, ref)}
	}
	return "", &exitError{ExitUsage, fmt.Sprintf("%d %ss are named %q; use the identifier", len(matches), kind, ref)}
}

// exitCode maps an error to a process exit code.
func exitCode(err error) int {
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	var apiErr *client.Error
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden:
			return ExitAuth
		case apiErr.Status == http.StatusNotFound:
			return ExitNotFound
		case apiErr.Status >= 500 || apiErr.Status == http.StatusTooManyRequests:
			return ExitUnavailable
		}
		return ExitFailure
	}
	if strings.Contains(err.Error(), "request to ") && strings.Contains(err.Error(), " failed") {
		return ExitUnavailable
	}
	return ExitFailure
}

// Run executes the CLI and returns the process exit code.
func Run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	a := &app{out: out, errOut: errOut, in: in}
	root := a.rootCommand()
	root.SetArgs(args)
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetIn(in)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return ExitOK
	}
	code := exitCode(err)
	var ee *exitError
	if errors.As(err, &ee) && ee.msg == "" {
		return code
	}
	if a.json() {
		payload := map[string]any{"error": err.Error(), "exit_code": code}
		var apiErr *client.Error
		if errors.As(err, &apiErr) {
			payload["code"], payload["status"], payload["request_id"] = apiErr.Code, apiErr.Status, apiErr.RequestID
		}
		json.NewEncoder(errOut).Encode(payload) //nolint:errcheck
	} else {
		fmt.Fprintln(errOut, "Error:", err)
	}
	return code
}

func (a *app) rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "wrongendpoint",
		Short: "Capture, inspect, forward, replay and mock webhooks",
		Long: `wrongendpoint is the command-line client of WrongEndpoint, a webhook engineering
and API debugging platform.

Authenticate once with "wrongendpoint login", or set WRONGENDPOINT_URL and
WRONGENDPOINT_TOKEN (for CI). Every command supports --output json.

Exit codes: 0 success, 1 failure (including failed tests), 2 usage error,
3 authentication or permission error, 4 not found, 5 server unavailable.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       config.Version,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if a.output != "table" && a.output != "json" {
				return &exitError{ExitUsage, "--output must be table or json"}
			}
			return nil
		},
	}
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &exitError{ExitUsage, err.Error()} })
	pf := root.PersistentFlags()
	pf.StringVarP(&a.output, "output", "o", "table", "output format: table or json")
	pf.StringVar(&a.profile, "profile", "", "configuration profile (default: the current profile)")
	pf.StringVar(&a.urlFlag, "url", "", "installation URL (overrides the profile and WRONGENDPOINT_URL)")
	pf.StringVar(&a.tokenFlag, "token", "", "API token (overrides the profile and WRONGENDPOINT_TOKEN)")
	pf.StringVar(&a.configPath, "config", "", "configuration file (default: user config directory)")

	root.AddCommand(a.loginCmd(), a.logoutCmd(), a.whoamiCmd(), a.profilesCmd(),
		a.endpointsCmd(), a.eventsCmd(), a.sendCmd(), a.signCmd(), a.templatesCmd(), a.listenCmd(),
		a.destinationsCmd(), a.routesCmd(), a.deliveriesCmd(), a.replayCmd(), a.mocksCmd(), a.testCmd(), a.statusCmd(), a.mcpCmd())
	return root
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func exactArgs(n int, usage string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) != n {
			return &exitError{ExitUsage, fmt.Sprintf("usage: %s %s", cmd.CommandPath(), usage)}
		}
		return nil
	}
}
