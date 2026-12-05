package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/apet97/wrongendpoint/pkg/api"
)

type OperationIndex struct {
	Paths map[string]map[string]struct {
		ID         string `json:"operationId"`
		Summary    string `json:"summary"`
		Parameters []struct {
			Name string `json:"name"`
			In   string `json:"in"`
		} `json:"parameters"`
	} `json:"paths"`
}

func (c *Client) CompactSpec(ctx context.Context) (out OperationIndex, err error) {
	err = c.get(ctx, "/openapi.json", url.Values{"compact": {"true"}}, &out)
	return
}
func (c *Client) AgentGuide(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/llms.txt", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		return "", fmt.Errorf("guide unavailable: HTTP %d", resp.StatusCode)
	}
	const maxBytes = 1 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if len(b) > maxBytes {
		return "", errors.New("guide exceeds 1 MiB")
	}
	return string(b), err
}

func (c *Client) SelectFields(ctx context.Context, collection string, fields []string, query url.Values) (out api.Page[map[string]json.RawMessage], err error) {
	if !slices.Contains([]string{"events", "deliveries", "destinations", "test-cases"}, collection) || len(fields) == 0 {
		return out, errors.New("choose a supported collection and at least one field")
	}
	q := url.Values{}
	for k, v := range query {
		q[k] = slices.Clone(v)
	}
	q.Set("fields", strings.Join(fields, ","))
	err = c.get(ctx, "/"+collection, q, &out)
	if err == nil {
		for _, row := range out.Items {
			for name := range row {
				if !slices.Contains(fields, name) {
					return api.Page[map[string]json.RawMessage]{}, errors.New("server returned an unselected field")
				}
			}
		}
	}
	return
}
func (c *Client) DryRun(ctx context.Context, collection, id string, body any) (out api.ValidationResult, err error) {
	if !slices.Contains([]string{"endpoints", "mocks", "routes", "destinations"}, collection) {
		return out, errors.New("unsupported dry-run collection")
	}
	method, path := "POST", "/"+collection
	if id != "" {
		method = "PATCH"
		path += "/" + url.PathEscape(id)
	}
	template := "/" + collection
	if id != "" {
		template += "/{id}"
	}
	doc, err := c.CompactSpec(ctx)
	if err != nil {
		return
	}
	supported := false
	for _, param := range doc.Paths[template][strings.ToLower(method)].Parameters {
		if param.In == "query" && param.Name == "dry_run" {
			supported = true
			break
		}
	}
	if !supported {
		return out, errors.New("server does not advertise dry_run; no mutation sent")
	}
	err = c.Do(ctx, method, path, url.Values{"dry_run": {"true"}}, body, &out)
	if err == nil && !out.Valid {
		return out, errors.New("server did not return a validation result")
	}
	return
}
