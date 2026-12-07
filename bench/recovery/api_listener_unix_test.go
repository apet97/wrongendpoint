//go:build unix

package recovery

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAdmissionComparisonLegacyAPIPeer(t *testing.T) {
	if os.Getenv("WE_TEST_LEGACY_PEER") == "1" {
		ln, err := net.Listen("tcp4", os.Getenv("WE_LISTEN_ADDR"))
		if err != nil {
			t.Fatal(err)
		}
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "selected worker fixture") }))
		return
	}
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("legacy reference test requires lsof")
	}
	t.Setenv("WE_BENCH_API_TRANSPORT", "peer-checked")
	bin := filepath.Join(t.TempDir(), "legacy-server")
	err := os.WriteFile(bin, []byte("#!/bin/sh\nif [ \"$2\" = -h ]; then echo 'WE_DATABASE_URL is required' >&2; exit 1; fi\nexec \"$TEST_BINARY\" -test.run='^TestAdmissionComparisonLegacyAPIPeer$'\n"), 0700)
	if err != nil {
		t.Fatal(err)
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
	a, err := NewAPIListener(bin, file, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	cmd := exec.CommandContext(t.Context(), bin, "serve")
	cmd.Env = []string{"WE_TEST_LEGACY_PEER=1", "TEST_BINARY=" + os.Args[0]}
	a.Configure(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	a.Started(cmd.Process)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	response, err := client.Get("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(body) != "selected worker fixture" {
		t.Fatal("missing selected process response")
	}

	// Even if a discovered address becomes stale, the wrong listener must
	// receive zero application bytes. Keep the selected child alive so a PID
	// liveness check alone would incorrectly accept this substitution.
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	a.mu.Lock()
	a.target = other.Addr().String()
	a.mu.Unlock()
	read := make(chan int, 1)
	go func() {
		c, err := other.Accept()
		if err != nil {
			read <- -1
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 1)
		n, _ := c.Read(buf)
		read <- n
	}()
	response, err = client.Post("http://"+addr, "text/plain", strings.NewReader("fixture credential"))
	if err == nil {
		response.Body.Close()
		t.Fatal("accepted unverified peer")
	}
	select {
	case n := <-read:
		if n != 0 {
			t.Fatalf("unverified peer read %d application bytes", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing receiver observation")
	}
	if competing, err := net.Listen("tcp4", addr); err == nil {
		competing.Close()
		t.Fatal("lost allocated front listener")
	}
}
