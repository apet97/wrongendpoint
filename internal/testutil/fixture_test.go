package testutil

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"go.yaml.in/yaml/v3"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

func TestFixtureRejectsSharedAndRedirectedURLs(t *testing.T) {
	t.Setenv("WE_FIXTURE_DATABASE", "we_fixture_test")
	const base = "postgres://user@127.0.0.1:5432/"
	for _, tail := range []string{"wrongendpoint?sslmode=disable", "postgres?sslmode=disable", "we_bench?sslmode=disable", "production?sslmode=disable", "we_fixture_other?sslmode=disable", "we_fixture_test?sslmode=disable&host=example.org", "we_fixture_test?sslmode=disable&dbname=postgres"} {
		if _, err := fixture.URL(base + tail); err == nil {
			t.Errorf("accepted unexpected database or options: %s", tail)
		}
	}
	t.Setenv("PGHOSTADDR", "192.0.2.1")
	if _, err := fixture.URL(base + "we_fixture_test?sslmode=disable"); err == nil {
		t.Fatal("accepted ambient peer override")
	}
}

func TestIsolatedFixtureSchemas(t *testing.T) {
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires allocated PostgreSQL")
	}
	ctx := t.Context()
	for _, owner := range []string{"", "another-owner"} {
		t.Run("wrong-owner-"+owner, func(t *testing.T) {
			t.Setenv("WE_FIXTURE_OWNER", owner)
			if _, _, err := fixture.Schema(ctx, raw); err == nil {
				t.Fatal("unowned database accepted")
			}
		})
	}
	var paths, urls []string
	for i := 0; i < 2; i++ {
		u := NewDatabase(t)
		urls = append(urls, u)
		c, err := pgx.Connect(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(context.Background())
		var path string
		if err := c.QueryRow(ctx, "SELECT current_schema()").Scan(&path); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
		if _, err = c.Exec(ctx, "CREATE TABLE fixture_probe(n int)"); err != nil {
			t.Fatal(err)
		}
		if _, err = c.Exec(ctx, "INSERT INTO fixture_probe VALUES($1)", i); err != nil {
			t.Fatal(err)
		}
	}
	if paths[0] == paths[1] {
		t.Fatal("schema collision")
	}
	first := Start(t, Options{DBURL: urls[0], Quiet: true})
	second := Start(t, Options{DBURL: urls[1], Quiet: true})
	first.Setup()
	if first.BaseURL == second.BaseURL || first.NewClient().Get("/instance").Want(200).Map()["setup_required"] != false ||
		second.NewClient().Get("/instance").Want(200).Map()["setup_required"] != true {
		t.Fatal("fixture listeners or application state collided")
	}
	second.Setup()
}

func TestFixtureEmptyBootstrapLeavesNoArtifacts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX initializer")
	}
	dir := t.TempDir()
	scripts := filepath.Join(dir, "scripts")
	if err := os.Mkdir(scripts, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../scripts/init-env.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(scripts, "init-env.sh")
	if err = os.WriteFile(script, b, 0700); err != nil {
		t.Fatal(err)
	}
	const canary = "private-fixture-credential"
	// Simulate a successful generator that returned an empty setup token.
	if err = os.WriteFile(filepath.Join(scripts, "openssl"), []byte("#!/bin/sh\n[ \"$3\" = 16 ] || echo "+canary+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(script)
	cmd.Env = append(os.Environ(), "PATH="+scripts+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Credential generation failed") || bytes.Contains(out, []byte(canary)) {
		t.Fatal("unexpected bootstrap failure output")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatal("bootstrap left a configuration or temporary log")
	}
}

func TestFixtureCleanupRejectsChangedSchemaOwner(t *testing.T) {
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires allocated PostgreSQL")
	}
	ctx := t.Context()
	uri, cleanup, err := fixture.Schema(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var schema, marker string
	if err := c.QueryRow(ctx, "SELECT nspname,obj_description(oid,'pg_namespace') FROM pg_namespace WHERE nspname=current_schema()").Scan(&schema, &marker); err != nil {
		t.Fatal(err)
	}
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := c.Exec(ctx, "COMMENT ON SCHEMA "+quoted+" IS 'different-run'"); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(ctx); err == nil {
		t.Fatal("deleted a schema after ownership changed")
	}
	if err := fixture.CheckApplicationURL(ctx, uri); err == nil {
		t.Fatal("started using a different owner's schema")
	}
	if _, err := c.Exec(ctx, "COMMENT ON SCHEMA "+quoted+" IS '"+marker+"'"); err != nil {
		t.Fatal("schema was lost")
	}
	if err := cleanup(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFixtureClaimWithoutPsqlDoesNotInvokeDocker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX tools")
	}
	if os.Getenv("WE_TEST_DATABASE_URL") == "" {
		t.Skip("requires allocated PostgreSQL")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(goBin, filepath.Join(dir, "go")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n: > \"$DOCKER_CALLED\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(python, "../../bench/claim-work.py")
	sentinel := filepath.Join(dir, "called")
	command.Env = append(os.Environ(), "PATH="+dir, "DOCKER_CALLED="+sentinel, "PYTHONDONTWRITEBYTECODE=1")
	out, err := command.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("FileNotFoundError")) || !bytes.Contains(out, []byte("'psql'")) {
		t.Fatal("missing psql did not fail closed")
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatal("tried a Docker fallback")
	}
}

func TestFixtureUploadSelection(t *testing.T) {
	// Check the paths actually consumed by each workflow, independently of the
	// reporter and sanitizer that produce the selected file.
	for _, file := range []string{"ci", "scale"} {
		b, err := os.ReadFile("../../.github/workflows/" + file + ".yml")
		if err != nil {
			t.Fatal(err)
		}
		var workflow struct {
			Jobs map[string]struct {
				Steps []struct {
					Uses string
					With map[string]string
				}
			}
		}
		if err := yaml.Unmarshal(b, &workflow); err != nil {
			t.Fatal(err)
		}
		var uploads int
		for _, job := range workflow.Jobs {
			for _, step := range job.Steps {
				if strings.HasPrefix(step.Uses, "actions/upload-artifact@") {
					uploads++
					if step.With["path"] != "${{ env.WE_FIXTURE_OUTPUT_DIR }}/summary.json" {
						t.Fatal("workflow selected unsanitized output")
					}
				}
			}
		}
		if uploads != 2 {
			t.Fatal("unexpected fixture upload inventory")
		}
	}
}

func TestFixtureOutputRejectsForeignOwnerAndLateSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink")
	}
	dir := t.TempDir()
	t.Setenv("WE_FIXTURE_OUTPUT_DIR", dir)
	t.Setenv("WE_FIXTURE_OWNER", "a")
	marker := filepath.Join(dir, ".we-fixture-owner")
	if err := os.WriteFile(marker, []byte("b\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.Output(dir); err == nil {
		t.Fatal("foreign owner accepted")
	}
	if err := os.WriteFile(marker, []byte("a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.Output(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(marker, filepath.Join(dir, "report.json")); err != nil {
		t.Fatal(err)
	}
	if err := fixture.WriteReport(dir, "report.json", []byte("contaminated")); err == nil {
		t.Fatal("followed stale output symlink")
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "a\n" {
		t.Fatal("overwrote fixture marker")
	}
}

func TestFixtureURIHasOneEffectivePeer(t *testing.T) {
	t.Setenv("WE_FIXTURE_DATABASE", "we_fixture_test")
	// These inputs are checked offline, before a driver can dial either peer.
	for _, authority := range []string{
		"name:p@ss@127.0.0.1:5432",
		"name@127.0.0.2:5432,127.0.0.1:5432",
		"name@127.0.0.1:5432,127.0.0.1:5433",
	} {
		if _, err := fixture.URL("postgres://" + authority + "/we_fixture_test?sslmode=disable"); err == nil {
			t.Fatal("accepted an ambiguous authority or alternate peer")
		}
	}
	uri, err := fixture.URL("postgres://a%40b:p%40ss%2Fword%3A%25@127.0.0.1:5432/we_fixture_test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(uri.String())
	if err != nil || cfg.Host != "127.0.0.1" || cfg.Port != 5432 || cfg.Database != "we_fixture_test" || len(cfg.Fallbacks) != 0 || cfg.User != "a@b" || cfg.Password != "p@ss/word:%" {
		t.Fatal("canonical connection changed the peer or escaped credentials")
	}
}
