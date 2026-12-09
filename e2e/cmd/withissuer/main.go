package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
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
	var connectors *connectorFixture
	if path := os.Getenv("WE_E2E_CONNECTOR_DESCRIPTOR"); path != "" {
		connectors, err = startConnectorFixture(path)
		if err != nil {
			return err
		}
		defer connectors.close()
		cmd.Env = append(cmd.Env, connectors.env(port)...)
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
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
