# Monitoring, incidents and sequence replay

## Monitoring and public status

Create a monitor in **Operate → Monitoring**. A synthetic monitor runs a pinned workflow revision through the durable schedule and delivery workers. Use an unconditional workflow with at least one HTTP step and optional delays or joins. The workflow must have a current destination proof for each HTTP step. Changing the destination binding requires reviewing a new workflow revision and creating a check for it. Pausing stops admission and fences any step that has yet to begin its physical write.

**Run latest occurrence once** coalesces missed intervals into the latest eligible slot. **Skip stale occurrences** uses the latest slot only if the worker sees it within 30 seconds. Schedule recovery and multiple workers share the same occurrence identity. A run with an ambiguous result is recorded as unknown. A TLS warning checks the earliest verified leaf expiration observed in the workflow's HTTPS requests. A peer that presents an expired certificate fails before HTTP dispatch. The reported expiration in that failure is diagnostic.

A heartbeat monitor issues an ingest-origin URL for empty POST requests. Each accepted ping renews its deadline. An overdue deadline and its first renewal are recorded separately. Frequent pings renew the deadline each time and contribute at most one healthy sample per interval between failures. URLs are shown at creation or rotation and kept server-side as digests. Pause to suspend receipt or rotate to revoke the previous capability.

Maintenance uses a half-open time interval. Synthetic observations use the scheduled occurrence time and heartbeat observations use the deadline or receipt time. Samples during maintenance are recorded but excluded from the availability denominator and cannot open incidents. An overdue heartbeat that spans maintenance is reconsidered when the window ends. Checks continue to execute during maintenance.

A status page has a separate revocable capability and a deliberately chosen public service name. Share the generated URL for HTML or request JSON using the Accept header. It uses the configured ingest origin on both shared and split installations. The page shows the latest state and 30 days of UTC sample counts. Availability uses healthy divided by healthy plus failed samples. Unknown samples stay outside the denominator. Targets, workflow details, timelines, credentials and capture contents are private.

## Incident grouping and recovery

An incident opens on the first recorded failure outside maintenance. Failures for that monitor within the configured window add entries to the same incident. The window is measured from opening. Resolving or reopening updates the incident and appends a timeline entry. Failures within the original window still belong to that incident after resolution.

In **Manage → Settings → Alerts**, choose **Monitor incident** to send one notification per incident per rule. The rule's cooldown controls subsequent incident notifications. The receiver must have current proof and use a pinned destination without URL or header credentials. Notification bodies contain counts and IDs. Reserved sends with an unknown outcome are held in the shared receiver history.

Use **Recover unsent** in the dead-letter or cancelled-delivery view to requeue selected legacy deliveries atomically. This operation keeps each delivery ID and requires a current source and destination binding. It refuses the batch if any selected item has an earlier attempt, was held, or belongs to a sequence.

## Recorded sequences

Select accepted captures in **Develop → Inbox**, choose **Replay**, select one destination and enable **Preserve recorded order and spacing**. An environment variable may supply the destination ID. Save that variable in the HTTP Client environment settings. The preview identifies the destination and relative offsets. It provides a complete review digest for an independent administrator's approval. The API accepts the same selection in the sequence field of POST /replays with a matching Idempotency-Key and approval nonce.

The sequence uses capture timestamps, breaks ties by event ID, caps each gap at 30 seconds and limits the total span to two minutes. A start may be delayed by up to 60 seconds. The worker uses scheduled times as lower bounds and observes the recorded gap after the previous item settles. A late worker cannot compress the remaining gaps. Under an idle fixture with immediate receiver responses and a worker restart between items, the tested receiver timestamp tolerance is 550 ms. Worker downtime, receiver latency, rate limits, capacity pressure and holds can add delay. The item deadline is the earliest of its source expiry, approval expiry and one minute after it was due.

Only the projected method, body and allowed content negotiation headers can be sent to the approved URL. Captured URLs, queries, header instructions and template strings cannot select a receiver or introduce a new step. The environment revision, destination revision and cutover generation must still match. Each physical transmission consumes the shared workspace and approval budgets.

Open **Verify → Replays → View sequence** to track each item. A worker can recover an interrupted claim that never reserved a transmission. A reserved send without a definitive outcome is held. A separate reconciliation grant allows an administrator to record independent receiver evidence or explicitly record its absence. The history keeps item order, operation and transmission identifiers after captures expire. Payloads and receiver bytes are absent from the sequence receipt. Reusing the start key during hold or the post-settlement replay window returns the original response or an explicit conflict.
