package api

import "time"

// ConnectorAction describes the versioned invocation fields for a protocol.
type ConnectorAction struct {
	ID                 string           `json:"id"`
	Version            int              `json:"version"`
	Label              string           `json:"label"`
	Scope              string           `json:"scope"`
	RequiresCredential bool             `json:"requires_credential"`
	Acknowledgement    string           `json:"acknowledgement"`
	Fields             []ConnectorField `json:"fields"`
}

type ConnectorField struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Required bool   `json:"required" doc:"The input property must be present."`
	MinBytes int    `json:"min_bytes" minimum:"0" doc:"Minimum UTF-8 byte length when present."`
	MaxBytes int    `json:"max_bytes"`
}

type ConnectorBinding struct {
	ID        string     `json:"id" format:"uuid"`
	Name      string     `json:"name"`
	Action    string     `json:"action"`
	Version   int        `json:"version"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

type ConnectorInput struct {
	Payload       *string `json:"payload,omitempty" doc:"UTF-8 body, JSON value, or message as described by the catalog."`
	ObjectKey     *string `json:"object_key,omitempty" maxLength:"1024"`
	DataBase64    *string `json:"data_base64,omitempty"`
	Key           *string `json:"key,omitempty" maxLength:"1024"`
	Subject       *string `json:"subject,omitempty" maxLength:"200"`
	ReplayHeader  *string `json:"idempotency_key,omitempty" maxLength:"200" doc:"HTTP receiver header. It does not authorize another transmission."`
	XReplayHeader *string `json:"x_idempotency_key,omitempty" maxLength:"200"`
}

type ConnectorInvocation struct {
	Action  string         `json:"action" minLength:"1" maxLength:"32"`
	Version int            `json:"version" minimum:"1"`
	Input   ConnectorInput `json:"input"`
}

type ConnectorReceipt struct {
	ID             string    `json:"id" format:"uuid"`
	Generation     string    `json:"generation" format:"uuid"`
	BindingID      string    `json:"binding_id" format:"uuid"`
	Action         string    `json:"action"`
	Version        int       `json:"version"`
	Status         string    `json:"status" enum:"pending,acknowledged,rejected,unroutable,held,cancelled,denied"`
	TransmissionID *string   `json:"transmission_id,omitempty" format:"uuid"`
	CreatedAt      time.Time `json:"created_at"`
}
