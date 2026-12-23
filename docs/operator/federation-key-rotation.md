# Federation encryption key rotation: operator guide

This guide is for administrators who need to understand what happens
when a user's federation encryption key is rotated, and why an
encrypted activity between peers can then be refused.

It applies to v0.12.0. The exact key version checks described here are
new in v0.12.0; spec [D8](../spec/federation/v1.md) gives the
per-change detail, and [ADR 0105](../adr/0105-remote-federation-key-history.md)
is the design record. Signing keys are separate and are not covered.

## What a rotation changes on this instance

A rotation is started by the user (Account, Security, "Rotate
federation keys") or by an administrator
(`POST /admin/federation/users/{ref}/rotate-keys`).

- A new keypair becomes the user's current key at once, with version
  previous + 1.
- The previous key stops being current. It is kept as a retained key
  until its `retained_until` time, which is set at the moment of
  rotation and never moved later.
- An hourly sweeper deletes retained keys whose window has ended.
- The audit log records `federation.user.key_rotated` (`new_version`,
  `previous_version`, `algorithm`, `self_rotation`,
  `first_time_rotation`). The sweeper records
  `federation.user.key_retained_expired` (`count`).

**Retention window.** The runtime value comes from the system setting
`federation.user_keys.retained_until_days`. No migration sets it, so a
fresh install retains a rotated key for 7 days (ADR 0049 Decision 4;
ADR 0105 O7, decided 2026-12-14). A value that is missing, unreadable
or not a positive whole number also means 7 days; a positive whole
number of days overrides it. The rotation response reports the window
it used (`retained_until_days`). The window is fixed when a key is
rotated: changing the setting, or this default, affects later rotations
only, and every key already retained keeps the `retained_until` it was
given, including keys retained for 30 days under the earlier default.

## How a peer learns a key

A receiver keeps one current public key for each remote actor. It
records a key only from an `aa:encryptionPublicKey` advertisement it
can read: in a plaintext activity, or inside an encrypted activity it
has opened. It applies the key when a social activity carrying it is
processed, and it never moves to a lower version.

When an activity requires encryption (its sensitivity is restricted,
embargo, or not resolved to public or team), the sender seals it or
refuses to send it. It never falls back to plaintext. The sender puts
its advertisement inside the sealed payload, and seals again on every
delivery attempt with its current key.

So a receiver cannot learn a new sender version from an encrypted
activity that its currently known key cannot open, and nothing
refreshes the key on that path (ADR 0105 O2). The account page text
that says peers pick up the new key on the next activity does not hold
in that case. The encrypted Like between two instances is the tested
example (see "Evidence and limits").

## Expected results after a rotation

Each result depends on the key version the peer currently knows.

- **This instance's user rotated, and a peer still knows the previous
  version.**
  - As a recipient: while the previous version is retained, it is
    eligible to open activities the peer seals to it. Decryption and
    application are still subject to the other checks, such as the
    sender key and the handler. Once its window has ended, such an
    activity is refused with `recipient_key_version_unavailable`, or
    with `no_keys_walked` if the user has no eligible key at all.
  - As a sender: activities sealed with the new version are refused by
    that peer with `sender_key_version_unavailable` until it knows the
    new version.
- **A remote user rotated.** This instance opens an activity only with
  the one key it knows for that actor, at exactly the declared version.
  A newer version it has not learned, or an older version sealed
  before a rotation it has since learned, is refused with
  `sender_key_version_unavailable`. Earlier sender keys are not used
  (ADR 0105 O1, current version only for v0.12.0).

The **observation ledger** (ADR 0105) only records which remote keys
were seen and from where. It never opens a message and never changes
the key used for sealing. It is off unless the system setting
`federation.remote_actors.key_history_enabled` is `true`.

## Receipt, dispatch and replay

Keep these apart:

- **Sender status `sent`.** For a single delivery, the receiver
  answered with a 2xx status. For a batch, the receiver answered HTTP
  200, and that item's result was `accepted` or `replayed`. A single
  delivery answered `429` or 5xx is retried with backoff, up to an
  attempt limit. A rejected batch item, or any other 4xx answer to a
  single delivery, marks the delivery failed with no retry.
- **Admission on the receiver.** An activity that passes every
  admission check is stored as `pending` and acknowledged: `202` for a
  single delivery, `accepted` for a batch item. Passing authentication
  alone does not mean it was admitted. An activity type this release
  does not apply is stored as `rejected` with `unsupported_activity`
  and answered `422`.
- **Dispatch state on the receiver.** A `pending` row becomes
  `processed`, `rejected` or `failed`. `processed` means the handler
  completed. It can be a no-op, for example an Undo of a Like that is
  not there. A retryable dispatch error keeps the row `pending` until
  the attempt limit. `rejected` and `failed` are final once stored. To
  see whether something actually changed, check the relevant
  application view, such as the post's likes or comments.
- **Successful decryption.** It is recorded as
  `federation.inbox.decrypted` before the handler runs. A decrypted
  activity can still be rejected by the handler.
- **Replay.** A single delivery of an id that was already admitted is
  answered `200` from the stored row, even when dispatch later refused
  it. An id stored as unsupported is answered `422` again. In a batch,
  the item reports `replayed` or the stored rejection. A replay is
  never dispatched again and never changes the stored state.

A dispatch refusal of decryption, once stored, is final. Its inbox row
update and its audit event are written separately, each on a best
effort basis, so one can be present without the other.

## Reading a decryption refusal

When present, the `federation.inbox.decrypt_failed` event carries
`peer_id`, `activity_type`, `activity_id`, `reason`,
`sender_key_version` (the version the activity declared) and
`recipient_key_version_attempted`. It has no actor field.
`recipient_key_version_attempted` reports the recipient version the
activity declared once the refusal happens at or after the exact key
lookup, even when no key could be tried, and when the opened payload
could not be parsed. Refusals before that lookup record `0`. A `0` can
also come from an activity that declared `0`, so it does not by itself
show where processing stopped.

Classify by the audit `reason`:

| `reason` | Meaning |
|---|---|
| `recipient_key_version_unavailable` | The declared recipient version is neither the user's current key nor a retained key inside its window, while the user has another usable key. |
| `no_keys_walked` | The recipient has no current key and no retained key inside its window. The name is historical; only the declared version is ever looked up. |
| `no_key_worked` | The key lookup failed, the activity did not open with the selected key and the known sender key, or the opened payload could not be parsed. |
| `sender_key_version_unavailable` | The declared sender version differs from the one version this instance knows for that actor. |
| `sender_key_missing` | This instance holds no encryption key for the sending actor, or could not read it. |
| `sender_key_id_mismatch` | The sealed block's sender key id is not the activity's actor followed by `#encryption-key`. |
| `recipient_key_id_mismatch` | The sealed block's recipient key id is not, byte for byte, this instance's canonical encryption key id for a local user name under its configured base address. |
| `recipient_unresolvable` | The named local user does not exist or could not be resolved, or this instance's base address or another dispatch precondition is unavailable. |

The inbox row's `last_error` is internal diagnostic text and may
include lookup details. Do not use it to classify a refusal.

Related events:

- `federation.inbox.decrypted` (`peer_id`, `activity_type`,
  `activity_id`, `sender_key_version`, `decrypted_with_key_version`,
  `attempt_count`). `attempt_count` is always 1. A
  `decrypted_with_key_version` below the user's current version means a
  retained key opened it.
- `federation.emission.encrypted` (`peer_id`, `activity_type`,
  `sender_key_version`, `recipient_key_version`): this instance sealed
  a delivery, and to which versions.
- `federation.emission.refused` (`peer_id`, `activity_type`,
  `sensitivity`, `reason`): this instance refused to send an activity
  that requires encryption because it could not encrypt it.
- `federation.remote_actor.key_updated` (`actor_uri`, `peer_id`,
  `new_version`, `previous_version`, `first_time`): this instance
  recorded a new current key for a remote actor.

## Read-only checks

- **Admin, Audit.** Filter by event type and time, and expand an event
  to read its metadata. The `federation.inbox.decrypted` and
  `federation.inbox.decrypt_failed` events carry `activity_id`; the
  other events listed above do not.
- **Admin, Federation, Inbox.** The table shows status, peer, verb,
  actor, received time, and the reject reason (or the last error when
  there is none). Filter by peer, status and activity type. The table
  does not show the activity id, and peer, activity type and time can
  narrow the candidates without identifying one row. When an exact
  match matters, compare the event's `activity_id` with `activity_uri`
  from the read-only admin API (`GET /admin/federation/inbox`), which
  also returns `dispatch_attempts`.
- **Admin, Federation, Outbox.** Status, peer, activity, attempts,
  created time and last error for what this instance sent.
- **Admin, Federation, Key health.** Recent rotations, retained keys
  near expiry, and remote actors with no encryption key.

## Limits on recovery

- The encrypted delivery path does not refresh the key a peer has
  cached for a sender. A peer records a new key only from an
  advertisement it can read, as described above.
- Replaying an admitted activity whose decryption refusal is stored
  does not dispatch it again. The receiver answers from its stored row.

## Evidence and limits

PR #1707 (`app/internal/federation/twostack/key_rotation_gate_test.go`)
runs two instances over TLS with real pairing, grants and inbox
dispatch, using encrypted Likes. It covers:

- a queued and an in-flight activity opened with a retained recipient
  key;
- refusal after the recipient retention window, with nothing applied;
- refusal of a sender version the receiver has not learned, and of an
  in-flight activity sealed with the previous sender version, both
  without plaintext fallback;
- receipt, replay and applied state, and a delivery retried after a
  transient `503` across a rotation.

Both instances run the same build, and the test makes the receiver
learn a new key through a test fixture, not through an advertisement.
It does not cover instances on different releases (#1582). The release
checks are listed in
[Federation release verification](federation-release-verification.md).

The v0.12.0 policy is the one this guide describes: the exact recipient
version while it is current or retained, the one current sender key at
the exact declared version, no plaintext fallback, and a 7-day default
retention (ADR 0105 O7, decided 2026-12-14). Decrypting with a sender's
earlier keys (O1) and refreshing a sender's key (O2) are not part of
v0.12.0; they, and binding of the remote key to its peer (O9), remain
open in ADR 0105.
