// Package connectors defines the contract shared by the catalog, validators and
// single-transmission protocol drivers.
package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const MaxPayload = 64 << 10
const Timeout = 8 * time.Second

// Binding is the operator-signed document. The ID is also its single-use
// enrollment nonce. Fields are immutable after enrollment.
type Binding struct {
	api.ConnectorBinding
	Purpose        string `json:"purpose"`
	WorkspaceID    string `json:"workspace_id"`
	Generation     string `json:"generation"`
	Target         string `json:"target"`
	Peer           string `json:"peer"`
	Resource       string `json:"resource,omitempty"`
	Qualifier      string `json:"qualifier,omitempty"`
	Partition      int32  `json:"partition,omitempty"`
	Region         string `json:"region,omitempty"`
	SecretID       string `json:"secret_id,omitempty"`
	SecretRevision int64  `json:"secret_revision,omitempty"`
	EnvironmentID  string `json:"environment_id,omitempty"`
	TargetDigest   string `json:"target_sha256,omitempty"`
}

func (b Binding) Addr() netip.Addr {
	addr, _ := netip.ParseAddr(b.Peer)
	return addr
}

func Digest(raw string) string {
	v := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(v[:])
}

// Status is the bounded public projection. Driver errors and response bytes
// never cross this boundary.
type Status uint8

const (
	Ambiguous Status = iota
	Acknowledged
	Rejected
	Unroutable
)

type Driver struct {
	api.ConnectorAction
	ValidateBinding func(Binding, *outbound.Policy) bool
	// CheckCredential is evaluated on the locked, current secret revision.
	CheckCredential func(Binding, *api.DestinationAuth, *outbound.Policy) bool
	// Prepare does input validation and constructs the one-shot wire operation.
	// It must perform no I/O and return errors with no user or receiver values.
	Prepare func(Binding, api.ConnectorInput) (Send, error)
}

type Send func(context.Context, *outbound.Client, *api.DestinationAuth) Status

func Action(id, label, ack string, fields ...api.ConnectorField) api.ConnectorAction {
	family, _, _ := strings.Cut(id, ".")
	return api.ConnectorAction{ID: id, Version: 1, Label: label, Scope: "connectors:" + family, Acknowledgement: ack, Fields: fields}
}

func Payload(label string, max int) api.ConnectorField {
	return api.ConnectorField{Name: "payload", Label: label, Required: true, MaxBytes: max}
}

func NonemptyPayload(label string, max int) api.ConnectorField {
	field := Payload(label, max)
	field.MinBytes = 1
	return field
}

var ErrInput = errors.New("the input does not match the action or the approved resource")

func InputBytes(d api.ConnectorAction, in api.ConnectorInput) (int, error) {
	values := map[string]*string{
		"payload": in.Payload, "object_key": in.ObjectKey, "data_base64": in.DataBase64,
		"key": in.Key, "subject": in.Subject, "idempotency_key": in.ReplayHeader, "x_idempotency_key": in.XReplayHeader,
	}
	var total int
	for _, field := range d.Fields {
		v := values[field.Name]
		delete(values, field.Name)
		if v == nil {
			if field.Required {
				return 0, ErrInput
			}
			continue
		}
		if len(*v) < field.MinBytes || len(*v) > field.MaxBytes || !utf8.ValidString(*v) {
			return 0, ErrInput
		}
		total += len(*v)
	}
	for _, value := range values {
		if value != nil {
			return 0, ErrInput
		}
	}
	return total, nil
}

func Text(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func Basic(auth *api.DestinationAuth) bool {
	return auth != nil && auth.Type == "basic" && auth.Username != "" && auth.Password != "" &&
		!strings.ContainsAny(auth.Username+auth.Password, "\x00\r\n")
}

func BasicRequired(_ Binding, auth *api.DestinationAuth, _ *outbound.Policy) bool { return Basic(auth) }
func BasicOptional(_ Binding, auth *api.DestinationAuth, _ *outbound.Policy) bool {
	return auth == nil || Basic(auth)
}

func Stream(b Binding, p *outbound.Policy) bool {
	return p.CheckStream(b.Target, b.Addr()) == nil
}

func HTTP(b Binding, p *outbound.Policy) bool {
	return p.CheckPinnedHTTP(b.Target, b.Addr()) == nil
}

func Required(action api.ConnectorAction) api.ConnectorAction {
	action.RequiresCredential = true
	return action
}
