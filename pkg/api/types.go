package api

import (
	"time"

	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/signature"
)

const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
	RoleViewer = "viewer"
)

type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty" doc:"Pass as the cursor query parameter to fetch the next page. Absent on the last page."`
	HasMore    bool   `json:"has_more"`
}

type Header struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Sensitive bool   `json:"sensitive,omitempty" doc:"True when the stored value is encrypted at rest and masked in this response. Request it with reveal=true (member role and the events:reveal scope)."`
}

const SensitiveValueMask = "\u2022\u2022\u2022\u2022\u2022\u2022\u2022\u2022"

type User struct {
	MFAEnabled      bool      `json:"mfa_enabled"`
	ID              string    `json:"id" format:"uuid"`
	Email           string    `json:"email"`
	Name            string    `json:"name"`
	IsInstanceAdmin bool      `json:"is_instance_admin"`
	IsDemo          bool      `json:"is_demo"`
	CreatedAt       time.Time `json:"created_at"`
}

type Session struct {
	ID         string    `json:"id" format:"uuid"`
	IP         string    `json:"ip"`
	UserAgent  string    `json:"user_agent"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Current    bool      `json:"current" db:"-"`
}

type Workspace struct {
	EncryptEvents    bool       `json:"encrypt_events"`
	RequireMFA       bool       `json:"require_mfa"`
	ID               string     `json:"id" format:"uuid"`
	Name             string     `json:"name"`
	Role             string     `json:"role" enum:"owner,admin,member,viewer" doc:"Role of the caller in this workspace."`
	RetentionDays    int        `json:"retention_days"`
	MaxEvents        int64      `json:"max_events"`
	MaxStorageBytes  int64      `json:"max_storage_bytes"`
	MaxBodyBytes     int        `json:"max_body_bytes"`
	MaxEndpoints     int        `json:"max_endpoints"`
	MaxDestinations  int        `json:"max_destinations"`
	MaxMocks         int        `json:"max_mocks"`
	IngestRatePerSec int        `json:"ingest_rate_per_sec"`
	IsDemo           bool       `json:"is_demo"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

type WorkspaceUsage struct {
	EventCount       int64 `json:"event_count"`
	StorageBytes     int64 `json:"storage_bytes"`
	MaxEvents        int64 `json:"max_events"`
	MaxStorageBytes  int64 `json:"max_storage_bytes"`
	EndpointCount    int   `json:"endpoint_count"`
	DestinationCount int   `json:"destination_count"`
	MockCount        int   `json:"mock_count"`
	PendingCount     int64 `json:"pending_deliveries"`
	DeadCount        int64 `json:"dead_deliveries"`
}

type Member struct {
	UserID    string    `json:"user_id" format:"uuid"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Role      string    `json:"role" enum:"owner,admin,member,viewer"`
	CreatedAt time.Time `json:"created_at"`
}

type Invitation struct {
	ID         string     `json:"id" format:"uuid"`
	Email      string     `json:"email"`
	Role       string     `json:"role" enum:"admin,member,viewer"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	AcceptedAt *time.Time `json:"accepted_at,omitempty"`
	Token      string     `json:"token,omitempty" db:"-" doc:"Invitation secret. Returned only when the invitation is created."`
	AcceptURL  string     `json:"accept_url,omitempty" db:"-" doc:"Link to share with the invitee. Returned only when the invitation is created."`
}

type InvitationPreview struct {
	WorkspaceName string    `json:"workspace_name"`
	Email         string    `json:"email"`
	Role          string    `json:"role"`
	ExpiresAt     time.Time `json:"expires_at"`
}

type APIToken struct {
	ApprovalRequired bool       `json:"approval_required" doc:"Writes require an independent single-use approval."`
	ID               string     `json:"id" format:"uuid"`
	Name             string     `json:"name"`
	Prefix           string     `json:"prefix" doc:"Non-secret beginning of the token, for identification."`
	Scopes           []string   `json:"scopes"`
	UserID           string     `json:"user_id" format:"uuid" doc:"User the token acts for. Its permissions never exceed that user's role."`
	CreatedAt        time.Time  `json:"created_at"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt       *time.Time `json:"last_used_at,omitempty"`
	Secret           string     `json:"secret,omitempty" db:"-" doc:"The token. Returned only once, when the token is created or rotated."`
}

type AuditEntry struct {
	ID         string         `json:"id" format:"uuid"`
	ActorType  string         `json:"actor_type" enum:"user,token,system"`
	ActorID    *string        `json:"actor_id,omitempty"`
	ActorLabel string         `json:"actor_label"`
	Action     string         `json:"action"`
	TargetType string         `json:"target_type"`
	TargetID   string         `json:"target_id"`
	Detail     map[string]any `json:"detail"`
	IP         string         `json:"ip"`
	RequestID  string         `json:"request_id"`
	CreatedAt  time.Time      `json:"created_at"`
}

type Project struct {
	ID          string    `json:"id" format:"uuid"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
}

type Permissions struct {
	Role         string   `json:"role"`
	Scopes       []string `json:"scopes" doc:"Scopes granted by these credentials, before role checks."`
	OperationIDs []string `json:"operation_ids" doc:"Operations allowed by role and scope; individual resource state and input constraints still apply."`
}

type Redaction struct {
	Headers    []string `json:"headers,omitempty" maxItems:"50" doc:"Additional header names to redact. Credentials such as Authorization and Cookie are always redacted."`
	JSONFields []string `json:"json_fields,omitempty" maxItems:"50" doc:"JSON field names or paths to redact, for example password or card.number. A bare name matches at any depth."`
	Patterns   []string `json:"patterns,omitempty" maxItems:"10" doc:"Built-in detectors applied to body text: email, credit_card, bearer_token."`
}

type Endpoint struct {
	ExpiresAt       *time.Time        `json:"expires_at,omitempty"`
	IPAllowlist     []string          `json:"ip_allowlist" doc:"Allowed client IP ranges; empty allows any address."`
	ID              string            `json:"id" format:"uuid"`
	ProjectID       *string           `json:"project_id,omitempty" format:"uuid"`
	Name            string            `json:"name"`
	Description     string            `json:"description"`
	Token           string            `json:"token" doc:"Unguessable public identifier that forms the ingest URL."`
	URL             string            `json:"url" db:"-" doc:"Public ingest URL. Any method and any sub-path are accepted."`
	ResponseStatus  int               `json:"response_status"`
	ResponseHeaders map[string]string `json:"response_headers"`
	ResponseBody    string            `json:"response_body"`
	ResponseDelayMs int               `json:"response_delay_ms"`
	Verification    signature.Policy  `json:"verification"`
	RejectInvalid   bool              `json:"reject_invalid" doc:"Respond 401 and skip routing when signature verification does not succeed. The request is still recorded."`
	RequestSchema   any               `json:"request_schema,omitempty" doc:"JSON Schema (draft 2020-12) that JSON request bodies are validated against."`
	Redaction       Redaction         `json:"redaction"`
	RetentionDays   *int              `json:"retention_days,omitempty" doc:"Overrides the workspace retention when shorter."`
	MaxBodyBytes    *int              `json:"max_body_bytes,omitempty"`
	RateLimitPerSec *int              `json:"rate_limit_per_sec,omitempty"`
	Paused          bool              `json:"paused" doc:"A paused endpoint answers 503 and records nothing."`
	ArchivedAt      *time.Time        `json:"archived_at,omitempty" doc:"An archived endpoint answers 410 and is read-only."`
	SecretCount     int               `json:"secret_count" doc:"Number of active signing secrets."`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

type EndpointInput struct {
	LifetimeSeconds *int              `json:"lifetime_seconds,omitempty" minimum:"60" maximum:"604800" doc:"Create a disposable endpoint which stops accepting requests after this interval."`
	IPAllowlist     []string          `json:"ip_allowlist,omitempty" maxItems:"128" doc:"Optional IPv4 or IPv6 CIDR ranges. Administrator only."`
	Name            string            `json:"name" minLength:"1" maxLength:"100"`
	Description     string            `json:"description,omitempty" maxLength:"1000"`
	ProjectID       *string           `json:"project_id,omitempty" format:"uuid"`
	ResponseStatus  int               `json:"response_status,omitempty" minimum:"100" maximum:"599" default:"200"`
	ResponseHeaders map[string]string `json:"response_headers,omitempty"`
	ResponseBody    string            `json:"response_body,omitempty" maxLength:"65536"`
	ResponseDelayMs int               `json:"response_delay_ms,omitempty" minimum:"0" maximum:"30000"`
	Verification    *signature.Policy `json:"verification,omitempty"`
	Secret          string            `json:"secret,omitempty" maxLength:"1024" doc:"Convenience: initial signing secret."`
	SecretUseClass  string            `json:"secret_use_class,omitempty" enum:"verification_only,test_signing" doc:"Production verification by default. Select test_signing for a diagnostic key that cannot authorize production routing."`
	RejectInvalid   bool              `json:"reject_invalid,omitempty"`
	RequestSchema   any               `json:"request_schema,omitempty"`
	Redaction       *Redaction        `json:"redaction,omitempty"`
	RetentionDays   *int              `json:"retention_days,omitempty" minimum:"1" maximum:"3650"`
	MaxBodyBytes    *int              `json:"max_body_bytes,omitempty" minimum:"1024" maximum:"33554432"`
	RateLimitPerSec *int              `json:"rate_limit_per_sec,omitempty" minimum:"1" maximum:"100000"`
}

type EndpointPatch struct {
	IPAllowlist     *[]string          `json:"ip_allowlist,omitempty" maxItems:"128" doc:"Replace the allowed CIDR ranges. An empty array allows all. Administrator only."`
	Name            *string            `json:"name,omitempty" minLength:"1" maxLength:"100"`
	Description     *string            `json:"description,omitempty" maxLength:"1000"`
	ProjectID       *string            `json:"project_id,omitempty" doc:"Project identifier, or an empty string to clear."`
	ResponseStatus  *int               `json:"response_status,omitempty" minimum:"100" maximum:"599"`
	ResponseHeaders *map[string]string `json:"response_headers,omitempty"`
	ResponseBody    *string            `json:"response_body,omitempty" maxLength:"65536"`
	ResponseDelayMs *int               `json:"response_delay_ms,omitempty" minimum:"0" maximum:"30000"`
	Verification    *signature.Policy  `json:"verification,omitempty"`
	RejectInvalid   *bool              `json:"reject_invalid,omitempty"`
	RequestSchema   any                `json:"request_schema,omitempty" doc:"JSON Schema, or false to remove the schema."`
	Redaction       *Redaction         `json:"redaction,omitempty"`
	RetentionDays   *int               `json:"retention_days,omitempty" minimum:"0" maximum:"3650" doc:"0 clears the override."`
	MaxBodyBytes    *int               `json:"max_body_bytes,omitempty" minimum:"0" maximum:"33554432" doc:"0 clears the override."`
	RateLimitPerSec *int               `json:"rate_limit_per_sec,omitempty" minimum:"0" maximum:"100000" doc:"0 clears the override."`
	Paused          *bool              `json:"paused,omitempty"`
	Archived        *bool              `json:"archived,omitempty"`
}

type EndpointSecret struct {
	UseClass   string     `json:"use_class" enum:"test_signing,verification_only"`
	ID         string     `json:"id" format:"uuid"`
	Generation int64      `json:"generation" doc:"The key generation assigned when this signing credential was created."`
	Label      string     `json:"label"`
	Hint       string     `json:"hint" doc:"Last characters of the secret."`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty" doc:"After this time the secret is no longer used for verification."`
}

type Event struct {
	PayloadSealed      bool      `json:"payload_sealed"`
	ID                 string    `json:"id" format:"uuid"`
	Source             string    `json:"source" enum:"endpoint,mock"`
	EndpointID         *string   `json:"endpoint_id,omitempty" format:"uuid"`
	MockID             *string   `json:"mock_id,omitempty" format:"uuid"`
	MockRuleID         *string   `json:"mock_rule_id,omitempty" format:"uuid"`
	Origin             string    `json:"origin" enum:"ingest,api,test,demo,self_return" doc:"How the request arrived."`
	ReceivedAt         time.Time `json:"received_at"`
	Method             string    `json:"method"`
	Path               string    `json:"path" doc:"Path below the endpoint URL."`
	Query              string    `json:"query" doc:"Raw query string."`
	ContentType        string    `json:"content_type"`
	BodySize           int       `json:"body_size"`
	RemoteAddr         string    `json:"remote_addr"`
	Host               string    `json:"host"`
	Proto              string    `json:"proto"`
	TLS                bool      `json:"tls"`
	UserAgent          string    `json:"user_agent"`
	RequestID          string    `json:"request_id"`
	VerificationStatus string    `json:"verification_status" enum:"none,valid,invalid,missing,expired,error"`
	SchemaStatus       string    `json:"schema_status" enum:"none,valid,invalid,skipped"`
	Accepted           bool      `json:"accepted" doc:"False when the request was recorded but rejected (for example an invalid signature with reject_invalid)."`
	ResponseStatus     int       `json:"response_status"`
	ResponseDelayMs    int       `json:"response_delay_ms"`
	RouteCount         int       `json:"route_count" doc:"Number of deliveries scheduled when the event arrived."`
}

type EventBody struct {
	Encoding  string `json:"encoding" enum:"utf8,base64" doc:"utf8 when the bytes are valid UTF-8 text, otherwise base64."`
	Data      string `json:"data"`
	Size      int    `json:"size" doc:"Size of the original body in bytes."`
	Truncated bool   `json:"truncated" doc:"True when data is a prefix of a large body. Download the raw body for all bytes."`
	Redacted  bool   `json:"redacted" doc:"True when data differs from the original bytes because of redaction."`
}

type CaptureExchange struct {
	TokenOnlyPath          bool       `json:"token_only_path,omitempty" doc:"True when the ingest token had no path suffix. The normalized routing path is still /."`
	RequestBodyState       string     `json:"request_body_state" enum:"available,missing,truncated,protected,legacy"`
	ResponseBodyState      string     `json:"response_body_state" enum:"available,missing,truncated,protected,pending,unknown,legacy"`
	RequestTrailers        []Header   `json:"request_trailers"`
	OmittedFields          int        `json:"omitted_fields"`
	ForceQuery             bool       `json:"force_query"`
	ResponseState          string     `json:"response_state" enum:"available,pending,unknown,missing,protected,legacy"`
	ResponseHeadersVersion int        `json:"response_headers_version,omitempty" hidden:"true"`
	ResponseDefaultType    bool       `json:"response_default_type,omitempty" hidden:"true"`
	ResponseHeaders        []Header   `json:"response_headers,omitempty"`
	ResponseBody           *EventBody `json:"response_body,omitempty"`
}

type EventDetail struct {
	Exchange CaptureExchange `json:"exchange"`
	Event
	Headers        []Header           `json:"headers"`
	QueryParams    []Header           `json:"query_params"`
	Body           EventBody          `json:"body"`
	Verification   *signature.Outcome `json:"verification,omitempty"`
	SchemaErrors   []string           `json:"schema_errors,omitempty"`
	Redacted       bool               `json:"redacted" doc:"True when any header or body value in this representation is redacted."`
	RedactedFields []string           `json:"redacted_fields,omitempty" doc:"Names of the redacted headers and body fields."`
}

type CurlExport struct {
	Command          string   `json:"command"`
	OmittedHeaders   []string `json:"omitted_headers,omitempty" doc:"Sensitive headers left out of the command."`
	BodyOmitted      bool     `json:"body_omitted" doc:"True when the body is binary or too large to inline."`
	IncludeSensitive bool     `json:"include_sensitive"`
}

type DiffEntry struct {
	Path  string `json:"path"`
	Kind  string `json:"kind" enum:"added,removed,changed"`
	Left  any    `json:"left,omitempty"`
	Right any    `json:"right,omitempty"`
}

type EventComparison struct {
	LeftID        string      `json:"left_id"`
	RightID       string      `json:"right_id"`
	Method        *DiffEntry  `json:"method,omitempty"`
	Path          *DiffEntry  `json:"path,omitempty"`
	Headers       []DiffEntry `json:"headers"`
	Query         []DiffEntry `json:"query"`
	BodyKind      string      `json:"body_kind" enum:"json,text,binary" doc:"How the bodies were compared."`
	Body          []DiffEntry `json:"body"`
	BodyTruncated bool        `json:"body_truncated" doc:"True when the difference list was cut at the entry limit."`
	Identical     bool        `json:"identical"`
}

type RetryPolicy struct {
	MaxAttempts      int      `json:"max_attempts" minimum:"1" maximum:"50" doc:"Total attempts including the first."`
	InitialBackoffMs int      `json:"initial_backoff_ms" minimum:"100" maximum:"3600000"`
	MaxBackoffMs     int      `json:"max_backoff_ms" minimum:"100" maximum:"86400000"`
	Multiplier       float64  `json:"multiplier" minimum:"1" maximum:"10"`
	Jitter           float64  `json:"jitter" minimum:"0" maximum:"1" doc:"Fraction of each delay that is randomized. 0.2 means the delay varies by ±20%."`
	MaxAgeSeconds    int      `json:"max_age_seconds" minimum:"1" maximum:"2592000" doc:"No retry is scheduled later than this long after the delivery was created."`
	RetryOnStatus    []string `json:"retry_on_status" maxItems:"30" doc:"HTTP statuses that are retried: codes (429) or classes (5xx). Other non-2xx responses dead-letter immediately."`
	RetryOnNetwork   bool     `json:"retry_on_network_error" doc:"Retry DNS, connection, TLS and timeout failures."`
}

type RetryPolicyInput struct {
	MaxAttempts      int      `json:"max_attempts,omitempty" minimum:"1" maximum:"50" doc:"Total attempts including the first. Default 8."`
	InitialBackoffMs int      `json:"initial_backoff_ms,omitempty" minimum:"100" maximum:"3600000" doc:"Default 5000."`
	MaxBackoffMs     int      `json:"max_backoff_ms,omitempty" minimum:"100" maximum:"86400000" doc:"Default 3600000."`
	Multiplier       float64  `json:"multiplier,omitempty" minimum:"1" maximum:"10" doc:"Default 2."`
	Jitter           *float64 `json:"jitter,omitempty" minimum:"0" maximum:"1" doc:"Default 0.2."`
	MaxAgeSeconds    int      `json:"max_age_seconds,omitempty" minimum:"1" maximum:"2592000" doc:"Default 86400."`
	RetryOnStatus    []string `json:"retry_on_status,omitempty" maxItems:"30" doc:"Default 408, 425, 429, 5xx."`
	RetryOnNetwork   *bool    `json:"retry_on_network_error,omitempty" doc:"Default true."`
}

type DestinationAuth struct {
	Type     string `json:"type" enum:"none,bearer,basic,header,hmac"`
	Token    string `json:"token,omitempty" maxLength:"4096" doc:"bearer: the token."`
	Username string `json:"username,omitempty" maxLength:"256" doc:"basic: user name."`
	Password string `json:"password,omitempty" maxLength:"1024" doc:"basic: password."`
	Header   string `json:"header,omitempty" maxLength:"100" doc:"header: header name."`
	Value    string `json:"value,omitempty" maxLength:"4096" doc:"header: header value."`
	Secret   string `json:"secret,omitempty" maxLength:"1024" doc:"hmac: Standard Webhooks signing secret (whsec_...). Each delivery is signed with webhook-id, webhook-timestamp and webhook-signature."`
}

type CircuitBreaker struct {
	ConsecutiveFailures int `json:"consecutive_failures" minimum:"0" maximum:"1000" doc:"Open the circuit after this many consecutive failed attempts. Use zero for both fields to disable."`
	CooldownSeconds     int `json:"cooldown_seconds" minimum:"0" maximum:"86400"`
}

type DestinationHealth struct {
	CircuitState        string     `json:"circuit_state" enum:"disabled,closed,open,half_open"`
	OpenUntil           *time.Time `json:"open_until,omitempty" doc:"Earliest time for a half-open probe."`
	State               string     `json:"state" enum:"unknown,healthy,degraded,failing,paused" doc:"Derived from recent attempts."`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	LastFailureAt       *time.Time `json:"last_failure_at,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	Pending             int64      `json:"pending" doc:"Deliveries waiting for an attempt."`
	Running             int64      `json:"running"`
	Dead                int64      `json:"dead"`
}

type Destination struct {
	DispatchVersion       int64             `json:"-"`
	CircuitBreaker        *CircuitBreaker   `json:"circuit_breaker,omitempty"`
	ID                    string            `json:"id" format:"uuid"`
	ProjectID             *string           `json:"project_id,omitempty" format:"uuid"`
	Name                  string            `json:"name"`
	Description           string            `json:"description"`
	URL                   string            `json:"url"`
	AuthType              string            `json:"auth_type" enum:"none,bearer,basic,header,hmac"`
	AuthHint              string            `json:"auth_hint" doc:"Non-secret description of the stored credentials."`
	TimeoutMs             int               `json:"timeout_ms"`
	MaxConcurrency        int               `json:"max_concurrency"`
	RateLimitPerSec       float64           `json:"rate_limit_per_sec" doc:"0 means unlimited."`
	RetryPolicy           RetryPolicy       `json:"retry_policy"`
	Paused                bool              `json:"paused"`
	Verified              bool              `json:"verified" db:"-" doc:"True when ownership is verified or this installation does not require verification."`
	VerifiedAt            *time.Time        `json:"verified_at,omitempty"`
	VerificationExpiresAt *time.Time        `json:"verification_expires_at,omitempty" doc:"Expiration of the proof for this destination URL and credential revision."`
	VerificationMethod    string            `json:"verification_method"`
	VerificationCode      string            `json:"verification_code" doc:"Value the destination must return to prove ownership."`
	ArchivedAt            *time.Time        `json:"archived_at,omitempty"`
	Health                DestinationHealth `json:"health" db:"-"`
	CreatedAt             time.Time         `json:"created_at"`
	UpdatedAt             time.Time         `json:"updated_at"`
}

type DestinationInput struct {
	CircuitBreaker  *CircuitBreaker   `json:"circuit_breaker,omitempty"`
	Name            string            `json:"name" minLength:"1" maxLength:"100"`
	Description     string            `json:"description,omitempty" maxLength:"1000"`
	ProjectID       *string           `json:"project_id,omitempty" format:"uuid"`
	URL             string            `json:"url" minLength:"8" maxLength:"2048" format:"uri"`
	Auth            *DestinationAuth  `json:"auth,omitempty"`
	TimeoutMs       int               `json:"timeout_ms,omitempty" minimum:"100" maximum:"60000" default:"15000"`
	MaxConcurrency  int               `json:"max_concurrency,omitempty" minimum:"1" maximum:"100" default:"5"`
	RateLimitPerSec float64           `json:"rate_limit_per_sec,omitempty" minimum:"0" maximum:"10000"`
	RetryPolicy     *RetryPolicyInput `json:"retry_policy,omitempty"`
}

type DestinationPatch struct {
	CircuitBreaker  *CircuitBreaker   `json:"circuit_breaker,omitempty"`
	Name            *string           `json:"name,omitempty" minLength:"1" maxLength:"100"`
	Description     *string           `json:"description,omitempty" maxLength:"1000"`
	ProjectID       *string           `json:"project_id,omitempty"`
	URL             *string           `json:"url,omitempty" minLength:"8" maxLength:"2048" doc:"Changing the URL resets ownership verification. Moving to a new origin (scheme, host or port) requires auth in the same request, or keep_auth."`
	Auth            *DestinationAuth  `json:"auth,omitempty" doc:"Credentials for the destination. {\"type\": \"none\"} clears them."`
	KeepAuth        bool              `json:"keep_auth,omitempty" doc:"Keep the stored credentials although the URL moves to a new origin. Requires the administrator role. The old and the new host are written to the audit log."`
	TimeoutMs       *int              `json:"timeout_ms,omitempty" minimum:"100" maximum:"60000"`
	MaxConcurrency  *int              `json:"max_concurrency,omitempty" minimum:"1" maximum:"100"`
	RateLimitPerSec *float64          `json:"rate_limit_per_sec,omitempty" minimum:"0" maximum:"10000"`
	RetryPolicy     *RetryPolicyInput `json:"retry_policy,omitempty"`
	Paused          *bool             `json:"paused,omitempty"`
	Archived        *bool             `json:"archived,omitempty"`
}

type DestinationVerification struct {
	Verified bool   `json:"verified"`
	Method   string `json:"method,omitempty"`
	Detail   string `json:"detail" doc:"What was checked and why it passed or failed."`
}

type Route struct {
	Revision       int64            `json:"revision"`
	Gateway        GatewayPolicy    `json:"gateway"`
	CELMode        rules.CELProfile `json:"cel_mode" enum:"strict-v1,legacy-route-v1"`
	CELProfile     string           `json:"cel_profile" enum:"strict-v1,legacy-route-v1,invalid" db:"-"`
	ID             string           `json:"id" format:"uuid"`
	EndpointID     string           `json:"endpoint_id" format:"uuid"`
	Name           string           `json:"name"`
	Enabled        bool             `json:"enabled"`
	Position       int              `json:"position" doc:"Evaluation order within the endpoint (ascending). Every matching route delivers."`
	Filter         rules.Filter     `json:"filter"`
	Transform      rules.Transform  `json:"transform"`
	DestinationIDs []string         `json:"destination_ids"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
}

type RouteInput struct {
	Gateway        *GatewayPolicy   `json:"gateway,omitempty"`
	CELMode        rules.CELProfile `json:"cel_mode,omitempty" enum:"strict-v1,legacy-route-v1" doc:"Choose strict CEL for deterministic expressions. Omission preserves the legacy API profile."`
	EndpointID     string           `json:"endpoint_id" format:"uuid"`
	Name           string           `json:"name" minLength:"1" maxLength:"100"`
	Enabled        *bool            `json:"enabled,omitempty" doc:"Defaults to true."`
	Position       int              `json:"position,omitempty" minimum:"0" maximum:"10000"`
	Filter         *rules.Filter    `json:"filter,omitempty"`
	Transform      *rules.Transform `json:"transform,omitempty"`
	DestinationIDs []string         `json:"destination_ids" minItems:"1" maxItems:"20"`
}

type RoutePatch struct {
	Gateway        *GatewayPolicy    `json:"gateway,omitempty"`
	CELMode        *rules.CELProfile `json:"cel_mode,omitempty" enum:"strict-v1,legacy-route-v1"`
	Name           *string           `json:"name,omitempty" minLength:"1" maxLength:"100"`
	Enabled        *bool             `json:"enabled,omitempty"`
	Position       *int              `json:"position,omitempty" minimum:"0" maximum:"10000"`
	Filter         *rules.Filter     `json:"filter,omitempty"`
	Transform      *rules.Transform  `json:"transform,omitempty"`
	DestinationIDs *[]string         `json:"destination_ids,omitempty" maxItems:"20"`
}

type RequestPreview struct {
	Method       string    `json:"method"`
	URL          string    `json:"url"`
	Headers      []Header  `json:"headers"`
	Body         EventBody `json:"body"`
	BodyModified bool      `json:"body_modified" doc:"True when the body differs from the original event bytes. Provider signatures no longer match a modified body."`
}

type InstallationAuditEntry struct {
	ID          string    `json:"id"`
	ActorID     *string   `json:"actor_id,omitempty" doc:"Absent for installation maintenance."`
	Action      string    `json:"action"`
	WorkspaceID string    `json:"workspace_id"`
	RequestID   string    `json:"request_id"`
	CreatedAt   time.Time `json:"created_at"`
}

type RoutePreviewInput struct {
	Original      bool             `json:"original,omitempty" doc:"Evaluate original inputs in an audited diagnostic. Requires events:read, events:reveal and diagnostics:original."`
	EventID       string           `json:"event_id" format:"uuid" doc:"Captured event to evaluate against."`
	RouteID       string           `json:"route_id,omitempty" format:"uuid" doc:"Evaluate a saved route."`
	Filter        *rules.Filter    `json:"filter,omitempty" doc:"Unsaved filter to evaluate. Overrides the saved route's filter."`
	Transform     *rules.Transform `json:"transform,omitempty" doc:"Unsaved transform to evaluate. Overrides the saved route's transform."`
	DestinationID string           `json:"destination_id,omitempty" format:"uuid" doc:"Destination to render the request for. Defaults to the route's first destination."`
}

type RoutePreview struct {
	Matched bool              `json:"matched"`
	Steps   []rules.MatchStep `json:"steps" doc:"Outcome of every filter condition."`
	Request *RequestPreview   `json:"request,omitempty" doc:"Present when the filter matched and a destination is known."`
	Error   string            `json:"error,omitempty" doc:"Transformation error, if any."`
}

type Delivery struct {
	IsSequence       bool       `json:"is_sequence,omitempty"`
	GatewayOrdered   bool       `json:"gateway_ordered,omitempty" doc:"An ordered delivery requires a new reviewed replay after terminal failure."`
	CancelRequested  bool       `json:"cancel_requested,omitempty" doc:"Cancellation is pending settlement of the ordered attempt."`
	ReleaseOriginal  bool       `json:"release_original,omitempty" doc:"This replay was authorized to release the original capture to its reviewed destination."`
	ID               string     `json:"id" format:"uuid"`
	EventID          string     `json:"event_id" format:"uuid"`
	DestinationID    string     `json:"destination_id" format:"uuid"`
	DestinationName  string     `json:"destination_name"`
	RouteID          *string    `json:"route_id,omitempty" format:"uuid"`
	ReplayID         *string    `json:"replay_id,omitempty" format:"uuid"`
	SourceDeliveryID *string    `json:"source_delivery_id,omitempty" format:"uuid" doc:"Delivery this one was replayed from."`
	Trigger          string     `json:"trigger" enum:"route,replay" doc:"route: created when the event arrived. replay: created by an explicit replay."`
	Status           string     `json:"status" enum:"pending,running,succeeded,dead,cancelled,held"`
	AttemptCount     int        `json:"attempt_count"`
	MaxAttempts      int        `json:"max_attempts"`
	NextAttemptAt    time.Time  `json:"next_attempt_at"`
	DeadlineAt       time.Time  `json:"deadline_at"`
	LastStatusCode   *int       `json:"last_status_code,omitempty"`
	LastError        string     `json:"last_error"`
	LastErrorKind    string     `json:"last_error_kind"`
	ManualRetries    int        `json:"manual_retries"`
	Modified         bool       `json:"modified" doc:"True when a replay edited the request."`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
}

type Attempt struct {
	ID                string     `json:"id" format:"uuid"`
	Attempt           int        `json:"attempt"`
	Status            string     `json:"status" enum:"running,succeeded,failed,lost" doc:"lost: the worker stopped before recording an outcome; the destination may have received the request."`
	WorkerID          string     `json:"worker_id"`
	StartedAt         time.Time  `json:"started_at"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	DurationMs        *int       `json:"duration_ms,omitempty"`
	RequestMethod     string     `json:"request_method"`
	RequestURL        string     `json:"request_url"`
	RequestHeaders    []Header   `json:"request_headers"`
	RequestBodySize   int        `json:"request_body_size"`
	ResponseStatus    *int       `json:"response_status,omitempty"`
	ResponseHeaders   []Header   `json:"response_headers"`
	ResponseBody      *EventBody `json:"response_body,omitempty" db:"-"`
	ResponseTruncated bool       `json:"response_truncated"`
	RemoteAddr        string     `json:"remote_addr"`
	ErrorKind         string     `json:"error_kind"`
	ErrorMessage      string     `json:"error_message"`
	WillRetry         bool       `json:"will_retry"`
}

type DeliveryDetail struct {
	Delivery
	Attempts []Attempt `json:"attempts"`
}

type ReplayModifications struct {
	Method        string   `json:"method,omitempty" enum:"GET,POST,PUT,PATCH,DELETE"`
	SetHeaders    []Header `json:"set_headers,omitempty" maxItems:"50"`
	RemoveHeaders []string `json:"remove_headers,omitempty" maxItems:"50"`
	Body          *string  `json:"body,omitempty" doc:"Replacement body."`
	BodyEncoding  string   `json:"body_encoding,omitempty" enum:"utf8,base64" doc:"Encoding of body. Default utf8."`
}

type ReplayInput struct {
	Sequence        *ReplaySequence      `json:"sequence,omitempty" doc:"Replay accepted captured requests in recorded order to one independently approved destination."`
	ReleaseOriginal bool                 `json:"release_original,omitempty" doc:"Send the original capture to one explicit destination. Requires events:reveal and replays:release-original. The preview stays masked and the release is audited."`
	EventIDs        []string             `json:"event_ids,omitempty" maxItems:"1000" doc:"Events to replay. Mutually exclusive with delivery_ids."`
	DeliveryIDs     []string             `json:"delivery_ids,omitempty" maxItems:"1000" doc:"Deliveries to replay as new deliveries to the same destination."`
	Target          string               `json:"target,omitempty" enum:"routes,destination" doc:"For event_ids. routes: evaluate the endpoint's current routes. destination: send to destination_id."`
	DestinationID   string               `json:"destination_id,omitempty" format:"uuid"`
	Modifications   *ReplayModifications `json:"modifications,omitempty" doc:"Edits to apply. Allowed only for a single event or delivery."`
	Note            string               `json:"note,omitempty" maxLength:"500"`
	Confirm         bool                 `json:"confirm,omitempty" doc:"Legacy client acknowledgement. Bulk replay requires an independent approval."`
}

type ReplayPlanItem struct {
	OffsetMS        *int64          `json:"offset_ms,omitempty" doc:"Milliseconds after the sequence begins."`
	EventID         string          `json:"event_id"`
	DestinationID   string          `json:"destination_id,omitempty"`
	DestinationName string          `json:"destination_name,omitempty"`
	RouteID         string          `json:"route_id,omitempty"`
	Skipped         string          `json:"skipped,omitempty" doc:"Reason this item produces no delivery."`
	Request         *RequestPreview `json:"request,omitempty" doc:"Rendered request; included for the first items only."`
}

type ReplayPreview struct {
	ReplaySet            string           `json:"replay_set" doc:"Digest of all resolved event, route and destination tuples, including items beyond the preview page."`
	EventCount           int              `json:"event_count"`
	DeliveryCount        int              `json:"delivery_count" doc:"Number of deliveries the replay would create."`
	RequiresConfirmation bool             `json:"requires_confirmation"`
	Items                []ReplayPlanItem `json:"items"`
	ItemsTruncated       bool             `json:"items_truncated"`
}

type Replay struct {
	IsSequence    bool                 `json:"is_sequence"`
	ID            string               `json:"id" format:"uuid"`
	Kind          string               `json:"kind" enum:"events,deliveries"`
	Target        string               `json:"target" enum:"routes,destination,original"`
	DestinationID *string              `json:"destination_id,omitempty" format:"uuid"`
	Modified      bool                 `json:"modified"`
	Modifications *ReplayModifications `json:"modifications,omitempty"`
	Note          string               `json:"note"`
	EventCount    int                  `json:"event_count"`
	DeliveryCount int                  `json:"delivery_count"`
	ActorType     string               `json:"actor_type"`
	ActorLabel    string               `json:"actor_label"`
	CreatedAt     time.Time            `json:"created_at"`
}

type MockResponse struct {
	Status   int               `json:"status" minimum:"100" maximum:"599" doc:"New rules require a final status of 200–599. Existing definitions may retain informational statuses."`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     string            `json:"body,omitempty" maxLength:"262144" doc:"Response body text."`
	JSON     any               `json:"json,omitempty" doc:"JSON response body. String values may contain {{ expression }} placeholders when template is true. Mutually exclusive with body."`
	Template bool              `json:"template,omitempty" doc:"Render {{ expression }} placeholders in body, json and header values."`
	DelayMs  int               `json:"delay_ms,omitempty" minimum:"0" maximum:"30000" doc:"Simulated latency."`
	Fault    string            `json:"fault,omitempty" enum:"none,close_connection,timeout" doc:"Simulated transport fault instead of a normal response. timeout holds the connection open (bounded) without answering."`
}

// MockTransition guards a rule by the current named scenario and advances it on a successful render.
type MockTransition struct {
	Scenario string `json:"scenario" minLength:"1" maxLength:"64" pattern:"^[a-zA-Z0-9_-]+$"`
	From     string `json:"from" minLength:"1" maxLength:"64" pattern:"^[a-zA-Z0-9_-]+$"`
	To       string `json:"to" minLength:"1" maxLength:"64" pattern:"^[a-zA-Z0-9_-]+$"`
}

type MockRule struct {
	Revision     int64            `json:"revision" doc:"Configuration revision for conditional edits. Traffic and reset leave it unchanged."`
	ID           string           `json:"id" format:"uuid"`
	MockID       string           `json:"mock_id" format:"uuid"`
	Name         string           `json:"name"`
	Enabled      bool             `json:"enabled"`
	Priority     int              `json:"priority" doc:"Higher priority wins. Ties resolve by path specificity, then number of conditions, then creation order."`
	Method       string           `json:"method" doc:"HTTP method, or * for any."`
	Path         string           `json:"path" doc:"Path pattern: literals, {param} segments and a trailing /* wildcard."`
	Conditions   rules.Conditions `json:"conditions"`
	Responses    []MockResponse   `json:"responses"`
	SequenceMode string           `json:"sequence_mode" enum:"cycle,hold_last,random"`
	HitCount     int64            `json:"hit_count"`
	CreatedAt    time.Time        `json:"created_at"`
	UpdatedAt    time.Time        `json:"updated_at"`
	Transition   *MockTransition  `json:"transition,omitempty"`
}

type MockRuleInput struct {
	Name         string            `json:"name,omitempty" maxLength:"100"`
	Enabled      *bool             `json:"enabled,omitempty"`
	Priority     int               `json:"priority,omitempty" minimum:"-1000" maximum:"1000"`
	Method       string            `json:"method,omitempty" maxLength:"10" doc:"Defaults to * (any method)."`
	Path         string            `json:"path" minLength:"1" maxLength:"512"`
	Conditions   *rules.Conditions `json:"conditions,omitempty"`
	Responses    []MockResponse    `json:"responses" minItems:"1" maxItems:"20"`
	SequenceMode string            `json:"sequence_mode,omitempty" enum:"cycle,hold_last,random" default:"cycle"`
	Transition   *MockTransition   `json:"transition,omitempty"`
}

type MockRulePatch struct {
	Name            *string           `json:"name,omitempty" maxLength:"100"`
	Enabled         *bool             `json:"enabled,omitempty"`
	Priority        *int              `json:"priority,omitempty" minimum:"-1000" maximum:"1000"`
	Method          *string           `json:"method,omitempty" maxLength:"10"`
	Path            *string           `json:"path,omitempty" minLength:"1" maxLength:"512"`
	Conditions      *rules.Conditions `json:"conditions,omitempty"`
	Responses       *[]MockResponse   `json:"responses,omitempty" minItems:"1" maxItems:"20"`
	SequenceMode    *string           `json:"sequence_mode,omitempty" enum:"cycle,hold_last,random"`
	Transition      *MockTransition   `json:"transition,omitempty"`
	ClearTransition bool              `json:"clear_transition,omitempty"`
}

type Mock struct {
	ID             string    `json:"id" format:"uuid"`
	ProjectID      *string   `json:"project_id,omitempty" format:"uuid"`
	Name           string    `json:"name"`
	Description    string    `json:"description"`
	Token          string    `json:"token"`
	URL            string    `json:"url" db:"-" doc:"Base URL of the mock server."`
	Enabled        bool      `json:"enabled"`
	RecordRequests bool      `json:"record_requests"`
	RuleCount      int       `json:"rule_count"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	Profile        string    `json:"profile" enum:"dynamic,strict" doc:"Strict uses pinned inputs and rejects volatile CEL functions."`
}

type MockInput struct {
	Name           string  `json:"name" minLength:"1" maxLength:"100"`
	Description    string  `json:"description,omitempty" maxLength:"1000"`
	ProjectID      *string `json:"project_id,omitempty" format:"uuid"`
	RecordRequests *bool   `json:"record_requests,omitempty" doc:"Defaults to true."`
	Profile        string  `json:"profile,omitempty" enum:"dynamic,strict" doc:"Strict uses pinned inputs and rejects volatile CEL functions."`
}

type MockPatch struct {
	Name           *string `json:"name,omitempty" minLength:"1" maxLength:"100"`
	Description    *string `json:"description,omitempty" maxLength:"1000"`
	ProjectID      *string `json:"project_id,omitempty"`
	Enabled        *bool   `json:"enabled,omitempty"`
	RecordRequests *bool   `json:"record_requests,omitempty"`
}

type MockFixtureInput struct {
	Name        string    `json:"name" minLength:"1" maxLength:"100"`
	PinnedClock time.Time `json:"pinned_clock" doc:"An explicit RFC 3339 clock exposed as pinned.clock and event.received_at."`
	PinnedID    string    `json:"pinned_id" minLength:"1" maxLength:"100" doc:"Stable fixture identity exposed as pinned.id and event.id."`
	Seed        int32     `json:"seed" doc:"Seed for a reproducible response sequence in strict mocks."`
}

type MockFixture struct {
	MockFixtureInput
	ID        string            `json:"id" format:"uuid"`
	URL       string            `json:"url" db:"-"`
	Scenarios map[string]string `json:"scenarios" doc:"Current scenario states. A missing state starts at started."`
}

type MockOpenAPI struct {
	Document map[string]any `json:"document"`
	Warnings []string       `json:"warnings"`
}

type MockImportInput struct {
	Document string `json:"document" minLength:"2" maxLength:"2097152" doc:"OpenAPI 3.0 or 3.1 document as JSON or YAML text. Only local $ref pointers are resolved."`
	Replace  bool   `json:"replace,omitempty" doc:"Delete the existing rules of the mock first."`
}

type MockImportResult struct {
	Created  int      `json:"created"`
	Warnings []string `json:"warnings"`
}

type MockVerifyInput struct {
	Method     string            `json:"method,omitempty" maxLength:"10" doc:"Match requests with this method."`
	Path       string            `json:"path,omitempty" maxLength:"512" doc:"Match requests whose path fits this pattern ({param} and trailing /* allowed)."`
	RuleID     string            `json:"rule_id,omitempty" format:"uuid" doc:"Match requests served by this rule."`
	Conditions *rules.Conditions `json:"conditions,omitempty"`
	Since      *time.Time        `json:"since,omitempty" doc:"Only consider requests received at or after this time."`
	Exactly    *int              `json:"exactly,omitempty" minimum:"0"`
	AtLeast    *int              `json:"at_least,omitempty" minimum:"0" doc:"Defaults to 1 when no expectation is given."`
	AtMost     *int              `json:"at_most,omitempty" minimum:"0"`
}

type MockVerifyResult struct {
	Passed     bool     `json:"passed"`
	Count      int      `json:"count" doc:"Number of matching recorded requests."`
	Expected   string   `json:"expected"`
	Examined   int      `json:"examined" doc:"Number of recorded requests inspected."`
	Incomplete bool     `json:"incomplete" doc:"True when more requests exist than the inspection limit."`
	EventIDs   []string `json:"event_ids" doc:"Identifiers of the first matching requests."`
}

type Template struct {
	ID          string   `json:"id"`
	Provider    string   `json:"provider"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Method      string   `json:"method"`
	Headers     []Header `json:"headers"`
	Body        string   `json:"body"`
	ContentType string   `json:"content_type"`
}

type SigningSpec struct {
	Provider          string                `json:"provider" enum:"none,github,stripe,shopify,standard_webhooks,hmac,slack,twilio,paddle,square"`
	Secret            string                `json:"secret,omitempty" maxLength:"1024" doc:"Secret to sign with. When empty and the target is an endpoint, its newest active secret is used."`
	HMAC              *signature.HMACPolicy `json:"hmac,omitempty"`
	Timestamp         *time.Time            `json:"timestamp,omitempty" doc:"Signed timestamp. Defaults to now. Set a past time to test expiry handling."`
	MessageID         string                `json:"message_id,omitempty" maxLength:"200"`
	UseEndpointPolicy bool                  `json:"use_endpoint_policy,omitempty" doc:"Sign with the verification policy and secret of the target endpoint."`
}

type SignatureInput struct {
	URL          string      `json:"url,omitempty" maxLength:"8192" doc:"Exact public notification URL for Twilio or Square. Used only as signing data, not fetched."`
	ContentType  string      `json:"content_type,omitempty" maxLength:"200"`
	Signing      SigningSpec `json:"signing"`
	EndpointID   string      `json:"endpoint_id,omitempty" format:"uuid" doc:"Endpoint whose policy or secret is used."`
	Body         string      `json:"body"`
	BodyEncoding string      `json:"body_encoding,omitempty" enum:"utf8,base64"`
}

type SignatureOutput struct {
	Headers []Header `json:"headers" doc:"Headers to attach to the request."`
}

type SendInput struct {
	TriggerWorkflow bool         `json:"trigger_workflow,omitempty" doc:"Allow configured internal workflow triggers. Requires workflows:trigger-internal."`
	Method          string       `json:"method,omitempty" maxLength:"10" default:"POST"`
	Path            string       `json:"path,omitempty" maxLength:"2048"`
	Query           string       `json:"query,omitempty" maxLength:"4096"`
	Headers         []Header     `json:"headers,omitempty" maxItems:"100"`
	Body            string       `json:"body,omitempty"`
	BodyEncoding    string       `json:"body_encoding,omitempty" enum:"utf8,base64"`
	Signing         *SigningSpec `json:"signing,omitempty"`
}

type SendResult struct {
	EventID            string `json:"event_id" format:"uuid"`
	ResponseStatus     int    `json:"response_status"`
	VerificationStatus string `json:"verification_status"`
	SchemaStatus       string `json:"schema_status"`
	Accepted           bool   `json:"accepted"`
	RouteCount         int    `json:"route_count"`
}

type TestTarget struct {
	Type string `json:"type" enum:"endpoint,mock,destination,url" doc:"endpoint and mock are served in-process; destination uses the outbound policy; url runs only from the CLI on your machine."`
	ID   string `json:"id,omitempty" format:"uuid"`
	URL  string `json:"url,omitempty" maxLength:"2048" doc:"For type url."`
}

type TestRequest struct {
	Method       string   `json:"method" minLength:"1" maxLength:"10"`
	Path         string   `json:"path,omitempty" maxLength:"2048"`
	Query        string   `json:"query,omitempty" maxLength:"4096"`
	Headers      []Header `json:"headers,omitempty" maxItems:"100"`
	Body         string   `json:"body,omitempty"`
	BodyEncoding string   `json:"body_encoding,omitempty" enum:"utf8,base64"`
}

type Assertion struct {
	Type   string `json:"type" enum:"status,header,body_json,body_contains,body_schema,response_time,verification,schema_valid,deliveries" doc:"What to check."`
	Name   string `json:"name,omitempty" maxLength:"256" doc:"Header name or JSON path, depending on type."`
	Op     string `json:"op,omitempty" enum:"equals,not_equals,contains,not_contains,prefix,suffix,regex,exists,not_exists,gt,gte,lt,lte,in" doc:"Comparison operator. Default equals."`
	Value  string `json:"value,omitempty" maxLength:"4096" doc:"Expected value. status accepts codes and classes (2xx)."`
	Schema any    `json:"schema,omitempty" doc:"JSON Schema for body_schema."`
}

type TestCase struct {
	CaptureInput  string       `json:"capture_input,omitempty" db:"capture_input" enum:"projected,original,unknown" doc:"Representation copied from the source event. Runs using original or unknown input require audited diagnostic access. Assertions from unknown input are protected."`
	ID            string       `json:"id" format:"uuid"`
	ProjectID     *string      `json:"project_id,omitempty" format:"uuid"`
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	Target        TestTarget   `json:"target"`
	Request       TestRequest  `json:"request"`
	Signing       *SigningSpec `json:"signing,omitempty"`
	Assertions    []Assertion  `json:"assertions"`
	SourceEventID *string      `json:"source_event_id,omitempty" format:"uuid"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	LastRun       *TestRun     `json:"last_run,omitempty" db:"-"`
	BodyRedacted  bool         `json:"body_redacted,omitempty" db:"-" doc:"True when the body in this response has the endpoint's body redaction applied. reveal=true returns the original."`
}

type TestCaseInput struct {
	Name        string       `json:"name" minLength:"1" maxLength:"200"`
	Description string       `json:"description,omitempty" maxLength:"2000"`
	ProjectID   *string      `json:"project_id,omitempty" format:"uuid"`
	Target      TestTarget   `json:"target"`
	Request     TestRequest  `json:"request"`
	Signing     *SigningSpec `json:"signing,omitempty"`
	Assertions  []Assertion  `json:"assertions" maxItems:"50"`
}

type TestCasePatch struct {
	Name        *string      `json:"name,omitempty" minLength:"1" maxLength:"200"`
	Description *string      `json:"description,omitempty" maxLength:"2000"`
	Target      *TestTarget  `json:"target,omitempty"`
	Request     *TestRequest `json:"request,omitempty"`
	Signing     *SigningSpec `json:"signing,omitempty"`
	Assertions  *[]Assertion `json:"assertions,omitempty" maxItems:"50"`
}

type TestFromEventInput struct {
	Name                    string      `json:"name,omitempty" maxLength:"200"`
	Target                  *TestTarget `json:"target,omitempty" doc:"Defaults to the endpoint that captured the event."`
	IncludeSensitiveHeaders bool        `json:"include_sensitive_headers,omitempty" doc:"Copy credential headers such as Authorization into the saved request."`
}

type AssertionResult struct {
	Assertion Assertion `json:"assertion"`
	Passed    bool      `json:"passed"`
	Skipped   bool      `json:"skipped,omitempty" doc:"True when the assertion does not apply to the target that was used (it then counts as passed)."`
	Actual    string    `json:"actual,omitempty"`
	Message   string    `json:"message,omitempty"`
}

type TestResponse struct {
	Status     int       `json:"status"`
	Headers    []Header  `json:"headers"`
	Body       EventBody `json:"body"`
	DurationMs int       `json:"duration_ms"`
	EventID    string    `json:"event_id,omitempty" doc:"Event recorded by the target endpoint or mock."`
}

// ReceiverOperation identifies a reserved request for recovery and reconciliation.
type ReceiverOperation struct {
	ID             string    `json:"id" format:"uuid"`
	Action         string    `json:"action" enum:"destination.test,alert.send,http_client.run,proxy.forward,proxy.mirror,contract.verify,performance.run"`
	Generation     string    `json:"generation" format:"uuid"`
	TransmissionID *string   `json:"transmission_id,omitempty" format:"uuid"`
	Status         string    `json:"status" enum:"pending,held,settled,cancelled"`
	CreatedAt      time.Time `json:"created_at"`
}

type TestRun struct {
	ReceiverOperation *ReceiverOperation `json:"receiver_operation,omitempty"`
	ResponseProtected bool               `json:"response_protected,omitempty" doc:"Receiver output, assertions and timing are withheld because the request used credentials or its credential history is unknown."`
	ID                string             `json:"id" format:"uuid"`
	TestCaseID        *string            `json:"test_case_id,omitempty" format:"uuid"`
	TestName          string             `json:"test_name"`
	Status            string             `json:"status" enum:"passed,failed,error"`
	Runner            string             `json:"runner" enum:"server,cli"`
	TargetLabel       string             `json:"target_label"`
	DurationMs        int                `json:"duration_ms"`
	Results           []AssertionResult  `json:"results"`
	Response          *TestResponse      `json:"response,omitempty"`
	Error             string             `json:"error"`
	ActorLabel        string             `json:"actor_label"`
	CreatedAt         time.Time          `json:"created_at"`
}

type TestRunRecovery struct {
	TestCaseID        string            `json:"test_case_id" format:"uuid"`
	ReceiverOperation ReceiverOperation `json:"receiver_operation" doc:"Ledger disposition when a test result is unavailable."`
}

type TestRunReport struct {
	TestCaseID  string            `json:"test_case_id" format:"uuid"`
	Status      string            `json:"status" enum:"passed,failed,error"`
	TargetLabel string            `json:"target_label,omitempty" maxLength:"2048"`
	DurationMs  int               `json:"duration_ms" minimum:"0"`
	Results     []AssertionResult `json:"results" maxItems:"50"`
	Response    *TestResponse     `json:"response,omitempty"`
	Error       string            `json:"error,omitempty" maxLength:"2000"`
}

type TestSuiteInput struct {
	TestCaseIDs []string `json:"test_case_ids,omitempty" maxItems:"200" doc:"Test cases to run. Empty runs every test case in the workspace (or project)."`
	ProjectID   string   `json:"project_id,omitempty" format:"uuid"`
}

type TestSuiteResult struct {
	Status     string            `json:"status" enum:"passed,failed,incomplete"`
	Total      int               `json:"total"`
	Passed     int               `json:"passed"`
	Failed     int               `json:"failed"`
	Errors     int               `json:"errors"`
	DurationMs int               `json:"duration_ms"`
	Runs       []TestRun         `json:"runs"`
	Recoveries []TestRunRecovery `json:"recoveries,omitempty"`
}

type SchemaValidateInput struct {
	Original bool   `json:"original,omitempty" doc:"Evaluate original event bytes in an audited diagnostic. Requires events:read, events:reveal and diagnostics:original."`
	Schema   any    `json:"schema" doc:"JSON Schema (draft 2020-12)."`
	Document any    `json:"document,omitempty" doc:"JSON value to validate."`
	EventID  string `json:"event_id,omitempty" format:"uuid" doc:"Validate the body of this event instead of document."`
}

type SchemaValidateResult struct {
	Valid  bool     `json:"valid"`
	Errors []string `json:"errors"`
}

type TimeBucket struct {
	Start     time.Time `json:"start"`
	Events    int64     `json:"events"`
	Succeeded int64     `json:"succeeded"`
	Failed    int64     `json:"failed"`
	Retries   int64     `json:"retries"`
}

type LatencyStats struct {
	Count int64   `json:"count"`
	P50   float64 `json:"p50_ms"`
	P90   float64 `json:"p90_ms"`
	P99   float64 `json:"p99_ms"`
	Max   float64 `json:"max_ms"`
}

type ActivityRow struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Total     int64  `json:"total"`
	Succeeded int64  `json:"succeeded"`
	Failed    int64  `json:"failed"`
}

type QueueStats struct {
	Pending          int64    `json:"pending"`
	Due              int64    `json:"due" doc:"Pending deliveries whose next attempt time has passed."`
	Running          int64    `json:"running"`
	Dead             int64    `json:"dead"`
	OldestDueSeconds *float64 `json:"oldest_due_seconds,omitempty" doc:"How long the oldest due delivery has been waiting."`
}

type Overview struct {
	WindowSeconds     int           `json:"window_seconds"`
	BucketSeconds     int           `json:"bucket_seconds"`
	Events            int64         `json:"events"`
	Attempts          int64         `json:"attempts"`
	Succeeded         int64         `json:"succeeded"`
	Failed            int64         `json:"failed"`
	Retries           int64         `json:"retries"`
	Lost              int64         `json:"lost"`
	DeadLettered      int64         `json:"dead_lettered" doc:"Deliveries that entered the dead-letter state in the window."`
	InvalidSignatures int64         `json:"invalid_signatures"`
	Latency           LatencyStats  `json:"latency"`
	Queue             QueueStats    `json:"queue"`
	Buckets           []TimeBucket  `json:"buckets"`
	Endpoints         []ActivityRow `json:"endpoints"`
	Destinations      []ActivityRow `json:"destinations"`
}

type Instance struct {
	OIDCEnabled             bool   `json:"oidc_enabled"`
	Version                 string `json:"version"`
	SetupRequired           bool   `json:"setup_required" doc:"True until the first instance administrator is created."`
	SingleUser              bool   `json:"single_user"`
	Registration            string `json:"registration" enum:"closed,invite,open"`
	Demo                    bool   `json:"demo"`
	BaseURL                 string `json:"base_url"`
	IngestBaseURL           string `json:"ingest_base_url"`
	OutboundMode            string `json:"outbound_mode" enum:"strict,trusted"`
	DestinationVerification string `json:"destination_verification" enum:"off,required"`
	MaxBodyBytes            int    `json:"max_body_bytes"`
}

type Me struct {
	User       User        `json:"user"`
	Workspaces []Workspace `json:"workspaces"`
}

// ReplaySequence pins recorded order and relative spacing to an approved receiver.
type ReplaySequence struct {
	StartDelaySeconds int    `json:"start_delay_seconds,omitempty" minimum:"0" maximum:"60"`
	EnvironmentID     string `json:"environment_id,omitempty" format:"uuid"`
	DestinationKey    string `json:"destination_key,omitempty" pattern:"^[a-zA-Z_][a-zA-Z0-9_]{0,63}$" doc:"A saved environment variable whose value is the destination ID. Capture content cannot select a variable or URL."`
}

type SequenceReplayItem struct {
	Position            int        `json:"position"`
	DeliveryID          string     `json:"delivery_id" format:"uuid"`
	EventID             string     `json:"event_id" format:"uuid"`
	DestinationID       string     `json:"destination_id" format:"uuid"`
	DestinationRevision int64      `json:"destination_revision"`
	EnvironmentID       *string    `json:"environment_id,omitempty" format:"uuid"`
	EnvironmentRevision *int64     `json:"environment_revision,omitempty"`
	DueAt               time.Time  `json:"due_at"`
	Status              string     `json:"status" enum:"pending,running,succeeded,dead,cancelled,held,evidence_unavailable,confirmed_received,confirmed_not_received"`
	TransmissionID      *string    `json:"transmission_id,omitempty" format:"uuid"`
	SettledAt           *time.Time `json:"settled_at,omitempty"`
}
