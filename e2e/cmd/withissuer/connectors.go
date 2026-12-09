package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

type connectorFixture struct {
	listener   net.Listener
	server     *http.Server
	public     ed25519.PublicKey
	base       string
	descriptor string
	generation atomic.Value
	published  bool
}

func startConnectorFixture(path string) (*connectorFixture, error) {
	root := os.Getenv("WE_FIXTURE_OUTPUT_DIR")
	if filepath.Dir(filepath.Dir(path)) != root || !strings.HasPrefix(filepath.Base(filepath.Dir(path)), "playwright-") ||
		filepath.Base(path) != "connectors.json" {
		return nil, errors.New("connector descriptor must be in the allocated Playwright output directory")
	}
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	f := &connectorFixture{listener: listener, public: public, base: "http://" + listener.Addr().String(), descriptor: path}
	var received, empty atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /proof", func(w http.ResponseWriter, r *http.Request) {
		ws := r.URL.Query().Get("workspace")
		generation, ok := f.generation.Load().(string)
		if !ids.Valid(ws) || !ok {
			http.Error(w, "fixture not available", http.StatusBadRequest)
			return
		}
		binding := connectors.Binding{
			ConnectorBinding: api.ConnectorBinding{ID: ids.New(), Name: "Browser test receiver", Action: "http.post", Version: 1, ExpiresAt: time.Now().Add(time.Minute * 15).UTC()},
			Purpose:          "connector.binding", WorkspaceID: ws, Generation: generation, Target: f.base + "/receive", Peer: "127.0.0.1",
		}
		payload, _ := json.Marshal(binding)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string][]byte{"payload": payload, "signature": ed25519.Sign(key, payload)})
	})
	mux.HandleFunc("POST /receive", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32))
		if err != nil || len(b) != 0 && string(b) != "Browser connector test" {
			http.Error(w, "unexpected fixture message", http.StatusBadRequest)
			return
		}
		if len(b) == 0 {
			empty.Add(1)
		}
		received.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /count", func(w http.ResponseWriter, r *http.Request) {
		count := received.Load()
		if r.URL.Query().Has("empty") {
			count = empty.Load()
		}
		_ = json.NewEncoder(w).Encode(count)
	})
	f.server = &http.Server{Handler: mux, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second}
	go func() { _ = f.server.Serve(listener) }()
	return f, nil
}

func (f *connectorFixture) env(allowedPorts ...string) []string {
	_, port, _ := net.SplitHostPort(f.listener.Addr().String())
	return []string{"WE_OUTBOUND_MODE=trusted", "WE_OUTBOUND_ALLOW_PORTS=" + strings.Join(append(allowedPorts, port), ","),
		"WE_DESTINATION_ATTESTATION_KEY=" + base64.StdEncoding.EncodeToString(f.public)}
}

func (f *connectorFixture) publish(ctx context.Context, dbURL string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var generation string
	if err := conn.QueryRow(ctx, `SELECT bootstrap_generation::text FROM execution_cutover`).Scan(&generation); err != nil {
		return err
	}
	f.generation.Store(generation)
	file, err := os.OpenFile(f.descriptor, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	f.published = true
	defer file.Close()
	return json.NewEncoder(file).Encode(f.base)
}

func (f *connectorFixture) close() {
	_ = f.server.Close()
	_ = f.listener.Close()
	if f.published {
		_ = os.Remove(f.descriptor)
	}
}
