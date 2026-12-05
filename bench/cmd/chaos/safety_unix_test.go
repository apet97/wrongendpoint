//go:build unix

package main

import (
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestOrdinaryChaosRequiresLocalDatabaseBeforePortLookup(t *testing.T) {
	err := checkContainerServes("wrongendpoint-dev-pg", "postgres://database.invalid:55440/test")
	if err == nil || !strings.Contains(err.Error(), "loopback database host") {
		t.Fatalf("expected a local database guard, got %v", err)
	}
}

func TestChaosRejectsOtherContainerBeforeConnecting(t *testing.T) {
	if os.Getenv("WE_CHAOS_CHECK_GUARD") == "1" {
		flag.CommandLine = flag.NewFlagSet("chaos", flag.ExitOnError)
		os.Args = []string{"chaos", "-pg-container=forbidden-test-name", "-out=" + t.TempDir(), "-db=postgres://127.0.0.1:1/test?connect_timeout=1"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestChaosRejectsOtherContainerBeforeConnecting$")
	cmd.Env = append(os.Environ(), "WE_CHAOS_CHECK_GUARD=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "ordinary chaos can kill only wrongendpoint-dev-pg") {
		t.Fatalf("unexpected guard: %v %s", err, out)
	}
}
