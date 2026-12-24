---
id: "0105"
title: Remote federation key history
status: accepted
date: 2026-12-03
area: security
phases:
  - "1.22"
supersedes: []
related:
  - "0043"
  - "0049"
tags:
  - federation
  - cryptography
  - key-rotation
excerpt: >-
  A receiver first keeps a bounded ledger of the encryption public keys it
  has observed for each remote actor, each row tied to one lifetime of the
  actor's pairing and signing pin and ordered by database-issued tokens,
  starting from empty and inert tables, and does not use any earlier key to
  decrypt until the acceptance and refresh decisions listed here are made.
---

# ADR 0105: Remote federation key history

> **Status note (2026-12-03):** proposed on 2026-12-02, accepted on
> 2026-12-03 for the observation design in this record and for O3 ("Row
> cap, pruning and cleanup") only. Observed ledger rows are excluded from
> inbound decryption and from outbound current-key selection. Both keep
> reading the existing current key
> (`federation_remote_actors.encryption_public_key` and `_version`) under
> its unchanged monotonic rule, so a key that is also in the ledger stays
> usable only through that path. The inline writer and the stale-lifetime
> sweep run only behind the shared history switch, which is off by
> default; only the JSON value `true` turns it on. The staging validation,
> disablement and rollback requirements under "Row cap, pruning and
> cleanup" still apply. O1, O2 and O4 to O9 remain open and are not
> decided by this acceptance. "Implementation" records the state of each
> slice on 2026-12-03.
>
> **Status note (2026-12-04):** O6a, the first-contact part of O6, is
> accepted on 2026-12-04 as an engineering decision (see O6 under "Not
> decided here"). A list from an actor document that the existing
> resolver fetched at first contact may become a pending observation
> only when that document's signing key equals the effective pin, and
> is discarded otherwise. The pin, the
> signing result, the envelope's answer and its retry behavior stay as
> they are, and nothing re-pins, refetches or rotates a signing key. This
> records a decision only: no document observation is delivered, and the
> list-token primitives still have no production caller. O6b (a signing
> key that changes after the pin), O1, O2, O4, O5 and O7 to O9 stay open,
> so selection, the protocol, the spec and every default are unchanged.
> "Implementation" records the state of each slice on 2026-12-04.
>
> **Status note (2026-12-04, later): S1 to S4 merged, O5 split.** The
> four document-observation slices of milestone 4 are merged into `dev`
> (merge `72f1d6f5`, PR #1700), so the previous note's "no document
> observation is delivered" and "no production caller" describe the
> state before them. The merged code is not an enabled or released
> feature: it runs only behind the history switch, which stays off by
> default (only the JSON value `true` turns it on), it is on `dev` only,
> and observed rows are still excluded from decryption and from
> outbound current-key selection. O5 is split. O5a, the sender key-id
> check, is accepted as an engineering decision for a separate, future
> implementation; O5b, recipient key-id validation and recipient
> selection, stays open. See O5 under "Not decided here" and
> "Implementation". O1, O2, O4, O6b and O7 to O9 stay open.
>
> **Status note (2026-12-04): O5a on `dev`, O5b decided.** O5a,
> the sender key-id check, is implemented on `dev` by PR #1702 (merge
> `b1a3f221`), so the previous note's "separate, future implementation"
> describes the state before it. It is not in a release: the latest
> release, v0.11.1, does not check either key id. O5b is accepted as an
> engineering decision for a separate, future implementation: the
> recipient key id selects one exact local key and conveys no
> authorization (see O5 under "Not decided here"). Until O5b ships, the
> receiver still chooses the recipient from the envelope's `to` and `cc`
> addresses and does not check `recipient_key_id`. The wire, the history
> switch (off by default) and the exclusion of observed rows from
> decryption and outbound selection are unchanged. O1, O2, O4, O6b and
> O7 to O9 stay open.
>
> **Status note (2026-12-05): O5b on `dev`.** O5b, recipient key-id
> selection, is implemented on `dev` by PR #1704 (merge `7770288d`), so
> the previous note's "separate, future implementation" and "Until O5b
> ships" describe the state before it. It is not in a release: the
> latest release, v0.11.1, checks neither key id and still chooses the
> recipient from `to` and `cc`. On `dev` the receiver selects the local
> recipient key only by a `recipient_key_id` that literally equals a
> local account's canonical key id, with no `to` or `cc` fallback, and
> the selection conveys no authorization (see O5 under "Not decided
> here" and "Implementation"). The wire, the history switch (off by
> default) and the exclusion of observed rows from decryption and
> outbound selection are unchanged. #1581 stays open for historical
> sender key selection, rotation evidence and operator guidance, and O1,
> O2, O4, O6b and O7 to O9 stay open.
>
> **Status note (2026-12-05, later): O1 for v0.12.0, current version
> only.** An engineering decision for the v0.12.0 release keeps sender
> decryption confined to the one cached current encryption key of the
> envelope's `actor`, at exactly the declared `sender_key_version`,
> after the existing O5b and O5a key-id checks and, for newly received
> rows, stage 10b admission. Any other declared version, older or not
> yet learned, is unavailable: the row is rejected at dispatch with the
> existing stored `decrypt_failed` outcome and the fixed internal reason
> `sender_key_version_unavailable`, and the receipt and replay answers
> are unchanged. A row stored around a sender rotation can therefore
> fail at dispatch once the cached key has changed. Observed ledger rows
> stay excluded from inbound decryption and outbound selection, and the
> history switch stays off by default. The decision defers historical
> use for this release; it does not resolve the rotation acceptance
> #1581 tracks. O1 itself stays open (see O1 under "Not decided here"),
> as do O2, O4, O6b and O7 to O9.
>
> **Status note (2026-12-14): O7 decided, 7 days.** The owner ruled on
> O7 on 2026-12-14: the local retention default is 7 days, as ADR 0049
> Decision 4 says. `userkeys.DefaultRetentionDays` is 7, so a fresh
> install, or a `federation.user_keys.retained_until_days` value that is
> missing, unreadable or not a positive whole number, retains a rotated
> key for 7 days; a positive value still overrides it. Only rotations
> from now on are affected: each retained key keeps the `retained_until`
> stored when it was rotated. ADR 0049 carries the matching dated note.
> This is a policy for this instance's own keys only: peer retention,
> sender selection (current version only, the O1 note above) and the
> history ledger are unchanged. O1, O2, O4, O6b, O8 and O9 stay open.
>
> **Status note (2026-12-23): O4 for v0.12.0, bootstrap only.** The
> owner decided O4 narrowly on 2026-12-23. Without it, two freshly
> paired instances could never exchange a first encryption key. A Like,
> comment, Undo or edit of a received object has no local tier, so it is
> sealed to the recipient's current key or refused (#1525). That key
> was only ever learned from an inline advertisement on such an already
> sealed activity. Every recipient action on a received post was
> therefore refused (`encryption_required_but_unavailable`), as the
> nightly dogfood run 51358506309 and a fresh two-instance stack showed.
> The two-instance gates had hidden this with a TEST-ONLY key seed.
>
> The rule: the actor document fetched at an actor's first contact,
> whose signing key equals the effective pin, gives an actor that has
> **no** current encryption key its first entry (the current key, spec
> §8.3) as the current key. This happens once the envelope that caused
> the fetch has passed stage 10b, and only while the actor row still
> holds that pin, lifetime and peer. It is one conditional statement
> (`AdoptRemoteActorEncryptionKey`), audited as a first advertisement
> (`federation.remote_actor.key_updated`, previous version 0).
>
> - **It never replaces, advances or rolls back a current key.** Inline
>   advertisements keep that role under the monotonic rule. A document
>   observation of a higher version still does not advance the current
>   key, so the rest of O4 stays open.
> - **It does not depend on the history switch.** A list captured with
>   the switch off has no token and is never recorded. Nothing in the
>   ledger, decryption or the O1 sender selection changes.
>
> Code: `app/internal/federation/remote/key_document_adoption.go` and
> `inbox.Handler.SetKeyAdopter`. O1, O2, O6b, O8 and O9 stay open, and
> so does the advance half of O4.

## Context

ADR 0049 (Track B) gives every user an X25519 keypair, distributes the
public key through the actor profile (Decision 2) and keeps a rotated
local key for a grace window (Decision 4). Issue #1581 tracks the parts
of rotation that do not work yet. Four slices have landed on `dev` since
2026-12-01:

1. **Recipient version selection.** The inbox opens an envelope only
   with the local recipient key at exactly `recipient_key_version`, and
   only while that version is current or retained
   (`app/internal/federation/inbox/decrypt.go`, `DecryptForUser`).
2. **Actor-profile publication.** The actor document at
   `GET /users/{username}` carries the optional member
   `aa:encryptionPublicKeys` (spec §8.3 amendment): the current key
   first, then retained versions newest first. Each entry is exactly
   `{type, publicKeyBase64, version}`, there are at most 32 entries and
   there are no timestamps (`app/internal/http/actor_document.go`).
3. **Monotonic current key.** `remote.Handler.SetEncryptionKey`
   (`app/internal/federation/remote/encryption_keys.go`) decides each
   write under a row lock on the actor row. A higher version replaces
   the stored one; a lower version is a late delivery and is dropped;
   the same version with different bytes is refused with
   `ErrEncryptionKeyVersionConflict` and the first pair is kept.
4. **Exact cached sender version.** `Dispatcher.tryDecryptInbound`
   (`app/internal/federation/inbox/dispatcher.go`) uses the one cached
   sender key only when the envelope's `sender_key_version` equals the
   cached version. Any other version is rejected as `decrypt_failed`,
   with the internal reason `sender_key_version_unavailable`.

What remains is the sender side of rotation (spec *Implementation
status* D8). A receiver holds exactly one public key per remote actor
(`federation_remote_actors.encryption_public_key` and `_version`). That
key is learned only from the inline `aa:encryptionPublicKey`
advertisement, and in an encrypted envelope that advertisement is
inside the ciphertext. So:

- **In flight across a sender rotation.** Once version N+1 is cached,
  an envelope sealed with N and still pending is rejected. Before
  slice 4 it failed in the box open; it is now rejected by name.
- **New sender version not yet learned.** An envelope sealed with N+1
  is rejected while N is cached. The receiver has no way to learn N+1
  from encrypted traffic alone.
- **Recipient rotation seen from the sender.** The sender keeps sealing
  to its cached recipient key until that key leaves the recipient's
  retention window.

The producer half of a fix already exists (slice 2), but no receiver
reads it. Two distinct things are needed, and they carry different
risks:

- **Observation.** Recording which public keys this instance has seen
  for an actor, from which authenticated source, and when it saw them.
  This is bookkeeping. It cannot open a message, and it cannot change
  the key used to seal one.
- **Use.** Letting a recorded earlier key open an envelope, or letting
  a recorded key become the key this instance seals to. This changes
  what the inbox accepts and what the outbox sends. It needs an
  acceptance rule that the extension cannot supply by itself: the list
  carries no timestamps, so a receiver cannot learn when the sender
  retired a version, only that the version was listed when it fetched
  the list.

The rev975 contract review set out the consumer path (storage first,
then selection, then outbound refresh, then two-instance evidence). This
record fixes the first part as a separate, reviewable decision and
lists what must still be decided before any use.

Facts that bound the design:

- **Actor binding is by origin.** The inbox refuses an actor that is
  not a `/users/{name}` actor of the authenticated peer before any key
  lookup (`inbox.ActorBoundToPeer`, stage 10b of the inbox handler).
  `federation_peers.instance_url` is unique, and
  `federation_remote_actors.peer_id` is `ON DELETE CASCADE`, so
  deleting a peer removes its actor rows. Re-pairing an origin after a
  delete creates a new peer id.
- **The actor row's peer can change without touching its encryption
  key.**
  - `UpsertRemoteActor` sets `peer_id` to the sending peer on every
    display upsert.
  - `PinRemoteActorSigningKey` claims a row that has no pinned signing
    key for the pinning peer.
  - Neither statement touches `encryption_public_key`,
    `encryption_public_key_version` or
    `encryption_public_key_updated_at`.

  So the current mirror can hold a key that was written while the row
  belonged to a different pairing. The mirror's
  `encryption_public_key_updated_at` is the time of its last write or
  same-key refresh (`SetRemoteActorEncryptionKey` sets it to `NOW()`),
  not the time the key was first observed.
- **A peer and pin can return to earlier values.** An actor row can
  move to another peer and back, and an operator re-pins by clearing
  the signing columns, after which the same key bytes may be pinned
  again. Comparing the current `peer_id` and pin bytes cannot tell
  those successive periods apart.
- **Signing keys are pinned on first use and then fixed.**
  `remote.SigningKeyResolver.SigningKey` returns a key already pinned
  to this peer. Otherwise it fetches the actor document once per peer
  and actor (singleflight) and pins its key. If another caller pinned
  first, the pin it lost to is returned instead (`pin` re-reads the
  winner). A key pinned to another peer makes the actor unknown. The
  document is fetched only while nothing is pinned, through the
  peer-bound path: this instance's signed request, a 3 second timeout,
  no redirects and a 64 KiB body cap.
- **Stage 10b runs before everything else that can reject an envelope.**
  `Handler.verifyActorSignature` (stage 10b) obtains the effective key
  from the resolver, inside the same request, and verifies the
  envelope's Ed25519 signature. Member validation (stage 10a), storage,
  and the queued decryption and dispatch all come later. Any of them
  can still reject the activity. A transient key failure is a
  retryable 503.
- **There are no triggers on `federation_remote_actors` today**
  (`app/schema.sql`), so any trigger added there would add work to
  every display upsert and pin.
- **Older peers.** Release v0.11.1 serves no actor document; its
  envelopes are already refused by the #1526 per-actor signature check
  until it upgrades (spec D1). A `dev` peer from before slice 2 serves
  the document without the member.
- **Local and remote retention are different questions.** ADR 0049
  Decision 4 says 7 days. The runtime default of
  `federation.user_keys.retained_until_days` was 30 days
  (`userkeys.DefaultRetentionDays`) when this record was written; it is
  7 days since the O7 ruling (status note of 2026-12-14). Both govern this instance's own
  keys, and each stored `retained_until` is fixed when the key is
  rotated. They say nothing about how long a peer keeps its keys.

## Decision

### Observation and use are separate

The receiver keeps an **observation ledger** of remote encryption public
keys. The ledger records facts: during this lifetime of an actor's
pairing and signing pin, this version with these bytes was presented
through this source, received in this order and at these local times.
Recording a key never makes it usable.

**Use** of a recorded key means opening an inbound envelope with a
non-current sender version, or letting a recorded key become the
current key that outbound sealing reads. Use is not enabled by this
ADR. It needs the decisions under "Not decided here", recorded in a
later accepted amendment to this ADR or in a new ADR.

The current key stays where it is today:
`federation_remote_actors.encryption_public_key` and `_version`, read
by the outbox and the #1583 delivery forecast. This record changes
neither the current key's monotonic rule nor its readers. Milestone 1
also leaves the display upsert and signing pin statements untouched.

### The ledger tables

Two tables, both empty when created.

`federation_remote_encryption_key_observations`, one row per observed
version within one lifetime:

| Column | Meaning |
|---|---|
| `actor_uri` | the remote actor |
| `key_lifetime` | the actor's lifetime identifier the observation was captured under (see "The lifetime identifier") |
| `peer_id` | the authenticated peer of that lifetime |
| `version` | the advertised key version, at least 1 |
| `public_key` | exactly 32 bytes |
| `first_source` | `inline` or `actor_document`; there is no backfill source |
| `first_observed_at` | local receipt time of the observation that inserted the row (metadata) |
| `last_observed_at` | local receipt time of the latest applied observation with the same bytes (metadata) |
| `last_listed_at` | local receipt time of the latest applied list containing this version; null if never listed (metadata) |
| `delisted_at` | local receipt time of the applied list that first omitted it after it was listed; null otherwise (metadata) |

The primary key is `(actor_uri, key_lifetime, version)`.

`federation_remote_encryption_key_lists`, one row per actor and
lifetime that has had a list applied: `actor_uri`, `key_lifetime`,
`peer_id`, `last_list_token` (see "Ordering list observations") and
`last_list_received_at` (metadata). The primary key is
`(actor_uri, key_lifetime)`.

Both tables have checks (`version >= 1`, 32-byte keys, the
`first_source` values, non-negative tokens) and two foreign keys, both
`ON DELETE CASCADE`: `peer_id` to `federation_peers(id)`, and
`actor_uri` to `federation_remote_actors(actor_uri)`. These prove only
that the peer and actor exist. The lifetime identifier, not the foreign
keys, ties a row to one pairing.

**Every timestamp is metadata.** It records when this instance received
something, not when the peer created, rotated or will expire a key, and
it does not order anything. No column holds a remote time, and the
ledger never stores or derives an expiry for a remote key. If a later
decision adds a freshness limit, that limit bounds how stale this
instance's knowledge may be (for example, "rely on a listing only if it
was received within F"). It does not state when the key stops being
valid at the sender.

### The lifetime identifier (required before any writer)

A **lifetime** of an actor row is a maximal period in which its
`peer_id` and its signing pin (`signing_public_key`, including the
unpinned state) do not change. No observation may be written until the
actor row carries a stable identifier for its current lifetime.
Milestone 2 introduces it on its own, with no writer or reader
(migration 00111):

- **The column.** `federation_remote_actors.key_lifetime`, a positive
  `bigint`, not null, with **no column default**. Existing rows are
  backfilled with one value each. A dedicated `bigint` sequence
  that does not cycle, owned by the column, supplies every value.
- **Assignment on insert.** A `BEFORE INSERT` row trigger sets
  `NEW.key_lifetime` to the next sequence value, overwriting any value
  the statement supplied. Today's statements omit the column and are
  unchanged.
- **Assignment on change.** A `BEFORE UPDATE` row trigger, `WHEN` the
  peer, the pin or the lifetime differs, gives a new value when
  `peer_id` or `signing_public_key` changed (including to or from
  NULL) and otherwise keeps the old value, so an update that tries to
  set `key_lifetime` changes nothing.
  - Both trigger functions are `SECURITY INVOKER`, read and write no
    other table, and cannot fail on ledger state. The sequence call is
    their only work.
  - Triggers are used rather than edits to the two statements because
    they also cover an operator who clears the signing columns by
    hand, and statements from an older binary during a rolling deploy.
- **Sequence accounting.** PostgreSQL computes the proposed row of an
  `INSERT ... ON CONFLICT`, including its `BEFORE INSERT` trigger,
  before it finds the conflict. Every attempted upsert of a remote
  actor therefore consumes one value even when the stored lifetime
  stays, and an aborted change leaves a gap. Gaps carry no meaning. The
  runtime role must be able to use the sequence; in the documented
  setup it is the role that ran the migration and owns it.
- **Never reused within a schema epoch.** An epoch is a period in which
  the sequence is not dropped, moved backwards or restored to an
  earlier state. Within one, committed rows never repeat a value, so a
  row that moves from peer A to B and back to A, or is unpinned and
  re-pinned with the same bytes, has a different lifetime each time.
  A down and up of 00111, a restore to an earlier state, or moving the
  sequence starts a new epoch. Disabling these triggers, moving the
  sequence and loading data with triggers disabled are unsupported and
  not enforced.
- **Data-preserving rollback.** Down drops only the column (with its
  sequence), its check and the triggers. It refuses while either ledger
  table holds a row, and locks the actor table before both ledger
  tables, so no ledger row can be added between that check and the
  drop. It never clears or rewrites a ledger table. A later writer
  milestone owns its own rows and must roll back first.

**When writers capture it.** The resolver reads `key_lifetime` in the
same statement that reads or sets the pin:

- `GetRemoteActorSigningKey` for an existing pin;
- the `RETURNING` of `PinRemoteActorSigningKey` for a new pin;
- the re-read after losing a concurrent pin.

The pair (effective pin, lifetime) is what stage 10b verified under,
and every observation carries that pair from capture to application.
Milestone 3a stores it on the inbox row with the envelope (see "Later
milestones").

**When writers check it.** Every application:

1. takes the actor row lock (`SELECT ... FOR UPDATE`) in its own
   transaction, and reads `key_lifetime`, `signing_public_key` and
   `peer_id` in that same locked read;
2. requires the locked row's `key_lifetime` to equal the captured one,
   its `signing_public_key` to equal the captured verified pin (the
   32-byte Ed25519 key stage 10b verified under), and its `peer_id` to
   equal the peer that delivered the envelope;
3. otherwise drops the observation, logging it with a fixed reason, and
   runs no ledger statement at all.

Within one schema epoch the lifetime alone decides, because a change of
peer or pin always gives a new lifetime. The pin and peer comparisons
add detection only after an unsupported sequence reset, and only when
they differ: a reused lifetime with the same pin and peer stays
undetectable and unsupported. A pending observation captured in an
earlier lifetime is therefore discarded even if the row has since
returned to the same peer id and pin bytes.

**How existing observations are invalidated.** Every reader joins on
the actor row and requires `key_lifetime` equality. Rows of any earlier
lifetime are invisible the moment the lifetime changes, without
touching them. They are never updated, reattributed or moved. Physical
removal happens in two places, neither of them a trigger:

- **Atomic cleanup by every writer.** A writer that holds an actor's
  lock deletes that actor's rows from earlier lifetimes in the same
  transaction, before it inserts anything. So at every commit an actor
  has rows of at most one lifetime.
- **A bounded background sweep** deletes the rows of actors that no
  writer has touched since their lifetime changed.

The cap, the sweep's batch size and its cadence are set under "Row cap,
pruning and cleanup (O3, milestone 3b)". Deleting a peer or an actor
row still cascades through the foreign keys.

**Lifecycle evidence.** Milestone 2 ships the lifetime's own proof:
A to B to A, a clear and a re-pin with the same bytes, deletion and
recreation, explicit values ignored, per-upsert allocation, and a
refused down with a ledger row present. Before writers ship
(milestone 3 tests):

- A to B to A peer changes, unpin and re-pin with the same bytes, and
  peer delete and re-pair of the same origin each give a new lifetime.
- An observation captured before each change is dropped at
  application.
- Rows of earlier lifetimes are invisible to readers and later removed
  by the sweep.
- A concurrent pin race yields one lifetime, and the losing caller
  captures the winner's lifetime.
- The display upsert and pin statements return the same results as
  before, and the trigger never fires on an update that leaves both
  values unchanged.

### Authenticated sources and their boundaries

Two sources may write observations, at two different boundaries.

1. **Actor document list, at stage 10b.** `aa:encryptionPublicKeys`
   from a document that the existing `SigningKeyResolver` fetched, in
   the current request, to resolve the pin.
   1. **Parse beside signing, never inside it.** The signing members
      are decoded exactly as today. The list is decoded in a separate,
      optional pass with one exported parser shared with the envelope
      member.
      - A missing, unsupported or malformed list produces no pending
        observation, and never changes the signing result, its errors,
        its retry behavior or the pin.
      - A document without the member (a `dev` peer from before
        slice 2) is the ordinary case.
      - A valid list is non-empty, holds at most 32 entries, has no
        duplicate versions, and has the highest version first.
   2. **Match against the effective pin (O6a, accepted 2026-12-04).**
      After pin resolution, the list stays pending only if the
      document's `publicKey` equals the key the resolver returns. That
      key may be a concurrent winner that `pin` re-read rather than this
      fetch's key; on any mismatch the list is dropped. A winner with
      equal bytes keeps the list, under the winner's lifetime as read
      with it. A mismatch changes nothing else: the resolver returns the
      same pin and errors as today, the envelope gets the same answer
      and retry behavior, and nothing re-pins, refetches or rotates a
      signing key. The pending list captures the effective pin, its
      lifetime, the receipt time and an ordering token (below).
      Only the caller that fetched holds a pending list. Other callers
      waiting on the same singleflight get the key alone.
   3. **Apply after stage 10b verifies.** The pending list lives only in
      the memory of the inbox request that fetched it. It is applied
      right after `verifyActorSignature` returns success for this
      envelope under that same pin, and the application checks the
      same pin, lifetime and peer (see "When writers check it") behind
      the shared history switch (see "Row cap, pruning and cleanup").
      Any other caller of the resolver, such as CAS, uses the key for
      signing only: a list fetched for it is discarded and can never
      authorize a list write. Until that application commits, the list
      is only pending. It is discarded, and nothing is stored, if stage 10b
      does not succeed (a failed signature, or the retryable 503 when the
      key cannot be resolved) or if the request is aborted for any
      reason before the application commits (for example, a process
      stop or a failed application transaction).
   4. **Nothing after the commit undoes it.** Once the application has
      committed, the profile observation stays, whatever happens to the
      envelope afterwards. That includes a stage 10a rejection, a
      storage failure answered with a 503, and a later decryption or
      dispatch failure. The profile is evidence about the actor, not
      about the activity:
      - this instance fetched it itself from the peer's own origin over
        the authenticated path;
      - it matched the pinned key;
      - stage 10b showed that the holder of that key signed traffic in
        the same request.

      None of that is changed by whether the activity is valid,
      storable or decryptable. Holding the list for those later steps
      would mean persisting it with the queued envelope for a
      decryption that may never run (plaintext, unsupported or rejected
      activities), with no gain in authenticity.
   5. **Isolated.** The application's success or failure is logged and
      never changes how the envelope is answered, validated, stored or
      dispatched.
2. **Inline advertisement, at dispatch.** `aa:encryptionPublicKey` read
   from envelope data, in the same transaction as the current-key write
   that `Upserter.Upsert` already performs today.
   - It is recorded only from an envelope whose stage 10b signature
     verified. For an encrypted envelope, the advertisement is
     available, and recorded, only after successful decryption.
   - Because dispatch runs after storage, milestone 3 carries the
     (verifying pin, lifetime) pair captured at stage 10b to the
     dispatch point, beside the stored envelope. If the locked actor
     row's binding differs (see "When writers check it"), the
     observation is dropped and the current-key write proceeds exactly
     as today.
   - An inbox row with no stored pair (NULL: stored before 00112, by an
     older binary, or recorded as unsupported) contributes no
     observation. It is dispatched exactly as today, and nothing is
     backfilled for it.
   - An activity rejected before that point contributes no inline
     observation.

No other path writes observations, and the ledger has no admin write
path. Nothing is recorded from a document that failed binding,
validation, the pin match or the stage 10b check. No inline data is
recorded from an envelope that failed its signature or, when encrypted,
its decryption. Signing and envelope handling never depend on the list.
A peer that sends a valid signing document with an absent or broken
list is pinned and verified exactly as today.

### Ordering list observations

Receipt times can repeat or move backwards, even on one shared clock, so
they do not order lists. Order comes from a **list token**:

- **Allocation.** The token is the `nextval` of a dedicated,
  non-cycling sequence created with `CACHE 1`, allocated once per
  successfully received and parsed list. That is after the full
  response body has been read and validated, and before the pending
  list waits for stage 10b and its deferred application.
- **The guarantee.** With `CACHE 1`, every session takes values from
  the same counter, so tokens are unique and strictly increasing in
  the order the database allocated them. For one actor and lifetime, a
  list whose token was allocated later is never overwritten by one
  allocated earlier, whatever order the applications commit in. Two
  lists can never tie.
- **What it does not guarantee.** A token is requested only after its
  response has been fully read and parsed, but parsing, scheduling and
  database round trips can make overlapping fetches allocate their
  tokens in a different order from the one in which their requests were
  sent, their responses finished arriving, or their parsing finished.
  The only order is database allocation order. For one actor and
  lifetime, the list with the later-allocated token wins over every
  earlier-allocated token that was successfully applied, whatever order
  the applications commit in. Both lists were authenticated snapshots
  of the same actor's document, so this is acceptable.
- **Harmless gaps.** A token whose pending list is dropped before its
  application commits leaves a gap. Examples: a pin mismatch, a stage
  10b failure including its retryable 503, an abort before
  application, or a rolled-back application. Gaps never reorder
  anything. A token whose application committed is not a gap, even if
  the envelope fails later.

Receipt times stay as metadata on the rows and on the list state.

### List transitions

A list carries its token K and receipt time T. It is applied under the
actor row lock, after the lifetime check, in this order:

1. **Stale.** If the list state for this actor and lifetime has
   `last_list_token` at or above K, nothing changes. A late-committing
   application of an earlier list never overwrites a newer one.
2. **Conflicting.** If any entry's version is recorded for this actor
   and lifetime with different bytes, nothing changes, and the
   conflict is audited with a fixed reason and no key bytes.
3. **Listed.** For each entry:
   - **A new row** is inserted with `first_source = actor_document`,
     `first_observed_at = T`, `last_observed_at = T`,
     `last_listed_at = T` and `delisted_at = null`.
   - **An existing row** (same bytes) gets `last_listed_at = T`,
     `last_observed_at` set to the later of its current value and T, and
     `delisted_at = null`. A version listed again after an omission is
     therefore listed again.
4. **Omitted.** A recorded row of this actor and lifetime that is not in
   the list and has `last_listed_at` set gets `delisted_at = T`, unless
   it is already set. A row that was never listed (inline only) is
   unchanged.
5. **Recorded.** The list state row is inserted or updated to
   `last_list_token = K` and `last_list_received_at = T`.

The following are never treated as an empty list:

- an absent, unsupported or malformed member;
- a failed or timed-out fetch;
- a pin mismatch;
- a stage 10b failure, including its retryable 503;
- any abort before the application commits, which drops the pending
  list;
- a lifetime mismatch;
- a stale or conflicting list;
- a failed application.

Each of these leaves every row and the list state exactly as they were.
Conversely, an error after an application has committed, such as a
503 from envelope storage, does not roll back that list's rows or list
state.
Because the receipt times are metadata, a re-list may record a
`last_listed_at` earlier than a previous one if the clock moved back.
Order is still decided only by the token.

Omission is recorded only as omission. The list is capped at 32 and
carries no times, so `delisted_at` does not establish that the sender
expired the key. Presence in a list does not establish how long the key
stays valid. Neither column makes a version eligible or ineligible for
decryption; that is decision O1.

### Write rules for observations (idempotent)

- An inline observation of a new `(actor, lifetime, version)` inserts a
  row with `first_source = inline`, `first_observed_at` and
  `last_observed_at` set to its receipt time, and `last_listed_at` and
  `delisted_at` null. A repeat with the same bytes moves only
  `last_observed_at`, to the later of the two times. Inline
  observations never change the list fields or the list state.
- Replaying an advertisement or a document changes no key material.
- The same version with different bytes never overwrites. The first
  bytes are kept, and the conflict is audited with a fixed reason and
  no key bytes, matching `ErrEncryptionKeyVersionConflict`.
- A version lower than the current one is still recorded, unless the
  row cap would prune it at once (see "Row cap, pruning and cleanup").
  Today the current-key write drops it; the ledger keeps it, because a
  late delivery is evidence that the actor used that version. It never
  moves the current key backwards.
- Recording an observation never changes `encryption_public_key` or its
  version. Whether a document observation may advance the current key
  is decision O4.

### Lifecycle and cleanup

- **Peer deleted.** Its actor rows cascade, and so do their ledger and
  list-state rows.
- **Actor row deleted.** Its rows go with it through the `actor_uri`
  cascade. A recreated row starts a new lifetime.
- **Actor moved to another peer, or its pin changed or cleared** (from
  milestone 2). The lifetime changes, so earlier rows become invisible
  at once. They are removed later by the next writer holding that
  actor's lock (atomic cleanup) or by the bounded sweep, and are never
  moved.
- **Growth for one actor.** At most 64 rows per actor, counted across
  every retained lifetime. Atomic cleanup keeps rows of at most one
  lifetime at any commit, so the cap on the current lifetime is also
  the bound for the actor. The protected rows are never pruned.
- **No expiry.** No row is deleted or marked expired because of an
  inferred remote retention window, and none is pruned by local
  observation age. Retention is by count only.

The sources also bound what one peer can make this instance store. One
inline observation is added per verified and dispatched envelope, and
one list of at most 32 entries per verified first contact. The per-actor
binding limits which actors a peer can name, and the row cap of 64
completes the bound before any writer ships.

### Row cap, pruning and cleanup (O3, milestone 3b)

This section is the answer to O3 for milestone 3b, accepted on
2026-12-03 (see the status note at the top).

**One history switch.** A single `system_config` key,
`federation.remote_actors.key_history_enabled`, a JSON boolean, turns
both the inline writer and the stale-lifetime sweep on or off.

- **Only the JSON value `true` enables history.** An absent row, or any
  other value (`false`, `null`, a string, a number, malformed JSON),
  disables it. Disabled means no ledger statement runs.
- **A failed read is not the same as off.** If the database cannot
  answer the lookup, the writer handles it like any other recoverable
  history error (see the failure rules below), and the sweep skips that
  tick without deleting anything.
- It is off at release. An operator turns it on only after staging
  validation: ledger row counts per actor, stale rows removed per pass,
  the ledger's total size, and a query plan for the sweep statement at
  a representative size showing index probes rather than a full scan
  of the ledger.
- **The writer looks it up only for an envelope with a stored pair,**
  inside its transaction. An envelope without a stored pair never looks
  it up and is always processed exactly as today.
- **The sweep reads it before each tick** (defined below).
- Turning it off takes effect at the next writer transaction or sweep
  tick, with no restart.
- While it is off, every envelope is processed exactly as it is today,
  and every existing read of the current key behaves as it does
  today.
- **The same switch governs document observations** (milestone 4,
  O6a, 2026-12-04). A pending list is applied only when the switch
  reads `true` inside the application's transaction; otherwise, or if
  the lookup fails, the list is discarded and no ledger statement runs.
  No separate switch is added, and the default stays off.

**The cap and what counts.** At most 64 observations per actor,
counted across every retained lifetime. Rows are counted, never aged:
no row is pruned because of a receipt time.

**Protected rows.** Two kinds of retained row are never pruned:

- the current-lifetime row whose version equals the **effective
  current version after this transaction's own current-key decision**.
  That is the new
  version when the current-key write advances, and the stored version
  when it refreshes, drops a late version or refuses a conflict;
- from milestone 4, the rows of the latest applied list:
  `last_listed_at` set and `delisted_at` null. Until a list writer
  exists, this set is empty.

Protection is by version, and covers retained rows of the current
lifetime only:

- A retained current-lifetime row with the effective current version is
  protected even when the current key itself was originally learned
  elsewhere: in another lifetime, or from an envelope with no stored
  pair.
- If no current-lifetime row has that version, nothing is protected for
  it. No row is synthesized, no write is blocked, and no evidence is
  manufactured.

At most 33 rows are protected (one current version and up to 32 listed
versions, which may overlap), so at the cap at least 32 candidates
remain.

**Prune order (deterministic, no timestamps).** When an insert would
exceed the cap, the candidates are the retained rows of the lifetime
plus the incoming one, minus the protected rows. They are ranked:

1. delisted rows;
2. inline-only rows that were never listed;
3. every other unprotected row;

and within each group, lowest version first. If the **incoming**
candidate ranks first, it is skipped and not recorded, so an evicted
low version cannot flip back in on every delivery. Otherwise the
first-ranked row is deleted and the incoming row inserted.

**Evidence lives only on retained rows.** There are no tombstones and no
deduplication history. A version that was pruned and later observed
again is a new observation: new first-seen times, no listing history,
and no comparison with the bytes it had before it was pruned.

**Order of work in the writer's transaction.** The inline writer runs
inside the transaction of the existing current-key write:

1. lock and read the actor row (the binding columns with the key);
2. make the current-key decision exactly as today, without writing it
   yet;
3. only for an envelope with a stored pair, open a savepoint. Inside it:
   1. look up the switch;
   2. only when it is `true` and the binding matches, delete the
      actor's earlier-lifetime rows, then record or update the
      observation and apply the cap and prune order;
   3. release the savepoint;
4. write the current key if step 2 decided to, and commit.

The failure rules fall into three groups.

**Before any commit attempt.**

- **A failed switch lookup or a recoverable ledger statement error,**
  for example:
  - a constraint violation;
  - a lock or statement timeout;
  - being chosen as a deadlock victim.

  Either is rolled back to the savepoint. Only after that rollback is
  confirmed does the writer log a fixed reason and continue through the
  normal current-key path, exactly as today.
- **Cancellation, a lost connection, or a savepoint rollback that fails
  or cannot be confirmed** ends the transaction. The writer returns the
  error, writes no current key and attempts no commit. It also does not
  invalidate the cache and audits nothing. Nothing from this
  transaction is persisted.
- **Genuine current-key errors** (from the locked read or the
  current-key statement) are handled exactly as today.

**At the commit.**

- **Confirmed commit:** return values are as today. The cache is
  invalidated only when the current-key statement ran, exactly as
  today, and a ledger conflict (same version, different bytes) is
  audited with a fixed reason and no key bytes.
- **Confirmed rollback** (the server answers the commit with a
  rollback): nothing from the transaction is persisted, and the error
  is returned. There is no invalidation and no audit.
- **Unconfirmed outcome** (the transport fails during the commit, so the
  transaction may or may not have committed):
  - The writer returns the commit error and suppresses the
    success-dependent cache invalidation and ledger conflict audit.
  - It cannot assert that the stored current key or the ledger stayed
    unchanged.
  - This is the same as today's handling of any current-key write whose
    commit outcome is unknown.

**In every case.**

- The upserter logs a key-path error and returns, so the dispatch
  outcome is unchanged, as today.
- The lower-version and conflict branches commit only when a ledger
  statement ran; otherwise they end before commit, as today.
- The return values of the current-key write keep today's meaning in
  every branch.

**Stale-lifetime sweep.**

- **A tick** is one bounded invocation: one at boot, then one every
  hour. A tick runs at most 20 chunks, each of at most 250 actors in
  one statement, so at most 5,000 actors per tick.
- **A pass** is one complete walk across the actor keyspace in
  `actor_uri` order. A pass can span many ticks.
- **The switch is read before each tick.** Unless it is `true`, the tick
  does nothing. If it cannot be read, that tick is skipped and nothing
  is deleted.
- **Each chunk is its own transaction.**
  - It takes a transaction-scoped try advisory lock, so only one chunk
    runs at a time across every process. The lock is released by
    commit, rollback or disconnect.
  - A busy lock stops the tick. The next tick resumes from the last
    confirmed cursor.
  - It sets a bounded statement timeout for that transaction only.
- **One statement per chunk.** It deletes the observations of the
  chunk's actors whose `key_lifetime` differs from the actor row's
  lifetime as that statement sees it. A single statement reads from one
  snapshot, so a row stale in that view stays stale, and a row written
  later is invisible to the delete.
- **Progress** is a deterministic keyset cursor over `actor_uri`, kept in
  memory.
  - It advances only after a confirmed commit.
  - A timeout, error, busy lock or unknown commit outcome leaves it in
    place, and a later tick retries the same chunk. Deletes are
    idempotent.
  - When a chunk reaches the end of the keyspace, the pass is complete
    and the cursor wraps to the start for the next pass.
  - A process restart begins a new pass with its boot tick.
- In milestone 3b it covers observations only. Milestone 4 adds the list
  state to the same statement.

**Validated in the sweep slice.** The following are implementation
details, not policy. The sweep slice must validate them with tests and
plans before the switch is turned on anywhere:

- the row lock mode the chunk takes on actor rows, including whether it
  skips actors a writer is holding;
- the lock order (actor table first, then the ledger, matching the
  writer and the 00111 down);
- how a pass detects the end of the keyspace and wraps around after
  skipped rows;
- the timeout value and the per-tick budget under contention.

**Rollback (data-preserving).** Three separate controls:

- **Stop:** either of these stops both the writer and the sweep:
  - turn the switch off;
  - roll back to a binary that predates both the writer and the sweep.

  A binary that has the sweep but not the writer, with the switch on,
  still runs the sweep and is not a full stop.
- **Data:** keep every ledger row. Nothing reads the ledger before a use
  decision, and rows of earlier lifetimes stay invisible.
- **Migration:** milestone 3b adds none. The 00111 down still refuses
  while any ledger row exists, and the 00110 table drop is reachable
  only after that guard passes.

Removing ledger rows is not part of rollback. It would need its own
approved procedure.

### First milestone: inert schema, starting empty

Milestone 1 adds only the two empty tables, with their primary keys,
checks and the two `ON DELETE CASCADE` foreign keys each:

- a goose migration (the next free number in
  `app/internal/db/migrations/`, currently 00110) with a down migration
  that drops both tables;
- a matching `app/schema.sql` update;
- **no trigger, no sequence, and no change to
  `federation_remote_actors`.** The lifetime column, its sequence and
  triggers belong to milestone 2, the stale-lifetime sweep to
  milestone 3, and the list-token sequence to milestone 4.
- **no backfill.**
  - The current mirror has no verifiable provenance. Its row's
    `peer_id` may have changed since the key was written, and its
    update time is a last write or refresh, not a first observation.
  - Copying it would assert a pairing and a first observation that
    cannot be shown.
- no sqlc queries, Go readers or writers, API, OpenAPI, frontend, spec
  wire change or capability.

The only way milestone 1 touches existing statements is through its
foreign keys. PostgreSQL runs a foreign key's referential action only
when a referenced row is deleted or its referenced key (`federation_peers.id`,
`federation_remote_actors.actor_uri`) changes, and skips it on updates
that leave that key unchanged. Today's display upsert, pin and key
writes never change `actor_uri`, so they do no extra work. A peer or
actor deletion additionally checks two empty tables.

After milestone 1, inbound decryption, outbound sealing, the delivery
forecast, the display upsert, the signing pin and every audit event
behave exactly as before. An installation that never runs a later
milestone keeps exactly the single key per actor it has today.

### Later milestones

- **Milestone 2, the lifetime identifier alone.** The column, sequence
  and two triggers (00111), with the lifecycle evidence above. No
  writer, reader, capture or list token. It is testable on its own and
  changes no observable behavior.
- **Milestone 3a, capture only.** The resolver returns the pinned key
  with the lifetime of the same row read (the three reads above), and
  the ordinary single and batch inbox insert stores the pair stage 10b
  verified under on the inbox row: `verified_key_lifetime` and
  `verified_signing_key` (00112). No writer, reader, sweep, cache or
  new lookup; nothing reads the pair yet.
  - Both columns are nullable with no default and no backfill. NULL
    means no observation: rows stored before 00112, rows written by an
    older binary, and rows recorded as unsupported. A replay never
    replaces a stored pair.
  - One named check accepts only both NULL, or a lifetime of at least
    1 with a 32-octet key; it is written so a half-populated row fails.
    00112 adds it `NOT VALID` with the columns, which needs a brief
    `ACCESS EXCLUSIVE` lock but no rewrite or scan. 00113 validates it
    in its own migration under `SHARE UPDATE EXCLUSIVE`, which does not
    block inbox writes. Each step waits at most five seconds for its
    lock (`SET LOCAL lock_timeout`) and otherwise rolls back with
    nothing applied, to be run again.
  - Rollback: the binary first, then 00113's down (the check back to
    `NOT VALID` with the identical predicate), then 00112's down, which
    drops only the pair and the check. Every inbox row is kept; the
    captured pairs are lost.
- **Milestone 3b, inline observations.** The stale-lifetime sweep, then
  the monotonic writer recording each inline advertisement from a
  verified, and when encrypted decrypted, envelope, under the write
  rules, checked against the pair 3a stored (the lifetime and the
  32-byte verified pin, with the delivering peer). This includes the
  late lower versions that are dropped today, within the cap. Both stay
  behind the default-off history switch, with the cap, pruning, cleanup
  and rollback set under "Row cap, pruning and cleanup". Selection is
  unchanged.
- **Milestone 4, document observations.** The list-token sequence, the
  optional list pass, the effective-pin match (O6a, accepted
  2026-12-04), the token, and the application after stage 10b
  described above, at first contact only. No new fetch trigger is
  added; refresh is decision O2. Selection is unchanged.

Each milestone ships with ordinary single-instance tests on synthetic
fixtures. Use, refresh and key-id checks come only after the
decisions below.

### Compatibility

- **v0.11.1 peers** serve no actor document, and their envelopes are
  refused before dispatch until they upgrade. They add no observations,
  and nothing about them changes.
- **`dev` peers from before the publication slice** serve the document
  without the member. They are pinned and verified as today and
  contribute inline observations only.
- **The wire is unchanged.** No new capability token, no re-pair and
  no spec wire change. The spec D8 text changes only when a milestone
  changes observable behavior.

### Not decided here

These are open, except O3, which was accepted on 2026-12-03, O6a, the
first-contact part of O6, accepted on 2026-12-04, and O5a and O5b, the
two parts of O5, accepted later on 2026-12-04. All four stay listed so
the numbering holds. O1 stays open; for v0.12.0 it carries a dated
release decision that defers historical use (recorded under O1). Each
open item blocks the step named in the table below, and none of them is
settled by this record:

- **O1, acceptance of a non-current sender version.**
  - Whether a ledger row may ever open an envelope.
  - Which sources qualify. An inline observation proves the actor used
    the version; it says nothing about the sender's retention.
  - The value of the freshness limit for listings, and what
    `delisted_at` means for acceptance.
  - **v0.12.0 engineering decision (2026-12-05): current version only,
    historical use deferred.**
    - Sender decryption uses only the cached current key of the
      envelope's `actor`, at exactly the declared `sender_key_version`,
      after the O5b and O5a checks and, for newly received rows, stage
      10b admission. Any other declared version, older or not yet
      learned, is rejected at dispatch as `decrypt_failed` with the
      fixed internal reason `sender_key_version_unavailable`.
    - The receipt and replay answers do not change. A row stored around
      a sender rotation can be rejected at dispatch when the cached key
      has changed in between.
    - No ledger row opens an envelope or becomes the key outbound
      sealing reads, and the history switch stays off by default.
    - Recipient grace is a separate rule and is unchanged: the receiver
      opens with its own key at exactly `recipient_key_version`, current
      or retained within that key's window (ADR 0049 Decision 4). It
      says nothing about which sender versions are eligible.
    - This is a release decision, not an answer to the questions above,
      which stay open. #1581 stays open for historical sender selection,
      rotation evidence and operator guidance.
    - Reconsidering O1 needs at least durable, verified evidence that is
      uninterrupted over the actor's lifetime, bounded expiry with
      omission and conflict handling, and evidence about rotation
      availability. This record chooses no schema, window, mechanism or
      rollout for that.
- **O2, refresh.**
  - The trigger: an unknown sender version, a schedule, an outbound
    delivery reading a stale recipient key, or some combination.
  - The minimum interval per actor and lifetime.
  - Whether a transient fetch failure is a retryable dispatch failure
    rather than a terminal rejection.
  - Which verified boundary a refresh fetch, made after the pin exists,
    is applied at.
- **O3, row cap and pruning.** Accepted on 2026-12-03 for milestone 3b
  under "Row cap, pruning and cleanup": a cap of 64 across retained
  lifetimes with atomic cleanup, count-only retention, the protected
  rows, the deterministic prune order with an immediate skip, the boot
  and hourly sweep, and the history switch, off by default. The sweep's
  actor lock mode and timeout tuning are validated in the sweep slice.
- **O4, current key from a document.** Whether a document observation
  of a higher version may advance the current key that outbound
  sealing and the forecast read. Inline observations already advance
  it through the monotonic rule. *Decided in part on 2026-12-23 for
  v0.12.0 (status note above): the first-contact document's current key
  becomes the current key of an actor that has none (bootstrap only).
  The advance of an existing key stays open.*
- **O5, key-id checks.** When to enforce
  `sender_key_id == <actor>#encryption-key` and
  `recipient_key_id == <recipient>#encryption-key`, and with which
  internal reasons. It has two parts:
  - **O5a, sender key id.** Accepted on 2026-12-04 as an engineering
    decision, and implemented on `dev` by PR #1702 (merge `b1a3f221`);
    not yet in a release:
    - At dispatch, in the decryption step and before any sender key
      lookup, the receiver compares the envelope's
      `encryption.sender_key_id` with the canonical sender encryption
      key id of the envelope's `actor`: that actor URI followed by
      `#encryption-key`. On the current inbox path, stage 10b verifies
      that actor before the envelope is stored: an actor of the
      delivering peer whose `#main-key` signature covers the whole
      envelope, `encryption` block included.
    - The comparison is exact. There is no normalization of case,
      trailing slash, port or percent-encoding, and no fallback to
      another id, actor or key.
    - Stage 10b stays the trust boundary for newly accepted envelopes.
      This is a consistency check between two values of the stored
      envelope. It authenticates nothing and grants no authority to an
      envelope stage 10b did not verify.
    - This record does not claim that every stored or dispatched row
      passed stage 10b. Rows stored before stage 10b existed (#1526,
      2026-11-17) did not pass it, and rows stored before the verified
      pair was recorded (milestone 3a, 00112) have no
      `verified_key_lifetime` or `verified_signing_key` even when they
      did. The implementation applies the check to every encrypted row
      that reaches the decryption step, whether or not it has a recorded
      verified pair.
    - A mismatch or a missing (empty) id takes the existing
      `decrypt_failed` outcome: the row is marked rejected with that
      reason, and the `federation.inbox.decrypt_failed` audit records
      the fixed internal reason `sender_key_id_mismatch`. No sender
      key is looked up and nothing is decrypted.
    - The audit metadata and the recorded rejection diagnostics (the
      row's `last_error` and the dispatcher's warning log line) use
      fixed text and exclude raw key identifiers, key material and
      plaintext. The rejected row keeps its original `envelope_json`,
      as every rejected inbox row does, so the submitted key ids stay
      in the stored envelope. Retention and storage behavior are
      unchanged.
    - Unchanged: the version lookup (`sender_key_version` must equal
      the cached sender key's version; `recipient_key_version` is
      opened exactly), every other reason, and the inbox HTTP answer,
      because the check runs at dispatch, after the envelope was
      accepted and stored.
    - The deployed reference sender already emits this canonical
      form: since v0.1.0 the outbox builds `sender_key_id` as the
      envelope `actor` followed by `#encryption-key`, the same actor
      its envelope signature uses. Reference traffic passes unchanged.
    - Compatibility, as enforced on `dev`: a sender that omits the id, uses
      another fragment, names another actor, or writes the actor URI
      differently from its `actor` member (case, trailing slash, port,
      percent-encoding) has its encrypted envelopes refused as
      `decrypt_failed`. Plaintext envelopes are not affected. Such a
      sender must emit exactly the canonical form, which the §6.6
      example already shows. The spec's implementation status (D8)
      records the check as implemented on `dev` and not yet released.
  - **O5b, recipient key id and recipient selection.** Accepted on
    2026-12-04 as an engineering decision, and implemented on `dev` by
    PR #1704 (merge `7770288d`); not yet in a release. Before it, the
    receiver chose the local recipient from the first nonempty `to`
    entry, else the first nonempty `cc` entry, by the text after the
    last `/users/`, and did not check `recipient_key_id`. The latest
    release, v0.11.1, still selects the recipient from the first
    nonempty `to` entry, otherwise the first nonempty `cc` entry, and
    does not check `recipient_key_id`. The decision, as implemented on
    `dev`:
    - At encrypted dispatch, `encryption.recipient_key_id` identifies
      one candidate local key. It is accepted only when it equals, as a
      literal string, the canonical key id of an existing local account:
      this instance's current configured base URL with its trailing
      slashes trimmed (the convention actor-document generation uses),
      then `/users/`, then the account's exact stored username, then
      `#encryption-key`.
    - The trimming applies to the configured base only. The incoming id
      is not normalized (no change of case, trailing slash, port,
      percent-encoding or path) and there is no fallback to `to` or
      `cc`. A port is accepted exactly when it is part of the configured
      base, written the same way.
    - The username part must also pass the segment check the actor
      document applies, so it holds no slash, query, fragment or
      percent-escape.
    - A well-formed id is resolved to an account by an exact username
      lookup. Only that account's key is used, under the existing exact
      recipient-version rule: `recipient_key_version` is opened exactly,
      as the current key or a retained key within its window.
    - Opening: three separate existing steps stay as they are. O5a is
      only a literal consistency check: `sender_key_id` must equal the
      stored envelope's `actor` followed by `#encryption-key`, and it
      authenticates nothing. The sender key is then looked up, as
      today, by that stored `actor`. The actor's signature is verified
      by stage 10b when an envelope is freshly admitted, not at
      dispatch. A successful open with the selected recipient key and
      that sender key shows only that the sealed payload was sealed
      between those two keys. Key selection and opening convey no
      domain authorization.
    - Domain effect: after a successful open, every existing grant,
      identity and actor check stays in force and decides the outcome,
      exactly as for a plaintext envelope. The grantee of an `aa:Share`
      is its `target_user` member, under the grant record's checks.
      An `aa:Unshare` is applied by the existing peer-scoped rule for
      `aa:revokes`: a live grant it names is ended even when its tuple
      differs, with the mismatch recorded; a grant not yet known gets a
      tombstone; an already ended grant is left with no effect. Which
      key opened the envelope plays no part in any of these.
    - Order at dispatch: preflight (the dispatcher's own wiring,
      including an available configured base URL), then O5b, then O5a,
      then the existing sender key lookup, version checks and
      decryption.
    - Older queued rows: the current dispatch trust boundary stays. The
      rule applies to every encrypted row that reaches the decryption
      step. A present or missing verified-key field is not read as
      evidence that a row's signature was or was not verified.
    - Diagnostics: the stored public rejection stays `decrypt_failed`.
      The internal reason is `recipient_key_id_mismatch` for a missing,
      empty or noncanonical id, and `recipient_unresolvable` when no
      local account matches or the local base URL is unavailable. A
      well-formed id naming no account needs only the exact identity
      lookup. For either refusal there is no encryption-key lookup, no
      attempted recipient version (recorded as 0) and no decryption. New
      diagnostic text is fixed (`recipient key id mismatch`,
      `local recipient not resolved` or `local base URL unavailable`)
      and carries no submitted identifier, key material or plaintext,
      and the stored `envelope_json` is kept.
      First receipt and duplicate deliveries are answered by the
      existing logic, because the check runs at dispatch.
    - Compatibility boundary, as enforced on `dev` (not in v0.11.1):
      the reference sender seals only Like, Undo of a Like, comment
      Create, Update and Delete, and `aa:Share` and `aa:Unshare` to a
      named user, and names the recipient with the canonical id (its
      outbox target user followed by `#encryption-key`). The rule also
      applies to the sealed shapes the receiver already supports or
      conditionally tolerates beyond those: the `aa:RevokeShare` alias
      of `aa:Unshare`, and an archival asset Delete or Update, which are
      accepted only when the existing profiles, the member validation
      after decryption and the downstream handler accept them. An older
      queued message or an alternate sender whose id is noncanonical, or
      built from a former base URL, is refused at dispatch, and a
      revocation that cannot then be decrypted does not apply. This
      record makes no claim about every older peer, cross-version
      behavior or rollout readiness.
    - The implementation's acceptance gate required positive tests of
      encrypted shares and retractions beside the refusal cases. PR
      #1704 adds them: `aa:Share`, `aa:Unshare` and its alias under the
      unchanged grant rules, and a two-instance Undo of a Like with an
      empty `to`. The rest of #1581 stays open: historical sender key
      selection (O1), rotation evidence and operator guidance.
- **O6, signing-key rotation.** How a document whose signing key
  differs from the pin is handled. It has two parts:
  - **O6a, first contact.** Accepted on 2026-12-04 as an engineering
    decision. The existing resolver fetches a document only while
    nothing is pinned, so at first contact its signing key can differ
    from the effective pin only when `pin` lost to a concurrent winner
    with other bytes. Such
    a document contributes no observations: its list is discarded. The
    returned pin, the signing result and errors, the envelope's answer
    and its retry behavior stay as they are, and nothing re-pins,
    refetches or rotates a signing key. A winner with equal bytes keeps
    the list under the winner's lifetime. The rules are under
    "Authenticated sources and their boundaries".
  - **O6b, after the pin.** Open. How a signing key that changes after
    the pin is learned and handled, including any automatic or operator
    rotation beyond clearing the signing columns by hand. No document is
    fetched after the pin today, so this depends on refresh (O2).
    Until it is decided, the resolver does not automatically replace an
    existing pin. An operator can still clear the signing columns by
    hand, as described in "Context", and the next contact then pins
    again as a first contact, under a new lifetime. Post-pin rotation
    and refresh remain open.
- **O7, local key retention.** The 7-day wording of ADR 0049
  Decision 4 against the 30-day runtime default. Decided by the owner
  on 2026-12-14: 7 days, for rotations from then on, with a positive
  setting still overriding it and stored windows unchanged (status note
  of 2026-12-14). It is a policy for this instance's own keys only, and
  ADR 0049 stays as accepted.
- **O8, operator surface.** What an operator sees (ledger counts,
  conflicts, stale listings, dropped observations), and the interim
  wording that tells a rotating user peers may not read their later
  encrypted traffic.
- **O9, current mirror attribution.** Whether readers of the existing
  current mirror should also require that the key was written in the
  row's current lifetime. Today the mirror keeps its key when the row
  changes peer.

### Decision table

| Step | Proposed initially | Open owner choice | Evidence needed | Smallest next code slice |
|---|---|---|---|---|
| Ledger schema (milestone 1) | Yes: two empty tables, keys, checks, cascading foreign keys, down migration; no trigger, sequence, backfill or actor-table change | Table and column names | Migration up and down; both tables empty after up; trigger list and columns of `federation_remote_actors` unchanged; upsert, pin and key writes return the same results; peer and actor deletion cascade | One migration plus `schema.sql` |
| Lifetime identifier (milestone 2, alone, before any writer) | Yes | Trigger-only assignment as staged in 00111; `bigint` versus `uuid` | A to B to A, re-pin with the same bytes, delete and recreate, explicit values ignored, per-upsert allocation, rollback gap, refused down with a ledger row; statement shapes unchanged | Column, sequence, insert and update triggers, guarded down (00111) |
| Capture (milestone 3a, alone, before any writer) | Yes | None | Existing pin, new pin and concurrent winner return the row's lifetime; singleflight carries it; single and batch inserts store it; a duplicate keeps the first pair; unsupported and older-binary rows stay NULL; half-populated pairs refused; 00112 and 00113 up, down, lock wait and retry; signing and CAS results unchanged | Pin reads return `key_lifetime`; inbox insert stores the pair; 00112 (nullable pair, `NOT VALID` check) and 00113 (validation) |
| Inline observations (milestone 3b) | Yes, after the lifetime identifier, milestone 3a and O3 (accepted 2026-12-03) | None (O3 accepted) | Out-of-order, replay, conflict, concurrent writers, concurrent pin race, lifetime change between verification and dispatch; binding mismatch on lifetime, pin or peer writes nothing; NULL pair, switch off and an unreadable switch behave as today; cap of 64 with protected rows, prune order and skip; cleanup before insert; recoverable error and failed switch lookup recovered at the savepoint, failed savepoint rollback, cancellation, confirmed rollback and unconfirmed outcome at the commit; earlier-lifetime rows invisible and swept; sweep lock, timeout, tick budget, progress across ticks and wraparound; current key, return values and cache invalidation unchanged | In order: plumbing the stored pair to the writer with no behavior change; the sweep; the writer inside `SetEncryptionKey`'s transaction, plus sqlc queries and the conflict audit event |
| List token (milestone 4) | Yes | None beyond naming | Tokens unique and increasing in database allocation order across sessions; a later allocation wins over earlier applied tokens regardless of commit order; stale application dropped; gaps harmless | One `CACHE 1` sequence and the list-state writes |
| Document observations (milestone 4) | Yes, after O3 (accepted) and O6a (accepted 2026-12-04) | None for first contact (O6a accepted); a signing key that changes after the pin is O6b | Valid, absent, malformed and oversized lists; concurrent pin winner with another key drops the list, and one with equal bytes keeps it under the winner's lifetime; a list fetched for another caller such as CAS is discarded; switch off or unreadable applies nothing; stage 10b failure or an abort before application drops the list; after the commit, a later envelope rejection or a storage 503 keeps it; stale, conflicting, omitted and re-listed transitions; signing results unchanged | Optional list pass and pending observation in `remote`, applied after stage 10b |
| Historical sender decryption | No; for v0.12.0, current version only (decided 2026-12-05), historical use deferred | O1 (open; deferred for v0.12.0) | Durable, verified evidence uninterrupted over the actor's lifetime; bounded expiry with omission and conflict handling; rotation-availability evidence; rotation in flight across two instances; no plaintext fallback | None for v0.12.0 |
| Refresh | No | O2, O4 | Fetch counts under a burst; retry versus reject behavior; peer delete and re-pair | Singleflight refresh in `remote` with a minimum interval |
| Sender key-id check (O5a) | Yes, accepted 2026-12-04 | None (O5a accepted) | The reference sender emits the canonical id; a mismatched or missing id is `decrypt_failed` with `sender_key_id_mismatch` and no key lookup; versions, other reasons and the inbox answer unchanged | One exact equality before the sender key lookup at dispatch; implemented on `dev` (PR #1702) |
| Recipient key-id check and selection (O5b) | Yes, accepted 2026-12-04 | None (O5b accepted) | Positive opens for each reference-sealed shape and for encrypted shares and retractions; refusals (`recipient_key_id_mismatch`, `recipient_unresolvable`) with no key lookup, fixed diagnostics and the envelope kept; O5a, version reasons and grant rules unchanged | Select the recipient by an exact canonical `recipient_key_id` before O5a at dispatch, replacing the `to`/`cc` choice; implemented on `dev` (PR #1704) |
| Mirror attribution | No | O9 | How often a row changes lifetime while holding a key; effect on outbound and forecast readers | A lifetime check on the mirror's readers, or none |
| Operator surface | No | O8 | Owner approval of the interim rotation wording; which counts help an operator | Read-only ledger counts on the existing admin federation view |
| Local retention default | Not in this ADR | None (O7 decided 2026-12-14: 7 days) | Owner ruling on 7 versus 30 days (given) | Dated note on ADR 0049, the constant and the setting text (#1581) |

## Consequences

### Positive

- The first step is inert and reversible. Two empty tables with
  cascading foreign keys and a down path add no trigger and no work to
  today's upsert, pin and key writes. They can land and be reviewed
  without settling any acceptance policy.
- Observations are tied to one lifetime of the actor's pairing and pin.
  A change, even back to the same peer and pin bytes, makes earlier
  observations and pending ones unusable, and nothing is ever moved.
- List state moves only in database-allocated token order, not clock
  order, and every failure mode leaves it unchanged. A late or broken
  fetch cannot erase a newer observation.
- The two sources have stated, different boundaries. The profile list
  is applied once its document is authenticated and the envelope's
  signature verifies. Inline data waits for decryption.
- Late lower versions and listed retained versions stop being thrown
  away, within the cap, once the writers ship and the history switch is
  on, so a later decision on use has real data to act on.
- On the normal path, and after a history error that was recovered by a
  confirmed savepoint rollback, the current-key write, its return
  values, the dispatch outcome and cache invalidation are what they are
  today. The history work is off by default, and turning it off stops it
  with every row kept.
- An unconfirmed commit is reported exactly as today, without claiming
  what was persisted.
- Every time is described as what it is, a local receipt time. That
  avoids implying a remote expiry or an order the clock cannot give.
- The local 7-day versus 30-day question stays separate and visible.

### Negative

- Until O1 and O2 are decided, sender rotation still breaks encrypted
  delivery: in-flight envelopes and not-yet-learned versions are still
  rejected. The ledger alone fixes none of the failure modes above.
- Starting empty means existing actors have no history until new
  traffic arrives.
- Milestone 2 adds a column and two triggers to
  `federation_remote_actors`, a hot table. Every attempted upsert
  consumes one sequence value, even when the stored lifetime stays, and
  the triggers are one more moving part on the upsert and pin path.
  The upgrade backfills every existing row while holding an exclusive
  lock on the table, so its duration grows with the number of remote
  actors.
- A profile observation survives the later rejection of the envelope
  that triggered it. This is deliberate (see "Authenticated sources and
  their boundaries"), but it means the ledger can know a list from an
  activity this instance never applied.
- A `CACHE 1` sequence serializes token allocation across sessions.
  That is one allocation per first-contact list, which is cheap at
  expected volume.
- Remote key bytes are held in two places (the current mirror and the
  ledger). The mirror keeps its existing, weaker attribution until O9
  is decided.
- A pending list lives in memory only for the request, so a crash or
  abort before its application commits loses it. The next fetch
  observes it again.
- Operator costs:
  - storage of up to 64 rows per remote actor, each about 32 key bytes
    plus keys and timestamps (roughly 20 KiB per actor at the cap,
    before page slack and dead tuples);
  - the stale-lifetime sweep, one bounded tick per hour;
  - turning the history switch on after staging validation; until then
    no history is recorded;
  - once refresh exists, outbound document fetches to paired peers,
    bounded by singleflight and the O2 interval.
- With a cap, a sender that rotates more often than the cap within its
  own retention window can still leave very old in-flight envelopes
  unopenable. That has to be documented, not promised away.
- At the cap, a late low version that would be pruned at once is not
  recorded, and a pruned version leaves no tombstone. If it is observed
  again it is a new observation with no comparison to its earlier
  bytes.

## Alternatives considered

- **Decrypt with any key ever observed.** Rejected. Without a retention
  signal it would accept keys the sender has retired, possibly long
  ago, and the extension gives no way to tell.
- **Infer an expiry from the listing.** Rejected. The list has no
  timestamps and is capped at 32, so absence is not expiry and presence
  has no end time. Any stored expiry would be invented.
- **Backfill from the current mirror.** Rejected. The mirror's peer can
  have changed since the key was written, and its update time is a last
  write, not a first observation. A separate table of explicitly
  ineligible, unverified snapshot rows, with its own provenance and
  timestamp contract, remains possible later if an owner wants one.
- **Identify a pairing by peer id and pin bytes.** Rejected. Both can
  return to earlier values, so a stale pending observation would
  match again.
- **An `AFTER UPDATE` cleanup trigger in milestone 1.** Rejected. It
  would run inside every display upsert and pin even while the tables
  are empty, and a failure in it would fail those statements.
  Invisibility by lifetime plus a deferred sweep needs no work on that
  path beyond assigning a new lifetime.
- **A composite foreign key to the actor row's `(actor_uri, peer_id)`.**
  Rejected. With `ON UPDATE CASCADE` it would move history to the new
  peer. With `RESTRICT` it would make today's display upsert and pin
  fail.
- **Order lists by receipt time, even from one shared clock.**
  Rejected. A wall clock can repeat or move backwards.
- **Defer the profile observation until the envelope is decrypted and
  dispatched.** Rejected. The list would have to be persisted with the
  queued envelope for a step that may never run. That step would add
  nothing to the authenticity of a document this instance fetched
  itself and matched to the pin.
- **Persist the list when the document is fetched.** Rejected. The
  fetch happens before the envelope's signature is checked, and a
  concurrent pin winner may hold a different key.
- **Treat a missing or broken list as an empty list.** Rejected. It
  would mark every listed version as omitted because of a transient or
  legacy condition.
- **Store history as columns on `federation_remote_actors`.** Rejected.
  One row per actor cannot hold several versions.
- **Carry the advertisement outside the ciphertext.** Rejected earlier
  in the #1581 audit (rev962 D-1). It changes the §6.6 sealed-field
  rule, and deployed receivers would ignore it.
- **Ship observation and use together.** Rejected. It would bundle an
  unresolved acceptance policy into a change that is otherwise
  bookkeeping, and make the first step hard to review or revert.

## Implementation

Milestone 1 only, when authorized:

- `app/internal/db/migrations/00110_federation_remote_encryption_key_observations.sql`,
  containing:
  - the two tables, their primary keys and checks;
  - two `ON DELETE CASCADE` foreign keys per table, and nothing else;
  - the down migration;
- `app/schema.sql`, the matching tables and constraints;
- a migration test in `app/internal/db`, beside the existing
  `*_migration_test.go` files, asserting:
  - both tables exist and are empty after up and are gone after down;
  - `federation_remote_actors` has the same columns and the same
    (zero) triggers as before;
  - the display upsert, pin and key writes return the same rows;
  - a peer deletion cascades through both tables.

No change to `federation_remote_actors`, `app/internal/federation/remote`,
`inbox`, `outbox`, `http`, the OpenAPI document, the frontend or the
spec wire text. The lifetime identifier (milestone 2, 00111), the
sweep, the list token, milestones 3 and 4 and every use step follow only
after the decisions named in the decision table.

Milestone 3a (capture only), staged separately:

- 00112 and 00113 as described under "Later milestones", with
  `app/schema.sql` and the regenerated sqlc models;
- `remote`: `GetRemoteActorSigningKey` and the `RETURNING` of
  `PinRemoteActorSigningKey` also return `key_lifetime`, and the
  resolver returns key and lifetime together;
- `inbox`: stage 10b returns the pair it verified under, and
  `InsertInbox` stores it. The five full-row inbox queries return the
  two columns so the shared row model stays one type; nothing reads
  them, and the admin inbox list is unchanged. CAS uses only the key;
- tests: the 00112 and 00113 migration test, the 00111 regression
  extended to the returned lifetime, and resolver and inbox tests for
  the cases in the decision table.

No change to dispatch, decryption, the ledger tables, `outbox`, `http`,
the OpenAPI document, the frontend or the spec wire text.

Milestone 3b (inline observations), each slice staged and reviewed
separately, in this order:

1. **This record:** the O3 decision under "Row cap, pruning and
   cleanup", accepted on 2026-12-03.
2. **Plumbing with no behavior change:**
   - the inbox dispatch handlers pass the stored pair, the delivering
     peer and the receipt time to the remote-actor upserter;
   - `SetEncryptionKey` accepts it, and its locked read also returns
     `key_lifetime`, `signing_public_key` and `peer_id`;
   - the switch reader exists, but no ledger statement runs.
3. **The stale-lifetime sweep** in `remote`, started with the other
   federation sweepers, behind the switch. It validates the
   implementation details listed under "Validated in the sweep slice".
4. **The writer** inside `SetEncryptionKey`'s transaction: binding
   check, savepoint, atomic cleanup, cap, protection, prune order and
   skip, the commit and cache rules above, and a pool-bound audit event
   for a ledger conflict.

**Implementation snapshot, 2026-12-03.** Slices 2 and 3 are merged into
`dev`: the plumbing in
[PR #1690](https://github.com/Artist-Alley-Org/artist-alley/pull/1690)
and the sweep in
[PR #1691](https://github.com/Artist-Alley-Org/artist-alley/pull/1691),
which runs one tick at boot and then hourly, at most 20 chunks of 250
actors each. Slice 4, the writer, is
[PR #1692](https://github.com/Artist-Alley-Org/artist-alley/pull/1692):
a draft, not merged, and every applicable hosted CI check passed at head
`dc33cc39`. It applies the cap of 64 observations per actor, count-only
pruning, the protected rows, the deterministic skip and atomic cleanup
of earlier-lifetime rows.

No migration, no new table, no change to decryption, selection,
outbound sealing, refresh, the signing pin, the OpenAPI document, the
frontend or the spec wire text. Document observations, selection,
refresh and signing-key rotation stay with milestone 4 and decisions
O1, O2, O4 and O6.

**Implementation snapshot, 2026-12-04.** Three more slices are merged
into `dev`. The writer and the sweep run only behind the history
switch, which stays off:

- the writer,
  [PR #1692](https://github.com/Artist-Alley-Org/artist-alley/pull/1692),
  merged as `a591424d`, as described above;
- the list token,
  [PR #1694](https://github.com/Artist-Alley-Org/artist-alley/pull/1694),
  merged as `badc2c35`: migration 00114 adds the non-cycling `CACHE 1`
  list-token sequence, with the token allocation and list-state
  statements and no production caller;
- the list cleanup,
  [PR #1695](https://github.com/Artist-Alley-Org/artist-alley/pull/1695),
  merged as `f961962a`: the sweep's chunk statement also deletes
  earlier-lifetime list state, and the writer's atomic cleanup removes
  it before any insert.

O6a is accepted (see the status note at the top). Document observations
are not delivered: no exported list parser, list writer, resolver
capture or inbox application exists yet, and nothing calls the list
statements. Selection, refresh and signing-key rotation after the pin
stay with decisions O1, O2, O4 and O6b.

**Implementation snapshot, 2026-12-04, after PR #1700.** The four
document-observation slices of milestone 4 are merged into `dev`, so the
previous paragraph describes the state before them:

- S1, the parser,
  [PR #1697](https://github.com/Artist-Alley-Org/artist-alley/pull/1697),
  merged as `f9696b88`: `federation.ParseEncryptionPublicKeys`, which
  shares its per-entry check with the inline `aa:encryptionPublicKey`
  member, whose behavior is unchanged;
- S2, the list writer,
  [PR #1698](https://github.com/Artist-Alley-Org/artist-alley/pull/1698),
  merged as `18ab6b3f`: `remote.Handler.ApplyKeyList`, which applies one
  list in its own transaction under the actor row lock, with the switch,
  lifetime, pin and peer binding and token checks, atomic cleanup of
  earlier lifetimes, a rollback of everything on a conflicting version,
  the list transitions and the cap of 64;
- S3, the resolver capture,
  [PR #1699](https://github.com/Artist-Alley-Org/artist-alley/pull/1699),
  merged as `5e9fa978`: the list in the document fetched at first
  contact is kept only by the resolver call that ran the fetch, only
  when the document's signing key equals the effective pin, and only
  when the switch reads `true` before a list token is allocated;
- S4, the inbox application,
  [PR #1700](https://github.com/Artist-Alley-Org/artist-alley/pull/1700),
  merged as `72f1d6f5`: the singleton and batch inbox apply that
  request's pending list once, right after stage 10b verified the
  envelope and before stage 10a or any storage, only when its actor,
  peer, lifetime and pin equal the binding the envelope verified under.
  The write and its conflict audit share one 5-second deadline derived
  from the request. The outcome never changes the envelope's answer or
  what is stored, and a conflict is audited once with the actor, peer
  and conflicting version. CAS keeps using the signing key only.

The merged code is not an enabled or released feature. With the history
switch off, its default, the resolver reads the switch, allocates no
token and drops the list, so nothing is applied. The code is on `dev`
only. Observed rows are still excluded from decryption and from outbound
current-key selection. O5a (the sender key-id check) is decided but not
implemented. Selection, refresh, signing-key rotation after the pin,
recipient key ids and retention stay with O1, O2, O4, O5b, O6b and O7.

**Implementation snapshot, 2026-12-04, after PR #1702.** O5a is
implemented on `dev`, so the previous paragraph's "decided but not
implemented" describes the state before it:

- O5a, the sender key-id check,
  [PR #1702](https://github.com/Artist-Alley-Org/artist-alley/pull/1702),
  merged as `b1a3f221`: at dispatch, after the recipient is resolved and
  before any sender key lookup, `encryption.sender_key_id` must equal the
  envelope `actor` followed by `#encryption-key`, literally. Otherwise
  the row is rejected as `decrypt_failed` with the internal reason
  `sender_key_id_mismatch`, fixed diagnostics and its envelope kept. It
  applies to every encrypted row that reaches decryption.

It is on `dev` only; the latest release, v0.11.1, does not check either
key id. O5b is decided (see O5) and not implemented: the recipient is
still chosen from the first nonempty `to` entry, else the first nonempty
`cc` entry. Selection of earlier sender keys, refresh, signing-key
rotation after the pin and retention stay with O1, O2, O4, O6b and O7.

**Implementation snapshot, 2026-12-05, after PR #1704.** O5b is
implemented on `dev`, so the previous paragraph's "decided (see O5) and
not implemented" describes the state before it:

- O5b, recipient key-id selection,
  [PR #1704](https://github.com/Artist-Alley-Org/artist-alley/pull/1704),
  merged as `7770288d`: at dispatch, after the preflight (which now
  includes an available configured base URL) and before O5a,
  `encryption.recipient_key_id` must literally equal the configured base
  URL with its trailing slashes trimmed, then `/users/`, then a username
  that passes the actor-document segment check, then `#encryption-key`.
  That account is found by an exact username lookup, and only its key is
  opened, under the existing exact `recipient_key_version` rule. The
  envelope's `to` and `cc` are no longer read to choose the recipient.
  A missing, empty or noncanonical id is rejected as `decrypt_failed`
  with the internal reason `recipient_key_id_mismatch`; a failed exact
  identity lookup (including no matching account), or an unavailable
  base URL, with `recipient_unresolvable`. For either refusal the
  `federation.inbox.decrypt_failed` audit records attempted recipient
  version 0, and no encryption-key lookup or decryption takes place.
  Both use fixed diagnostics, and the rejected row keeps its original
  `envelope_json`. It applies to every encrypted row that reaches
  decryption, queued before or after the change, with or without a
  recorded verified pair. Selecting the key grants no authority: the
  existing peer, actor, object and grant checks decide the outcome, as
  for a plaintext envelope.

It is on `dev` only; the latest release, v0.11.1, checks neither key id
and still chooses the recipient from `to` and `cc`. The wire is
unchanged. Selection of earlier sender keys, refresh, signing-key
rotation after the pin and retention stay with O1, O2, O4, O6b and O7,
and #1581 stays open for historical sender key selection, rotation
evidence and operator guidance.

## References

- Issue #1581 (key rotation) and #1582 (release-gate matrix).
- Spec `docs/spec/federation/v1.md`: *Implementation status* D1 and D8,
  §6.6, and the §8.3 amendment for `aa:encryptionPublicKeys`.
- PostgreSQL documentation: `CREATE SEQUENCE` (`CACHE`, non-cycling
  sequences and gaps) and foreign key referential actions.
