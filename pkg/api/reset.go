package api

import "time"

type ResetLink struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}
type ResetAudit struct {
	ID             string     `json:"id"`
	UserID         *string    `json:"user_id,omitempty"`
	IssuedBy       *string    `json:"issued_by,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	UsedAt         *time.Time `json:"used_at,omitempty"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	IssueRequestID string     `json:"issue_request_id"`
	UseRequestID   *string    `json:"use_request_id,omitempty"`
}
