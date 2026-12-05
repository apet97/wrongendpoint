# Account security

## Password reset without email

Only the setup account can create a password reset link. Sign in within the last ten minutes, open **Settings → Account → Password reset links**, verify the person's identity, enter their account email, and send the generated link through a private channel. A workspace owner, a workspace administrator, and an API token cannot grant a reset. The installation sends no email. An SSO-only account that has no local password has no password to reset.

Each link is valid for one hour. Creating a new link for the same user revokes the earlier link. The secret is in the URL fragment, not in the HTTP request path or query. Only its SHA-256 hash is stored while usable. Never paste the link in logs, screenshots or public chat. Redeeming the link changes the password, consumes the hash, revokes the user's sessions and API tokens across workspaces, and invalidates pending MFA login challenges. It does **not** disable the authenticator. Sign in again after reset.

The setup account can inspect the latest 100 issue and use records. The audit includes actor, target, timestamps and request IDs but cannot return a link secret. Reset records are instance-wide, not an invitation or a workspace permission. The UI and REST operations share the same checks.

## Single sign-on (OIDC)

Configure one trusted issuer with `WE_OIDC_ISSUER`, `WE_OIDC_CLIENT_ID` and, for a confidential client, `WE_OIDC_CLIENT_SECRET`. Register the exact callback `WE_BASE_URL/oidc/callback` at the provider. Use HTTPS outside loopback. Keep `WE_OIDC_ALLOW_SIGNUP=false` unless new verified identities should get accounts. Complete local instance setup first. OIDC needs neither a proxy-provided identity header nor a provider-specific plugin.

Choose **Continue with single sign-on** on the sign-in page. The app requests `openid email profile`. The server uses authorization code flow with [S256 PKCE](https://pkg.go.dev/golang.org/x/oauth2#S256ChallengeOption). State must match a short-lived record and a separate HttpOnly browser cookie. The server consumes that record before exchanging the code; retry a failed exchange by starting over. The callback removes code and state from the visible URL. The server does not store ID, access or refresh tokens.

The [OIDC verifier](https://pkg.go.dev/github.com/coreos/go-oidc/v3/oidc#IDTokenVerifier.Verify) checks the issuer's JWKS signature, expiry and audience. WrongEndpoint restricts signatures to RS256 or ES256, compares the exact issuer and stored nonce, and checks the authorized party for multi-audience tokens. The issuer must assert `email_verified: true`. Trust the issuer's email verification policy **before** enabling linking: verified email can link an existing local account. After linking, `(issuer, subject)` identifies the account. Another subject from that issuer cannot silently replace the link.

Signup is off by default and is never automatic in single-user mode. When enabled, a new identity gets no workspace or administrator rights. A provisioned account must accept an invitation to gain membership. Existing enrolled accounts still complete local MFA. Removing issuer configuration hides the login button and removes the OIDC operations; local password login stays available to accounts with passwords. Tests use a local issuer, not a hosted provider tenant.

## Authenticator (TOTP)

Sign in, then open **Settings → Account → Authenticator security**. Start enrollment within ten minutes of sign-in. Scan the QR code in a time-based authenticator, or enter the setup key. Confirm with a six-digit code. Save the ten recovery codes in a safe place; the server displays them once. The QR image is generated locally. Do not put the QR image, setup key, challenge, or recovery codes in logs or screenshots.

The server encrypts the authenticator key with the configured secret key and the account ID as context. It stores only hashes of randomly generated recovery codes. The authenticator uses [RFC 6238](https://www.rfc-editor.org/rfc/rfc6238) with a 30-second step and an adjacent step of clock skew. An accepted time step cannot be used again. A recovery code can be used once. Completing enrollment signs out other sessions.

A correct password for an enrolled account starts a second step, not a session. `401 mfa_challenge_required` contains a five-minute challenge. Send it with a code to `POST /api/v1/auth/mfa/complete`. A new password sign-in replaces the previous challenge. Five wrong codes in five minutes stop attempts for that account across server processes, including attempts with a new challenge. An additional per-process IP limit applies. An expired challenge requires a new sign-in.

An owner signed in with MFA can enable **Require MFA** in workspace settings. Members without a verified session receive `403 mfa_required` for workspace operations. They can still enroll on `/account/security`. API token access does not change.

A different administrator signed in with MFA can reset a member's authenticator. This deletes the factor and recovery codes, signs out all sessions, and writes `member.mfa_reset` in the same transaction. It does not change passwords or revoke API tokens. Workspace administrators cannot reset a multi-workspace account, a workspace owner or an instance administrator. A workspace owner can reset a same-workspace administrator. An instance administrator can reset other eligible members across workspaces but cannot reset their own factor. Keep recovery codes for the setup account.
