package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/url"

	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/ingest"
	"github.com/wrongendpoint/wrongendpoint/internal/mock"
)

// SpecServer builds a server that is only good for inspecting the registered operations
// and the OpenAPI document. It has no database.
func SpecServer() *Server {
	base, _ := url.Parse("http://localhost:8080")
	cfg := &config.Config{BaseURL: base, IngestBaseURL: base, Demo: true, Registration: "invite", DestinationVerification: "off",
		Outbound: config.OutboundConfig{Mode: "strict"}, MaxBodyBytes: 1 << 20}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ing := ingest.New(cfg, nil, nil, log)
	s := New(Deps{Config: cfg, Log: log, Ingest: ing, Mocks: mock.New(cfg, nil, nil, ing.Usage, log)})
	s.Handler()
	return s
}

// Spec returns the OpenAPI 3.1 document of the API as YAML or indented JSON.
func Spec(asJSON bool) ([]byte, error) {
	s := SpecServer()
	if asJSON {
		raw, err := json.Marshal(s.OpenAPI())
		if err != nil {
			return nil, err
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		out, err := json.MarshalIndent(v, "", "  ")
		return append(out, '\n'), err
	}
	return s.OpenAPI().YAML()
}
