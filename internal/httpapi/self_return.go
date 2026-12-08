package httpapi

import (
	"io"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) handleSelfReturn(w http.ResponseWriter, r *http.Request) {
	info := infoFrom(r.Context())
	scheme := "http"
	if info.Secure {
		scheme = "https"
	}
	ep := r.PathValue("endpoint")
	proof := info.ReturnEnvelope
	if len(proof) != 1 || len(proof[0]) != 52 ||
		s.cfg.SelfReturnEndpoint(scheme+"://"+r.Host+r.URL.RequestURI()) != ep ||
		r.URL.EscapedPath() != config.SelfReturnPath+ep {
		http.NotFound(w, r)
		return
	}
	request := &store.ReturnRequest{Endpoint: ep, Host: strings.ToLower(r.Host), Method: r.Method,
		ContentType: r.Header.Get("Content-Type"), Envelope: proof[0]}
	token, err := s.store.ReturnToken(r.Context(), request)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	maxBody, refusal := s.ingest.Lookup(r.Context(), token, info.IP)
	if refusal != nil {
		w.WriteHeader(refusal.Status)
		return
	}
	request.Body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, int64(maxBody)))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	res := s.ingest.Capture(r.Context(), token, &ingest.Request{Origin: "self_return", Return: request, Method: r.Method,
		Path: "/", WireURI: r.URL.EscapedPath(), Headers: []api.Header{{Name: "Content-Type", Value: request.ContentType}}, Body: request.Body,
		RemoteAddr: info.IP, Host: r.Host, Proto: r.Proto, TLS: info.Secure, RequestID: info.ID})
	if res.Accepted && res.EventID != "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(res.Status)
}
