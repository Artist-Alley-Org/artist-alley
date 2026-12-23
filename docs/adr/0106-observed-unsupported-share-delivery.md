---
id: "0106"
title: Observed unsupported share delivery is recorded at dispatch
status: proposed
date: 2026-12-06
area: architecture
phases:
  - "1.22"
supersedes: []
related:
  - "0044"
  - "0049"
tags:
  - federation
  - outbox
  - shares
excerpt: >-
  When the outbox dispatcher does not queue a grant's aa:Share because the
  exact peer it is addressed to has not negotiated share-lifecycle-1, it
  records that terminal decision for that activity, peer and recipient in
  a small additive table, in the transaction that acknowledges the
  activity's dispatch work, and the admin share list reports the grant as
  unsupported instead of unknown.
---

# ADR 0106: Observed unsupported share delivery is recorded at dispatch

## Status (2026-12-06)

Proposed with the #1583 observed-unsupported slice. ADR 0049 keeps the
federation decision; this record covers only how one dispatch outcome
is kept and reported. It adds no wire field, changes no negotiated
profile or policy, and sends nothing that was not sent before.

## Context

A grant (`federation_shares` row) records one aa:Share activity,
`granted_activity_id`. The outbox dispatcher (ADR 0044 ledger, #1577
dispatch work) addresses a share activity by its share row: that share's
peer and, null-safe, its recipient, and nobody else (#1571). When the
peer's stored capability intersection lacks share-lifecycle-1, the
resolver returns `profile_not_negotiated`, the dispatcher queues nothing,
and it acknowledges the activity's dispatch work. The activity is never
sent and nothing resends it.

Before this record, that decision was kept only in the
`federation.emission.skipped` audit entry, which is written best effort,
outside the dispatch transaction, and not keyed to a grant. The admin
share list (#1583) therefore reported such a grant as `unknown`. The
pre-grant readiness check can say that a peer lacks the profile now, but
that is a forecast of current conditions, not what happened to a grant
already routed. Issue #1583 asks the share screen to say when an activity
is unsupported.

## Decision

1. **Record the decision durably, at the decision.** Migration 00115
   adds `federation_share_dispatch_unsupported`: one row per aa:Share
   activity (primary key `activity_id`) with the `peer_id` and
   `target_user_url` (NULL means the peer as a whole) it was addressed to,
   a `reason` that may only be `profile_not_negotiated`, and
   `observed_at`. The dispatcher writes it inside its batch transaction,
   before the acknowledgement of the activity's dispatch work, so both
   commit or both roll back. A failed batch leaves neither, and the retry
   decides again.
2. **Only the grant's own activity, peer and recipient.** The row is
   written only for an aa:Share, only with the `profile_not_negotiated`
   skip, and only when the activity is the `granted_activity_id` of the
   share it names, with the same peer and recipient the resolver
   addressed. An aa:Unshare, any other skip reason and any other activity
   kind stay audit-only.
3. **No duplicates.** The primary key makes a retry or a concurrent
   dispatcher a no-op (`ON CONFLICT DO NOTHING`). Zero rows written is not
   an error.
4. **Tied to the stored activity.** The row is deleted with its activity
   and with its peer (`ON DELETE CASCADE`). Nothing is backfilled: a grant
   routed before 00115 has no row and stays `unknown`.
5. **Reported with lower precedence than real evidence.** The admin share
   list matches the row exactly as it matches the grant's outbox row: its
   activity, its peer and, null-safe, its recipient. An outbox row wins,
   then pending dispatch work, then this record; with none of them the
   state is `unknown`. The new `unsupported` value of
   `FederationShareDelivery.state` is returned to `system.admin` callers
   only, like every other delivery state, with no reason text, peer
   response, key or payload.
6. **Separate from the forecast.** The pre-grant readiness check is
   unchanged and still reads current conditions. `unsupported` is never
   derived from the peer's current capabilities: a grant routed while the
   peer lacked the profile stays `unsupported` after the peer renegotiates,
   because that activity was not sent.

## Consequences

- An administrator can tell a grant that was not sent because its peer
  could not take shares from one whose handling is not recorded.
- Revoking still stops new access without recalling anything; an
  `unsupported` grant was never sent, so the peer holds nothing from it.
- The new table is part of the shared sqlc schema, so every generated
  `models.go` gains its struct, as with every earlier table.
- Other dispatcher skips (no local encryption, a disconnected or disabled
  peer, a missing share) remain `unknown` on the share list. Extending the
  record to them would need its own decision.

## Alternatives considered

- **Reuse the audit entry.** Rejected: it is best effort, written outside
  the dispatch transaction and not keyed to a grant, so a missing entry
  cannot be told from a lost one.
- **Write a `federation_outbox` row with a new status.** Rejected: outbox
  rows mean "addressed for delivery" to the delivery worker, requeue, the
  outbox admin list and follow-up routing. A row for an activity that was
  never addressed would change those readers for every activity kind.
- **Infer from the peer's current capabilities.** Rejected: that is the
  forecast, and it can be wrong about what happened when the grant was
  routed.

## References

- Issue #1583; ADR 0049 operational note (2026-12-01) and implementation
  note (2026-12-06).
- `app/internal/db/migrations/00115_federation_share_dispatch_unsupported.sql`
- `app/internal/federation/outbox/dispatcher.go`, `resolver.go` and
  `queries.sql` (`RecordShareDispatchUnsupported`)
- `app/internal/federation/shares/delivery_status.go` (`DeliveryOf`)
