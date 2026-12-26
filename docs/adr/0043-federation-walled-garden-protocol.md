---
id: "0043"
title: Federation — artist-alley walled-garden protocol (ActivityPub-shaped, no public fediverse interop at v1)
status: accepted
date: 2026-06-04
area: architecture
phases:
  - "1.22"
supersedes:
  - "0007"
related:
  - "0006"
  - "0008"
  - "0011"
  - "0020"
  - "0024"
  - "0034"
  - "0083"
  - "0111"
tags:
  - architecture
  - federation
  - protocol
  - activitypub
  - walled-garden
  - p2p
excerpt: >-
  Artist Alley instances federate with each other through an
  ActivityPub-shaped protocol — but federation is artist-alley to
  artist-alley only at v1, not to the public fediverse. The protocol
  is built ground-up in Go, uses plain JSON with a versioned schema
  (no JSON-LD), Ed25519 signed envelopes, custom activity vocabulary
  for our domain (Asset / Approve / Annotation / WorkflowTransition /
  AssetVersion), and CAS-native URIs that dedupe bytes across the
  network. Trust is per-instance allowlist + optional curated
  directory.
---

> **Status note (2026-10-23):** this ADR records the protocol design, and
> its requirements stand. What Artist Alley implements today is narrower; the
> ArchivePub overview's "What works today" section is the current list.
> Implemented: pairing between instances; HTTP requests signed with the
> instance key and sent over HTTPS; extra envelope (payload) encryption when
> the peer supports it and the needed keys are available, with public and
> team material otherwise sent as an unencrypted envelope over HTTPS and
> restricted or embargoed material refused; likes and comments crossing
> between paired instances. Not implemented yet: real per-actor envelope
> signatures (the envelope carries a placeholder), sharing assets and posts,
> the inbound check against the share list, and the custom review and
> workflow activities.

> **Status correction (2026-11-17, #1525):** the note above overstated one
> item. Until #1525 the production outbox never looked up an object's
> sensitivity: every outbound activity was treated as public, so a post
> carrying a restricted or embargoed asset could reach a peer without
> encryption support as an unencrypted envelope over HTTPS. Boot also told
> the outbox this instance could never encrypt. Since #1525 a post takes the
> strictest tier among its attached assets (an asset keeps its own tier).
> Restricted and embargoed material is sent only encrypted, to a peer that
> negotiated encryption and whose key is available, and is otherwise refused
> and recorded. A tier that cannot be determined is handled the same way.
> The tier is checked again just before each delivery is sent and the
> stricter of the two is used; a change made after something was delivered
> does not recall it. Public and team material is unchanged. On the receiving side the
> plaintext check now covers posts as well as assets; collections,
> workspaces, brand kits and users have no sensitivity tier and are not
> checked. The requirements in this ADR are unchanged.

> **Status update (2026-11-17, #1526):** per-actor envelope signatures, listed
> above as not implemented, now ship. Every envelope is signed with its
> actor's Ed25519 key and every received envelope is verified against the
> sending actor's key, which is fetched once from that peer's actor document
> (served at the actor URI to paired peers only) and pinned. Instance HTTP
> signatures still authenticate the peer. A peer on an earlier release stays
> paired but is refused until it upgrades. Key rotation is not implemented
> (#1581). The requirements in this ADR are unchanged.

## Amendment 2026-11-17 (#1524): the fourth share scope is `remix`; `edit` is reserved and refused

**What this ADR said.** The *Opt-in sharing model* section below lists
the `aa:Share` scopes as `view` / `comment` / `annotate` / `edit`, and the
*Database schema additions* sketch constrains `federation_shares.scope`
to the same four. Neither text defines `edit`.

**What was decided after it, and shipped.** The 1.22.C share design
review (`docs/proposals/1.22.C-shares-design.md`, the "Scope ladder"
decision) settled the ladder as `view < comment < annotate < remix`
before any code shipped, defined `remix` as reusing the shared assets in
the recipient's own objects on the recipient's own instance with the
original never modified, and reserved a fifth scope `edit` for
cross-instance editing of the original "if that ever becomes a real
ask". The implementation (the `federation.ShareScope` catalogue, the
`federation_shares.scope` constraint, the admin API) has used `remix`
from the start. The normative spec (`docs/spec/federation/v1.md`
§7.5.1) kept `edit` until erratum E7 of the same date as this amendment.

**Decision.** The v1 ladder is `view < comment < annotate < remix`, as
the spec now states:

- `remix` lets the recipient reuse the shared material in its own
  objects on its own instance. It never authorises changing the
  original.
- Editing the original (its content, metadata, workflow state or, for a
  collection, membership) is not a v1 share scope. It stays with local
  users of the instance that holds the original. A share check refuses
  an activity that would modify the original under every share, `remix`
  included (`shares.ActivityRequiredScope` maps `Update`, `Delete`,
  `aa:WorkflowTransition`, `Add` and `Remove` to the reserved `edit`,
  which no grant can hold). Before this amendment the 1.22.C mapping put
  `aa:WorkflowTransition`, `Add` and `Remove` at `remix` and `Update` /
  `Delete` at `view`; that check has no production caller yet (spec
  implementation status D4), so the change alters no running behaviour.
- `edit` stays reserved for a possible future scope. Until a later
  decision defines it, an `edit` scope is refused, never stored and never
  treated as `remix`.

**Why.** The ADR's word `edit` was undefined; read literally it suggests
the very capability (changing another instance's original) the share
review decided against for v1. Renaming `remix` to `edit` would have made
the deployed value mean something its name contradicts, and treating the
two as synonyms would let a future real `edit` scope collide with an
existing meaning. Keeping both words, each with one meaning, is the only
shape that leaves room for that future scope.

**Compatibility.** The `@context` identifier is unchanged and
negotiates nothing. This corrects the contract to the values every
deployed instance already sends; it does not change any instance's
behaviour on the wire. An independent implementation that followed the
earlier `edit` wording has never interoperated with the reference on
this field; spec §7.5.1 says how it should map its values. The rest of
this ADR, the 2026-10-23 status note, and the corrections PR #1521 made
to the spec and to ADR 0049 are unchanged.

## Amendment 2026-11-17 (#1513): negotiated profiles and the archival-1 asset contract

**What this ADR said.** The *Serialization* decision rejects unknown
fields and sends every vocabulary addition through a `protocol/v2`
bump. The ADR names `aa:Asset` with "technical metadata" and CAS-native
bytes, but never fixes the fields an asset carries.

**Decision.** Keep strict unknown-field rejection, and add one
extension path: an optional **profile**, named by a frozen token such as
`archival-1` and exchanged in the existing pairing capability list.
Between two peers that both advertised a profile, its members are part
of the contract; everywhere else they are unknown fields. A changed
profile is a new token, never a quiet addition. Advertising a profile
claims that both sending and receiving enforce it, so a token is not
advertised before both do (the #1526 lesson).

`archival-1` (spec §17) is the first profile:

- an asset is a **record** plus a **file set**: each file a role
  (`original`, `preservation`, `access`), a `cas://` SHA-256 URI, a
  checksum list with SHA-256 required (MD5 only as legacy extra), size,
  declared media type, an optional PRONOM identification with its tool,
  and an optional untrusted original base name. Only files whose
  SHA-256 the sender holds are listed, so no unhashed preview is ever
  presented as fixity-checked;
- versions are immutable and predecessor-linked, as in OCFL; changed
  bytes always make a new version;
- `Delete` of an asset carries a tombstone (identity, last version,
  checksums) and is a deaccession, not a silent 404; it never promises
  that bytes already transferred are recalled;
- the receiver re-hashes every received file before it is visible and
  rejects a mismatch with `fixity_mismatch`;
- preservation events travel as PREMIS events in the new profile-gated
  `aa:Provenance` (ADR 0101), and annotations as W3C Web Annotations on
  IIIF canvases.

**Who the protocol is for.** This also settles the audience question
the ArchivePub overview left open: v1 is Artist Alley to Artist Alley.
The specification is open and an independent implementation is
welcome, but nothing in v1 claims interoperability with ActivityPub
servers.

**Why a profile and not `protocol/v2`.** Every archival field would
otherwise force a version bump on everyone who has built against v1.
A negotiated profile keeps v1 stable for peers that never adopt it and
keeps the drift protection: nothing is accepted that both sides did not
agree to.

**Compatibility.** Nothing changes on the wire today: the profile is
specified, not implemented, and the reference implementation does not
advertise it. When it ships, existing pairings need to negotiate again
(today a re-pair) before assets travel under it, and a sender refuses
an asset transfer to a peer without the profile rather than sending it
unverifiable. The rest of this ADR is unchanged.

## Amendment 2026-11-17 (#1592): one handshake endpoint, and only a valid answer is success

**What this ADR said.** The *HTTP endpoints* list named the handshake
endpoint `POST /federation/peers/handshake` with no base, while the
OpenAPI contract and the router serve it under `/api/v1`. The reference
client posted to the root path, which no build serves, and treated any
answer below 400 as success. A build that serves the web app answers an
unknown root path with its HTML page and status 200, so pairing by URL
reported success while the peer recorded nothing. The receiving side
verified the signature over a re-encoding that dropped
`supported_capabilities`, so no current envelope verified either.

**Decision.** The handshake endpoint is
`POST {instance URL}/api/v1/federation/peers/handshake`, with no root
alias; the endpoint list above is corrected. The receiver verifies the
signature over the canonical form of the envelope exactly as received,
and refuses any member handshake/v1 does not define, signed or not.
Instance URLs are https origins only (no userinfo, path, query or
fragment), normalised before any lookup. A sender counts only an exact
`200` `application/json` `HandshakeAccepted` answer, with a status that
fits the envelope, as success, reads the answer within a small bound
and does not follow redirects. Accepting sends the confirm before the
local record goes connected. Repeated offers and confirms, and crossing
offers, converge without a second record, and a key that differs from
the one on record is refused. Spec v1 §11.1 and §11.2 state the
contract.

**Compatibility.** Pairing by URL did not work against any earlier
release, so no deployed pairing depends on the old path. Pairings made
by direct registration are unchanged. An earlier release cannot pair
by URL with a current one in either direction; both sides need this
fix. The rest of this ADR is unchanged.

## Amendment 2026-11-17 (#72): original files move by a signed, per-asset fetch

**What this ADR said.** *Content-addressed federation* resolves a
`cas://` URI by checking local storage first and otherwise fetching
`{origin}/assets/{hash}/bytes`; a local hit needs no transfer and so,
implicitly, no permission.

**Decision.**

- **The origin endpoint is `GET` / `HEAD
  /federation/assets/{asset_id}/files/original/{sha256}?size=N`** at the
  root, beside the inbox, never the local `/assets/...` or
  `/storage/objects` routes. The request is HTTP-signed by the peer's
  instance key or one of its actors' keys, and the signature covers the
  asset, class, hash and size. Every request is decided by the #1573
  policy from the origin's own records; every asset-level refusal is the
  same `403 not_available`, so the endpoint reveals no asset's
  existence. `access` and `preview` are refused until #1597.
- **Two authorities, on every use.** The receiver checks its own record
  of grants it holds AND asks the origin with a signed `HEAD`, for the
  same caller, before it fetches and before it reuses bytes it already
  holds. A local hit is no longer a free pass: identical bytes grant
  nothing.
- **Safe receiving.** No redirects, connect / idle / overall deadlines,
  fixity checked while streaming (at most `size + 1` bytes read), both
  authorities checked again after the download, then a crash-safe
  import: an intent row before the backend `Put`, and one transaction for
  object, variant, an ingest pin (never an asset pin) and the lease
  release, which re-checks the lease and the receiver's current peer
  record. Both authorities are asked once more after the `Put` and
  before that transaction (and after the verification read when bytes
  already held are reused); the download and the import have separate
  time budgets. Since #1571 the receiver's database-backed inbound grant
  is checked inside that same recording transaction too, with the grant
  row held until the commit. A live import holds a per-hash session lock from before its
  intent until its commit, however slow the `Put`; the reconciler only
  takes that lock when no import of the hash is alive, and only then
  removes bytes no row needs.
- **One download per (peer, asset, hash, signer).** A database lease
  across workers, kept alive from acquisition until the import commits
  (a failed renewal records nothing), and an in-process claim within
  one. Callers that waited do not inherit the result: each checks both
  authorities, re-verifies the bytes and gets its own ingest pin.
- **A real two-instance gate.** `internal/federation/twostack` runs two
  production servers on two databases and two storage roots, paired by
  the real handshake. The test scripts create the second database; the
  gate fails, never skips, without it.

**What is not live.** Ingest (#1574) is what turns received bytes into a
visible asset, and nothing calls the receiving client in production
until it lands. The receiver's inbound grant record exists since #1571
(see that amendment). The profile `original-transfer-1` stays
unadvertised until #1574, so no two production instances transfer files
yet. The rest of this ADR is unchanged.

## Amendment 2026-11-17 (#1573): original files need their own grant, and a hash is not a permission

**What this ADR said.** The *Content-addressed federation* section has
the receiver fetch `{origin}/assets/{hash}/bytes`, and *Consequences*
asks the handler whether the peer holds a grant "to this hash". The
*Opt-in sharing model* has the recipient of an `aa:Unshare` "purge any
locally cached copies", and nothing separates what a share lets a peer
do with an object from which of its files the peer may receive.

**Decision.**

- **A scope is not a file permission.** The scope ladder (`view` <
  `comment` < `annotate` < `remix`) says what a peer may do with a
  shared object. It never implies the original file, `remix` included.
  Spec v1 §7.5.7 names three byte classes: preview, access derivative
  and original.
- **The original needs an explicit grant on the origin's row.**
  `federation_shares.allow_original` (migration 00075) is off unless the
  grantor sets it, only on asset and collection shares, and refused at
  grant time for restricted and embargoed assets. Nothing on the wire
  sets it; the origin's record is the only authority. The admin share
  page now has a grant form that shows the asset's tier and its local
  copyright notice and credit fields next to the toggle. Those are the
  owner's free text, shown as context, not an ArchivePub `rights` URI or
  `requiredStatement`; nothing is derived from them, and they grant
  nothing.
- **The origin decides each fetch from its own records**
  (`shares.Registry.CanPeerFetchOriginal`): peer state, negotiated
  profile, actor on the peer's origin, the asset's own hash and stored
  size, this instance being the asset's origin, the tier, and a live
  share with the grant whose grantor owns the asset now. Never by hash
  alone, never by scope alone. Spec §8.5 is rewritten: the fetch names
  the asset.
- **Revocation does not recall.** Revoking or expiring a share stops new
  access, including new original transfers. Files already delivered,
  viewed or kept stay where they are; the "purges any locally cached
  copies" wording above describes a hope, not a guarantee this protocol
  can make.
- **Derivatives wait for per-variant hashes.** No derivative transfer
  between instances is defined until each variant has a verified hash
  and the origin has an explicit list of derivative keys it may serve
  (#1597). IIIF serves derivatives only; it now drops any variant keyed
  as the original from its catalogue.

**What is not live.** No file moves between instances yet. The signed
per-asset fetch is #72; the receiver's record of a grant is #1571;
ingest is #1574. The profile `original-transfer-1` is reserved (spec
§16.5) and not advertised until those work end to end, so every fetch
decision answers that the profile is not negotiated. `aa:Share` carries
the same members as before; peers on an earlier release see no change.
The rest of this ADR is unchanged.

## Amendment 2026-11-17 (#1580): each activity carries exactly its defined members

**What this ADR said.** The *Serialization* decision rejects unknown
fields. The reference implementation did not: the parser kept every
member it did not know, the receiver read two undefined display hints,
the per-activity definitions the spec pointed at never existed, and the
sender copied an activity's whole local payload into the envelope, so
an `aa:Share` carried the granting operator's private notes and local
ids to the peer.

**Decision.**

- **One member contract, both directions.** Spec v1 §7.5 defines the
  members of every activity the reference implementation sends or
  applies (`Like`, a comment `Create`, `aa:Share`, `aa:Unshare`), §3.6
  the inline `aa:encryptionPublicKey`. A receiver refuses an undefined
  member (`unknown_field`), a malformed one or a repeated member name
  (the new `invalid_member`), and an unnegotiated profile member
  (`profile_not_negotiated`); it checks before storing and again after
  decryption, before applying. A `Create` that is not a comment is
  `unsupported_activity`.
- **The sender projects, never copies.** The local activity payload is
  the audit record. What goes on the wire is its projection onto the
  activity's defined members, made before encryption and signing.
- **What no receiver applies is not sent.** Posts, collections,
  profiles, direct messages, `Undo`, `Delete` and the rest stay local
  (`activity_not_federated`) until a receiver applies them; each is
  federated, with its members defined, when one does.
- **No display hints.** A remote actor's name and icon come from its
  actor document (#1526).
- **An unshare names a tuple, not a grant.** `aa:Unshare` identifies
  the share by object, peer and user (spec §7.5.2); it does not name
  the grant it revokes, so a late revoke cannot be told from one meant
  for a later re-grant. That identity and the ordering of grants and
  revokes are #1571, not this amendment. (Resolved by the #1571
  amendment: under `share-lifecycle-1` an `aa:Unshare` names its grant.)
- **Renegotiating a profile** is a new offer to a connected peer with the
  same key (spec §16.2). The operator action that sends it lands with the
  first advertised profile; archival-1 stays unadvertised until #72,
  #1574, #1575 and #1577 enforce it.

**Compatibility.** Envelopes from an earlier release were already
refused since #1526. An earlier release receives fewer members from
this one and reads what it needs from them. The OpenAPI handshake
schema now lists `supported_capabilities` and refuses other members,
matching spec §11.1. Operator notes an earlier release already sent stay
wherever the peer stored them. The rest of this ADR is unchanged.

## Amendment 2026-11-17 (#1571): the receiver keeps its own record of grants, ordered by reference

**What this ADR said.** The *Opt-in sharing model* has the recipient of
an `aa:Share` record the grant and the recipient of an `aa:Unshare`
"remove the grant and purge any locally cached copies". The reference
implementation acknowledged both and applied neither: the receiver kept
no record of what peers granted it, an `aa:Unshare` named a tuple rather
than the grant it ended (the #1580 amendment), and the outbox addressed
a share activity to every peer holding a live share of the same object,
so a revoke, sent after its share was revoked, reached nobody.

**Decision.**

- **Grants apply only under the profile `share-lifecycle-1`** (spec
  §16.6). Without it, in either direction, nothing is applied: the
  sender does not send `aa:Share` / `aa:Unshare` to that peer and
  records `profile_not_negotiated`; the receiver answers
  `unsupported_activity`. There is no fallback that orders grants by the
  sender's `published` time: a clock proves nothing about order.
- **Order comes from signed references.** Under the profile, an
  `aa:Share` names the grant it replaces in the same tuple
  (`aa:supersedes`, absent on a tuple's first grant) and an `aa:Unshare`
  names the grant it ends (`aa:revokes`, required). Both are activity
  URIs on the sender's own origin. The tuple is the origin's own unique
  slot: grantor, object, peer and recipient.
- **The receiver applies each activity in one transaction**, serialised
  per peer. A grant named before it arrives is tombstoned and stored
  ended when it does. A grant whose tuple already holds another live
  grant that it does not name, or that names a grant of another tuple,
  ends both: the receiver fails closed until the origin sends a
  consistent chain. A duplicate is a no-op.
- **A recipient is bound once**, at apply time, to the local user's
  immutable ref (usernames are immutable, spec §8.4). An unknown name is
  stored ended (`recipient_unbound`), so a user created later with that
  name gets nothing, and the inbox answers both cases the same way.
- **A peer can grant only what it is the origin of**: the object and the
  references must be on the sender's own origin, and the share must be
  addressed to this instance. The scope ladder is enforced; `edit` is
  refused (the #1524 amendment). `aa:originalTransfer` (the
  original-file grant) is accepted only with `original-transfer-1`; the
  origin's own record still decides every transfer it serves (the #1573
  amendment).
- **Authorisation reads the database every time.** No positive cache: a
  grant authorises only while it is live, unexpired by the receiver's
  own clock, from an enabled and connected peer, for the asking
  recipient, at the asked scope, and for an original only with the
  original-file grant. A container grant reaches a file only through a
  membership the origin announced, which #1574 records; until then it
  reaches none. Overlapping grants are independent: ending one leaves
  access through another live one, and identical bytes are never a
  right.
- **Ending a grant denies at once.** Revocation, supersession, expiry
  and peer removal are visible to the very next decision. The #72
  receiver asks again inside its import transaction with the grant row
  held, so a revoke either commits first (and nothing is recorded) or
  waits for that commit. Queued work asks again when it runs.
- **The sender addresses a share activity by its share row**: that
  share's peer and recipient only, whether or not the share has been
  revoked since (the `aa:Unshare` needs it) and whatever the object's
  visibility tier. Each envelope's members are projected for its own
  recipient's negotiated profiles.

**What a revoke does not do.** It does not recall anything. Copies
already delivered, viewed, downloaded, exported or kept by an operator
stay where they are; the "purges any locally cached copies" wording in
*Opt-in sharing model* describes a hope, not a guarantee this protocol
can make (the #1573 amendment said the same).

**What is not live.** Received assets, membership ingest and per-grant
pins are #1574; the membership table exists empty. `original-transfer-1`
stays unadvertised until #1574 works end to end. `share-lifecycle-1` is
advertised: a pairing made before it lacks it until the two instances
negotiate again (spec §16.2), and until then no grant flows between
them. The rest of this ADR is unchanged.

## Amendment 2026-11-17 (#1570): an inbound like or comment needs a live share of its target

**What this ADR said.** The *Opt-in sharing model* makes a share the
precondition for a peer's access, and the status note above lists the
inbound check against the share list as not implemented. The reference
implementation applied an inbound `Like` or comment `Create` without
checking for a share, checked that the target existed only for posts,
and its share-match helper never compared a share's peer with the
requesting peer.

**Decision.**

- **One decision, inside the write.** Every applied inbound write is
  authorised in the transaction that makes it: a like (posts and assets,
  `view`) or a comment (posts, assets and collections, `comment`); the
  target exists and is not deleted; a live share to that peer admits the
  actor (named, or no actor named), unrevoked and unexpired by the
  receiver's clock, from an enabled and connected peer. A collection
  share reaches a member asset only when its grantor owns the asset or
  holds `system.admin`. The rows relied on are held until the write
  commits, so a revoke either commits first or waits; nothing is cached.
- **Nothing before authority.** A refusal, a missing target or a failed
  lookup writes no like, comment, notification or actor cache entry; a
  failed lookup is retried. A reply whose parent is missing or belongs
  to another target is refused, not re-parented.
- **No existence oracle.** Refusals are recorded as `unshared_object` /
  `unknown_object` on the receiver; the sender's answer, given at
  receipt, is the same either way.

**Compatibility.** Activities from a peer without a share of the target
are now recorded as rejected. Likes and comments already written are
kept. Spec v1 *Implementation status* D4 is resolved. The rest of this
ADR is unchanged.

## Amendment 2026-12-24 (#1790): sharing policies replace the deferred 1.22.J - a whole-library policy is allowed

**What this ADR said.** The *Trust model* section describes the
`auto-sync` tier as a per-peer opt-in for instances that "want certain
object classes to share automatically per a saved policy", never the
default, and "Per-policy granular: ... rather than blanket auto-share".
Phase 1.22.J deferred those policies until basic federation was proven.
No code read the tier: a peer could be set to `auto-sync`, and nothing
followed from it.

**Decision** (owner, 2026-12-24), specified in
[ADR 0111](/adr/0111-sharing-policies-make-ordinary-shares/):

- The words "rather than blanket auto-share" are superseded. A sharing
  policy may cover the whole library (assets and posts), a team, or the
  assets a rule matches, behind two opt-ins: an administrator sets the
  peer to `auto-sync`, and each policy is created on its own. Nothing is
  on by default; a fresh install and a newly paired peer share nothing.
- Phase 1.22.J is replaced by ADR 0111. Its example, posts published to
  one collection, is not one of the levels v0.12.1 builds.
- A policy is evaluated on the sending instance only and makes and
  withdraws ordinary per-object shares, each with its own `aa:Share` /
  `aa:Unshare`. Exclusions always win, revoking a policy-made share
  turns into an exclusion, and restricted and embargoed assets are never
  shared by a policy. Managing policies needs the new
  `federation.policies.admin`.

**Compatibility.** Nothing changes on the wire: a receiver, a v0.12.0
one included, sees ordinary shares. A peer already set to `auto-sync`
gains nothing until an administrator creates a policy. The manual
`aa:Share` flow stays the default, and the rest of this ADR is
unchanged.

## Context

[ADR 0007](/adr/0007-federation-thinking-ahead/) committed Artist Alley
to "thinking ahead" about federation — schema fields like
`origin_server_id` on every federation-relevant table, content-addressed
storage that works across instances by construction, capability-coded
permissions that translate across instances. That preparation is in
place. What ADR 0007 deliberately left open was the actual protocol:
*how* Artist Alley instances would communicate with each other.

This ADR closes that question.

### Three federation shapes considered

The shape of a federation deeply changes the engineering, the
operational story, and the moderation surface. Three concrete shapes
were on the table:

1. **Internal multi-instance (clustering).** A single org runs
   multiple instances (HQ + studio offices). All instances are owned
   by the same entity. Postgres logical replication + storage sync
   would solve it. This is *clustering*, not federation in the
   social-network sense.
2. **Inter-org bilateral.** Studio A pairs explicitly with Studio B.
   Trust established at pairing. Closed network of known peers.
3. **Public fediverse (Mastodon-shaped).** Any compatible instance
   talks to any other. Trust governed by per-instance moderation.
   Open network.

The third — public fediverse — is the largest scope and the most
ambitious story, and our domain (posts + comments + likes + follows
+ subscribes + reposts) maps cleanly onto **ActivityPub**, the W3C
standard the Mastodon / PeerTube / Pixelfed / Pleroma / Bookwyrm
ecosystem uses. PeerTube and Pixelfed are the closest precedents —
both are asset-platforms participating in the public fediverse.

### Why we are not joining the public fediverse at v1

Three reasons pulled us back from full public-fediverse
participation:

1. **Operational + moderation cost.** Joining the open fediverse
   means accepting any well-behaved Mastodon instance as a peer by
   default. That brings spam, harassment, content-policy enforcement,
   defederation politics, takedown protocols, abuse-vector
   engineering. All real, all permanent. Per-instance moderation
   becomes a permanent engineering concern, not a feature.
2. **Compatibility tax.** Mastodon, Pleroma, Misskey, GoToSocial, and
   newer servers each ship subtly different ActivityPub
   interpretations and de facto extensions. Public fediverse
   conformance is a moving target maintained by tracking real-world
   interop bugs. We pay that tax in engineering time forever.
3. **Lost design freedom.** Public-fediverse interop forces our
   protocol to look like Mastodon-shaped ActivityPub. Custom activity
   types (`Approve`, `RequestChanges`, `Annotation`,
   `WorkflowTransition`, `AssetVersion`) have to either degrade
   gracefully on Mastodon clients or not exist. Content-addressed
   URIs (`cas://<sha256>`) can't be assumed. JSON-LD context
   resolution becomes a hard requirement.

### Why a walled garden is the right v1 — without painting ourselves into a corner

The artist-alley federation needs to do real federation work — assets
flowing between studios, comments threading across instances,
cross-org collaboration on brand workspaces, federated review
sessions. That work doesn't require talking to Mastodon. It requires
talking to *other artist-alley instances*.

The walled garden unlocks substantial design freedom:

- **Drop JSON-LD entirely.** Plain JSON with a versioned schema. No
  context resolver, no LD-signature pitfalls, no Mastodon-vs-Pleroma
  context fights. `@context: "artist-alley/v1"` is just a version
  string our parser knows.
- **First-class custom activity types from day one.** Every peer is
  Artist Alley; every peer understands `Approve` natively. No fallback
  to `Note` / `Image` for compatibility.
- **CAS-native URIs.** `cas://<sha256>` resolves locally when the
  content already exists, falls back to origin fetch when it
  doesn't. Studio B never re-downloads an asset Studio C already has.
  Massive bandwidth + storage win across the federation.
- **Ed25519 signed envelopes.** Embed the signature in the activity
  rather than relying on HTTP-Signatures-with-evolving-FEP-extensions.
  Faster, simpler, fewer subtle security gotchas.
- **End-to-end encryption for restricted / embargo content.** NaCl-box
  per recipient actor key. Mastodon can't mandate this because they
  can't mandate client support. We can because every peer is us.
- **Strict-typed Go interfaces.** Every activity is a Go struct with
  no `interface{}` escape hatch. `go vet` catches schema drift.
- **Bilateral, not network-wide, trust.** Each operator's allowlist
  is their concern. Defederation is a row delete. No abuse-against-
  the-whole-fediverse story to engineer.

The future-compatibility cost is small if we are disciplined: the
internal protocol is ActivityPub-shaped enough that a future "open
to the public fediverse" decision becomes a thin translation layer
(our custom activities degrade to `Note` / `Image`, our CAS URIs
resolve to HTTPS attachment URLs, our envelope signatures translate
to HTTP-Signatures), not a rewrite. The escape hatch stays open by
construction.

### What we already have that this builds on

- **`origin_server_id`** on every federation-relevant table (per ADR
  0007 + ADR 0011). Every entity has a stable cross-instance
  identity.
- **Content-addressed storage** (ADR 0008). Bytes keyed by SHA-256
  are location-independent. The same storage layer serves bytes
  fetched from a peer the same way it serves local bytes.
- **Capability codes** as dotted-namespace strings. Translate across
  instances cleanly.
- **Audit log infrastructure** (Phase 1.40 / ADR 0033). Federation
  events emit `federation.*` audit category.
- **Job queue** (Phase 1.15.A). Delivery workers ride this.

## Decision

Build an **artist-alley federation protocol**, ActivityPub-shaped,
walled-garden at v1, ground-up in Go using `go-fed/activity` only as
a reference for the spec. The protocol is closed to non-artist-alley
peers at v1; the design preserves the option to open later without
rewrite.

### Protocol shape — ActivityPub-aligned

The data model follows ActivityPub's Actor / Activity / Object /
Collection vocabulary so the mental model is familiar and the future
public-fediverse compatibility option stays open. Departures from
the spec are deliberate and documented.

**Actors.** Every Artist Alley user is an Actor identified by a
URL: `https://studio-a.example/users/alice`. Webfinger-style
discovery is supported (`@alice@studio-a.example` → actor URL) but
not required; the peer registry (below) handles most discovery in
practice.

**Activities.** Activities are emitted from Actors and delivered to
Actor inboxes. Standard activity types we use: `Create`, `Update`,
`Delete`, `Follow`, `Accept`, `Reject`, `Undo`, `Like`, `Announce`
(repost), `Block`.

**Custom activity types** for our domain (artist-alley-only):

- `aa:Share` — explicit grant of access to an object for a paired
  peer (or specific user on a paired peer). Carries object,
  recipient, scope, optional `expires_at`. **Required precondition
  for any object-related activity to flow.**
- `aa:Unshare` — revoke a previous `aa:Share`.
- `aa:Asset` — extends `Document` with technical metadata (color
  profile, EXIF, content hash, file extension, source DCC tool,
  embedded thumbnails).
- `aa:Approve` / `aa:RequestChanges` / `aa:MarkReviewed` —
  federated review actions. Carries the asset reference + reviewer
  identity + comment text.
- `aa:Annotation` — a brush stroke / highlight / text-comment-on-
  region attached to an asset, video timecode, or PDF page coord.
- `aa:WorkflowTransition` — federated workflow state changes.
- `aa:AssetVersion` — version-bumps without resending bytes.
- `aa:Subscribe` — subscribe to a collection / workspace / user's
  output (sender requests inclusion; recipient must grant via
  `aa:Share`).
- `aa:Mention` — explicit mention with cross-instance addressing.

**Objects.** Standard: `Note`, `Image`, `Video`, `Document`,
`Collection`, `OrderedCollection`. Custom: `aa:Asset`,
`aa:Post`, `aa:Workspace`, `aa:BrandKit`.

**Collections.** Actors have `outbox`, `inbox`, `followers`,
`following`, plus artist-alley-specific: `aa:subscriptions`,
`aa:reviews`.

### Serialization — plain JSON, versioned schema

The on-the-wire payload is a plain JSON object with a `@context`
field carrying just the protocol version string:

```json
{
  "@context": "https://artist-alley.org/protocol/v1",
  "type": "aa:Approve",
  "id": "https://studio-a.example/activities/123",
  "actor": "https://studio-a.example/users/alice",
  "published": "2026-06-04T10:00:00Z",
  "object": "https://studio-a.example/assets/abc123",
  "to": ["https://studio-b.example/users/bob"],
  "cc": ["https://studio-a.example/users/alice/followers"],
  "aa:comment": "Approved with minor lighting note.",
  "aa:reviewedAt": "2026-06-04T10:00:00Z",
  "signature": {
    "type": "Ed25519",
    "publicKey": "https://studio-a.example/users/alice#main-key",
    "value": "base64-encoded-signature"
  }
}
```

No JSON-LD context resolution. No `@id` / `@type` aliasing. The
`@context` field is a version marker, not a Linked Data context.
Parser is a strict-typed Go decoder; unknown fields are rejected at
the protocol layer (not silently ignored).

A future public-fediverse compatibility mode would add a
translator that accepts the standard
`"https://www.w3.org/ns/activitystreams"` context and degrades our
custom types to nearest standard equivalents — but that translator
does not ship at v1.

### Authentication — Ed25519 signed envelopes

Every activity carries an embedded `signature` block signed by the
actor's Ed25519 key. The signed payload is the canonicalized JSON
of the activity *excluding* the `signature` field itself, using
RFC-8785 JSON canonicalization.

**Why embedded signatures over HTTP-Signatures.** HTTP-Sig signs
the transport (the HTTP request), not the message. When an activity
is relayed (e.g., a `Boost` propagation), the original signature
doesn't survive the transport hop. Embedded signatures travel with
the message — survives relays, survives storage, survives audit
replay.

**HTTP-Sig still applies at the transport layer** for inbox POST
authentication (every peer signs the HTTP request itself, by
draft-cavage HTTP-Signatures). Two layers of authentication:
the transport layer authenticates "this request really came from
that peer instance"; the embedded signature authenticates "this
activity was emitted by that user."

### Trust model — peer pairing is the channel, not the access grant

This is the load-bearing security property of the protocol.

**Pairing a peer establishes a trusted communication channel —
nothing more.** It does not share posts, collections, workspaces,
brand kits, comments, likes, follows, or any other object. After a
successful pairing, both instances simply *know about* each other
and can authenticate each other's signed requests.

**Every shared object is an explicit, separate opt-in.** To share
a post / collection / workspace / brand kit with a paired peer (or
with a specific user on a paired peer), an authorised local user
takes an explicit "Share" action in the UI. That action emits an
`aa:Share` activity granting access; the recipient peer stores the
grant; subsequent `Create` / `Update` / `Delete` / `Like` /
`Annotation` activities related to that object flow to the
recipient peer.

The mental model is **Slack Connect**, not the open fediverse.
Connecting two workspaces doesn't share channels; each channel is
explicitly shared. Same here: pairing an instance doesn't share
content; each shared object is explicitly granted.

**Trust tiers** describe what the *channel* can carry, not what
content auto-flows:

- `connected` — handshake complete. Activities about explicitly-
  shared objects flow in both directions. No content is shared by
  default. **The standard tier.**
- `directory-listed` — operator additionally opts in to appearing in
  the curated directory (Phase 1.22.G) so other instances can
  discover and request pairing.
- `auto-sync` — opt-in per-peer for instances within a single trust
  domain (e.g., HQ ↔ remote studio under the same corporate roof)
  that want certain object classes to share automatically per a
  saved policy. Never the default. Per-policy granular: "auto-share
  posts I publish to the `brand-bible` collection with HQ" rather
  than blanket auto-share. (Amended 2026-12-24, #1790: a policy may
  cover the whole library, behind the same two opt-ins; see ADR 0111.)

**Encryption tier** is orthogonal to trust tier:

- `plaintext` — plain payloads for public / team-tier content.
- `e2e-encrypted` — NaCl-box envelopes for restricted / embargo-
  tier content (per ADR 0020). Mandatory for restricted content
  going over any peer link the operator has classified as
  untrusted-network.

**Optional curated directory.** An optional artist-alley.org-
hosted directory lists known artist-alley instances that have opted
in (one HTTP endpoint, JSON, signed by the directory server). An
operator can subscribe to the directory to receive *suggestions*
for peers to pair with; they still have to complete the pairing
handshake manually. The directory is not a trust mechanism — it is
a discovery aid.

**Defederation** is a row delete in `federation_peers`. All
`federation_shares` rows targeting that peer cascade-delete; the
peer is sent a final `aa:Unshare` activity for every previously-
shared object so they can purge their local copies. Per-peer mute
/ block tooling at the admin level lives in the Phase 1.20 / 1.21
moderation surface. Per-user block of a remote user is the same
`Block` activity Mastodon ships.

### Opt-in sharing model — `aa:Share` / `aa:Unshare`

Every shareable object class has a "shared with" relationship
maintained in `federation_shares`. The protocol activities that
manage it:

- **`aa:Share`** — grant access to a paired peer (or specific user
  on a paired peer) for a single object. Specifies the object, the
  target peer, the target user (or `null` for "any user on that
  peer"), the scope (`view` / `comment` / `annotate` / `edit`),
  and optional `expires_at`. The recipient peer stores the grant
  and starts accepting related activities.

- **`aa:Unshare`** — revoke a previous `aa:Share`. The recipient
  peer removes the grant and purges any locally cached copies of
  the object. (Amended 2026-11-17, #1571 and #1573: the recipient ends
  the grant it names; nothing already delivered is recalled.)

The originating instance maintains the canonical truth of who has
access. The recipient peer's local cache is best-effort. When the
origin emits an `aa:Update` or `aa:Delete` for a shared object, the
activity is delivered only to peers / users currently on the
`federation_shares` list for that object.

**Inbound activities are filtered against the share list.** A
peer can only send activities about an object if they hold a current
share grant for it. An `aa:Annotation` from Studio B targeting an
asset they were never granted is rejected at the inbox layer.

**Sharing actions are audited.** `federation.share.granted` /
`federation.share.revoked` audit events name the actor, the object,
the recipient peer + user, the scope, and the correlation ID.

**Sharing actions are reversible by both ends.** The originator
revokes via `aa:Unshare`. The recipient can decline (or stop
caching) at their own discretion. Either side can defederate the
whole peer link, which cascades.

**The follow graph is a special case of sharing.** Following a
remote user is an `aa:Share`-style grant *they* give *us* to receive
their `Create` / `Update` / `Like` / `Announce` activities about
their own content. A `Follow` request from a remote user is approved
or denied by the local user (per Phase 1.21 follow controls). No
auto-follow.

### Content-addressed federation — `cas://` URIs

Every reference to asset bytes in a federated activity uses our
content-addressed URI scheme:

```
cas://<sha256>?content-type=image/png&size=12345
```

Resolution rule on the receiving peer:

1. **Check local storage first.** If the SHA-256 is present locally,
   we already have the bytes — use them directly. No transfer.
2. **Check the originating peer's `attributedTo` URL.** Issue a
   signed GET to `{origin}/assets/{hash}/bytes` to fetch the bytes.
3. **Cache the bytes locally** (content-addressed storage means the
   bytes are deduplicated automatically across local + federated
   content).

Across a federation of `N` instances all collaborating on the same
brand kit, the bytes for any single asset transfer at most `N-1`
times — and in practice transfer far fewer times because anyone
who already has the asset for any other reason (private upload,
prior federation, dual-tenancy) skips the fetch.

**This is the single biggest scaling win in the design.** PeerTube
has to move every byte across federation. We don't.

### End-to-end encryption for restricted content

Activities targeting restricted-tier or embargo-tier assets (per
ADR 0020) optionally use a NaCl-box-style encryption envelope:

```json
{
  "@context": "https://artist-alley.org/protocol/v1",
  "type": "aa:Annotation",
  "id": "https://studio-a.example/activities/456",
  "actor": "https://studio-a.example/users/alice",
  "encrypted": {
    "alg": "nacl-box",
    "ephemeralKey": "base64-ephemeral-pubkey",
    "recipients": [
      {
        "actor": "https://studio-b.example/users/bob",
        "ciphertext": "base64-encrypted-payload-for-bob"
      },
      {
        "actor": "https://studio-c.example/users/carol",
        "ciphertext": "base64-encrypted-payload-for-carol"
      }
    ]
  },
  "signature": { ... }
}
```

Only the listed recipient actors can decrypt the payload. The
sender encrypts once per recipient using their published Ed25519
keys (X25519 conversion).

**Sensitivity-tier policy:** restricted and embargo assets use
encrypted envelopes by default when federated; public and team-tier
assets use plain payloads.

### Custom Go package — `internal/federation/`

Built ground-up. `go-fed/activity` consulted only as a reference for
"what does the spec say"; no go-fed source is imported into our
codebase.

```
app/internal/federation/
├── doc.go                  Package overview + protocol spec link
├── envelope.go             Activity envelope + signature verification
├── canonical.go            RFC-8785 JSON canonicalization
├── ed25519.go              Sign / verify primitives
├── vocab.go                Activity + Object Go type registry
├── nacl/                   NaCl-box E2E encryption envelope
├── cas/                    `cas://` URI resolver + remote fetch
├── inbox/                  Inbox endpoint + activity dispatch
├── outbox/                 Outbox + delivery worker (job-queue-backed)
├── peer/                   Peer registry + handshake + trust tiers
├── webfinger/              Webfinger discovery (actor URL resolution)
├── mod/                    Moderation hooks (block lists, rate limits,
│                           content filters, abuse detection)
├── activities/             One file per custom activity type
│   ├── approve.go
│   ├── annotation.go
│   ├── workflow_transition.go
│   ├── asset_version.go
│   └── subscribe.go
└── http_sig.go             draft-cavage HTTP-Signatures for transport
```

No JSON-LD library dependency. JSON parsing via stdlib +
`go-json-experiment/json` for the canonicalization. Ed25519 via
stdlib. NaCl-box via `golang.org/x/crypto/nacl/box`. Net effect:
under 5 dependencies total, all license-clean for our commercial
path.

### Database schema additions (Phase 1.22)

Four new tables. `federation_shares` is the load-bearing access-
control table; nothing flows to a peer without a row here.

```sql
CREATE TABLE federation_peers (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    instance_url             TEXT NOT NULL UNIQUE,
    instance_public_key      TEXT NOT NULL,         -- Ed25519 public key, PEM
    display_name             TEXT NOT NULL,
    trust_tier               TEXT NOT NULL DEFAULT 'connected'
                             CHECK (trust_tier IN ('connected', 'directory-listed', 'auto-sync')),
    encryption_policy        TEXT NOT NULL DEFAULT 'plaintext'
                             CHECK (encryption_policy IN ('plaintext', 'e2e-encrypted')),
    enabled                  BOOLEAN NOT NULL DEFAULT TRUE,
    handshake_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    handshake_by_user_ref    BIGINT NOT NULL,
    last_seen_at             TIMESTAMPTZ NULL,
    notes                    TEXT NULL,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE federation_shares (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    object_kind     TEXT NOT NULL                   -- 'post', 'collection', 'workspace', 'brand_kit', 'asset', 'user'
                    CHECK (object_kind IN ('post', 'collection', 'workspace', 'brand_kit', 'asset', 'user')),
    object_id       UUID NOT NULL,                  -- FK enforced at app layer (varies by object_kind)
    peer_id         UUID NOT NULL REFERENCES federation_peers(id) ON DELETE CASCADE,
    target_user_url TEXT NULL,                      -- specific user on the peer; NULL = any user on that peer
    scope           TEXT NOT NULL DEFAULT 'view'
                    CHECK (scope IN ('view', 'comment', 'annotate', 'edit')),
    granted_by_user_ref BIGINT NOT NULL,
    granted_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NULL,
    revoked_at      TIMESTAMPTZ NULL,
    revoked_by_user_ref BIGINT NULL,
    UNIQUE (object_kind, object_id, peer_id, target_user_url)
);

CREATE INDEX federation_shares_active_idx
    ON federation_shares (object_kind, object_id)
    WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at > NOW());
CREATE INDEX federation_shares_peer_idx
    ON federation_shares (peer_id)
    WHERE revoked_at IS NULL;

CREATE TABLE federation_inbox (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    peer_id         UUID NOT NULL REFERENCES federation_peers(id) ON DELETE CASCADE,
    activity_id     TEXT NOT NULL,                  -- the activity's id field
    activity_type   TEXT NOT NULL,                  -- 'Create', 'aa:Approve', etc.
    actor_url       TEXT NOT NULL,
    received_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    processed_at    TIMESTAMPTZ NULL,
    payload         JSONB NOT NULL,                 -- the full activity
    signature_valid BOOLEAN NOT NULL,
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'processed', 'rejected', 'error')),
    error_message   TEXT NULL,
    UNIQUE (peer_id, activity_id)
);

CREATE TABLE federation_outbox (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    activity_id     TEXT NOT NULL,
    activity_type   TEXT NOT NULL,
    actor_user_ref  BIGINT NOT NULL,
    target_peer_id  UUID NOT NULL REFERENCES federation_peers(id) ON DELETE CASCADE,
    payload         JSONB NOT NULL,
    enqueued_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at         TIMESTAMPTZ NULL,
    status          TEXT NOT NULL DEFAULT 'queued'
                    CHECK (status IN ('queued', 'sent', 'failed', 'cancelled')),
    attempt_count   INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NULL,
    next_attempt_at TIMESTAMPTZ NULL
);

CREATE INDEX federation_inbox_pending_idx ON federation_inbox (peer_id, status) WHERE status = 'pending';
CREATE INDEX federation_outbox_queued_idx ON federation_outbox (status, next_attempt_at) WHERE status = 'queued';
```

Per [ADR 0042](/adr/0042-distributed-catalogs-typed-per-package/), the
catalogue of activity types, trust tiers, and status values lives as
typed Go constants in `internal/federation/` and is mirrored by the
CHECK constraints above.

### HTTP endpoints (Phase 1.22)

- `GET /.well-known/webfinger?resource=acct:alice@studio-a.example`
  — actor URL resolution.
- `GET /.well-known/nodeinfo` — instance metadata (software name,
  version, supported protocols).
- `GET /users/{username}` — Actor JSON.
- `GET /users/{username}/outbox` — Actor outbox (paginated).
- `GET /users/{username}/followers` — Followers collection.
- `GET /users/{username}/following` — Following collection.
- `POST /users/{username}/inbox` — Inbox delivery endpoint.
- `POST /api/v1/federation/peers/handshake`: peer handshake endpoint
  (under the API base; see the 2026-11-17 #1592 amendment).
- `GET /federation/instance` — Instance Actor (for instance-level
  activities like server announcements).
- `GET /assets/{hash}/bytes` — CAS resolution endpoint (signed
  request from a known peer required).
- `GET /federation/directory` (optional) — instance opt-in directory
  listing.
- Admin: `GET/POST/DELETE /admin/federation/peers` — peer management
  surface.

### Audit + observability

- Audit category `federation.*` per ADR 0033 —
  `federation.peer.created`, `federation.peer.defederated`,
  `federation.activity.received`, `federation.activity.rejected`,
  `federation.delivery.success`, `federation.delivery.failed`.
- Metrics under `federation_` prefix per Phase 1.41 —
  `federation_peers_total{tier}`, `federation_activities_received_total{type}`,
  `federation_delivery_duration_seconds{peer}`,
  `federation_signature_verification_failures_total`,
  `federation_cas_dedup_hits_total`,
  `federation_cas_fetch_bytes_total{peer}`.

### Phase 1.22 sub-phase breakdown

- **1.22.A — Protocol library + envelope.** `internal/federation/`
  package with envelope serialization, RFC-8785 canonicalization,
  Ed25519 sign/verify, NaCl-box encryption, vocabulary types,
  HTTP-Sig transport authentication. Pure Go, no HTTP yet. Tests +
  conformance vectors.
- **1.22.B — Peer registry + handshake.** `federation_peers` table,
  handshake protocol, `/admin/federation` admin surface, peer
  enable/disable/defederation. Per-instance allowlist working end
  to end. **No content shared yet — pairing alone is just the
  channel.**
- **1.22.C — `aa:Share` / `aa:Unshare` + the federation access
  control layer.** `federation_shares` table, `aa:Share` and
  `aa:Unshare` activity types, share-action UI surface ("Share with
  peer…" on posts / collections / workspaces / brand kits), inbound
  activity filtering against the share list (any activity targeting
  an object the sending peer does not hold a current share for is
  rejected at the inbox layer with an audit event). This is the
  load-bearing security work — every subsequent sub-phase depends
  on it.
- **1.22.D — Inbox + outbox + delivery worker.** HTTP endpoints,
  inbox dispatch, outbox + job-queue-backed delivery with retry +
  backoff, CAS fetch on inbound activities. Outbox dispatch
  consults `federation_shares` to determine which peers receive
  each activity.
- **1.22.E — Custom activity types.** Wire `Create` (for posts and
  asset publications), `aa:Approve` / `aa:RequestChanges`,
  `aa:Annotation`, `aa:AssetVersion`, `aa:Subscribe`, plus the
  standard `Follow` / `Like` / `Announce` / `Block`. Per-activity
  handler tests against fixture peers.
- **1.22.F — CAS-native federation.** `cas://` URI scheme, dedup
  on inbound asset references, signed CAS fetch endpoint guarded
  by `federation_shares` (a peer can only fetch bytes for objects
  they hold a current share for), cross-instance dedup metrics.
- **1.22.G — Moderation hooks.** Per-peer block lists, content
  filters, rate limits, abuse detection. Integrated with Phase 1.20
  / 1.21 moderation surface.
- **1.22.H — Curated directory (optional).** Hosted directory on
  artist-alley.org, opt-in subscription, signed directory updates.
  Discovery only; pairing still requires explicit handshake.
- **1.22.I — End-to-end encryption.** NaCl-box envelopes for
  restricted / embargo tier activities (per `encryption_policy`
  on `federation_peers`), recipient key distribution via peer
  handshake.
- **1.22.J — Auto-sync policies (deferred).** Per-peer per-policy
  auto-share rules ("auto-share posts I publish to `brand-bible`
  with HQ"). Only for `auto-sync`-tier peers. Deferred until basic
  federation is proven; the manual `aa:Share` flow is the v1
  default. (Replaced 2026-12-24, #1790, by ADR 0111.)

### Transport mechanism

The wire-level question — "how do envelopes physically travel between
peers" — has a specific shape driven by what federation actually is.
Each instance is independently active, peers go offline and come
back asynchronously, and the public-fediverse escape hatch
(Mastodon / PeerTube / Pixelfed all POST to inbox endpoints) is one
of the design commitments this ADR preserves.

#### HTTP POST per envelope is canonical

`POST /federation/inbox` (and `POST /federation/inbox/batch` —
below) is the only canonical delivery transport. Each request
carries one envelope (or a small batch) + the HTTP-Signature
authenticating the sender. Per-envelope auth, queueable at the
sender when the receiver is offline, debuggable with `curl`, and
compatible with the future-public-fediverse translator should we
ever flip that switch.

#### Efficiency comes from HTTP/2 connection reuse, not protocol change

Go's `net/http` client reuses TCP+TLS connections automatically.
With HTTP/2 multiplexing, N parallel POSTs to one peer share one
TLS handshake AND run on the same connection without head-of-line
blocking. The delivery worker raises
`http.Transport.MaxIdleConnsPerHost` to ~10 (default is 2) so the
outbox can saturate a peer's HTTP/2 connection during high-traffic
windows.

HPACK header compression amortises the per-envelope HTTP-Sig +
Digest + Date headers across multiplexed requests. No additional
configuration; HTTP/2 gives this for free.

#### Batched inbox endpoint — `POST /federation/inbox/batch`

A small protocol addition: a peer may submit a JSON array of
envelopes in one POST. The receiver processes them in order,
returning per-envelope status in a structured response
(accepted / replayed / rejected with §12.1 reason per envelope).
The delivery worker groups pending outbox rows targeting the same
peer into one batch (default max 50 envelopes or 1 MB body,
whichever fires first); solo activities still use the per-envelope
endpoint.

Trade-off: per-envelope auth still works (signature on the batch
body covers all envelopes — one verification cost amortised across
the batch). The receiver MUST process all envelopes in batch
order; a malformed envelope mid-batch is rejected individually
without aborting the rest.

#### Why not SSE for federation

Server-Sent Events is single-direction server-pushes-to-client. In
federation every peer is both sender and receiver — symmetric.
Mapping SSE onto this requires every peer to maintain a persistent
outbound SSE connection to every peer it federates with, with
reconnect logic on every drop, ambiguous per-event authentication
(signing the channel rather than each event), and operational
requirement that peers stay continuously online together.

The public fediverse rejected this for the same reasons; HTTP POST
to inbox endpoints is the universal pattern. Adopting SSE for
federation would break the future-compat escape hatch AND
introduce real operational fragility for marginal latency
improvement (which HTTP/2 reuse already covers in the happy path).

#### Where SSE actually fits (adjacent surfaces, not federation)

Server-Sent Events is the right tool for **server-to-many-clients
push within a single trust boundary**. Three places in the project
where it's the canonical transport:

- **Phase 1.18.B-5 — Presentation rooms.** Live presence, cursor
  position, scrub state. Internal to a single instance.
- **`/admin/logs/tail`** (Phase 1.41 observability). Admin live-tail
  of structured logs.
- **In-app notifications** stream (partially shipped via the
  userprefs notification path).

Two **deferred** federation-adjacent uses where SSE could complement
the HTTP POST transport (not replace it):

- **Cross-instance presentation rooms.** Studio A presenting; Studio
  B has remote viewers. Per-tick presentation events (cursor +
  frame + camera matrix) flow over an SSE channel scoped to the
  shared room rather than per-activity POSTs. Activities like
  `aa:Annotation` still POST through the canonical transport;
  ephemeral presence ticks flow via SSE. Future extension of
  Phase 1.18.B-5; not in 1.22.
- **Admin federation activity feed.** Internal SSE stream surfacing
  outbox dispatch + inbox receipt events in real time. Useful for
  the 1.22.D-c admin observability surface.

Both are documented here so the SSE-vs-HTTP-POST decision is on
record + the extensions are reserved.

#### Longer-horizon transport options (not v1, tracked)

- **HTTP/3 / QUIC.** 0-RTT connection re-establishment for known
  peers; better packet-loss recovery. Go's HTTP/3
  (`golang.org/x/net/http3`) is still maturing. When production-
  grade, the federation client can switch with no protocol changes
  — different transport layer, same wire format. Track for ~2027.
- **Brotli body compression** on envelope JSON. Marginal win on
  single envelopes; real win on batched POSTs with repeated
  structure. Low-risk addition when delivery-worker perf becomes
  a concern.

#### Locked-in for 1.22.D

- `POST /federation/inbox` (per envelope) — canonical.
- `POST /federation/inbox/batch` (array of envelopes) — added in
  1.22.D-b alongside the delivery worker; default-on for queues
  with > 1 pending activity per peer.
- HTTP/2 connection reuse via raised `MaxIdleConnsPerHost`.
- No SSE in the federation transport layer at v1; SSE remains the
  canonical transport for the in-instance live surfaces named
  above.

## Consequences

### Positive

- **Federation done right for our domain.** Posts + comments + likes
  + follows + reposts + annotations + reviews all federate
  natively. The product is genuinely multi-studio without operator
  glue.
- **CAS-native federation is the single biggest scaling win in
  the design.** Studio B never re-fetches an asset Studio C already
  has. PeerTube can't do this; we can.
- **Custom activity types ship from day one.** `Approve`,
  `Annotation`, `WorkflowTransition`, `AssetVersion` are all
  native — no `Note`-style fallback gymnastics.
- **Walled garden moderation is operationally tractable.** Per-
  instance allowlist means abuse vectors are limited to peers an
  operator chose to trust. No "the whole fediverse can DM you"
  problem.
- **Opt-in sharing is the load-bearing security property.** Peer
  pairing alone shares nothing. Every object exposed across the
  federation requires an explicit `aa:Share` action. Accidental
  leak is structurally impossible: there is no code path that
  delivers an activity about an object to a peer not on its share
  list. Audit answers "who shared what with whom when" directly
  from `federation_shares`. DSAR propagation has a complete list of
  recipients to notify.
- **End-to-end encryption for restricted content** is possible
  because every peer is us. Public fediverse can't do this.
- **The Go library has under 5 dependencies.** Lean, audit-able,
  no JSON-LD context resolver, no AGPL contamination.
- **Future-compatible escape hatch preserved.** ActivityPub-shaped
  protocol with custom types degrades to standard fediverse with
  a thin translator if we ever open. Cheap to keep that door open
  by being disciplined.
- **Phase 1.22 is now scoped and shippable.** Eight sub-phases,
  each well-bounded, no open research questions.

### Negative

- **Real engineering investment.** Eight sub-phases is months of
  work. Building our own protocol library is meaningful effort —
  even simplified, federation is non-trivial.
- **Walled garden gives up public-fediverse network effects.**
  Artist Alley users can't follow their friends on Mastodon
  natively. We accept this trade-off; the public-fediverse story
  is a future ADR if we want it.
- **Standards-body governance is ours.** ActivityPub conformance
  questions get answered by us, not by the W3C / SocialCG. Our
  `@context` version is our problem.
- **Per-peer key distribution is a real operational concern.** Peer
  key rotation, compromised keys, recovery flows — all need
  thinking through in 1.22.B.
- **CAS fetch authorization needs care.** A peer asking
  `GET /assets/{hash}/bytes` for restricted content requires
  per-activity policy enforcement on each fetch, not just at
  publish time. The handler has to know "is this requesting peer
  on the recipient list of an activity that grants access to
  this hash?"
- **DSAR propagation is a real engineering deliverable, not a
  checkbox.** A user requests deletion → we have to emit
  `Delete` activities to every peer that received the content.
  Walled garden makes this tractable (we know the peers); does
  not make it free.
- **No JSON-LD means harder interop with general-purpose
  ActivityPub tools.** Standard libraries assume JSON-LD context
  resolution. Our serialization works for artist-alley peers but
  rejects standard-fediverse-shaped payloads at the parser.

## Alternatives considered

- **Public-fediverse interop via ActivityPub (Mastodon-shaped).**
  Considered as Option C in the federation-shape discussion. Rejected
  for v1 due to moderation operational cost, compatibility tax, and
  lost design freedom. Documented as a future ADR if the project
  ever pivots.

- **`go-fed/activity` as an embedded dependency.** Considered.
  Rejected because (a) we want custom activity types as first-class
  members, not bolted-on; (b) we want to drop JSON-LD; (c) the
  release pace lags spec evolution; (d) the type-interface model
  forces impedance mismatch against our Postgres schema; (e)
  embedding adds dependency surface for capabilities we don't use.
  `go-fed` remains a reference for "what does the spec say".

- **Matrix (via Dendrite).** Considered as the federation backbone.
  Rejected for the asset / social / moderation layer because (a)
  Matrix's room model is the wrong shape for posts + comments + likes
  + follows; (b) we don't need real-time chat across federation as
  the primary use case; (c) running Matrix infrastructure adds
  operational complexity; (d) Synapse is AGPL (incompatible with our
  commercial model) and Dendrite is less feature-complete. The
  Matrix evaluation may be revisited for the *real-time
  presentation rooms + cross-instance chat* concern in a future
  ADR.

- **Custom protocol from scratch (no ActivityPub shape).** Considered.
  Rejected because the ActivityPub data model is genuinely good for
  our domain — Actor / Activity / Object maps cleanly to user / verb
  / target — and adopting it keeps the public-fediverse compatibility
  escape hatch open at trivial cost.

- **Multi-region Postgres logical replication.** Considered for the
  internal-multi-instance story (clustering, ADR 0007 Option 1).
  This ADR does not preclude it — clustering inside a single
  trust domain can use Postgres replication for the storage layer,
  with this federation protocol layered on top for the cross-tenant
  surface. Specifics in a follow-on ADR if needed.

- **AT Protocol (Bluesky).** Considered. Rejected for v1 because
  AT is heavily oriented toward public-network indexing and
  account-portability scenarios that don't match our walled-garden
  goal. Could be revisited as a bridge if we ever want cross-platform
  syndication.

## Implementation

[Sub-phase breakdown documented in the Decision section, 1.22.A
through 1.22.H.]

Phase 1.22 work lands as one milestone with eight epic issues
(one per sub-phase). The protocol-library work (1.22.A) is the
gating sub-phase; everything else builds on it.

Library implementation tracks the spec in
`docs/spec/federation/v1.md` (to be authored alongside 1.22.A).
The spec doc + this ADR are the references contributors work from.

Per [ADR 0042](/adr/0042-distributed-catalogs-typed-per-package/),
the catalogue meta-index at [`docs/catalogs.md`](../catalogs.md) gets
new entries for federation activity types, trust tiers, inbox/outbox
status codes when 1.22.A lands.

## References

- [ActivityPub W3C Recommendation](https://www.w3.org/TR/activitypub/)
  — the data-model shape we follow.
- [ActivityStreams 2.0 Vocabulary](https://www.w3.org/TR/activitystreams-vocabulary/)
  — the type vocabulary we extend.
- [RFC 8785 — JSON Canonicalization Scheme](https://datatracker.ietf.org/doc/html/rfc8785)
  — canonicalization for the signed-envelope payload.
- [draft-cavage HTTP Signatures](https://datatracker.ietf.org/doc/html/draft-cavage-http-signatures-12)
  — transport-layer authentication.
- [Webfinger RFC 7033](https://datatracker.ietf.org/doc/html/rfc7033)
  — actor URL discovery.
- [NaCl box construction](https://nacl.cr.yp.to/box.html) — E2E
  envelope encryption.
- [PeerTube](https://joinpeertube.org/) — asset-platform precedent
  in the public fediverse.
- [Pixelfed](https://pixelfed.org/) — image-platform precedent in
  the public fediverse.
- [`go-fed/activity`](https://github.com/go-fed/activity) — Go
  ActivityPub library, used as spec reference only.
- ADR 0006 — Go as target backend.
- ADR 0007 — Federation thinking ahead (superseded by this ADR).
- ADR 0008 — Storage architecture (CAS).
- ADR 0011 — Asset entity (`origin_server_id`).
- ADR 0020 — Asset gating & NDA workflow (sensitivity tiers).
- ADR 0024 — Privacy & consent (DSAR propagation).
- ADR 0034 — Capability add-ons (federation is *not* an add-on; in-
  tree core capability).
- ADR 0042 — Distributed catalogs (federation type catalogues live
  in `internal/federation/`).
