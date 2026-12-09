package api

import "time"

type GatewayPolicy struct {
	GroupMapping  *MappingReference `json:"group_mapping,omitempty" doc:"Use the pinned mapping grouping key on each projected event. The batch or count wire format stays fixed."`
	ReceiverDedup bool              `json:"receiver_dedup,omitempty" doc:"The verified receiver deduplicates by X-WrongEndpoint-Delivery-Id. Enables bounded HTTP 429 and 503 retries for grouped sends."`
	Mode          string            `json:"mode" enum:"single,batch,count" doc:"Single forwards each admitted event. Batch sends capture references. Count sends only a count per key and window."`
	Key           string            `json:"key,omitempty" maxLength:"4096" doc:"Strict CEL string expression on the projected request. Required for ordering and count."`
	DedupKey      string            `json:"dedup_key,omitempty" maxLength:"4096" doc:"Strict CEL identity expression for deduplication."`
	DedupSeconds  int               `json:"dedup_seconds,omitempty" minimum:"0" maximum:"3600"`
	Ordered       bool              `json:"ordered,omitempty" doc:"Keep each key blocked behind its oldest pending, running or held delivery. Dead and cancelled deliveries release successors."`
	Priority      int               `json:"priority,omitempty" minimum:"0" maximum:"9"`
	WindowSeconds int               `json:"window_seconds,omitempty" minimum:"0" maximum:"300"`
	BatchSize     int               `json:"batch_size,omitempty" minimum:"0" maximum:"100"`
}

type GatewayDisposition struct {
	ID            string    `json:"id" format:"uuid"`
	EventID       string    `json:"event_id" format:"uuid"`
	RouteID       string    `json:"route_id" format:"uuid"`
	DestinationID string    `json:"destination_id" format:"uuid"`
	DeliveryID    *string   `json:"delivery_id,omitempty" format:"uuid"`
	Revision      int64     `json:"revision"`
	Disposition   string    `json:"disposition" enum:"admitted,duplicate,late_after_close,invalid_key"`
	DeliveryState string    `json:"delivery_state,omitempty"`
	At            time.Time `json:"at"`
}

func (p GatewayPolicy) Active() bool {
	return p.GroupMapping != nil || p.Mode == "batch" || p.Mode == "count" || p.Ordered || p.DedupSeconds != 0 || p.Priority != 0
}

type GatewayGroup struct {
	ID            string     `json:"id" format:"uuid"`
	RouteID       string     `json:"route_id" format:"uuid"`
	DestinationID string     `json:"destination_id" format:"uuid"`
	Revision      int64      `json:"revision"`
	Mode          string     `json:"mode" enum:"batch,count"`
	MemberCount   int        `json:"member_count"`
	WindowStart   time.Time  `json:"window_start"`
	WindowEnd     time.Time  `json:"window_end"`
	ClosedAt      *time.Time `json:"closed_at,omitempty"`
	Status        string     `json:"status" enum:"collecting,pending,running,succeeded,dead,cancelled,held,expired"`
	AttemptCount  int        `json:"attempt_count"`
}

type GatewayHold struct {
	ID            string     `json:"id" format:"uuid" doc:"Delivery identifier used to resolve the hold."`
	RouteID       string     `json:"route_id" format:"uuid"`
	DestinationID string     `json:"destination_id" format:"uuid"`
	RecordedAt    time.Time  `json:"recorded_at"`
	PurgedAt      *time.Time `json:"purged_at,omitempty" doc:"When the delivery was purged. Only hold metadata remains."`
}
