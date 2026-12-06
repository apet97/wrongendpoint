//go:build unix

package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

func TestContainerGuardRefusesNonlocalDatabaseBeforePortLookup(t *testing.T) {
	err := fixture.Container(strings.Repeat("a", 64), "postgres://user@database.invalid:55440/we_fixture_test?sslmode=disable")
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("unexpected guard: %v", err)
	}
}

func TestContainerGuardIdentityLabelAndPort(t *testing.T) {
	id := strings.Repeat("a", 64)
	dir := t.TempDir()
	t.Setenv("WE_FIXTURE_OWNER", "one")
	t.Setenv("WE_FIXTURE_DATABASE", "we_fixture_test")
	t.Setenv("WE_FIXTURE_CONTAINER_ID", id)
	t.Setenv("PATH", dir)
	t.Setenv("DOCKER_HOST", "")
	const raw = "postgres://user@127.0.0.1:55440/we_fixture_test?sslmode=disable"
	// The double implements inspect only. A signal or a start would fail.
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nif [ \"$1\" = context ]; then echo unix:///fixture.sock; exit; fi\n[ \"$1\" = inspect ] || exit 77\nprintf '%s' \"$INSPECT\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		actual, label, host, port string
		ok                        bool
	}{
		{id, "one", "127.0.0.1", "55440", true}, {strings.Repeat("b", 64), "one", "127.0.0.1", "55440", false},
		{id, "", "127.0.0.1", "55440", false}, {id, "two", "127.0.0.1", "55440", false},
		{id, "one", "127.0.0.1", "55441", false}, {id, "one", "0.0.0.0", "55440", false},
	} {
		t.Setenv("INSPECT", fmt.Sprintf(`[%q,%q,[{"HostIP":%q,"HostPort":%q}]]`, tc.actual, tc.label, tc.host, tc.port))
		if err := fixture.Container(id, raw); (err == nil) != tc.ok {
			t.Errorf("container guard decision %v, expected %t", err, tc.ok)
		}
	}
}

func TestChaosContainerGuardBeforeConnecting(t *testing.T) {
	if os.Getenv("WE_CHAOS_CHECK_GUARD") == "1" {
		flag.CommandLine = flag.NewFlagSet("chaos", flag.ExitOnError)
		os.Args = []string{"chaos", "-pg-container=forbidden-test-name", "-db=postgres://user@127.0.0.1:1/we_fixture_test?sslmode=disable"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestChaosContainerGuardBeforeConnecting$")
	cmd.Env = append(os.Environ(), "WE_CHAOS_CHECK_GUARD=1", "WE_FIXTURE_OWNER=one", "WE_FIXTURE_DATABASE=we_fixture_test")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "full allocated container ID required") {
		t.Fatalf("unexpected guard: %v %s", err, out)
	}
}
