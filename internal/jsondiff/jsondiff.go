// Package jsondiff computes structural differences between JSON documents.
package jsondiff

import (
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// MaxEntries bounds the size of a diff.
const MaxEntries = 500

// Diff returns the differences between two decoded JSON values. Objects are compared by
// key, arrays by index. truncated is true when the result was cut at MaxEntries.
func Diff(left, right any) (entries []api.DiffEntry, truncated bool) {
	d := &differ{}
	d.walk("$", left, right)
	return d.out, d.truncated
}

type differ struct {
	out       []api.DiffEntry
	truncated bool
}

func (d *differ) add(e api.DiffEntry) {
	if len(d.out) >= MaxEntries {
		d.truncated = true
		return
	}
	d.out = append(d.out, e)
}

var simpleKey = func(k string) bool {
	if k == "" {
		return false
	}
	for i, c := range k {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func childPath(path, key string) string {
	if simpleKey(key) {
		return path + "." + key
	}
	return path + "['" + strings.ReplaceAll(strings.ReplaceAll(key, `\`, `\\`), `'`, `\'`) + "']"
}

func (d *differ) walk(path string, l, r any) {
	if d.truncated {
		return
	}
	lm, lok := l.(map[string]any)
	rm, rok := r.(map[string]any)
	if lok && rok {
		keys := make([]string, 0, len(lm)+len(rm))
		for k := range lm {
			keys = append(keys, k)
		}
		for k := range rm {
			if _, dup := lm[k]; !dup {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			lv, lhas := lm[k]
			rv, rhas := rm[k]
			p := childPath(path, k)
			switch {
			case lhas && !rhas:
				d.add(api.DiffEntry{Path: p, Kind: "removed", Left: lv})
			case !lhas && rhas:
				d.add(api.DiffEntry{Path: p, Kind: "added", Right: rv})
			default:
				d.walk(p, lv, rv)
			}
		}
		return
	}
	la, lok := l.([]any)
	ra, rok := r.([]any)
	if lok && rok {
		n := max(len(la), len(ra))
		for i := 0; i < n; i++ {
			p := path + "[" + strconv.Itoa(i) + "]"
			switch {
			case i >= len(ra):
				d.add(api.DiffEntry{Path: p, Kind: "removed", Left: la[i]})
			case i >= len(la):
				d.add(api.DiffEntry{Path: p, Kind: "added", Right: ra[i]})
			default:
				d.walk(p, la[i], ra[i])
			}
		}
		return
	}
	if !equalScalar(l, r) {
		d.add(api.DiffEntry{Path: path, Kind: "changed", Left: l, Right: r})
	}
}

func equalScalar(l, r any) bool {
	lf, lok := number(l)
	rf, rok := number(r)
	if lok && rok {
		return lf == rf
	}
	return reflect.DeepEqual(l, r)
}

func number(v any) (float64, bool) {
	switch t := v.(type) {
	case int64:
		return float64(t), true
	case float64:
		return t, true
	case int:
		return float64(t), true
	}
	return 0, false
}
