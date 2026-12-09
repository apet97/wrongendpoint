package api

type ProxySettings struct {
	Mapping             *MappingReference `json:"mapping,omitempty" doc:"Map the submitted body when the caller authorizes mutation."`
	Name                string            `json:"name" minLength:"1" maxLength:"100"`
	Enabled             bool              `json:"enabled"`
	Method              string            `json:"method" enum:"GET,HEAD,POST,PUT,PATCH,DELETE,OPTIONS"`
	DestinationID       string            `json:"destination_id" format:"uuid"`
	ShadowDestinationID string            `json:"shadow_destination_id,omitempty" format:"uuid"`
	ProfileID           string            `json:"profile_id,omitempty" format:"uuid"`
	RequestHeaders      map[string]string `json:"request_headers,omitempty" maxProperties:"16"`
	RequestBody         *string           `json:"request_body,omitempty" maxLength:"65536"`
	Reply               *ProxyOverride    `json:"reply,omitempty"`
	DelayMs             int               `json:"delay_ms,omitempty" minimum:"0" maximum:"2000"`
	Fault               string            `json:"fault,omitempty" enum:"unavailable"`
}

type ProxyOverride struct {
	Status int    `json:"status" minimum:"200" maximum:"599"`
	Body   string `json:"body" maxLength:"4096"`
}

type ProxyRoute struct {
	ProxySettings
	ID                        string `json:"id" format:"uuid"`
	Revision                  int64  `json:"revision"`
	DestinationRevision       int64  `json:"destination_revision"`
	ShadowDestinationRevision *int64 `json:"shadow_destination_revision,omitempty"`
	ProfileRevision           *int64 `json:"profile_revision,omitempty"`
	URL                       string `json:"url" db:"-"`
}

type ProxyExchange struct {
	ID                string            `json:"id" format:"uuid"`
	RouteID           string            `json:"route_id" format:"uuid"`
	RouteRevision     int64             `json:"route_revision"`
	ParentID          *string           `json:"parent_id,omitempty" format:"uuid"`
	ShadowID          *string           `json:"shadow_id,omitempty" format:"uuid"`
	Operation         ReceiverOperation `json:"operation"`
	UpstreamState     string            `json:"upstream_state" enum:"pending,complete,incomplete,unknown,blocked,expired"`
	ClientState       string            `json:"client_state" enum:"pending,unknown,complete,incomplete,not_applicable"`
	ClientBodyFlushed bool              `json:"client_body_flushed" doc:"The server flushed status and body. HTTP trailer completion may still be unknown."`
	EvidenceAvailable bool              `json:"evidence_available"`
	ClientOutcome     *string           `json:"client_outcome,omitempty" enum:"accepted,raw,override,fault,unavailable,audit_error,cancelled"`
	ShadowState       string            `json:"shadow_state" enum:"not_requested,pending,unknown,blocked,skipped,reserved"`
	MirrorRequested   bool              `json:"mirror_requested"`
}

type ProxyWireResponse struct {
	Status        int      `json:"status"`
	Headers       []Header `json:"headers"`
	Trailers      []Header `json:"trailers"`
	Body          []byte   `json:"body" doc:"Base64-encoded bytes."`
	Truncated     bool     `json:"truncated"`
	Incomplete    bool     `json:"incomplete" doc:"The receiver response ended before its framing or trailers could be verified."`
	OmittedFields int      `json:"omitted_fields"`
	BodyOmitted   bool     `json:"body_omitted" doc:"Observed response bytes withheld by the credential policy."`
}

type ProxyReceipt struct {
	OperationID string `json:"operation_id" format:"uuid"`
}

type ProxyEvidence struct {
	Method             string             `json:"method"`
	URL                string             `json:"url"`
	RequestHeaders     []Header           `json:"request_headers" doc:"Permitted request fields before credential injection."`
	RequestBodyOmitted bool               `json:"request_body_omitted"`
	RequestBody        []byte             `json:"request_body" doc:"Base64-encoded bytes."`
	OmittedFields      int                `json:"omitted_fields"`
	ProfileRevision    *int64             `json:"profile_revision,omitempty"`
	Upstream           *ProxyWireResponse `json:"upstream,omitempty"`
	Client             *ProxyWireResponse `json:"client,omitempty"`
}
