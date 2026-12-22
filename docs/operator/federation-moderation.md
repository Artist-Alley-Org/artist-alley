# Federation moderation: operator runbook

This runbook is for administrators who need to stop traffic with a
peer instance, find out why traffic was refused, recover queued work
afterwards, and review their users' reports about received material. It covers only controls that exist in v0.12.0; see
[What is still open](#what-is-still-open) for the rest.

## Who can do this

Every action below needs the `system.admin` capability. Reading the
audit log needs `system.audit.read`. API paths are relative to the
instance's `/api/v1` base.

| Task | Admin UI | API |
|---|---|---|
| Pause or resume a peer, with an optional note | Admin, Federation, Peers: the peer's Status button (enabled or disabled), then Pause or Resume | `PATCH /admin/federation/peers/{id}` |
| Block or unblock a peer, with an optional note | Admin, Federation, Peers: the peer's Block or Unblock button | `PATCH /admin/federation/peers/{id}` with `blocked` |
| Mute a peer's incoming social activity, or filter kinds of incoming content | Admin, Federation, Peers: the peer's Incoming button | `PATCH /admin/federation/peers/{id}` with `inbound_muted` and `inbound_filters` |
| Cancel a peer's queued deliveries | not in the UI | `POST /admin/federation/peers/{id}/cancel-pending` |
| Defederate a peer | Admin, Federation, Peers | `GET /admin/federation/peers/{id}/defederation-preview`, then `DELETE /admin/federation/peers/{id}` |
| Inspect deliveries to peers | Admin, Federation, Outbox | `GET /admin/federation/outbox` |
| Inspect traffic from peers | Admin, Federation, Inbox | `GET /admin/federation/inbox` |
| Retry one failed delivery | Admin, Federation, Outbox: Requeue | `POST /admin/federation/outbox/{id}/requeue` |
| Read the audit trail | Admin, Audit | `GET /admin/audit` |
| Review abuse reports about received posts and assets | Admin, Community & moderation, Reports | `GET /admin/federation/reports`, then `POST /admin/federation/reports/{id}/decision` |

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
  (`peer_unavailable`). v0.11.1 has no peer file transfer; between two
  v0.12.0 instances this refusal applies to original-file transfer
  (#72).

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

## Block and unblock a peer

Blocking is a persistent stop for one existing peer, separate from
pause: only an administrator's unblock lifts it. It is the peer's
`blocked` flag:

```
PATCH /api/v1/admin/federation/peers/{id}
{"blocked": true, "notes": "why it was blocked"}
```

On the Peers page, select the peer's Block button, optionally type a
reason, and select Block. The note works as for pause. A blocked peer
shows a "blocked" badge in the Status column; its Status button,
Renegotiate and Defederate are unavailable until it is unblocked.

In the same transaction, a block:

- pauses the peer (`enabled` becomes `false`). It stays paused while
  blocked: resuming it is refused with `409`, and a request that both
  blocks and resumes is refused with `400`;
- marks every delivery still queued for the peer, including one waiting
  for a scheduled retry, `failed` with `last_error` "peer blocked by an
  administrator". Nothing sends these rows again unless you retry them
  (see [Retry one failed delivery](#retry-one-failed-delivery));
- marks every activity the peer sent that this instance accepted (`202`)
  but has not yet applied, including one waiting for a dependency,
  `rejected`, with `reject_reason` `peer_disabled` and `last_error` "peer
  blocked: an activity admitted before the block was not applied". Its
  wait is dropped. These rows are final: they are not applied after you
  unblock and resume the peer, and the peer sending the same activity
  again is answered from the stored row and applies nothing. An activity
  whose application had already started when the block committed
  finishes.

The peer's record, key, shares, received content, notes and history are
kept. The block applies to that peer record (its normalized instance
URL), not to a domain: an instance on a neighbouring name is not
affected.

While a peer is blocked, besides everything a pause does:

- **Inbound.** Its requests get the same `403 peer_disabled` answer a
  paused peer gets; nothing tells the peer it is blocked. Locally, the
  `inbox.rejected` line carries `local_reason` "peer blocked". The check
  reads the peer's stored record, not a cached copy, so every server
  process refuses the peer as soon as the block is saved, also one that
  has not yet received the cache update. A request already past that
  check while the block is saved stores nothing and gets a temporary
  `5xx` error; the peer's retry is then refused.
- **Outbound.** No new delivery is queued for the peer. A delivery
  attempted while it is blocked fails with "peer blocked at delivery
  time".
- **Handshakes.** Its offers and confirms are refused with `400` and a
  fixed message, before anything is sent back or changed, also by a
  server process whose cache still holds the peer. Pair by URL, Accept and
  Renegotiate refuse the peer with `409` and send nothing. A handshake
  already sending when the block is saved changes nothing on this side:
  the peer is not connected and its capabilities are not refreshed.
- **Removal.** Defederating it is refused with `409`: removing the record
  would forget the block.
- **File transfers.** Fetches in either direction are refused, as for a
  pause.
- **Retry.** Retrying its failed deliveries is refused with `409`.

A block cannot recall what already left. A delivery sent before the
block, or being sent when it commits, may reach the peer even if its row
then shows the block's failure. The first attempt after the block
commits is refused.

Unblocking (`{"blocked": false}`, or Unblock on the Peers page) clears
only the block. The peer stays paused: resume it as a separate step,
then retry the failed deliveries you still want sent. Unblocking also
marks `rejected`, as above, any activity of the peer that is still
waiting to be applied, so nothing accepted before the block is applied
afterwards. Repeating a block or an unblock changes nothing and records
nothing.

Each real block or unblock writes one `federation.peer.blocked_changed`
audit row: the acting admin, `peer_id`, `instance_url`,
`previous_blocked`, `current_blocked`, `previous_enabled`,
`current_enabled`, for a block `retired_outbox` (how many queued
deliveries it failed), and the note as for pause. Blocking an enabled
peer writes this one row, not an `enabled_changed` row as well; the later
resume writes an `enabled_changed` row.

### Per-user Block

Pause and block are the per-peer stops: pause for a stop you expect to
undo soon, block for one that must hold until an administrator lifts it.
To keep a peer connected but refuse some of what it sends, use the
inbound mute and filters below.

A user-level `Block` activity from a peer is not applied in v0.12.0. It
is recorded as a rejected inbox row with reason `unsupported_activity`
(answered `422`), and never shown as applied.

## Mute incoming activity and filter content

The inbound mute and filters refuse new material one peer sends to your
instance. They are local settings: the peer is not told, nothing changes
in the pairing, and your own deliveries to the peer, its handshakes and
everything you already received from it are left as they are. Both are
off for every peer until you set them.

```
PATCH /api/v1/admin/federation/peers/{id}
{"inbound_muted": true, "inbound_filters": ["comments", "reactions"], "notes": "why"}
```

On the Peers page, select the peer's Incoming button, choose the
settings and select Save. A row shows "incoming muted" or "incoming
filtered" while one is set. `inbound_filters` replaces the whole list;
send `[]` to clear it. Leaving a field out keeps it as it is.

| Setting | Refuses |
|---|---|
| `inbound_muted` | new and revised shared posts (an `aa:Share` or `Update` carrying the post), comments and their edits, likes, and new and revised annotations |
| filter `post_snapshots` | new and revised shared posts |
| filter `comments` | comments and their edits |
| filter `reactions` | likes |
| filter `annotations` | new and revised annotations |
| filter `asset_versions` | every archival asset version (`aa:AssetVersion`, or an asset `Create`) |
| filter `mature_asset_versions` | archival asset versions whose verified asset record is marked mature |

The mute does not cover archival asset transfers; use the two asset
filters for them. Neither setting refuses lifecycle work, so the peer can
still clean up what it sent: an Undo, a deletion or retraction, an
asset's withdrawal, an annotation's withdrawal, a share revocation, a
share that grants access without carrying a post, and an update of an
asset's access or safety flags are applied as before.

**How a refusal shows.** The decision is taken once the content is
known. That is at your inbox for a plaintext delivery, and also for a
protected post record that your inbox opens in the ordinary way at
receipt: either can be refused at once. Any other sealed delivery is
decided at dispatch, after the ordinary decryption and before anything
is applied. The reason is
`peer_muted` for the mute and `content_filtered` for a filter; neither
names the setting or the content.

- Refused at your inbox: answered `403` with that reason, or the batch
  entry rejected with it. Nothing is stored, and a
  `federation.activity.rejected` audit row records the reason. The
  sender marks its delivery `failed` and does not retry it.
- Refused at dispatch, after decryption: your Inbox list shows the row
  `rejected` with that reason. The sender saw the delivery accepted, as for any
  activity your instance refuses after receipt.

**Clearing does not replay.** Turning the mute or a filter off affects
only what arrives afterwards. What was refused stays refused; the
sender's operator can requeue a failed delivery once you tell them.

**Block wins.** Deliveries from a blocked or paused peer are refused at
your inbox as `peer_disabled` whatever its inbound settings, an activity
admitted before a block is not applied, and blocking or unblocking leaves
the inbound settings as they were.

**Not the same as presentation preferences.** These settings decide
what your instance accepts from a peer. They do not change how your
users see content already received.

Each real change writes one `federation.peer.inbound_policy_changed`
audit row; a PATCH that leaves both as they were writes none.

## Abuse reports about received material

Your users can report a post or an asset that another studio shared
with your instance. A report is local: it goes to this instance's
administrators only. It is never sent to the peer, it changes no policy
by itself, and nobody outside your instance is notified.

**Intake.** On a received post or asset they can read, a signed-in user
selects Report (it is shown only on an item that has loaded and that they
can read), chooses a category (spam, harassment, unsafe content,
rights violation or other) and can add a plain-text explanation of up
to 1000 characters. Viewing access is enough: commenting, liking or
downloading is not needed. The confirmation says the report went to
this instance's administrators and not to the sharing studio.

- Whether someone may report an item is decided by that item's own read
  rule, in the same transaction that records the report: a user who
  cannot read it now (another user's named share, an ended or expired
  share, a paused or blocked peer) gets the same "not found" answer as a
  read, also when they reported it before.
- One open report per user and item. Reporting again while it is open,
  or sending the same report twice at once, gives the same confirmation
  and keeps the first report as it was.
- Report and decision requests over 16 KiB receive `413` before JSON
  decoding, and nothing is decided or written. When the length is
  unknown, the server reads up to 16 KiB plus one byte to enforce the
  limit. Report and queue responses use `Cache-Control: no-store`.

**What a report keeps.** The reporter, the item's kind and its local id,
the peer it came from, the category, the explanation and the state. No
title, text, image or remote address of the item is copied, and the
report stays if the item is later withdrawn or access to it ends. A
report is removed with the reporter's account; a decision keeps no
reference to an administrator whose account is removed.

**Review.** Admin, Community & moderation, Reports lists open reports,
newest first, and a Processed view of resolved and dismissed ones. Only
`system.admin` opens it, through the page or the API: an Auditor or a
federation operator without `system.admin` cannot. A report shows the
item's kind and local id, the peer, the reporter and the explanation;
the page does not load or preview the item. Resolve or Dismiss an open
report:

```
POST /api/v1/admin/federation/reports/{id}/decision
{"decision": "resolved"}
```

Each report is decided once. If another administrator decided it
first, a different decision is refused with `409` and changes nothing;
repeating the same decision changes nothing either. Act on the report
with the controls above (mute, filters, pause or block) as you judge
right; a decision itself does none of that.

**Audit.** `federation.report.submitted` (the reporter, `report_id`,
`peer_id`, `target_kind`, `category`) once per new report, and
`federation.report.decided` (the administrator, `report_id`, `peer_id`,
`previous_state`, `current_state`) once per decision. The explanation is
never written to an audit record or a log line.

## Find out why traffic was refused

### Audit log

`GET /admin/audit?event_type=...` with `since` and `until`. The rows to
look for:

| `event_type` | Fields |
|---|---|
| `federation.peer.enabled_changed` | `peer_id`, `previous_enabled`, `current_enabled`, `note`, `note_truncated` |
| `federation.peer.blocked_changed` | `peer_id`, `instance_url`, `previous_blocked`, `current_blocked`, `previous_enabled`, `current_enabled`, `retired_outbox` (a block only), `note`, `note_truncated` |
| `federation.peer.inbound_policy_changed` | `peer_id`, `instance_url`, `previous_muted`, `current_muted`, `previous_filters`, `current_filters`, `note`, `note_truncated` |
| `federation.report.submitted` | `report_id`, `peer_id`, `target_kind`, `category` |
| `federation.report.decided` | `report_id`, `peer_id`, `previous_state`, `current_state` |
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
| `local_reason` | with `peer_disabled`, when the peer is blocked: `peer blocked` |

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
| Your deliveries to a peer | `429`, `5xx` or a timeout: retried after 30 seconds, 5 minutes, 1 hour and 6 hours, then `failed` | any other `4xx`, which is `failed` at once; the peer paused, blocked or not connected on your side, which is `failed` at once |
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
   - Your side has the peer enabled and connected, and not blocked:
     a blocked peer's row is refused with `409`, checked against the
     peer's current state. Unblock and resume it first.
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

Both instances need v0.12.0 for these controls to apply between peers.
The release checks, including the check that v0.11.1 is refused in both
directions, are in
[Federation release verification](federation-release-verification.md);
a pairing between two different releases is supported only where a
release says so (#1582).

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
- `app/internal/federation/twostack/moderation_block_gate_test.go`:
  `TestTwoStack_ModerationBlockWithQueuedWorkAndRecovery` (a block with
  a scheduled retry queued, the refusals while blocked, no replay on
  unblock and resume, one requeue, the audit rows; on the receiver, an
  admitted activity not applied, single and batched deliveries and the
  handshake refused) and
  `TestTwoStack_ModerationBlockStopsOriginalFileTransfer`.
- `app/internal/federation/peer/block_test.go`,
  `outbox/block_test.go`, `inbox/block_test.go` and
  `audit/peer_block_test.go`: the block rules per package;
  `peers-block.test.ts` and `outbox-requeue-blocked.test.ts`: the
  pages.
- `app/internal/federation/inbox/peer_moderation.go`: the inbound mute
  and filters decision (`classifyInbound`, `inboundPolicyRefusal`);
  `peer_moderation_internal_test.go` and `peer_moderation_test.go`, with
  `peer/inbound_policy_test.go` and `audit/peer_inbound_policy_test.go`;
  `peers-inbound-policy.test.ts`: the page;
  `twostack/moderation_policy_gate_test.go`:
  `TestTwoStack_ModerationInboundPolicy` (single and batched snapshot
  shares refused at receipt, a grant and its revoke applied, an
  encrypted comment refused after decryption, no replay on clear).
- `app/internal/federation/moderationreports`: abuse report intake, the
  queue and its decisions, with the read rules of
  `receivedposts/report.go` and `receivedassets/report.go`; its package
  tests, `audit/federation_report_test.go`,
  `http/api_federation_report_test.go`; `FederationReportDialog.test.ts`
  and `federation-reports.test.ts`: the pages;
  `twostack/moderation_report_gate_test.go`:
  `TestTwoStack_ModerationLocalReports` (a view-only reader reports a
  received post and asset, the admin decides, nothing is sent to the
  peer).
- `app/api/openapi.yaml`: the admin endpoints listed here.
