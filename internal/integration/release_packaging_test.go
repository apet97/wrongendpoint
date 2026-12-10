package integration

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

const releaseTestVersion = "v0.0.0-verify"

// releaseTools skips (or, with WE_REQUIRE_RELEASE_TESTS=1, fails) when a packaging tool is missing.
func releaseTools(t *testing.T, tools ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and installs release packages")
	}
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("WE_REQUIRE_RELEASE_TESTS") == "1" {
				t.Fatalf("%s is required", tool)
			}
			t.Skipf("%s is not installed", tool)
		}
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func run(t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func runFails(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("%s %s succeeded, want failure\n%s", name, strings.Join(args, " "), out)
	}
	return string(out)
}

// TestPackedSDKConsumer packs @wrongendpoint/sdk exactly as a release does, installs the
// tarball into an isolated consumer project outside the workspace and drives a live server
// through the installed package, including its type declarations.
func TestPackedSDKConsumer(t *testing.T) {
	root := releaseTools(t, "pnpm", "npm", "node", "python3")
	sdkDir, _ := sdkTestTools(t)
	tsc := filepath.Join(sdkDir, "node_modules", ".bin", "tsc")
	if _, err := os.Stat(tsc); err != nil {
		t.Skip("TypeScript compiler is not installed; run `pnpm install`")
	}
	packed := t.TempDir()
	tarball := strings.TrimSpace(run(t, root, nil, "sh", "scripts/pack-sdk.sh", releaseTestVersion, packed))
	if filepath.Base(tarball) != "wrongendpoint-sdk-0.0.0-verify.tgz" {
		t.Fatalf("unexpected SDK package %s", tarball)
	}
	entries := tarEntries(t, tarball)
	var pkg struct {
		Name, Version string
		Dependencies  map[string]string
	}
	if err := json.Unmarshal(entries["package/package.json"], &pkg); err != nil {
		t.Fatal(err)
	}
	if pkg.Name != "@wrongendpoint/sdk" || pkg.Version != "0.0.0-verify" {
		t.Fatalf("packed package.json is %s@%s", pkg.Name, pkg.Version)
	}
	for _, want := range []string{"package/dist/index.js", "package/dist/index.d.ts", "package/README.md", "package/LICENSE"} {
		if _, ok := entries[want]; !ok {
			t.Fatalf("packed SDK lacks %s", want)
		}
	}
	for name := range entries {
		if strings.HasPrefix(name, "package/src/") || strings.HasPrefix(name, "package/test/") || strings.Contains(name, "node_modules") {
			t.Fatalf("packed SDK ships development file %s", name)
		}
	}

	consumer := t.TempDir()
	writeFile(t, filepath.Join(consumer, "package.json"), `{"name":"we-sdk-consumer","private":true,"type":"module",
  "dependencies":{"@wrongendpoint/sdk":"file:`+tarball+`"}}`)
	run(t, consumer, nil, "npm", "install", "--offline", "--no-audit", "--no-fund", "--ignore-scripts", "--no-package-lock")
	installed := filepath.Join(consumer, "node_modules", "@wrongendpoint", "sdk")
	if info, err := os.Lstat(installed); err != nil || info.Mode()&fs.ModeSymlink != 0 {
		t.Fatalf("SDK was not installed as a package copy: %v", err)
	}
	writeFile(t, filepath.Join(consumer, "consumer.ts"), consumerSource)
	writeFile(t, filepath.Join(consumer, "tsconfig.json"), `{"compilerOptions":{"target":"ES2022","module":"NodeNext",
  "moduleResolution":"NodeNext","strict":true,"noEmit":false,"outDir":"out","skipLibCheck":false,"types":[]},"files":["consumer.ts"]}`)
	run(t, consumer, nil, tsc, "-p", "tsconfig.json")

	f := newFixture(t, testutil.Options{})
	token := f.c.Post("/tokens", map[string]any{"name": "packed sdk consumer", "scopes": []string{"*"}}).Want(201).Str("secret")
	out := run(t, consumer, []string{"WRONGENDPOINT_URL=" + f.env.BaseURL, "WRONGENDPOINT_TOKEN=" + token},
		"node", filepath.Join("out", "consumer.js"))
	var result struct {
		Resolved, Version, Endpoint, Event, Body, Missing string
		Events                                            int
	}
	if err := json.Unmarshal([]byte(lastLine(out)), &result); err != nil {
		t.Fatalf("consumer output: %v\n%s", err, out)
	}
	if !strings.HasPrefix(result.Resolved, "file://"+evalPath(t, installed)) {
		t.Fatalf("consumer resolved the SDK from %s, not its installed copy", result.Resolved)
	}
	if result.Body != `{"packed":"sdk"}` || result.Events != 1 || result.Missing != "404" || result.Version == "" {
		t.Fatalf("consumer result %+v", result)
	}
	var stored string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT endpoint_id FROM events WHERE id=$1`, result.Event).Scan(&stored); err != nil || stored != result.Endpoint {
		t.Fatalf("consumer event is not stored for its endpoint: %v %q", err, stored)
	}
}

const consumerSource = `import { WrongEndpoint, WrongEndpointError, type Endpoint } from '@wrongendpoint/sdk';

declare const process: { env: Record<string, string | undefined> };
const meta = import.meta as unknown as { resolve(specifier: string): string };
const baseUrl = process.env.WRONGENDPOINT_URL!;
const we = new WrongEndpoint({ baseUrl, token: process.env.WRONGENDPOINT_TOKEN! });
const instance = await we.instance();
const endpoint: Endpoint = await we.endpoints.create({ name: 'packed consumer' }, { idempotencyKey: 'packed-consumer' });
const ingest = await fetch(endpoint.url, { method: 'POST', headers: { 'content-type': 'application/json' }, body: '{"packed":"sdk"}' });
if (!ingest.ok) throw new Error('ingest returned ' + ingest.status);
const events = [];
for await (const event of we.events.iterate({ endpoint_id: endpoint.id, limit: 10 })) events.push(event);
const body = new TextDecoder().decode(await we.events.body(events[0]!.id));
let missing = 'none';
try {
  await we.endpoints.get('01a2615b-0000-7000-8000-000000000000');
} catch (err) {
  if (err instanceof WrongEndpointError) missing = String(err.status);
}
console.log(JSON.stringify({
  resolved: meta.resolve('@wrongendpoint/sdk'), version: instance.version, endpoint: endpoint.id,
  event: events[0]!.id, events: events.length, body, missing,
}));
`

// TestNativeReleaseInstall builds a committed snapshot of the source twice with
// scripts/release.sh, requires identical digests for every archive, SDK package and OCI
// index/platform manifest, gates the result with the real readiness verifier under a
// labelled test trust root, installs the archives and runs what this host can run.
func TestNativeReleaseInstall(t *testing.T) {
	root := releaseTools(t, "git", "go", "pnpm", "npm", "node", "python3", "docker", "ssh-keygen")
	if err := exec.CommandContext(t.Context(), "docker", "buildx", "version").Run(); err != nil {
		t.Skip("docker buildx is not available")
	}
	t.Run("refuses unsafe output and unpinned toolchain", func(t *testing.T) { releaseRefusals(t, root) })
	work := t.TempDir()
	src := snapshotSource(t, root, filepath.Join(work, "src"))
	run(t, src, nil, "pnpm", "install", "--frozen-lockfile", "--offline")
	revision := strings.TrimSpace(run(t, src, nil, "git", "rev-parse", "HEAD"))

	dists := [2]string{filepath.Join(work, "dist-1"), filepath.Join(work, "dist-2")}
	for _, dist := range dists {
		start := time.Now()
		run(t, src, []string{"WE_RELEASE_DIST=" + dist}, "sh", "scripts/release.sh", releaseTestVersion)
		t.Logf("release build into %s took %s", filepath.Base(dist), time.Since(start).Round(time.Second))
	}
	manifest := readManifest(t, dists[0])
	first, second := dirDigests(t, dists[0]), dirDigests(t, dists[1])
	if len(first) != len(manifest.Artifacts)+2 || fmt.Sprint(first) != fmt.Sprint(second) {
		t.Fatalf("rebuild digests differ:\n%v\n%v", first, second)
	}
	if manifest.Revision != revision || manifest.SourceDirty || manifest.Version != releaseTestVersion {
		t.Fatalf("manifest names %s dirty=%v %s", manifest.Revision, manifest.SourceDirty, manifest.Version)
	}
	t.Logf("reproducible: %d files, image index %s, platforms %v", len(first), manifest.Image.IndexDigest, manifest.Image.Platforms)

	gate := verifierTrial(t, src, work, dists, revision)
	t.Log(gate)

	loadLayoutImages(t, filepath.Join(dists[0], manifest.Image.Layout), manifest)
	matrix := map[string]string{}
	install := filepath.Join(work, "install")
	for _, row := range manifest.Artifacts {
		if row.Kind != "archive" {
			continue
		}
		dir := filepath.Join(install, strings.ReplaceAll(row.Platform, "/", "_"))
		extractArchive(t, filepath.Join(dists[0], row.Name), dir)
		bin := filepath.Join(dir, strings.TrimSuffix(strings.TrimSuffix(row.Name, ".tar.gz"), ".zip"))
		for _, notice := range []string{"LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md"} {
			if _, err := os.Stat(filepath.Join(bin, notice)); err != nil {
				t.Fatalf("%s lacks %s", row.Name, notice)
			}
		}
		matrix[row.Platform] = invokeArchive(t, row.Platform, bin)
	}

	host := runtime.GOOS + "/" + runtime.GOARCH
	hostBin := filepath.Join(install, strings.ReplaceAll(host, "/", "_"), "wrongendpoint_"+releaseTestVersion+"_"+runtime.GOOS+"_"+runtime.GOARCH)
	if _, ok := matrix[host]; ok && runtime.GOOS != "windows" {
		freshNativeInstall(t, hostBin)
		matrix[host] += "; fresh api+worker install, migrations, setup, CLI and embedded UI"
	}
	images := imageInstall(t)
	for platform, mode := range images {
		matrix["image "+platform] = mode
	}
	report, _ := json.MarshalIndent(map[string]any{"version": releaseTestVersion, "revision": revision,
		"digests": first, "matrix": matrix, "gate": gate}, "", "  ")
	t.Logf("release install matrix:\n%s", report)
	if out := os.Getenv("WE_FIXTURE_OUTPUT_DIR"); out != "" {
		if err := os.WriteFile(filepath.Join(out, "release-install-matrix.json"), report, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// releaseRefusals checks that scripts/release.sh refuses, before building or deleting
// anything, output directories that are not ./dist or a release-only directory outside the
// checkout, and a toolchain that differs from scripts/release-toolchain.env.
func releaseRefusals(t *testing.T, root string) {
	foreign := t.TempDir()
	writeFile(t, filepath.Join(foreign, "notes.txt"), "keep me")
	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(foreign, "notes.txt"), filepath.Join(linked, "SHA256SUMS")); err != nil {
		t.Fatal(err)
	}
	refuse := func(env []string, reason string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "sh", "scripts/release.sh", releaseTestVersion)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), reason) || strings.Contains(string(out), "building ") {
			t.Fatalf("release.sh with %v: err=%v, want refusal %q\n%s", env, err, reason, out)
		}
	}
	for dir, reason := range map[string]string{
		".":     "it is the checkout or one of its parents",
		"..":    "it is the checkout or one of its parents",
		"/":     "it is the file system root",
		"docs":  "only " + evalPath(t, root) + "/dist may be used inside the checkout",
		foreign: "notes.txt is not a release artifact",
		linked:  "SHA256SUMS is not a release artifact",
	} {
		refuse([]string{"WE_RELEASE_DIST=" + dir}, reason)
	}
	for _, path := range []string{filepath.Join(root, "go.mod"), filepath.Join(root, "docs", "verification.md"), filepath.Join(foreign, "notes.txt")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("a refused release removed %s", path)
		}
	}
	fake := t.TempDir()
	writeFile(t, filepath.Join(fake, "node"), "#!/bin/sh\necho v1.0.0\n")
	if err := os.Chmod(filepath.Join(fake, "node"), 0o755); err != nil {
		t.Fatal(err)
	}
	refuse([]string{"WE_RELEASE_DIST=" + t.TempDir(), "PATH=" + fake + string(os.PathListSeparator) + os.Getenv("PATH")},
		"node v1.0.0 differs from the pinned")
}

type releaseManifest struct {
	Version     string `json:"version"`
	Revision    string `json:"revision"`
	SourceDirty bool   `json:"source_dirty"`
	Image       struct {
		Layout      string            `json:"layout"`
		IndexDigest string            `json:"index_digest"`
		Platforms   map[string]string `json:"platforms"`
	} `json:"image"`
	Artifacts []struct {
		Name     string            `json:"name"`
		Kind     string            `json:"kind"`
		Platform string            `json:"platform"`
		Binaries map[string]string `json:"binaries"`
	} `json:"artifacts"`
}

func readManifest(t *testing.T, dist string) releaseManifest {
	t.Helper()
	var m releaseManifest
	data, err := os.ReadFile(filepath.Join(dist, "release-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// snapshotSource copies the tracked and untracked (not ignored) files of the working tree
// into dir and commits them in a separate repository, so the release builds a clean tree.
func snapshotSource(t *testing.T, root, dir string) string {
	t.Helper()
	list := run(t, root, nil, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	for _, name := range strings.Split(strings.TrimRight(list, "\x00"), "\x00") {
		from := filepath.Join(root, name)
		info, err := os.Lstat(from)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		to := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, data, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_DATE=2026-12-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2026-12-01T00:00:00Z"}
	run(t, dir, env, "git", "init", "-q")
	run(t, dir, env, "git", "add", "-A")
	run(t, dir, env, "git", "-c", "user.name=release test", "-c", "user.email=release-test@wrongendpoint.invalid",
		"-c", "commit.gpgsign=false", "commit", "-q", "-m", "release test snapshot")
	return dir
}

func dirDigests(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		out[e.Name()] = hex.EncodeToString(sum[:])
	}
	return out
}

// verifierTrial runs scripts/verify-release-readiness.sh from the snapshot against the real
// artifacts with a freshly generated, labelled test qualification key.
func verifierTrial(t *testing.T, src, work string, dists [2]string, revision string) string {
	t.Helper()
	verifier := filepath.Join(src, "scripts", "verify-release-readiness.sh")
	tool := filepath.Join(src, "scripts", "release_tool.py")
	trust := filepath.Join(work, "trust")
	if err := os.Mkdir(trust, 0o700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(trust, "qualifier")
	run(t, trust, nil, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "TEST qualification key", "-f", key)
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	signers := filepath.Join(trust, "allowed_signers")
	writeFile(t, signers, `release-qualification-TEST@wrongendpoint.invalid namespaces="wrongendpoint-release-readiness-TEST" `+string(pub))
	decide := func(status, name string, extra ...string) string {
		path := filepath.Join(trust, name)
		args := append([]string{"-I", tool, "decision", "--artifacts", dists[0], "--status", status,
			"--label", "TestNativeReleaseInstall (TEST TRUST, not a qualification)", "--out", path}, extra...)
		run(t, trust, nil, "python3", args...)
		run(t, trust, nil, "ssh-keygen", "-q", "-Y", "sign", "-f", key, "-n", "wrongendpoint-release-readiness-TEST", path)
		return path
	}
	ready := decide("READY", "ready.json")
	gate := func(dist, decision, version string, extra ...string) []string {
		return append([]string{verifier, "--decision", decision, "--revision", revision, "--version", version,
			"--artifacts", dist, "--test-trust", signers}, extra...)
	}
	sentinel := filepath.Join(work, "sentinel.json")
	out := run(t, src, nil, "sh", gate(dists[0], ready, releaseTestVersion, "--sentinel", sentinel)...)
	if !strings.Contains(out, "PUBLICATION SENTINEL (no-op)") {
		t.Fatalf("exact READY did not reach the sentinel:\n%s", out)
	}
	if data, err := os.ReadFile(sentinel); err != nil || !bytes.Contains(data, []byte(`"trust":"test"`)) {
		t.Fatalf("sentinel %s: %v", data, err)
	}
	out = run(t, src, nil, "sh", gate(dists[1], ready, releaseTestVersion, "--verify-only")...)
	if strings.Contains(out, "SENTINEL") {
		t.Fatal("--verify-only reached the sentinel")
	}

	altered := filepath.Join(work, "dist-altered")
	copyDir(t, dists[0], altered)
	flipByte(t, filepath.Join(altered, "wrongendpoint_"+releaseTestVersion+"_linux_arm64.tar.gz"))
	denials := map[string][]string{
		"was altered":     gate(altered, ready, releaseTestVersion),
		"is for version":  gate(dists[0], ready, "v0.0.1-verify"),
		"not READY":       gate(dists[0], decide("BLOCKED", "blocked.json"), releaseTestVersion),
		"is for revision": gate(dists[0], decide("READY", "stale.json", "--revision", strings.Repeat("0", 40)), releaseTestVersion),
		"not from the trusted production identity":        append(gate(dists[0], ready, releaseTestVersion)[:9], "--trust", signers),
		"release manifest names another version":          gate(dists[0], decide("READY", "other.json", "--version", "v0.0.1-verify"), "v0.0.1-verify"),
		"readiness decision " + filepath.Join(trust, "x"): gate(dists[0], filepath.Join(trust, "x"), releaseTestVersion),
	}
	for reason, args := range denials {
		out := runFails(t, src, "sh", args...)
		if !strings.Contains(out, reason) || strings.Contains(out, "SENTINEL") {
			t.Fatalf("verifier did not deny for %q:\n%s", reason, out)
		}
	}
	missing := filepath.Join(work, "dist-missing")
	copyDir(t, dists[0], missing)
	if err := os.Remove(filepath.Join(missing, "wrongendpoint-sdk-0.0.0-verify.tgz")); err != nil {
		t.Fatal(err)
	}
	if out := runFails(t, src, "sh", gate(missing, ready, releaseTestVersion)...); !strings.Contains(out, "is missing") {
		t.Fatalf("missing SDK package was not denied:\n%s", out)
	}
	return fmt.Sprintf("verifier: exact READY reached the no-op sentinel, the rebuild matched the qualified digests, and %d altered, missing, stale, BLOCKED or mismatched cases were denied", len(denials)+1)
}

func copyDir(t *testing.T, from, to string) {
	t.Helper()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
}

func flipByte(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0xff
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// invokeArchive runs the installed binaries where this host can: natively, under Rosetta,
// or in a Linux container (native or emulated). Windows binaries are only checked as PE files.
func invokeArchive(t *testing.T, platform, dir string) string {
	t.Helper()
	goos, goarch, _ := strings.Cut(platform, "/")
	host := runtime.GOOS + "/" + runtime.GOARCH
	check := func(server, cli string) {
		t.Helper()
		if strings.TrimSpace(server) != releaseTestVersion || !strings.Contains(cli, releaseTestVersion) {
			t.Fatalf("%s reports server %q, CLI %q", platform, server, cli)
		}
	}
	switch {
	case platform == host:
		check(run(t, dir, nil, filepath.Join(dir, "wrongendpoint-server"), "version"),
			run(t, dir, nil, filepath.Join(dir, "wrongendpoint"), "--version"))
		run(t, dir, nil, filepath.Join(dir, "wrongendpoint-server"), "help")
		committed, err := os.ReadFile("../../api/openapi.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if run(t, dir, nil, filepath.Join(dir, "wrongendpoint-server"), "openapi") != string(committed) {
			t.Fatal("installed server prints a contract that differs from api/openapi.yaml")
		}
		signed := run(t, dir, nil, filepath.Join(dir, "wrongendpoint"), "sign", "--provider", "github", "--secret", "release-smoke",
			"--data", `{"release":"smoke"}`, "-o", "json")
		if !strings.Contains(signed, "sha256=13a74d71da0b7c4a98b7a3bef22567644c80e698e2317f08bb74d8f9e9a0d3ab") {
			t.Fatalf("installed CLI computed an unexpected signature:\n%s", signed)
		}
		return "native execution (version, help, offline openapi and sign)"
	case goos == "darwin" && runtime.GOOS == "darwin" && goarch == "amd64" && exec.Command("arch", "-x86_64", "/usr/bin/true").Run() == nil:
		check(run(t, dir, nil, "arch", "-x86_64", filepath.Join(dir, "wrongendpoint-server"), "version"),
			run(t, dir, nil, "arch", "-x86_64", filepath.Join(dir, "wrongendpoint"), "--version"))
		return "emulated execution (Rosetta 2)"
	case goos == "linux":
		image := loadImage(t, platform)
		docker := func(bin string, args ...string) string {
			return run(t, dir, nil, "docker", append([]string{"run", "--rm", "--platform", platform, "--network", "none",
				"-v", dir + ":/install:ro", "--entrypoint", "/install/" + bin, image}, args...)...)
		}
		check(docker("wrongendpoint-server", "version"), docker("wrongendpoint", "--version"))
		if goarch == dockerArch(t) {
			return "native execution (Linux container on the Docker host kernel)"
		}
		return "emulated execution (Linux container, " + dockerArch(t) + " Docker host)"
	case goos == "windows":
		for _, bin := range []string{"wrongendpoint-server.exe", "wrongendpoint.exe"} {
			requirePE(t, filepath.Join(dir, bin))
		}
		return "cross-build only: PE32+ x86-64 console executables checked, not executed (no Windows host)"
	}
	return "cross-build only: not executed on " + host
}

func requirePE(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 0x40 || string(data[:2]) != "MZ" {
		t.Fatalf("%s is not a PE executable: %v", path, err)
	}
	pe := binary.LittleEndian.Uint32(data[0x3c:])
	if int(pe)+6 > len(data) || string(data[pe:pe+4]) != "PE\x00\x00" || binary.LittleEndian.Uint16(data[pe+4:]) != 0x8664 {
		t.Fatalf("%s is not an x86-64 PE executable", path)
	}
}

var dockerArchCache string

func dockerArch(t *testing.T) string {
	t.Helper()
	if dockerArchCache == "" {
		arch := strings.TrimSpace(run(t, "", nil, "docker", "info", "--format", "{{.Architecture}}"))
		dockerArchCache = map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[arch]
		if dockerArchCache == "" {
			dockerArchCache = arch
		}
	}
	return dockerArchCache
}

var loadedImages = map[string]string{}

func loadImage(t *testing.T, platform string) string {
	t.Helper()
	if image, ok := loadedImages[platform]; ok {
		return image
	}
	t.Fatalf("image for %s was not loaded", platform)
	return ""
}

// loadLayoutImages imports each platform manifest of the release OCI layout into the Docker
// image store (through a FROM-only build of an oci-layout context) and checks that the
// imported layers are exactly the layout's layers.
func loadLayoutImages(t *testing.T, layoutTar string, m releaseManifest) {
	t.Helper()
	layout := filepath.Join(t.TempDir(), "oci")
	extractTar(t, layoutTar, layout)
	tag := "wrongendpoint-release-test-" + strings.ToLower(ids.Token(8))
	for platform, digest := range m.Image.Platforms {
		image := tag + ":" + strings.ReplaceAll(platform, "/", "-")
		cmd := exec.CommandContext(t.Context(), "docker", "buildx", "build", "--quiet", "--platform", platform,
			"--build-context", "release=oci-layout://"+layout+"@"+digest, "--label", "org.wrongendpoint.fixture-owner="+os.Getenv("WE_FIXTURE_OWNER"),
			"-t", image, "--load", "-")
		cmd.Stdin = strings.NewReader("FROM release\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("load %s: %v\n%s", platform, err, out)
		}
		t.Cleanup(func() { _ = exec.Command("docker", "image", "rm", "-f", image).Run() })
		var want struct {
			RootFS struct {
				DiffIDs []string `json:"diff_ids"`
			} `json:"rootfs"`
		}
		var manifest struct {
			Config struct{ Digest string } `json:"config"`
		}
		readJSON(t, filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:")), &manifest)
		readJSON(t, filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(manifest.Config.Digest, "sha256:")), &want)
		got := strings.TrimSpace(run(t, "", nil, "docker", "image", "inspect", "--format", "{{json .RootFS.Layers}}", image))
		wantJSON, _ := json.Marshal(want.RootFS.DiffIDs)
		if got != string(wantJSON) {
			t.Fatalf("%s image layers %s differ from the release layout %s", platform, got, wantJSON)
		}
		loadedImages[platform] = image
	}
}

// imageInstall runs a fresh two-container deployment (PostgreSQL plus the release image)
// for each image platform, with separate API and worker role containers, and checks API
// readiness, worker health, the CLI in the image and the embedded UI.
func imageInstall(t *testing.T) map[string]string {
	t.Helper()
	owner := os.Getenv("WE_FIXTURE_OWNER")
	suffix := strings.ToLower(ids.Token(8))
	network := "we-release-test-" + suffix
	label := "org.wrongendpoint.fixture-owner=" + owner
	run(t, "", nil, "docker", "network", "create", "--label", label, network)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
	var containers []string
	t.Cleanup(func() {
		if len(containers) > 0 {
			_ = exec.Command("docker", append([]string{"rm", "-f", "-v"}, containers...)...).Run()
		}
	})
	start := func(name string, args ...string) {
		t.Helper()
		containers = append(containers, name)
		run(t, "", nil, "docker", append([]string{"run", "-d", "--name", name, "--label", label, "--network", network}, args...)...)
	}
	pg := "we-release-pg-" + suffix
	start(pg, "--network-alias", "postgres", "-e", "POSTGRES_USER=wrongendpoint", "-e", "POSTGRES_PASSWORD=release-test",
		"-e", "POSTGRES_DB=wrongendpoint", "postgres:18.6")
	testutil.Eventually(t, 60*time.Second, "release test PostgreSQL ready", func() bool {
		return exec.Command("docker", "exec", pg, "pg_isready", "-U", "wrongendpoint", "-d", "wrongendpoint").Run() == nil
	})
	secret := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	result := map[string]string{}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		arch := strings.TrimPrefix(platform, "linux/")
		db := "we_" + arch
		testutil.Eventually(t, 30*time.Second, "create "+db, func() bool {
			return exec.Command("docker", "exec", pg, "psql", "-U", "wrongendpoint", "-d", "wrongendpoint", "-c", "CREATE DATABASE "+db).Run() == nil
		})
		env := []string{"-e", "WE_DATABASE_URL=postgres://wrongendpoint:release-test@postgres:5432/" + db + "?sslmode=disable",
			"-e", "WE_SECRET_KEY=" + secret, "-e", "WE_BASE_URL=http://127.0.0.1:8080", "-e", "WE_LOG_LEVEL=warn"}
		api, worker := "we-release-api-"+arch+"-"+suffix, "we-release-worker-"+arch+"-"+suffix
		start(api, append(append([]string{"--platform", platform, "--read-only", "--cap-drop", "ALL", "-p", "127.0.0.1::8080",
			"-e", "WE_ROLE=api", "-e", "WE_SETUP_TOKEN=release-test-setup-token"}, env...), loadImage(t, platform))...)
		testutil.Eventually(t, 180*time.Second, platform+" API container healthy", func() bool {
			return exec.Command("docker", "exec", api, "/usr/local/bin/wrongendpoint-server", "healthcheck").Run() == nil
		})
		start(worker, append(append([]string{"--platform", platform, "--read-only", "--cap-drop", "ALL",
			"--tmpfs", "/run/we:uid=65532,gid=65532,mode=0700", "-e", "WE_ROLE=worker",
			"-e", "WE_WORKER_HEALTH_SOCKET=/run/we/worker.sock"}, env...), loadImage(t, platform))...)
		testutil.Eventually(t, 120*time.Second, platform+" worker container healthy", func() bool {
			return exec.Command("docker", "exec", worker, "/usr/local/bin/wrongendpoint-server", "healthcheck").Run() == nil
		})
		if v := run(t, "", nil, "docker", "exec", api, "/usr/local/bin/wrongendpoint", "--version"); !strings.Contains(v, releaseTestVersion) {
			t.Fatalf("%s image CLI reports %q", platform, v)
		}
		port, _, _ := strings.Cut(strings.TrimSpace(run(t, "", nil, "docker", "port", api, "8080/tcp")), "\n")
		requireEmbeddedUI(t, "http://"+port, "127.0.0.1:8080")
		mode := "native"
		if arch != dockerArch(t) {
			mode = "emulated"
		}
		result[platform] = mode + " execution: fresh PostgreSQL + API and worker role containers, API ready, worker health socket ready, CLI and embedded UI"
	}
	return result
}

// freshNativeInstall migrates a new schema with the installed server, runs separate API and
// worker processes, completes initial setup, and uses the installed CLI against them.
func freshNativeInstall(t *testing.T, dir string) {
	t.Helper()
	server, cli := filepath.Join(dir, "wrongendpoint-server"), filepath.Join(dir, "wrongendpoint")
	dbURL := testutil.NewDatabase(t)
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	file, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	base := "http://" + ln.Addr().String()
	common := []string{"WE_DATABASE_URL=" + dbURL, "WE_SECRET_KEY=" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)),
		"WE_BASE_URL=" + base, "WE_LOG_LEVEL=warn", "WE_OUTBOUND_MODE=trusted"}
	if out := run(t, dir, common, server, "migrate"); !strings.Contains(out, "applied") {
		t.Fatalf("installed server did not migrate a fresh schema:\n%s", out)
	}
	if out := run(t, dir, common, server, "migrate"); !strings.Contains(out, "schema is up to date") {
		t.Fatalf("second migrate was not a no-op:\n%s", out)
	}
	apiEnv := append([]string{"WE_ROLE=api", "WE_LISTEN_ADDR=" + ln.Addr().String(), "WE_SETUP_TOKEN=release-native-setup"}, common...)
	api := startProcess(t, dir, apiEnv, []*os.File{file}, server, "serve", "-listen-fd=3")
	sock := filepath.Join(shortTempDir(t), "worker.sock")
	workerEnv := append([]string{"WE_ROLE=worker", "WE_WORKER_HEALTH_SOCKET=" + sock}, common...)
	startProcess(t, dir, workerEnv, nil, server, "serve")
	testutil.Eventually(t, 30*time.Second, "installed API healthy", func() bool {
		return api.ProcessState == nil && healthcheck(dir, server, apiEnv) == nil
	})
	testutil.Eventually(t, 30*time.Second, "installed worker healthy", func() bool { return healthcheck(dir, server, workerEnv) == nil })
	requireEmbeddedUI(t, base, "")

	jar, _ := cookiejar.New(nil)
	c := &testutil.Client{T: t, Base: base, HTTP: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
	me := c.Post("/auth/setup", map[string]any{"setup_token": "release-native-setup", "email": "owner@example.com", "name": "Owner",
		"password": "correct horse battery", "workspace_name": "Release"}).Want(200).Map()
	c.Workspace = me["workspaces"].([]any)[0].(map[string]any)["id"].(string)
	token := c.Post("/tokens", map[string]any{"name": "installed cli", "scopes": []string{"*"}}).Want(201).Str("secret")
	cliEnv := []string{"WRONGENDPOINT_URL=" + base, "WRONGENDPOINT_TOKEN=" + token, "WRONGENDPOINT_CONFIG=" + filepath.Join(t.TempDir(), "cli.json")}
	var endpoint struct{ ID, URL string }
	if err := json.Unmarshal([]byte(run(t, dir, cliEnv, cli, "endpoints", "create", "release smoke", "-o", "json")), &endpoint); err != nil || endpoint.URL == "" {
		t.Fatalf("installed CLI endpoint: %v %+v", err, endpoint)
	}
	resp, err := http.Post(endpoint.URL, "application/json", strings.NewReader(`{"installed":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("ingest returned %d", resp.StatusCode)
	}
	events := run(t, dir, cliEnv, cli, "events", "list", "--endpoint", endpoint.ID, "-o", "json")
	if !strings.Contains(events, endpoint.ID) {
		t.Fatalf("installed CLI did not list the captured event:\n%s", events)
	}
}

func healthcheck(dir, server string, env []string) error {
	cmd := exec.Command(server, "healthcheck")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	return cmd.Run()
}

// shortTempDir keeps Unix socket paths under the platform length limit.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "we-rel")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func startProcess(t *testing.T, dir string, env []string, files []*os.File, name string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.ExtraFiles = files
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if t.Failed() {
			t.Logf("%s %v output:\n%s", filepath.Base(name), args, logs.String())
		}
	})
	return cmd
}

var assetRef = regexp.MustCompile(`(?:src|href)="(/assets/[^"]+\.js)"`)

// requireEmbeddedUI fetches the application page and one of its scripts. host overrides the
// Host header when the server is reached through a published port instead of WE_BASE_URL.
func requireEmbeddedUI(t *testing.T, base, host string) {
	t.Helper()
	client := &http.Client{Timeout: 15 * time.Second}
	get := func(path string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
		if err != nil {
			return nil, err
		}
		if host != "" {
			req.Host = host
		}
		return client.Do(req)
	}
	resp, err := get("/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := assetRef.FindSubmatch(page)
	if resp.StatusCode != 200 || m == nil {
		t.Fatalf("%s/ did not serve the embedded application (status %d):\n%.300s", base, resp.StatusCode, page)
	}
	asset, err := get(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, asset.Body)
	asset.Body.Close()
	if asset.StatusCode != 200 || n < 1024 {
		t.Fatalf("embedded asset %s: status %d, %d bytes", m[1], asset.StatusCode, n)
	}
}

func extractArchive(t *testing.T, path, dir string) {
	t.Helper()
	if strings.HasSuffix(path, ".zip") {
		z, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		for _, f := range z.File {
			if f.FileInfo().IsDir() {
				continue
			}
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(r)
			r.Close()
			if err != nil {
				t.Fatal(err)
			}
			writeInstalled(t, dir, f.Name, data, f.Mode())
		}
		return
	}
	for name, entry := range tarFiles(t, path, true) {
		writeInstalled(t, dir, name, entry.data, entry.mode)
	}
}

func extractTar(t *testing.T, path, dir string) {
	t.Helper()
	for name, entry := range tarFiles(t, path, false) {
		writeInstalled(t, dir, name, entry.data, entry.mode)
	}
}

type tarFile struct {
	data []byte
	mode fs.FileMode
}

func tarFiles(t *testing.T, path string, gzipped bool) map[string]tarFile {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var r io.Reader = f
	if gzipped {
		gz, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		r = gz
	}
	out := map[string]tarFile{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = tarFile{data, fs.FileMode(h.Mode).Perm()}
	}
}

func tarEntries(t *testing.T, path string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for name, f := range tarFiles(t, path, true) {
		out[name] = f.data
	}
	return out
}

func writeInstalled(t *testing.T, dir, name string, data []byte, mode fs.FileMode) {
	t.Helper()
	if !filepath.IsLocal(name) {
		t.Fatalf("archive member %q escapes the install directory", name)
	}
	to := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, mode.Perm()|0o400); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

func evalPath(t *testing.T, path string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return real
}
