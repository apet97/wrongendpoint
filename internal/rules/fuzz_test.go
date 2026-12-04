package rules

import (
	"encoding/json"
	"testing"
)

// FuzzParsePath checks that the path parser never panics, that parsing is bounded, and
// that a parsed path can be applied to arbitrary JSON without panicking.
func FuzzParsePath(f *testing.F) {
	for _, seed := range []string{"$", "$.a.b[0]", "a.b[12].c", "$['x y'].z", "$.a[", "$..", "[0][1]", "$['it\\'s']", "$[\"q\"]", "a.-1", "$.a[99999999999999999999]", ""} {
		f.Add(seed, `{"a":{"b":[{"c":1}]},"x y":{"z":true}}`)
	}
	f.Fuzz(func(t *testing.T, path, doc string) {
		segs, err := ParsePath(path)
		if err != nil {
			return
		}
		if len(segs) > len(path)+1 {
			t.Fatalf("%d segments from a path of %d bytes", len(segs), len(path))
		}
		var root any
		if json.Unmarshal([]byte(doc), &root) != nil {
			return
		}
		Lookup(root, segs)
	})
}
