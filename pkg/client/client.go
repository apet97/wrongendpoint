package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/pkg/api"
)

type Error struct {
	Challenge string `json:"challenge,omitempty"`
	Hint      string `json:"hint"`
	DocsURL   string `json:"docs_url"`
	Status    int    `json:"status"`
	Code      string `json:"code"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	RequestID string `json:"request_id"`
	Errors    []struct {
		Message  string `json:"message"`
		Location string `json:"location"`
	} `json:"errors"`
}

func (e *Error) Error() string {
	msg := e.Detail
	if msg == "" {
		msg = e.Title
	}
	for _, d := range e.Errors {
		if d.Location != "" && !strings.Contains(msg, d.Message) {
			msg += " (" + d.Location + ": " + d.Message + ")"
		}
	}
	return fmt.Sprintf("%s [%d %s]", msg, e.Status, e.Code)
}

func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

type approvalKey struct{}

// WithApproval attaches an independently issued nonce to a single mutating request.
func WithApproval(ctx context.Context, nonce string) context.Context {
	return context.WithValue(ctx, approvalKey{}, nonce)
}

type Client struct {
	BaseURL             string
	Token               string
	WorkspaceID         string
	HTTP                *http.Client
	UserAgent           string
	MaxRetries          int
	authorizationScheme string
}

func New(baseURL, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{Timeout: 75 * time.Second}, UserAgent: "wrongendpoint-go", MaxRetries: 2}
}

func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	return c.do(ctx, method, path, query, body, out, "")
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any, idempotencyKey string) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	u := c.BaseURL + "/api/v1" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	retryable := method == http.MethodGet || idempotencyKey != ""
	var lastErr error
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		if c.WorkspaceID != "" {
			req.Header.Set("X-WrongEndpoint-Workspace", c.WorkspaceID)
		}
		req.Header.Set("User-Agent", c.UserAgent)
		if c.Token != "" {
			if c.authorizationScheme != "" {
				req.Header.Set("Authorization", c.authorizationScheme+" "+c.Token)
			} else if nonce, bound := ctx.Value(approvalKey{}).(string); bound && method != http.MethodGet && path != "/replays/preview" {
				req.Header.Set("Authorization", "WE-Approved "+c.Token)
				req.Header.Set("X-WrongEndpoint-Approval", nonce)
			} else {
				req.Header.Set("Authorization", "Bearer "+c.Token)
			}
		}
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}
		resp, err := c.HTTP.Do(req)
		wait := time.Duration(0)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = fmt.Errorf("request to %s failed: %w", c.BaseURL, err)
		} else {
			raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
			resp.Body.Close()
			if rerr != nil {
				lastErr = rerr
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if out == nil || len(raw) == 0 {
					return nil
				}
				if b, ok := out.(*[]byte); ok {
					*b = raw
					return nil
				}
				return json.Unmarshal(raw, out)
			} else {
				apiErr := &Error{Status: resp.StatusCode, Title: http.StatusText(resp.StatusCode)}
				if json.Unmarshal(raw, apiErr) != nil || apiErr.Code == "" {
					apiErr.Code, apiErr.Detail = "http_error", strings.TrimSpace(string(raw[:min(len(raw), 300)]))
				}
				apiErr.Status = resp.StatusCode
				lastErr = apiErr
				switch resp.StatusCode {
				case 429, 502, 503, 504:
					if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 && s <= 30 {
						wait = time.Duration(s) * time.Second
					}
				default:
					return apiErr
				}
			}
		}
		if !retryable || attempt >= c.MaxRetries {
			return lastErr
		}
		if wait == 0 {
			wait = time.Duration(200*(1<<attempt))*time.Millisecond + time.Duration(rand.IntN(100))*time.Millisecond //nolint:gosec
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, q, nil, out, "")
}

type ListOptions struct {
	Cursor string
	Limit  int
}

func (o ListOptions) values() url.Values {
	q := url.Values{}
	if o.Cursor != "" {
		q.Set("cursor", o.Cursor)
	}
	if o.Limit > 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	return q
}

func set(q url.Values, key, value string) {
	if value != "" {
		q.Set(key, value)
	}
}

func All[T any](ctx context.Context, max int, fetch func(cursor string) (api.Page[T], error)) ([]T, error) {
	var out []T
	cursor := ""
	for {
		page, err := fetch(cursor)
		if err != nil {
			return out, err
		}
		out = append(out, page.Items...)
		if !page.HasMore || page.NextCursor == "" || (max > 0 && len(out) >= max) {
			if max > 0 && len(out) > max {
				out = out[:max]
			}
			return out, nil
		}
		cursor = page.NextCursor
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
	}
}

func (c *Client) Instance(ctx context.Context) (out api.Instance, err error) {
	return out, c.get(ctx, "/instance", nil, &out)
}

func (c *Client) Workspace(ctx context.Context) (out api.Workspace, err error) {
	return out, c.get(ctx, "/workspace", nil, &out)
}

func (c *Client) SetEventEncryption(ctx context.Context, enabled bool) (out api.Workspace, err error) {
	return out, c.Do(ctx, http.MethodPatch, "/workspace", nil, map[string]bool{"encrypt_events": enabled}, &out)
}

func (c *Client) Usage(ctx context.Context) (out api.WorkspaceUsage, err error) {
	return out, c.get(ctx, "/workspace/usage", nil, &out)
}

func (c *Client) Overview(ctx context.Context, window string) (out api.Overview, err error) {
	q := url.Values{}
	set(q, "window", window)
	return out, c.get(ctx, "/metrics/overview", q, &out)
}

func (c *Client) ListEndpoints(ctx context.Context, o ListOptions, includeArchived bool) (out api.Page[api.Endpoint], err error) {
	q := o.values()
	if includeArchived {
		q.Set("include_archived", "true")
	}
	return out, c.get(ctx, "/endpoints", q, &out)
}

func (c *Client) GetEndpoint(ctx context.Context, id string) (out api.Endpoint, err error) {
	return out, c.get(ctx, "/endpoints/"+id, nil, &out)
}

func (c *Client) CreateEndpoint(ctx context.Context, in api.EndpointInput) (out api.Endpoint, err error) {
	return out, c.Do(ctx, http.MethodPost, "/endpoints", nil, in, &out)
}

func (c *Client) UpdateEndpoint(ctx context.Context, id string, in api.EndpointPatch) (out api.Endpoint, err error) {
	return out, c.Do(ctx, http.MethodPatch, "/endpoints/"+id, nil, in, &out)
}

func (c *Client) DeleteEndpoint(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodDelete, "/endpoints/"+id, nil, nil, nil)
}

func (c *Client) Send(ctx context.Context, endpointID string, in api.SendInput) (out api.SendResult, err error) {
	return out, c.Do(ctx, http.MethodPost, "/endpoints/"+endpointID+"/send", nil, in, &out)
}

type EventQuery struct {
	ListOptions
	Wait                                                    int
	EndpointID, MockID, Method, Verification, Search, After string
	Since, Until                                            time.Time
}

func (c *Client) ListEvents(ctx context.Context, f EventQuery) (out api.Page[api.Event], err error) {
	q := f.values()
	set(q, "endpoint_id", f.EndpointID)
	set(q, "mock_id", f.MockID)
	set(q, "method", f.Method)
	set(q, "verification", f.Verification)
	set(q, "q", f.Search)
	set(q, "after", f.After)
	if f.Wait != 0 {
		q.Set("wait", strconv.Itoa(f.Wait))
	}
	if !f.Since.IsZero() {
		q.Set("since", f.Since.UTC().Format(time.RFC3339))
	}
	if !f.Until.IsZero() {
		q.Set("until", f.Until.UTC().Format(time.RFC3339))
	}
	return out, c.get(ctx, "/events", q, &out)
}

func (c *Client) GetEvent(ctx context.Context, id string, reveal bool) (out api.EventDetail, err error) {
	q := url.Values{}
	if reveal {
		q.Set("reveal", "true")
	}
	return out, c.get(ctx, "/events/"+id, q, &out)
}

func (c *Client) ExportStream(ctx context.Context, typ string, query url.Values) (io.ReadCloser, error) {
	if query == nil {
		query = url.Values{}
	}
	query.Set("type", typ)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/export?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("Accept", "application/x-ndjson")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		apiErr := &Error{Status: resp.StatusCode, Title: http.StatusText(resp.StatusCode)}
		if json.Unmarshal(raw, apiErr) != nil || apiErr.Code == "" {
			apiErr.Code, apiErr.Detail = "http_error", strings.TrimSpace(string(raw[:min(len(raw), 300)]))
		}
		return nil, apiErr
	}
	return resp.Body, nil
}

func (c *Client) EventBody(ctx context.Context, id string) ([]byte, error) {
	var raw []byte
	err := c.get(ctx, "/events/"+id+"/body", nil, &raw)
	return raw, err
}

func (c *Client) EventCurl(ctx context.Context, id string, includeSensitive bool, baseURL string) (out api.CurlExport, err error) {
	q := url.Values{}
	if includeSensitive {
		q.Set("include_sensitive", "true")
	}
	set(q, "base_url", baseURL)
	return out, c.get(ctx, "/events/"+id+"/curl", q, &out)
}

func (c *Client) CompareEvents(ctx context.Context, left, right string) (out api.EventComparison, err error) {
	return out, c.get(ctx, "/events/"+left+"/compare/"+right, nil, &out)
}

func (c *Client) DeleteEvent(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodDelete, "/events/"+id, nil, nil, nil)
}

func (c *Client) ListDestinations(ctx context.Context, o ListOptions) (out api.Page[api.Destination], err error) {
	return out, c.get(ctx, "/destinations", o.values(), &out)
}

func (c *Client) GetDestination(ctx context.Context, id string) (out api.Destination, err error) {
	return out, c.get(ctx, "/destinations/"+id, nil, &out)
}

func (c *Client) CreateDestination(ctx context.Context, in api.DestinationInput) (out api.Destination, err error) {
	return out, c.Do(ctx, http.MethodPost, "/destinations", nil, in, &out)
}

func (c *Client) UpdateDestination(ctx context.Context, id string, in api.DestinationPatch) (out api.Destination, err error) {
	return out, c.Do(ctx, http.MethodPatch, "/destinations/"+id, nil, in, &out)
}

func (c *Client) VerifyDestination(ctx context.Context, id string) (out api.DestinationVerification, err error) {
	return out, c.Do(ctx, http.MethodPost, "/destinations/"+id+"/verify", nil, nil, &out)
}

func (c *Client) ListRoutes(ctx context.Context, endpointID string, o ListOptions) (out api.Page[api.Route], err error) {
	q := o.values()
	set(q, "endpoint_id", endpointID)
	return out, c.get(ctx, "/routes", q, &out)
}

func (c *Client) CreateRoute(ctx context.Context, in api.RouteInput) (out api.Route, err error) {
	return out, c.Do(ctx, http.MethodPost, "/routes", nil, in, &out)
}

func (c *Client) DeleteRoute(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodDelete, "/routes/"+id, nil, nil, nil)
}

func (c *Client) PreviewRoute(ctx context.Context, in api.RoutePreviewInput) (out api.RoutePreview, err error) {
	return out, c.Do(ctx, http.MethodPost, "/routes/preview", nil, in, &out)
}

type DeliveryQuery struct {
	ListOptions
	Status, DestinationID, EventID, ReplayID, EndpointID string
}

func (c *Client) ListDeliveries(ctx context.Context, f DeliveryQuery) (out api.Page[api.Delivery], err error) {
	q := f.values()
	set(q, "status", f.Status)
	set(q, "destination_id", f.DestinationID)
	set(q, "event_id", f.EventID)
	set(q, "replay_id", f.ReplayID)
	set(q, "endpoint_id", f.EndpointID)
	return out, c.get(ctx, "/deliveries", q, &out)
}

func (c *Client) Permissions(ctx context.Context) (out api.Permissions, err error) {
	return out, c.get(ctx, "/me/permissions", nil, &out)
}
func (c *Client) EventContext(ctx context.Context, id string) (out api.EventContext, err error) {
	return out, c.get(ctx, "/events/"+url.PathEscape(id)+"/context", nil, &out)
}
func (c *Client) DiagnoseDelivery(ctx context.Context, id string) (out api.Diagnosis, err error) {
	return out, c.get(ctx, "/deliveries/"+url.PathEscape(id)+"/diagnosis", nil, &out)
}
func (c *Client) WaitDelivery(ctx context.Context, id string, seconds int) (out api.DeliveryDetail, err error) {
	return out, c.get(ctx, "/deliveries/"+url.PathEscape(id), url.Values{"wait_for": {"final"}, "wait": {strconv.Itoa(seconds)}}, &out)
}

func (c *Client) GetDelivery(ctx context.Context, id string) (out api.DeliveryDetail, err error) {
	return out, c.get(ctx, "/deliveries/"+id, nil, &out)
}

func (c *Client) RetryDelivery(ctx context.Context, id string) (out api.Delivery, err error) {
	return out, c.Do(ctx, http.MethodPost, "/deliveries/"+id+"/retry", nil, nil, &out)
}

func (c *Client) CancelDelivery(ctx context.Context, id string) (out api.Delivery, err error) {
	return out, c.Do(ctx, http.MethodPost, "/deliveries/"+id+"/cancel", nil, nil, &out)
}

func (c *Client) PreviewReplay(ctx context.Context, in api.ReplayInput) (out api.ReplayPreview, err error) {
	return out, c.Do(ctx, http.MethodPost, "/replays/preview", nil, in, &out)
}

func (c *Client) CreateReplay(ctx context.Context, in api.ReplayInput, idempotencyKey string) (out api.Replay, err error) {
	return out, c.do(ctx, http.MethodPost, "/replays", nil, in, &out, idempotencyKey)
}

func (c *Client) ListReplays(ctx context.Context, o ListOptions) (out api.Page[api.Replay], err error) {
	return out, c.get(ctx, "/replays", o.values(), &out)
}

func (c *Client) ListMocks(ctx context.Context, o ListOptions) (out api.Page[api.Mock], err error) {
	return out, c.get(ctx, "/mocks", o.values(), &out)
}

func (c *Client) GetMock(ctx context.Context, id string) (out api.Mock, err error) {
	return out, c.get(ctx, "/mocks/"+id, nil, &out)
}

func (c *Client) CreateMock(ctx context.Context, in api.MockInput) (out api.Mock, err error) {
	return out, c.Do(ctx, http.MethodPost, "/mocks", nil, in, &out)
}

func (c *Client) DeleteMock(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodDelete, "/mocks/"+id, nil, nil, nil)
}

func (c *Client) ListMockRules(ctx context.Context, mockID string) (out []api.MockRule, err error) {
	return out, c.get(ctx, "/mocks/"+mockID+"/rules", nil, &out)
}

func (c *Client) CreateMockRule(ctx context.Context, mockID string, in api.MockRuleInput) (out api.MockRule, err error) {
	return out, c.Do(ctx, http.MethodPost, "/mocks/"+mockID+"/rules", nil, in, &out)
}

func (c *Client) DeleteMockRule(ctx context.Context, mockID, ruleID string) error {
	return c.Do(ctx, http.MethodDelete, "/mocks/"+mockID+"/rules/"+ruleID, nil, nil, nil)
}

func (c *Client) ImportMockOpenAPI(ctx context.Context, mockID string, in api.MockImportInput) (out api.MockImportResult, err error) {
	return out, c.Do(ctx, http.MethodPost, "/mocks/"+mockID+"/import-openapi", nil, in, &out)
}

func (c *Client) VerifyMock(ctx context.Context, mockID string, in api.MockVerifyInput) (out api.MockVerifyResult, err error) {
	return out, c.Do(ctx, http.MethodPost, "/mocks/"+mockID+"/verify", nil, in, &out)
}

func (c *Client) ResetMock(ctx context.Context, mockID string, deleteRequests bool) error {
	return c.Do(ctx, http.MethodPost, "/mocks/"+mockID+"/reset", nil, map[string]bool{"delete_requests": deleteRequests}, nil)
}

func (c *Client) Templates(ctx context.Context) (out []api.Template, err error) {
	return out, c.get(ctx, "/templates", nil, &out)
}

func (c *Client) ListTestCases(ctx context.Context, o ListOptions) (out api.Page[api.TestCase], err error) {
	return out, c.get(ctx, "/test-cases", o.values(), &out)
}

func (c *Client) GetTestCase(ctx context.Context, id string) (out api.TestCase, err error) {
	return out, c.get(ctx, "/test-cases/"+id, nil, &out)
}

func (c *Client) GetTestCaseRevealed(ctx context.Context, id string) (out api.TestCase, err error) {
	return out, c.get(ctx, "/test-cases/"+id, url.Values{"reveal": {"true"}}, &out)
}

func (c *Client) CreateTestCaseFromEvent(ctx context.Context, eventID string, in api.TestFromEventInput) (out api.TestCase, err error) {
	return out, c.Do(ctx, http.MethodPost, "/events/"+eventID+"/test-case", nil, in, &out)
}

// TestRunRecoveryError carries the operation returned when a saved test result
// is unavailable to the caller. Inspect it with errors.As for reconciliation.
type TestRunRecoveryError struct {
	api.TestRunRecovery
}

func (e *TestRunRecoveryError) Error() string {
	op := e.ReceiverOperation
	return fmt.Sprintf("test result unavailable (receiver operation %s is %s)", op.ID, op.Status)
}

func (c *Client) RunTestCase(ctx context.Context, id, secret string) (api.TestRun, error) {
	var run api.TestRun
	if err := c.Do(ctx, http.MethodPost, "/test-cases/"+id+"/run", nil, map[string]string{"secret": secret}, &run); err != nil {
		return api.TestRun{}, err
	}
	switch run.Status {
	case "passed", "failed", "error":
		return run, nil
	case "":
		op := run.ReceiverOperation
		if run.TestCaseID != nil && strings.EqualFold(*run.TestCaseID, id) && op != nil && op.ID != "" && op.Status != "" {
			return api.TestRun{}, &TestRunRecoveryError{TestRunRecovery: api.TestRunRecovery{TestCaseID: *run.TestCaseID, ReceiverOperation: *op}}
		}
	}
	return api.TestRun{}, errors.New("invalid saved test run response")
}

func (c *Client) RunTestSuite(ctx context.Context, in api.TestSuiteInput) (out api.TestSuiteResult, err error) {
	return out, c.Do(ctx, http.MethodPost, "/test-runs", nil, in, &out)
}

func (c *Client) RunTestMatrix(ctx context.Context, suite string, revision int64, key string) (out api.TestMatrixRun, err error) {
	body := struct {
		Revision int64 `json:"revision"`
	}{Revision: revision}
	err = c.do(ctx, http.MethodPost, "/test-suites/"+url.PathEscape(suite)+"/runs", nil, body, &out, key)
	return
}

func (c *Client) TestMatrix(ctx context.Context, runID string) (out api.TestMatrixRun, err error) {
	return out, c.Do(ctx, http.MethodGet, "/test-suite-runs/"+url.PathEscape(runID), nil, nil, &out)
}

func (c *Client) WaitTestMatrix(ctx context.Context, run api.TestMatrixRun) (api.TestMatrixRun, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for run.Status == "running" {
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-ticker.C:
			next, err := c.TestMatrix(ctx, run.ID)
			if err != nil {
				return run, err
			}
			run = next
		}
	}
	return run, nil
}

func (c *Client) TestSuite(ctx context.Context, suite string, revision int64) (out api.TestSuite, err error) {
	return out, c.Do(ctx, http.MethodGet, "/test-suites/"+url.PathEscape(suite),
		url.Values{"revision": {strconv.FormatInt(revision, 10)}}, nil, &out)
}

func (c *Client) ReportTestRun(ctx context.Context, in api.TestRunReport) (out api.TestRun, err error) {
	return out, c.Do(ctx, http.MethodPost, "/test-runs/report", nil, in, &out)
}

type StreamMessage struct {
	Type string
	ID   string
	Data json.RawMessage
}

func (c *Client) Stream(ctx context.Context, endpointID string, types string, connected func(), fn func(StreamMessage)) error {
	q := url.Values{}
	set(q, "endpoint_id", endpointID)
	set(q, "types", types)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/stream?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", c.UserAgent)
	streamClient := &http.Client{Transport: c.HTTP.Transport}
	resp, err := streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		apiErr := &Error{Status: resp.StatusCode, Title: http.StatusText(resp.StatusCode)}
		if json.Unmarshal(raw, apiErr) != nil || apiErr.Code == "" {
			apiErr.Code = "http_error"
		}
		return apiErr
	}
	if connected != nil {
		connected()
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var msg StreamMessage
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if msg.Type != "" {
				fn(msg)
			}
			msg = StreamMessage{}
		case strings.HasPrefix(line, "event: "):
			msg.Type = line[7:]
		case strings.HasPrefix(line, "id: "):
			msg.ID = line[4:]
		case strings.HasPrefix(line, "data: "):
			msg.Data = append(msg.Data, line[6:]...)
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return ctx.Err()
}

// withCapability isolates a data-plane credential from redirects and the
// caller's ambient account session while retaining the configured transport.
func (c *Client) withCapability(scheme, token string) Client {
	scoped, transportClient := *c, *c.HTTP
	transportClient.Jar = nil
	transportClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	scoped.HTTP, scoped.Token, scoped.authorizationScheme = &transportClient, token, scheme
	return scoped
}
