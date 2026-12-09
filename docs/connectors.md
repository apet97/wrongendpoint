# Connectors

Open **Automate → Connectors** to see the action catalog, enroll an approved binding, invoke its action, and inspect saved receipts. Each binding fixes one action version, network peer, and receiver resource. PostgreSQL stores the binding, audit, logical invocation, transmission reservation, and receipt. Connector services are optional in a two-service installation.

## Enrollment

Configure the installation's operator Ed25519 public key through `WE_DESTINATION_ATTESTATION_KEY`. The operator independently verifies the receiver and its resource ownership, then signs the exact UTF-8 bytes of a JSON object with the following fields.

| Field | Value |
| --- | --- |
| `purpose` | `connector.binding` |
| `id` | Fresh UUID for this binding |
| `workspace_id`, `generation` | Workspace UUID and the current execution generation |
| `name` | Workspace-visible binding name |
| `action`, `version` | Catalog action ID and version, currently 1 |
| `target`, `peer` | Approved URL or stream endpoint and its exact numeric IP |
| `expires_at` | RFC 3339 expiry within 30 days |
| `resource`, `qualifier`, `partition`, `region` | Protocol-specific settings described below |
| `environment_id`, `secret_id`, `secret_revision` | Optional or required credential reference, depending on the action |
| `target_sha256` | Lowercase SHA-256 of the complete callback URL for chat webhooks |

The active generation is the value of `SELECT coalesce(generation, bootstrap_generation) FROM execution_cutover` on the installation database. Keep the private signing key with the operator. Supply an envelope with two base64 fields, `payload` for the signed bytes and `signature` for the Ed25519 signature, through **Enroll connector** or the `evidence` string in `POST /api/v1/connectors`. Use the workspace's credential references for connector credentials. A credential rotation, binding revocation, expiry, issuer change, or cutover generation change requires a new signed binding. Revocation is available in the UI and through `DELETE /api/v1/connectors/{id}`.

Each workspace can enroll up to 200 live bindings. Revocation, expiry, and credential or generation changes release capacity. An expired record is eligible for removal 24 hours after its original proof expires, once its invocation receipts have been removed. Revoked proof IDs stay reserved throughout their original validity period.

`GET /api/v1/connectors` lists permitted bindings in descending binding ID order. Pass its `next_cursor` as `cursor` to get the next page. The default page size is 50 and the maximum is 200. Read a retained binding directly at `GET /api/v1/connectors/{id}` and its receipts at `GET /api/v1/connectors/{id}/invocations`.

Member sessions can use approved connectors. Tokens need `connectors:read`, `connectors:invoke`, and the catalog action's protocol scope. Using any credential reference also requires `auth-profiles:use`. Workspace admins need `connectors:manage` and the corresponding action grant to enroll or revoke a binding. Approval-required agent tokens cannot invoke these actions.

Choose an explicit, verified network peer. Stream targets use `tls://hostname:port`. HTTP targets use HTTPS. Cleartext bindings are limited to loopback in explicitly local or trusted policy modes. A deployment still needs to allow the target port, host, and peer through its outbound policy. A TLS server must present a certificate trusted by the installation for the signed hostname. The connector never follows redirects or discovered endpoints.

## Actions

| Action | Signed receiver binding | Effect and acknowledgement |
| --- | --- | --- |
| `http.post` | Exact `target`. Optional bearer or basic credential. | Sends one POST with the supplied body. HTTP 2xx means the endpoint acknowledged the request. |
| `postgres.insert` | `resource` is the customer database. `qualifier` is `schema.table.column`. Basic credential is the dedicated SCRAM role. | Inserts one parameterized JSONB value using an implicit transaction. Give the role only the necessary database, schema and insert permissions. |
| `kafka.produce` | `resource` is the topic and `partition` is the approved partition. Optional SASL/PLAIN credential. Attest its current leader. | Successful Produce with `acks=all`. Re-enroll to move to a different leader. |
| `nats.publish` | `resource` is the exact subject. Optional user/password or token. Use handshake-first TLS for remote servers. | Core NATS PONG after PUB covers server processing. A subscriber or JetStream receipt is independent. |
| `mqtt.publish` | `resource` is the exact topic. Optional username/password. | MQTT 3.1.1 QoS 1 PUBACK. Uses a clean session with retain disabled. |
| `amqp.publish` | `resource` is `vhost:exchange` and `qualifier` is the routing key. Basic credential required. | AMQP 0-9-1 mandatory persistent publish. The receipt distinguishes a confirmed route from a broker return. |
| `s3.put` | `target` is the service origin, `resource` the bucket, `qualifier` a slash-terminated key prefix, and `region` the SigV4 region. The basic reference carries access key ID and secret access key. | Single-part, path-style PUT with a signed body. Use URL-unreserved characters in key segments. |
| `smtp.send` | `resource` is the envelope recipient and `qualifier` the envelope sender. Optional PLAIN credentials use implicit TLS. | One plain-text MIME message. The relay's final DATA acknowledgement covers acceptance into the relay. |
| `slack.webhook` | The origin is `target`, the approved channel label is `resource`, and the full callback URL is the referenced bearer value. | JSON text webhook. |
| `pumble.webhook` | Same callback binding fields as Slack. | URL-encoded `payload` field containing the JSON text message. |
| `teams.webhook` | Same callback binding fields as Slack. Use a webhook workflow that accepts Adaptive Cards. | JSON Adaptive Card webhook. |
| `discord.webhook` | Same callback binding fields as Slack. | JSON text webhook with mention parsing disabled. |

The chat actions pin the callback by both origin and the digest in the proof. HTTP 2xx acknowledges the webhook endpoint. Offline tests cover the hosted origin and callback validation rules. Local protocol fixtures exercise request formatting and receipt handling for all four chat services. [Pumble incoming webhooks](https://pumble.com/help/integrations/add-pumble-apps/incoming-webhooks-for-pumble/) · [Microsoft Teams incoming webhooks](https://learn.microsoft.com/en-us/microsoftteams/platform/webhooks-and-connectors/how-to/add-incoming-webhook?tabs=newteams%2Cdotnet)

## Invocation and recovery

Use `GET /api/v1/connector-actions` for available versions and their input fields. The catalog reports required field presence and minimum UTF-8 byte length separately. An empty HTTP body or S3 object uses an explicit empty string. Submit the exact `action`, `version`, and typed `input` to `POST /api/v1/connectors/{id}/invocations` with an `Idempotency-Key`. Reuse the original key and input to recover a receipt after an interrupted caller request. `GET` on the same endpoint lists protected receipt history.

WrongEndpoint reserves each invocation in the shared PostgreSQL transmission ledger. It applies the workspace concurrency and transmission limits, a 16 MiB per-minute connector byte reservation, an eight-second operation deadline, and protocol-specific size limits. The receipt contains classification and identifiers. Payloads, callback URLs, credentials, raw receiver responses, and receiver error strings are excluded. After an ambiguous acceptance, the receipt is held. Review independent receiver evidence before starting another invocation.

A workspace admin with `effects:reconcile`, `connectors:read`, and the protocol scope can settle a held invocation through `POST /api/v1/connectors/{id}/invocations/{invocation_id}/reconcile`. Sign the exact JSON payload with the independent receipt key corresponding to `WE_EFFECT_RECEIPT_KEY` and submit the base64 `payload` and `signature` envelope in the `evidence` string. Include `purpose` as `connector.settlement`, the `workspace_id`, and the receipt's `binding_id`, `invocation_id` (receipt ID), `transmission_id`, `generation`, `action`, and `version`. Set `disposition` to `applied` or `no_effect` and `expires_at` to an RFC 3339 time within 15 minutes. Settlement commits an audit entry and leaves the transmission count fixed. The original idempotency key returns the settled receipt.

## Verification fixtures

The product tests use the allocated platform PostgreSQL fixture. The PostgreSQL connector receives a separate disposable customer instance. Broker tests start Kafka, NATS, Mosquitto, and RabbitMQ one at a time and check the resulting message through independent consumers. The S3 test uses RustFS and an independent curl SigV4 client. SMTP and chat tests use loopback receivers. Docker-published fixture ports bind only to loopback. The browser flow is enabled with `WE_E2E_CONNECTORS=1` and exercises signed enrollment, invocation, reload recovery and accessibility.
