---
id: "0109"
title: Archival asset announcements are peer-wide
status: accepted
date: 2026-12-21
area: architecture
phases:
  - "1.22"
supersedes: []
related:
  - "0043"
  - "0049"
  - "0101"
  - "0102"
  - "0103"
  - "0104"
  - "0108"
tags:
  - federation
  - archival
  - received-assets
  - encryption
excerpt: >-
  The asset-state announcements of profile archival-1 (a version, a flag or
  metadata update, a withdrawal) are about a receiving peer's shared
  archive, so they go to the peer as a whole: signed, never sealed and
  addressed to the peer, not a person. A receiver refuses one that arrives
  sealed or addressed any other way. The rule is a single dated erratum,
  made before the reference implementation first released or advertised
  the profile; announcing an asset to one person is deferred to its own
  design.
---

# ADR 0109: Archival asset announcements are peer-wide

## Status (2026-12-21)

Accepted by the project owner for v0.12.0: asset announcements are
peer-wide, and the contract says so explicitly. Announcements addressed
to one person, which would need recipient-specific storage and access
checks, are not part of this release.

The normative rule is erratum E8, §17.9 of the
[federation protocol v1](../spec/federation/v1.md), and §16.1 records it
as the one exception to the freeze of published profiles. This record
changes no code and no capability set by itself. No published build
advertises `archival-1` or `original-transfer-1`; the private review
candidate's activation is recorded under *Implementation status* below,
and a release that advertises them is a later decision with its own
gate.

## Context

A receiving instance keeps one received asset record per sending peer
and origin asset ([ADR 0104](./0104-received-assets-use-their-own-read-rule.md)):
its immutable versions
([ADR 0102](./0102-asset-versions-are-immutable-and-hold-their-bytes.md))
and the original files it fetched and verified. The instance imports
them itself, under a grant that names no recipient, and the received
read rule shows the record to every local user that the peer's grant
reaches. The unit of the archive is the peer, not a person.

The draft of `archival-1`, publicly readable in the reference
implementation's development line since 2026-11-17, let a sender seal an
asset announcement to one person: members could travel inside the
ciphertext, and v1's sender rules ask for encryption whenever a
recipient's key is known. The receiver has no storage that binds a
received asset to one person. Applying such an announcement to the shared
record would show one person's delivery to everyone the peer's grant
reaches, and refusing it would leave a contract the receiver could not
honour, so the profile could not be advertised.

v1 §16.1 freezes a published profile: any change is a new token. The
reference implementation has not released or advertised `archival-1`:
its latest release, v0.11.1, has neither `archival-1` nor
`original-transfer-1`, and the official builds checked on this date
advertise neither.

## Decision

- **Peer-wide, never sealed.** Every asset-state announcement
  (`aa:AssetVersion`; a `Create` carrying `aa:asset`; an `Update` carrying
  `aa:asset`, with `aa:metadata` only where `asset-metadata-1` allows it;
  a `Delete` carrying `aa:tombstone`) is addressed to the receiving peer
  as a whole, is authenticated like every message and is never sealed.
  The existing origin, version, tier and grant rules decide who is sent
  one, and a withdrawal still needs no live grant.
- **Addressed to the peer.** `to` and `cc` are omitted or empty, which new
  senders should use, or `to` holds only the receiving instance's
  normalised URL, which is what the reference sender emits. No other
  value of either array marks a delivery as peer-wide.
- **Refused otherwise.** A recognized announcement that arrives sealed or
  addressed any other way is refused with the existing final
  `unsupported_activity`, and nothing is applied. A sealed
  `aa:AssetVersion` is recognized by its type and refused at receipt
  without being opened; a `Create`, `Update` or `Delete` is recognized
  only after the existing generic checks. Earlier failures keep their own
  reasons. §17.9.3 is the rule.
- **Grants.** A grant naming one person never authorises an announcement
  or an import into the shared archive. The signed original-file request
  for an individually named signer (v1 §7.5.7, §8.5) is unchanged, and
  its permission covers only that request.
- **One erratum, not a new token.** E8 changes no token, member, shape,
  bound or lexical encoding, and no negotiation precedence. It is the
  single owner-approved exception for `archival-1` before its first
  release or advertisement; every other published profile, and
  `archival-1` from then on, changes only under a new token.

Unchanged: encryption of every other activity, including the
holder-to-origin annotations of v1 §17.5; preservation events
([ADR 0101](./0101-preservation-history-as-premis-events.md));
`asset-metadata-1` and `derived-transfer-1`
([ADR 0103](./0103-derived-access-copies-require-a-separate-grant.md)),
each still separately gated; conversations
([ADR 0108](./0108-federating-conversations-on-shared-posts.md)); and
general share semantics.

## Alternatives considered

- **A new token, `archival-2`.** It would keep `archival-1` frozen with a
  sealed shape no receiver applies, and every peer would negotiate a token
  that differs only in this rule. Before the first release or
  advertisement, one dated erratum says the same thing. A released or
  advertised profile still needs a new token.
- **Announcements to one person now.** That needs a record bound to one
  recipient, an import under a named grant and a per-recipient read,
  retention and withdrawal rule: a design of its own, like ADR 0108's
  audience binding. Deferred, below.
- **Keep both tokens unadvertised and change nothing.** The contract
  would still promise a shape the receiver refuses.
- **Apply a sealed or person-addressed announcement to the shared
  record.** It would widen one person's delivery to the whole peer.
- **Send a person-addressed announcement in clear.** That is the
  plaintext fallback v1 §6.5 forbids.
- **Treat any value in `to` that is not an actor as peer-wide.** It would
  let arbitrary strings decide the scope of a delivery. Only the two
  forms above are allowed.

## Deferred: announcing an asset to one person

A later design needs, at least: a received record bound to that recipient
and shown to no one else; an import under a named grant, which today's
instance-level fetch does not allow, so a per-actor request; a
per-recipient read, retention and withdrawal rule; and its own token or
profile, since `archival-1` will by then be frozen. Until then the
contract refuses such announcements.

## Implementation status (2026-12-21)

No release advertises `archival-1` or `original-transfer-1`, and
`asset-metadata-1` and `derived-transfer-1` are each gated separately and
not advertised. The sender emits only peer-wide, unsealed announcements
in the second addressing form. In the private review candidate, which no
release contains (v1 *Implementation status* S1):

- the receiver enforces the rule: a sealed `aa:AssetVersion` is refused
  `unsupported_activity` at receipt on its type without being opened, the
  addressing forms are checked by the shared member validation at receipt
  and again before dispatch, and a row opened as sealed is refused before
  the asset receiver is asked;
- `archival-1` and `original-transfer-1` are in the normal capability
  set, once each. Two candidate builds negotiate them in the ordinary
  handshake with no test-only advertisement, and an ordinary upload,
  grant, verified original fetch and received record complete. A pairing
  made earlier gains them only when an operator negotiates again, on the
  same peer rows and with its grants kept.

Both instances must run a build that advertises the tokens before either
is in effect. The published v0.11.1 binary is rehearsed separately
(#1582).

## Peer-facing expectation

A peer sends asset announcements unsealed and addressed to the receiving
instance, and expects a sealed or otherwise addressed one to be refused
with `unsupported_activity`. Tokens are fixed at pairing (v1 §16.2): once a
release advertises `archival-1` and `original-transfer-1`, an existing
pairing gains them only after the two instances negotiate again, by the
operator's re-offer to a connected peer (in the reference implementation,
`POST /admin/federation/peers/{id}/renegotiate`), which keeps the pairing.
A peer on a build that does not advertise the tokens keeps receiving no
archival activity.

## Consequences

### Positive

- One rule decides every asset announcement, and it matches the data
  model: a shared record per peer and asset.
- No delivery meant for one person can widen to a whole peer.
- The profile can later be advertised without promising a shape the
  receiver cannot hold.

### Negative

- An asset version cannot be announced to one person on another
  instance; until the deferred design exists, it is shared with the peer
  as a whole or not at all.
- An implementation of the earlier draft that seals announcements must
  change how it sends them.

## Not decided here

- Whether and when v0.12.0 advertises `archival-1` and
  `original-transfer-1`.
- The recipient-specific design.

## References

- [`docs/spec/federation/v1.md`](../spec/federation/v1.md): §3, §6.5,
  §6.6, §7.5.7, §8.5, §11.1, §16.1 to §16.3, §16.6, §17.9 and
  *Implementation status* S1.
- [`docs/protocol/archivepub.md`](../protocol/archivepub.md), §6.
- [ADR 0043](./0043-federation-walled-garden-protocol.md) (the protocol)
  and ADR 0049 (encrypted federation).
- Issues #1513, #1574 and #1575.
