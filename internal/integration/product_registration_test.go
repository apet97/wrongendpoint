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
	"import-postman-environment environment.postman_import", "export-postman-environment environment.postman_export",
	"set-client-environment-variables environment.client_variables_save",
	"create-capture-share event.share", "revoke-capture-share event.share_revoke", "get-shared-capture event.share_read",
	"save-capture-observer capture_observer.save",
	"create-mapping-profile mapping.save", "revise-mapping-profile mapping.save", "preview-mapping event.diagnose",
	"create-client-collection http_client.collection_create", "create-client-request http_client.request_save",
	"update-client-request http_client.request_save", "run-client-request http_client.run", "run-client-request http_client.chain",
	"reveal-client-result http_client.result_reveal", "import-client-collection http_client.import", "export-client-request http_client.export", "export-client-collection http_client.export",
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
}

// Fields are keyed by the store operation that seals them. An event body can
// also hold plaintext when workspace sealing is disabled.
var ciphertextOwners = map[string][]string{
	"internal/store.PinRenderedTransform":      {"deliveries.rendered_transform"},
	"internal/store.SaveClientResult":          {"client_runs.result_ciphertext"},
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
	"capture_shares.token_hash",
	"sessions.token_hash", "invitations.token_hash", "api_tokens.token_hash",
	"idempotency_keys.request_hash", "idempotency_keys.response",
	"deliveries.body_override", "delivery_attempts.response_body",
	"user_mfa.challenge_hash", "mfa_recovery_codes.code_hash",
	"oidc_logins.state_hash", "oidc_logins.browser_hash", "password_reset_links.token_hash",
}

var transportSites = []string{
	"internal/httpapi.clientWire outbound.Request", "internal/httpapi.runClientRequest outbound.Request",
	"internal/outbound.webSocket Dial", "internal/outbound.webSocket net/http.Client",
	"internal/delivery.ExecuteProfileEffect outbound.Request",
	"internal/delivery.ExecuteProfileEffect outbound.Client.Do",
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
	"internal/delivery.SendPreparedDestination outbound.Client.Do", "internal/delivery.execute outbound.Client.Do",
	"internal/httpapi.verifyOwnership outbound.Client.Do", "internal/httpapi.verifyOwnership outbound.Client.Do",
}

var configurationKinds = []string{"endpoint", "destination", "route", "mock", "mock_rule", "test_case"}
