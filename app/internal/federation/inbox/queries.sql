-- name: InsertInbox :one
-- Persist a received envelope at pipeline stage 10. UNIQUE on
-- activity_uri makes replays surface as a constraint violation
-- (caller maps to 200 OK + no-op), so a replay never replaces the
-- stored row's capture. verified_key_lifetime and verified_signing_key
-- are the actor key stage 10b verified the envelope against, from one
-- actor row read (#1581, ADR 0105, proposed); nothing reads them yet.
--
-- #73: the row is stored only while its peer is not blocked, read on the
-- peer's committed row under a share lock: an insert racing a block
-- either commits first (the block then retires it) or waits for the
-- block and stores nothing (no row: the caller's transient error, and the
-- sender's retry meets the admission refusal).
INSERT INTO federation_inbox (
    activity_uri,
    peer_id,
    actor_uri,
    activity_type,
    object_kind,
    object_id,
    envelope_json,
    http_sig_key,
    verified_key_lifetime,
    verified_signing_key
)
SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10
  FROM federation_peers p
 WHERE p.id = $2 AND NOT p.blocked
   FOR SHARE OF p
RETURNING id, activity_uri, peer_id, actor_uri, activity_type,
          object_kind, object_id, envelope_json, http_sig_key,
          received_at, status, reject_reason, dispatch_attempts,
          last_attempt_at, last_error, processed_at,
          correlation_activity_id, created_at, updated_at, was_encrypted, decrypted_with_key_version,
          verified_key_lifetime, verified_signing_key;

-- name: InsertInboxRejected :one
-- #1569: persist an authenticated envelope whose activity type this
-- receiver does not apply, directly as status='rejected'. It is never
-- pending, so the dispatcher never picks it up and nothing retries it;
-- envelope_json keeps the envelope for diagnosis. UNIQUE on
-- activity_uri still applies: a duplicate surfaces as a constraint
-- violation, and the caller answers from the stored row.
INSERT INTO federation_inbox (
    activity_uri,
    peer_id,
    actor_uri,
    activity_type,
    object_kind,
    object_id,
    envelope_json,
    http_sig_key,
    status,
    reject_reason,
    last_error
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'rejected', $9, $10)
RETURNING id, status, reject_reason;

-- name: LockInboxDispatch :one
-- #73: the dispatcher's claim of one stored row, a transaction-scoped
-- advisory lock held for the whole dispatch (the row's apply and its
-- outcome write); false when another dispatcher, or a block retiring the
-- row, holds it. The block skips a row whose lock is held: its dispatch
-- already began.
SELECT pg_try_advisory_xact_lock(hashtextextended('federation inbox dispatch ' || sqlc.arg('id')::uuid::text, 73)) AS held;

-- name: GetInboxDispatchState :one
-- #73: read under the dispatcher's lock (LockInboxDispatch), after it: the
-- row's committed status and reason, and its peer's block. A row that is no
-- longer pending (a block retired it) is not dispatched again.
SELECT i.status, i.reject_reason, p.blocked
  FROM federation_inbox i
  JOIN federation_peers p ON p.id = i.peer_id
 WHERE i.id = $1;

-- name: GetInboxByID :one
SELECT id, activity_uri, peer_id, actor_uri, activity_type,
       object_kind, object_id, envelope_json, http_sig_key,
       received_at, status, reject_reason, dispatch_attempts,
       last_attempt_at, last_error, processed_at,
       correlation_activity_id, created_at, updated_at, was_encrypted, decrypted_with_key_version,
       verified_key_lifetime, verified_signing_key
FROM federation_inbox
WHERE id = $1;

-- name: GetInboxByActivityURI :one
SELECT id, activity_uri, peer_id, actor_uri, activity_type,
       object_kind, object_id, envelope_json, http_sig_key,
       received_at, status, reject_reason, dispatch_attempts,
       last_attempt_at, last_error, processed_at,
       correlation_activity_id, created_at, updated_at, was_encrypted, decrypted_with_key_version,
       verified_key_lifetime, verified_signing_key
FROM federation_inbox
WHERE activity_uri = $1;

-- name: ListPendingInbox :many
-- Background worker fetches the next batch ordered by receipt
-- time (FIFO). Caller passes a chunk size; partial index
-- federation_inbox_pending_idx keeps this O(log N). A conversation-1
-- row waiting for its dependency (#1608, federation_conversation_waits)
-- is left out until its not_before time; no other row has a wait.
SELECT id, activity_uri, peer_id, actor_uri, activity_type,
       object_kind, object_id, envelope_json, http_sig_key,
       received_at, status, reject_reason, dispatch_attempts,
       last_attempt_at, last_error, processed_at,
       correlation_activity_id, created_at, updated_at, was_encrypted, decrypted_with_key_version,
       verified_key_lifetime, verified_signing_key
FROM federation_inbox
WHERE status = 'pending'
  AND NOT EXISTS (SELECT 1 FROM federation_conversation_waits w
                   WHERE w.inbox_id = federation_inbox.id AND w.not_before > now())
ORDER BY received_at
LIMIT $1;

-- name: MarkInboxProcessed :one
-- Worker stage 13: dispatch succeeded. Records the per-row
-- encryption observability columns (1.22.I-f, migration 00011):
-- was_encrypted=true when the dispatcher took the stage-4 decrypt
-- branch; decrypted_with_key_version captures which receiver key
-- version actually opened the payload (NULL on plaintext rows so
-- the admin filter `WHERE decrypted_with_key_version IS NOT NULL`
-- isolates the encrypted-rows view).
UPDATE federation_inbox
SET status                     = 'processed',
    processed_at               = NOW(),
    last_attempt_at            = NOW(),
    dispatch_attempts          = dispatch_attempts + 1,
    correlation_activity_id    = $2,
    was_encrypted              = $3,
    decrypted_with_key_version = $4,
    last_error                 = '',
    updated_at                 = NOW()
WHERE id = $1
RETURNING id, status, processed_at, correlation_activity_id,
          was_encrypted, decrypted_with_key_version;

-- name: MarkInboxRejected :one
-- Worker stage 12: gate rejected or domain handler said "permanent
-- failure, do not retry." reason MUST be a closed-catalogue value
-- per docs/spec/federation/v1.md §12.1.
UPDATE federation_inbox
SET status            = 'rejected',
    reject_reason     = $2,
    last_attempt_at   = NOW(),
    dispatch_attempts = dispatch_attempts + 1,
    last_error        = $3,
    updated_at        = NOW()
WHERE id = $1
RETURNING id, status, reject_reason;

-- name: MarkInboxAttemptFailed :one
-- Worker stage 13 transient-failure path. Increments dispatch_
-- attempts + records the error, but keeps status='pending' so
-- the worker picks it up again on the next tick. Distinct from
-- MarkInboxFailedTerminal which moves to status='failed' after
-- the attempts cap is reached or the error is non-retryable.
UPDATE federation_inbox
SET last_attempt_at   = NOW(),
    dispatch_attempts = dispatch_attempts + 1,
    last_error        = $2,
    updated_at        = NOW()
WHERE id = $1
RETURNING id, status, dispatch_attempts;

-- name: MarkInboxFailedTerminal :one
-- Worker stage 13 terminal-failure path. The row will NOT be
-- retried automatically; an operator must trigger the re-queue
-- button (1.22.D-c). Use when:
--   - dispatch_attempts has hit the configured cap, OR
--   - the domain handler returned a non-retryable error.
UPDATE federation_inbox
SET status            = 'failed',
    last_attempt_at   = NOW(),
    dispatch_attempts = dispatch_attempts + 1,
    last_error        = $2,
    updated_at        = NOW()
WHERE id = $1
RETURNING id, status, dispatch_attempts;

-- name: RequeueFailedInbox :one
-- Operator action (1.22.D-c admin UI re-queue button) — moves a
-- failed row back to pending so the worker picks it up again on
-- the next tick. Resets dispatch_attempts to 0 — the gold-
-- standard semantic is "treat the next attempt as a fresh start
-- against the cap." Operator-driven recovery flow shouldn't
-- inherit the prior failure history's attempt counter (which
-- would terminal-fail on attempt 1 if it was already at the cap).
-- The dispatch_attempts history is preserved in last_error +
-- the per-attempt audit events.
UPDATE federation_inbox
SET status            = 'pending',
    dispatch_attempts = 0,
    last_error        = '',
    updated_at        = NOW()
WHERE id = $1 AND status = 'failed'
RETURNING id, status, dispatch_attempts;

-- name: ListInboxByPeer :many
-- Admin per-peer view. Returns most recent N regardless of
-- status so the page shows pending + processed + rejected + failed
-- in one feed.
SELECT id, activity_uri, peer_id, actor_uri, activity_type,
       object_kind, object_id, envelope_json, http_sig_key,
       received_at, status, reject_reason, dispatch_attempts,
       last_attempt_at, last_error, processed_at,
       correlation_activity_id, created_at, updated_at, was_encrypted, decrypted_with_key_version,
       verified_key_lifetime, verified_signing_key
FROM federation_inbox
WHERE peer_id = $1
ORDER BY received_at DESC
LIMIT $2;

-- name: CountInboxByStatusByPeer :many
-- Admin dashboard rollup: per-peer counts grouped by status. Cheap
-- via federation_inbox_by_peer_idx + the worker keeps the partial
-- index's working set small.
SELECT status, COUNT(*)::BIGINT AS n
FROM federation_inbox
WHERE peer_id = $1
GROUP BY status;

-- name: ListInboxForAdmin :many
-- Filtered + paginated admin list for /admin/federation/inbox
-- (Phase 1.22.D-c). All filters optional (NULL = skip). Cursor
-- pagination by (received_at, id) tuple — opaque to clients,
-- deterministic under concurrent inserts.
SELECT id, activity_uri, peer_id, actor_uri, activity_type,
       object_kind, object_id, envelope_json, http_sig_key,
       received_at, status, reject_reason, dispatch_attempts,
       last_attempt_at, last_error, processed_at,
       correlation_activity_id
FROM federation_inbox
WHERE (sqlc.narg('peer_id')::uuid IS NULL
       OR peer_id = sqlc.narg('peer_id')::uuid)
  AND (sqlc.narg('status')::text IS NULL
       OR status = sqlc.narg('status')::text)
  AND (sqlc.narg('activity_type')::text IS NULL
       OR activity_type = sqlc.narg('activity_type')::text)
  AND (sqlc.narg('since')::timestamptz IS NULL
       OR received_at >= sqlc.narg('since')::timestamptz)
  AND (sqlc.narg('cursor_received_at')::timestamptz IS NULL
       OR (received_at, id) < (
           sqlc.narg('cursor_received_at')::timestamptz,
           sqlc.narg('cursor_id')::uuid
       ))
ORDER BY received_at DESC, id DESC
LIMIT sqlc.arg('limit_n')::int;
