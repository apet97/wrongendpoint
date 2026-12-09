package api

import "time"

type ContractInput struct {
	Name     string `json:"name" minLength:"1" maxLength:"100"`
	Document string `json:"document" minLength:"1" maxLength:"262144"`
}

type ContractRevision struct {
	ID               string    `json:"id" format:"uuid"`
	Name             string    `json:"name"`
	Revision         int64     `json:"revision"`
	ApprovedRevision *int64    `json:"approved_revision,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

type ContractBindingInput struct {
	Kind          string `json:"kind" enum:"capture,proxy"`
	SourceID      string `json:"source_id" format:"uuid"`
	AllowUnsigned bool   `json:"allow_unsigned,omitempty"`
}

type ContractFinding struct {
	Operation string          `json:"operation,omitempty"`
	Outcome   string          `json:"outcome" enum:"compatible,violation,indeterminate,evidence_unavailable"`
	Issues    []ContractIssue `json:"issues"`
}

type ContractIssue struct {
	Location string `json:"location"`
	Code     string `json:"code"`
}

type ContractObservation struct {
	ID         string          `json:"id" format:"uuid"`
	Revision   int64           `json:"revision"`
	Source     string          `json:"source" enum:"capture,proxy,consumer"`
	SourceID   string          `json:"source_id" format:"uuid"`
	EvidenceID string          `json:"evidence_id" format:"uuid"`
	Direction  string          `json:"direction" enum:"request,response"`
	Finding    ContractFinding `json:"finding"`
	ObservedAt time.Time       `json:"observed_at"`
}

type ContractCompatibility struct {
	Request  string `json:"request" enum:"compatible,breaking,unknown"`
	Response string `json:"response" enum:"compatible,breaking,unknown"`
}

type ContractProviderInput struct {
	Revision      int64  `json:"revision" minimum:"1"`
	DestinationID string `json:"destination_id" format:"uuid"`
	Method        string `json:"method" enum:"GET,POST"`
	JSON          string `json:"json,omitempty" maxLength:"32768"`
}
