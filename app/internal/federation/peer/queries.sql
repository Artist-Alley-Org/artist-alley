-- name: ListPeers :many
-- Admin audit/list surface. All peers, newest-handshake-first.
-- Bounded LIMIT — admins with thousands of peers would page; v1
-- expects dozens at most.
SELECT id, instance_url, display_name, instance_public_key,
       trust_tier, encryption_policy, enabled, status,
       handshake_at, handshake_by_user_ref, last_seen_at,
       notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters
FROM federation_peers
ORDER BY handshake_at DESC, id DESC
LIMIT $1;

-- name: ListPendingInboundPeers :many
-- Admin "requests awaiting your approval" feed (1.22.B-b).
-- Backed by the federation_peers_pending_inbound_idx partial
-- index so this stays cheap regardless of total table size.
SELECT id, instance_url, display_name, instance_public_key,
       trust_tier, encryption_policy, enabled, status,
       handshake_at, handshake_by_user_ref, last_seen_at,
       notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters
FROM federation_peers
WHERE status = 'pending_inbound'
ORDER BY handshake_at DESC, id DESC;

-- name: GetPeerByID :one
-- Admin detail view + the auth path that resolves "which peer
-- is this inbound activity from?" once we have a UUID.
SELECT id, instance_url, display_name, instance_public_key,
       trust_tier, encryption_policy, enabled, status,
       handshake_at, handshake_by_user_ref, last_seen_at,
       notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters
FROM federation_peers
WHERE id = $1;

-- name: GetPeerByInstanceURL :one
-- Hot read on the inbound federation path: every signed request
-- from a peer arrives addressed-by-URL; we look up the row to
-- (a) authenticate the request via instance_public_key, (b) check
-- the enabled flag + status, (c) update last_seen_at. Cache-
-- fronted at the package layer.
SELECT id, instance_url, display_name, instance_public_key,
       trust_tier, encryption_policy, enabled, status,
       handshake_at, handshake_by_user_ref, last_seen_at,
       notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters
FROM federation_peers
WHERE instance_url = $1;

-- name: ListEnabledPeers :many
-- Hot read on the outbound delivery path: the federation outbox
-- worker (Phase 1.22.D) iterates this set to know who can
-- receive activities. Partial index federation_peers_enabled_idx
-- (revised in migration 00052 to gate on status='connected') means
-- this is sub-ms even with hundreds of peers — and pending
-- peers are excluded so we never deliver to a half-paired peer.
SELECT id, instance_url, display_name, instance_public_key,
       trust_tier, encryption_policy, enabled, status,
       handshake_at, handshake_by_user_ref, last_seen_at,
       notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters
FROM federation_peers
WHERE enabled = TRUE AND status = 'connected'
ORDER BY instance_url;

-- name: InsertPeer :one
-- Manual admin entry (1.22.B-a) + handshake landing (1.22.B-b)
-- both insert here. UNIQUE on instance_url forces the operator
-- to think before re-pairing — the upsert variant
-- (UpdatePeerAfterHandshake) handles re-keying explicitly.
--
-- Status param defaults to 'connected' (manual entry) but the
-- handshake flow passes 'pending_outbound' or 'pending_inbound'
-- per v1.md §11 state machine.
INSERT INTO federation_peers (
    instance_url,
    display_name,
    instance_public_key,
    trust_tier,
    encryption_policy,
    enabled,
    status,
    handshake_by_user_ref,
    notes
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING id, instance_url, display_name, instance_public_key,
          trust_tier, encryption_policy, enabled, status,
          handshake_at, handshake_by_user_ref, last_seen_at,
          notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters;

-- name: UpdatePeer :one
-- Admin edit: change display_name / trust_tier / encryption_policy
-- / enabled / notes / blocked / inbound_muted / inbound_filters. Does
-- NOT change instance_url or
-- instance_public_key — those require defederate+repair (the
-- public_key change in particular signals re-handshake).
UPDATE federation_peers
SET display_name          = COALESCE(sqlc.narg('display_name')::TEXT,       display_name),
    trust_tier            = COALESCE(sqlc.narg('trust_tier')::TEXT,         trust_tier),
    encryption_policy     = COALESCE(sqlc.narg('encryption_policy')::TEXT,  encryption_policy),
    enabled               = COALESCE(sqlc.narg('enabled')::BOOLEAN,          enabled),
    notes                 = COALESCE(sqlc.narg('notes')::TEXT,               notes),
    share_in_visible_list = COALESCE(sqlc.narg('share_in_visible_list')::BOOLEAN, share_in_visible_list),
    blocked               = COALESCE(sqlc.narg('blocked')::BOOLEAN,          blocked),
    inbound_muted         = COALESCE(sqlc.narg('inbound_muted')::BOOLEAN,    inbound_muted),
    inbound_filters       = COALESCE(sqlc.narg('inbound_filters')::TEXT[],   inbound_filters),
    updated_at            = NOW()
WHERE id = $1
RETURNING id, instance_url, display_name, instance_public_key,
          trust_tier, encryption_policy, enabled, status,
          handshake_at, handshake_by_user_ref, last_seen_at,
          notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters;

-- name: LockPeerControl :one
-- #73: the peer's control state (enabled and blocked) and its URL,
-- row-locked for the admin PATCH or DELETE that may change it, so the
-- audited previous state is exact when requests race and a blocked peer
-- is refused against its committed state.
-- #73: and its inbound policy (inbound_muted, inbound_filters), so the
-- audited previous policy is exact too.
SELECT enabled, blocked, instance_url, inbound_muted, inbound_filters FROM federation_peers WHERE id = $1 FOR UPDATE;

-- name: RetireQueuedOutboxForBlockedPeer :execrows
-- #73: in the transaction that blocks the peer, after its row lock (the
-- peer-before-outbox order requeue also takes), every row still queued
-- for it, due now or a scheduled retry, becomes a terminal failure. Each
-- stays eligible for an operator's requeue once the peer is unblocked and
-- resumed; nothing replays it automatically. A transmission already
-- begun is not recalled: its result can no longer change this row.
UPDATE federation_outbox
   SET status     = 'failed',
       last_error = 'peer blocked by an administrator',
       updated_at = NOW()
 WHERE peer_id = $1 AND status = 'queued';

-- name: RetirePendingInboundForBlockedPeer :one
-- #73: in the transaction that blocks the peer, and again in the one that
-- unblocks it, after the peer's row lock: every stored inbound row of the
-- peer still pending (its dependency wait, if any, included), and every
-- pending secondary conversation claim of it, becomes terminal, refused as
-- peer_disabled with the local blocked reason. Nothing it holds is ever
-- applied, also after unblock and resume. Work whose dispatch already
-- began is left to finish: the dispatcher holds a transaction-scoped
-- advisory lock for each row or claim it is dispatching (the inbox
-- dispatcher's 'federation inbox dispatch' lock, the claim runtime's own),
-- and a row or claim whose lock is held is skipped, not retired. Run at
-- unblock, it retires what reached the queue while the peer was blocked:
-- a request whose admission was checked just before the block committed.
WITH pending_rows AS (
    SELECT fi.id FROM federation_inbox fi WHERE fi.peer_id = sqlc.arg('peer_id')::uuid AND fi.status = 'pending'
), free_rows AS (
    SELECT id FROM pending_rows
     WHERE pg_try_advisory_xact_lock(hashtextextended('federation inbox dispatch ' || id::text, 73))
), retired_rows AS (
    UPDATE federation_inbox i
       SET status        = 'rejected',
           reject_reason = 'peer_disabled',
           last_error    = 'peer blocked: an activity admitted before the block was not applied',
           updated_at    = NOW()
      FROM free_rows f
     WHERE i.id = f.id AND i.status = 'pending'
    RETURNING i.id
), dropped_waits AS (
    DELETE FROM federation_conversation_waits w
     USING retired_rows r
     WHERE w.inbox_id = r.id
    RETURNING w.inbox_id
), pending_claims AS (
    SELECT c.inbox_id, c.grant_activity_uri
      FROM federation_inbox_conversation_claims c
      JOIN federation_inbox i ON i.id = c.inbox_id
     WHERE i.peer_id = sqlc.arg('peer_id')::uuid AND c.status = 'pending'
), free_claims AS (
    SELECT inbox_id, grant_activity_uri FROM pending_claims
     WHERE pg_try_advisory_xact_lock(hashtextextended('federation inbox conversation claim ' || inbox_id::text || ' ' || grant_activity_uri, 1608))
), retired_claims AS (
    UPDATE federation_inbox_conversation_claims c
       SET status          = 'rejected',
           reject_reason   = 'peer_disabled',
           last_error      = 'peer blocked: an activity admitted before the block was not applied',
           wait_reason     = NULL,
           waiting_for     = NULL,
           wait_not_before = NULL,
           wait_expires_at = NULL,
           updated_at      = NOW()
      FROM free_claims f
     WHERE c.inbox_id = f.inbox_id AND c.grant_activity_uri = f.grant_activity_uri AND c.status = 'pending'
    RETURNING c.inbox_id
)
SELECT (SELECT count(*) FROM retired_rows)::bigint   AS inbox_rows,
       (SELECT count(*) FROM retired_claims)::bigint AS claims,
       (SELECT count(*) FROM dropped_waits)::bigint  AS waits;

-- name: CompleteOutboundHandshake :one
-- Atomically replaces the pending_outbound placeholder pubkey
-- with the peer's real key (delivered in the confirm envelope)
-- + flips status to connected. The atomic write is important —
-- a separate UPDATE-pubkey-then-UPDATE-status sequence could
-- leave us with the new key but still pending_outbound on a
-- mid-flight crash. A blocked row (#73) is never completed, also when
-- the block commits while its handshake is applied.
UPDATE federation_peers
SET instance_public_key = $2,
    status              = 'connected',
    updated_at          = NOW()
WHERE id = $1 AND status = 'pending_outbound' AND NOT blocked
RETURNING id, instance_url, display_name, instance_public_key,
          trust_tier, encryption_policy, enabled, status,
          handshake_at, handshake_by_user_ref, last_seen_at,
          notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters;

-- name: SetPeerStatus :one
-- Internal handshake state transition: pending_outbound →
-- connected, pending_inbound → connected, etc. Bypasses
-- UpdatePeer because the public PATCH endpoint doesn't expose
-- status changes — those are protocol-driven, not admin-driven.
-- A blocked row (#73) keeps its status.
UPDATE federation_peers
SET status     = $2,
    updated_at = NOW()
WHERE id = $1 AND NOT blocked
RETURNING id, instance_url, display_name, instance_public_key,
          trust_tier, encryption_policy, enabled, status,
          handshake_at, handshake_by_user_ref, last_seen_at,
          notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters;

-- name: AppendPeerNote :one
-- Internal: append a timestamped line to the notes column so
-- the admin UI surfaces transient handshake failures (offer POST
-- timed out, peer 5xx, etc.). $2 is the pre-stamped line.
UPDATE federation_peers
SET notes      = CASE WHEN notes = '' THEN $2 ELSE notes || E'\n' || $2 END,
    updated_at = NOW()
WHERE id = $1
RETURNING id, instance_url, display_name, instance_public_key,
          trust_tier, encryption_policy, enabled, status,
          handshake_at, handshake_by_user_ref, last_seen_at,
          notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters;

-- name: DeletePeer :exec
-- Defederation. Per ADR 0043 §"Trust model" the receiving side
-- of this should cascade-delete federation_shares rows targeting
-- the peer (FK ON DELETE CASCADE on that table, Phase 1.22.C);
-- the audit emission + final aa:Unshare delivery to the peer is
-- the dispatcher's job (Phase 1.22.D).
DELETE FROM federation_peers WHERE id = $1;

-- name: TouchPeerLastSeen :exec
-- Phase 1.22.D inbox path: best-effort bump of last_seen_at when
-- a valid signed request arrives. No row returned; failure
-- (e.g. peer disabled between auth + this write) is logged-and-
-- ignored.
UPDATE federation_peers
SET last_seen_at = NOW()
WHERE instance_url = $1;

-- name: ListVisiblePeers :many
-- The set returned by GET /federation/peers/visible — peers we've
-- opted to expose to anyone who asks. Backed by the partial index
-- federation_peers_visible_idx (enabled AND status=connected AND
-- share_in_visible_list).
SELECT id, instance_url, display_name, instance_public_key,
       trust_tier, encryption_policy, enabled, status,
       handshake_at, handshake_by_user_ref, last_seen_at,
       notes, share_in_visible_list, created_at, updated_at, capabilities, capabilities_negotiated_at, blocked, inbound_muted, inbound_filters
FROM federation_peers
WHERE enabled = TRUE AND status = 'connected' AND share_in_visible_list = TRUE
ORDER BY instance_url;

-- --- Phase 1.22.I-d — capability negotiation ------------------------

-- name: SetPeerCapabilities :execrows
-- Writes the bilateral intersection produced by the handshake
-- engine. The intersection — NOT either side's raw advertised set
-- — is what we record, so the I-e/I-g dispatch gates can rely on
-- "this peer supports X" without re-doing the intersection at
-- every check site. capabilities_negotiated_at moves to NOW() so
-- ListPeersMissingCapabilities stops surfacing this peer. A blocked
-- row's (#73) stored intersection is never refreshed; no row changes then.
UPDATE federation_peers
   SET capabilities = $2,
       capabilities_negotiated_at = NOW()
 WHERE id = $1 AND NOT blocked;

-- name: ListPeersMissingCapabilities :many
-- Operator observability: peers paired before I-d that haven't
-- been re-negotiated. Surfaced on the admin federation page so
-- the operator can trigger re-pairing. Backed by the
-- federation_peers_unnegotiated_idx partial index from migration
-- 00009 so this query stays cheap regardless of total peer count.
SELECT id, instance_url, display_name
  FROM federation_peers
 WHERE capabilities_negotiated_at IS NULL
 ORDER BY instance_url;
