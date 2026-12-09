package schema

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/apet97/wrongendpoint/pkg/api"
)

const (
	compatible = "compatible"
	breaking   = "breaking"
	unknown    = "unknown"
)

func worse(a, b string) string {
	if a == breaking || b == breaking {
		return breaking
	}
	if a == unknown || b == unknown {
		return unknown
	}
	return compatible
}

// CompareCustomerContracts checks old-request ⊆ new-request and
// new-response ⊆ old-response. Only structural subsets are decided here.
func CompareCustomerContracts(old, next *CustomerContract) api.ContractCompatibility {
	result := api.ContractCompatibility{Request: compatible, Response: compatible}
	if old.unresolved || next.unresolved {
		return api.ContractCompatibility{Request: unknown, Response: unknown}
	}
	pairs, complete := compareRouteSelections(old, next)
	if !complete {
		result = api.ContractCompatibility{Request: unknown, Response: unknown}
	}
	for pair, oldPath := range pairs {
		op, newOp := pair.old, pair.next
		if newOp == nil {
			// The new contract no longer selects the old operation (or
			// selects multiple operations with the same specificity).
			result.Request = worse(result.Request, pair.unmatched)
			result.Response = worse(result.Response, pair.unmatched)
			continue
		}
		if op.fields == nil || newOp.fields == nil {
			result.Request = worse(result.Request, unknown)
			result.Response = worse(result.Response, unknown)
			continue
		}
		switch oldPath {
		case unknown:
			result.Request = worse(result.Request, unknown)
		case compatible:
			oldParams, a := comparisonParameters(old, op)
			newParams, b := comparisonParameters(next, newOp)
			if !a || !b {
				result.Request = worse(result.Request, unknown)
			} else {
				result.Request = worse(result.Request, parameterSubset(old, next, oldParams, newParams))
			}
			result.Request = worse(result.Request, bodySubset(old, next, op.fields["requestBody"], newOp.fields["requestBody"]))
		}
		older, a := op.fields["responses"].(object)
		newer, b := newOp.fields["responses"].(object)
		if !a || !b || older["default"] != nil || newer["default"] != nil || !exactStatuses(older) || !exactStatuses(newer) {
			result.Response = worse(result.Response, unknown)
			continue
		}
		for status, newResponse := range newer {
			oldResponse, ok := older[status]
			if !ok {
				result.Response = worse(result.Response, breaking)
				continue
			}
			a, okA := next.resolve(newResponse)
			b, okB := old.resolve(oldResponse)
			if !okA || !okB {
				result.Response = worse(result.Response, unknown)
				continue
			}
			result.Response = worse(result.Response, mediaSubset(next, old, a["content"], b["content"]))
			ah, okA := normalizeResponseHeaders(next, a["headers"])
			bh, okB := normalizeResponseHeaders(old, b["headers"])
			if !okA || !okB {
				result.Response = worse(result.Response, unknown)
			} else {
				result.Response = worse(result.Response, parameterSubset(next, old, ah, bh))
			}
		}
	}
	return result
}

type contractRoutePair struct {
	old, next *contractOperation
	unmatched string
}

// Route selection depends only on equality with literal segments and whether
// a segment is empty. Check one representative per equivalence class, with a
// fixed work budget for contracts whose route patterns form a large product.
func compareRouteSelections(old, next *CustomerContract) (map[contractRoutePair]string, bool) {
	const maxWitnesses = 2048
	type routeGroup struct {
		method   string
		segments int
	}
	groups := map[routeGroup][]map[string]bool{}
	for _, contract := range []*CustomerContract{old, next} {
		for _, op := range contract.operations {
			key := routeGroup{op.method, len(op.segments)}
			if _, ok := groups[key]; !ok {
				groups[key] = make([]map[string]bool, len(op.segments))
			}
			for i, part := range op.segments {
				if isContractParameter(part) {
					continue
				}
				value, err := url.PathUnescape(part)
				if err != nil {
					return nil, false
				}
				if groups[key][i] == nil {
					groups[key][i] = map[string]bool{}
				}
				groups[key][i][value] = true
			}
		}
	}
	pairs := map[contractRoutePair]string{}
	seen := map[string]bool{}
	witnesses := 0
	complete := true
	for i := range old.operations {
		op := &old.operations[i]
		options := make([][]string, len(op.segments))
		for j, part := range op.segments {
			if !isContractParameter(part) {
				options[j] = []string{part}
				continue
			}
			literals := groups[routeGroup{op.method, len(op.segments)}][j]
			other := "_"
			for literals[other] {
				other += "_"
			}
			options[j] = append(options[j], other)
			for literal := range literals {
				if literal != "" {
					options[j] = append(options[j], url.PathEscape(literal))
				}
			}
			slices.Sort(options[j])
		}
		segments := make([]string, len(options))
		var visit func(int) bool
		visit = func(index int) bool {
			if index < len(options) {
				for _, option := range options[index] {
					segments[index] = option
					if !visit(index + 1) {
						return false
					}
				}
				return true
			}
			witnesses++
			if witnesses > maxWitnesses {
				return false
			}
			path := "/" + strings.Join(segments, "/")
			key := op.method + " " + path
			if seen[key] {
				return true
			}
			seen[key] = true
			from, values := old.match(op.method, path)
			if from == nil {
				complete = false
				return true
			}
			to, _ := next.match(op.method, path)
			pair := contractRoutePair{old: from, next: to}
			if to == nil {
				pair.unmatched = breaking
				for _, candidate := range next.operations {
					// Distinguish an ambiguous match from a removed route.
					probe := CustomerContract{operations: []contractOperation{candidate}}
					if matched, _ := probe.match(op.method, path); matched != nil {
						pair.unmatched = unknown
						break
					}
				}
			}
			if _, compared := pairs[pair]; !compared {
				accepted := compatible
				if to != nil {
					accepted = oldPathAcceptance(old, from, to, values)
				}
				pairs[pair] = accepted
			}
			return true
		}
		if !visit(0) {
			// An arbitrary subset of cells cannot establish a proof.
			return nil, false
		}
	}
	return pairs, complete
}

// A shadowing literal can select a path the old template matched but
// rejected through a path-parameter constraint. Only check variables fixed
// by the new route. Representative values for other variables can differ
// from values that an old request actually supplied.
func oldPathAcceptance(c *CustomerContract, from, to *contractOperation, values map[string]string) string {
	var params object
	f := contractCheck{}
	for i, segment := range from.segments {
		if !isContractParameter(segment) || isContractParameter(to.segments[i]) {
			continue
		}
		if params == nil {
			var ok bool
			if params, ok = c.parameters(from); !ok {
				return unknown
			}
		}
		name := segment[1 : len(segment)-1]
		key := "path/" + name
		if def, ok := params[key].(object); ok {
			c.checkParameter(&f, key, "path", def, []string{values[name]})
		}
	}
	if f.unknown {
		return unknown
	}
	if f.violated {
		return "violation"
	}
	return compatible
}

func comparisonParameters(c *CustomerContract, op *contractOperation) (object, bool) {
	params, ok := c.parameters(op)
	if !ok {
		return nil, false
	}
	for i, segment := range op.segments {
		if isContractParameter(segment) {
			key := "path/" + segment[1:len(segment)-1]
			if definition, exists := params[key]; exists {
				params["path/#"+strconv.Itoa(i)] = definition
				delete(params, key)
			}
		}
	}
	return params, true
}

func exactStatuses(m object) bool {
	for k := range m {
		if len(k) != 3 || k[0] < '1' || k[0] > '5' || k[1] < '0' || k[1] > '9' || k[2] < '0' || k[2] > '9' {
			return false
		}
	}
	return true
}

func normalizeResponseHeaders(c *CustomerContract, raw any) (object, bool) {
	headers, _ := raw.(object)
	result := object{}
	for name, value := range headers {
		key := "header/" + strings.ToLower(name)
		if key == "header/content-type" {
			continue
		}
		def, ok := c.resolve(value)
		if !ok || result[key] != nil {
			return nil, false
		}
		result[key] = def
	}
	return result, true
}

func parameterSubset(a, b *CustomerContract, left, right object) string {
	result := compatible
	for key, d := range right {
		target := d.(object)
		source, exists := left[key].(object)
		loc, _, _ := strings.Cut(key, "/")
		targetEncoding, _, _ := b.parameterSerialization(loc, target)
		sourceEncoding, _, _ := a.parameterSerialization(loc, source)
		if targetEncoding == parameterUnsupported || (exists && sourceEncoding == parameterUnsupported) {
			result = worse(result, unknown)
			continue
		}
		if loc != "path" && target["required"] == true && (!exists || source["required"] != true) {
			result = breaking
			continue
		}
		if !exists {
			// An undeclared field was accepted with arbitrary wire values.
			// Prove narrowing using the same validator, or keep it unknown.
			change := unknown
			if loc != "path" {
				for _, sample := range []string{"", "not-a-number", "0", "true", "a"} {
					f := contractCheck{}
					b.checkParameter(&f, key, loc, target, []string{sample})
					if f.violated && !f.unknown {
						change = breaking
						break
					}
				}
			}
			result = worse(result, change)
			continue
		}
		if sourceEncoding != targetEncoding {
			result = worse(result, unknown)
			continue
		}
		result = worse(result, compareShapes(a, b, source["schema"], target["schema"]))
	}
	return result
}

func bodySubset(a, b *CustomerContract, left, right any) string {
	if left == nil && right == nil {
		return compatible
	}
	l, ok := a.resolve(left)
	if left != nil && !ok {
		return unknown
	}
	r, ok := b.resolve(right)
	if right != nil && !ok {
		return unknown
	}
	if right == nil || (r["required"] == true && l["required"] != true) {
		return breaking
	}
	if left == nil {
		return compatible
	}
	return mediaSubset(a, b, l["content"], r["content"])
}

func mediaSubset(a, b *CustomerContract, left, right any) string {
	l, lok := normalizeContractContent(left)
	r, rok := normalizeContractContent(right)
	if !lok || !rok {
		return unknown
	}
	if len(l) == 0 && len(r) > 0 {
		return breaking
	}
	result := compatible
	for _, content := range []object{l, r} {
		for media, definition := range content {
			spec, ok := definition.(object)
			if !ok || len(media) == 0 || media[len(media)-1] == '*' ||
				(spec["schema"] != nil && media != "text/plain" && !contractJSONMedia(media)) {
				return unknown
			}
		}
	}
	for media, from := range l {
		to, ok := r[media]
		if !ok {
			result = breaking
			continue
		}
		f, fok := from.(object)
		t, tok := to.(object)
		if !fok || !tok {
			result = worse(result, unknown)
			continue
		}
		result = worse(result, compareShapes(a, b, f["schema"], t["schema"]))
	}
	return result
}

func compareShapes(a, b *CustomerContract, left, right any) string {
	if left == nil {
		left = object{}
	}
	if right == nil {
		right = object{}
	}
	budget := 1024
	l, ok := a.normalizeSchema(left, 0, &budget)
	if !ok {
		return unknown
	}
	budget = 1024
	r, ok := b.normalizeSchema(right, 0, &budget)
	if !ok {
		return unknown
	}
	return shapeSubset(l, r)
}

func shapeSubset(left, right any) string {
	if reflect.DeepEqual(left, right) || left == false || right == true {
		return compatible
	}
	l, okL := left.(object)
	r, okR := right.(object)
	if !okL || !okR {
		return unknown
	}
	if len(r) == 0 {
		return compatible
	}
	for _, o := range []object{l, r} {
		for k := range o {
			if !slices.Contains([]string{"type", "properties", "required", "additionalProperties", "items", "enum"}, k) {
				return unknown
			}
		}
		if required, ok := o["required"].([]any); ok {
			for _, name := range required {
				if _, valid := name.(string); !valid {
					return unknown
				}
			}
		} else if o["required"] != nil {
			return unknown
		}
		if t := o["type"]; t != nil {
			if _, ok := t.(string); !ok {
				return unknown
			}
		}
		if (o["properties"] != nil || o["required"] != nil || o["additionalProperties"] != nil) && o["type"] != "object" {
			return unknown
		}
		if o["items"] != nil && o["type"] != "array" {
			return unknown
		}
	}
	if r["type"] != nil && l["type"] != r["type"] && !(l["type"] == "integer" && r["type"] == "number") {
		return breaking
	}
	if allowed, ok := r["enum"].([]any); ok {
		values, ok := l["enum"].([]any)
		if !ok {
			return unknown
		}
		for _, v := range values {
			if !slices.ContainsFunc(allowed, func(a any) bool { return sameJSON(v, a) }) {
				return breaking
			}
		}
	}
	result := compatible
	if l["type"] == "object" && r["type"] == "object" {
		lp, _ := l["properties"].(object)
		rp, _ := r["properties"].(object)
		lreq, _ := l["required"].([]any)
		rreq, _ := r["required"].([]any)
		for _, v := range rreq {
			if !slices.Contains(lreq, v) {
				return breaking
			}
		}
		la, ra := l["additionalProperties"], r["additionalProperties"]
		if la == nil {
			la = object{}
		}
		if ra == nil {
			ra = object{}
		}
		for name, v := range lp {
			target, ok := rp[name]
			if !ok {
				target = ra
			}
			if target == false {
				return breaking
			}
			result = worse(result, shapeSubset(v, target))
		}
		for name, v := range rp {
			if _, declared := lp[name]; !declared && la != false {
				result = worse(result, shapeSubset(la, v))
			}
		}
		if la != false && ra == false {
			return breaking
		}
		result = worse(result, shapeSubset(la, ra))
	}
	if l["type"] == "array" && r["items"] != nil {
		if l["items"] == nil {
			return unknown
		}
		result = worse(result, shapeSubset(l["items"], r["items"]))
	}
	return result
}

func sameJSON(a, b any) bool {
	switch l := a.(type) {
	case object:
		r, ok := b.(object)
		return ok && maps.EqualFunc(l, r, sameJSON)
	case []any:
		r, ok := b.([]any)
		return ok && slices.EqualFunc(l, r, sameJSON)
	default:
		if reflect.DeepEqual(a, b) {
			return true
		}
		left, right := contractRational(a), contractRational(b)
		return left != nil && right != nil && left.Cmp(right) == 0
	}
}

func contractRational(v any) *big.Rat {
	switch v.(type) {
	case json.Number, int, int64, uint64, float64:
		raw := fmt.Sprint(v)
		if boundedContractNumber(raw) {
			n, _ := new(big.Rat).SetString(raw)
			return n
		}
	}
	return nil
}
