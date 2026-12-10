package api

import "time"

type NamedTunnel struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Generation int64      `json:"generation"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

type TunnelBinding struct {
	AllowedHeaders []string   `json:"allowed_headers,omitempty"`
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	LocalURL       string     `json:"local_url"`
	Method         string     `json:"method"`
	Action         string     `json:"action"`
	SourceID       string     `json:"source_id"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	SourceRevision *time.Time `json:"source_revision,omitempty"`
}

type TunnelConsent struct {
	AllowedHeaders []string `json:"allowed_headers,omitempty" maxItems:"32"`
	ID             string   `json:"id" format:"uuid"`
	LocalURL       string   `json:"local_url" maxLength:"2048"`
	Method         string   `json:"method" enum:"GET,HEAD,POST,PUT,PATCH,DELETE"`
	Action         string   `json:"action" enum:"execute,mirror,return"`
	SourceID       string   `json:"source_id" format:"uuid"`
}

type TunnelConnect struct {
	Nonce              string          `json:"nonce" pattern:"^we_connect_[a-z2-7]{52}$" doc:"Secret random identity of this logical connection. Reuse it with the same input to recover a lost response."`
	Takeover           bool            `json:"takeover,omitempty" doc:"Explicitly replace a live agent session."`
	ExpectedGeneration int64           `json:"expected_generation,omitempty" minimum:"1"`
	Bindings           []TunnelConsent `json:"bindings" minItems:"1" maxItems:"16"`
}

type TunnelLease struct {
	InstallationGeneration string    `json:"installation_generation" format:"uuid"`
	Token                  string    `json:"token"`
	Generation             int64     `json:"generation" minimum:"1"`
	ExpiresAt              time.Time `json:"expires_at"`
}

type TunnelJob struct {
	ID             string    `json:"id"`
	BindingID      string    `json:"binding_id"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
	AttemptID      *string   `json:"attempt_id,omitempty"`
	ResponseStatus *int      `json:"response_status,omitempty"`
}

type TunnelDispatch struct {
	InstallationGeneration string              `json:"installation_generation" format:"uuid"`
	ExpiresAt              time.Time           `json:"expires_at"`
	ReturnPolicy           *TunnelReturnPolicy `json:"return_policy,omitempty"`
	JobID                  string              `json:"job_id"`
	AttemptID              string              `json:"attempt_id"`
	Generation             int64               `json:"generation"`
	Binding                TunnelConsent       `json:"binding"`
	ReturnEnvelope         string              `json:"return_envelope,omitempty"`
	ContentType            string              `json:"content_type"`
	Headers                []Header            `json:"headers,omitempty"`
	Body                   []byte              `json:"body"`
	Assertions             []Assertion         `json:"assertions,omitempty"`
}

type TunnelReturnPolicy struct {
	Mode         string   `json:"mode" enum:"strict,trusted,local,local-private"`
	AllowCIDRs   []string `json:"allow_cidrs,omitempty"`
	DenyCIDRs    []string `json:"deny_cidrs,omitempty"`
	AllowPorts   []int    `json:"allow_ports,omitempty"`
	RequireHTTPS bool     `json:"require_https"`
	Peers        []string `json:"peers" minItems:"1" maxItems:"128"`
}

type TunnelPoll struct {
	Dispatch *TunnelDispatch `json:"dispatch,omitempty"`
}

type TunnelDispatchCheck struct {
	AttemptID              string `json:"attempt_id" format:"uuid"`
	Generation             int64  `json:"generation" minimum:"1"`
	InstallationGeneration string `json:"installation_generation" format:"uuid"`
}

type TunnelResult struct {
	AttemptID      string `json:"attempt_id" format:"uuid"`
	Generation     int64  `json:"generation" minimum:"1"`
	Outcome        string `json:"outcome" enum:"succeeded,failed,ambiguous,denied"`
	ResponseStatus int    `json:"response_status" minimum:"0" maximum:"599"`
}
