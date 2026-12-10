package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/apet97/wrongendpoint/internal/app"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/httpapi"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/jackc/pgx/v5"
)

const usage = `wrongendpoint-server — webhook engineering and API debugging platform

Usage:
  wrongendpoint-server <command> [flags]

Commands:
  serve        Run the server. WE_ROLE selects all (default), api or worker.
  migrate      Apply database migrations and exit.
  cutover      Run a signed operator cutover phase.
  recovery     Check a closed restore and its keyring without starting runtime roles.
  primary-identity Read the primary witness for the external authority.
  recovery-identity Read the current sign-in credential fingerprint.
  cutover-audit Read installation-owned cutover records as the migrator.
  rotate-keys  Activate, rewrap, inspect, or retire encryption keys.
  init         Write a .env file with freshly generated secrets.
  seed         Fill a workspace with the synthetic demo dataset.
  cleanup      Run one retention and housekeeping pass and exit.
  openapi      Print the OpenAPI 3.1 document (YAML, or JSON with -json).
  healthcheck  Check API readiness or the detached worker health socket.
  version      Print the version.

Configuration is read from WE_* environment variables. See docs/configuration.md.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "migrate":
		err = migrate()
	case "cutover":
		err = cutover(args)
	case "recovery":
		err = recovery(args)
	case "primary-identity", "recovery-identity":
		err = readCutoverIdentity(cmd, args)
	case "cutover-audit":
		err = cutoverAudit(args)
	case "rotate-keys":
		err = rotateKeys(args)
	case "init":
		err = initEnv(args)
	case "seed":
		err = seed(args)
	case "cleanup":
		err = cleanup()
	case "openapi":
		err = openapi(args)
	case "healthcheck":
		err = healthcheck()
	case "version", "--version", "-v":
		fmt.Println(config.Version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fd := fs.Int("listen-fd", -1, "serve the inherited TCP listener at WE_LISTEN_ADDR")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected serve argument")
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	var listener net.Listener
	if *fd != -1 {
		if *fd < 3 || cfg.Role == "worker" {
			return errors.New("invalid inherited API listener")
		}
		file := os.NewFile(uintptr(*fd), "API listener")
		if file == nil {
			return errors.New("missing inherited API listener")
		}
		listener, err = net.FileListener(file)
		file.Close()
		if err != nil {
			return errors.New("invalid inherited API listener")
		}
		defer listener.Close()
		if _, ok := listener.(*net.TCPListener); !ok || listener.Addr().String() != cfg.ListenAddr {
			return errors.New("inherited API listener address mismatch")
		}
	}
	log := app.NewLogger(cfg)
	ctx, stop := signalContext()
	defer stop()
	a, err := app.New(ctx, cfg, log, app.Options{RequireContinuity: true})
	if err != nil {
		return err
	}
	defer a.Close()
	a.Listener = listener
	return a.Run(ctx)
}

func migrate() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	ctx, stop := signalContext()
	defer stop()
	pool, err := db.Connect(ctx, cfg.DatabaseURL, 2)
	if err != nil {
		return err
	}
	defer pool.Close()
	applied, err := db.Migrate(ctx, pool, cfg.SecretKey)
	for _, name := range applied {
		fmt.Println("applied", name)
	}
	if err == nil && len(applied) == 0 {
		fmt.Println("schema is up to date")
	}
	return err
}

func cutover(args []string) error {
	fs := flag.NewFlagSet("cutover", flag.ContinueOnError)
	proofPath := fs.String("proof", "", "Signed external fence document")
	keyPath := fs.String("trust-key", "", "Trusted Ed25519 public key in base64")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *proofPath == "" || *keyPath == "" || fs.NArg() != 0 {
		return errors.New("cutover requires -proof and -trust-key")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	raw, pub, err := signedProofFiles(*proofPath, *keyPath)
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	conn, err := pgx.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return errors.New("cannot connect with the cutover credential")
	}
	defer conn.Close(context.WithoutCancel(ctx))
	return db.ApplyCutover(ctx, conn, raw, pub, cfg.SecretKey)
}

func recovery(args []string) error {
	if len(args) != 0 {
		return errors.New("unexpected recovery argument")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	pool, err := db.Connect(ctx, cfg.DatabaseURL, 2)
	if err != nil {
		return errors.New("cannot connect with the migrator credential")
	}
	defer pool.Close()
	var authorized bool
	var generation string
	if err := pool.QueryRow(ctx, `SELECT phase='closed' AND recovery_required AND migrator=session_user AND current_user=session_user,
		generation::text FROM execution_cutover`).Scan(&authorized, &generation); err != nil || !authorized {
		return db.ErrCutoverClosed
	}
	box, err := cfg.EncryptionBox()
	if err != nil {
		return err
	}
	current, expected, err := db.SchemaVersion(ctx, pool)
	if err != nil {
		return err
	}
	if current == expected {
		if err := store.New(pool, box, cfg).VerifyRecoveryKeyring(ctx); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"generation": generation, "schema_version": current,
		"keys_checked": current == expected, "phase": "closed"})
}

func readCutoverIdentity(command string, args []string) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	user := fs.String("user", "", "Identity UUID for the sign-in fingerprint")
	verifierPath := fs.String("password-verifier", "", "Private file containing an approved replacement verifier")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (command == "primary-identity" && (*user != "" || *verifierPath != "")) ||
		(command == "recovery-identity" && *user == "") {
		return errors.New("invalid cutover identity arguments")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	conn, err := pgx.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return errors.New("cannot connect with the migrator credential")
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var owner bool
	if err := conn.QueryRow(ctx, `SELECT session_user=current_user AND session_user=pg_get_userbyid(nspowner)
		FROM pg_namespace WHERE nspname=current_schema()`).Scan(&owner); err != nil || !owner {
		return db.ErrCutoverClosed
	}
	out := json.NewEncoder(os.Stdout)
	if command == "primary-identity" {
		instance, continuity, err := db.PrimaryContinuity(ctx, conn)
		if err != nil {
			return err
		}
		return out.Encode(map[string]string{"installation": instance, "continuity": continuity})
	}
	var verifier string
	if *verifierPath != "" {
		f, err := os.Open(*verifierPath)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("password verifier requires a private file")
		}
		raw, err := io.ReadAll(io.LimitReader(f, 257))
		if err != nil || len(raw) > 256 {
			return errors.New("invalid password verifier")
		}
		verifier = strings.TrimSpace(string(raw))
	}
	fingerprint, err := db.RecoveryCredentialFingerprint(ctx, conn, *user, verifier)
	if err != nil {
		return err
	}
	return out.Encode(map[string]string{"user_id": *user, "credential_fingerprint": fingerprint})
}

func cutoverAudit(args []string) error {
	fs := flag.NewFlagSet("cutover-audit", flag.ContinueOnError)
	gen := fs.String("generation", "", "Cutover generation UUID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected cutover audit argument")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	conn, err := pgx.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return errors.New("cannot connect with the migrator credential")
	}
	defer conn.Close(context.WithoutCancel(ctx))
	out := bufio.NewWriter(os.Stdout)
	encode := json.NewEncoder(out)
	delimiter := byte('[')
	if err := db.CutoverAudit(ctx, conn, *gen, func(entry db.CutoverAuditEntry) error {
		if err := out.WriteByte(delimiter); err != nil {
			return err
		}
		delimiter = ','
		return encode.Encode(entry)
	}); err != nil {
		return err
	}
	if delimiter == '[' {
		if err := out.WriteByte(delimiter); err != nil {
			return err
		}
	}
	if _, err := out.WriteString("]\n"); err != nil {
		return err
	}
	return out.Flush()
}

func signedProofFiles(proofPath, keyPath string) ([]byte, ed25519.PublicKey, error) {
	raw, err := os.ReadFile(proofPath)
	if err != nil {
		return nil, nil, err
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, err
	}
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(key)))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, nil, errors.New("invalid Ed25519 trust key")
	}
	return raw, pub, nil
}

func rotateKeys(args []string) error {
	fs := flag.NewFlagSet("rotate-keys", flag.ContinueOnError)
	activate := fs.Bool("activate", false, "Activate the keyring's active key")
	inventory := fs.Bool("inventory", false, "List key IDs still used by stored ciphertext")
	retire := fs.String("retire-proof", "", "Signed inventory of recoverable backups and protected keys")
	trust := fs.String("trust-key", "", "Trusted Ed25519 public key for the backup inventory")
	batch := fs.Int("batch", 32, "Maximum ciphertexts to rewrap in this transaction")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (*activate && *inventory) || ((*activate || *inventory) && *retire != "") || (*retire == "") != (*trust == "") {
		return errors.New("choose one key operation")
	}
	var retirement []byte
	var retirementKey ed25519.PublicKey
	if *retire != "" {
		var err error
		retirement, retirementKey, err = signedProofFiles(*retire, *trust)
		if err != nil {
			return err
		}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	box, err := cfg.EncryptionBox()
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	pool, err := db.Connect(ctx, cfg.DatabaseURL, 1)
	if err != nil {
		return err
	}
	defer pool.Close()
	st := store.New(pool, box, cfg)
	switch {
	case *activate:
		return st.ActivateEncryptionKey(ctx)
	case *retire != "":
		return st.RetireEncryptionKey(ctx, retirement, retirementKey)
	case *inventory:
		versions, err := st.CiphertextVersions(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("Stored ciphertext key IDs: %v\n", versions)
		return nil
	default:
		n, err := st.RotateCiphertexts(ctx, *batch)
		if err != nil {
			return err
		}
		fmt.Printf("Rewrapped ciphertexts: %d\n", n)
		return nil
	}
}

func randomBase64(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func initEnv(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	path := fs.String("o", ".env", "file to write")
	baseURL := fs.String("base-url", "http://localhost:8080", "public URL of the installation")
	force := fs.Bool("force", false, "overwrite an existing file")
	_ = fs.Parse(args)
	dbPassword := ids.Token(20)
	content := fmt.Sprintf(`# WrongEndpoint configuration. Generated by "wrongendpoint-server init".
# Keep this file private. Losing WE_SECRET_KEY makes stored signing secrets and
# destination credentials unreadable.

WE_BASE_URL=%s
WE_SECRET_KEY=%s
WE_SETUP_TOKEN=%s
POSTGRES_PASSWORD=%s

# single user: one account, registration closed.
WE_SINGLE_USER=true

# strict: only public internet destinations (hosted default).
# trusted: private and loopback destinations are allowed (self-hosted, trusted users).
WE_OUTBOUND_MODE=strict
`, *baseURL, randomBase64(32), ids.Token(20), dbPassword)
	// Publish a complete, owner-only file even when replacing a permissive file or symlink.
	tmp, err := os.CreateTemp(filepath.Dir(*path), ".wrongendpoint-env-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close() //nolint:errcheck
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if *force {
		err = os.Rename(tmp.Name(), *path)
	} else {
		err = os.Link(tmp.Name(), *path)
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s already exists; use -force to overwrite it (this invalidates stored secrets)", *path)
		}
	}
	if err != nil {
		return err
	}
	fmt.Printf("Wrote %s (mode 0600).\nStart the stack with: docker compose up -d\nThen open %s/setup and enter the setup token from the file.\n", *path, *baseURL)
	return nil
}

func seed(args []string) error {
	fs := flag.NewFlagSet("seed", flag.ExitOnError)
	email := fs.String("email", "", "email address of the user whose first workspace receives the dataset")
	_ = fs.Parse(args)
	if *email == "" {
		return fmt.Errorf("-email is required")
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	cfg.Role = "api"
	ctx, stop := signalContext()
	defer stop()
	a, err := app.New(ctx, cfg, app.NewLogger(cfg), app.Options{RequireContinuity: true})
	if err != nil {
		return err
	}
	defer a.Close()
	u, err := a.Store.UserByEmail(ctx, *email)
	if err != nil {
		return fmt.Errorf("user %s: %w", *email, err)
	}
	wss, err := a.Store.WorkspacesForUser(ctx, u.ID)
	if err != nil || len(wss) == 0 {
		return fmt.Errorf("user %s has no workspace", *email)
	}
	go a.Notifier.Run(ctx)
	if err := a.Server.SeedSynthetic(ctx, wss[0].ID, u.ID, "demo"); err != nil {
		return err
	}
	a.Ingest.Usage.Flush(ctx)
	time.Sleep(200 * time.Millisecond)
	fmt.Printf("Seeded workspace %q. Destinations point at %s/demo/sink/*, which is served only when WE_DEMO=true.\n", wss[0].Name, cfg.IngestBaseURL)
	return nil
}

func cleanup() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	cfg.Role = "worker"
	ctx, stop := signalContext()
	defer stop()
	a, err := app.New(ctx, cfg, app.NewLogger(cfg), app.Options{RequireContinuity: true})
	if err != nil {
		return err
	}
	defer a.Close()
	return a.Janitor.Once(ctx)
}

func openapi(args []string) error {
	fs := flag.NewFlagSet("openapi", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "print JSON instead of YAML")
	llms := fs.Bool("llms", false, "print the compact text guide")
	_ = fs.Parse(args)
	if *llms {
		_, err := fmt.Print(httpapi.SpecServer().AgentGuide())
		return err
	}
	doc, err := httpapi.Spec(*asJSON)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(doc)
	return err
}

func healthcheck() error {
	if os.Getenv("WE_ROLE") == "worker" {
		path := os.Getenv("WE_WORKER_HEALTH_SOCKET")
		if path == "" {
			return errors.New("worker healthcheck requires WE_WORKER_HEALTH_SOCKET")
		}
		conn, err := net.DialTimeout("unix", path, 2*time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		var reply [1]byte
		if _, err := conn.Read(reply[:]); err != nil {
			return err
		}
		if reply[0] != 1 {
			return errors.New("worker is not ready")
		}
		return nil
	}
	addr := os.Getenv("WE_LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + "/readyz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("readyz returned %d", resp.StatusCode)
	}
	return nil
}
