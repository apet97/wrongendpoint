// Package configuration defines the credential-free portable configuration format.
package configuration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const MaxDocumentBytes = 64 << 10

var (
	ErrDocument   = errors.New("provide one version 1 document with unique named references and supported fields")
	regexpInteger = regexp.MustCompile(`^(0|-?(1000|[1-9][0-9]{0,2}))$`)
	namePattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 _.-]{0,63}$`)
)

type Document struct {
	Version  int            `json:"version"`
	Profiles []Profile      `json:"auth_profiles"`
	Requests []Request      `json:"http_requests"`
	Mocks    []PortableMock `json:"mocks,omitempty"`
}

type Profile struct {
	Name        string `json:"name"`
	Credential  string `json:"credential"`
	Destination string `json:"destination"`
	Action      string `json:"action"`
}

type Request struct {
	Name        string `json:"name"`
	Destination string `json:"destination"`
	Method      string `json:"method"`
	Profile     string `json:"auth_profile,omitempty"`
}

func Parse(raw string) (Document, error) {
	var out Document
	if len(raw) == 0 || len(raw) > MaxDocumentBytes {
		return out, ErrDocument
	}
	dec := yaml.NewDecoder(strings.NewReader(raw))
	var root, extra yaml.Node
	if dec.Decode(&root) != nil || dec.Decode(&extra) != io.EOF || len(root.Content) != 1 {
		return out, ErrDocument
	}
	if !portableNode(root.Content[0], 0) {
		return out, ErrDocument
	}
	var value any
	if root.Decode(&value) != nil {
		return out, ErrDocument
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return out, ErrDocument
	}
	j := json.NewDecoder(bytes.NewReader(normalized))
	j.DisallowUnknownFields()
	if j.Decode(&out) != nil || !out.Valid() {
		return Document{}, ErrDocument
	}
	out.Sort()
	return out, nil
}

func portableNode(n *yaml.Node, depth int) bool {
	if depth > 8 || n.Anchor != "" || n.Alias != nil {
		return false
	}
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Tag == "!!str" || (n.Tag == "!!int" && regexpInteger.MatchString(n.Value))
	case yaml.MappingNode:
		if n.Tag != "!!map" {
			return false
		}
		keys := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if !portableNode(k, depth+1) || k.Tag != "!!str" || keys[k.Value] || !portableNode(v, depth+1) {
				return false
			}
			keys[k.Value] = true
		}
	case yaml.SequenceNode:
		if n.Tag != "!!seq" || len(n.Content) > 100 {
			return false
		}
		for _, v := range n.Content {
			if !portableNode(v, depth+1) {
				return false
			}
		}
	default:
		return false
	}
	return true
}

func validName(s string) bool { return namePattern.MatchString(s) && strings.TrimSpace(s) == s }

func (d Document) Valid() bool {
	if d.Version != 1 {
		return false
	}
	seen := make(map[string]bool)
	for _, m := range d.Mocks {
		if seen[m.Name] || !m.valid() {
			return false
		}
		seen[m.Name] = true
	}
	profiles := make(map[string]Profile, len(d.Profiles))
	for _, p := range d.Profiles {
		if !validName(p.Name) || !validName(p.Credential) || !validName(p.Destination) || profiles[p.Name].Name != "" ||
			(p.Action != "http_client.run" && p.Action != "destination.test" && p.Action != "proxy.forward") {
			return false
		}
		profiles[p.Name] = p
	}
	requests := make(map[string]bool, len(d.Requests))
	for _, r := range d.Requests {
		if !validName(r.Name) || !validName(r.Destination) || requests[r.Name] ||
			(r.Method != "GET" && r.Method != "HEAD" && r.Method != "OPTIONS") {
			return false
		}
		if r.Profile != "" {
			p := profiles[r.Profile]
			if p.Action != "http_client.run" || p.Destination != r.Destination {
				return false
			}
		}
		requests[r.Name] = true
	}
	return true
}

func (d *Document) Sort() {
	if d.Profiles == nil {
		d.Profiles = []Profile{}
	}
	if d.Requests == nil {
		d.Requests = []Request{}
	}
	for i := range d.Mocks {
		slices.SortFunc(d.Mocks[i].Rules, func(a, b PortableMockRule) int { return strings.Compare(a.Name, b.Name) })
	}
	slices.SortFunc(d.Mocks, func(a, b PortableMock) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(d.Profiles, func(a, b Profile) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(d.Requests, func(a, b Request) int { return strings.Compare(a.Name, b.Name) })
}

func Digest(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err) // Callers supply only typed JSON values.
	}
	return FileSHA256(raw)
}

// FileSHA256 hashes exact file bytes for external plan inputs.
func FileSHA256(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

// CheckLiterals examines decoded scalars, including structured mock examples.
func (d Document) CheckLiterals(protected func(string) bool) bool {
	var contains func(any) bool
	contains = func(value any) bool {
		switch v := value.(type) {
		case string:
			return protected(v)
		case []any:
			return slices.ContainsFunc(v, contains)
		case map[string]any:
			for key, value := range v {
				if protected(key) || contains(value) {
					return true
				}
			}
		}
		return false
	}
	raw, err := json.Marshal(d)
	var decoded any
	if err != nil || json.Unmarshal(raw, &decoded) != nil || contains(decoded) {
		return false
	}
	for _, m := range d.Mocks {
		for _, r := range m.Rules {
			if r.ContentType == "application/json" {
				// The original body is served verbatim. Inspect each decoded
				// key and value, including members a map would overwrite.
				body := json.NewDecoder(strings.NewReader(r.Body))
				body.UseNumber()
				for {
					token, err := body.Token()
					if err == io.EOF {
						break
					}
					if err != nil || contains(token) {
						return false
					}
				}
			}
		}
	}
	return true
}
