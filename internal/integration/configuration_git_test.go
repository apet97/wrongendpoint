package integration

import (
	"bufio"
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/configuration/gitsync"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestManagedGitSync(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "portable.git")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo, "-c", "user.name=Fixture", "-c", "user.email=git@example.invalid"}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		cmd.Stdin = strings.NewReader(stdin)
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("fixture Git %s: %v", args[0], err)
		}
		return strings.TrimSpace(string(raw))
	}
	git("", "init", "--bare", "-b", "main")
	doc := git(portableFixture, "hash-object", "-w", "--stdin")
	private := git(portableSecret, "hash-object", "-w", "--stdin")
	link := git("private.txt", "hash-object", "-w", "--stdin")
	tree := git("100644 blob "+doc+"\tdesired.yaml\n100644 blob "+private+"\tprivate.txt\n120000 blob "+link+"\tlinked.yaml\n", "mktree")
	commit := git("", "commit-tree", tree, "-m", "portable fixture")
	git("", "update-ref", "refs/heads/main", commit)
	var received atomic.Int32
	var block atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		if r.Method == "GET" && block.CompareAndSwap(true, false) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("ambient Git authority reached the controlled origin")
		}
		cmd := exec.CommandContext(r.Context(), "git", "http-backend")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1",
			"PATH_INFO=" + r.URL.Path, "QUERY_STRING=" + r.URL.RawQuery, "REQUEST_METHOD=" + r.Method,
			"CONTENT_TYPE=" + r.Header.Get("Content-Type"), "CONTENT_LENGTH=" + strconv.FormatInt(r.ContentLength, 10)}
		cmd.Stdin = r.Body
		raw, err := cmd.Output()
		if err != nil {
			http.Error(w, "Git backend unavailable", 500)
			return
		}
		header, body, ok := bytes.Cut(raw, []byte("\r\n\r\n"))
		if !ok {
			http.Error(w, "Git response unavailable", 500)
			return
		}
		h, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(append(header, []byte("\r\n\r\n")...)))).ReadMIMEHeader()
		if err != nil {
			http.Error(w, "Git headers unavailable", 500)
			return
		}
		for name, values := range h {
			for _, v := range values {
				w.Header().Add(name, v)
			}
		}
		if v := h.Get("Status"); v != "" {
			code, _ := strconv.Atoi(strings.Fields(v)[0])
			w.WriteHeader(code)
		}
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	denied := newSink(t)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, denied.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	remote := upstream.URL + "/portable.git"
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+denied.URL+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "http://")
	t.Setenv("GIT_CONFIG_KEY_1", "http.extraHeader")
	t.Setenv("GIT_CONFIG_VALUE_1", "Authorization: Bearer "+portableSecret)
	local, err := gitsync.LocalGit(t.Context(), repo, commit, "desired.yaml")
	if err != nil || len(local.Requests) != 2 {
		t.Fatalf("local pinned read failed: %v", err)
	}
	if _, err := gitsync.LocalGit(t.Context(), repo, commit, "linked.yaml"); err == nil {
		t.Fatal("accepted a symlink blob")
	}
	policy := outbound.NewClient(outbound.Policy{Mode: "trusted"}, "WrongEndpoint test")
	defer policy.Close()
	for _, candidate := range []string{denied.URL + "/portable.git", redirector.URL + "/portable.git"} {
		_, err := gitsync.RemoteGit(t.Context(), policy, []string{remote, redirector.URL + "/portable.git"},
			candidate, "refs/heads/main", commit, "desired.yaml")
		if err == nil || denied.Count() != 0 {
			t.Fatal("denied recipient saw Git traffic")
		}
	}
	f := newFixture(t, testutil.Options{})
	// Reopen the isolated workspace with the installed, exact repository grant.
	env, _ := createConfigEnvironment(f, "Sandbox")
	f.destination("Orders", newSink(t).URL, nil)
	token := f.c.Post("/tokens", map[string]any{"name": "Git synchronization", "scopes": []string{"*"}}).Want(201).Str("secret")
	ws := f.c.Workspace
	other := *f.c
	other.Workspace = f.c.Post("/workspaces", map[string]string{"name": "Concurrent Git workspace"}).Want(201).Str("id")
	otherToken := other.Post("/tokens", map[string]any{"name": "concurrent git", "scopes": []string{"*"}}).Want(201).Str("secret")
	f.env.Stop()
	server := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) {
		c.GitRepositories = map[string][]string{ws: {remote}, other.Workspace: {remote}}
	}})
	c := server.NewClient().WithToken(token)
	cfg := map[string]string{"repository": remote, "ref": "refs/heads/main", "commit": commit, "path": "desired.yaml"}
	block.Store(true)
	results := make(chan *testutil.Resp, 1)
	go func() { results <- c.Post("/configuration/git", cfg) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first workspace never occupied the installation's Git slot")
	}
	second := server.NewClient().WithToken(otherToken)
	second.Post("/configuration/git", cfg).Want(429)
	second.Get("/workspace").Want(200)
	if received.Load() != 1 {
		t.Fatal("a second workspace reached the receiver while the fetch slot was held")
	}
	unblock()
	var document *testutil.Resp
	select {
	case result := <-results:
		document = result.Want(200)
	case <-time.After(10 * time.Second):
		t.Fatal("approved fetch did not finish")
	}
	if received.Load() != 2 || bytes.Contains(document.Raw, []byte(portableSecret)) || denied.Count() != 0 {
		t.Fatal("managed Git sync crossed the approved source or exposed a canary")
	}
	base := configBase(env)
	input := map[string]any{"document": string(document.Raw)}
	review := reviewedConfig(c, base, input)
	configApplyClient(c, "git").Post(base+"/apply", review).Want(200)
	configApplyClient(c, "stale-git").Post(base+"/apply", review).Want(409)
	// A valid Git commit with a small desired document and one adjacent,
	// highly compressible fixture must fail the expanded-object budget.
	large := git(strings.Repeat("fixture\n", 9<<20), "hash-object", "-w", "--stdin")
	expandingTree := git("100644 blob "+doc+"\tdesired.yaml\n100644 blob "+large+"\tfixture.txt\n", "mktree")
	expandingCommit := git("", "commit-tree", expandingTree, "-m", "oversized portable fixture")
	git("", "update-ref", "refs/heads/expansion", expandingCommit)
	second.Post("/configuration/git", map[string]string{"repository": remote, "ref": "refs/heads/expansion",
		"commit": expandingCommit, "path": "desired.yaml"}).Want(422)
	second.Get("/workspace").Want(200)

}
