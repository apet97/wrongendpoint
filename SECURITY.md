# Security policy

## Report a vulnerability

Do not open a public issue for a security problem.

Use the private vulnerability report of the GitHub repository: the "Security" tab, then
"Report a vulnerability". If the repository that you use has no such tab, contact the
maintainers of that repository in private.

Include:

- The version or commit.
- The configuration that matters, for example `WE_OUTBOUND_MODE`.
- Steps to reproduce.
- The effect that you saw.

Do not include real customer data or real secrets.

## What to expect

This is a community project without a paid security team. The maintainers try to:

- Confirm the receipt of a report within 5 working days.
- Give a first assessment within 15 working days.
- Publish a fix and an advisory together.

These are goals, not guarantees.

## Supported versions

Only the latest release gets security fixes.

## Scope

In scope:

- Access to data of another workspace.
- A bypass of the outbound network policy (SSRF), including DNS rebinding.
- A bypass of authentication, authorization or token scopes.
- Disclosure of stored secrets or of redacted values without the reveal permission.
- Script execution in the origin of the application through captured or configured
  content.
- Loss or duplication of deliveries beyond the documented at-least-once behavior.

Out of scope:

- An installation with `WE_OUTBOUND_MODE=trusted` that reaches private addresses. This is
  the purpose of that mode.
- Attacks that need operator access to the host, the database or `WE_SECRET_KEY`.
- Volumetric denial of service.
- Missing features that the threat model lists as limitations.

## Security design

See [docs/threat-model.md](docs/threat-model.md).

No external security audit has been done.
