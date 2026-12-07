# Threat model

This document lists what WrongEndpoint protects, who can attack it, what the product
does about each threat, and what it does not do. It is written for operators and for
reviewers.

## What the system is

WrongEndpoint accepts HTTP requests from anyone who has an endpoint URL, stores them, and
sends HTTP requests to URLs that its users define. Both properties make it an attractive
target:

- It stores payloads that often contain personal data and credentials.
- It is a server that sends requests on behalf of users. Without controls it is a
  server-side request forgery (SSRF) tool.

## Assets

| Asset | Why it matters |
|---|---|
| Captured events (headers and bodies) | Can contain personal data, tokens, signatures |
| Signing secrets and destination credentials | Allow an attacker to forge webhooks or call destinations |
| Sessions and API tokens | Give access to a workspace |
| The network position of the server | Can reach internal services and cloud metadata |
| The audit log | Evidence of who did what |
| Availability of ingest | Senders stop retrying after some time |

## Actors

| Actor | Capabilities |
|---|---|
| Anonymous internet user | Can send any request to `/in/*`, `/mock/*`, the login page |
| Webhook sender | Knows one endpoint URL. Controls the full request |
| Workspace member | Authenticated. Can define destinations, routes, mocks, responses |
| Member of another workspace | Authenticated on the same installation |
| Destination server | Receives deliveries. Controls its response and its DNS |
| Network attacker | Can observe or change traffic that is not protected by TLS |
| Operator | Controls the host, the database and `WE_SECRET_KEY`. Trusted |

## Trust boundaries

1. Internet → ingest and mock endpoints. Input is untrusted.
2. Browser or API client → REST API. Authenticated, authorized for each operation.
3. Server → destinations. The URL is user input. The response is untrusted.
4. Server → PostgreSQL. Trusted. Parameterized SQL only.
5. Workspace ↔ workspace. No data may cross.

## Threats and controls

### T1. Server-side request forgery through destinations

A member creates a destination that points at an internal address, for example
`http://169.254.169.254/` or `http://localhost:5432/`.

Controls:

- All outbound requests use `internal/outbound`. There is no other HTTP client for
  user-defined URLs.
- In `strict` mode (the default), the server refuses loopback, private, link-local,
  carrier-grade NAT, multicast, reserved and documentation ranges, for IPv4 and IPv6.
  IPv6 addresses outside the global unicast range 2000::/3 are refused, except NAT64.
  IPv4-mapped, IPv4-compatible, IPv4-translated, 6to4 and NAT64 addresses are unwrapped,
  and the IPv4 rules apply to the embedded address.
- Cloud metadata addresses are refused in every mode, including `trusted`.
- The check runs on the resolved address in the dialer, at connection time. This defeats
  DNS rebinding: a name that passes validation and then resolves to an internal address
  is refused when the connection is made.
- Redirects are not followed. A public destination cannot redirect the server to an
  internal address.
- Environment proxy variables are ignored.
- In `strict` mode only ports 80 and 443 are allowed, unless the operator sets
  `WE_OUTBOUND_ALLOW_PORTS`.
- Operators can add `WE_OUTBOUND_DENY_CIDRS`, `WE_OUTBOUND_ALLOW_CIDRS`,
  `WE_OUTBOUND_ALLOW_HOSTS` and `WE_OUTBOUND_REQUIRE_HTTPS`.
- The policy is checked when a destination is saved and again for every delivery.

Residual risk:

- In `trusted` mode a member can reach private addresses. Use `trusted` only when every
  member is allowed to reach your network.
- A destination on the public internet still receives requests from your server address.
  See T2.

Tests: `internal/outbound` unit tests, `TestOutboundPolicyOnDestinations`,
`TestOutboundPolicyEnforcedAtDeliveryTime`.

### T2. Using the server to attack a third party

A member points a destination at a system they do not own and replays events at it.

Controls:

- Destination ownership verification (`WE_DESTINATION_VERIFICATION=required`). A
  destination must answer a challenge or serve a well-known file before it receives
  deliveries. This is the default when registration is open. Demo mode turns it off,
  because demo forwarding reaches only the built-in sink.
- Per-destination rate limit and concurrency limit.
- Bulk replays above 25 deliveries require a single-use approval from another workspace administrator.
- Demo mode restricts forwarding to the built-in sink of the same installation.

Residual risk: with verification `off`, a member can send requests to any public URL.
This is the same capability as `curl`. Turn verification on for shared installations.

Changing a destination's origin requires an explicit credential choice. Send new credentials or `auth: {"type":"none"}` to clear them. Only an administrator can keep the old credentials with `keep_auth: true`; the audit entry records both hosts. A path-only change keeps the credentials. See `TestDestinationURLChangeRequiresAuthForNewOrigin`.

### T3. Forwarding loops

A route forwards to an endpoint of the same installation, which forwards again.

Each delivery carries `X-Wrongendpoint-Hops`. Public HTTP ingest refuses marked returns
with status `508` before storing or routing them. The worker treats this status as terminal.
The `/internal/` namespace refuses returns on both origins.

Test: `TestForwardingLoopProtection`.

### T4. Cross-workspace access

A member of workspace A reads or changes data of workspace B by guessing identifiers.

Controls:

- Every store method takes the workspace identifier and uses it in the `WHERE` clause.
- Composite foreign keys with `workspace_id` on every reference between tenant tables.
- A resource of another workspace answers `404`, the same as a missing resource.
- API tokens are bound to one workspace.
- The live stream is filtered by workspace on the server.

Test: `TestWorkspaceIsolation` calls every operation that takes an identifier with the
identifiers of another workspace and requires `404` and no side effect.

### T5. Stolen database or backup

Controls:

- Signing secrets and destination credentials are encrypted with AES-256-GCM. The key is
  derived from `WE_SECRET_KEY` with HKDF. The ciphertext is bound to its workspace and
  its record, so a value cannot be moved to another record.
- Passwords are hashed with Argon2id.
- API tokens and session identifiers are stored as SHA-256 hashes.

Event headers, query strings and bodies are clear by default. A workspace owner can seal new event rows. AES-GCM uses a workspace-derived key and authenticates each part against its workspace, event ID and purpose. Sealed summaries do not need to read the body. Their search index contains only the lower-case path.

The path, payload size, method, time and outcome remain visible. Earlier rows, delivery evidence, saved tests, exports and copies at destinations are separate data. This setting does not encrypt the entire database. Use disk encryption, protect backups and set a short retention. Keep `WE_SECRET_KEY` outside the backup: without that key sealed payloads cannot be recovered.

### T6. Secrets shown in the user interface or in exports

Captured requests contain `Authorization` headers, cookies and personal data.

Controls:

- Credential headers and credential-like query parameters are masked by default in the
  event detail, the event list, the live stream, delivery attempts and request previews.
- Endpoints can define more headers, JSON fields and patterns to mask. The same masks
  apply to delivery attempts and request previews.
- A destination's `Set-Cookie` response header is masked in delivery attempts and in
  stored test runs.
- A test case created from an event leaves out credential headers, the redacted headers
  and the values of credential-like query parameters, unless the user reveals them.
- To see original values a user needs the member role, and an API token needs the
  `events:reveal` scope. Each reveal is written to the audit log.
- The cURL export omits credentials unless the user reveals them.
- Signing secrets are write-only in the API. They are never returned after creation.

- Search does not match the values of credential headers or of credential-like query
  parameters. A user cannot use search to test guesses about them.

Residual risk:

- Redaction is a display filter. The original bytes are stored, because signature
  verification and replay need them.
- Search matches the body text as received, and the values of headers that an endpoint
  masks by configuration. A user who can search can test guesses about those values. Do
  not rely on configured redaction to hide a value from members of the workspace.
- A test case created with `include_sensitive_headers` keeps credential headers. The
  reveal is audited once, when the test case is created; afterwards every viewer can read
  the test case. A test case also keeps the exact body, including redacted fields.

### T7. Stored cross-site scripting through captured or configured content

A sender puts HTML in a payload. A member configures an HTML response for an endpoint or
a mock.

Controls:

- The web application renders payloads as text. It does not use `dangerouslySetInnerHTML`.
- The application sends a strict Content-Security-Policy.
- Responses of ingest and mock endpoints carry `Content-Security-Policy: sandbox` and
  `X-Content-Type-Options: nosniff`.
- Operators can serve ingest and mock endpoints from a separate origin
  (`WE_INGEST_BASE_URL`). Then user-defined responses never run in the origin of the
  application. We recommend this for shared installations.
- The session cookie is host-only, `HttpOnly`, and `SameSite=Lax`. Separate origins
  require distinct hostnames. On a shared origin, the ingress policy removes platform
  cookies, bearer credentials, referrers and platform headers before capture or mock
  evaluation. Unrelated repeated fields retain their order.
- Public responses enforce `no-store` and `no-referrer` and suppress redirects and cookie
  writes. Access logs identify the route by its registered pattern.

Tests include `TestOperationalEndpointsAndHostSeparation`, `TestDataPlaneCredentialBoundary`
and `TestDataRoutePolicy`.

### T8. Cross-site request forgery

Controls: `http.CrossOriginProtection` rejects cross-origin state-changing requests that
carry a session cookie. Requests with a bearer token are not affected, because browsers
do not attach them automatically.

Test: `TestCrossOriginProtection`.

### T9. Account takeover

Controls:

- Argon2id password hashing. Minimum password length.
- Rate limit on login by client address and by account. The account limit also means
  that anyone can slow down sign-in for a known email address.
- Sessions are random, stored hashed, expire after 30 days, and can be revoked.
- Invitations are single-use, expire after 7 days, and are stored hashed.
- API tokens act with the current role of the user who owns them. Only that user can
  rotate a token, and a token cannot rotate a token with wider scopes. Administrators can
  revoke any token of the workspace.
- The first account needs `WE_SETUP_TOKEN`.

[Authenticator MFA](authentication.md) supports time-based codes and single-use recovery codes. A password alone does not issue a session for an enrolled account. The code limit and replay checks use database state shared by all API processes. A workspace can require MFA for sessions; bearer tokens remain independent credentials. There is no password reset by email.

### T10. Denial of service

| Vector | Control |
|---|---|
| Large bodies | `WE_MAX_BODY_BYTES`, and a lower limit per workspace |
| High request rate on one endpoint | Token bucket per endpoint. Answers `429` |
| Storage exhaustion | Event and byte quota per workspace. Retention |
| API abuse | Rate limit per client address (`WE_API_RATE_PER_SEC`) |
| Expensive rule expressions | CEL cost limit and evaluation timeout |
| Deeply nested JSON | Depth and size limits in the decoder |
| Slow destinations | Timeouts. Per-destination concurrency limit. Response size limit |
| Many live connections | Limit of 200 streams per workspace |
| Slow database queries | `statement_timeout` of 30 s |
| Export abuse | Export is rate limited |

Residual risk: the rate limits are per process and per address. They do not stop a
distributed attack. Put a reverse proxy or a CDN with its own limits in front of a public
installation.

### T11. Forged webhooks

Control: signature verification for GitHub, Stripe, Shopify, Standard Webhooks, generic HMAC and [six additional providers](signature-providers.md). MAC comparisons are constant-time. Discord and SendGrid use public-key verification. Timestamp tolerance limits replay of an old
signed request. Secret rotation keeps the old secret valid for a set time.

Without signature verification, a request that passes the endpoint's other controls does not need proof of sender identity. The endpoint URL contains
an unguessable token, but a URL is not a secret: it appears in logs and provider
dashboards.

### T12. Stale or duplicate workers

Control: fenced completion, described in [architecture.md](architecture.md) and checked
by the TLA+ model and by `TestStaleWorkerCannotOverwriteDelivery`.

### T13. Spoofed client address

Control: `X-Forwarded-For` is used only when the direct peer is in `WE_TRUSTED_PROXIES`.

That resolved address is also used by the [endpoint sender allowlist](operations.md#endpoint-sender-ip-allowlist). A misconfigured trusted proxy can cause the wrong address to be accepted; CIDRs do not prove a sender's identity. A denied capture creates no event or delivery.

Tests: `TestClientAddressAndProxyTrust`, `TestEndpointIPAllowlistUsesTrustedClientAndStoresNothingOnDenial`, `TestAllowlistChangeDuringBodyReadIsAppliedBeforeInsert`.

### T14. Public demo abuse

Controls in demo mode (`WE_DEMO=true`):

- Each visitor gets a separate temporary workspace with synthetic data.
- Workspaces expire (`WE_DEMO_TTL_MINUTES`) and are deleted.
- Forwarding is restricted to `/demo/sink/` on the same installation.
- Quotas and rate limits are low.
- Registration is closed.

Test: `TestDemoMode`.

### T15. MCP and automation

An AI agent that uses the MCP server acts with the permissions of its API token.

Controls:

- The MCP server uses the public API only. It has no extra privileges.
- MCP tools that write or send require `confirm=true` and a single-use nonce issued by
  a different workspace administrator. The server checks the principal, workspace
  revision, action, exact request, expiry and start budget before execution.
- Give the agent a token with the smallest set of scopes.

Residual risk: captured payloads are attacker-controlled text. An agent that reads them
can be the target of prompt injection. Do not give an agent write scopes that you would
not give to the sender of the webhook.

## Limitations

The product does **not** provide:

- Retroactive encryption of old events or the whole database. Use disk encryption.
- Multi-factor authentication, single sign-on, or SCIM.
- Password reset by email. The server sends no email.
- Tamper-proof audit logs. An operator with database access can change them.
- Protection from a malicious operator.
- A distributed rate limiter or DDoS protection.
- An external security audit. None has been done.

## Reporting

See [SECURITY.md](../SECURITY.md).
