// Package app wires the components of the server process together.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/db"
	"github.com/wrongendpoint/wrongendpoint/internal/delivery"
	"github.com/wrongendpoint/wrongendpoint/internal/httpapi"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/internal/ingest"
	"github.com/wrongendpoint/wrongendpoint/internal/lifecycle"
	"github.com/wrongendpoint/wrongendpoint/internal/live"
	"github.com/wrongendpoint/wrongendpoint/internal/mock"
	"github.com/wrongendpoint/wrongendpoint/internal/outbound"
	"github.com/wrongendpoint/wrongendpoint/internal/secrets"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
	"github.com/wrongendpoint/wrongendpoint/internal/web"
)

// NewLogger builds the structured logger. Logs never contain payloads, headers or secrets.
func NewLogger(cfg *config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}

// OutboundPolicy converts configuration into the outbound network policy.
func OutboundPolicy(cfg *config.Config) outbound.Policy {
	return outbound.Policy{Mode: cfg.Outbound.Mode, AllowCIDRs: cfg.Outbound.AllowCIDRs, DenyCIDRs: cfg.Outbound.DenyCIDRs,
		AllowPorts: cfg.Outbound.AllowPorts, RequireHTTPS: cfg.Outbound.RequireHTTPS, AllowHosts: cfg.Outbound.AllowHosts,
		AllowURLPrefixes: cfg.Outbound.AllowURLPrefixes}
}

// App is a running server process.
type App struct {
	Config   *config.Config
	Log      *slog.Logger
	Pool     *pgxpool.Pool
	Store    *store.Store
	Server   *httpapi.Server
	Engine   *delivery.Engine
	Notifier *live.Notifier
	Ingest   *ingest.Service
	Janitor  *lifecycle.Janitor
	Outbound *outbound.Client
	Listener net.Listener // optional pre-bound listener (tests)
}

// Options adjust how the app is built.
type Options struct {
	SkipMigrate bool
	Engine      delivery.Config // overrides for tests
}

// New connects to the database, applies migrations and builds the components selected by
// the configured role.
func New(ctx context.Context, cfg *config.Config, log *slog.Logger, opts Options) (*App, error) {
	pool, err := db.Connect(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		return nil, err
	}
	a := &App{Config: cfg, Log: log, Pool: pool}
	if !opts.SkipMigrate {
		applied, err := db.Migrate(ctx, pool)
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
		for _, name := range applied {
			log.Info("applied migration", "migration", name)
		}
	}
	box, err := secrets.New(cfg.SecretKey)
	if err != nil {
		pool.Close()
		return nil, err
	}
	a.Store = store.New(pool, box)
	a.Outbound = outbound.NewClient(OutboundPolicy(cfg), "WrongEndpoint/"+config.Version+" (+"+cfg.BaseURL.String()+")")

	hub := live.NewHub()
	a.Notifier = live.NewNotifier(pool, a.Store, hub, log)

	if cfg.Role == "all" || cfg.Role == "api" {
		a.Ingest = ingest.New(cfg, a.Store, a.Notifier, log)
		mocks := mock.New(cfg, a.Store, a.Notifier, a.Ingest.Usage, log)
		a.Notifier.OnConfig = func(key string) {
			a.Ingest.Invalidate(key)
			mocks.Invalidate(key)
		}
		if n, err := a.Store.CountUsers(ctx); err == nil && n == 0 && cfg.SetupToken == "" {
			cfg.SetupToken = ids.Token(20)
			log.Warn("no account exists yet; open the web application and create the first account with this setup token",
				"setup_token", cfg.SetupToken, "url", cfg.BaseURL.String()+"/setup")
		}
		a.Server = httpapi.New(httpapi.Deps{Config: cfg, Store: a.Store, Hub: hub, Notifier: a.Notifier, Ingest: a.Ingest,
			Mocks: mocks, Outbound: a.Outbound, Log: log, Static: web.FS()})
	}
	if cfg.Role == "all" || cfg.Role == "worker" {
		ec := opts.Engine
		if ec.WorkerID == "" {
			host, _ := os.Hostname()
			ec.WorkerID = host + "-" + ids.Token(4)
		}
		if ec.Concurrency == 0 {
			ec.Concurrency = cfg.WorkerConcurrency
		}
		if ec.ShutdownGrace == 0 {
			ec.ShutdownGrace = cfg.ShutdownGrace
		}
		if ec.LeaseMargin == 0 {
			ec.LeaseMargin = cfg.LeaseMargin
		}
		if ec.PollInterval == 0 {
			ec.PollInterval = cfg.WorkerPollInterval
		}
		if ec.ResponseCapture == 0 {
			ec.ResponseCapture = cfg.ResponseCaptureSize
		}
		a.Engine = delivery.NewEngine(ec, a.Store, a.Outbound, log)
		a.Engine.OnAttempt = a.Notifier.DeliveryChanged
		a.Notifier.OnWake = a.Engine.Wake
		a.Janitor = &lifecycle.Janitor{Store: a.Store, Log: log, Interval: cfg.JanitorInterval}
	}
	return a, nil
}

// Close releases resources.
func (a *App) Close() {
	a.Outbound.Close()
	a.Pool.Close()
}

// Run serves until ctx is cancelled, then shuts down gracefully: the HTTP server stops
// accepting connections and finishes in-flight requests, the delivery engine drains, and
// pending usage counters are flushed.
func (a *App) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	errc := make(chan error, 4)
	bg, cancelBG := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelBG()

	wg.Add(1)
	go func() { defer wg.Done(); a.Notifier.Run(bg) }()

	var srv *http.Server
	if a.Server != nil {
		wg.Add(1)
		go func() { defer wg.Done(); a.Ingest.Usage.Run(bg) }()
		srv = &http.Server{
			Addr:              a.Config.ListenAddr,
			Handler:           a.Server.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       60 * time.Second,
			WriteTimeout:      90 * time.Second, // streams extend their deadline per write
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    64 << 10,
			ErrorLog:          slog.NewLogLogger(a.Log.Handler(), slog.LevelWarn),
		}
		ln := a.Listener
		if ln == nil {
			var err error
			if ln, err = net.Listen("tcp", a.Config.ListenAddr); err != nil {
				cancelBG()
				wg.Wait()
				return fmt.Errorf("listen on %s: %w", a.Config.ListenAddr, err)
			}
		}
		a.Log.Info("http server listening", "addr", ln.Addr().String(), "base_url", a.Config.BaseURL.String(), "role", a.Config.Role, "version", config.Version)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	engineDone := make(chan struct{})
	if a.Engine != nil {
		go func() { defer close(engineDone); a.Engine.Run(ctx) }() //nolint:errcheck
		wg.Add(1)
		go func() { defer wg.Done(); a.Janitor.Run(bg) }()
	} else {
		close(engineDone)
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errc:
	}
	a.Log.Info("shutting down")
	if srv != nil {
		sctx, cancel := context.WithTimeout(context.Background(), a.Config.ShutdownGrace)
		if err := srv.Shutdown(sctx); err != nil {
			srv.Close() //nolint:errcheck
		}
		cancel()
	}
	<-engineDone
	cancelBG()
	wg.Wait()
	a.Log.Info("shutdown complete")
	return runErr
}
