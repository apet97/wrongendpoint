package api

import "time"

type MonitorInput struct {
	Name                  string                 `json:"name" minLength:"1" maxLength:"100"`
	Kind                  string                 `json:"kind" enum:"synthetic,heartbeat"`
	Schedule              *WorkflowScheduleInput `json:"schedule,omitempty"`
	HeartbeatSeconds      int                    `json:"heartbeat_seconds,omitempty" minimum:"10" maximum:"2592000"`
	TLSWarningDays        int                    `json:"tls_warning_days,omitempty" minimum:"0" maximum:"90"`
	IncidentWindowSeconds int                    `json:"incident_window_seconds" minimum:"60" maximum:"86400"`
}

type Monitor struct {
	RetiredAt             *time.Time `json:"retired_at,omitempty"`
	ID                    string     `json:"id" format:"uuid"`
	Name                  string     `json:"name"`
	Kind                  string     `json:"kind" enum:"synthetic,heartbeat"`
	ScheduleID            *string    `json:"schedule_id,omitempty" format:"uuid"`
	HeartbeatSeconds      *int       `json:"heartbeat_seconds,omitempty"`
	HeartbeatDue          *time.Time `json:"heartbeat_due,omitempty"`
	TLSWarningDays        int        `json:"tls_warning_days"`
	IncidentWindowSeconds int        `json:"incident_window_seconds"`
	Enabled               bool       `json:"enabled"`
	StatusPublished       bool       `json:"status_published"`
}

type MonitorCreated struct {
	Monitor
	HeartbeatURL string `json:"heartbeat_url,omitempty"`
}

type MonitorObservation struct {
	ID                   string     `json:"id" format:"uuid"`
	ObservedAt           time.Time  `json:"observed_at"`
	Status               string     `json:"status" enum:"up,down,unknown"`
	Reason               string     `json:"reason"`
	Maintenance          bool       `json:"maintenance"`
	WorkflowRunID        *string    `json:"workflow_run_id,omitempty" format:"uuid"`
	CertificateExpiresAt *time.Time `json:"certificate_expires_at,omitempty"`
}

type MaintenanceInput struct {
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
}

type Maintenance struct {
	ID string `json:"id" format:"uuid"`
	MaintenanceInput
}

type AvailabilityDay struct {
	Day         string `json:"day"`
	Up          int    `json:"up"`
	Down        int    `json:"down"`
	Maintenance int    `json:"maintenance"`
}

type StatusProjection struct {
	Name    string            `json:"name"`
	State   string            `json:"state" enum:"up,down,unknown,maintenance,paused"`
	History []AvailabilityDay `json:"history"`
}

type Incident struct {
	ID         string     `json:"id" format:"uuid"`
	MonitorID  string     `json:"monitor_id" format:"uuid"`
	OpenedAt   time.Time  `json:"opened_at"`
	GroupUntil time.Time  `json:"group_until"`
	LastSeenAt time.Time  `json:"last_seen_at"`
	Failures   int        `json:"failures"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
}

type IncidentEntry struct {
	ID            string    `json:"id" format:"uuid"`
	At            time.Time `json:"at"`
	Kind          string    `json:"kind" enum:"opened,failure,resolved,reopened"`
	ObservationID *string   `json:"observation_id,omitempty" format:"uuid"`
	ActorID       *string   `json:"actor_id,omitempty" format:"uuid"`
}
