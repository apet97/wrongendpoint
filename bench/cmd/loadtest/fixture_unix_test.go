//go:build unix

package main

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFixtureRefusesUnownedOutput(t *testing.T) {
	if os.Getenv("WE_LOAD_CHECK_GUARD") == "1" {
		flag.CommandLine = flag.NewFlagSet("loadtest", flag.ExitOnError)
		os.Args = []string{"loadtest"}
		main()
		return
	}
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "latest.json")
	if err := os.WriteFile(sentinel, []byte("previous run"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLoadFixtureRefusesUnownedOutput$")
	cmd.Env = append(os.Environ(), "WE_LOAD_CHECK_GUARD=1", "WE_FIXTURE_OWNER=one", "WE_FIXTURE_OUTPUT_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "owner marker") {
		t.Fatalf("unexpected rejection: %v %s", err, out)
	}
	b, err := os.ReadFile(sentinel)
	if err != nil || string(b) != "previous run" {
		t.Fatal("unowned report changed")
	}
}
