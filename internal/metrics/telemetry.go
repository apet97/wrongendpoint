package metrics

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

type Telemetry struct {
	url   string
	role  string
	http  *http.Client
	spans chan traceSpan
}

type traceSpan struct {
	TraceID string `json:"traceId"`
	SpanID  string `json:"spanId"`
	Name    string `json:"name"`
	Kind    int    `json:"kind"`
	Start   int64  `json:"startTimeUnixNano,string"`
	End     int64  `json:"endTimeUnixNano,string"`
}

func NewTelemetry(endpoint, role string, client *http.Client) *Telemetry {
	return &Telemetry{url: endpoint, role: role, http: client, spans: make(chan traceSpan, 256)}
}

// Observe accepts only product-defined names and timing. It never propagates
// request context, baggage, remote error text or resource identities.
func (t *Telemetry) Observe(name string, start time.Time) {
	if t == nil {
		return
	}
	kind := 0
	switch name {
	case "http.request":
		kind = 2
	case "delivery.attempt":
		kind = 3
	default:
		return
	}
	var id [24]byte
	rand.Read(id[:])
	span := traceSpan{TraceID: hex.EncodeToString(id[:16]), SpanID: hex.EncodeToString(id[16:]),
		Name: name, Kind: kind, Start: start.UnixNano(), End: time.Now().UnixNano()}
	select {
	case t.spans <- span:
	default:
	}
}

func (t *Telemetry) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		batch := make([]traceSpan, 0, 64)
		for len(batch) < cap(batch) {
			select {
			case span := <-t.spans:
				batch = append(batch, span)
			default:
				goto drained
			}
		}
	drained:
		if len(batch) > 0 {
			_ = t.export(ctx, batch)
		}
	}
}

func (t *Telemetry) export(ctx context.Context, batch []traceSpan) error {
	attribute := func(key, value string) map[string]any {
		return map[string]any{"key": key, "value": map[string]string{"stringValue": value}}
	}
	resource := map[string]any{"attributes": []any{attribute("service.name", "wrongendpoint"), attribute("wrongendpoint.process.role", t.role)}}
	scope := map[string]any{"scope": map[string]string{"name": "wrongendpoint"}, "spans": batch}
	wire := map[string]any{"resourceSpans": []any{map[string]any{"resource": resource, "scopeSpans": []any{scope}}}}
	raw, err := json.Marshal(wire)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.http.Do(req)
	if err != nil {
		return errors.New("telemetry export unavailable")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != 200 {
		return fmt.Errorf("telemetry collector HTTP %d", resp.StatusCode)
	}
	return nil
}
