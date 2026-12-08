package cli_test

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/cli"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestCLISavedTestRecovery(t *testing.T) {
	const caseID = "01940000-0000-7000-8000-000000000001"
	const caseName = "saved destination test"
	transmissionID := "01940000-0000-7000-8000-000000000004"
	recovery := api.TestRunRecovery{
		TestCaseID: caseID,
		ReceiverOperation: api.ReceiverOperation{
			ID: "01940000-0000-7000-8000-000000000002", Generation: "01940000-0000-7000-8000-000000000003",
			Action: "destination.test", Status: "held", TransmissionID: &transmissionID,
		},
	}
	testPath := "/api/v1/test-cases/" + caseID
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testPath:
			body = api.TestCase{ID: caseID, Name: caseName, Target: api.TestTarget{Type: "destination"}}
		case r.Method == http.MethodPost && r.URL.Path == testPath+"/run":
			body = recovery
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	defer s.Close()

	for _, format := range []string{"text", "json", "junit"} {
		t.Run(format, func(t *testing.T) {
			var out, diag bytes.Buffer
			code := cli.Run(t.Context(), []string{"--url", s.URL, "--token", "test-token", "test", "run", caseID, "--format", format}, nil, &out, &diag)
			if code != cli.ExitFailure {
				t.Fatalf("exit %d, stdout %s, stderr %s", code, &out, &diag)
			}
			switch format {
			case "text":
				for _, fragment := range []string{"INCOMPLETE", caseName, recovery.ReceiverOperation.ID, "held", "1 incomplete"} {
					if !strings.Contains(out.String(), fragment) {
						t.Errorf("missing %q in %s", fragment, &out)
					}
				}
			case "json":
				var suite api.TestSuiteResult
				if err := json.Unmarshal(out.Bytes(), &suite); err != nil {
					t.Fatal(err)
				}
				if suite.Status != "incomplete" || suite.Total != 1 || suite.Passed != 0 || suite.Failed != 0 || suite.Errors != 0 ||
					len(suite.Runs) != 0 || !reflect.DeepEqual(suite.Recoveries, []api.TestRunRecovery{recovery}) {
					t.Fatalf("unexpected JSON suite: %s", &out)
				}
			case "junit":
				var report struct {
					Tests  int `xml:"tests,attr"`
					Errors int `xml:"errors,attr"`
					Suite  struct {
						Errors int `xml:"errors,attr"`
						Cases  []struct {
							Name  string `xml:"name,attr"`
							Error string `xml:"error"`
						} `xml:"testcase"`
					} `xml:"testsuite"`
				}
				if err := xml.Unmarshal(out.Bytes(), &report); err != nil {
					t.Fatal(err)
				}
				if report.Tests != 1 || report.Errors != 1 || report.Suite.Errors != 1 || len(report.Suite.Cases) != 1 ||
					report.Suite.Cases[0].Name != caseName || !strings.Contains(report.Suite.Cases[0].Error, recovery.ReceiverOperation.ID) ||
					!strings.Contains(report.Suite.Cases[0].Error, "held") {
					t.Fatalf("incomplete case needs a reported JUnit error with recovery details: %s", &out)
				}
			}
		})
	}
}
