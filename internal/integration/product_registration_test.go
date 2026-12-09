package integration

// Product conformance cases. Keys name concrete mux bindings, transaction
// owners, encrypted fields and transport constructors and sends. The tests discover
// the other side of each comparison from production code or the running store.
var rawRoutes = []string{
	"apiMux GET /api/v1/stream", "apiMux /api/", "root /api/", "root /in/", "root /mock/",
	"root GET /llms.txt", "root GET /healthz", "root GET /readyz", "root GET /metrics",
	"root /demo/sink/", "root /internal/", "root /internal/return/{endpoint}", "root /", "RouteMux.Handle pattern",
}

var transactionalAudits = []string{
	"setup-instance workspace.create", "create-workspace workspace.create",
	"register-account invitation.accept", "accept-invitation invitation.accept",
	"update-member member.update", "remove-member member.remove",
	"reset-member-mfa member.mfa_reset",
}

var handlerAudits = []string{
	"create-environment environment.create",
	"create-environment-secret environment_secret.create",
	"rotate-environment-secret environment_secret.rotate",
	"revoke-environment-secret environment_secret.revoke",
	"create-auth-profile auth_profile.create",
	"update-auth-profile auth_profile.update",
	"revoke-auth-profile auth_profile.revoke",
	"test-auth-profile auth_profile.test",
	"reconcile-effect effect.reconcile",
	"diagnose-auth-profile-effect auth_profile.receiver_diagnose",
	"reveal-delivery-receiver delivery.receiver_reveal",
	"diagnose-delivery delivery.receiver_diagnose",
	"approve-agent-action approval.issue",
	"run-test-case event.diagnose", "run-test-suite event.diagnose", "list-test-runs event.diagnose", "get-test-run event.diagnose",
	"preview-route event.diagnose", "validate-schema event.diagnose", "verify-event event.diagnose",
	"add-endpoint-secret endpoint.secret.add",
	"cancel-delivery delivery.cancel",
	"create-alert-rule alert.create",
	"create-destination destination.create",
	"create-endpoint endpoint.create",
	"create-invitation invitation.create",
	"create-mock mock.create",
	"create-project project.create",
	"create-replay replay.create",
	"create-route route.create",
	"create-test-case-from-event event.reveal",
	"create-token token.create",
	"delete-alert-rule alert.delete",
	"delete-destination destination.delete",
	"delete-endpoint endpoint.delete",
	"delete-endpoint-secret endpoint.secret.remove",
	"delete-event event.delete",
	"delete-events event.delete",
	"delete-mock mock.delete",
	"delete-project project.delete",
	"delete-route route.delete",
	"download-event-body event.download",
	"export-data workspace.export",
	"inspect-portable-resource portable.inspect", "approve-portable-resource portable.approve", "revoke-portable-resource portable.revoke",
	"attest-destination destination.attest", "revoke-destination-attestation destination.revoke_attestation",
	"export-event-curl event.reveal",
	"get-event event.reveal",
	"get-test-case test_case.reveal",
	"import-mock-openapi mock.import_openapi",
	"replace-alert-rule alert.update",
	"retry-delivery delivery.retry",
	"revoke-invitation invitation.revoke",
	"revoke-token token.revoke",
	"rotate-endpoint-url endpoint.rotate_url",
	"rotate-token token.rotate",
	"test-destination destination.test", "test-destination destination.receiver_reveal", "run-test-case destination.test", "run-test-suite destination.test",
	"update-destination destination.update",
	"update-endpoint endpoint.update",
	"update-mock mock.update",
	"update-route route.update",
	"update-workspace workspace.update",
	"verify-destination destination.verify", "verify-destination destination.verify",
	"create-publisher publisher.create", "add-publisher-topic publisher.topic_add",
	"create-publisher-customer publisher.customer_create", "issue-subscriber-portal publisher.portal_issue",
	"revoke-subscriber-portal publisher.portal_revoke", "create-publisher-subscription publisher.subscription_create",
	"revoke-publisher-subscription publisher.subscription_revoke", "rotate-publisher-key publisher.key_rotate", "retire-publisher-key publisher.key_retire",
	"abandon-publisher-hold publisher.hold_abandon", "abandon-tunnel-hold tunnel.hold_abandon",
	"publish-webhook publisher.publish", "retry-publisher-delivery publisher.delivery_retry",
	"update-subscriber-subscription publisher.subscription_state",
	"create-named-tunnel tunnel.create", "issue-tunnel-enrollment tunnel.enrollment_issue",
	"revoke-tunnel-enrollment tunnel.revoke", "create-tunnel-binding tunnel.binding_create",
	"revoke-tunnel-binding tunnel.binding_revoke", "start-tunnel-execution tunnel.job_start",
	"start-tunnel-mirror tunnel.job_start", "start-tunnel-return tunnel.job_start",
	"cancel-tunnel-job tunnel.job_cancel", "connect-tunnel-agent tunnel.connect",
	"poll-tunnel-agent tunnel.dispatch", "report-tunnel-result tunnel.settle",
}

// Fields are keyed by the store operation that seals them. An event body can
// also hold plaintext when workspace sealing is disabled.
var ciphertextOwners = map[string][]string{
	"internal/store.RotatePublisherKey":        {"publisher_signing_keys.ciphertext"},
	"internal/store.Publish":                   {"publications.payload_ciphertext"},
	"internal/store.sealEnvironmentCredential": {"environment_secrets.ciphertext"},
	"internal/store.AddEndpointSecret":         {"endpoint_secrets.ciphertext"},
	"internal/store.sealAuth":                  {"destinations.auth_ciphertext"},
	"internal/store.sealTestCaseHeaders":       {"test_cases.sensitive_ciphertext"},
	"internal/store.BeginEnrollment":           {"user_mfa.secret"},
	"internal/store.SaveOIDCLogin":             {"oidc_logins.verifier_secret"},
	"internal/store.sealEvent":                 {"events.sealed_meta", "events.sealed_details", "events.body"},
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
	"internal/delivery.writePublication outbound.Request", "internal/delivery.writePublication outbound.Client.Do",
	"internal/cli.dispatchTunnel outbound.Request", "internal/cli.dispatchTunnel outbound.Client.Do",
	"internal/delivery.executeProfileEffect outbound.Request",
	"internal/delivery.executeProfileEffect outbound.Client.Do",
	"internal/delivery.execute outbound.Request", "internal/delivery.send outbound.Request",
	"internal/httpapi.registerRouting outbound.Request", "internal/httpapi.runTestCase outbound.Request",
	// Verification can dispatch a challenge POST and a well-known GET.
	"internal/httpapi.verifyOwnership outbound.Request", "internal/httpapi.verifyOwnership outbound.Request",
	"internal/outbound.roundTrip RoundTrip",
	"internal/outbound.NewClient net.Dialer", "internal/outbound.NewClient net/http.Transport",
	"internal/outbound.HTTPClient net/http.Client", "cmd/wrongendpoint-server.healthcheck net/http.Client",
	"cmd/wrongendpoint-server.healthcheck net/http.Client.Get",
	"cmd/wrongendpoint-server.healthcheck DialTimeout",
	"pkg/client.New net/http.Client", "pkg/client.Stream net/http.Client",
	"pkg/client.do net/http.Client.Do", "pkg/client.Stream net/http.Client.Do",
	"pkg/client.AgentGuide net/http.Client.Do", "pkg/client.ExportStream net/http.Client.Do",
	"internal/cli.forward net/http.Client.Do", "internal/cli.runLocal net/http.Client.Do",
	"internal/delivery.SendDestination outbound.Client.Do", "internal/delivery.execute outbound.Client.Do",
	"internal/httpapi.verifyOwnership outbound.Client.Do", "internal/httpapi.verifyOwnership outbound.Client.Do",
}

var configurationKinds = []string{"endpoint", "destination", "route", "mock", "mock_rule", "test_case", "named_tunnel", "tunnel_binding"}
