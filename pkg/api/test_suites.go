package api

import "time"

type TestMatrixRow struct {
	Name   string         `json:"name" minLength:"1" maxLength:"60"`
	Values map[string]any `json:"values,omitempty"`
}

type SuiteCase struct {
	Name       string `json:"name" minLength:"1" maxLength:"60"`
	TestCaseID string `json:"test_case_id" format:"uuid"`
	FixtureID  string `json:"fixture_id,omitempty" format:"uuid" doc:"Named strict mock fixture used to initialize independent state for each matrix row."`
	Body       string `json:"body,omitempty" maxLength:"4096" doc:"Strict CEL yielding a JSON body. Use pinned.fixture, pinned.parameters and pinned.results."`
	Extract    string `json:"extract,omitempty" maxLength:"256" doc:"JSON path to retain from a successful mock fixture result under this case name."`
	Assert     string `json:"assert,omitempty" maxLength:"4096" doc:"Strict CEL Boolean over the authorized response body and pinned inputs."`
	Snapshot   bool   `json:"snapshot,omitempty" doc:"Compare the complete JSON result of a strict mock fixture against its approved snapshot."`
}

type TestSuiteDefinition struct {
	Name      string          `json:"name" minLength:"1" maxLength:"100"`
	ProjectID string          `json:"project_id,omitempty" format:"uuid" doc:"Optional collection of saved cases. All selected cases must belong to it."`
	Cases     []SuiteCase     `json:"cases" minItems:"1" maxItems:"16"`
	Rows      []TestMatrixRow `json:"rows,omitempty" maxItems:"16"`
	Fixture   map[string]any  `json:"fixture,omitempty" doc:"Shared JSON values. Reinitialized for each row."`
}

type TestSuite struct {
	ID       string `json:"id" format:"uuid"`
	Revision int64  `json:"revision"`
	TestSuiteDefinition
}

type SuiteCaseResult struct {
	Row              string  `json:"row"`
	Name             string  `json:"name"`
	TestRunID        *string `json:"test_run_id,omitempty" format:"uuid"`
	Status           string  `json:"status" enum:"passed,failed,error,incomplete"`
	Failure          string  `json:"failure,omitempty"`
	Snapshot         string  `json:"snapshot,omitempty" enum:"match,different,missing,unavailable"`
	SnapshotRevision int64   `json:"snapshot_revision,omitempty"`
	ExpectedSHA256   string  `json:"expected_sha256,omitempty"`
	ActualSHA256     string  `json:"actual_sha256,omitempty"`
}

type TestMatrixRun struct {
	ID        string            `json:"id" format:"uuid"`
	SuiteID   string            `json:"suite_id" format:"uuid"`
	Revision  int64             `json:"revision"`
	Status    string            `json:"status" enum:"running,passed,failed,incomplete"`
	CreatedAt time.Time         `json:"created_at"`
	Total     int               `json:"total"`
	Cases     []SuiteCaseResult `json:"cases"`
}

type SuiteSnapshot struct {
	Row      string `json:"row"`
	Case     string `json:"case"`
	Revision int64  `json:"revision"`
	SHA256   string `json:"sha256"`
	Document string `json:"document" doc:"Approved canonical JSON from a complete authorized fixture response."`
}

type SuiteSnapshotApproval struct {
	RunID            string `json:"run_id" format:"uuid"`
	Row              string `json:"row" minLength:"1" maxLength:"60"`
	Case             string `json:"case" minLength:"1" maxLength:"60"`
	ExpectedRevision int64  `json:"expected_revision" minimum:"0"`
	ObservedSHA256   string `json:"observed_sha256" minLength:"64" maxLength:"64"`
}
