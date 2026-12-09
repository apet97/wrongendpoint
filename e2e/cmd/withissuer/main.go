package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
	"github.com/apet97/wrongendpoint/internal/testutil/oidcfixture"
)

func run() error {
	if err := fixture.OutputOwner(os.Getenv("WE_FIXTURE_OUTPUT_DIR")); err != nil {
		return err
	}
	port := os.Getenv("WE_E2E_PORT")
	listener, addr, err := fixture.ListenerFile(port)
	if err != nil {
		return err
	}
	defer listener.Close()
	base := "http://127.0.0.1:" + port
	if base != os.Getenv("WE_BASE_URL") || addr != os.Getenv("WE_LISTEN_ADDR") {
		return errors.New("browser fixture listener mismatch")
	}
	issuer, err := oidcfixture.Start()
	if err != nil {
		return err
	}
	defer issuer.Close()
	issuer.SetRedirect(base + "/oidc/callback")
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	raw, cleanup, err := fixture.Schema(ctx, os.Getenv("WE_TEST_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := cleanup(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "fixture schema cleanup failed")
		}
	}()
	cmd := exec.CommandContext(ctx, "./bin/wrongendpoint-server", "serve", "-listen-fd=3")
	cmd.ExtraFiles = []*os.File{listener}
	cmd.Env = append(os.Environ(), "WE_DATABASE_URL="+raw, "WE_OIDC_ISSUER="+issuer.URL, "WE_OIDC_CLIENT_ID=fixture-client", "WE_OIDC_CLIENT_SECRET=fixture-secret")
	allowedPorts := []string{port}
	sinkPort := os.Getenv("WE_FIXTURE_SINK_PORT")
	if sinkPort == "" && os.Getenv("WE_E2E_PUBLISHING") == "1" {
		return errors.New("publishing requires the allocated browser receiver")
	}
	if sinkPort != "" {
		closeReceiver, err := startBrowserReceiver(sinkPort, port)
		if err != nil {
			return err
		}
		defer closeReceiver()
		allowedPorts = append(allowedPorts, sinkPort)
	}
	var connectors *connectorFixture
	if path := os.Getenv("WE_E2E_CONNECTOR_DESCRIPTOR"); path != "" {
		connectors, err = startConnectorFixture(path)
		if err != nil {
			return err
		}
		defer connectors.close()
		cmd.Env = append(cmd.Env, connectors.env(allowedPorts...)...)
	} else if len(allowedPorts) > 1 {
		cmd.Env = append(cmd.Env, "WE_OUTBOUND_ALLOW_PORTS="+strings.Join(allowedPorts, ","))
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// Only this process or its child can serve on the retained socket.
	// Playwright waits for this line before giving any page its credentials.
	client := &http.Client{Timeout: 250 * time.Millisecond}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-tick.C:
			resp, err := client.Get(base + "/readyz")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					if connectors != nil {
						if err := connectors.publish(ctx, raw); err != nil {
							_ = cmd.Process.Kill()
							<-done
							return errors.New("connector browser fixture failed")
						}
					}
					fmt.Println("Fixture API ready")
					return <-done
				}
			}
		}
	}
}

// The browser canary uses a separate loopback receiver on its allocated
// fixture port. It neither stores request bodies nor forwards traffic.
func startBrowserReceiver(port, appPort string) (func(), error) {
	if port == appPort {
		return nil, errors.New("browser receiver needs a distinct fixture port")
	}
	fd, _, err := fixture.ListenerFile(port)
	if err != nil {
		return nil, err
	}
	ln, err := net.FileListener(fd)
	_ = fd.Close()
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	challenges := make(map[string]string)
	var arrivals []int64
	server := &http.Server{ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/performance/test" && r.Method == http.MethodGet {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(arrivals)
				return
			}
			performance := r.URL.Path == "/performance/test"
			if (!performance && !strings.HasPrefix(r.URL.Path, "/subscriber/")) || r.Method != http.MethodPost {
				w.WriteHeader(404)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			code := r.Header.Get("X-Fixture-Challenge")
			switch {
			case code != "" && len(code) <= 256 && len(challenges) < 10:
				challenges[r.URL.Path] = code
			case r.Header.Get("X-Wrongendpoint-Verification-Request") == "1":
				w.Header().Set("X-Wrongendpoint-Verification", challenges[r.URL.Path])
			case performance:
				if r.Header.Get("X-Wrongendpoint-Transmission-Id") == "" || len(arrivals) >= 150 {
					w.WriteHeader(400)
					return
				}
				arrivals = append(arrivals, time.Now().UnixMilli())
			case r.Header.Get("webhook-id") == "" || r.Header.Get("webhook-signature") == "":
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(204)
		})}
	go server.Serve(ln) //nolint:errcheck
	return func() { _ = server.Close() }, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
