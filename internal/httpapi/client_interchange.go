package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const (
	maxPostmanItems         = 100
	maxClientImportDocument = 524288
)

type portableRequest struct {
	api.ClientRequestInput
	URL string `json:"url"`
}

type clientInterchange struct {
	Name      string            `json:"name"`
	Requests  []portableRequest `json:"requests"`
	Variables map[string]any    `json:"variables,omitempty"`
	Losses    []string          `json:"losses"`
}

func curlWords(source string) ([]string, error) {
	var word strings.Builder
	var words []string
	var quote rune
	escape, started := false, false
	for _, ch := range source {
		switch {
		case escape:
			if ch != '\n' {
				word.WriteRune(ch)
				started = true
			}
			escape = false
		case ch == '\\' && quote != '\'':
			escape = true
		case quote != 0:
			if ch == quote {
				quote = 0
			} else if quote == '"' && (ch == '$' || ch == '`') {
				return nil, errors.New("shell expansion is unsupported")
			} else {
				word.WriteRune(ch)
			}
		case ch == '\'' || ch == '"':
			quote, started = ch, true
		case unicode.IsSpace(ch):
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		case strings.ContainsRune(";&|<>`$", ch):
			return nil, errors.New("shell syntax is unsupported")
		default:
			word.WriteRune(ch)
			started = true
		}
	}
	if escape || quote != 0 {
		return nil, errors.New("unterminated shell quoting")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

func parseCurl(c string) (clientInterchange, error) {
	var result clientInterchange
	words, err := curlWords(c)
	if err != nil {
		return result, err
	}
	if len(words) < 2 || words[0] != "curl" {
		return result, errors.New("enter one cURL command")
	}
	r := portableRequest{ClientRequestInput: api.ClientRequestInput{Name: "Imported request", Protocol: "rest"}}
	body := false
	for i := 1; i < len(words); i++ {
		word := words[i]
		switch word {
		case "--globoff", "-g":
		case "-X", "--request", "-H", "--header", "--data-binary", "--data-raw", "--url":
			i++
			if i >= len(words) {
				return result, errors.New("missing cURL option value")
			}
			v := words[i]
			switch word {
			case "-X", "--request":
				r.Method = v
			case "-H", "--header":
				name, value, ok := strings.Cut(v, ":")
				if !ok {
					return result, errors.New("invalid cURL header")
				}
				r.Headers = append(r.Headers, api.Header{Name: name, Value: strings.TrimPrefix(value, " ")})
			case "--data-binary", "--data-raw":
				if body || (word == "--data-binary" && strings.HasPrefix(v, "@")) {
					return result, errors.New("multiple bodies and file reads are unsupported")
				}
				r.Body = v
				body = true
			default:
				if r.URL != "" {
					return result, errors.New("enter exactly one URL")
				}
				r.URL = v
			}
		default:
			if strings.HasPrefix(word, "-") || r.URL != "" {
				return result, errors.New("unsupported cURL option or multiple URLs")
			}
			r.URL = word
		}
	}
	if r.Method == "" {
		r.Method = http.MethodGet
		if body {
			r.Method = http.MethodPost
		}
	}
	result.Name, result.Requests = "Imported cURL", []portableRequest{r}
	return result, nil
}

type postmanEntry struct {
	Name    string          `json:"name"`
	Item    []postmanEntry  `json:"item,omitempty"`
	Event   json.RawMessage `json:"event,omitempty"`
	Request *struct {
		Method string          `json:"method"`
		URL    json.RawMessage `json:"url"`
		Header []struct {
			Key      string `json:"key"`
			Value    string `json:"value"`
			Disabled bool   `json:"disabled,omitempty"`
		} `json:"header,omitempty"`
		Body *struct {
			Mode string `json:"mode"`
			Raw  string `json:"raw,omitempty"`
		} `json:"body,omitempty"`
		Auth json.RawMessage `json:"auth,omitempty"`
	} `json:"request,omitempty"`
}

var postmanVariable = regexp.MustCompile(`\{\{([^{}]{1,128})\}\}`)

func resolvePostmanVariables(text string, values map[string]any) string {
	return postmanVariable.ReplaceAllStringFunc(text, func(token string) string {
		if value, ok := values[token[2:len(token)-2]].(string); ok {
			return value
		}
		return token
	})
}

func parsePostman(collection, environment string) (clientInterchange, error) {
	var result clientInterchange
	var doc struct {
		Info struct {
			Name string `json:"name"`
		} `json:"info"`
		Item        []postmanEntry `json:"item"`
		Event, Auth json.RawMessage
	}
	if err := json.Unmarshal([]byte(collection), &doc); err != nil {
		return result, errors.New("invalid Postman collection")
	}
	result.Name = doc.Info.Name
	if len(doc.Auth) > 0 {
		result.Losses = append(result.Losses, "Collection authentication was omitted. Bind an auth profile after import.")
	}
	if len(doc.Event) > 2 {
		result.Losses = append(result.Losses, "Collection scripts are unsupported and were omitted.")
	}
	var walk func([]postmanEntry, int) error
	walk = func(entries []postmanEntry, depth int) error {
		if depth > 8 {
			return errors.New("Postman folder nesting exceeds the limit")
		}
		for _, entry := range entries {
			if len(result.Requests) >= maxPostmanItems {
				return errors.New("Postman import exceeds 100 requests")
			}
			if len(entry.Event) > 2 {
				result.Losses = append(result.Losses, "Item scripts were omitted for "+entry.Name+".")
			}
			if len(entry.Item) > 0 {
				result.Losses = append(result.Losses, "Folder structure was flattened.")
				if err := walk(entry.Item, depth+1); err != nil {
					return err
				}
			}
			if entry.Request == nil {
				continue
			}
			request := entry.Request
			r := portableRequest{ClientRequestInput: api.ClientRequestInput{Name: entry.Name, Method: request.Method, Protocol: "rest"}}
			if err := json.Unmarshal(request.URL, &r.URL); err != nil {
				var u struct {
					Raw string `json:"raw"`
				}
				if err := json.Unmarshal(request.URL, &u); err != nil {
					return errors.New("invalid Postman request URL")
				}
				r.URL = u.Raw
			}
			if len(request.Auth) > 0 {
				result.Losses = append(result.Losses, "Request authentication was omitted for "+entry.Name+".")
			}
			for _, h := range request.Header {
				if !h.Disabled {
					r.Headers = append(r.Headers, api.Header{Name: h.Key, Value: h.Value})
				}
			}
			if request.Body != nil {
				if request.Body.Mode == "raw" {
					r.Body = request.Body.Raw
				} else {
					result.Losses = append(result.Losses, "Unsupported request body format for "+entry.Name+".")
					continue
				}
			}
			result.Requests = append(result.Requests, r)
		}
		return nil
	}
	if err := walk(doc.Item, 0); err != nil {
		return result, err
	}
	if environment != "" {
		_, values, losses, err := parsePostmanEnvironment(environment)
		if err != nil {
			return result, err
		}
		result.Variables = values
		result.Losses = append(result.Losses, losses...)
	}
	for i := range result.Requests {
		r := &result.Requests[i]
		r.URL = resolvePostmanVariables(r.URL, result.Variables)
		r.Body = resolvePostmanVariables(r.Body, result.Variables)
		for j := range r.Headers {
			r.Headers[j].Value = resolvePostmanVariables(r.Headers[j].Value, result.Variables)
		}
	}
	if len(result.Variables) != 0 {
		result.Losses = append(result.Losses, "Environment substitutions were resolved into the reviewed request literals.")
	}
	return result, nil
}

type postmanEnvironmentVariable struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Enabled *bool  `json:"enabled,omitempty"`
	Type    string `json:"type,omitempty"`
}

type postmanEnvironment struct {
	Name   string                       `json:"name"`
	Values []postmanEnvironmentVariable `json:"values"`
}

func parsePostmanEnvironment(document string) (string, map[string]any, []string, error) {
	var env postmanEnvironment
	if err := json.Unmarshal([]byte(document), &env); err != nil || len(env.Values) > 100 {
		return "", nil, nil, errors.New("invalid or oversized Postman environment")
	}
	values := make(map[string]any, len(env.Values))
	losses := []string{}
	for _, value := range env.Values {
		switch {
		case value.Type == "secret" || delivery.IsSensitiveHeader(value.Key):
			losses = append(losses, "A secret variable was omitted.")
		case value.Enabled != nil && !*value.Enabled:
			losses = append(losses, "A disabled variable was omitted.")
		case value.Key == "" || len(value.Key) > 128:
			return "", nil, nil, errors.New("invalid Postman environment variable name")
		default:
			if _, exists := values[value.Key]; exists {
				return "", nil, nil, errors.New("duplicate Postman environment variable")
			}
			values[value.Key] = value.Value
		}
	}
	if _, err := schema.EncodeFormat("json", values); err != nil {
		return "", nil, nil, err
	}
	return strings.TrimSpace(env.Name), values, losses, nil
}

type postmanExport struct {
	Document string   `json:"document"`
	Losses   []string `json:"losses"`
}

func (s *Server) registerPostmanEnvironments() {
	admin := perm(api.RoleAdmin, "workspace:admin")
	type postmanEnvironmentImportIn struct {
		Body struct {
			Document string `json:"document" maxLength:"131072"`
			Reviewed bool   `json:"reviewed"`
		}
	}
	type postmanEnvironmentImported struct {
		Environment store.Environment `json:"environment"`
		Losses      []string          `json:"losses"`
	}
	regAtomic(s, http.MethodPost, "/environments/import-postman", "import-postman-environment", clientTag, "Import reviewed Postman environment variables", admin,
		func(ctx context.Context, in *postmanEnvironmentImportIn) (*Out[postmanEnvironmentImported], error) {
			if !in.Body.Reviewed {
				return nil, errForbidden("Review environment literals before import.")
			}
			name, variables, losses, err := parsePostmanEnvironment(in.Body.Document)
			if err != nil {
				return nil, errInvalid("document", err.Error())
			}
			if name == "" || len(name) > 100 {
				return nil, errInvalid("document", "Enter a bounded environment name.")
			}
			ws := mustPrincipal(ctx).WorkspaceID
			env, err := s.store.CreateEnvironment(ctx, ws, name)
			if err != nil {
				return nil, s.mapStoreErr(err, "environment")
			}
			env, err = s.store.UpdateClientEnvironment(ctx, ws, env.ID, env.ClientVariablesRevision, variables)
			if err != nil {
				return nil, s.mapStoreErr(err, "environment variables")
			}
			if err := s.audit(ctx, "environment.postman_import", "environment", env.ID, nil); err != nil {
				return nil, err
			}
			return out(postmanEnvironmentImported{Environment: *env, Losses: losses}), nil
		}, status(http.StatusCreated), maxBody(800<<10))
	type postmanEnvironmentExportIn struct {
		IDIn
		Body struct {
			Revision int64 `json:"revision" minimum:"1"`
			Reviewed bool  `json:"reviewed"`
		}
	}
	reg(s, http.MethodPost, "/environments/{id}/export-postman", "export-postman-environment", clientTag, "Export reviewed Postman environment variables", admin,
		func(ctx context.Context, in *postmanEnvironmentExportIn) (*Out[postmanExport], error) {
			if !in.Body.Reviewed {
				return nil, errForbidden("Review environment literals before export.")
			}
			env, err := s.store.ClientEnvironment(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "environment")
			}
			if env.ClientVariablesRevision != in.Body.Revision {
				return nil, errConflict("precondition_failed", "Review the current environment revision.")
			}
			result := postmanExport{Losses: []string{}}
			document := postmanEnvironment{Name: env.Name, Values: []postmanEnvironmentVariable{}}
			for _, key := range slices.Sorted(maps.Keys(env.ClientVariables)) {
				value, ok := env.ClientVariables[key].(string)
				if !ok || delivery.IsSensitiveHeader(key) {
					result.Losses = append(result.Losses, "A non-string or sensitive variable was omitted.")
					continue
				}
				document.Values = append(document.Values, postmanEnvironmentVariable{Key: key, Value: value, Type: "default"})
			}
			encoded, err := json.Marshal(document)
			if err != nil {
				return nil, err
			}
			if err := s.audit(ctx, "environment.postman_export", "environment", env.ID, map[string]any{"revision": env.ClientVariablesRevision}); err != nil {
				return nil, err
			}
			result.Document = string(encoded)
			return out(result), nil
		})
}

func (s *Server) registerClientInterchange() {
	s.registerPostmanEnvironments()
	type importIn struct {
		Body struct {
			Format       string            `json:"format" enum:"curl,postman"`
			Document     string            `json:"document" maxLength:"524288"`
			Environment  string            `json:"environment,omitempty" maxLength:"131072"`
			Destinations map[string]string `json:"destinations" doc:"Reviewed request URLs mapped to existing destination identifiers."`
			Reviewed     bool              `json:"reviewed"`
		}
	}
	type imported struct {
		Collection api.ClientCollection          `json:"collection"`
		Requests   []api.ClientRequestDefinition `json:"requests"`
		Losses     []string                      `json:"losses"`
	}
	regAtomic(s, http.MethodPost, "/http-client/import", "import-client-collection", clientTag, "Import reviewed requests into a collection", perm(api.RoleMember, "http-client:write"),
		func(ctx context.Context, in *importIn) (*Out[imported], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("destinations:read") || !in.Body.Reviewed {
				return nil, errForbidden("Import requires destination access and review of request literals.")
			}
			var value clientInterchange
			var err error
			switch in.Body.Format {
			case "curl":
				value, err = parseCurl(in.Body.Document)
			case "postman":
				value, err = parsePostman(in.Body.Document, in.Body.Environment)
			}
			if err != nil {
				return nil, errInvalid("document", err.Error())
			}
			value.Name = strings.TrimSpace(value.Name)
			if len(value.Requests) == 0 || len(value.Name) == 0 || len(value.Name) > 100 {
				return nil, errInvalid("document", "Enter a collection name and at least one supported request.")
			}
			result := imported{Losses: append([]string{}, value.Losses...)}
			for i := range value.Requests {
				r := &value.Requests[i]
				u, err := s.outbound.Policy().CheckURL(r.URL)
				if err != nil {
					return nil, errInvalid("document", "A request URL is denied or unresolved.")
				}
				dest := in.Body.Destinations[r.URL]
				if dest == "" {
					return nil, errInvalid("destinations", "Map every request URL to a reviewed destination.")
				}
				d, err := s.store.GetDestination(ctx, p.WorkspaceID, dest, true)
				if err != nil || d.URL != u.String() {
					return nil, errInvalid("destinations", "The saved destination does not match the imported request URL.")
				}
				r.DestinationID = dest
				for j := len(r.Headers) - 1; j >= 0; j-- {
					if delivery.IsSensitiveHeader(r.Headers[j].Name) {
						r.Headers = append(r.Headers[:j], r.Headers[j+1:]...)
						result.Losses = append(result.Losses, "A credential header was omitted.")
					}
				}
				if err := validateClientRequest(&r.ClientRequestInput); err != nil {
					return nil, err
				}
			}
			col, err := s.store.CreateClientCollection(ctx, p.WorkspaceID, value.Name)
			if err != nil {
				return nil, err
			}
			result.Collection = *col
			for _, r := range value.Requests {
				saved, err := s.store.SaveClientRequest(ctx, p.WorkspaceID, "", col.ID, 0, r.ClientRequestInput)
				if err != nil {
					return nil, err
				}
				result.Requests = append(result.Requests, *saved)
			}
			if err := s.audit(ctx, "http_client.import", "client_collection", col.ID, nil); err != nil {
				return nil, err
			}
			return out(result), nil
		}, status(http.StatusCreated), maxBody(2<<20))
	s.registerClientExports()
}

type clientExportBinding struct {
	Request             api.ClientRequestDefinition `json:"request"`
	DestinationRevision int64                       `json:"destination_revision"`
	URL                 string                      `json:"url"`
}

type clientExportReview struct {
	Fingerprint string                `json:"fingerprint"`
	Items       []clientExportBinding `json:"items"`
}

func exportReview(collection string, items []store.ClientExportItem) clientExportReview {
	review := clientExportReview{Items: make([]clientExportBinding, 0, len(items))}
	var binding strings.Builder
	binding.WriteString(collection)
	for _, item := range items {
		r := item.Request()
		review.Items = append(review.Items, clientExportBinding{r, item.DestinationRevision, item.URL})
		fmt.Fprintf(&binding, "\n%s:%d:%s:%d", r.ID, r.Revision, r.DestinationID, item.DestinationRevision)
	}
	review.Fingerprint = digest([]byte(binding.String()))
	return review
}

func portableLiteral(r api.ClientRequestDefinition, url string) bool {
	if r.Protocol != "rest" || r.Mapping != nil || strings.Contains(r.Body, "{{") || strings.Contains(url, "{{") || len(r.Variables) > 0 || r.EnvironmentID != "" {
		return false
	}
	for _, header := range r.Headers {
		if strings.Contains(header.Value, "{{") {
			return false
		}
	}
	return true
}

func postmanCollection(name string, items []store.ClientExportItem) (postmanExport, error) {
	result := postmanExport{Losses: []string{}}
	type document struct {
		Info  map[string]string `json:"info"`
		Items []json.RawMessage `json:"item"`
	}
	collection := document{
		Info:  map[string]string{"name": name, "schema": "https://schema.getpostman.com/json/collection/v2.1.0/collection.json"},
		Items: make([]json.RawMessage, 0, min(len(items), maxPostmanItems)),
	}
	empty, err := json.Marshal(collection)
	if err != nil {
		return result, err
	}
	size := len(empty)
	for _, item := range items {
		r := item.Request()
		if r.Mapping != nil {
			result.Losses = append(result.Losses, "Request "+r.Name+" was omitted because its body requires a pinned mapping.")
			continue
		}
		if !portableLiteral(r, item.URL) {
			result.Losses = append(result.Losses, "Request "+r.Name+" was omitted because it uses an unsupported protocol, environment or template.")
			continue
		}
		headers := make([]map[string]string, 0, len(r.Headers))
		for _, h := range r.Headers {
			headers = append(headers, map[string]string{"key": h.Name, "value": h.Value})
		}
		request := map[string]any{"method": r.Method, "url": item.URL, "header": headers}
		if r.Body != "" {
			request["body"] = map[string]any{"mode": "raw", "raw": r.Body}
		}
		encoded, err := json.Marshal(map[string]any{"name": r.Name, "request": request})
		if err != nil {
			return result, err
		}
		if len(collection.Items) >= maxPostmanItems || size+len(encoded)+1 > maxClientImportDocument {
			result.Losses = append(result.Losses, "Request "+r.Name+" was omitted to keep the collection within import limits.")
			continue
		}
		if r.ProfileID != "" || item.AuthType != "none" {
			result.Losses = append(result.Losses, "The auth binding was omitted for "+r.Name+".")
		}
		collection.Items = append(collection.Items, encoded)
		size += len(encoded) + 1
	}
	raw, err := json.Marshal(collection)
	result.Document = string(raw)
	return result, err
}

func canReviewClientExport(p *auth.Principal) bool {
	return p.HasScope("http-client:read") && p.HasScope("destinations:read")
}

func (s *Server) registerClientExports() {
	member := perm(api.RoleMember, "http-client:write")
	regRead(s, http.MethodGet, "/http-client/collections/{id}/export-review", "review-client-collection-export", clientTag, "Read exact saved definitions and receiver bindings for export review", member,
		func(ctx context.Context, in *IDIn) (*Out[clientExportReview], error) {
			p := mustPrincipal(ctx)
			if !canReviewClientExport(p) {
				return nil, errForbidden("Export requires request and destination access.")
			}
			_, items, err := s.store.ClientExportItems(ctx, p.WorkspaceID, in.ID, "")
			if err != nil {
				return nil, s.mapStoreErr(err, "collection")
			}
			return out(exportReview(in.ID, items)), nil
		})
	type collectionExportIn struct {
		IDIn
		Body struct {
			Fingerprint string `json:"fingerprint" minLength:"64" maxLength:"64"`
			Reviewed    bool   `json:"reviewed"`
		}
	}
	reg(s, http.MethodPost, "/http-client/collections/{id}/export", "export-client-collection", clientTag, "Export a reviewed Postman collection", member,
		func(ctx context.Context, in *collectionExportIn) (*Out[postmanExport], error) {
			p := mustPrincipal(ctx)
			if !canReviewClientExport(p) || !in.Body.Reviewed {
				return nil, errForbidden("Export requires request and destination access and review of saved literals.")
			}
			name, items, err := s.store.ClientExportItems(ctx, p.WorkspaceID, in.ID, "")
			if err != nil {
				return nil, s.mapStoreErr(err, "collection")
			}
			review := exportReview(in.ID, items)
			if review.Fingerprint != in.Body.Fingerprint {
				return nil, errConflict("precondition_failed", "Review the current request and destination revisions.")
			}
			result, err := postmanCollection(name, items)
			if err != nil {
				return nil, err
			}
			if err := s.audit(ctx, "http_client.export", "client_collection", in.ID, map[string]any{"fingerprint": review.Fingerprint, "requests": len(items)}); err != nil {
				return nil, err
			}
			return out(result), nil
		})
	type exportIn struct {
		IDIn
		Body struct {
			Revision            int64  `json:"revision" minimum:"1"`
			DestinationRevision int64  `json:"destination_revision" minimum:"1"`
			Format              string `json:"format" enum:"curl,postman"`
			Reviewed            bool   `json:"reviewed"`
		}
	}
	reg(s, http.MethodPost, "/http-client/requests/{id}/export", "export-client-request", clientTag, "Export a reviewed request and receiver revision", member,
		func(ctx context.Context, in *exportIn) (*Out[postmanExport], error) {
			p := mustPrincipal(ctx)
			if !canReviewClientExport(p) || !in.Body.Reviewed {
				return nil, errForbidden("Export requires request and destination access and review of saved literals.")
			}
			_, items, err := s.store.ClientExportItems(ctx, p.WorkspaceID, "", in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "request")
			}
			item := items[0]
			r := item.Request()
			if r.Revision != in.Body.Revision || item.DestinationRevision != in.Body.DestinationRevision {
				return nil, errConflict("precondition_failed", "Review the current request and destination revisions.")
			}
			if r.Mapping != nil {
				return nil, errInvalid("format", "Portable export does not support pinned body mappings.")
			}
			if !portableLiteral(r, item.URL) {
				return nil, errInvalid("format", "Portable export requires a REST request with reviewed literals.")
			}
			var result postmanExport
			if in.Body.Format == "curl" {
				result.Losses = []string{}
				if r.ProfileID != "" || item.AuthType != "none" {
					result.Losses = append(result.Losses, "The auth binding was omitted.")
				}
				var b strings.Builder
				b.WriteString("curl --globoff -X " + shellQuote(r.Method))
				for _, h := range r.Headers {
					b.WriteString(" -H " + shellQuote(h.Name+": "+h.Value))
				}
				if r.Body != "" {
					b.WriteString(" --data-raw " + shellQuote(r.Body))
				}
				b.WriteString(" " + shellQuote(item.URL))
				result.Document = b.String()
			} else {
				result, err = postmanCollection(r.Name, items)
				if err != nil {
					return nil, err
				}
			}
			if err := s.audit(ctx, "http_client.export", "client_request", r.ID, map[string]any{"revision": r.Revision,
				"destination_revision": item.DestinationRevision, "origin": outbound.OriginOf(item.URL)}); err != nil {
				return nil, err
			}
			return out(result), nil
		})
}
