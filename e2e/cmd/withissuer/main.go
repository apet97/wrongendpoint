package main

import (
	"context"
	"errors"
	"fmt"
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
	addr, err := fixture.AvailablePort(port)
	if err != nil {
		return err
	}
	base := "http://localhost:" + port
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
	cmd := exec.CommandContext(ctx, "./bin/wrongendpoint-server", "serve")
	cmd.Env = append(os.Environ(), "WE_DATABASE_URL="+raw, "WE_OIDC_ISSUER="+issuer.URL, "WE_OIDC_CLIENT_ID=fixture-client", "WE_OIDC_CLIENT_SECRET=fixture-secret")
	return cmd.Run()
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
