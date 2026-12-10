package httpapi

import (
	"maps"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

var problemHints = map[string]string{
	"source_drift":                        "Review and reconcile the source environment before promoting it.",
	"stale_plan":                          "Generate and review a fresh configuration plan.",
	"plan_expired":                        "Generate and review a fresh configuration plan.",
	"invalid_capability":                  "Supply a current enrollment, tunnel session or subscriber credential.",
	"tunnel_session_active":               "Use explicit takeover to replace the active session.",
	"tunnel_lease_expired":                "Reconnect the same tunnel generation.",
	"stale_tunnel_lease":                  "Reconnect the named tunnel using its enrollment credential.",
	"transmission_active":                 "Wait until the current transmission window closes.",
	"execution_capacity":                  "Wait for capacity or request a smaller operation.",
	"audit_unavailable":                   "Retry when audit storage is available.",
	"invalid_approval_body":               "Provide the JSON request reviewed by the approver.",
	"approval_required":                   "Obtain a single-use approval from another workspace administrator.",
	"invalid_reset_link":                  "Ask the instance administrator for a new one-hour reset link.",
	"oidc_unavailable":                    "Ask the operator to check issuer discovery and the configured endpoints.",
	"invalid_oidc":                        "Start single sign-on again in the same browser.",
	"oidc_account_unavailable":            "Ask the operator to review account linking and signup policy.",
	"mfa_challenge_required":              "Submit the challenge and an authenticator or recovery code to POST /auth/mfa/complete.",
	"mfa_required":                        "Enroll an authenticator in account settings before using this workspace.",
	"invalid_mfa":                         "Check your authenticator time, or sign in again and use an unused recovery code.",
	"fresh_session_required":              "Sign in again before changing account security.",
	"active_deliveries":                   "Cancel or finish active deliveries before deleting the event.",
	"already_set_up":                      "Sign in to the existing installation.",
	"auth_required_for_new_origin":        "Choose credentials explicitly for the new origin.",
	"bad_request":                         "Correct the request and send it again.",
	"client_closed_request":               "Open a new request if you still need the result.",
	"confirmation_required":               "Review the preview and confirm the operation.",
	"conflict":                            "Read the current state before retrying.",
	"cross_origin_request":                "Use the configured origin for session requests.",
	"destination_archived":                "Restore the destination or select another one.",
	"destination_changed":                 "Read the new destination and repeat verification.",
	"destination_not_allowed":             "Select a URL permitted by the outbound policy.",
	"destination_unusable":                "Choose an active verified destination.",
	"destination_unverified":              "Verify the destination before sending traffic.",
	"diagnosis_not_applicable":            "Inspect the delivery state and its recorded attempts.",
	"email_taken":                         "Sign in with the existing account.",
	"endpoint_archived":                   "Restore the endpoint or choose another one.",
	"endpoint_not_found":                  "Check the endpoint URL.",
	"ip_not_allowed":                      "Send from an allowed network or ask a workspace administrator to update the endpoint CIDRs.",
	"endpoint_paused":                     "Resume the endpoint before sending requests.",
	"error":                               "Check the request ID with the operator.",
	"forbidden":                           "Ask a workspace owner to review your access.",
	"gateway_capacity":                    "Retry the request after the Retry-After interval.",
	"gateway_replay_requires_destination": "Preview and review a direct-destination replay.",
	"gone":                                "Select a resource that is still available.",
	"idempotency_in_progress":             "Retry the same request after Retry-After.",
	"idempotency_key_reused":              "Use a new key for a different request.",
	"incomplete_recording":                "Select a complete upstream recording without receiver credentials.",
	"unrepresentable_recording":           "Select a recording whose fields can be safely reproduced as a mock.",
	"evidence_unavailable":                "Use independently retained receiver evidence if available.",
	"idempotency_response_unavailable":    "Inspect the original operation before starting another one.",
	"insufficient_role":                   "Ask an owner for a role that permits this operation.",
	"insufficient_scope":                  "Use a token with the required scope.",
	"internal_error":                      "Give the request ID to the operator.",
	"invalid_credentials":                 "Check the sign-in credentials.",
	"invalid_token":                       "Replace the invalid or revoked token.",
	"last_owner":                          "Assign another owner first.",
	"limit_exceeded":                      "Remove unused resources before creating more.",
	"method_not_allowed":                  "Choose a method listed for this path.",
	"not_acceptable":                      "Request a documented response media type.",
	"not_cancellable":                     "Read the current delivery status.",
	"not_found":                           "Check the resource ID and selected workspace.",
	"not_retryable":                       "Check the current delivery status.",
	"nothing_to_replay":                   "Change the selection and preview the replay again.",
	"payload_too_large":                   "Reduce the request size.",
	"precondition_failed":                 "Reload the resource and review your changes.",
	"quota_exceeded":                      "Free storage or ask the owner to raise the quota.",
	"rate_limited":                        "Wait for Retry-After before sending another request.",
	"reveal_not_permitted":                "Use a member account with the events:reveal scope.",
	"reviewed_replay_required":            "Create a replay after reviewing the current destination and source projection.",
	"session_expired":                     "Sign in again.",
	"session_required":                    "Use a user session rather than an API token.",
	"timeout":                             "Retry with backoff after checking the operation status.",
	"transform_failed":                    "Correct the transformation and preview it again.",
	"unauthorized":                        "Sign in or supply a valid bearer token.",
	"unavailable":                         "Retry later with backoff.",
	"unsupported_media_type":              "Send a documented Content-Type.",
	"validation_failed":                   "Correct the fields listed in the problem details.",
	"verification_budget_exhausted":       "Wait five minutes before requesting another verification probe.",
	"workspace_expired":                   "Choose an active workspace.",
	"workspace_not_found":                 "Choose a workspace you belong to.",
	"workspace_required":                  "Set the X-WrongEndpoint-Workspace header.",
}

func (Error) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	c := s.Properties["code"]
	var meanings []string
	for _, k := range slices.Sorted(maps.Keys(problemHints)) {
		c.Enum = append(c.Enum, k)
		meanings = append(meanings, k+": "+problemHints[k])
	}
	c.Description += "\n\n" + strings.Join(meanings, "\n")
	return s
}
