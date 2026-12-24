-- name: UpsertRemoteActor :one
-- The inbound dispatch handler upserts on every inbound activity
-- from a remote actor so display info (display_name, avatar_url)
-- refreshes naturally. ON CONFLICT updates display fields +
-- bumps last_seen_at; first_seen_at stays at its original
-- insertion timestamp.
INSERT INTO federation_remote_actors (
    actor_uri, peer_id, display_name, avatar_url
)
VALUES ($1, $2, $3, $4)
ON CONFLICT (actor_uri) DO UPDATE
SET display_name = EXCLUDED.display_name,
    avatar_url   = EXCLUDED.avatar_url,
    peer_id      = EXCLUDED.peer_id,
    last_seen_at = NOW(),
    updated_at   = NOW()
RETURNING actor_uri, peer_id, display_name, avatar_url,
          first_seen_at, last_seen_at, updated_at;

-- name: GetRemoteActor :one
SELECT actor_uri, peer_id, display_name, avatar_url,
       first_seen_at, last_seen_at, updated_at
FROM federation_remote_actors
WHERE actor_uri = $1;

-- name: ListRemoteActorsByPeer :many
-- Admin per-peer view. Most-recent-active first.
SELECT actor_uri, peer_id, display_name, avatar_url,
       first_seen_at, last_seen_at, updated_at
FROM federation_remote_actors
WHERE peer_id = $1
ORDER BY last_seen_at DESC
LIMIT $2;

-- --- Phase 1.22.I-c — remote-actor encryption-key cache --------------

-- name: SetRemoteActorEncryptionKey :execrows
-- Writes the encryption-key block on an EXISTING remote_actor
-- row. UpsertRemoteActor (the display-info upsert) is the
-- prerequisite — call it first on every inbound activity so the
-- row exists. Returns rowcount; 0 means the actor URI wasn't in
-- the table (caller surfaces as ErrNoActor).
--
-- Handler.SetEncryptionKey runs this only inside the transaction
-- that holds LockRemoteActorEncryptionKey's row lock, after it has
-- decided from the locked row that the write keeps the version
-- monotonic (#1581). The atomic CHECK constraint on the table
-- (migration 00008) means all three columns move together — we
-- can't partial-write.
UPDATE federation_remote_actors
   SET encryption_public_key            = $2,
       encryption_public_key_version    = $3,
       encryption_public_key_updated_at = NOW()
 WHERE actor_uri = $1;

-- name: AdoptRemoteActorEncryptionKey :execrows
-- First-contact key adoption (ADR 0105 O4 for v0.12.0, bootstrap only):
-- gives an actor with NO current encryption key the current key of the
-- actor document fetched at its first contact, and only while the row
-- still holds the pin, lifetime and peer that document was captured
-- under. One statement: a concurrent SetEncryptionKey holding the row
-- lock is waited for and the WHERE is re-evaluated against its result,
-- so an existing current key is never replaced, advanced or rolled back.
-- 0 rows: the actor has a key already, or the binding moved.
UPDATE federation_remote_actors
   SET encryption_public_key            = @encryption_public_key,
       encryption_public_key_version    = @encryption_public_key_version,
       encryption_public_key_updated_at = NOW()
 WHERE actor_uri = @actor_uri
   AND encryption_public_key IS NULL
   AND peer_id = @peer_id
   AND key_lifetime = @key_lifetime
   AND signing_public_key = @signing_public_key;

-- name: LockRemoteActorEncryptionKey :one
-- Handler.SetEncryptionKey's write decision (#1581). Reads the
-- stored key block from the actor row itself, never the LRU, and
-- locks the row until the caller's transaction ends, so concurrent
-- writers for one actor decide one after another against the latest
-- committed version. pgx.ErrNoRows means the actor row doesn't
-- exist; NULL columns mean the actor has no key yet.
--
-- The same locked read also returns the row's lifetime, pinned signing
-- key and peer (#1581, ADR 0105, proposed), so a later check against
-- an envelope's stored stage 10b capture sees exactly the row the
-- write decision is made from. Nothing compares them yet.
SELECT encryption_public_key,
       encryption_public_key_version,
       key_lifetime,
       signing_public_key,
       peer_id
  FROM federation_remote_actors
 WHERE actor_uri = $1
   FOR UPDATE;

-- name: GetRemoteActorEncryptionKey :one
-- Reader path used by I-e outbox encryption + the I-c
-- Handler.GetEncryptionKey cache miss. Returns the actor's
-- current encryption_public_key block when present; pgx.ErrNoRows
-- when the actor row doesn't exist OR the row exists but the key
-- column is NULL. Callers needing to distinguish those cases run
-- GetRemoteActor in tandem.
SELECT encryption_public_key,
       encryption_public_key_version,
       encryption_public_key_updated_at
  FROM federation_remote_actors
 WHERE actor_uri = $1
   AND encryption_public_key IS NOT NULL;

-- name: CountRemoteActorsMissingEncryptionKey :one
-- Operator observability. Backed by the
-- federation_remote_actors_missing_encryption_key_idx partial
-- index so the count is cheap regardless of total actor volume.
SELECT count(*) FROM federation_remote_actors
 WHERE encryption_public_key IS NULL;

-- name: GetRemoteActorSigningKey :one
-- #1526: the pinned signing key of a remote actor, with the peer it
-- is pinned to. signing_public_key is NULL until first pinned.
-- key_lifetime comes from the same row read, so the key and the
-- lifetime it was pinned under are one observation (#1581).
SELECT peer_id, signing_public_key, signing_key_id, key_lifetime
FROM federation_remote_actors
WHERE actor_uri = $1;

-- name: PinRemoteActorSigningKey :one
-- #1526: pin a fetched signing key, trust on first use. Inserts the
-- actor row when absent. On an existing row it only sets the key when
-- none is pinned yet, so a pinned key is never replaced. The row is
-- then claimed for the pinning peer: the caller has already bound the
-- actor URI to that peer's origin, which is what owns the actor
-- namespace (a row left by an older display upsert does not). No row
-- comes back when the update was refused; the caller re-reads.
-- RETURNING sees the key_lifetime the 00111 triggers set (#1581).
INSERT INTO federation_remote_actors (
    actor_uri, peer_id, signing_public_key, signing_key_id, signing_key_pinned_at
)
VALUES ($1, $2, $3, $4, NOW())
ON CONFLICT (actor_uri) DO UPDATE
SET peer_id               = EXCLUDED.peer_id,
    signing_public_key    = EXCLUDED.signing_public_key,
    signing_key_id        = EXCLUDED.signing_key_id,
    signing_key_pinned_at = EXCLUDED.signing_key_pinned_at,
    updated_at            = NOW()
WHERE federation_remote_actors.signing_public_key IS NULL
RETURNING peer_id, signing_public_key, key_lifetime;

-- --- #1581 stale-lifetime sweep (milestone 3b, ADR 0105 proposed) -------

-- name: GetKeyHistorySwitch :one
-- The shared history switch (federation.remote_actors.key_history_enabled).
-- Only the JSON value true enables history; the caller decides that from
-- the raw value. pgx.ErrNoRows means the switch is absent, which is off.
SELECT value FROM system_config WHERE key = $1;

-- name: SweepStaleKeyObservations :one
-- One chunk of the stale-lifetime sweep, in one statement and so one
-- snapshot: the next actors after the keyset cursor, in actor_uri order,
-- then the observations and the list state of those actors whose
-- key_lifetime differs from the actor row's lifetime as this statement
-- sees it (ADR 0105, milestone 4: list state is swept with the
-- observations). Rows of the actor's current lifetime in either table and
-- rows written after the snapshot are never touched. deleted counts
-- observations only; deleted_lists counts list-state rows.
--
-- FOR KEY SHARE SKIP LOCKED skips an actor whose row a writer holds
-- FOR UPDATE (that writer cleans the same actor in its own transaction;
-- otherwise the next pass revisits it) and does not block the display
-- upsert or pin, which never change actor_uri. LIMIT counts only the rows
-- actually locked, so fewer than chunk_actors means the end of the
-- keyspace was reached. The caller takes the actor table first (parent
-- before ledger), matching the writer and the 00111 down.
WITH chunk AS (
    SELECT actor_uri, key_lifetime
      FROM federation_remote_actors
     WHERE actor_uri > sqlc.arg(after_actor)::text
     ORDER BY actor_uri
     LIMIT sqlc.arg(chunk_actors)::int
       FOR KEY SHARE SKIP LOCKED
), stale AS (
    DELETE FROM federation_remote_encryption_key_observations o
     USING chunk c
     WHERE o.actor_uri = c.actor_uri
       AND o.key_lifetime <> c.key_lifetime
    RETURNING o.actor_uri
), stale_lists AS (
    DELETE FROM federation_remote_encryption_key_lists l
     USING chunk c
     WHERE l.actor_uri = c.actor_uri
       AND l.key_lifetime <> c.key_lifetime
    RETURNING l.actor_uri
)
SELECT COALESCE((SELECT max(chunk.actor_uri) FROM chunk), '')::text AS last_actor,
       (SELECT count(*) FROM chunk)::bigint AS actors,
       (SELECT count(*) FROM stale)::bigint AS deleted,
       (SELECT count(*) FROM stale_lists)::bigint AS deleted_lists;

-- --- #1581 inline observation writer (milestone 3b, ADR 0105 proposed) ---
-- Every statement below runs inside SetEncryptionKey's transaction, in a
-- savepoint, while that transaction holds the actor row lock taken by
-- LockRemoteActorEncryptionKey. Every ledger writer serialises on that lock,
-- and the stale-lifetime sweep skips a locked actor.

-- name: DeleteEarlierLifetimeKeyObservations :execrows
-- Atomic cleanup before any insert: the actor's rows of every lifetime
-- other than the locked row's current one.
DELETE FROM federation_remote_encryption_key_observations
 WHERE actor_uri = $1
   AND key_lifetime <> $2;

-- name: DeleteEarlierLifetimeKeyLists :execrows
-- The same atomic cleanup for list state (ADR 0105, milestone 4): the
-- actor's list-state rows of every lifetime other than the locked row's
-- current one, in the same savepoint as the observation cleanup. The
-- current lifetime's list state is never touched.
DELETE FROM federation_remote_encryption_key_lists
 WHERE actor_uri = $1
   AND key_lifetime <> $2;

-- name: ListLifetimeKeyObservations :many
-- The retained rows of one actor and lifetime (at most the 64-row cap),
-- with the fields the prune order and protection need. Never key material
-- beyond the stored bytes compared for a same-version conflict.
SELECT version, public_key, first_source, last_listed_at, delisted_at
  FROM federation_remote_encryption_key_observations
 WHERE actor_uri = $1
   AND key_lifetime = $2
 ORDER BY version;

-- name: InsertInlineKeyObservation :exec
-- A first inline observation of (actor, lifetime, version): both observed
-- times are the envelope's receipt time; the list fields stay NULL.
INSERT INTO federation_remote_encryption_key_observations (
    actor_uri, key_lifetime, peer_id, version, public_key,
    first_source, first_observed_at, last_observed_at
) VALUES (
    sqlc.arg(actor_uri), sqlc.arg(key_lifetime), sqlc.arg(peer_id), sqlc.arg(version), sqlc.arg(public_key),
    'inline', sqlc.arg(observed_at), sqlc.arg(observed_at)
);

-- name: TouchKeyObservation :execrows
-- A repeat with the same bytes: last_observed_at moves only forward.
UPDATE federation_remote_encryption_key_observations
   SET last_observed_at = sqlc.arg(observed_at)
 WHERE actor_uri = sqlc.arg(actor_uri)
   AND key_lifetime = sqlc.arg(key_lifetime)
   AND version = sqlc.arg(version)
   AND last_observed_at < sqlc.arg(observed_at);

-- name: DeleteKeyObservation :execrows
-- The one row the cap prunes.
DELETE FROM federation_remote_encryption_key_observations
 WHERE actor_uri = $1
   AND key_lifetime = $2
   AND version = $3;

-- --- #1581 list token (milestone 4 prerequisite, ADR 0105 accepted) ----
-- The two statements below have no production caller yet. A list writer
-- may reach federation_remote_encryption_key_lists only after the ADR's
-- milestone 4 cleanup (the stale-lifetime sweep and every writer's atomic
-- cleanup covering list state) has been reviewed and shipped.

-- name: AllocateKeyListToken :one
-- One list token, allocated explicitly: the next value of the CACHE 1
-- list-token sequence (00114). Tokens are unique and strictly increasing in
-- the order the database allocates them, across sessions. nextval is not
-- undone by a rollback, so a token that is never applied is a harmless gap.
-- A production caller allocates once per received and parsed
-- aa:encryptionPublicKeys list, after its body has been read and validated
-- and before the list waits for stage 10b, outside the transaction that
-- applies it (ADR 0105, "Ordering list observations").
SELECT nextval('public.federation_remote_encryption_key_list_token_seq'::regclass)::bigint AS token;

-- name: ApplyKeyListState :execrows
-- Records list token K for one actor and lifetime when K is newer than the
-- stored token. 1 row: inserted (the first list of this lifetime) or
-- advanced. 0 rows: stale (the stored token is at or above K) and no column
-- changes. Order comes only from the token. last_list_received_at is the
-- list's local receipt time, kept as metadata, and moves backwards when a
-- later token was received earlier. peer_id is written on insert only:
-- within one lifetime the peer cannot change.
--
-- A production caller must, in its own READ COMMITTED transaction (ADR 0105,
-- "When writers check it" and "List transitions"):
--   - take the actor row lock (LockRemoteActorEncryptionKey) first, which
--     serialises every list and observation writer of the actor, and run no
--     list statement unless the locked key_lifetime, signing_public_key and
--     peer_id equal the authenticated capture the list was verified under;
--   - apply the list's observation transitions in the same transaction, and
--     only when this statement reports 1; a conflicting entry must leave the
--     list state unchanged, so detect it before this statement or roll the
--     transaction back;
--   - never record a missing, malformed or failed list as an empty one.
INSERT INTO federation_remote_encryption_key_lists AS l (
    actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at
) VALUES (
    sqlc.arg(actor_uri), sqlc.arg(key_lifetime), sqlc.arg(peer_id),
    sqlc.arg(list_token), sqlc.arg(received_at)
)
ON CONFLICT (actor_uri, key_lifetime) DO UPDATE
   SET last_list_token = EXCLUDED.last_list_token,
       last_list_received_at = EXCLUDED.last_list_received_at
 WHERE l.last_list_token < EXCLUDED.last_list_token;

-- --- #1581 document list writer (milestone 4 S2, ADR 0105 accepted) ----
-- Every statement below runs inside ApplyKeyList's own READ COMMITTED
-- transaction, after LockRemoteActorEncryptionKey has locked the actor row,
-- the history switch has read JSON true, the binding has matched and
-- ApplyKeyListState has reported 1. Nothing calls them in production yet.

-- name: RelistKeyObservation :execrows
-- A listed version this lifetime already holds with the same bytes: listed
-- again at the list's receipt time, which is metadata and may move
-- backwards; last_observed_at moves only forward; a delisting is cleared.
-- The first-seen fields never change. public_key guards the row: a row
-- with other bytes is a conflict, which the caller detects first.
UPDATE federation_remote_encryption_key_observations
   SET last_listed_at = sqlc.arg(received_at),
       last_observed_at = GREATEST(last_observed_at, sqlc.arg(received_at)),
       delisted_at = NULL
 WHERE actor_uri = sqlc.arg(actor_uri)
   AND key_lifetime = sqlc.arg(key_lifetime)
   AND version = sqlc.arg(version)
   AND public_key = sqlc.arg(public_key);

-- name: DelistOmittedKeyObservations :execrows
-- The omission step: a row of this lifetime that a list named before
-- (last_listed_at set) and this list leaves out is marked delisted at the
-- list's receipt time, once. A row never listed (inline only) is left
-- alone, and so is a row already delisted.
UPDATE federation_remote_encryption_key_observations
   SET delisted_at = sqlc.arg(received_at)
 WHERE actor_uri = sqlc.arg(actor_uri)
   AND key_lifetime = sqlc.arg(key_lifetime)
   AND last_listed_at IS NOT NULL
   AND delisted_at IS NULL
   AND version <> ALL (sqlc.arg(listed_versions)::int[]);

-- name: InsertDocumentKeyObservation :exec
-- A listed version this lifetime does not hold: a new actor_document row
-- whose observed and listed times are all the list's receipt time.
INSERT INTO federation_remote_encryption_key_observations (
    actor_uri, key_lifetime, peer_id, version, public_key,
    first_source, first_observed_at, last_observed_at, last_listed_at
) VALUES (
    sqlc.arg(actor_uri), sqlc.arg(key_lifetime), sqlc.arg(peer_id), sqlc.arg(version), sqlc.arg(public_key),
    'actor_document', sqlc.arg(received_at), sqlc.arg(received_at), sqlc.arg(received_at)
);
