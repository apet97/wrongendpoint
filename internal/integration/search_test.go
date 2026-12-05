package integration

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestSearchAfterEmptyPageAndNewEvents(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, dst := f.endpoint(nil)
	const path = "/events?limit=1&q=formerly-absent"
	if items := f.c.Get(path).Want(200).Items(); len(items) != 0 {
		t.Fatal(items)
	}
	send(t, dst, `{"key":"formerly-absent"}`, nil)
	_, second := send(t, dst, `{"key":"formerly-absent"}`, nil)
	p := f.c.Get(path).Want(200)
	if len(p.Items()) != 1 || p.Items()[0]["id"] != second || p.Map()["has_more"] != true {
		t.Fatal(p.Map())
	}
	var bounded bool
	if err := f.env.App.Pool.QueryRow(context.Background(), `SELECT coalesce('gin_pending_list_limit=128'=ANY(reloptions),false) FROM pg_class WHERE oid='events_search_trgm_idx'::regclass`).Scan(&bounded); err != nil || !bounded {
		t.Fatalf("search index lacks the measured write-buffer budget: bounded=%v err=%v", bounded, err)
	}
}

func TestFilteredSearchAcrossCursorBoundaries(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, target := f.endpoint(nil)
	_, other := f.endpoint(nil)
	var want []string
	_, first := send(t, target, `{}`, nil)
	for i := 0; i < 80; i++ {
		match := i%13 == 0 || i >= 70
		body := `{}`
		if match {
			body = `{"marker":"SCOPE_100%"}`
		}
		dst := target
		if i%5 == 0 {
			dst = other
		}
		code, id := send(t, dst, body, nil)
		if code != 200 {
			t.Fatalf("seed event %d: HTTP %d", i, code)
		}
		if match && dst == target {
			want = append(want, id)
		}
	}
	for _, forward := range []bool{false, true} {
		t.Run(fmt.Sprintf("forward=%v", forward), func(t *testing.T) {
			expect := slices.Clone(want)
			if !forward {
				slices.Reverse(expect)
			}
			q := url.Values{"endpoint_id": {ep}, "method": {"post"}, "source": {"endpoint"}, "accepted": {"true"}, "verification": {"none"}, "q": {"scope_100%"}, "limit": {"3"}}
			if forward {
				q.Set("after", first)
			}
			for len(expect) > 0 {
				r := f.c.Get("/events?" + q.Encode()).Want(200)
				n := min(3, len(expect))
				items := r.Items()
				if len(items) != n {
					t.Fatalf("want page of %d, got %d", n, len(items))
				}
				for i, item := range items {
					if item["id"] != expect[i] {
						t.Fatalf("page item %d: got %v, want %s", i, item["id"], expect[i])
					}
				}
				more := len(expect) > n
				if r.Map()["has_more"] != more {
					t.Fatalf("has_more: got %v, want %v", r.Map()["has_more"], more)
				}
				if more {
					next := r.Str("next_cursor")
					if next != expect[n-1] {
						t.Fatalf("unexpected cursor %s", next)
					}
					if forward {
						q.Set("after", next)
					} else {
						q.Set("cursor", next)
					}
				}
				expect = expect[n:]
			}
		})
	}
}
