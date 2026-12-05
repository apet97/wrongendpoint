//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

func searchBench(ctx context.Context, a *api, dbURL string, pid int, out, selected string, regular bool) error {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	r := report{Date: time.Now().UTC().Format(time.RFC3339), GoVersion: runtime.Version(), Machine: fmt.Sprintf("%s/%s, %d logical CPUs", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())}
	if err := conn.QueryRow(ctx, "SELECT count(*), current_setting('server_version') FROM events WHERE workspace_id=$1", a.ws).Scan(&r.EventsTotal, &r.Postgres); err != nil {
		return err
	}
	if regular && r.EventsTotal != 21520 {
		return fmt.Errorf("need exactly 21520 events for the regular search fixture; found %d", r.EventsTotal)
	}
	if !regular && r.EventsTotal < 1000000 {
		return fmt.Errorf("need a completed million-event fixture; found %d events", r.EventsTotal)
	}
	for _, workload := range []struct {
		name, term            string
		requests, concurrency int
		more                  bool
	}{
		{"rare", "needle-7f3a9c", 400, 8, false}, {"mid", "midterm-4b1e", 200, 4, true}, {"common", "payment_intent", 100, 4, true},
	} {
		if selected != "all" && selected != workload.name {
			continue
		}
		rows, err := conn.Query(ctx, `SELECT id::text FROM events WHERE workspace_id=$1 AND strpos(search_text,$2)>0 ORDER BY id DESC LIMIT 21`, a.ws, workload.term)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(ids) < 20 || (len(ids) > 20) != workload.more {
			return fmt.Errorf("unexpected fixture for %s: %d matches (limit 21)", workload.term, len(ids))
		}
		path := "/events?limit=20&q=" + workload.term
		var expected json.RawMessage
		if err := a.call("GET", path, nil, &expected); err != nil {
			return err
		}
		var page struct {
			Items   []struct{ ID string }
			HasMore bool `json:"has_more"`
		}
		if err := json.Unmarshal(expected, &page); err != nil {
			return err
		}
		got := make([]string, len(page.Items))
		for i, item := range page.Items {
			got[i] = item.ID
		}
		if !slices.Equal(got, ids[:20]) || page.HasMore != workload.more {
			return fmt.Errorf("incorrect search result for %s", workload.term)
		}
		read := func(int) error {
			var body json.RawMessage
			if err := a.call("GET", path, nil, &body); err != nil {
				return err
			}
			if !bytes.Equal(body, expected) {
				return fmt.Errorf("search results changed")
			}
			return nil
		}
		for i := 0; i < 5; i++ {
			if err := read(i); err != nil {
				return err
			}
		}
		result := drive(workload.term, workload.requests, workload.concurrency, pid, read)
		r.Scenarios = append(r.Scenarios, result)
		fmt.Printf("%s: %d requests, %d errors; p50 %.3f ms, p95 %.3f ms\n", workload.term, result.Requests, result.Errors, result.P50Ms, result.P95Ms)
		if result.Errors != 0 {
			return fmt.Errorf("%d failed searches for %s", result.Errors, workload.term)
		}
	}
	if len(r.Scenarios) == 0 {
		return fmt.Errorf("unknown search workload %q", selected)
	}
	if err := os.MkdirAll(out, 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "search.json"), append(data, '\n'), 0644)
}
