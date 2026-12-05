package cli_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/cli"
)

func TestExportStreamValidation(t *testing.T) {
	const data = "{\"id\":1}\n"
	const empty = "{\"kind\":\"end\",\"complete\":true,\"count\":0}\n"
	const one = "{\"kind\":\"end\",\"complete\":true,\"count\":1}\n"
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"empty workspace", empty, true}, {"one event", data + one, true},
		{"truncated", data, false}, {"count mismatch", data + empty, false},
		{"missing count", `{"kind":"end","complete":true}`, false},
		{"explicit failure", `{"kind":"end","complete":false,"count":0}`, false},
		{"malformed JSON", "not json\n" + one, false}, {"null record", "null\n" + one, false},
		{"data after end", one + data, false}, {"duplicate end", empty + empty, false},
		{"error then success", "{\"kind\":\"error\"}\n" + empty, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/export" || r.URL.Query().Get("type") != "events" {
					t.Errorf("unexpected export URL %s", r.URL.RequestURI())
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer s.Close()
			var out, diag bytes.Buffer
			code := cli.Run(t.Context(), []string{"--url", s.URL, "--token", "test-token", "export"}, nil, &out, &diag)
			if tc.valid {
				if code != 0 || out.String() != tc.body {
					t.Fatalf("exit %d, output %q, diagnostics %q", code, out.String(), diag.String())
				}
			} else if code != 1 || !strings.Contains(diag.String(), "incomplete export") {
				t.Fatalf("expected incomplete export, got exit %d: %s", code, diag.String())
			}
		})
	}
}
