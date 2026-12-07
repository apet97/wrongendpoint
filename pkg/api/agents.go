package api

type ValidationResult struct {
	Valid               bool   `json:"valid"`
	OutboundPolicy      string `json:"outbound_policy" enum:"not_applicable,static_checks_passed"`
	CheckedDestinations int    `json:"checked_destinations"`
}

type AttemptEvidence struct {
	Attempt        int    `json:"attempt"`
	Status         string `json:"status"`
	ResponseStatus *int   `json:"response_status,omitempty"`
	ErrorKind      string `json:"error_kind,omitempty"`
}
type NextAction struct {
	OperationID string            `json:"operation_id"`
	Parameters  map[string]string `json:"parameters"`
}
type Diagnosis struct {
	DeliveryID     string            `json:"delivery_id" format:"uuid"`
	Classification string            `json:"classification" enum:"destination_down,timeout,auth_rejected,payload_rejected,rate_limited,blocked_by_policy,transform_error,unverified_destination,paused,circuit_open"`
	Evidence       []AttemptEvidence `json:"attempts" doc:"Most recent attempts first; only status and error kind are included."`
	Paused         bool              `json:"paused"`
	Verified       bool              `json:"verified"`
	CircuitOpen    bool              `json:"circuit_open"`
	NextActions    []NextAction      `json:"next_actions"`
}
type ContextDelivery struct {
	ID            string            `json:"id"`
	DestinationID string            `json:"destination_id"`
	Status        string            `json:"status"`
	Attempts      []AttemptEvidence `json:"attempts"`
}
type EventContext struct {
	EventID            string            `json:"event_id"`
	Method             string            `json:"method"`
	Path               string            `json:"path"`
	Query              string            `json:"query"`
	Headers            []Header          `json:"headers"`
	Body               EventBody         `json:"body"`
	VerificationStatus string            `json:"verification_status"`
	VerificationReason string            `json:"verification_reason"`
	Deliveries         []ContextDelivery `json:"deliveries"`
	RouteIDs           []string          `json:"matching_route_ids" doc:"Routes recorded on the included deliveries, not a re-evaluation of today's rules."`
	Truncated          bool              `json:"truncated"`
	Omitted            []string          `json:"omitted" doc:"Sections omitted because the credentials lack a read scope."`
}
