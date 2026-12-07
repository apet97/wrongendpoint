//go:build unix

package main

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

func TestContainerGuardRefusesNonlocalDatabaseBeforePortLookup(t *testing.T) {
	err := fixture.Container(t.Context(), strings.Repeat("a", 64), "postgres://user@database.invalid:55440/we_fixture_test?sslmode=disable")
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
		if err := fixture.Container(t.Context(), id, raw); (err == nil) != tc.ok {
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

func TestFixtureRestartRetainsAPIListener(t *testing.T) {
	if os.Getenv("WE_TEST_API_LISTENER_CHILD") == "1" {
		file := os.NewFile(3, "test listener")
		ln, err := net.FileListener(file)
		if err != nil {
			t.Fatal("missing inherited listener")
		}
		file.Close()
		defer ln.Close()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, os.Getpid())
		})
		_ = http.Serve(ln, handler)
		return
	}
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	file, err := ln.File()
	ln.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	// Run the test HTTP child through the same supervisor as the real API.
	script := filepath.Join(t.TempDir(), "api")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec \"$WE_TEST_BINARY\" -test.run='^TestFixtureRestartRetainsAPIListener$'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p := &proc{bin: script, listener: file, env: append(os.Environ(), "WE_TEST_BINARY="+os.Args[0], "WE_TEST_API_LISTENER_CHILD=1")}
	done := make(chan struct{})
	go func() { defer close(done); p.run() }()
	defer func() { p.stop(); <-done }()
	client := &http.Client{Timeout: 250 * time.Millisecond}
	waitForChild := func(previous string) string {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			resp, err := client.Get("http://" + addr + "/readyz")
			if err == nil {
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err == nil && len(body) > 0 && string(body) != previous {
					return string(body)
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("supervised child failed to serve on the inherited port")
		return ""
	}
	first := waitForChild("")
	p.signal(syscall.SIGKILL)
	if competitor, err := net.Listen("tcp4", addr); err == nil {
		competitor.Close()
		t.Fatal("competing listener acquired API port during restart")
	}
	waitForChild(first)
}
