package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/wrongendpoint/wrongendpoint/internal/testutil"
)

// TestTypeScriptSDK runs the SDK's integration tests against a real server.
func TestTypeScriptSDK(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the TypeScript test suite")
	}
	sdkDir, _ := filepath.Abs("../../sdk/typescript")
	if _, err := os.Stat(filepath.Join(sdkDir, "node_modules")); err != nil {
		t.Skip("SDK dependencies are not installed; run `pnpm install`")
	}
	pnpm, err := exec.LookPath("pnpm")
	if err != nil {
		t.Skip("pnpm is not installed")
	}
	f := newFixture(t, testutil.Options{})
	token := f.c.Post("/tokens", map[string]any{"name": "sdk", "scopes": []string{"*"}}).Want(201).Str("secret")
	cmd := exec.Command(pnpm, "exec", "vitest", "run", "test/integration.test.ts")
	cmd.Dir = sdkDir
	cmd.Env = append(os.Environ(), "WRONGENDPOINT_TEST_URL="+f.env.BaseURL, "WRONGENDPOINT_TEST_TOKEN="+token)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("SDK integration tests failed: %v\n%s", err, out)
	}
	t.Logf("%s", out[max(0, len(out)-400):])
}
