package gitsync

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/apet97/wrongendpoint/internal/configuration"
	"github.com/apet97/wrongendpoint/internal/outbound"
)

const maxGitPack = 32 << 20

var (
	gitCommit = regexp.MustCompile(`^[a-f0-9]{40}$`)
	gitRef    = regexp.MustCompile(`^refs/(heads|tags)/[a-zA-Z0-9][a-zA-Z0-9/_.-]{0,150}$`)
	gitPath   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9/_.-]{0,240}$`)
	ErrGit    = errors.New("the pinned repository document is unavailable or not permitted")
)

func safeGitPath(path string) bool {
	if !gitPath.MatchString(path) {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// readGit runs without global configuration, credentials, ambient Git variables,
// hooks or replace refs. Git stderr may contain untrusted repo bytes.
func readGit(ctx context.Context, repo string, limit int64, args ...string) ([]byte, error) {
	cmd := gitCommand(ctx, append([]string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null",
		"-c", "protocol.allow=never", "-c", "protocol.http.allow=always", "-c", "http.followRedirects=false",
		"-c", "pack.threads=1", "-c", "core.deltaBaseCacheLimit=16m", "-c", "credential.helper=", "-c", "core.fsmonitor=false", "-c", "core.pager=cat", "-C", repo}, args...))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"}
	var out boundedGitOutput
	out.remaining = limit
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, ErrGit
	}
	return out.Bytes(), nil
}

type boundedGitOutput struct {
	bytes.Buffer
	remaining int64
}

func (b *boundedGitOutput) Write(p []byte) (int, error) {
	if int64(len(p)) > b.remaining {
		return 0, ErrGit
	}
	b.remaining -= int64(len(p))
	return b.Buffer.Write(p)
}

// LocalGit reads one regular blob in an operator-selected local repository at
// the exact commit. It never checks out files, executes hooks or fetches.
func LocalGit(ctx context.Context, repo, commit, path string) (configuration.Document, error) {
	if !filepath.IsAbs(repo) || !gitCommit.MatchString(commit) || !safeGitPath(path) {
		return configuration.Document{}, ErrGit
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	t, err := readGit(ctx, repo, 32, "cat-file", "-t", commit)
	if err != nil || strings.TrimSpace(string(t)) != "commit" {
		return configuration.Document{}, ErrGit
	}
	entry, err := readGit(ctx, repo, 1024, "ls-tree", "-z", commit, "--", path)
	if err != nil {
		return configuration.Document{}, ErrGit
	}
	mode, rest, ok := strings.Cut(string(entry), " ")
	if !ok || (mode != "100644" && mode != "100755") || !strings.HasPrefix(rest, "blob ") ||
		!strings.HasSuffix(rest, "\t"+path+"\x00") || bytes.Count(entry, []byte{0}) != 1 {
		return configuration.Document{}, ErrGit
	}
	raw, err := readGit(ctx, repo, configuration.MaxDocumentBytes, "cat-file", "blob", commit+":"+path)
	if err != nil {
		return configuration.Document{}, ErrGit
	}
	return configuration.Parse(string(raw))
}

// RemoteGit fetches one exact approved smart-HTTP repository through the guarded
// transport. Git sees only an ephemeral local server with two fixed routes.
func RemoteGit(ctx context.Context, client *outbound.Client, approved []string, remote, ref, commit, path string) (configuration.Document, error) {
	if (runtime.GOOS != "linux" && runtime.GOOS != "darwin") || !slices.Contains(approved, remote) || !gitRef.MatchString(ref) || strings.Contains(ref, "..") ||
		!gitCommit.MatchString(commit) || !safeGitPath(path) {
		return configuration.Document{}, ErrGit
	}
	target, err := client.Policy().CheckURL(remote)
	if err != nil || !strings.HasSuffix(target.Path, ".git") || !safeGitPath(strings.TrimPrefix(target.Path, "/")) ||
		target.RawPath != "" || target.RawQuery != "" || target.ForceQuery {
		return configuration.Document{}, ErrGit
	}
	if target.Scheme != "https" {
		ip, _ := netip.ParseAddr(target.Hostname())
		if !ip.IsLoopback() {
			return configuration.Document{}, ErrGit
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "wrongendpoint-git-")
	if err != nil {
		return configuration.Document{}, ErrGit
	}
	defer os.RemoveAll(dir)
	if _, err := readGit(ctx, dir, 4096, "-c", "init.templateDir=", "init", "--bare"); err != nil {
		return configuration.Document{}, ErrGit
	}

	node, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return configuration.Document{}, ErrGit
	}
	prefix := "/" + filepath.Base(dir)
	httpClient := client.HTTPClient(20 * time.Second)
	var discovery, upload atomic.Bool
	var upstreamFailed atomic.Bool
	proxy := &http.Server{
		ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 25 * time.Second, MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var contentType string
			switch {
			case r.Method == http.MethodGet && r.URL.Path == prefix+"/info/refs" &&
				r.URL.RawQuery == "service=git-upload-pack" && discovery.CompareAndSwap(false, true):
				contentType = "application/x-git-upload-pack-advertisement"
			case r.Method == http.MethodPost && r.URL.Path == prefix+"/git-upload-pack" && r.URL.RawQuery == "" &&
				r.Header.Get("Content-Type") == "application/x-git-upload-pack-request" && upload.CompareAndSwap(false, true):
				contentType = "application/x-git-upload-pack-result"
			default:
				http.NotFound(w, r)
				return
			}
			u := *target
			u.Path += strings.TrimPrefix(r.URL.Path, prefix)
			u.RawQuery = r.URL.RawQuery
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
			if err != nil {
				http.Error(w, "Git request unavailable", 400)
				return
			}
			req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), bytes.NewReader(body))
			if err != nil {
				http.Error(w, "Git request unavailable", 400)
				return
			}
			req.Header.Set("Accept", contentType)
			if r.Method == http.MethodPost {
				req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
			}
			resp, err := httpClient.Do(req)
			if err != nil {
				http.Error(w, "Git upstream unavailable", 502)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != contentType || resp.ContentLength > maxGitPack {
				http.Error(w, "Git upstream unavailable", 502)
				return
			}
			wire, err := io.ReadAll(io.LimitReader(resp.Body, maxGitPack+1))
			if err != nil || len(wire) > maxGitPack || (r.Method == http.MethodPost && validateUpload(ctx, wire) != nil) {
				upstreamFailed.Store(true)
				http.Error(w, "Git upstream unavailable", 502)
				return
			}
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write(wire)
		}),
	}
	defer proxy.Close()
	go func() { _ = proxy.Serve(node) }()
	mirror := &url.URL{Scheme: "http", Host: node.Addr().String(), Path: prefix}
	if _, err := readGit(ctx, dir, 4096, "-c", "protocol.version=0", "-c", "fetch.fsckObjects=true", "-c", "fetch.unpackLimit=1",
		"fetch", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", mirror.String(), ref+":refs/heads/approved"); err != nil || upstreamFailed.Load() {
		return configuration.Document{}, ErrGit
	}
	got, err := readGit(ctx, dir, 128, "rev-parse", "refs/heads/approved^{commit}")
	if err != nil || strings.TrimSpace(string(got)) != commit {
		return configuration.Document{}, ErrGit
	}
	return LocalGit(ctx, dir, commit, path)
}
