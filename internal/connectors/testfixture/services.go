// Package testfixture provides isolated, loopback-only connector fixtures.
package testfixture

import (
	"context"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type Container struct {
	t    testing.TB
	ID   string
	Addr string
}

// Start owns exactly one disposable container and publishes a single
// loopback port allocated by Docker. Integration tests call it sequentially.
func Start(t testing.TB, port string, options []string, image string, args ...string) Container {
	t.Helper()
	if testing.Short() {
		t.Skip("connector service fixture requires Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	run := []string{"run", "--detach", "--rm", "--label", "wrongendpoint.connector.fixture=true", "--publish", "127.0.0.1::" + port}
	run = append(run, options...)
	run = append(run, image)
	run = append(run, args...)
	out, err := exec.CommandContext(ctx, "docker", run...).Output()
	if err != nil {
		t.Fatalf("start %s fixture: %v", image, err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "docker", "rm", "-f", id).Run(); err != nil {
			t.Error("failed to remove connector fixture container")
		}
	})
	out, err = exec.CommandContext(ctx, "docker", "port", id, port+"/tcp").Output()
	if err != nil {
		t.Fatalf("locate fixture port: %v", err)
	}
	addr := strings.TrimSpace(string(out))
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatal("connector fixture did not bind to loopback")
	}
	return Container{t: t, ID: id, Addr: addr}
}

func (c Container) Exec(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(c.t.Context(), 30*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "docker", append([]string{"exec", c.ID}, args...)...).CombinedOutput()
}

func Listen(t testing.TB) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func Wait(t testing.TB, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for !ready() {
		if time.Now().After(deadline) || t.Context().Err() != nil {
			t.Fatal("connector receiver did not become ready")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Proxy is a local wire relay. The response function observes complete frames
// and can close the client stream after an independently accepted effect.
func Proxy(t testing.TB, ln net.Listener, backend string, respond func(io.Writer, io.Reader)) *atomic.Int32 {
	t.Helper()
	var dials atomic.Int32
	go func() {
		for {
			front, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			go func() {
				defer front.Close()
				back, err := net.DialTimeout("tcp", backend, 2*time.Second)
				if err != nil {
					return
				}
				defer back.Close()
				deadline := time.Now().Add(15 * time.Second)
				_ = back.SetDeadline(deadline)
				_ = front.SetDeadline(deadline)
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = io.Copy(back, front)
					_ = back.(*net.TCPConn).CloseWrite()
				}()
				respond(front, back)
				_ = front.Close()
				_ = back.Close()
				<-done
			}()
		}
	}()
	return &dials
}

func Copy(w io.Writer, r io.Reader) { _, _ = io.Copy(w, r) }

func Run(t testing.TB, name string, args ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return out, fmt.Errorf("%s fixture command: %w", name, err)
	}
	return out, nil
}
