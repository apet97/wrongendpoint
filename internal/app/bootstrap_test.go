package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

// Run the real server migrations in a fresh schema of the selected test database.
func bootstrapDatabase(t *testing.T) string {
	t.Helper()
	raw := testutil.AdminURL()
	conn, err := pgx.Connect(t.Context(), raw)
	if err != nil {
		if os.Getenv("WE_TEST_DATABASE_URL") == "" {
			t.Skip("set WE_TEST_DATABASE_URL to run the PostgreSQL bootstrap test")
		}
		t.Fatal(err)
	}
	schema := "we_bootstrap_" + ids.Token(8)
	t.Cleanup(func() { conn.Close(context.Background()) }) //nolint:errcheck
	if _, err := conn.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	query.Set("search_path", schema+",public")
	u.RawQuery = query.Encode()
	return u.String()
}

func checkPrivateEnv(t *testing.T, path string, output []byte) map[string]string {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("initializer must create a mode-0600 file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values := make(map[string]string)
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			values[key] = value
		}
	}
	for _, key := range []string{"WE_SETUP_TOKEN", "WE_SECRET_KEY", "POSTGRES_PASSWORD"} {
		if values[key] == "" || bytes.Contains(output, []byte(values[key])) {
			t.Fatalf("%s missing from private file or disclosed in process output", key)
		}
	}
	return values
}

func TestProtectedBootstrapComposeInit(t *testing.T) {
	dir := t.TempDir()
	scriptDir := filepath.Join(dir, "scripts")
	if err := os.Mkdir(scriptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../../scripts/init-env.sh")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(scriptDir, "init-env.sh")
	if err := os.WriteFile(path, script, 0o700); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(dir, ".env")
	for _, force := range []string{"0", "1"} {
		if force == "1" {
			if err := os.Chmod(envFile, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.CommandContext(t.Context(), path)
		cmd.Env = append(os.Environ(), "FORCE="+force)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Compose init: %v", err)
		}
		checkPrivateEnv(t, envFile, out)
	}
}

func TestProtectedBootstrap(t *testing.T) {
	dbURL := bootstrapDatabase(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "wrongendpoint-server")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/wrongendpoint-server").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	envFile := filepath.Join(dir, ".env")
	out, err := exec.CommandContext(t.Context(), bin, "init", "-o", envFile).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	checkPrivateEnv(t, envFile, out)
	if err := os.Chmod(envFile, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = exec.CommandContext(t.Context(), bin, "init", "-force", "-o", envFile).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	values := checkPrivateEnv(t, envFile, out)
	token := values["WE_SETUP_TOKEN"]
	const password = "bootstrap-test-owner-password"
	checkOutput := func(where string, data []byte) {
		t.Helper()
		for _, secret := range []string{token, password, values["WE_SECRET_KEY"], values["POSTGRES_PASSWORD"]} {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatalf("%s disclosed bootstrap credentials", where)
			}
		}
	}
	serve := func(ctx context.Context, role, setup string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, bin, "serve")
		cmd.Env = []string{"WE_DATABASE_URL=" + dbURL, "WE_SECRET_KEY=" + values["WE_SECRET_KEY"],
			"WE_LISTEN_ADDR=127.0.0.1:0", "WE_ROLE=" + role, "WE_SETUP_TOKEN=" + setup, "WE_LOG_LEVEL=debug"}
		return cmd
	}
	for _, role := range []string{"all", "api"} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		out, err := serve(ctx, role, "").CombinedOutput()
		cancel()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !bytes.Contains(out, []byte("wrongendpoint-server init")) {
			t.Fatalf("fresh %s must exit with operator init instructions", role)
		}
		checkOutput(role, out)
		if regexp.MustCompile(`"setup_token"|[a-z2-7]{32}|http server listening`).Match(out) {
			t.Fatalf("fresh %s logged a setup credential or opened the listener", role)
		}
	}

	run := func(setup string, requests func(string)) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := serve(ctx, "api", setup)
		log, err := os.CreateTemp(dir, "server-log-*")
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close() //nolint:errcheck
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			cmd.Process.Signal(os.Interrupt) //nolint:errcheck
			if err := cmd.Wait(); err != nil {
				t.Errorf("serve: %v", err)
			}
			data, err := os.ReadFile(log.Name())
			if err != nil {
				t.Fatal(err)
			}
			checkOutput("serve", data)
		}()
		var base string
		testutil.Eventually(t, 10*time.Second, "API listener", func() bool {
			data, err := os.ReadFile(log.Name())
			if err != nil {
				t.Fatal(err)
			}
			for line := range bytes.SplitSeq(data, []byte("\n")) {
				var entry struct{ Msg, Addr string }
				if json.Unmarshal(line, &entry) == nil && entry.Msg == "http server listening" {
					base = "http://" + entry.Addr
					return true
				}
			}
			return false
		})
		requests(base)
	}
	request := func(base, path, body string, want int) []byte {
		t.Helper()
		client := http.Client{Timeout: 3 * time.Second}
		var resp *http.Response
		var err error
		if body == "" {
			resp, err = client.Get(base + path)
		} else {
			resp, err = client.Post(base+path, "application/json", strings.NewReader(body))
		}
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		checkOutput(path, data)
		checkOutput(path, []byte(fmt.Sprint(resp.Header)))
		if resp.StatusCode != want {
			t.Fatalf("%s: got %d, want %d", path, resp.StatusCode, want)
		}
		return data
	}
	const setupPath = "/api/v1/auth/setup"
	body := fmt.Sprintf(`{"email":"owner@example.com","name":"Owner","password":%q,"setup_token":%q}`, password, token)
	run(token, func(base string) {
		for _, path := range []string{"/healthz", "/readyz", "/metrics", "/api/v1/instance"} {
			request(base, path, "", 200)
		}
		request(base, setupPath, body[:len(body)-1], 400)
		request(base, setupPath, strings.Replace(body, token, "", 1), 403)
		request(base, setupPath, strings.Replace(body, token, "wrong-token", 1), 403)
		var account struct {
			User struct {
				IsInstanceAdmin bool `json:"is_instance_admin"`
			} `json:"user"`
		}
		if json.Unmarshal(request(base, setupPath, body, 200), &account) != nil || !account.User.IsInstanceAdmin {
			t.Fatal("configured setup token must create the instance administrator")
		}
		request(base, setupPath, body, 409)
	})
	run("", func(base string) {
		var instance struct {
			SetupRequired *bool `json:"setup_required"`
		}
		if json.Unmarshal(request(base, "/api/v1/instance", "", 200), &instance) != nil || instance.SetupRequired == nil || *instance.SetupRequired {
			t.Fatal("restarted installation must retain the first account")
		}
		request(base, setupPath, body, 403)
	})
}
