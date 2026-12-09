package app_test

import (
	"bytes"
	"context"
	"encoding/base64"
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

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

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
	if testing.Short() {
		t.Skip("builds and runs the server against PostgreSQL")
	}
	// A runner may supply its own empty, exclusively allocated fixture.
	dbURL := os.Getenv("WE_TEST_BOOTSTRAP_DATABASE_URL")
	if dbURL == "" {
		dbURL = testutil.NewDatabase(t)
	} else {
		uri, err := fixture.URL(dbURL)
		if err != nil {
			t.Fatal(err)
		}
		dbURL = uri.String()
		c, err := fixture.Open(t.Context(), dbURL, true)
		if err != nil {
			t.Fatal(err)
		}
		c.Close(t.Context())
	}
	conn, err := pgx.Connect(t.Context(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background()) //nolint:errcheck
	var empty bool
	if err := conn.QueryRow(t.Context(), `SELECT to_regclass('users') IS NULL AND to_regclass('schema_migrations') IS NULL`).Scan(&empty); err != nil || !empty {
		t.Fatalf("bootstrap requires an empty test fixture: %v", err)
	}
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
	// Identify the actual child pool even when another fixture waits on the global setup lock.
	childName := "bootstrap-" + ids.Token(8)
	childURL, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal("invalid fixture URL")
	}
	q := childURL.Query()
	q.Set("application_name", childName)
	childURL.RawQuery = q.Encode()
	const authority = "bootstrap.example.invalid"
	continuityDir := t.TempDir()
	serve := func(ctx context.Context, role, setup string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, bin, "serve")
		cmd.Env = []string{"WE_DATABASE_URL=" + childURL.String(), "WE_SECRET_KEY=" + values["WE_SECRET_KEY"],
			"WE_CONTINUITY_DIRECTORY=" + continuityDir,
			"WE_BASE_URL=http://" + authority, "WE_REGISTRATION=open", "WE_LISTEN_ADDR=127.0.0.1:0", "WE_ROLE=" + role, "WE_SETUP_TOKEN=" + setup, "WE_LOG_LEVEL=debug"}
		return cmd
	}
	assertInitRequired := func(role string) {
		t.Helper()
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

	assertInitRequired("all")
	assertInitRequired("api")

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
	client := http.Client{Timeout: 15 * time.Second}
	type result struct {
		resp *http.Response
		err  error
	}
	send := func(base, path, body string) result {
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		if err != nil {
			return result{err: err}
		}
		req.Host = authority
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		return result{resp, err}
	}
	check := func(path string, r result, want int) []byte {
		t.Helper()
		if r.err != nil {
			t.Fatal(r.err)
		}
		resp := r.resp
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
	request := func(base, path, body string, want int) []byte {
		t.Helper()
		return check(path, send(base, path, body), want)
	}
	const registerPath = "/api/v1/auth/register"
	const setupPath = "/api/v1/auth/setup"
	body := fmt.Sprintf(`{"email":"owner@example.com","name":"Owner","password":%q,"setup_token":%q}`, password, token)
	assertAdmin := func(data []byte) {
		t.Helper()
		var account struct {
			User struct {
				IsInstanceAdmin bool `json:"is_instance_admin"`
			} `json:"user"`
		}
		if json.Unmarshal(data, &account) != nil || !account.User.IsInstanceAdmin {
			t.Fatal("configured setup token must create the instance administrator")
		}
	}
	run(token, func(base string) {
		for _, path := range []string{"/healthz", "/readyz", "/metrics", "/api/v1/instance"} {
			request(base, path, "", 200)
		}
		register := fmt.Sprintf(`{"email":"member@example.com","name":"Member","password":%q}`, password)
		request(base, registerPath, register, 403)
		request(base, setupPath, body[:len(body)-1], 400)
		request(base, setupPath, strings.Replace(body, token, "", 1), 403)
		request(base, setupPath, strings.Replace(body, token, "wrong-token", 1), 403)
		// Queue both real requests at the transaction boundary, with setup first.
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background()) //nolint:errcheck
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(871263541)`); err != nil {
			t.Fatal(err)
		}
		queued := func(path, payload, lockMode string) <-chan result {
			t.Helper()
			done := make(chan result, 1)
			go func() { done <- send(base, path, payload) }()
			testutil.Eventually(t, 5*time.Second, path+" to reach setup lock", func() bool {
				var waiting bool
				// Statistics are cached within the observer's transaction.
				if _, err := tx.Exec(t.Context(), "select pg_stat_clear_snapshot()"); err != nil {
					t.Fatal(err)
				}
				err := tx.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks JOIN pg_stat_activity USING (pid)
					WHERE database = (SELECT oid FROM pg_database WHERE datname = current_database())
					  AND locktype = 'advisory' AND classid = 0 AND objid = 871263541
					  AND mode = $1 AND NOT granted AND application_name=$2 AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`, lockMode, childName).Scan(&waiting)
				if err != nil {
					t.Fatal(err)
				}
				return waiting
			})
			return done
		}
		setupDone := queued(setupPath, body, "ExclusiveLock")
		registerDone := queued(registerPath, register, "ShareLock")
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertAdmin(check(setupPath, <-setupDone, 200))
		check(registerPath, <-registerDone, 200)
		var admins, members int
		if err := conn.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE is_instance_admin),
			count(*) FILTER (WHERE NOT is_instance_admin) FROM users`).Scan(&admins, &members); err != nil || admins != 1 || members != 1 {
			t.Fatalf("expected one administrator and one ordinary user, got %d and %d (%v)", admins, members, err)
		}
		request(base, setupPath, body, 409)
	})
	// Emulate an installation that acquired ordinary accounts through its
	// runtime, without simulating a raw restore of security state.
	continuity := new(db.ContinuityLatch)
	servingKey, err := base64.StdEncoding.DecodeString(values["WE_SECRET_KEY"])
	if err != nil {
		t.Fatal("invalid fixture serving key")
	}
	runtime, err := db.ConnectRuntime(t.Context(), dbURL, 1, nil, continuity, servingKey)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	if err := continuity.Establish(t.Context(), runtime, continuityDir); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Exec(t.Context(), `UPDATE users SET is_instance_admin=false WHERE email='owner@example.com'`); err != nil {
		t.Fatal(err)
	}
	assertInitRequired("api")
	run(token, func(base string) {
		var instance struct {
			SetupRequired bool `json:"setup_required"`
		}
		if json.Unmarshal(request(base, "/api/v1/instance", "", 200), &instance) != nil || !instance.SetupRequired {
			t.Fatal("ordinary accounts must not complete operator setup")
		}
		recovery := strings.Replace(body, "owner@example.com", "admin@example.com", 1)
		assertAdmin(request(base, setupPath, recovery, 200))
		request(base, setupPath, recovery, 409)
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
