package jsondiff

import (
	"testing"

	"github.com/wrongendpoint/wrongendpoint/internal/rules"
)

func TestDiff(t *testing.T) {
	l, _ := rules.DecodeJSON([]byte(`{"a":1,"b":{"c":[1,2,3],"d":"x"},"gone":true,"same":{"k":[1,{"z":null}]},"weird key":1}`))
	r, _ := rules.DecodeJSON([]byte(`{"a":1.0,"b":{"c":[1,5],"d":"y"},"new":[],"same":{"k":[1,{"z":null}]},"weird key":2}`))
	entries, truncated := Diff(l, r)
	if truncated {
		t.Fatal("unexpected truncation")
	}
	got := map[string]string{}
	for _, e := range entries {
		got[e.Path] = e.Kind
	}
	want := map[string]string{"$.b.c[1]": "changed", "$.b.c[2]": "removed", "$.b.d": "changed", "$.gone": "removed", "$.new": "added", "$['weird key']": "changed"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for p, k := range want {
		if got[p] != k {
			t.Errorf("%s: got %q, want %q", p, got[p], k)
		}
	}
	if e, _ := Diff(l, l); len(e) != 0 {
		t.Fatalf("identical documents must have no differences: %v", e)
	}
	if e, _ := Diff("a", map[string]any{}); len(e) != 1 || e[0].Path != "$" {
		t.Fatalf("type change at root: %v", e)
	}
	big := make([]any, MaxEntries+50)
	if e, tr := Diff(big, []any{}); len(e) != MaxEntries || !tr {
		t.Fatalf("diff must be bounded: %d %v", len(e), tr)
	}
}
