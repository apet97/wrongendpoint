package integration

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestEditableResources(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, _ := f.endpoint(nil)
	d := f.destination("edit", newSink(t).URL, nil)
	r := f.route(ep, []string{d}, nil)
	m := f.c.Post("/mocks", map[string]any{"name": "edit"}).Want(201).Str("id")
	rule := f.c.Post("/mocks/"+m+"/rules", map[string]any{"name": "edit", "path": "/x", "responses": []any{map[string]int{"status": 200}}}).Want(201).Str("id")
	tc := f.c.Post("/test-cases", map[string]any{"name": "edit", "target": map[string]string{"type": "endpoint", "id": ep}, "request": map[string]string{"method": "GET", "path": "/"}, "assertions": []any{}}).Want(201).Str("id")
	project := f.c.Post("/projects", map[string]string{"name": "edit"}).Want(201).Str("id")
	for _, path := range []string{"/routes/" + r, "/test-cases/" + tc, "/mocks/" + m + "/rules/" + rule, "/mocks/" + m, "/destinations/" + d, "/endpoints/" + ep, "/projects/" + project, "/workspace"} {
		t.Run(path, func(t *testing.T) {
			c := *f.c
			c.T = t
			tag := c.Get(path).Want(200).Header.Get("ETag")
			if !strings.HasPrefix(tag, `"`) || !strings.HasSuffix(tag, `"`) {
				t.Fatalf("missing strong ETag: %q", tag)
			}
			for _, bad := range []string{"W/" + tag, `"stale"`} {
				c.Headers = map[string]string{"If-Match": bad}
				got := c.Patch(path, map[string]string{"name": "must-not-win"}).Want(412)
				if got.Header.Get("ETag") != tag || got.Str("code") != "precondition_failed" {
					t.Fatalf("412 lacks current tag or code: %v %s", got.Header, got.Raw)
				}
			}
			c.Headers = map[string]string{"If-Match": `"stale", ` + tag}
			changed := c.Patch(path, map[string]string{"name": "new-name"}).Want(200)
			current := changed.Header.Get("ETag")
			if changed.Str("name") != "new-name" || current == "" || current == tag || current != c.Get(path).Want(200).Header.Get("ETag") {
				t.Fatal("PATCH must return the new representation and its strong ETag")
			}
			del := path
			if path == "/workspace" {
				del += "?confirm=new-name"
			}
			c.Headers["If-Match"] = tag
			stale := c.Delete(del).Want(412)
			if stale.Header.Get("ETag") != current {
				t.Fatalf("stale DELETE: %v", stale.Header)
			}
			c.Get(path).Want(200)
			c.Headers["If-Match"] = current
			if deleted := c.Delete(del).Want(204); deleted.Header.Get("ETag") != current {
				t.Fatal("missing removed version")
			}
		})
	}
}

func TestConcurrentEditsMergeOrReject(t *testing.T) {
	for _, guard := range []bool{false, true} {
		t.Run(fmt.Sprintf("IfMatch=%v", guard), func(t *testing.T) {
			f := newFixture(t, testutil.Options{})
			id, _ := f.endpoint(nil)
			path := "/endpoints/" + id
			before := f.c.Get(path).Want(200)
			tag := before.Header.Get("ETag")
			tx, err := f.env.App.Pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context())
			if _, err = tx.Exec(t.Context(), `SELECT id FROM endpoints WHERE id=$1 FOR UPDATE`, id); err != nil {
				t.Fatal(err)
			}
			results := make(chan int, 2)
			var wg sync.WaitGroup
			for k, v := range map[string]string{"name": "merged-name", "description": "merged-description"} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					c := *f.c
					if guard {
						c.Headers = map[string]string{"If-Match": tag}
					}
					results <- c.Patch(path, map[string]string{k: v}).Status
				}()
			}
			testutil.Eventually(t, 10*time.Second, "both writers waiting for the endpoint row", func() bool {
				var n int
				err := f.env.App.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query ILIKE '%endpoints%'`).Scan(&n)
				return err == nil && n >= 2
			})
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			close(results)
			counts := map[int]int{}
			for code := range results {
				counts[code]++
			}
			got := f.c.Get(path).Want(200)
			if guard {
				if counts[200] != 1 || counts[412] != 1 {
					t.Fatalf("both conditional writers used the same tag: %v", counts)
				}
			} else if counts[200] != 2 || got.Str("name") != "merged-name" || got.Str("description") != "merged-description" {
				t.Fatalf("lost a disjoint edit: %v name=%q description=%q", counts, got.Str("name"), got.Str("description"))
			}
		})
	}
}
