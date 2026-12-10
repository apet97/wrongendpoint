package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/connectors/catalog"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/httpapi"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/lifecycle"
	"github.com/apet97/wrongendpoint/internal/live"
	"github.com/apet97/wrongendpoint/internal/metrics"
	"github.com/apet97/wrongendpoint/internal/mock"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/web"
)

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

func OutboundPolicy(cfg *config.Config) outbound.Policy {
	return outbound.Policy{Mode: cfg.Outbound.Mode, AllowCIDRs: cfg.Outbound.AllowCIDRs, DenyCIDRs: cfg.Outbound.DenyCIDRs,
		AllowPorts: cfg.Outbound.AllowPorts, RequireHTTPS: cfg.Outbound.RequireHTTPS, AllowHosts: cfg.Outbound.AllowHosts,
		AllowURLPrefixes: cfg.Outbound.AllowURLPrefixes, SelfReturnHost: cfg.SelfReturnHost, SelfReturnEndpoint: cfg.SelfReturnEndpoint,
		SelfReturnPeers: cfg.SelfReturnPeers}
}

type App struct {
	Config    *config.Config
	Log       *slog.Logger
	Pool      *pgxpool.Pool
	Fence     *db.RuntimeFence
	Store     *store.Store
	Server    *httpapi.Server
	Engine    *delivery.Engine
	Alerts    *delivery.Alerts
	Notifier  *live.Notifier
	Ingest    *ingest.Service
	Janitor   *lifecycle.Janitor
	Outbound  *outbound.Client
	Listener  net.Listener
	Telemetry *metrics.Telemetry

	checkAuthority func() error
}

type Options struct {
	SkipMigrate       bool
	RequireContinuity bool
	Engine            delivery.Config
}

func New(ctx context.Context, cfg *config.Config, log *slog.Logger, opts Options) (*App, error) {
	var fence *db.RuntimeFence
	if cfg.PrimaryAuthorityFile != "" {
		var err error
		fence, err = db.NewRuntimeFence(cfg.PrimaryAuthorityFile, cfg.PrimaryAuthorityKey, cfg.CutoverGeneration)
		if err != nil {
			return nil, fmt.Errorf("check primary authority: %w", err)
		}
	}
	var continuity *db.ContinuityLatch
	if fence == nil && (opts.RequireContinuity || cfg.ContinuityDirectory != "") {
		continuity = new(db.ContinuityLatch)
	}
	pool, err := db.ConnectRuntime(ctx, cfg.DatabaseURL, cfg.DBMaxConns, fence, continuity, cfg.SecretKey)
	if err != nil {
		return nil, err
	}
	a := &App{Config: cfg, Log: log, Pool: pool, Fence: fence}
	if !opts.SkipMigrate {
		current, expected, err := db.SchemaVersion(ctx, pool)
		if err != nil || current != expected {
			applied, err := db.Migrate(ctx, pool, cfg.SecretKey)
			if err != nil {
				pool.Close()
				return nil, fmt.Errorf("migrate: %w", err)
			}
			for _, name := range applied {
				log.Info("applied migration", "migration", name)
			}
		}
	}
	if _, err := db.ExecutionAccess(ctx, pool, cfg.CutoverGeneration); err != nil {
		pool.Close()
		return nil, fmt.Errorf("check execution generation: %w", err)
	}
	required, err := db.RequiresPrimaryAuthority(ctx, pool)
	if err != nil || (required && fence == nil) {
		pool.Close()
		return nil, fmt.Errorf("check recovery authority: %w", db.ErrCutoverClosed)
	}
	if continuity != nil {
		if err := continuity.Establish(ctx, pool, cfg.PrimaryContinuityDirectory()); err != nil {
			pool.Close()
			return nil, fmt.Errorf("check installation continuity: %w", err)
		}
		a.checkAuthority = continuity.Check
	}
	if fence != nil {
		a.checkAuthority = fence.Check
	}
	box, err := cfg.EncryptionBox()
	if err != nil {
		pool.Close()
		return nil, err
	}
	a.Store = store.New(pool, box, cfg)
	a.Store.CheckAuthority = a.checkAuthority
	if err := a.Store.LoadCaptureBudget(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("check capture budget: %w", err)
	}
	checkEncryption := a.Store.CheckEncryptionKeys
	if required {
		checkEncryption = a.Store.VerifyRecoveryKeyring
	}
	if err := checkEncryption(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("check encryption keyring: %w", err)
	}
	if a.checkAuthority != nil {
		if err := db.CheckServingWriteAuthority(ctx, pool); err != nil {
			pool.Close()
			return nil, fmt.Errorf("check database serving write authority: %w", err)
		}
	}
	if (cfg.Role == "all" || cfg.Role == "api") && cfg.SetupToken == "" {
		complete, err := store.SetupComplete(ctx, pool)
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("check initial setup: %w", err)
		}
		if !complete {
			pool.Close()
			return nil, errors.New("initial setup requires WE_SETUP_TOKEN: supply it in the server environment or generate a private configuration file with wrongendpoint-server init")
		}
	}
	if !opts.SkipMigrate {
		if n, err := a.Store.MigrateTestCaseSensitiveHeaders(ctx, delivery.IsSensitiveHeader); err != nil {
			pool.Close()
			return nil, fmt.Errorf("encrypt stored test case credential headers: %w", err)
		} else if n > 0 {
			log.Info("encrypted credential headers of stored test cases", "test_cases", n)
		}
	}
	policy := OutboundPolicy(cfg)
	policy.CheckAuthority = a.checkAuthority
	a.Outbound = outbound.NewClient(policy, "WrongEndpoint/"+config.Version+" (+"+cfg.BaseURL.String()+")")

	if cfg.TelemetryURL != "" {
		u, err := policy.CheckURL(cfg.TelemetryURL)
		if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.RawPath != "" || u.Path != "/v1/traces" {
			a.Close()
			return nil, errors.New("WE_OTEL_TRACES_URL must name a permitted /v1/traces collector")
		}
		a.Telemetry = metrics.NewTelemetry(u.String(), cfg.Role, a.Outbound.HTTPClient(3*time.Second))
	}

	hub := live.NewHub()
	a.Notifier = live.NewNotifier(pool, a.Store, hub, log)

	if cfg.Role == "all" || cfg.Role == "api" || cfg.Role == "worker" {
		a.Ingest = ingest.New(cfg, a.Store, a.Notifier, log)
		mocks := mock.New(cfg, a.Store, a.Notifier, a.Ingest.Usage, log)
		a.Notifier.OnConfig = func(key string) {
			a.Ingest.Invalidate(key)
			mocks.Invalidate(key)
		}
		a.Server = httpapi.New(httpapi.Deps{Config: cfg, Store: a.Store, Hub: hub, Notifier: a.Notifier, Ingest: a.Ingest,
			Mocks: mocks, Outbound: a.Outbound, Log: log, Static: web.FS(), Telemetry: a.Telemetry})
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
		allow := func(b connectors.Binding, d connectors.Driver) bool {
			return connectors.TargetAllowed(cfg, netip.AddrPort{}, a.Outbound.Policy(), b, d)
		}
		if cfg.Role != "worker" && a.Server != nil {
			allow = a.Server.ConnectorTargetAllowed
		}
		a.Engine.WorkflowConnectors = &delivery.WorkflowConnectors{
			Drivers: catalog.Drivers(func() pgconn.Config { return pool.Config().ConnConfig.Config }),
			Allow:   allow,
		}
		a.Alerts = &delivery.Alerts{Store: a.Store, Client: a.Outbound, RequireVerified: cfg.DestinationVerification == "required", Log: log}
		a.Engine.OnAttempt = a.Notifier.DeliveryChanged
		a.Engine.ObserveAttempt = func(start time.Time) { a.Telemetry.Observe("delivery.attempt", start) }
		a.Notifier.OnWake = a.Engine.Wake
		a.Janitor = &lifecycle.Janitor{Store: a.Store, Log: log, Interval: cfg.JanitorInterval}
	}
	return a, nil
}

func (a *App) Close() {
	a.Outbound.Close()
	a.Pool.Close()
}

func (a *App) Run(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if a.Config.WorkerHealthSocket != "" {
		health, err := a.startWorkerHealth(ctx)
		if err != nil {
			return err
		}
		defer health.Close()
	}
	var wg sync.WaitGroup
	errc := make(chan error, 4)
	bg, cancelBG := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelBG()
	if a.Telemetry != nil {
		wg.Add(1)
		go func() { defer wg.Done(); a.Telemetry.Run(ctx) }()
	}

	wg.Add(1)
	go func() { defer wg.Done(); a.Notifier.Run(bg) }()

	if a.Ingest != nil {
		wg.Add(1)
		go func() { defer wg.Done(); a.Ingest.Usage.Run(bg) }()
	}
	var srv *http.Server
	if a.Server != nil && a.Config.Role != "worker" {
		ln := a.Listener
		if ln == nil {
			var err error
			if ln, err = net.Listen("tcp", a.Config.ListenAddr); err != nil {
				cancelBG()
				wg.Wait()
				return fmt.Errorf("listen on %s: %w", a.Config.ListenAddr, err)
			}
		}
		if a.checkAuthority != nil {
			ln = netutil.GuardListener(ln, a.checkAuthority)
		}
		srv = &http.Server{
			Addr:              a.Config.ListenAddr,
			Handler:           a.Server.Handler(ln.Addr()),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       60 * time.Second,
			WriteTimeout:      90 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    64 << 10,
			ErrorLog:          slog.NewLogLogger(a.Log.Handler(), slog.LevelWarn),
		}
		a.Log.Info("http server listening", "addr", ln.Addr().String(), "base_url", a.Config.BaseURL.String(), "role", a.Config.Role, "version", config.Version)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			repair := a.Store.RebuildPublicSearch
			for bg.Err() == nil {
				err := repair(bg)
				if err == nil {
					repair = a.Store.MonitorPublicSearch
					continue
				}
				if bg.Err() != nil {
					return
				}
				a.Log.Error("public search repair failed", "error", err)
				select {
				case <-bg.Done():
					return
				case <-time.After(time.Minute):
				}
			}
		}()
	}
	engineDone := make(chan struct{})
	if a.Engine != nil {
		go func() { defer close(engineDone); a.Engine.Run(ctx) }() //nolint:errcheck
		wg.Add(1)
		go func() { defer wg.Done(); a.Janitor.Run(bg) }()
		wg.Add(1)
		go func() { defer wg.Done(); a.Store.RunCaptureObservers(bg, a.Log) }()
		wg.Add(2)
		go func() { defer wg.Done(); a.Server.RunContractObservations(bg) }()
		go func() { defer wg.Done(); a.Server.RunPerformance(bg) }()
		wg.Add(1)
		go func() { defer wg.Done(); a.Store.PollAutomation(bg, a.Log) }()
		wg.Add(1)
		go func() { defer wg.Done(); a.Server.RunTestMatrices(bg) }()
		wg.Add(1)
		go func() { defer wg.Done(); a.Alerts.Run(ctx) }()
	} else {
		close(engineDone)
	}

	if a.checkAuthority != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					// Even an idle API with open streams or a paused worker
					// must observe a rewind without a new application request.
					probe, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
					conn, err := a.Pool.Acquire(probe)
					if err == nil {
						conn.Release()
					}
					cancel()
					if a.checkAuthority() != nil {
						cancelBG()
						if srv != nil {
							_ = srv.Close()
						}
						stop()
						return
					}
				}
			}
		}()
	}
	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errc:
	}
	stop()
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
