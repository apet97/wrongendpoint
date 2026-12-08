# Inbound signature verification

Choose a provider in endpoint settings. Verification uses the original body bytes. Set `reject_invalid` to reject requests that do not verify. A sample payload is not proof of origin. Each provider has a template in `/templates`. The same endpoint can have multiple active verification keys during rotation.

Use **Production verification** for the provider's key. Keys from before key purposes were introduced keep verifying after upgrade and are no longer available to the built-in signer. To exercise signing, add a separate **Test signing** key. Requests that match this key can verify but cannot start production deliveries. Rotation expires older keys of the selected purpose after the grace period.

| Provider | Signed input and credential | Reference |
|---|---|---|
| Slack | `v0:` + Unix timestamp + `:` + body. HMAC-SHA256, `v0=` hex. Default tolerance 300 s. | [Slack request verification](https://docs.slack.dev/authentication/verifying-requests-from-slack/) |
| Twilio | Classic `X-Twilio-Signature`: base64 HMAC-SHA1 of the full public URL plus sorted, decoded POST form names and values. JSON requires the URL's `bodySHA256` to match the raw body. Repeated form names are rejected rather than silently collapsed. No implicit port or URL normalization. | [Twilio webhook security](https://www.twilio.com/docs/usage/webhooks/webhooks-security) |
| Paddle Billing | `ts` + `:` + body. `Paddle-Signature` carries a timestamp and one or more `h1` hex HMAC-SHA256 values. Default tolerance 5 s. | [Paddle verification](https://developer.paddle.com/webhooks/about/signature-verification) |
| Square | Base64 HMAC-SHA256 of the exact notification URL followed by the body. Use the subscription signature key. | [Square event notification validation](https://developer.squareup.com/docs/webhooks/step3validate) |
| Discord interactions | Hex Ed25519 signature of timestamp followed by body. Supply the application's **32-byte hex public key**, not a bot token or private key. | [Discord interactions](https://docs.discord.com/developers/interactions/overview) |
| SendGrid Event Webhook | Base64 DER ECDSA signature over SHA-256 of timestamp followed by body. Supply the **base64 PKIX P-256 public key**. | [SendGrid Event Webhook security](https://www.twilio.com/docs/sendgrid/for-developers/tracking-events/getting-started-event-webhook-security-features) |

Set `WE_INGEST_BASE_URL` to the public address registered with the provider. URL-bound verification appends the escaped request path and original query; it does not trust `Host` or forwarding headers for signing. A historical recheck cannot authenticate a different URL after an endpoint token or public base address changes. Its original URL digest prevents silent substitution.

Discord and SendGrid also default to a 300 s timestamp window here. No provider private key is needed or stored. Their templates are unsigned examples; the signature generator cannot sign as either provider. For the supported HMAC schemes, use `/signatures` or `wrongendpoint sign`. Pass `--notification-url` for Square or Twilio and `--content-type` for Twilio. The URL is signing data; the generator never fetches it. Twilio and Square have no signed timestamp in these schemes. Authenticity alone does not prevent duplicate delivery.

The [independent fixtures](../internal/signature/testdata/providers.json) were calculated by [Node.js crypto](../scripts/signature-vectors.mjs). The integration test generates fresh timestamps and public keys and sends real HTTP requests to loopback. No hosted provider account, SendGrid retry policy, Discord challenge response, or live webhook registration is certified by these tests.
