package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/apet97/wrongendpoint/internal/testutil/oidcfixture"
)

func run() error {
	base := os.Getenv("WE_BASE_URL")
	if !strings.HasPrefix(base, "http://localhost:") && !strings.HasPrefix(base, "http://127.0.0.1:") {
		return errors.New("the browser fixture requires a loopback base URL")
	}
	issuer, err := oidcfixture.Start()
	if err != nil {
		return err
	}
	defer issuer.Close()
	issuer.SetRedirect(base + "/oidc/callback")
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cmd := exec.CommandContext(ctx, "./bin/wrongendpoint-server", "serve")
	cmd.Env = append(os.Environ(), "WE_OIDC_ISSUER="+issuer.URL, "WE_OIDC_CLIENT_ID=fixture-client", "WE_OIDC_CLIENT_SECRET=fixture-secret")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
