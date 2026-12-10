package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

var Version = "dev"

type Config struct {
	OIDC                      OIDCConfig
	DatabaseURL               string
	ListenAddr                string
	BaseURL                   *url.URL
	IngestBaseURL             *url.URL
	SecretKey                 []byte
	Role                      string
	WorkerHealthSocket        string
	CutoverGeneration         string
	ContinuityDirectory       string
	PrimaryAuthorityFile      string
	PrimaryAuthorityKey       []byte
	GitRepositories           map[string][]string
	KeyringFile               string
	EffectReceiptKey          []byte
	DestinationAttestationKey []byte

	SingleUser   bool
	Registration string
	SetupToken   string
	Demo         bool
	DemoTTL      time.Duration

	Outbound          OutboundConfig
	SelfReturnOrigins []*url.URL
	SelfReturnPeers   []netip.Prefix

	DestinationVerification string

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
	TelemetryURL        string
	LogLevel            string
	LogFormat           string
	CookieSecure        bool
	ResponseCaptureSize int
	JanitorInterval     time.Duration
	LeaseMargin         time.Duration
	WorkerPollInterval  time.Duration
	APIRatePerSec       int
}

type OutboundConfig struct {
	Mode             string
	AllowCIDRs       []netip.Prefix
	DenyCIDRs        []netip.Prefix
	AllowPorts       []int
	RequireHTTPS     bool
	AllowHosts       []string
	AllowURLPrefixes []string
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func (c *Config) PrimaryContinuityDirectory() string {
	if c.ContinuityDirectory != "" {
		return c.ContinuityDirectory
	}
	root, err := os.UserHomeDir()
	if err != nil || root == "" {
		return ""
	}
	return filepath.Join(root, ".cache", "wrongendpoint", "primary-continuity")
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
		WorkerHealthSocket:      env("WE_WORKER_HEALTH_SOCKET", ""),
		CutoverGeneration:       env("WE_CUTOVER_GENERATION", ""),
		ContinuityDirectory:     env("WE_CONTINUITY_DIRECTORY", ""),
		PrimaryAuthorityFile:    env("WE_PRIMARY_AUTHORITY_FILE", ""),
		KeyringFile:             env("WE_ENCRYPTION_KEYRING", ""),
		Registration:            env("WE_REGISTRATION", "invite"),
		SetupToken:              env("WE_SETUP_TOKEN", ""),
		DestinationVerification: env("WE_DESTINATION_VERIFICATION", ""),
		MetricsToken:            env("WE_METRICS_TOKEN", ""),
		TelemetryURL:            env("WE_OTEL_TRACES_URL", ""),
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
	if c.WorkerHealthSocket != "" && c.Role != "worker" {
		fail(errors.New("WE_WORKER_HEALTH_SOCKET requires WE_ROLE=worker"))
	}
	switch c.Registration {
	case "closed", "invite", "open":
	default:
		fail(fmt.Errorf("WE_REGISTRATION: %q must be closed, invite or open", c.Registration))
	}

	base, ok := publicBaseURL(env("WE_BASE_URL", "http://localhost:8080"))
	if !ok {
		fail(errors.New("WE_BASE_URL must be an absolute HTTP(S) URL without user info, query, or fragment"))
		base = &url.URL{Scheme: "http", Host: "localhost:8080"}
	}
	var err error
	for name, target := range map[string]*[]byte{"WE_EFFECT_RECEIPT_KEY": &c.EffectReceiptKey, "WE_PRIMARY_AUTHORITY_KEY": &c.PrimaryAuthorityKey, "WE_DESTINATION_ATTESTATION_KEY": &c.DestinationAttestationKey} {
		if raw := env(name, ""); raw != "" {
			key, e := base64.StdEncoding.DecodeString(raw)
			if e != nil || len(key) != 32 {
				fail(fmt.Errorf("%s must be an Ed25519 public key encoded as base64", name))
			} else {
				*target = key
			}
		}
	}
	if (c.PrimaryAuthorityFile == "") != (len(c.PrimaryAuthorityKey) == 0) || (c.PrimaryAuthorityFile != "" && c.CutoverGeneration == "") {
		fail(errors.New("WE_PRIMARY_AUTHORITY_FILE requires WE_PRIMARY_AUTHORITY_KEY and WE_CUTOVER_GENERATION"))
	}
	if approved := env("WE_GIT_REPOSITORIES", ""); approved != "" {
		c.GitRepositories = map[string][]string{}
		for binding := range strings.SplitSeq(approved, ",") {
			ws, remote, ok := strings.Cut(strings.TrimSpace(binding), "=")
			id, idErr := uuid.Parse(ws)
			u, urlErr := url.Parse(remote)
			if !ok || idErr != nil || id == uuid.Nil || id.String() != ws || urlErr != nil || u.Host == "" ||
				(u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
				fail(errors.New("WE_GIT_REPOSITORIES entries must bind a workspace UUID to an exact HTTP(S) repository URL"))
				continue
			}
			c.GitRepositories[ws] = append(c.GitRepositories[ws], remote)
		}
	}
	c.OIDC, err = loadOIDC()
	fail(err)
	c.BaseURL = base
	c.IngestBaseURL = base
	if v := env("WE_INGEST_BASE_URL", ""); v != "" {
		u, ok := publicBaseURL(v)
		if !ok {
			fail(errors.New("WE_INGEST_BASE_URL must be an absolute HTTP(S) URL without user info, query, or fragment"))
		} else {
			// Host-only cookies are shared across ports and schemes.
			if strings.EqualFold(u.Hostname(), base.Hostname()) && !sameOrigin(u, base) {
				fail(errors.New("separate application and ingest origins require distinct hostnames"))
			}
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
	c.SelfReturnPeers, err = envPrefixes("WE_SELF_RETURN_PEERS")
	fail(err)
	for _, value := range strings.Split(env("WE_SELF_RETURN_ORIGINS", ""), ",") {
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		u, ok := publicBaseURL(value)
		if !ok || u.Path != "" || insecureReturnOrigin(u) {
			fail(errors.New("WE_SELF_RETURN_ORIGINS requires HTTPS origins or loopback HTTP origins"))
			continue
		}
		if _, err := netip.ParseAddr(u.Hostname()); err != nil && len(c.SelfReturnPeers) == 0 {
			fail(errors.New("named self-return origins require WE_SELF_RETURN_PEERS"))
			continue
		}
		c.SelfReturnOrigins = append(c.SelfReturnOrigins, u)
	}

	if c.DestinationVerification == "" {
		c.DestinationVerification = "required"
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
	if c.DBMaxConns < 1 || c.DBMaxConns > 1<<31-1 {
		fail(errors.New("WE_DB_MAX_CONNS must be between 1 and 2147483647"))
	}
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

func (c *Config) ApplyDemoPolicy() {
	c.Outbound.AllowURLPrefixes = []string{c.IngestBaseURL.String() + "/demo/sink/"}
	c.Outbound.AllowHosts = nil
	c.Outbound.Mode = "trusted"
	c.DestinationVerification = "off"
}

func publicBaseURL(value string) (*url.URL, bool) {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, false
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, true
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func (c *Config) SeparateIngestOrigin() bool {
	return !sameOrigin(c.IngestBaseURL, c.BaseURL)
}

// MatchesAuthority checks the request's Host against a configured public URL.
// Omitted and explicit default ports identify the same HTTP origin.
func MatchesAuthority(u *url.URL, host string) bool {
	if strings.EqualFold(u.Host, host) {
		return true
	}
	defaultPort := ":80"
	if u.Scheme == "https" {
		defaultPort = ":443"
	}
	configured, explicit := strings.CutSuffix(u.Host, defaultPort)
	if explicit {
		return strings.EqualFold(configured, host)
	}
	return u.Port() == "" && strings.EqualFold(u.Host+defaultPort, host)
}
