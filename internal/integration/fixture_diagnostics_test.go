package integration

import (
	"bytes"
	"os"
	"os/exec"
	"testing"
)

func TestCredentialFixtureFailureDiagnostics(t *testing.T) {
	const canary = "private-test-value-for-diagnostics"
	mode := os.Getenv("WE_TEST_DIAGNOSTIC_CASE")
	switch mode {
	case "token":
		issuedToken(t, map[string]any{"secret": canary, "prefix": canary})
	case "redaction":
		requireMaskedCredential(t, []byte(canary), canary)
	default:
		for _, tc := range []struct{ mode, reason string }{{"token", "issued token has an invalid secret"}, {"redaction", "credential must be masked"}} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestCredentialFixtureFailureDiagnostics$", "-test.v")
			cmd.Env = append(os.Environ(), "WE_TEST_DIAGNOSTIC_CASE="+tc.mode)
			out, err := cmd.CombinedOutput()
			if err == nil || !bytes.Contains(out, []byte(tc.reason)) || bytes.Contains(out, []byte(canary)) {
				t.Fatal("credential assertion failed to give a sanitized diagnostic")
			}
		}
	}
}
