package testkit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const SuiteCasesLimit = 32
const SuiteSnapshotBytes = 8192

var suiteName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,59}$`)

type SuiteProgram struct {
	Body    *rules.Expression
	Assert  *rules.Expression
	Extract []rules.PathSegment
}

func CompileSuite(def api.TestSuiteDefinition) ([]SuiteProgram, error) {
	if len(def.Cases) < 1 || len(def.Cases) > 16 || len(def.Rows) > 16 || len(def.Cases)*max(1, len(def.Rows)) > SuiteCasesLimit {
		return nil, errors.New("a suite can run up to 32 cases across its parameter rows")
	}
	seen := map[string]bool{}
	for _, row := range def.Rows {
		if !suiteName.MatchString(row.Name) || seen[row.Name] {
			return nil, errors.New("parameter rows need distinct names beginning with a letter")
		}
		seen[row.Name] = true
		if _, err := schema.EncodeFormat("json", row.Values); err != nil {
			return nil, errors.New("a parameter row exceeds the JSON limits")
		}
	}
	if _, err := schema.EncodeFormat("json", def.Fixture); err != nil {
		return nil, errors.New("the shared fixture exceeds the JSON limits")
	}
	clear(seen)
	compiled := make([]SuiteProgram, 0, len(def.Cases))
	for _, c := range def.Cases {
		if !suiteName.MatchString(c.Name) || seen[c.Name] || !ids.Valid(c.TestCaseID) || c.FixtureID != "" && !ids.Valid(c.FixtureID) {
			return nil, errors.New("cases need distinct names beginning with a letter and a valid saved case")
		}
		seen[c.Name] = true
		var p SuiteProgram
		var err error
		if c.Body != "" {
			p.Body, err = rules.CompileExpression(c.Body, false)
			if err != nil {
				return nil, fmt.Errorf("case %s body: %w", c.Name, err)
			}
		}
		if c.Assert != "" {
			p.Assert, err = rules.CompileExpression(c.Assert, true)
			if err != nil {
				return nil, fmt.Errorf("case %s assertion: %w", c.Name, err)
			}
		}
		if c.Extract != "" {
			p.Extract, err = rules.ParsePath(c.Extract)
			if err != nil {
				return nil, fmt.Errorf("case %s needs a valid JSON path", c.Name)
			}
		}
		compiled = append(compiled, p)
	}
	return compiled, nil
}

// SuiteVars expose only the caller's explicit fixtures and approved results.
func SuiteVars(pinned map[string]any) map[string]any {
	in := &rules.Input{Pinned: pinned}
	return in.Vars()
}

func SuiteBody(ctx context.Context, expr *rules.Expression, pinned map[string]any) (string, error) {
	value, err := expr.Eval(ctx, SuiteVars(pinned))
	if err != nil {
		return "", err
	}
	return schema.EncodeFormat("json", value)
}

func CanonicalSuiteSnapshot(run *api.TestRun) (document, sha string, ok bool) {
	if run == nil || run.ResponseProtected || run.Response == nil || run.Response.Body.Truncated || run.Response.Body.Encoding != "utf8" {
		return "", "", false
	}
	data, err := schema.DecodeFormat("json", []byte(run.Response.Body.Data))
	if err != nil {
		return "", "", false
	}
	canonical, err := schema.EncodeFormat("json", data)
	if err != nil || len(canonical) > SuiteSnapshotBytes {
		return "", "", false
	}
	hash := sha256.Sum256([]byte(canonical))
	return canonical, hex.EncodeToString(hash[:]), true
}
