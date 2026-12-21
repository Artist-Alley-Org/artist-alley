# Federation moderation: operator runbook

This runbook is for administrators who need to stop traffic with a
peer instance, find out why traffic was refused, and recover queued
work afterwards. It covers only controls that exist in v0.12.0; see
[What is still open](#what-is-still-open) for the rest.

## Who can do this

Every action below needs the `system.admin` capability. Reading the
audit log needs `system.audit.read`. API paths are relative to the
instance's `/api/v1` base.

| Task | Admin UI | API |
|---|---|---|
| Pause or resume a peer, with an optional note | Admin, Federation, Peers: the peer's Status button (enabled or disabled), then Pause or Resume | `PATCH /admin/federation/peers/{id}` |
| Cancel a peer's queued deliveries | not in the UI | `POST /admin/federation/peers/{id}/cancel-pending` |
| Defederate a peer | Admin, Federation, Peers | `GET /admin/federation/peers/{id}/defederation-preview`, then `DELETE /admin/federation/peers/{id}` |
| Inspect deliveries to peers | Admin, Federation, Outbox | `GET /admin/federation/outbox` |
| Inspect traffic from peers | Admin, Federation, Inbox | `GET /admin/federation/inbox` |
| Retry one failed delivery | Admin, Federation, Outbox: Requeue | `POST /admin/federation/outbox/{id}/requeue` |
| Read the audit trail | Admin, Audit | `GET /admin/audit` |

## Pause and resume a peer

Pausing is the peer's `enabled` flag. Set it to `false` to pause and
`true` to resume:

```
PATCH /api/v1/admin/federation/peers/{id}
{"enabled": false, "notes": "why it was paused"}
```

On the Peers page, the Status column shows each peer as enabled or
disabled. Select it to open a confirmation for that peer:

1. Read which peer it names and what pausing or resuming does.
2. Optionally type a note, such as why you are pausing the peer.
3. Select Pause or Resume. Cancel changes nothing.

The page sends one `PATCH` with the new `enabled` value and, when you
typed a note, `notes` in the same request. The note replaces the
peer's note (shown under its name) and is recorded in the audit row of
this change. With no note, `notes` is not sent and the peer's current
note stays as it was. If the request fails, the dialog stays open with
your note and shows the error, and the row is unchanged; select Pause or
Resume again to retry. The row shows the new state once the list
reloads.

To see who paused a peer and why, open Admin, Audit and filter on the
event type `federation.peer.enabled_changed` (see
[Audit log](#audit-log)). The peer's current note on the Peers page is
only the latest one: a later note, or a notes-only edit through the
API, replaces it there but never changes an earlier audit row.

While a peer is paused:

- **Inbound.** Requests that resolve to the peer are answered
  `403 peer_disabled`. No inbox row is stored and nothing is applied.
  The refusal is logged on both inbox endpoints, and audited on the
  `inbox` endpoint (see below).
- **Outbound.** Each delivery queued for the peer is marked `failed` at
  its next attempt, with `last_error` "peer disabled or not connected
  at delivery time". It is not retried, and it is not replayed when the
  peer is resumed.
- **File transfers.** A file fetch from the peer is refused
  (`peer_unavailable`). Peer file transfer is not active in production
  yet (#72).

Every real change writes one `federation.peer.enabled_changed` audit
row. It carries the acting admin, `peer_id`, `previous_enabled`,
`current_enabled` and, when the same request set notes, `note` (cut to
500 characters, with `note_truncated`). A request that leaves the flag
as it was writes nothing. A later notes-only edit does not change the
recorded reason.

Resuming lets new traffic through. Deliveries that already failed stay
failed until you retry them (see
[Retry one failed delivery](#retry-one-failed-delivery)).

### Cancel queued deliveries

`POST /admin/federation/peers/{id}/cancel-pending` marks every queued
delivery for the peer `cancelled` in one step. It writes one
`federation.peer.cascade_cancelled` audit row with `peer_id` and
`cancelled_count`. It does not pause the peer, so pause it first;
otherwise new deliveries are queued behind the cancelled ones. This is
API-only; the current admin UI does not call it.

### Defederate

Defederation removes the peer record. Shares with the peer go with it,
and pairing again needs a new handshake. Check
`GET /admin/federation/peers/{id}/defederation-preview` first. Use this
for a permanent break; use pause for anything you may want to undo.

### Mute, block and per-user Block

There is no separate per-peer mute or block. Pause is the only
reversible per-peer stop.

A user-level `Block` activity from a peer is not applied in v0.12.0. It
is recorded as a rejected inbox row with reason `unsupported_activity`
(answered `422`), and never shown as applied.

## Find out why traffic was refused

### Audit log

`GET /admin/audit?event_type=...` with `since` and `until`. The rows to
look for:

| `event_type` | Fields |
|---|---|
| `federation.peer.enabled_changed` | `peer_id`, `previous_enabled`, `current_enabled`, `note`, `note_truncated` |
| `federation.activity.rejected` | `peer_id`, `reason`, `correlation_id` (the activity URI when known) |
| `federation.outbox.requeued` | `outbox_id`, `peer_id`, `activity_id`, `prior_last_error` |
| `federation.peer.cascade_cancelled` | `peer_id`, `cancelled_count` |

### Inbox and outbox lists

- **Inbox:** `GET /admin/federation/inbox?status=rejected&peer_id=...`
  lists stored inbound rows with `reject_reason`, `last_error` and
  their timestamps.
- **Outbox:** `GET /admin/federation/outbox?status=failed&peer_id=...`
  lists deliveries with `attempts`, `next_attempt_at` and `last_error`.
  For a refused delivery, `last_error` holds the HTTP status and, when
  the peer gave a recognized one, its reason code (see "Temporary
  failure or final refusal" below).

### The `inbox.rejected` log line

When the `inbox` or `inbox_batch` endpoint refuses a request with one of
its handled rejections, it writes one warning line with the message
`inbox.rejected`. Internal errors are logged differently. The line never
contains the request body, headers, key material or peer-supplied error
text.

| Field | Meaning |
|---|---|
| `endpoint` | `inbox` or `inbox_batch` |
| `ops_reason` | a stable label, listed below |
| `status` | the HTTP status sent |
| `reason` | the §12.1 wire reason (`inbox` endpoint only) |
| `limit_bytes` | with `payload_too_large`: 2097152 (`inbox`) or 1048576 (`inbox_batch`) |
| `max_envelopes` | with `batch_too_large`: 50 |
| `retry_after_seconds`, `peer_id` | with `rate_limited` only |

The `ops_reason` labels:

| Kind | Labels |
|---|---|
| Authentication | `unsigned`, `unsupported_algorithm`, `sig_malformed`, `sig_invalid`, `unknown_key`, `stale_request`, `unknown_peer`, `peer_disabled` |
| Size and shape | `payload_too_large`, `unreadable_body`, `missing_body`, `malformed_batch`, `batch_too_large` |
| Rate | `rate_limited` (built-in defaults: a burst of 100 requests per peer, refilled at 100 per second; there is no setting for them in this release) |

Any other refusal on the `inbox` endpoint is logged under its §12.1
reason (`docs/spec/federation/v1.md`). On `inbox_batch`, a refusal of
one envelope inside an accepted batch is reported in the batch
response, not on this line. To count repeated failures, group these
lines by `ops_reason` over a time window in your log system.

### Who a refusal names

A `peer_id` shows which peer record a request matched, not proof that
the peer sent it:

- **`inbox.rejected` log lines:** they name a peer only for
  `rate_limited`, which is checked after the signature verifies.
- **`federation.activity.rejected` audit rows:** for `peer_disabled`
  and signature failures, they name the peer that the request's key id
  resolved to, before or without a verified signature, and older rows
  were recorded the same way.

## Temporary failure or final refusal

| Where | Temporary (retried) | Final (not retried) |
|---|---|---|
| Your deliveries to a peer | `429`, `5xx` or a timeout: retried after 30 seconds, 5 minutes, 1 hour and 6 hours, then `failed` | any other `4xx`, which is `failed` at once; the peer paused or not connected on your side, which is `failed` at once |
| A peer's requests to you | `429 rate_limited` (with `Retry-After`) and `5xx` | every other refusal in the tables above |

On your side, a delivery that a peer refused is `failed` at once, and
its `last_error` on the Outbox page (`GET /admin/federation/outbox`)
says why:

| The peer's answer | `last_error` |
|---|---|
| A single delivery refused with a `4xx` (not `429`) whose JSON body has a recognized `reason` | "HTTP 403 from ... non-retryable (reason peer_disabled)": the status and the exact reason code at the end |
| The same refusal with no body, or a body that is not a small JSON object with a recognized `reason` (missing, not a string, misspelled, unknown, or a body over 4 KiB) | "HTTP 403 from ... non-retryable": the status alone |
| One envelope of a batch rejected with a recognized `reason` | `receiver rejected: unsupported_activity` |
| One envelope of a batch rejected with any other reason | `receiver rejected: unrecognized reason` |
| A whole batch refused with a `4xx` (not `429`) | "HTTP 400 from ... (batch endpoint rejected; non-retryable)": the status alone, because the batch endpoint's refusal carries no reason code |

A recognized reason is one of the §12.1 rejection codes of
`docs/spec/federation/v1.md`, or `conversation_invalid` or
`audience_refused` (§16.8). Only that code is kept. The peer's own
`error` message and the rest of its answer are never stored, because
they can carry details you should not keep. The code is the peer's
claim: it is shown so you can investigate, and it changes nothing about
the delivery. `429`, `5xx` and timeouts are retried exactly as before,
and their `last_error` has no reason.

For anything the code does not explain, ask the peer's operator to
share the stable reason and status for it (the `ops_reason`, `reason`
and `status` values), not raw log lines, activity URIs or full audit
records: older audit records can carry details taken from the request.

## Retry one failed delivery

Resuming a peer does not replay deliveries that already failed. A
failed delivery goes out again only when an operator retries that one
row. (Temporary failures are still retried on their schedule, see the
table above.)

**Before you retry:**

1. **The row is `failed`.** Retrying any other status is refused with
   `409`.
2. **The cause is gone.**
   - Your side has the peer enabled and connected.
   - The peer has resumed you, if it had paused you.
   - The `last_error` is not a refusal that will happen again, such as
     an unknown object or a bad signature.

**Then:**

- **Requeue it:** Requeue on the Outbox page, or
  `POST /admin/federation/outbox/{id}/requeue`. The row goes back to
  `queued` with its attempts reset, and the delivery worker sends it
  within moments.
- **Audit:** the retry is recorded as `federation.outbox.requeued`,
  with the earlier error in `prior_last_error`.
- **Inbox rows can't be retried here.** A request the receiver refused
  must be retried by the sender's operator from their outbox. If the
  receiver stored an inbox row for the activity, sending it again only
  returns that row's existing outcome. Earlier refusals, such as a
  paused peer, store no row, so a retry after the cause is gone is
  processed normally.

## What is still open

These parts of #73 are not covered by the controls above:

- per-peer mute and block, and content filters;
- abuse report intake and reporting.

Cross-version release testing of these controls is tracked separately
in #1582.

## Sources

This runbook describes the code and tests at the time of writing:

- `app/internal/federation/peer/admin.go` and
  `app/internal/audit/events.go`: `PeerEnabledChangedInTx`,
  `ActivityRejected`, `OutboxRequeued`, `PeerCascadeCancelled` (#1727).
- `app/internal/federation/inbox/handler.go` and `batch_handler.go`:
  refusal stages and `logRefusal`; `observability_test.go`: the exact
  log fields (#1728).
- `app/internal/federation/outbox/delivery.go`: delivery outcomes,
  retry schedule and the refusal reason kept in `last_error`
  (`refusalReason`, `recognizedRefusal`); `delivery_test.go`:
  `TestDelivery_Terminal4xx_TransitionsToFailed` and
  `TestDelivery_Batch_RejectedReasonKeptOnlyWhenRecognized`.
- `app/internal/federation/inbox/registry.go`: the applied activity
  types.
- `web/src/routes/admin/federation/peers/+page.svelte`: the pause and
  resume confirmation with its optional note;
  `peers-moderation.test.ts`: the request it sends, Cancel and a failed
  request.
- `app/internal/federation/twostack/moderation_gate_test.go`:
  `TestTwoStack_ModerationPauseWithQueuedWorkAndRecovery`. Two
  instances pause each other while a share is queued, check the
  failures and audit rows above (the paused receiver's
  `peer_disabled` in the sender's Outbox `last_error`), and recover
  with one requeue.
- `app/api/openapi.yaml`: the admin endpoints listed here.
