package api

import "time"

type ClientCollection struct {
	ID   string `json:"id" format:"uuid"`
	Name string `json:"name"`
}

type ClientRequestInput struct {
	Mapping       *MappingReference `json:"mapping,omitempty" doc:"Map the literal REST body before dispatch."`
	EnvironmentID string            `json:"environment_id,omitempty" format:"uuid"`
	Name          string            `json:"name" minLength:"1" maxLength:"100"`
	DestinationID string            `json:"destination_id" format:"uuid"`
	ProfileID     string            `json:"profile_id,omitempty" format:"uuid"`
	Method        string            `json:"method" enum:"GET,HEAD,POST,PUT,PATCH,DELETE,OPTIONS"`
	Protocol      string            `json:"protocol" enum:"rest,graphql,sse,websocket"`
	Headers       []Header          `json:"headers,omitempty" maxItems:"32"`
	Body          string            `json:"body,omitempty" maxLength:"131072"`
	GraphQLQuery  string            `json:"graphql_query,omitempty" maxLength:"16384"`
	OperationName string            `json:"operation_name,omitempty" maxLength:"128"`
	Variables     map[string]any    `json:"variables,omitempty"`
	Frames        []string          `json:"frames,omitempty" maxItems:"4"`
}

type ClientRequestDefinition struct {
	ID           string `json:"id" format:"uuid"`
	CollectionID string `json:"collection_id" format:"uuid"`
	Revision     int64  `json:"revision"`
	ClientRequestInput
}

type ClientRunInput struct {
	Revision      int64          `json:"revision" minimum:"1"`
	Variables     map[string]any `json:"variables,omitempty"`
	PreviousRunID string         `json:"previous_run_id,omitempty" format:"uuid"`
	FromJSONPath  string         `json:"from_json_path,omitempty" maxLength:"256"`
	IntoVariable  string         `json:"into_variable,omitempty" maxLength:"128"`
}

type ClientRun struct {
	EnvironmentRevision *int64    `json:"environment_revision,omitempty"`
	ID                  string    `json:"id" format:"uuid"`
	RequestID           string    `json:"request_id" format:"uuid"`
	Revision            int64     `json:"revision"`
	ProfileRevision     *int64    `json:"profile_revision,omitempty"`
	ChainDepth          int       `json:"chain_depth"`
	CreatedAt           time.Time `json:"created_at"`
	Status              string    `json:"status" enum:"pending,settled,held,cancelled"`
	ResultState         string    `json:"result_state" enum:"protected,pending,evidence_unavailable"`
}

type ClientFrame struct {
	Type string    `json:"type"`
	Body EventBody `json:"body"`
}

type ClientResult struct {
	CloseCode   int           `json:"close_code,omitempty"`
	Status      int           `json:"status,omitempty"`
	ErrorKind   string        `json:"error_kind,omitempty"`
	Termination string        `json:"termination,omitempty"`
	Headers     []Header      `json:"headers,omitempty"`
	Trailers    []Header      `json:"trailers,omitempty"`
	Body        EventBody     `json:"body"`
	Frames      []ClientFrame `json:"frames,omitempty"`
}
