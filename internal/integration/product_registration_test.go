package integration

// Product conformance cases. Keys name concrete mux bindings, transaction
// owners, encrypted fields and transport construction sites. The tests discover
// the other side of each comparison from production code or the running store.
var rawRoutes = []string{
	"apiMux GET /api/v1/stream", "apiMux /api/", "root /api/", "root /in/", "root /mock/",
	"root GET /llms.txt", "root GET /healthz", "root GET /readyz", "root GET /metrics",
	"root /demo/sink/", "root /",
}

var requiredAudits = []string{
	"setup-instance workspace.create", "create-workspace workspace.create",
	"register-account invitation.accept", "accept-invitation invitation.accept",
	"changeMember action", // member.update and member.remove share the transaction
	"reset-member-mfa member.mfa_reset",
}

// Fields are keyed by the store operation that seals them. An event body can
// also hold plaintext when workspace sealing is disabled.
var ciphertextOwners = map[string][]string{
	"internal/store.AddEndpointSecret":   {"endpoint_secrets.ciphertext"},
	"internal/store.sealAuth":            {"destinations.auth_ciphertext"},
	"internal/store.sealTestCaseHeaders": {"test_cases.sensitive_ciphertext"},
	"internal/store.BeginEnrollment":     {"user_mfa.secret"},
	"internal/store.SaveOIDCLogin":       {"oidc_logins.verifier_secret"},
	"internal/store.sealEvent":           {"events.sealed_meta", "events.sealed_details", "events.body"},
}

// All other binary columns in the migrated product schema.
var otherBinaryFields = []string{
	"sessions.token_hash", "invitations.token_hash", "api_tokens.token_hash",
	"idempotency_keys.request_hash", "idempotency_keys.response",
	"deliveries.body_override", "delivery_attempts.response_body",
	"user_mfa.challenge_hash", "mfa_recovery_codes.code_hash",
	"oidc_logins.state_hash", "oidc_logins.browser_hash", "password_reset_links.token_hash",
}

var transportSites = []string{
	"internal/delivery.execute outbound.Request", "internal/delivery.send outbound.Request",
	"internal/httpapi.registerRouting outbound.Request", "internal/httpapi.runTestCase outbound.Request",
	// Verification can dispatch a challenge POST and a well-known GET.
	"internal/httpapi.verifyOwnership outbound.Request", "internal/httpapi.verifyOwnership outbound.Request",
	"internal/outbound.Do RoundTrip",
	"internal/outbound.NewClient net.Dialer", "internal/outbound.NewClient net/http.Transport",
	"internal/cli.newForwarder net.Dialer", "internal/cli.newForwarder net/http.Transport",
	"internal/cli.newForwarder net/http.Client", "internal/cli.runLocal net/http.Client",
	"internal/httpapi.issuer net/http.Client", "cmd/wrongendpoint-server.healthcheck net/http.Client",
	"pkg/client.New net/http.Client", "pkg/client.Stream net/http.Client",
}

var configurationKinds = []string{"endpoint", "destination", "route", "mock", "mock_rule", "test_case"}
