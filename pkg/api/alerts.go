package api

import "time"

type AlertInput struct {
	MonitorID            *string `json:"monitor_id,omitempty" format:"uuid" doc:"Required for monitor_incident."`
	Name                 string  `json:"name" minLength:"1" maxLength:"100"`
	Kind                 string  `json:"kind" enum:"destination_failing,dead_letters_over,queue_oldest_due_over,monitor_incident"`
	Threshold            int     `json:"threshold" minimum:"0" maximum:"2147483647" doc:"Consecutive destination failures (at least), workspace dead letters (over), or oldest due seconds (over)."`
	SubjectDestinationID *string `json:"subject_destination_id,omitempty" format:"uuid" doc:"Required only for destination_failing."`
	DestinationID        string  `json:"destination_id" format:"uuid" doc:"Existing destination to notify."`
	Format               string  `json:"format" enum:"generic,slack"`
	CooldownSeconds      int     `json:"cooldown_seconds" minimum:"1" maximum:"604800"`
	Enabled              bool    `json:"enabled"`
}
type AlertRule struct {
	AlertInput
	ID        string    `json:"id" format:"uuid"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}
type AlertFiring struct {
	IncidentID           *string            `json:"incident_id,omitempty" format:"uuid"`
	ReceiverOperation    *ReceiverOperation `json:"receiver_operation,omitempty"`
	SubjectDestinationID *string            `json:"subject_destination_id,omitempty" format:"uuid"`
	ID                   string             `json:"id" format:"uuid"`
	RuleID               string             `json:"rule_id" format:"uuid"`
	Kind                 string             `json:"kind"`
	DestinationID        string             `json:"destination_id" format:"uuid"`
	Observed             int64              `json:"observed"`
	Threshold            int                `json:"threshold"`
	FiredAt              time.Time          `json:"fired_at"`
	Outcome              string             `json:"outcome" enum:"reserved,sent,failed,blocked"`
	ResponseStatus       *int               `json:"response_status,omitempty"`
}
