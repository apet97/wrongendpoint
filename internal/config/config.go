// Package config loads and validates process configuration from environment variables.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Version is set at build time with -ldflags.
var Version = "dev"

// Config is the complete runtime configuration. See docs/configuration.md.
type Config struct {
	DatabaseURL   string
	ListenAddr    string
	BaseURL       *url.URL // public URL of the UI and API
	IngestBaseURL *url.URL // public URL of ingest and mock endpoints; defaults to BaseURL
	SecretKey     []byte   // 32 bytes; encrypts stored secrets
	Role          string   // all | api | worker

	SingleUser   bool
	Registration string // closed | invite | open
	SetupToken   string
	Demo         bool
	DemoTTL      time.Duration

	Outbound OutboundConfig

	DestinationVerification string // off | required

	MaxBodyBytes        int
	DefaultRetention    int
	DefaultMaxEvents    int64
	DefaultMaxStorage   int64
	DefaultIngestRate   int
	WorkerConcurrency   int
	DBMaxConns          int
	ShutdownGrace       time.Duration
	TrustedProxies      []netip.Prefix
	MetricsToken        string
	LogLevel            string
	LogFormat           string
	CookieSecure        bool
	ResponseCaptureSize int
	JanitorInterval     time.Duration
	LeaseMargin         time.Duration // added to the destination timeout to form the delivery lease
	WorkerPollInterval  time.Duration
	APIRatePerSec       int // API requests per second per client address (burst is four times this)
}

// OutboundConfig is the operator-defined network policy for every outbound request.
type OutboundConfig struct {
	Mode         string // strict | trusted
	AllowCIDRs   []netip.Prefix
	DenyCIDRs    []netip.Prefix
	AllowPorts   []int // empty = any port (trusted) or 80/443 (strict)
	RequireHTTPS bool
	AllowHosts   []string // when set, only these hostnames are permitted
	// AllowURLPrefixes, when set, is the exhaustive list of permitted destination URL prefixes (demo mode).
	AllowURLPrefixes []string
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envInt(key string, def int) (int, error) {
	v := env(key, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not an integer", key, v)
	}
	return n, nil
}

func envBool(key string, def bool) (bool, error) {
	v := env(key, "")
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %q is not a boolean", key, v)
	}
	return b, nil
}

func envPrefixes(key string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(env(key, ""), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			addr, aerr := netip.ParseAddr(part)
			if aerr != nil {
				return nil, fmt.Errorf("%s: %q is not a CIDR or IP address", key, part)
			}
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// Load reads configuration from the environment and validates it.
func Load() (*Config, error) {
	var errs []error
	fail := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	c := &Config{
		DatabaseURL:             env("WE_DATABASE_URL", ""),
		ListenAddr:              env("WE_LISTEN_ADDR", ":8080"),
		Role:                    env("WE_ROLE", "all"),
		Registration:            env("WE_REGISTRATION", "invite"),
		SetupToken:              env("WE_SETUP_TOKEN", ""),
		DestinationVerification: env("WE_DESTINATION_VERIFICATION", ""),
		MetricsToken:            env("WE_METRICS_TOKEN", ""),
		LogLevel:                env("WE_LOG_LEVEL", "info"),
		LogFormat:               env("WE_LOG_FORMAT", "json"),
	}
	if c.DatabaseURL == "" {
		fail(errors.New("WE_DATABASE_URL is required"))
	}
	switch c.Role {
	case "all", "api", "worker":
	default:
		fail(fmt.Errorf("WE_ROLE: %q must be all, api or worker", c.Role))
	}
	switch c.Registration {
	case "closed", "invite", "open":
	default:
		fail(fmt.Errorf("WE_REGISTRATION: %q must be closed, invite or open", c.Registration))
	}

	base, err := url.Parse(env("WE_BASE_URL", "http://localhost:8080"))
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		fail(errors.New("WE_BASE_URL must be an absolute http(s) URL"))
		base = &url.URL{Scheme: "http", Host: "localhost:8080"}
	}
	base.Path = strings.TrimRight(base.Path, "/")
	c.BaseURL = base
	c.IngestBaseURL = base
	if v := env("WE_INGEST_BASE_URL", ""); v != "" {
		u, err := url.Parse(v)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			fail(errors.New("WE_INGEST_BASE_URL must be an absolute http(s) URL"))
		} else {
			u.Path = strings.TrimRight(u.Path, "/")
			c.IngestBaseURL = u
		}
	}

	key := env("WE_SECRET_KEY", "")
	if key == "" {
		fail(errors.New("WE_SECRET_KEY is required (generate one with `wrongendpoint-server init` or `openssl rand -base64 32`)"))
	} else {
		raw, err := base64.StdEncoding.DecodeString(key)
		if err != nil {
			raw, err = base64.RawURLEncoding.DecodeString(key)
		}
		if err != nil || len(raw) != 32 {
			fail(errors.New("WE_SECRET_KEY must be 32 random bytes encoded as base64"))
		}
		c.SecretKey = raw
	}

	c.SingleUser, err = envBool("WE_SINGLE_USER", false)
	fail(err)
	if c.SingleUser {
		c.Registration = "closed"
	}
	c.Demo, err = envBool("WE_DEMO", false)
	fail(err)
	demoTTL, err := envInt("WE_DEMO_TTL_MINUTES", 120)
	fail(err)
	c.DemoTTL = time.Duration(demoTTL) * time.Minute

	c.Outbound.Mode = env("WE_OUTBOUND_MODE", "strict")
	switch c.Outbound.Mode {
	case "strict", "trusted":
	default:
		fail(fmt.Errorf("WE_OUTBOUND_MODE: %q must be strict or trusted", c.Outbound.Mode))
	}
	c.Outbound.AllowCIDRs, err = envPrefixes("WE_OUTBOUND_ALLOW_CIDRS")
	fail(err)
	c.Outbound.DenyCIDRs, err = envPrefixes("WE_OUTBOUND_DENY_CIDRS")
	fail(err)
	for _, p := range strings.Split(env("WE_OUTBOUND_ALLOW_PORTS", ""), ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			fail(fmt.Errorf("WE_OUTBOUND_ALLOW_PORTS: %q is not a port", p))
			continue
		}
		c.Outbound.AllowPorts = append(c.Outbound.AllowPorts, n)
	}
	c.Outbound.RequireHTTPS, err = envBool("WE_OUTBOUND_REQUIRE_HTTPS", false)
	fail(err)
	for _, h := range strings.Split(env("WE_OUTBOUND_ALLOW_HOSTS", ""), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			c.Outbound.AllowHosts = append(c.Outbound.AllowHosts, h)
		}
	}

	if c.DestinationVerification == "" {
		// Ownership verification matters when untrusted tenants share an instance.
		if c.Registration == "open" || c.Demo {
			c.DestinationVerification = "required"
		} else {
			c.DestinationVerification = "off"
		}
	}
	switch c.DestinationVerification {
	case "off", "required":
	default:
		fail(fmt.Errorf("WE_DESTINATION_VERIFICATION: %q must be off or required", c.DestinationVerification))
	}

	c.MaxBodyBytes, err = envInt("WE_MAX_BODY_BYTES", 1<<20)
	fail(err)
	if c.MaxBodyBytes < 1024 || c.MaxBodyBytes > 32<<20 {
		fail(errors.New("WE_MAX_BODY_BYTES must be between 1024 and 33554432"))
	}
	c.DefaultRetention, err = envInt("WE_DEFAULT_RETENTION_DAYS", 30)
	fail(err)
	maxEvents, err := envInt("WE_DEFAULT_MAX_EVENTS", 1_000_000)
	fail(err)
	c.DefaultMaxEvents = int64(maxEvents)
	maxStorage, err := envInt("WE_DEFAULT_MAX_STORAGE_MB", 5120)
	fail(err)
	c.DefaultMaxStorage = int64(maxStorage) << 20
	c.DefaultIngestRate, err = envInt("WE_DEFAULT_INGEST_RATE_PER_SEC", 100)
	fail(err)
	c.WorkerConcurrency, err = envInt("WE_WORKER_CONCURRENCY", 32)
	fail(err)
	if c.WorkerConcurrency < 1 || c.WorkerConcurrency > 1024 {
		fail(errors.New("WE_WORKER_CONCURRENCY must be between 1 and 1024"))
	}
	c.DBMaxConns, err = envInt("WE_DB_MAX_CONNS", 20)
	fail(err)
	grace, err := envInt("WE_SHUTDOWN_GRACE_SECONDS", 25)
	fail(err)
	c.ShutdownGrace = time.Duration(grace) * time.Second
	c.TrustedProxies, err = envPrefixes("WE_TRUSTED_PROXIES")
	fail(err)
	c.CookieSecure, err = envBool("WE_COOKIE_SECURE", c.BaseURL.Scheme == "https")
	fail(err)
	c.ResponseCaptureSize, err = envInt("WE_RESPONSE_CAPTURE_BYTES", 64<<10)
	fail(err)
	janitor, err := envInt("WE_JANITOR_INTERVAL_SECONDS", 60)
	fail(err)
	c.JanitorInterval = time.Duration(janitor) * time.Second
	lease, err := envInt("WE_LEASE_MARGIN_SECONDS", 30)
	fail(err)
	if lease < 1 || lease > 3600 {
		fail(errors.New("WE_LEASE_MARGIN_SECONDS must be between 1 and 3600"))
	}
	c.LeaseMargin = time.Duration(lease) * time.Second
	poll, err := envInt("WE_WORKER_POLL_INTERVAL_MS", 1000)
	fail(err)
	if poll < 50 || poll > 60000 {
		fail(errors.New("WE_WORKER_POLL_INTERVAL_MS must be between 50 and 60000"))
	}
	c.WorkerPollInterval = time.Duration(poll) * time.Millisecond
	c.APIRatePerSec, err = envInt("WE_API_RATE_PER_SEC", 50)
	fail(err)
	if c.APIRatePerSec < 1 || c.APIRatePerSec > 100000 {
		fail(errors.New("WE_API_RATE_PER_SEC must be between 1 and 100000"))
	}

	if c.Demo {
		c.ApplyDemoPolicy()
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// ApplyDemoPolicy restricts forwarding to the built-in sink of this installation. The demo
// never forwards to arbitrary hosts, ports or paths.
func (c *Config) ApplyDemoPolicy() {
	c.Outbound.AllowURLPrefixes = []string{c.IngestBaseURL.String() + "/demo/sink/"}
	c.Outbound.AllowHosts = nil
	c.Outbound.Mode = "trusted" // the sink is this server itself, often on a private address
	c.DestinationVerification = "off"
}

// SeparateIngestOrigin reports whether ingest and mock traffic uses its own origin.
func (c *Config) SeparateIngestOrigin() bool {
	return c.IngestBaseURL.Scheme != c.BaseURL.Scheme || c.IngestBaseURL.Host != c.BaseURL.Host
}
