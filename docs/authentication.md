# Account security

## Authenticator (TOTP)

Sign in, then open **Settings → Account → Authenticator security**. Start enrollment within ten minutes of sign-in. Scan the QR code in a time-based authenticator, or enter the setup key. Confirm with a six-digit code. Save the ten recovery codes in a safe place; the server displays them once. The QR image is generated locally. Do not put the QR image, setup key, challenge, or recovery codes in logs or screenshots.

The server encrypts the authenticator key with the configured secret key and the account ID as context. It stores only hashes of randomly generated recovery codes. The authenticator uses [RFC 6238](https://www.rfc-editor.org/rfc/rfc6238) with a 30-second step and an adjacent step of clock skew. An accepted time step cannot be used again. A recovery code can be used once. Completing enrollment signs out other sessions.

A correct password for an enrolled account starts a second step, not a session. `401 mfa_challenge_required` contains a five-minute challenge. Send it with a code to `POST /api/v1/auth/mfa/complete`. A new password sign-in replaces the previous challenge. Five wrong codes in five minutes stop attempts for that account across server processes, including attempts with a new challenge. An additional per-process IP limit applies. An expired challenge requires a new sign-in.

An owner signed in with MFA can enable **Require MFA** in workspace settings. Members without a verified session receive `403 mfa_required` for workspace operations. They can still enroll on `/account/security`. API token access does not change.

A different administrator signed in with MFA can reset a member's authenticator. This deletes the factor and recovery codes, signs out all sessions, and writes `member.mfa_reset` in the same transaction. It does not change passwords or revoke API tokens. Workspace administrators cannot reset a multi-workspace account, a workspace owner or an instance administrator. A workspace owner can reset a same-workspace administrator. An instance administrator can reset other eligible members across workspaces but cannot reset their own factor. Keep recovery codes for the setup account.
