package api

import "time"

type WorkflowConnectorAction struct {
	Action    string `json:"action" minLength:"1" maxLength:"64"`
	Version   int    `json:"version" minimum:"1"`
	BindingID string `json:"binding_id" format:"uuid"`
}

type WorkflowPublishAction struct {
	PublisherID string `json:"publisher_id" format:"uuid"`
	Topic       string `json:"topic" minLength:"1" maxLength:"80"`
}

type WorkflowStep struct {
	Connector      *WorkflowConnectorAction `json:"connector,omitempty"`
	Publication    *WorkflowPublishAction   `json:"publication,omitempty"`
	Mapping        *MappingReference        `json:"mapping,omitempty" doc:"Map the pinned workflow input before dispatch."`
	ID             string                   `json:"id" minLength:"1" maxLength:"40"`
	Kind           string                   `json:"kind" enum:"branch,delay,approval,http,connector,publish,subflow,join"`
	After          []string                 `json:"after,omitempty" maxItems:"16"`
	When           string                   `json:"when,omitempty" maxLength:"4096" doc:"Strict CEL Boolean expression evaluated against the pinned input."`
	Seconds        int                      `json:"seconds,omitempty" minimum:"0" maximum:"3600"`
	Repeat         int                      `json:"repeat,omitempty" minimum:"0" maximum:"8" doc:"Repeat an HTTP or delay step a bounded number of times. Defaults to one."`
	DestinationID  string                   `json:"destination_id,omitempty" format:"uuid"`
	DestinationRev int64                    `json:"destination_revision,omitempty" readOnly:"true"`
	WorkflowID     string                   `json:"workflow_id,omitempty" format:"uuid"`
	Revision       int64                    `json:"revision,omitempty" minimum:"1"`
}

type WorkflowDefinition struct {
	Name  string         `json:"name" minLength:"1" maxLength:"100"`
	Steps []WorkflowStep `json:"steps" minItems:"1" maxItems:"16"`
}

type Workflow struct {
	ID       string `json:"id" format:"uuid"`
	Revision int64  `json:"revision"`
	WorkflowDefinition
}

type WorkflowStart struct {
	Revision int64          `json:"revision,omitempty" minimum:"1"`
	Input    map[string]any `json:"input,omitempty" doc:"Pinned JSON input, limited to 16 KiB. Workflow history omits input bytes."`
}

type WorkflowRun struct {
	ID           string     `json:"id" format:"uuid"`
	WorkflowID   string     `json:"workflow_id" format:"uuid"`
	Revision     int64      `json:"revision"`
	RootID       string     `json:"root_id" format:"uuid"`
	ParentID     *string    `json:"parent_id,omitempty" format:"uuid"`
	Source       string     `json:"source" enum:"manual,capture,schedule,subflow"`
	EventID      *string    `json:"event_id,omitempty" format:"uuid"`
	ScheduledFor *time.Time `json:"scheduled_for,omitempty"`
	Status       string     `json:"status" enum:"running,waiting,succeeded,failed,cancelled,held,evidence_unavailable"`
	CreatedAt    time.Time  `json:"created_at"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
}

type WorkflowStepRun struct {
	PublicationID     *string    `json:"publication_id,omitempty" format:"uuid"`
	ApprovalAvailable bool       `json:"approval_available,omitempty" doc:"The current caller can independently approve this step."`
	ApprovalRevocable bool       `json:"approval_revocable,omitempty" doc:"The current caller can independently revoke this approval while the workflow lineage is active."`
	ApprovalExpiresAt *time.Time `json:"approval_expires_at,omitempty"`
	StepID            string     `json:"step_id"`
	Iteration         int        `json:"iteration"`
	Status            string     `json:"status" enum:"pending,waiting,blocked,running,succeeded,skipped,failed,cancelled,held,evidence_unavailable,destination_unavailable,action_denied"`
	ReadyAt           *time.Time `json:"ready_at,omitempty"`
	DeliveryID        *string    `json:"delivery_id,omitempty" format:"uuid"`
	ChildID           *string    `json:"child_id,omitempty" format:"uuid"`
}

type WorkflowRunDetail struct {
	WorkflowRun
	Steps []WorkflowStepRun `json:"steps"`
}

type WorkflowTriggerInput struct {
	EndpointID    string `json:"endpoint_id" format:"uuid"`
	Enabled       bool   `json:"enabled"`
	AllowUnsigned bool   `json:"allow_unsigned,omitempty"`
	AllowInternal bool   `json:"allow_internal,omitempty"`
}

type WorkflowTrigger struct {
	WorkflowID string `json:"workflow_id" format:"uuid"`
	Revision   int64  `json:"revision"`
	WorkflowTriggerInput
}

type WorkflowScheduleInput struct {
	Name       string    `json:"name" minLength:"1" maxLength:"100"`
	WorkflowID string    `json:"workflow_id" format:"uuid"`
	Revision   int64     `json:"revision" minimum:"1"`
	FirstAt    time.Time `json:"first_at"`
	Every      int       `json:"every_seconds" db:"every_seconds" minimum:"60" maximum:"2592000"`
	Misfire    string    `json:"misfire" enum:"skip,once"`
}

type WorkflowSchedule struct {
	ID      string    `json:"id" format:"uuid"`
	NextAt  time.Time `json:"next_at"`
	Enabled bool      `json:"enabled"`
	WorkflowScheduleInput
}
