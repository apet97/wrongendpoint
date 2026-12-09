package api

import "time"

type PerformanceGrantInput struct {
	Enabled          bool   `json:"enabled"`
	Method           string `json:"method" enum:"GET,POST"`
	MaxRate          int    `json:"max_rate" minimum:"1" maximum:"40"`
	MaxConcurrency   int    `json:"max_concurrency" minimum:"1" maximum:"16"`
	MaxTransmissions int    `json:"max_transmissions" minimum:"1" maximum:"2000"`
}

type PerformanceGrant struct {
	PerformanceGrantInput
	DestinationID       string `json:"destination_id" format:"uuid"`
	DestinationRevision int64  `json:"destination_revision"`
	Revision            int64  `json:"revision"`
}

type PerformanceStage struct {
	Kind        string `json:"kind" enum:"ramp,steady"`
	Rate        int    `json:"rate" minimum:"1" maximum:"40" doc:"Target logical requests per second."`
	Seconds     int    `json:"seconds" minimum:"1" maximum:"60"`
	Concurrency int    `json:"concurrency" minimum:"1" maximum:"16"`
}

type PerformanceProfileInput struct {
	Name          string             `json:"name" minLength:"1" maxLength:"100"`
	DestinationID string             `json:"destination_id" format:"uuid"`
	EnvironmentID string             `json:"environment_id,omitempty" format:"uuid"`
	Stages        []PerformanceStage `json:"stages" minItems:"1" maxItems:"8"`
	Retry503      bool               `json:"retry_503" doc:"Permit one GET retry on an observed 503 after at least 150 ms. Transport errors and POST are never retried."`
	P99LimitMs    int                `json:"p99_limit_ms" minimum:"1" maximum:"30000"`
}

type PerformanceProfile struct {
	PerformanceProfileInput
	ID                   string `json:"id" format:"uuid"`
	Revision             int64  `json:"revision"`
	DestinationRevision  int64  `json:"destination_revision"`
	GrantRevision        int64  `json:"grant_revision"`
	Method               string `json:"method"`
	DestinationTimeoutMs int    `json:"destination_timeout_ms,omitempty"`
}

type PerformanceSample struct {
	Ordinal       int        `json:"ordinal"`
	Stage         int        `json:"stage"`
	DueAt         time.Time  `json:"due_at"`
	AdmittedAt    *time.Time `json:"admitted_at,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	DurationUs    *int64     `json:"duration_us"`
	QueueUs       *int64     `json:"queue_us"`
	Permits       int        `json:"permits"`
	Dispatches    int        `json:"dispatches"`
	PhysicalSends int        `json:"physical_sends"`
	Outcome       string     `json:"outcome" enum:"queued,claimed,succeeded,failed,timeout,cancelled,refused,unknown"`
}

type PerformancePopulation struct {
	Count int      `json:"count"`
	P50Ms *float64 `json:"p50_ms"`
	P95Ms *float64 `json:"p95_ms"`
	P99Ms *float64 `json:"p99_ms"`
}

type PerformanceCounts struct {
	Offered              int `json:"offered"`
	Admitted             int `json:"admitted"`
	Started              int `json:"started"`
	Terminal             int `json:"terminal"`
	PreStartCancelled    int `json:"pre_start_cancelled"`
	Refused              int `json:"refused"`
	Unknown              int `json:"unknown" doc:"Logical samples with an unknown terminal duration."`
	UnknownStarts        int `json:"unknown_starts" doc:"Samples with a committed dispatch gate and an unconfirmed first invocation."`
	UnknownPhysicalSends int `json:"unknown_physical_sends" doc:"Committed dispatches whose physical write could not be confirmed after an unknown outcome."`
	Permits              int `json:"permits"`
	Dispatches           int `json:"dispatches"`
	PhysicalSends        int `json:"physical_sends"`
}

type PerformanceRun struct {
	ID          string                `json:"id" format:"uuid"`
	Profile     PerformanceProfile    `json:"profile"`
	StartsAt    time.Time             `json:"starts_at"`
	StageEndAt  time.Time             `json:"stage_end_at"`
	CompletedAt *time.Time            `json:"completed_at,omitempty"`
	Cancelled   bool                  `json:"cancelled"`
	TimingRule  string                `json:"timing_rule"`
	Counts      PerformanceCounts     `json:"counts"`
	All         PerformancePopulation `json:"all"`
	Success     PerformancePopulation `json:"success"`
	Throughput  float64               `json:"throughput_per_second"`
	Verdict     string                `json:"verdict" enum:"pending,pass,fail,incomplete"`
	Samples     []PerformanceSample   `json:"samples"`
}

type PerformanceComparison struct {
	Verdict     string   `json:"verdict" enum:"matched,threshold_regression,different_workloads,incomplete"`
	P99ChangeMs *float64 `json:"p99_change_ms"`
}

type PerformanceStartInput struct {
	Revision int64 `json:"revision" minimum:"1"`
}
