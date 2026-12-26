# Changelog

All notable user-facing + wire-format changes to artist-alley.
Format loosely follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/);
versions track the ArchivePub federation spec ([docs/protocol/archivepub.md](docs/protocol/archivepub.md))
where applicable, otherwise note "no-spec-impact."

## [Unreleased]

## [v0.12.1] - 2026-12-26 - Sharing policies

### Added

- **Sharing policies for a peer you trust (#1791, #1793).** An administrator can set a paired peer
  to the `auto-sync` tier and then give it sharing policies on **Admin > Federation > Shares**, in
  the new **Sharing policies** section: the whole library, one team's work, or the assets that match
  a rule (#1792). A policy makes ordinary per-object shares from its creator, one for each object it
  covers, and keeps them current as the library changes: an eligible new asset or post is shared
  without anyone granting it, and one that stops being eligible is withdrawn. Nothing about the
  policy is sent. The peer receives ordinary `aa:Share` and `aa:Unshare` activities, and a change of
  a share's attributes as a new `aa:Share` that supersedes the old one with no gap in the peer's
  access, so a v0.12.0 peer receives them unchanged (ADR 0111). **Two opt-ins:** setting the tier
  needs `system.admin`, and creating, editing or revoking a policy needs the new
  `federation.policies.admin`. No role is granted it directly; the Admin role has it through
  `system.admin`, and giving it to another role is the operator's decision. A fresh
  install, a new pairing and an upgrade share nothing. A policy carries a scope (`view`, `comment`,
  `annotate` or `remix`), an optional expiry, and original files and access copies, each off unless
  turned on. **Never shared by a policy:** restricted and embargoed assets (raising an asset's tier
  withdraws it), posts that are not public, posts that are not published, posts whose tier is
  restricted or embargoed, deleted objects, assets in a terminal workflow state, objects received
  from another instance, and collections. A non-terminal state of any asset workflow domain makes an
  asset eligible, whatever its type (#1813). Two policies of one creator that cover one object make
  one share with the union of their attributes. A manual share from the policy's creator of the same
  object keeps the slot, and a policy never changes a manual share. New grants are paced a page at a
  time, so a whole-library policy does not flood the peer; withdrawals are not paced. A policy is
  suspended, and the shares it alone made are withdrawn, while its peer is not at `auto-sync`, its
  creator has lost the capability or is no longer active, its team is deleted, or a field or state
  its criteria name is deleted; it shares again when the condition clears. While a peer is paused,
  blocked, not connected or without `share-lifecycle-1`, it is held: nothing is sent to it or
  withdrawn from it, and the work waits. The operator guide is
  [Sharing policies](docs/operator/federation-sharing-policies.md).
- **Rules, exclude criteria and the preview (#1792).** A rule policy covers the assets that match
  every one of its includes. A criterion names a custom field and one or more values, or one or more
  workflow states, and the values inside one criterion are alternatives. Any policy can carry
  exclude criteria: an asset that matches any one of them is never shared by that policy. **Preview
  what it would share** counts what a draft would cover today, for assets and for posts, lists the
  first of them, says how many already have a manual share from you to the peer, and whether the
  policy would be active and the peer can receive. It runs in a read-only transaction under the same
  rule the background processor applies (`POST /admin/federation/policies/preview`), and Save is
  offered only after a preview of the current draft. A field or state a criterion names that is
  later deleted suspends the policy, so a deletion never widens what is shared.
- **Exclusions win (#1791, #1793).** Revoking a share that a policy made adds an exclusion to every
  policy it was kept for, so none of them shares that object with the peer again; the confirmation
  says so and names the policies. An administrator can also add an exclusion directly, and remove
  one, which lets the policy share the object again. Revoking a whole policy, a suspension, an expiry
  and a tier rise make no exclusion. The Shares list marks a policy-made share **Via policy**, with a
  link to each policy, and each policy lists its exclusions and every share it made, live and ended,
  with why each ended.
- **A check of a v0.12.1 candidate against a v0.12.0 peer (#1794).**
  `scripts/dogfood/run-mixed-release-policies.sh` builds the committed candidate and pairs it with
  the published v0.12.0 image, pinned by digest, in a disposable pair over verified TLS. It pairs from
  each side, shares through a library policy, a revoke that becomes an exclusion, a scope edit, a
  rule with two includes and an exclude, and two overlapping policies, and checks through the v0.12.0
  instance's own flows what it received, then sends one manual share back. It removes everything it
  created and fails on any residue.

### Fixed

- **The federation admin pages describe sharing policies (#1817).** The Peers page intro and banner
  said content flows only once an administrator shares an object; they now say that pairing alone
  shares nothing, and that content flows through a share or through a sharing policy for an
  `auto-sync` peer. The Shares page intro says so too. A policy's state criterion is named by the
  state's label alone, without the asset type its domain is named after ("Archived", not "Archived
  (Image)"), since a state matches assets of any type (#1813). A policy shows its creator's
  username, not "user 1". The Shares page's peer filter lists a peer as "name (URL)" without an em
  dash, and the page no longer scrolls sideways at 390px: its peer selects and its object ID fields
  are held to the column. French and Spanish follow every changed string.

### Documentation

- **The federation docs no longer call `auto-sync` reserved (#1794).** The ArchivePub overview's
  tier table, sharing model and re-sharing row, and the spec's §1.2, describe sharing policies as
  local to the sending instance, with no wire, member or schema change. The new operator guide
  [Sharing policies](docs/operator/federation-sharing-policies.md) covers the levels, the two opt-ins,
  what a policy never shares, exclusions, the preview, and suspended and held peers.
  [Upgrading federation peers](docs/operator/federation-upgrade.md) says v0.12.0 is released and that
  v0.12.0 and v0.12.1 pair, with the evidence, and no longer says the peer list shows the stored
  capabilities (only **Negotiate again** answers with them).
  [Federation release verification](docs/operator/federation-release-verification.md) is the v0.12.1
  checklist, with sharing policies and the mixed-release check.
- **The API contract says what `POST /assets` does with a workflow state (#1813).** Any existing
  state is stored, unchecked against the asset's type, and an omitted state is left empty.

## [v0.12.0] - 2026-12-24 - Sharing between studios

### Added

- **Paired instances can keep each other's shared work (#1574, #72, #1571, #1583).** v0.12.0
  advertises `share-lifecycle-1`, `conversation-1`, `archival-1`, `original-transfer-1`,
  `asset-metadata-1` and `asset-fields-1` in its normal handshake. A profile is used only where both
  instances' stored lists hold it: a new pairing between two v0.12.0 instances negotiates them, and
  an existing pairing picks them up with **Negotiate again** once both are upgraded (#1574). Grants
  and their ends now reach the peer: a share is sent as an `aa:Share`, and a revocation or an expiry
  as an `aa:Unshare`. The receiving instance keeps its own record of what it was granted and checks
  it before it fetches or shows anything. A peer without `share-lifecycle-1` is sent neither, and
  the skipped delivery is recorded (#1583). When a share of an asset to the peer as a whole grants
  the original file, the origin announces the asset's current sealed version, and then each new one.
  The receiving instance fetches every original file with a signed request, checks its size and
  SHA-256, and only then makes the asset available. Its signed-in users whose grant allows it see it
  under **Received from other studios** on their account. Its operators see every record, in any
  state, and the transfer ledger on **Admin > Federation > Received assets**. **Scope:** only a
  share of an asset to a peer as a whole announces anything; a share to one person on the other
  instance, and a collection share, do not. Only public and team assets are announced (a team asset
  is kept but shown to nobody, because the receiver has no matching team), and restricted and
  embargoed material is never sent this way. Asset announcements are sent unsealed to the peer as a
  whole (spec v1 §17.9, erratum E8); sealed announcements addressed to one recipient are not part of
  this release. Access copies (`derived-transfer-1`, #1597) are implemented but not advertised, so
  only original files move.
- **Four descriptive claims follow a shared asset (#1577).** Under `asset-metadata-1`, with
  `archival-1` and `original-transfer-1`, the origin sends an asset's title, description, rights URI
  and required statement with each announcement, and again whenever an authorized change alters
  them, to every peer that holds a live original-file grant of the asset. The receiving instance
  applies each complete snapshot at once, orders snapshots by their signed time, treats an explicit
  `null` as "no longer supplied", and shows the current claims as the latest received metadata,
  apart from the original record's declared details, which never change. Values are shown as escaped
  text, and the rights URI is never fetched and grants nothing. A value that becomes private or
  ineligible at the origin is never sent; a queued update carrying it is refused whole and a clear
  is sent instead, and nothing is sent once the asset is restricted or embargoed or the grant ends.
  The origin also sends the record of each completed transfer as an `aa:Provenance` event, which the
  receiver keeps as the origin's claim beside its own ledger. **Scope:** `asset-metadata-1` carries
  only these four claims and transfer events: it has no member for custom field values, identifiers
  or other preservation events. Custom field values and the origin's own fixity checks follow under
  `asset-fields-1` (#1776, the next entry); identifiers and other preservation event types are not
  sent. Revocation cannot remove copies a peer already received.
- **Custom field values and the origin's fixity checks follow a shared asset (#1776).** Under
  `asset-fields-1`, with `asset-metadata-1`, `archival-1` and `original-transfer-1`, the origin
  sends the complete set of an asset's values for the fields an operator opted in to share on each
  field's detail page, to every peer that holds a live original-file grant of the asset, and again
  after each change. Asset fields of the text, long text, number, boolean, date, date and time,
  select, multi-select and tree types can be opted in; a reference, rich-text, mirrored or
  collection field cannot, and a value is withheld while its field is retired, gated by a read
  capability or does not apply to the asset. The receiving instance keeps each set as the origin's
  claims. It shows a value, under its own field's name, only after its operator imported that
  field's definition and approved the mapping for that peer from the reviewed import receipt
  (**Admin > Fields > Peer field mappings**), only while its own field still gives the value the
  same meaning, and only to readers who may view the record and that field. A matching field code
  alone maps nothing. A revoked or no longer compatible mapping hides the value again, and operators
  see every claim and why it is or is not shown on the record's claims review. The origin also
  reports its own fixity checks of the original as `aa:Provenance` events, and the received asset's
  **Preservation history** shows what the origin reported apart from what this instance checked
  itself; a reported failure changes nothing checked here. **Scope:** a pairing made before both
  instances supported the profile gains it with **Negotiate again**. Identifiers and other
  preservation event types are not sent, and revocation cannot remove values a peer already
  received.
- **People on a paired instance can annotate a shared image (#1578).** A holder with a grant at
  `annotate` scope can annotate a received public or team image: the whole canvas, or an `xywh=` region inside the
  image's measured size. Time selectors (`t=`) are refused. Each annotation names the exact version
  and original file it was made on (`aa:annotationMedia`), and the origin applies it only while that
  version is the asset's current sealed version with that original, so an annotation is never moved
  onto media its author did not see. It is sent sealed to the asset's own studio only, which keeps it
  apart from its comments and shows it to signed-in readers of the asset's IIIF manifest as one
  commentary annotation page on the canonical canvas, with nothing about the peer, actor or share.
  The author can revise and withdraw their annotation from **My annotations**. API: the
  `Canvas.annotations` page of the authenticated IIIF asset manifest.
- **Conversations on shared posts (#1608).** Under `conversation-1`, a public, published post shared
  with a peer at `view` scope or above reaches it with its title and description, and its revisions
  and retraction follow it. At `comment` scope its comments, replies, their edits and retractions,
  and its likes follow too. People on the receiving instance read it under **Posts shared with
  you**, and can like it, comment, reply to a comment they can see, and edit or withdraw their own
  likes and comments from **My likes** and **My comments**; these go to the post's own studio only.
  A post shared with one named person on the other instance reaches that person only, sealed to
  them, and each named person reads only their own copy. A named person is told once in the app
  about each new comment. On a received asset, people can like it and post a top-level comment, and
  edit or withdraw their own; replies on an asset are refused. **Scope:** no conversation of a shared
  asset is sent or received, and nothing is liked or commented on for other kinds of objects
  (collections, annotations and whiteboards among them). A reply or comment that arrives before what
  it depends on waits for at most 24 hours.
- **Administrators can moderate each peer (#73).** On **Admin > Federation > Peers**, an
  administrator can pause and resume a peer with an optional note, and block it: a block pauses the
  peer until an administrator unblocks it, fails every delivery still queued for it, and marks every
  activity it sent that was accepted but not yet applied as rejected, so none of it is applied after
  an unblock. The **Incoming** settings mute a peer's new social activity, or filter incoming
  content by type (shared posts, comments, likes, annotations, asset versions, or only mature asset
  versions), refused as `peer_muted` or `content_filtered`. They are local: the peer is not told, and
  clearing them replays nothing. People can report a received post or asset they can read, by
  category with an optional note. A report stays on their own instance and is never sent to the
  peer. Only administrators with `system.admin` see the queue, on **Admin > Community & moderation >
  Reports**, where they resolve or dismiss each report once; an Auditor or another read-only role
  cannot list or decide reports. The note is never written to an audit record or a log line. API:
  `PATCH /admin/federation/peers/{id}` with `blocked`, `inbound_muted` and `inbound_filters`;
  `GET /admin/federation/reports` and `POST /admin/federation/reports/{id}/decision`. The operator
  steps are in `docs/operator/federation-moderation.md`.
- **Encryption key rotation between peers (#1581).** Each user's actor document now gives paired peers
  their current encryption key and recent retained versions, and a receiver checks the key ids and versions an encrypted
  activity declares. It opens an activity only with the recipient's key at exactly the version
  named, while that version is current or retained, and only with the one current key it holds for
  the sender, at exactly the declared version. Anything else is refused as `decrypt_failed`, with no
  fallback to plaintext. A rotated key is now retained for 7 days by default (it was 30), set by
  `federation.user_keys.retained_until_days`; a key already retained keeps the window it was given.
  **Scope:** an activity sealed with a sender's earlier key is refused once the receiver holds the
  newer one, and the encrypted path does not teach a receiver a new sender key; decrypting with a
  sender's earlier keys is not part of this release (ADR 0105). The operator guide is
  `docs/operator/federation-key-rotation.md`.
- **v0.12.0 is the minimum release for pairing (#1582).** Both instances of a pairing must run
  v0.12.0 or later. v0.11.1 was tested in both directions and cannot pair with v0.12.0: its offers
  are refused with `legacy_handshake_path`, and it refuses v0.12.0's offers, and the refusal reaches
  the initiating operator's notes with guidance. Earlier releases were not tested. A pairing between
  two different releases at or above v0.12.0 is supported only where there is evidence for that pair.
  The steps are in `docs/operator/federation-upgrade.md`, and the release checks in
  `docs/operator/federation-release-verification.md`.
- **The directories page can suggest a directory (#1520).** An administrator can see a suggested
  directory on **Admin > Federation > Directories** and choose to subscribe to it. Showing the
  suggestion contacts nothing, listing this instance on a directory stays opt-in, and pairing with a
  peer found there is the ordinary handshake, which the other instance must accept. Set
  `AA_FEDERATION_DIRECTORY_SUGGESTED_URL` to suggest another directory, or to an empty value to
  suggest none.
- **A shared asset's mature and AI-provenance flags follow it to the paired instances that hold it
  (#1575).** When the owner changes whether an asset is mature, or what it declares about AI use,
  every paired instance that was sent the asset and still holds a live share of it is told, and shows
  the new flags on the copy it holds. Each change is kept there as its own record, in the order the
  owner made them, whatever order they arrive in, also when one arrives before the version it names;
  a repeated one changes nothing, and none is applied once the owner has withdrawn the asset. Each
  announcement of a version also carries the flags it had when it was made, so a retry never sends
  different ones. **Not covered:** the asset's sensitivity tier is not synchronized (a peer that cannot
  receive encrypted activities could not be told of a raised tier, so none is told), identifiers
  are not sent, and instances whose share has ended are not told; the title, description, rights
  URI and required statement follow under `asset-metadata-1` (#1577, above). This works between
  instances that have both negotiated the `archival-1` and `original-transfer-1` profiles, which
  v0.12.0 advertises.
- **A new version of a shared asset reaches the paired instances that already have it (#1575).** When
  the owner uploads a new version of an asset shared with a paired instance, or a re-rendered copy
  makes a new version, that instance is now told about it at once, under the share it already has,
  with no need to share again. An instance that missed versions is brought up to date in order, so
  the versions it receives always follow on from the one it holds; a version is never announced
  twice, and nothing is announced if saving the version fails. Like receiving assets, this works
  between instances that have both negotiated the `archival-1` and `original-transfer-1` profiles,
  which v0.12.0 advertises. A version replaced
  before it was finished is never sent, nor are its files: the next finished version follows on
  from the one before it, so the version numbers an instance receives skip it. A version can no
  longer be finished once a later one exists, so what each version follows never changes.
- **A paired instance can receive a newer version of an asset it already holds (#1575).** When
  a paired instance announces a new version of an asset this instance received, the new version is
  received alongside the one held: its files are fetched and checked while the current version stays
  visible, and only once every original file has arrived intact, and the share still allows it, does
  it replace the current version, in one step. Earlier versions are kept with their files and
  history, and are visible to operators. A version is accepted only as the successor of the version
  it names, held here at a lower number with no other version held between them (the numbers may
  skip a version the sender never finished); a repeated announcement changes nothing, and a version
  that reuses a known version with different files, skips back to an older version, or contradicts
  the versions held here is refused. A version that arrives before the one it follows waits for it, for up to 24 hours. A
  withdrawal removes every version, and a failed or revoked transfer leaves the current version as
  it was. This works between instances that have both negotiated the `archival-1` and
  `original-transfer-1` profiles, which v0.12.0 advertises. API: the
  `superseded` state in the admin received-asset list.
- **A deleted asset is withdrawn from the instances it was sent to (#1575).** When an asset that
  was announced to a paired instance is deleted, through the delete button or a scheduled delete,
  this instance now tells each instance it was announced to, and no other, that the asset was
  withdrawn. The message names the asset and the last version that instance was actually sent, with
  that version's files and checksums, never a newer version it was not sent, and never the delete
  reason typed here. It is sent even if the share was revoked or expired since, only after that
  instance received the asset's announcement, and still after the deleted asset is purged for good. The receiving instance keeps the
  withdrawal, stops serving the asset at once, releases its own hold on the files, and records a
  `deaccession` event in its transfer ledger. A user who could see the asset there now gets a
  withdrawal notice (`410`) on the asset and its original file instead of an unexplained `404`;
  everyone else gets the same `404` as for an asset that does not exist. A withdrawal that arrives
  before the announcement, or twice, is handled: the asset is never brought back. Restoring the
  asset here does not undo the withdrawal there. Like receiving assets, this works between
  instances that have both negotiated the `archival-1` and `original-transfer-1` profiles, which
  v0.12.0 advertises. API: the `410` answers of
  `GET /federation/received-assets/{id}` and `GET /federation/received-assets/{id}/original`
  (`ReceivedAssetWithdrawal`), and the `withdrawn` state and `deaccession` event in the admin
  received-asset and transfer-event lists.
- **Paired instances can negotiate their capabilities again without re-pairing (#1574).** On
  **Admin > Federation > Peers**, a connected, enabled peer now has **Negotiate again**: it sends
  the peer a fresh signed offer, and both instances record the capabilities they now have in
  common. The pairing stays as it is, with the same key, and so do its shares, grants and
  everything received from it; the page shows what was added or removed. A peer whose key changed
  is refused, a token is recorded only if both instances advertise it, and every attempt is audited
  (`federation.peer.renegotiated`). Until now, the only way for an older pairing to pick up a newly
  supported capability was to remove the peer and pair again, which deleted that data. Nothing
  renegotiates automatically on upgrade. API: `POST /admin/federation/peers/{id}/renegotiate`.
- **The origin side of original-file transfer between instances (#72).** A paired instance can
  request an asset's original file with a signed `GET` or `HEAD` of
  `/federation/assets/{asset_id}/files/original/{sha256}?size=N`. Each request is decided from this
  instance's own records: the signature, the peer, the negotiated profile and the original-file
  permission from #1573. Every refusal about the asset gets the same answer, so the endpoint never
  reveals whether an asset exists. Access copies and previews are refused here; their own transfer
  (#1597) is not advertised in this release. The receiving
  side checks both its own record of grants and the origin, before fetching and before reusing bytes
  it already holds. It refuses redirects, enforces deadlines, verifies the bytes before storing them,
  and re-checks both grants before committing. A crash mid-import is cleaned up safely. The
  receiving instance's record of grants (#1571) and the import that makes a received asset
  available (#1574) are in this release, and v0.12.0 advertises `original-transfer-1` with
  `archival-1` (above). The test script now creates a second database, for a two-instance test
  that runs two real servers on separate databases and storage.
- **Shares can say whether a peer may receive the original file, and the admin share page can
  grant shares (#1573).** A share's scope (view, comment, annotate, remix) says what a peer may do
  with an object; it never meant the peer could have the original file, and now a separate
  permission, `allow_original`, says that. It is off unless set, only for asset and collection
  shares, and refused for restricted and embargoed assets. Every existing share reads off. The
  federation shares page now has a form to grant a share: pick the object, look it up to see its
  title, tier and its own copyright notice and credit fields (shown as typed, for context), pick a
  connected peer, what they can do, an optional recipient and expiry, and the original-file toggle,
  which stays disabled where it is not allowed. The list shows each share's choice. Copyright and
  credit text describes the work and grants nothing; revoking a
  share stops new access and does not recall files a peer already has. A file moves under this
  permission only through the signed fetch of #72, to an instance that negotiated
  `original-transfer-1`, which v0.12.0 advertises (above); the share carries the permission as
  `aa:originalTransfer` only toward such an instance.
  Spec v1 adds §7.5.7 and rewrites §8.5 (a fetch names the asset, never a bare hash); ADR 0043 is
  amended. The share API adds `allow_original` and `GET /admin/federation/shares/grant-context`.

### Fixed

- **IIIF never serves an original file (#1573).** IIIF image requests are answered from the
  configured preview variants. Nothing stopped an operator from naming a variant `original`, the
  storage key of the original file, and IIIF would then have listed and streamed the original at
  its largest size. Such a variant is now ignored by IIIF.
- **A share's private notes no longer reach the peer, and envelopes carry only their defined
  members (#1580).** The sender put an activity's whole local record on the wire, so sharing a post
  with operator notes sent those notes and local ids to the peer, in clear or inside the
  encryption block. Now each activity is sent with exactly the members the protocol defines for it
  (spec v1 §7.5): a like carries none, a comment its text and the comment it replies to, a share or
  unshare the spec's own names. The local record keeps the notes. Activities no receiver applies
  (posts, collections, profiles, direct messages, undo, delete and others) are no longer sent; the
  skip is audited as `activity_not_federated`. On receipt, a member the protocol does not define is
  refused (`unknown_field`), a malformed or repeated one too (new reason `invalid_member`), an
  archival-1 member from a peer without that profile is `profile_not_negotiated`, and a direct
  message or post sent as a `Create` is no longer treated as a comment. Encrypted envelopes are
  checked the same way after decryption, before anything is applied. The two undocumented display
  hints are no longer read. The handshake schema in the API description now lists
  `supported_capabilities`. **Compatibility:** an earlier release receives fewer members from this
  one and still applies likes and comments; envelopes from an earlier release were already refused
  since #1526. Notes an earlier release sent remain wherever the peer stored them.
- **Pairing by URL now works, and only a real acceptance counts (#1592).** The handshake was
  sent to `/federation/peers/handshake` at the root of the peer's URL, a path no build serves,
  and any answer below 400 counted as success. A build that serves the web app answers that path
  with its HTML page and status 200, so "Pair by URL" looked successful while the peer recorded
  nothing; the receiving endpoint also rejected every current envelope's signature. Now both
  envelopes go to `/api/v1/federation/peers/handshake`, the receiver verifies the bytes it was
  sent, and a sender accepts only a `200` JSON acceptance with the right status: an HTML page,
  malformed or oversized JSON, another status code or a redirect is a failure, with the reason in
  the peer's notes. Accepting a request sends the confirmation first and marks the peer connected
  only when the other instance accepts it; otherwise the request stays pending, the admin page
  says why, and Accept can be pressed again. Pairing by URL again re-sends an offer that is still
  pending, so a peer left pending by an earlier release can be retried (or removed and paired
  anew). Repeated and crossing handshakes complete without a second record, and a peer whose key
  differs from the one on record is refused. The signature is checked over the envelope exactly as
  received, and an envelope carrying a member the handshake does not define is refused. An instance
  URL must be a plain `https://host[:port]` origin: one with a user name, query or fragment is
  refused, and a trailing slash no longer creates a second peer. **Compatibility:** pairing by URL needs this fix on
  both instances; pairings made by direct registration are unchanged.

- **Federated activities are now signed and verified per user (#1526).** Every envelope was
  sent with a placeholder signature and received envelopes were checked only for shape, so an
  activity was authenticated per instance, never per user, and a paired instance could send
  activities in the name of a user on another instance. Now every envelope is signed with its
  author's Ed25519 key (after any encryption, so the signature covers what is sent) and is never
  sent if it cannot be signed. Each user's key is created at startup for existing users and on
  first use for new ones. Each instance serves an actor document at `/users/{username}`, only to
  paired peers that sign the request with their instance key; a browser still gets the web app
  there. A receiving instance accepts an envelope only from a user of the instance that sent it,
  fetches that user's key once from the sender's actor document and keeps it, and refuses an
  envelope whose signature is missing, malformed or wrong (`sig_malformed`, `sig_invalid`,
  `unknown_key`, `unknown_actor`); a key it cannot fetch right now is a retryable `503`, never a
  reason to accept unverified. **Compatibility:** an instance on an earlier release stays paired
  (no re-pair needed) but everything it sends is refused with `sig_malformed` until it upgrades.
  A kept signing key is never replaced automatically and signing keys are not rotated, so a user
  whose signing key changes is refused until an operator clears the stored key. Encryption key
  rotation is a separate entry above (#1581).
- **Restricted and embargoed material is no longer federated in plaintext (#1525).** The outbox
  never looked up what it was sending: every outbound activity was treated as `public`, so a post
  carrying a restricted or embargoed asset could reach a peer without encryption support as an
  unencrypted envelope over HTTPS. A post now takes the strictest sensitivity among its attached
  assets (cover and cover thumbnail included), and an asset keeps its own. Restricted and
  embargoed material is sent only encrypted, to a peer that negotiated encryption and whose key is
  known; otherwise nothing is sent, the delivery is marked `refused` and
  `federation.emission.refused` is recorded. A tier that cannot be determined is handled the same
  way, recorded as `unresolved`, and so is a delivery whose encryption fails partway (for example
  an author with no keypair), which used to fall back to plaintext. Public and team material keeps
  its existing behaviour (encrypted when both sides can, plaintext otherwise). The tier is
  checked again just before each delivery is sent and the stricter of the two is used, so an
  asset marked restricted or embargoed while a delivery is still queued is protected, and one
  lowered or detached in that time does not loosen it. Nothing already delivered is recalled.
  Incoming plaintext
  activities about a local post with a restricted or embargoed asset are now rejected with
  `encryption_required`, as they already were for such an asset; collections, workspaces, brand
  kits and users have no sensitivity tier and are not checked. No wire-format change.
- **The federation contract names the share scopes the software uses (#1524).** The normative
  ArchivePub v1 specification listed the fourth share scope as `edit`, while the application,
  its database and its API have always used `remix`. Erratum E7 corrects the specification to
  `view`, `comment`, `annotate`, `remix` and defines them: `remix` lets the recipient reuse
  shared material in its own work on its own instance and never changes the original. Editing
  the original from another instance is not part of v1; `edit` is reserved for that and is now
  refused with a clear error instead of being accepted as anything else. The share check also
  refuses, under every scope, activities that would change the original (an update, delete,
  workflow move, or collection add or remove); that check is not yet called for incoming
  activities, so nothing changes at runtime. ADR 0043 records the decision in a dated
  amendment, and a test now compares the scope list in the specification, the code, the
  database and the API.

- **IIIF manifests report each image's real size (#196).** Every asset manifest gave its canvas a
  fixed 1200x900, whatever the image was, while the same asset's `info.json` reported the true
  size, so viewers such as Mirador squeezed a portrait photo into a landscape frame. The canvas
  and its image now use the pixel dimensions the preview pipeline records (the same pair
  `info.json` serves). An asset with no recorded size, or an unusable one, keeps the 1200x900
  placeholder, and hidden assets still answer `404`. When a size (or any other field value) is
  recorded or changed, each server's cached copy of that asset's manifest is invalidated once the
  committed change's notification reaches it, so later uncached reads show the new size rather
  than a canvas cached before the preview finished or before a re-render.

- **Federation no longer acknowledges activities it does not apply (#1569).** The inbox applies
  only `Like` and comment `Create`, but it answered every other activity type (`Undo`, `Delete`,
  `Update`, `aa:Share`, `aa:Unshare`, `aa:AssetVersion` and the rest) with `202 Accepted` and
  later marked it processed without doing anything, so the sending instance believed it had
  worked. Those types are now refused with the new reason `unsupported_activity`: `422` on
  `POST /federation/inbox`, a `rejected` result in a batch, and the same answer for every
  duplicate delivery. The refused envelope is kept as a rejected inbox row, with the reason
  shown on the admin Inbox page, and is never retried; the sending instance records the delivery
  as failed instead of sent. A type added to the protocol later is refused the same way until
  its handler is written. Rows already waiting in the inbox when you upgrade are rejected the
  same way. A duplicate delivery is never acknowledged unless the activity is actually stored,
  and if the receiving instance cannot store an envelope it answers with a retryable error (a
  whole-batch `503` on the batch endpoint) instead of a final rejection. ArchivePub v1 gains §7.6 (Addition A1), which makes this behaviour the rule for every
  receiver. No new activity types are applied by this change.
- **Activity on public posts no longer stalls federation, and share changes take effect at once
  (#1233).** A like or any other activity on a `public` post made the outbox dispatcher fail with
  `unsupported visibility: "public"` and retry the same batch every 30 seconds, so nothing queued
  behind it was ever sent. A public post now federates exactly like an `explicit-share` post: only
  to peers holding a live share of it, never to every paired peer; with no share it is skipped and
  the queue moves on. The recipient list is also no longer cached, so granting a share reaches the
  next activity, and a revoked or expired share, or a disabled or disconnected peer, stops it,
  without restarting the instance. Before, a revoked peer kept receiving new activity until the
  next restart.
- **A federation share can be granted again as soon as the old one expires (#1586).** An expired
  share kept its slot until the hourly expiry sweep revoked it, so granting the same object to the
  same peer and recipient again answered `409 Conflict` for up to an hour, with an empty share in
  the response. The grant now closes the expired share first, exactly as the sweep would: it
  revokes it locally and records an `aa:Unshare` and a `federation.share.revoked` audit entry
  with reason `expired`. The peer is sent that `aa:Unshare` when it negotiated `share-lifecycle-1`
  (#1571). The grant
  then creates the new share with its own `aa:Share` and audit entry; the old share stays in the
  history, and a share whose expiry was extended in the meantime is left alone.
  A `409` now always returns the live share that conflicts, and never another user's share for the
  same object. Two grants at once produce one share and a `409` naming it. The `aa:Share` activity
  and the `federation.share.granted` audit entry now carry the id the share is actually stored
  under; before, they named an id no share had.

### Documentation

- **The federation contract gains an archival profile; the ArchivePub overview is rewritten
  (#1513).** `docs/spec/federation/v1.md` is now the single normative contract. It adds
  negotiated profiles (§16), the one way to add envelope members without a protocol version bump,
  and the archival profile `archival-1` (§17): per-file SHA-256 fixity with checksum lists,
  immutable versions, PRONOM format identification, rights URIs, persistent identifiers, a Dublin
  Core description, deaccession tombstones, PREMIS preservation events and IIIF-aligned Web
  Annotations. The profile was specified ahead of the code; this release implements and advertises
  it within the limits spec v1 §17.8 lists (#1580, #72, #1574, #1575, #1577, #1578; see the entries
  above). The ArchivePub
  overview drops its draft, JSON-LD and wrong-path text and points to `v1.md`. ADRs 0043, 0053,
  0074 and 0083 are amended, ADR 0101 records preservation history as PREMIS events, and the
  pure validators and 34 conformance vectors under `testdata/conformance/archival-1/` make the
  profile's rules executable. One visible change: the parser now recognises `aa:Provenance`, so
  a receiver answers it with `unsupported_activity` instead of `invalid_type`.

## [v0.11.1] - 2026-11-16 - Public CI datasets on GitHub-hosted runners

### Security

- **Runtime web dependencies resolved past fourteen advisories in five packages.** In the web
  lockfile, `dompurify` moves 3.4.16 to 3.4.18 (one critical, one high and one low advisory), `zod`
  4.6.5 to 4.6.7 (one high), and `vue` with its `@vue/*` packages 3.5.41 to 3.5.45 (one high, in
  `@vue/server-renderer`). `undici` 7.29.1 to 7.30.1 (four high, four medium) and
  `@ai-sdk/provider-utils` 4.0.5 to 4.0.33 (one low) are pinned exactly by the API reference page's
  `@scalar` packages, so `@scalar/api-reference` moves 1.73.1 to 1.75.1, the first release whose
  dependencies carry both fixes; its own dependency tree moves with it. `package.json` is unchanged.
  Development-only advisories are not part of this release.

### Fixed

- **The License page describes community mode as it is.** Without a license file, the admin
  License page told operators they had the full feature set, capped at 15 seats and 20,000
  assets, and could drop in a paid license to upgrade. None of that matched the app: community
  mode applies no seat or asset cap, and the license-gated features listed on the same page (LDAP
  and SAML sign-in, multi-tenant deployments) stay unavailable without a license that includes
  them. The page now says exactly that, and a test holds the sentence to what community mode
  actually does (#1502, PR #1504).

### Internal

- **Image metadata and release announcements tell the truth.** The image description no longer
  advertises a commercial license, which is not offered today, and tagged releases now pin that
  description instead of copying the GitHub repository description. A release started by hand from
  `main` published only `:latest`, because the version tags were read from the branch rather than
  the release tag; it now publishes the same version tags as a tag push. The Discord announcement
  named `:v0.11.0`, a tag that was never published, and now names one the release actually pushed.
  Images already published, including `:0.11.0`, keep their original labels (#1503, PR #1505).

- **CI runs on GitHub-hosted runners against public, pinned datasets.** The sample corpora CI
  seeds from now come from two public dataset repositories, `artist-alley-dataset-site-a` and
  `artist-alley-dataset-site-b`, which hold metadata only. The files are versioned GitHub Release
  payloads (`site_a` `v2026.11.01` and its `v2026.11.01-sm` PR-sized subset, and a new public
  `site_b` `v2026.11.01`, all published as prereleases). CI pins each edition by commit and manifest
  SHA-256 in `seed/contracts/ci-datasets.v1.json` and verifies every file before seeding, so a run
  can be reproduced exactly and an outside contributor can run the same tests without the owner's
  archive. The UI workflows (PR #1533), the site rebuild dispatch (PR #1536), the CI jobs including
  the integration tests, the image builds and the release workflow (PRs #1539 to #1543, with Node 24
  action updates in PRs #1544 and #1545) moved to GitHub-hosted runners, and no workflow job uses a
  self-hosted runner any more. A daily full-corpus check pages through every post and asset of each
  edition as the admin and as seeded users and compares the results with expected sets recorded
  from the database (PRs #1548 and #1550). Future dataset editions name every release asset after
  their site and edition, and the published layout stays byte-compatible (PR #1534). The
  published `v2026.11.01` editions are a provisional prerelease accepted by the owner, not a rights
  clearance: the per-file rights review is not complete (ADR 0100). The demo seed and its Kaggle
  dataset are unchanged (#1514).
- **A malformed link in the documentation can no longer break the docs-site build.** Autolinks that
  MDX cannot parse were replaced, and the docs hazard check now rejects them (#1514, PR #1538).
- **Dependency updates.** Go modules in two minor and patch groups (PRs #1552 and #1553), including
  pdfcpu 0.16, whose PDF metadata call now takes the request's context; the web app's minor and
  patch group (PR #1507); `three` (PR #1531) and `puppeteer` (PRs #1512, #1516 and #1527) in the 3D
  preview worker; `sharp` in the seed scripts (PR #1510); `@playwright/test` in the browser test
  harness (PR #1511); and `fastapi` and `websockets` in two optional local tools (PRs #1528 and
  #1529).

### Documentation

- **Changelog corrections (2026-10-07).** Entries filed under the wrong release now sit under the
  release that shipped them: the post and collection membership privacy fix (#883) moved from
  v0.8.0 to v0.9.0, and eleven sample-library and dataset tooling fixes (PRs #1297, #1299, #1311,
  #1318 and #1327) moved from v0.10.1 to v0.11.0. Three inaccurate v0.5.1 statements are corrected
  (see the note in that section), two security fixes that had no entry are added to v0.6.0 (#476)
  and v0.7.0 (#567), and seven release dates now use the UTC date of the GitHub release. No
  release's contents changed.
- **Licensing documentation describes the current state.** Artist Alley is AGPL-3.0-only and free
  to self-host; commercial licensing and paid tiers are planned but are not currently offered.
- **The federation contract is named.** `federation/v1.md` is identified as the normative
  ArchivePub contract, the legacy overview and encryption examples are labelled historical, and the
  current implementation gaps are written down. ADR 0049's implementation-status record is
  corrected without changing its accepted decision (PR #1521).
- **API and install documentation match the current product.** Endpoint descriptions, install
  guidance and the recorded status of federation, the demo, content access and mature-content
  decisions were corrected; the embedded API description was regenerated with no change to API
  structure or executable code (PR #1523).

## [v0.11.0] - 2026-10-05 - Making and describing work

### Added

- **Advanced Search understands three special verbs.** Typed into the advanced search's query
  (the simple search bar is deliberately unchanged), `!nopreviews` finds files the preview
  pipeline should have rendered but has no usable preview for, so an operator can see at a
  glance what needs attention; `!list<id>,<id>,...` returns exactly the files, posts or
  collections with those ids (up to 50), which is what makes a set of ids shareable as a
  search; and `!lastN`, for example `!last500`, returns the newest N things across whatever
  kinds the search covers, newest first, with every other word and filter in the same query
  narrowing inside that recent set rather than reaching past it. Each verb is a plain
  spelling of the ordinary typed grammar (`preview:missing`, `id:<uuid>`, `last:N`), so it
  composes with every other filter, appears in the suggestion lists beside the query, and can
  be saved and replayed like any other search. A `!last` search pages with its own cursor and
  reports an exact count; a `!last` query cannot be combined with a similar-image search, and
  says so. What a person may see is never widened by a verb: a file whose details are withheld
  from you takes no place in your `!last` window and does not answer `!nopreviews`. (#1173,
  PRs #1443, #1444)
- **Typing a kind of file finds it.** Searching for `ebook`, `video`, `sprite`, `3d`, `pdf`,
  `audio`, `font`, `doc`, `audiobook`, `archive` or `image` in the ordinary search box now finds
  the posts that contain a file of that kind and the files themselves, without anyone having
  written the word into a title, description, tag or field. A post counts as containing a kind
  through any of its files, not only its cover, and swapping the cover or reordering the files
  changes nothing. A kind word ranks below a title, a description or a tag that carries the same
  word. Files a person is not allowed to see contribute nothing to a post's search entry, so a
  kind search cannot reveal that a post holds a restricted file; the structured kind filter keeps
  working exactly as before and remains the way to find a restricted file you are allowed to see
  (#1417, PR #1440).

- **A post can turn comments off.** Whoever can edit a post can now decide whether it takes
  comments, from the post editor or from the create page, where comments stay on unless you say
  otherwise. Turning them off stops new comments and replies on that post; the comments already
  there stay exactly where they are, and the thread says why nothing new can be added. If your
  browser was still showing the composer when the setting changed, the server refuses the comment
  and nothing is added, not even for a moment. Turning comments back on brings the composer and the
  reply buttons back without leaving the page. Whiteboards on the post are not affected. Every post
  that existed before this change has comments on (#1119, PR #1433).

- **Publish later.** You can now schedule one of your own drafts to publish at a time you
  choose, from the post editor or from the create page. The pending time is shown in the post
  editor, where you can cancel it. The schedule is made in your name, and your right to publish is
  checked again when it actually runs, so if that right is taken away in between the post simply
  stays a draft. A post holds one pending schedule at a time; to change the time, cancel it and
  schedule again. If the create page saves your draft but cannot schedule it, you keep exactly one
  draft with no schedule and nothing published, and you can try again from the draft. Publish now
  and Save as draft work exactly as before. Publication happens on the scheduler's next pass,
  usually within a few minutes, not at an exact second (#1119, PR #1431).

- **"Edit post" does something now.** It used to be a placeholder that changed nothing. It now
  opens an editor where you can change a post's title, description, who can see it and its tags,
  choose which of its files is the cover, and set how that cover is framed. If somebody else
  changed the post after you opened it, your save is refused rather than overwriting theirs. You
  can reload to see their version, or keep your edits and save again over it. Saving never
  publishes a draft or takes a published post down; publishing stays a separate step. The
  editor lists the collections you can open that hold the post, tells you how many more hold it
  that you cannot open, and offers to remove it only from the ones you already have the right to
  change. Re-saving a post with the tags it already had used to remove those tags; it no longer
  does (#1119, PR #1429).

- **Finish an upload and the page you were already on catches up by itself.**
  Publishing through the quick upload dialog used to leave the page behind it showing the
  old answer until you reloaded the browser. A collection, the browse feed, a team page, a
  profile and the search results now ask the server for the current answer instead. Your
  place is kept: the order does not change, the list does not jump back to the first page,
  and nothing you were already looking at is shown twice. If a page of results was already
  loading when the upload finished, that page still arrives, once. An upload that failed or
  was refused does not appear as new work. The full create page still takes you to the post
  it made, as it always has (#1407, PR #1427).

- **Drop a 3D model and its texture files together and they arrive as one textured model.**
  Supplying a model alongside the files it references now attaches them automatically, instead of
  leaving you with a pile of unrelated uploads and a warning you could not clear. The model's own
  declared references decide what belongs to it, so a file it never names stays an ordinary upload.
  Where the browser gives us the folder, nested paths such as `textures/foo.png` are kept, so a
  texture matches the path the model actually asks for. When a name really is ambiguous, you are
  asked which model it belongs to rather than having it guessed for you. Attaching a file after the
  upload has finished now genuinely uploads it, and the list of missing files updates on the spot
  without a page reload. The same behaviour is in the upload dialog and on the create page
  (#1408, PR #1425).

- **Change one metadata field across many files at once, from anywhere you can select them.**
  Ticking files or posts anywhere in the app now shows a bar with the count, a way to clear it, and
  a button to edit a field across everything selected. Before, that bar only existed on the browse
  page, so a selection made anywhere else quietly went nowhere. Selecting a post means selecting
  what is inside it: the server works out the real list of files, so two posts sharing a picture
  count that picture once, and the number you are shown is the server's, never the page's guess.
  Nothing is written until you have seen a preview naming exactly which files would change, which
  would not, and which the operation cannot touch and why, and overwriting or removing still asks
  you to type that number first. When the change runs, the result says what actually happened to
  each file rather than just reporting success: a file someone else edited first, or deleted, or
  that you lost permission on, is named. A run that changes nothing is still a real, recorded run
  and is not offered back to you as if it never happened. Your selection stays put throughout
  (#1173, #1119, PR #1421).

- **Change one metadata field across many files at once.** A batch editor can overwrite a field, fill
  in only the ones that are empty, or add and remove keywords, across the files you have selected.
  Nothing is written until you have seen a preview that says exactly which files would change, which
  would not, and which the operation cannot touch and why. Overwriting and removing also ask you to
  type the number of files affected before they run, so a large change cannot happen by a stray
  click. Every batch needs a written reason, and that reason is recorded (#1173, #1119, PR #1404).

- **The batch editor cannot reach further than you can.** It checks, for every file separately, that
  you may edit that file, that you may write that field, and that you may read the value it is about
  to change. A file you cannot edit is listed as such and left alone rather than silently skipped.
  Because it also requires read access, a field whose value is hidden from you cannot be reshaped by
  a batch, which is deliberately stricter than editing one file at a time (#1173, #1119, PR #1404).

- **A preview is used once and cannot be replayed.** Applying a preview spends it, and the change,
  its record, and that spending all commit together, so a lost connection can never cause the same
  batch to run twice. A preview belonging to somebody else is refused in a way that reveals nothing
  about it, including whether it exists (#1173, #1119, PR #1404).

- **A field can now say when it should appear.** An operator can give a metadata field a condition
  naming another field's value, and the field is offered only while that condition holds. Hiding a
  field is composition and nothing else: the stored value is left exactly as it was, nothing is
  written or cleared on your behalf, an unsaved edit is still there if the field comes back, and a
  hidden field never becomes a new thing you must fill in before saving. A condition that cannot be
  worked out, because the field it names is gone or because you are not allowed to see that field's
  value, shows the dependent field rather than hiding it (#1173, #1119, PR #1400).

- **A field's value you are not allowed to read is no longer sent to the browser** on the surfaces
  that compose forms. Deciding whether to draw a control now asks the server what this person may
  actually read on this record, including permissions granted only within a team, and the protected
  value itself never leaves the server. The same read used by the file page gained the per-field
  permission check the collection page already had (#1173, PR #1400).

- **Edit tabs work.** A field's tab, which operators have been able to set since the field settings
  landed, now actually groups the form: on the file edit page, in the collection dialog and on the
  create page. Fields with no tab keep their own tab and it opens first, so nothing an operator
  never assigned can disappear. The tabs stay put while you work, so a tab whose fields are all
  currently hidden keeps its place rather than vanishing under your cursor, and your unsaved edits
  in one tab survive a trip to another (#1173, #1119, PR #1400).

- **The create page keeps its shape.** Fields stay grouped under the file type they belong to, then
  by tab, then by the operator's own grouping, and two file types that happen to use the same tab
  name keep their fields apart (#1119, PR #1400).

- **Conditions are configurable, and configuring them cannot lose what you typed.** The field
  settings page can add, replace and clear a field's conditions, one control per condition, so a
  condition whose value runs over more than one line stays one condition instead of quietly becoming
  two. Configuration that could never work is refused when you save it with a sentence saying why,
  including a condition that points at itself, a loop between fields, and a pair of fields that can
  never appear on the same record (#1173, PR #1400).

- **Your own metadata fields are now editable on a file.** The file edit page grew a section for
  every field an operator configured for that file's type, so a value you could set at upload and
  then never touch again is finally reachable. Title and description keep their own boxes at the
  top of the page rather than appearing a second time in the list. Fields an operator has retired
  but not removed still appear while they hold a value, so nothing quietly drops out of view
  (#1119, #1173, PR #1394).

- **A field an operator marked read-only now shows why it cannot be edited**, with its value still
  in plain sight rather than hidden, and a field carrying a required pattern now shows the pattern
  alongside its help text. Both reach the file edit page, the collection dialog and the create page
  together, because they all use the same control (#1173, PR #1394).

- **An optional value can be removed again.** Emptying a field's control and saving now clears the
  stored value instead of failing with a save error, on both the file edit page and the collection
  dialog. A yes/no field grew a blank choice, so "not answered" is finally different from "no": a
  stored "no" stays a real answer, and clearing the field removes it altogether (#1119, PR #1394).

- **Two people editing the same file no longer overwrite each other silently.** Each field value
  now carries its own version, so a save refuses when someone else has changed *that field* since
  you loaded it, tells you what it now says, and keeps what you typed so you can decide. Changing a
  neighbouring field does not get in your way, and where several fields are saved at once the ones
  that succeeded stay saved while only the conflicting one asks for attention (#1173, PR #1394).

- **A field marked required now actually is one.** Setting it to nothing, or clearing it, is
  refused on files and on collections alike, where before the rule reached only the title and
  description mirrors and did nothing on every other field. A rich-text field counts as empty when
  it holds no visible words, so formatting left behind by an empty editor no longer passes as a
  value. Collections still require their fields at creation exactly as before, and putting a file
  in still requires nothing at all (#1389, PR #1394).

- **The sample library now carries every kind of AI declaration**, including "assisted" and an
  explicit "no AI", so each one can be seen rather than only tested (#1290, PR #1297).

- **Work made with AI now says so.** An asset whose maker declared it AI-generated or AI-assisted
  carries a small purple marker — in the asset viewer, and on cards in the browse feed. The two
  declarations look different from each other, and an asset whose maker said nothing shows nothing
  at all: silence is not a claim that no AI was involved. In the default grid view the marker
  appears with the rest of the card's overlay, on hover or keyboard focus (#1243, PR #1289).

- **Editing a collection is one place now.** Its name, description, who can see it, its custom
  fields and both of its cover pictures all live in a single dialog with a single Save — no more
  stepping between pages, and no separate "Set cover" menu item that opened the same dialog
  somewhere else. The dialog also sizes itself to what it is showing, so a collection with few
  pictures to choose from no longer leaves a large empty area (#1264, #1220, PR #1286).

- **The demo library now contains work that is honestly labelled as AI-made.** Forty-five images
  generated in-house — four for each team, in forty-five different styles — carry a maker's
  declaration saying so, which is what lets the "hide AI-made work" switch actually demonstrate the
  rule it implements: purely-AI work disappears, and a piece that mixes AI with human work stays
  (#1260, PR #1273).

- **You can see where one of your files ended up.** A file's ⋯ menu gains "Where this is used",
  which lists the posts it appears in — including posts by other people, which the shared-library
  side of this product makes ordinary. Posts you cannot open are not listed; instead you get a
  count and a plain sentence saying so, because the number is the whole disclosure and a title or
  a link would give away what the post is. A file in no posts says so and reminds you it stays in
  your library until you put it in one (#1237, PR #1258).

- **Publishing a post can now be scheduled** (groundwork). An administrator-scheduled action can
  publish — or unpublish — a post at a future time, going through the same path as pressing the
  button: the post becomes visible and its federation announcement goes out together, as one act.
  Scheduling anything the system cannot actually run is refused *when you schedule it*, with a
  clear error, instead of quietly failing weeks later. The artist-facing "publish at..." control
  arrives with the create-page work; this makes it possible (#1238, PR #1256).

- **You can hide AI-made work while you browse.** The type-filter menu on the browse wall gains a
  "Hide AI-made work" switch. It hides only work that is *entirely* AI-generated — a piece that
  used AI along the way and was finished by hand stays visible, and so does anything with no
  declaration at all, because not knowing must never hide someone's work. The choice sticks across
  reloads on that browser, applies with the same Apply button as the type filters, and the closed
  button shows a marker so you can tell the wall is being thinned without opening the menu
  (#1251, #1242's dimension, PR #1254).

- **Hiding AI work now keeps the mixed pieces.** Choosing to hide AI-created work excludes only
  posts where *everything* is declared AI-generated. A piece that used AI for part of the process —
  an early idea, an upscale — and was finished by hand still shows, because excluding it for one
  file's declaration would punish the artist for being honest. Work with no declaration at all is
  never hidden: not knowing must not hide someone's work (#1242, PR #1250).

- **Advanced search can ask for more than exact matches.** Fields can now be searched for words
  they contain and for dates between two points, instead of only exact equality — so "title
  contains sunset" and "captured between March and June" are expressible at last. The page also
  groups fields by the kind of work you pick, and shows a running count of how many results your
  search will return before you run it (#1165, #1197, #1173 in part, PR #1244).

- **A page for making a post.** Uploading used to be a modal that asked for a fixed handful of
  fields and published the moment you submitted. There is now a full page for it, where the only
  thing required is the files — a title, a description, categories, tags, a cover and an album are
  all offered and none are asked for. Fields an operator has hidden from the upload form no longer
  appear on it, which is the first time that setting has had any effect. The quick modal is still
  there for a fast drop (#1119 in part, PR #1239).
- **Say whether AI was involved, in your own words.** A work can now carry one of three
  statements — no AI, AI-assisted, or AI-generated — chosen once at upload. Nothing is
  pre-selected, and leaving it alone is deliberately *not* the same as declaring no AI was used:
  work uploaded before this existed carries no statement at all, and the system will never write a
  disclaimer on an artist's behalf. It is a statement about the work, not a restriction on it —
  nothing is hidden from anyone (#1167, PR #1239).
- **A model that needs its textures now says so.** Uploading a 3D model that references external
  texture files used to render grey with no explanation, which read as a broken viewer rather than
  a missing file. The upload surface now names the files the model is asking for (#754, PR #1239).

- **Posts have drafts, and publishing is something you do.** A post now starts as a draft that
  only its author can see, and becomes visible when they publish it — an explicit act rather than
  a side effect of uploading. Publishing can be undone: an unpublished post returns to draft
  rather than being deleted. Existing posts were all published on upgrade, so nothing already
  visible disappears (#1161, PR #1231).
- **An asset can tell you where it ended up.** The owner of a file can ask which posts it appears
  in, including posts written by other people — the ordinary case in a shared team library. Posts
  they may read arrive whole; the rest are summarised as a count with no other detail, so the
  answer never becomes a way to learn about posts they cannot see. Only the file's owner and
  administrators may ask. This is currently available through the API only; the asset menu entry
  is still to come (#1161, PR #1232, UI tracked in #1237).

- **A field can say where it appears.** Operators can now keep a field off the advanced search
  page or the upload form, and give it an edit tab, instead of every field showing everywhere —
  which matters the moment a catalogue has more than a handful. Nothing changes for existing
  installs: a field that has never been configured appears exactly where it did before, and
  hiding a field from a form does not stop its values being indexed or searched (#1173 in part,
  PR #1230).
- **Metadata vocabularies scale and stay tidy.** A field's values can now be searched on the
  server instead of every list being sent to the browser whole — on a 2,500-term field a search
  returns fifty matches in about six milliseconds and roughly a twenty-sixth of the data. Who may
  invent a new term is now a permission, so an instance can let everyone extend a vocabulary or
  keep that to librarians. And vocabularies can be tidied: one term can redirect to another, and
  merging two leaves a permanent marker so the old name keeps resolving instead of vanishing
  (#789, PR #1228).

- **Search results now load as you scroll.** Reaching the end of `/search` used to mean clicking
  "Load more" for every page, while the browse wall had pulled the next page in automatically for
  some time. Both surfaces now share one paging mechanism, and the amount fetched ahead is measured
  against the actual scrolling area rather than a fixed guess (#1354, PR #1355).

- **A post's cover picture keeps its focal point.** Choosing which part of a wide or tall image
  shows in a card is now saved with the post, so the framing survives a reload and follows the
  picture wherever the card is drawn (#1210, PR #1332).

- **Search results can be paged all the way through.** A search that reported hundreds of matches
  would stop handing out results after a fixed number of pages, and raising the page size only
  moved the ceiling rather than removing it. The full set is now reachable, in the same order, with
  no repeated or skipped results (#1356, PR #1366).

- **A saved search now keeps the filters you had on screen.** Narrowing a search by file type,
  tag, owner, sensitivity, kind or a metadata field and then saving it used to store only the words
  you typed, so the saved copy quietly matched more than the search you saved and the digest it
  emailed you contained work your own search had excluded. The whole query is now stored, including
  every active filter. Selecting two values of one filter keeps both rather than only the last, and
  a filter on a metadata field survives too, which was not previously possible at all (#1368,
  PR #1370).

- **An operator can now say what a metadata value must look like, and who may write one.** A field's
  settings gain three controls that were previously unreachable. **Read-only** stops people editing a
  field's values by hand while the system keeps filling it, which is what you want for something a
  machine owns. A **pattern** can require text to match a set shape before it will save, on plain and
  long text fields, enforced by the server whenever a person supplies or edits the value. Values the
  system fills in for you, from an upload default or read out of the file itself, are deliberately
  left alone, and nothing already stored is rewritten when a pattern is set. And the switch for
  **whether a field's text feeds the search index** now has a control at all: it was settable through
  the API and appeared on no screen, so nobody could reach it. That switch governs the index only, and
  filtering by that field directly keeps working either way.

  Title and description are left out of the two new settings on purpose. They are mirrors of the work's
  own title and description, which can also be edited from the work itself, and a rule that only one of
  those two routes obeyed would be worse than no rule.

  A field's description is now shown as guidance beside the box when you fill it in, instead of living
  only in the admin screens (#1173 in part, PR #1388).

- **Advanced search can narrow by contributor, file type, file size and pixel dimensions.** The
  advanced page gains controls for the person whose work you want, the kind of file, how large it
  is, and how many pixels across or tall it is. The contributor box can be left empty to browse
  everyone with work in the current search rather than only the most frequent few, and picking one
  person never hides the others. File sizes are entered in KB, MB or GB and converted exactly, so a
  bound means the byte count you asked for. A "files with no workflow state" option sits alongside
  the per-kind state choices and applies to the whole search, because having no state is not a
  property of one kind of file. These filters narrow a search to files, which the page now says in
  as many words, and the words box keeps being the one place free text is typed (#1173 in part,
  PR #1383).

- **A metadata field can now be filtered on even when its values are kept out of the text index.**
  Whether a field's text feeds the full-text index and whether you can filter on it directly were
  the same setting by accident, so filtering by pixel width returned nothing at all: the values
  were deliberately kept out of the index, which silently switched the filter off too. Those are
  separate questions now. Who may read a field, and whether the field is still in use, gate it
  exactly as before. ⚠️ A saved or scheduled search that named such a field and had been quietly
  returning nothing will start returning the matches it always described, including the emailed
  digests built from one (#1173 in part, PR #1383).

- **Search can filter files by their workflow state.** A search can now narrow to files sitting in
  a given state, such as draft, awaiting review, published or archived, and choosing more than one
  state returns the files in any of them rather than none at all. A "no workflow state" option
  finds files that have never been given one. A state is named by where it belongs and what it is
  called rather than by an internal row number, so a saved search keeps meaning the same thing
  after states are edited and when it travels to another instance, and it survives being saved and
  replayed like any other filter. Posts and collections are not filtered this way: an unpublished
  post is already kept off every shared surface including search, and collections carry no workflow
  state at all, so a search with a workflow-state filter active returns files only (#1173 in part,
  PR #1376).

- **Search can filter by size and by numeric metadata, not just by dates.** A range on a number,
  such as a polygon count or a pixel dimension, now works the way a date range always has, and
  files can be filtered by how large they are. Giving both a lower and an upper bound narrows to
  the overlap rather than widening to everything that has a value, which is what the previous
  grouping would have done. Size filtering applies to files, so a search mixing files with posts
  and collections returns only the files once a size bound is active, and these filters survive
  being saved and replayed like any other (#1173 in part, PR #1373).

### Changed

- **Development only: the browse-and-search test that backs out of a kind chip now picks a search term
  it can actually test.** It used to take a word off a post title, so when that word matched posts
  only, narrowing to posts changed nothing and the test failed before it reached the step it guards.
  It now confirms the term returns both a post and an asset or collection. No effect on the running
  product (#1483).

- **Collections hold posts, not loose files.** Dropping a file into a collection used to publish
  it there with no title and no framing, and no moment where the artist decided it was ready.
  Uploading into a collection now composes a post, and the two endpoints that could pin a bare
  file into a collection are gone. Files already pinned this way are left alone rather than being
  turned into posts — an automatically generated post is a publication nobody authored, with a
  title nobody wrote (#1161, PR #1232).

- **The viewer no longer comes up blank when a browser blocks site data.** Reading a saved
  preference could throw rather than simply return nothing, which took out the whole viewer shell
  before it drew. Preferences now fall back to their defaults: the controls work for the session
  and just forget (#1255, PR #1289).

- **Keyboard focus stays inside an open dialog.** Pressing Tab used to walk out of a dialog and
  into the page behind it, which was both disorienting and a false promise to screen readers.
  Focus now cycles within the dialog, backwards as well as forwards, and follows the topmost one
  when dialogs are stacked (#1269, PR #1286).

- **Rebuilding the demo data no longer strips the administrator's access.** Resetting and
  re-seeding an instance left the admin account able to sign in but holding no permissions at all,
  until the app was restarted. It now comes back usable immediately (#1274, PR #1284).

- **A first-boot message could name a password that was never set.** When the server repaired an
  existing administrator's missing role, it announced a freshly generated password it had not
  applied — and on installations that keep the generated password in a file, overwrote the real one
  with it. It now says plainly that the password is unchanged (#1274, PR #1284).

- **Development only — the test suite stopped re-creating what the seed should own.** The dogfood
  fixtures are now seeded rather than made on first run, so a freshly built database no longer
  drifts. No effect on the running product (#1270, PR #1273).

- **Editing a collection no longer loses the change you just made.** Opening the edit dialog
  started a background load, and when it finished the form quietly reset to the stored values — so
  a curator who set a collection to Org-only and pressed Save could store the old setting instead,
  while the dialog reported success. **Making a collection *more* private was affected the same
  way**, which is why this is worth calling out: the restriction could silently fail to stick. The
  same reset also defeated the check that catches two people editing at once (#1262, PR #1268).

- **The page behind a dialog no longer scrolls when you use the mouse wheel.** Every dialog in the
  app is affected; the page keeps its place when the dialog closes, and scrolling inside a dialog
  still works (#1223, PR #1268).

- **Development only — the test suite stopped miscounting its own cleanup.** The dogfood suite's
  corpus check counted deleted rows as leaks, because deleting through the API marks a row deleted
  rather than removing it. Four of the five tables it watched were already clean; three specs that
  genuinely left rows behind are fixed. No effect on the running product (#1247, PR #1261).

- **A collection's tile now shows what the collection actually contains.** The mosaic a collection
  falls back to, and the item count on its featured tile, were both composed partly from loose
  files that stopped being members of anything visible when collections became post-only. On the
  seeded library the counts were more than double the real ones. A collection with nothing in it
  now shows its empty state rather than a picture of things you cannot find inside (#1236, PR #1258).

- **"Posts you cannot open" no longer counts posts you simply weren't sent.** The
  where-is-this-used count is capped at 200 listed posts, and everything past the cap had been
  folded into the withheld number — so a heavily used file could report posts as hidden from you
  when they were not (#1237, PR #1258).

- **The quick-upload dialog no longer shows a blank visibility choice.** It offered three options
  while defaulting to a fourth, so the control rendered empty and the form posted a tier it never
  showed you — on the field that decides who can see the work. It now presents the same four
  choices as the full create page, with the real default selected (#1240, PR #1256).

- **Browsers set to block site data no longer get an empty browse page.** Reading a remembered
  setting could throw in that configuration, and it happened while the page was starting up — so
  nothing rendered at all. The browse page's settings reads are now guarded; a wider sweep of the
  remaining settings is tracked separately (#1255 filed, fixed for browse in PR #1254).

- **Picking a tag suggestion now finds what the tag counts.** The search box could suggest a tag
  and then find nothing when you picked it, because the pick ran as ordinary text — and many tags
  exist only as labels, not as words in any description. A picked tag now applies the real tag
  filter, so choosing "open-licence" returns exactly the items the sidebar says carry it. Tag
  suggestions also cover tags on individual files now, not only tags on posts — gated so a tag you
  could only learn from something unreadable is never offered (#1077, PR #1253).

- **Adding a second filter to an advanced search no longer widens the results.** Two filters on
  different fields were being combined as "either" instead of "both", so narrowing a search made it
  return *more* — 907 matches for one filter and 596 for another gave 1,191 together, when the
  honest answer was 312. Date ranges were hit hardest, since a range is two conditions on one
  field: a June range returned 74 results instead of 6 (#1165, PR #1244).

- **Marking an upload as mature could be silently dropped.** Two separate paths lost the setting:
  the create response never carried it back, and ticking the box *after* the file had been added
  came too late, because the upload starts as soon as a file is dropped (PR #1239).

- **A wrong API address now says so instead of returning the web page.** In released builds, any
  mistyped, removed or not-yet-shipped API address answered "200 OK" with the site's HTML in the
  body, so a program calling it could not tell a missing endpoint from a working one. It now
  answers a proper 404. This only ever affected released builds, which is why it survived so long
  — development builds already answered correctly, so the two disagreed (#1161, PR #1232).

- **Turning off a field's searchability now takes effect.** The setting was honoured when values
  were written but never re-applied when the setting itself changed, so unticking the box left
  everything already indexed still answering searches (#1016, PR #1228).
- **Contributor-facing links and setup script corrected.** The repository move left old GitHub
  URLs in the contributing guide and issue templates, and the bootstrap script still provisioned
  a database and language stack this project no longer uses (#1093, #996, PR #1226).

- **The browse filter menu's "Hide" section is now a "Content" category.** AI-made work and mature
  content sit as ordinary rows alongside everything else, and a ticked box means show rather than
  hide, which is what every other row in the menu already meant. Where an instance does not permit
  mature content, the row is absent rather than shown disabled (#1292, PR #1343).

- **Moderators can filter mature content they never opted into.** An administrator is shown mature
  work so they can moderate it, but until now was offered no way to leave it out of a view. The
  filter row now appears for anyone who can actually receive those rows, not only for those who
  opted in, and for a moderator who never opted in it starts switched on. Turning it off grants
  nothing and turning it on revokes nothing: it only narrows what a given view shows (#1345,
  PR #1355).

- **Refining a search no longer strands you mid-list.** Changing a query used to replace every
  result while leaving the page scrolled where it was, which could drop you at the bottom of a
  shorter list. The results now return to their first row while the search field and filters stay
  put, and going back to a previous search still restores where you were (#1298, PR #1355).

- **Changing a cover picture no longer keeps the old framing.** Swapping the image left the
  previously saved focal point in place, so the crop pointed at part of a picture that was no
  longer there (#1333, PR #1337).

- **The interface calls the product Artist Alley.** Four strings used the repository slug as
  though it were the name, and the README never used the name at all (#1326, PR #1337).

- **Live interface copy reads more plainly.** 143 strings, including empty states and error
  messages, carried punctuation that made them read as machine-written (#1307, PR #1337).

- **The cover picker's warning tells the truth.** Whether an image is visible to signed-out
  visitors is now reported by the server rather than guessed by the browser, so the warning shown
  when picking a cover reflects what people will actually see (#1209, PR #1332).

### Internal

- **Rebuilding the sample library can no longer throw away hand-made edits without saying so.**
  A regeneration used to skip any curated post it could not find, print a truncated list of
  warnings, and report success. On a full rebuild that quietly discarded 200 of 841 edited posts.
  It now stops before writing anything and says how many it could not place. The separate warning
  about a post whose contents have shifted since it was edited stays a warning, because that one
  needs a person to look rather than a run to fail (#1324, PR #1327).

- **Re-running the sample data loader now says what it left alone.** It could always add new
  records and never correct an existing one, and it reported the same clean result either way, so
  reloading to pick up a corrected catalogue looked like it had worked when it had not. It now
  counts and names the records whose stored values disagree with the catalogue, and points at the
  full reset that actually applies them. It still changes nothing on its own and an interrupted
  load can still be resumed safely, which is what the old behaviour was protecting (#1320,
  PR #1327).

- **The hand-made edits to the sample library are now part of the build.** Someone had gone
  through the published feed by hand and chosen better dates, better orderings and better titles
  for it, and none of that lived anywhere the build could see: the next regeneration would have
  thrown all of it away. Those 1,513 choices across 841 posts are now recorded as data the build
  applies, so the feed keeps the shape a person gave it (#1309, PR #1318).

- **The pre-publish check can now tell a wrong measurement from a deliberate edit.** It used to
  treat every disagreement between the repository and the published archive as an edit and let it
  through, which is right for a title someone changed and wrong for a file size that has simply
  gone stale. It now decides by where the file came from: where the published copy is the only
  record of the bytes, a disagreeing repository is refused; where the file was copied from a source
  the repository is built against, the disagreement is reported as a publish that has fallen behind
  (#1312, PR #1318).

- **The second sample site was missing catalogue detail the published copy already had.** 6,806
  values across all 1,306 of its records existed only in the published archive, and a rebuild would
  have stripped every one. They are restored, and the check above is what would now stop it
  (#1313, PR #1318).

- **The sample library's post titles read like a person wrote them.** They used to end with a
  machine-written tally, "Project Heroes polish week, 9 assets across 1 team(s)", which was long,
  repeated a count already shown on the card, and left an unresolved "(s)" in plain sight. Titles
  that would otherwise have become identical are now numbered instead (#1306, PR #1311).
- **The catalogue no longer overstates what the dataset contains.** Twelve records claimed sizes
  their files do not have, 2.7 GB of overstatement in total, and a rebuild would have copied those
  claims over the accurate published copy. The claims are re-measured from the files themselves, and
  a re-download can no longer quietly substitute a full-length original for the short clip the
  dataset actually ships (#1301, #1302, #1303, PR #1311).

- **The dataset's pre-publish check can no longer pass a stale catalogue.** One of its own steps was
  invisible to it, because that step reported how many records it looked at rather than how many it
  changed, so a catalogue with outdated file sizes was reported as ready to publish. The check now
  sees every step, and names the ones that actually found something (#1295, PR #1299).
- **The catalogue's recorded file sizes now match the files themselves.** They had drifted from the
  images they describe across four profiles; all 1,244 were re-measured from the source rather than
  copied from anywhere downstream (#1294, PR #1299).

- **The dataset build can no longer quietly undo published work.** Rebuilding the archive used to
  copy the repository's copy of the catalogue over the published one, with nothing comparing the
  two first, which would have removed one asset outright and stripped catalogue details from
  nearly two thousand more. The build now refuses to overwrite a published archive that holds
  content the repository does not, and the repository's copy has been brought back up to date
  (#1275, PR #1297).
- **The fixture cleanup tool runs again.** It had been refusing to delete anything after any test
  run, because one test attached test-shaped posts to a real contributor and the tool correctly
  would not guess. The refusal was right and is unchanged; it now names the rows it is refusing
  over, and the test no longer creates them (#1276, PR #1297).

- **The published sample library's site_a now carries the corrected catalogue.** On 2026-10-03 the
  owner-run republish replaced the published site_a with a staged copy built from the frozen
  pre-operation snapshot, the committed profiles and the archive contract: 2,006 assets and 863 posts,
  the corrected titles and dates, the retired duplicate removed, and the two authored plates installed.
  The swap was one scripted rename pair. Before it, the staged copy was checked byte for byte against an
  independently rebuilt expected tree, seeded and verified, and rehearsed against `main`'s nightly and
  `dev`'s UI suites; after it, the published site_a passed the full verification again, read the same
  through every client path, and seeded cleanly. site_b, the private federation fixture, was not
  changed. The previous site_a is kept, unchanged, as the rollback copy until the later publication
  cutoff. Nothing was published to Kaggle, and no version bump, licensing audit, release merge or tag
  has happened (#1319).

- **Republishing the sample library can no longer swap a trimmed video for its full-length download.**
  The copier that stages the published library decided whether a file was already in place by comparing
  it with its source copy, never with the size the library records. On 2026-09-28 that replaced four
  correctly trimmed site_a videos in staging with the larger downloads in the local cache, and the staging
  check caught it before anything was published. The copier now checks `internet`, `hq` and `pack` files
  against the record's size, by who is authoritative for each: a downloaded video already at its recorded
  size is kept, `hq` and `pack` files never vouch for themselves (a record that disagrees with its source
  fails the run, and a missing `pack` file is recovered only through the hash-checked download), and a
  record with no size fails. Every file it would copy, keep, re-download or refuse is now named in the
  output, the same in a dry run as in a real run, so the copy set can be checked before anything is
  written. ADR 0097 records the rule (#1474, PR #1476).

- **The sample library's site_a feed keeps seven hand-made dates the republish would have reverted.**
  The 2026-08-27 recovery of the hand-curated feed missed seven `updated_at` values: it skipped a
  backup interval that also held real hand edits, and it could not see an edit made on one row of a
  post id that briefly existed twice. The curation document now records all seven, including one
  Pexels post that had no entry, and the site_a post profile carries them; nothing else in the
  profile changed and no post id moved. The curation now holds 1,520 values across 842 posts. ADR
  0098 records the corrected count; the decision to codify the hand edits is unchanged (#1469, PR
  #1472).

- **`aa seed-verify` now checks asset titles, as it already checked post titles.** For every asset
  in the site manifest that is present in the database, the seeded title must equal the title the
  seeder writes from the manifest (`Untitled` when the manifest title is blank). Separately, a seeded
  asset title that carries a comma or an em dash fails, even when the manifest agrees, with one
  failure per asset naming the characters. Absent and collapsed assets keep their existing verdict
  and get no extra title verdict. Before this, a database whose asset titles were stale, edited or
  still punctuated was reported verified; a reseed without `--reset` keeps an earlier title, so that
  case was reachable. No flag, summary line or result form changed (#1464, PR #1466).

- **The published sample library's own title columns can now be corrected, and only under proof.** The
  library's two catalogue spreadsheets, `metadata.csv` and `groups.csv`, still show some titles with a comma
  or an em dash. The republish can now correct exactly those title cells and nothing else. Every other value
  and every other byte stays as it was, including quoting and line endings. The corrected title is worked out
  again from a frozen copy taken before anything moved, rather than trusted from a document. Rows retired
  from the library are removed first, exactly as before, and a removed row is never also retitled. The groups
  spreadsheet can never lose a row or change its asset counts. Any change needs both the frozen copy and the
  record of its checksums; without them the publish refuses before writing anything. The publish check now
  also refuses a title with a comma or an em dash in the manifest or in either spreadsheet. ADR 0097 records
  the change.
  These corrections are enabled by the archive contract shipped in #1460 / PR #1462. The owner-run 23b
  republish applied them to the published site_a on 2026-10-03; site_b, the private federation fixture,
  is unchanged by design (#1319).

- **Seeded titles lose their comma and em-dash separators in the repository.** Asset titles in the
  committed sample library no longer carry a comma or an em dash: each one now reads with an ASCII hyphen,
  so `Moby Dick , Herman Melville` becomes `Moby Dick - Herman Melville` and `Mono,wght` becomes
  `Mono-wght`. Post titles change only where the separator was generated, such as the `, part 2` that told
  two same-named posts apart and now reads ` - part 2`, or where they repeat an asset title that changed. A
  comma someone writes on purpose in a post title is still allowed. The tools that build the library apply
  the same rule to every asset title they write, without changing any record's id, and the upgrade pass now
  refuses to merge an asset title carrying a comma or em dash rather than quietly rewriting it. 88 asset
  titles and 1,137 post titles changed, no post id moved, and nothing else in those records changed.
  This changed the repository first. The owner-run republish carried the corrected titles into the
  published site_a on 2026-10-03, and the archive's own title columns followed in the next slice of this
  work (#1459, #1460, PR #1458).

- **The sample library stops asking the application to store 22 records it cannot store, and 25 posts
  get their missing members back.** The second seeded site's catalogue held 13 groups in which one
  owner owned the same bytes more than once. The application keeps one row per owner per set of
  bytes, so 22 of those records could never become rows: each arrived with no id, no declaration, no
  size and no field values, and the 25 posts that listed them shipped 37 members short without
  saying so. Those 22 are now retired onto named survivors through a collapse document that records,
  for each one, the survivor, the retired record verbatim, every value the retirement gives up
  including the empty and false ones, and the membership substitution it causes. The evidence is
  labelled as the weaker kind it is: these files have no upstream copy left to rebuild from, so the
  retired and surviving hashes are equal by definition, the document invents no member, no render
  size and no source pool, and authority is a frozen copy taken before anything moved and re-hashed
  against the record made when it was taken, never the archive agreeing with itself. The survivor is
  the member the seeder reaches first, decided by a written rule rather than by whichever record
  happened to materialize. The corrected catalogue holds 1,284 records instead of 1,306, its 767
  posts stay 767 with none emptied, 132 affected memberships become 108, and the 12 posts whose id
  is derived from what they contain have their new ids composed onto the existing migration chain
  rather than replacing it, so the three migration documents keep their 175, 336 and 478 rows. The
  same correction is applied to the other profile holding those posts, because a retired record may
  not appear there either. One committed test that had been counting retirements for profiles with
  no balance document to compare against is corrected rather than accommodated. The seed guard
  suite's floor moved from 547 to 559.
  ⚠️ This prerequisite changed the repository only. `metadata.csv` was not touched: the read-only
  proof against the frozen copy shows the correction implies 1,206 data rows becoming 1,184 when the
  owner-run operation runs, with `groups.csv` byte-identical. The live archive was read and never
  written, nothing was published to Kaggle, and v0.11.0 is not tagged (#1319, PR #1455).

- **The published archive is now the maintained dataset, and the publish path proves which tree it
  is reading.** The upstream source dataset the sample library was assembled from is retired, so
  for the records that have no other copy the archive itself is the authority, while the records
  that can still be rebuilt from the Kenney pack keep their authority there and their known stale
  sizes stay ordinary edits rather than corruption. Preserving is now something an operator asks
  for in as many words: without it the publish still refuses to run without a source, and with it
  the run says out loud that it is treating those records as preserved. A publish involves three
  separate directories, the live site, the staging copy being written and a frozen snapshot taken
  before anything moved, and the tooling now proves they really are three directories rather than
  one pointed at twice, so the frozen copy can never be the live site or the tree being written.
  The per-site `metadata.csv` can change only in the one way that was worked out in advance and
  written down before any file was touched, and that plan is tied to the retirement document the
  same run authenticates, so a plan that authorises even one row the document does not is refused
  before anything is written; `groups.csv` may not change at all. A retirement now says which kind
  of evidence stands behind it, a rebuildable file or a preserved one, and a preserved one is
  believed only after the frozen snapshot is re-hashed against the record made when it was taken.
  The two authored plates stay something a person builds and installs on purpose; the publisher
  will not conjure them. The seed guard suite's floor moved from 403 to 547 across this work.
  ⚠️ This prerequisite changed the repository only: it did not update the live archive, did not
  publish anything to Kaggle, and did not tag or release v0.11.0 (#1319, PR #1453).

- **The sample library no longer asks the application to store something it cannot store, and a
  retirement has to prove itself.** One catalogue record described the same bytes under the same
  owner as another record, which the application refuses by design, so that entry could never
  become a row: its id, its declaration, its size and its typed values were dropped in silence and
  a post that listed it quietly lost a member. That record is now retired onto its named survivor
  through an explicit collapse document that states the survivor, the retired record verbatim,
  every value the retirement gives up, the membership substitution it causes, and the hash of the
  archive member it came from kept separate from the hash of the file the pipeline actually
  produces. Two different questions are now answered in two places and labelled as such: the
  repository-side pass checks the document's shape and that the profile is in exactly one of the
  two states the document describes, before it is allowed to change what the ordinary upgrade
  counts as drift, and the publish path separately re-derives the produced bytes from the sources
  it is given and only then may report a record as an authenticated collapse instead of a deletion.
  Evidence that is malformed, stale, or describes a state the files are not in stops the run before
  anything is written or deleted, rather than being stepped over. A retired file is removed from a
  staging copy only through that narrow authenticated path, checked against the recorded produced
  hash, never through the broad prune. The seeder's own behaviour is unchanged and is now pinned by
  tests covering two through five records collapsing onto one owner, the case where the first
  member's bytes are missing, and identical bytes held by different owners, which stay two separate
  files. Nothing was published by this work (#1319, PR #1451).

- **Publishing the sample library can no longer refuse its own corrected posts, and a published
  site can be checked before and after.** The publish guard treats a post id that the committed
  migration documents moved on purpose as a move, comparing what the post carries across it,
  rather than as a deleted record; a document that is malformed, ambiguous or promises an id the
  profile does not hold still refuses, and duplicate ids still refuse with no override. Two
  read-only checks were added for the operator: one compares a published site directory against
  the profiles, supplied expectations and a recorded preservation baseline; the other compares a
  seeded database against its catalogue, field value by typed field value, and fails when a
  catalogue asset or post did not materialize under its own id. Nothing was published: this is the
  tooling the owner-run republish will use (#1319, PR #1449).

- **The asset-edit browser tests no longer race the upload pipeline.** The dogfood fixture used
  to hand the editor a freshly created file while the preview job was still updating it, so a
  perfectly correct stale-write refusal turned into a red suite and stranded the eight tests behind
  it, on three of four recent landings. The fixture now registers the file for cleanup, waits until
  the preview pipeline reports the file ready, and only then returns; a failed preview or a
  timeout is reported as itself. The product's stale-write guard is untouched, and a deliberately
  stale save still gets refused (#1401, PR #1441).

- **Rebuilding the sample library's posts can no longer overwrite the shipped ones by accident.**
  The rebuild command used to write straight over the committed post profiles and the site's
  posts file, replacing 863 hand-maintained posts with 1,103 regenerated ones that share only
  336 ids. It now refuses before writing anything if any of those files already exists, names
  each one, and refuses the same way on a dry run. Rebuilding into an empty folder still works
  (#1322, PR #1438).

- **Two sample-data passes now say when a record they were told to update does not exist.** The
  pass that carries values back from the published archive and the pass that records the bytes a
  site actually ships both used to skip an unknown record in silence and report a clean run. A
  missing record in the carry-back document is now reported on its own summary line and the run
  continues; in check mode it fails the check and names the record. A missing record in the
  shipped-bytes document stops the run before anything is written, because that document is
  regenerated from the very profile it must match, so a mismatch means the wrong input. Both
  shipped documents are now pinned by a test that fails if a record is removed without them
  (#1328, PR #1438).

- **Two seed issues closed on evidence rather than code.** The coding stack has carried its five
  test principals and four admin fixture plates since 2026-08-28, the six fixture and probe
  failures that were reported there are gone, and a zero-failure full browser run was recorded
  on it before this sprint landed, so the report no longer describes it (#1335). The
  shipped post and asset titles carry no em dash in any committed profile, the guards that pin
  that are green, and no post id moves; the dashed titles that were visible on running stacks came
  from the published archive, which the owner-run republish refreshed for site_a on 2026-10-03
  (#1338, #1319).

- **Two kinds of metadata edit could deadlock each other, and one of them needed no batch at all.**
  Saving a metadata value rebuilds the searchable text of the file and then of every post that file
  appears in. Two writes could reach those posts in opposite orders and stop each other dead, so one
  was cancelled by the database and the person saw the save fail. That happened between a batch edit
  and an ordinary single-file save, and also between two ordinary saves on files that share more than
  one post, which needed no batch involved and could happen before batch editing existed. Writes now
  take the files they touch up front and in a fixed order, a batch rebuilds each affected post once at
  the end instead of once per file, and every rebuild claims its post before it reads what goes into
  it, so a rebuild can no longer publish a document it worked out from stale inputs. A batch over a
  thousand files also got substantially faster. Deterministic tests now reproduce each of these races
  and fail without the fix (#1173, #1119, PR #1410).

- **A green test run now accounts for every test.** The browser suite summed "skipped" and "never
  attempted" into one figure, so a cascade of tests that never ran read as a handful of deliberate
  skips. The two are now separate, and a test that removes itself from a run without being declared
  fails the run outright. That gate immediately caught a new test covering search paging that had
  quietly excluded itself on CI while passing locally (#1348, #1344, PR #1350).

- **Two test-harness counters that disagreed now reconcile.** One counted successful API calls and
  the other counted database rows, and nothing had ever compared the two, so a create that returned
  an existing record and a delete that removed nothing both went unnoticed. They are now checked
  against each other on every run and disagreement fails it (#1351, PR #1361).


- **Browse's tag and visibility filters joined the shared machinery.** Same convergence as the
  type filter before them, deleting a duplicated tag predicate; the wall's results are unchanged,
  verified byte-for-byte across 336 captured pages. Filtering by two tags is now possible and means
  "both", matching what the search language already documented (#1251 in part, PR #1253).

- **Browse's type filter now uses the same machinery as search.** Filtering the wall by kind of work
  was implemented separately from the identical filter in search — two copies of one rule, which is
  how they drift apart. Browse now composes the shared one, so a filter is written once and behaves
  the same wherever it appears. No change to what anyone sees: the same posts, the same order, the
  same pagination, verified by capturing the feed before and after across 40 combinations (#1251 in
  part, PR #1252).

- **The test environment stopped producing failures nobody caused.** The long-lived development
  database had silted up with rows left behind by test runs — enough that nine browser tests failed
  for reasons in nobody's changes, which teaches everyone to ignore the test suite. Leaked rows are
  now separated from real content by where they came from rather than by what they look like, and
  swept with a dry run first. Two tests that measured the wrong thing were rewritten: one compared
  screenshots pixel-for-pixel and now checks the layout it actually cares about, and one assumed a
  precondition it now measures (#1245, #1241, PR #1246).
- **A stray `go test` can no longer wipe the development database.** Forty-six test files defaulted
  to the real database when run directly rather than through the test script; they now share one
  guarded entry point that refuses anything but a test database (#1125, PR #1246).
- **Test cleanup that never ran now runs.** Per-test cleanup was registered to happen *after* the
  database connection had already been closed, across 22 places, so every cleanup silently did
  nothing and its error was discarded. Verified by looking for the rows afterwards rather than by a
  passing run — which is exactly what it produced while broken (#870, PR #1246).

- **The test suite stopped lying.** Several browser specs had been failing locally while passing
  in CI — and one of them was passing *vacuously*, sampling only frames taken after the moment it
  meant to measure, so neither result meant anything. Fixture accounts and posts left behind by
  earlier runs are cleaned up, screenshots no longer overwrite files in the repository, and the
  suite now produces the same result twice in a row on a used machine (#1198, #1054, #1170,
  #1211, PR #1225).
- **A malformed architecture record now blocks the docs-site rebuild** instead of merely
  reporting, proven by pushing a deliberately broken one (#1014, PR #1226).

## [v0.10.2] - 2026-08-19 - Seed coverage for mature content, and a cover editor that uses its room

### Added

- **The sample library can express mature content.** Twelve public-domain classical works —
  the kind of fine art a museum genuinely flags — are labelled in the seed catalogue, so the
  mature-content controls that shipped in v0.10.0 can actually be seen working on a fresh
  install and on the demo. Before this, nothing anywhere was marked, so the feature was
  invisible (#1217).

### Changed

- **The cover editor uses the room it has.** Choosing a picture now fills the dialog instead of
  peering through a single clipped row, and the crop stage is materially larger once a picture
  is chosen (#1218).

## [v0.10.1] - 2026-08-18 - The listening release: every finding from two days of owner testing, landed

### Changed

- **Typing in the search box no longer re-queries the feed.** Suggestions still appear as you
  type; the results change only when you press Enter. Measured: zero feed requests during
  typing, exactly one on commit (#1156, PR #1162).
- **The search button is now Advanced search.** It opens a dedicated page combining the typed
  conditional builder with per-field metadata filters drawn from the instance's own field
  catalogue; every choice composes into one query and lands on the normal results page with the
  query in the address. Capability-gated fields refuse to filter for callers without the
  capability (#1157, PR #1162).
- **The thumbnail card's chrome settled into its final arrangement.** Type icon and count sit
  top-left — with the file extension when a post holds exactly one asset (a set stays count +
  icon; a hidden cover hides its extension too); the checkbox sits top-right; the ⋯ menu moved
  to the bottom row beside the date, with a tighter rectangular hover shape. Personal asset
  cards always show extension and date — the working surface earns the file detail
  (PR #1175, refining #1158/#1171).

### Fixed

- **Every menu works from the keyboard.** The shared menu component's default styling made its
  buttons invisible to keyboard focus — on the browse page not one menu could be reached by Tab,
  including sign-out. All menus now have real focusable buttons, three had invalid nested-button
  markup repaired, and a regression test walks the page by keyboard so this can't quietly return
  (#1109, PR #1188).
- **A stale dependency guard was re-armed.** The pin protecting a YAML library sat inside the
  window of two newer advisories; it now floors at the patched version — kept rather than
  removed, since removing it would let the tree resolve to a genuinely vulnerable version
  (#1005, PR #1188).
- **Collections show posts only.** The separate "assets" section on collection pages is gone,
  along with every way to attach a bare asset to a collection — non-post assets belong to their
  uploader until they're made into a post. The sample library's reference collections were
  reworked so every formerly-bare asset lives in a real post, authored by its owner and public
  only when everything in it is public (#1185, PR #1186; the deeper model change is #1161).
- **Your feed shows everything you're allowed to see.** A signed-in member's wall used to
  show only organization-internal posts — work published to the world was invisible to the
  community it came from. The default is now every shared tier you can read (drafts stay out
  of everyone's default wall, deliberately), which also makes filter counts finally agree
  between signed-in and signed-out (#1193, PR #1199).
- **Cover crops zoom, and the editor is one dialog with pages.** The crop box can be tightened,
  so a subject sitting off to one side can actually be framed instead of only nudged up and
  down; editing a cover is now a page inside the collection dialog with a Back button rather
  than a second window on top of the first. On phones the picker and upload still work — only
  the drag-a-crop stage steps aside, with a line saying so, because that part genuinely needs a
  wider screen (#1212, PR #1213).
- **A real cover editor for collections.** A roomy dialog with two independent covers — one for
  the collection card, one for the featured strip — each with a drag-to-position crop box locked
  to the shape that surface actually shows, so you choose what the crop keeps instead of hoping.
  Covers can be any of the collection's works, anything else you own, or a picture you upload
  right there (uploaded at the visibility that keeps it showing to whoever can see the
  collection). The featured strip finally honours the cover you picked — it had been deriving
  its own (#1207, PR #1208, also closing #1200, #1201, #1074).
- **Collections can be made public from the edit dialog** — the option existed everywhere but
  the dialog (it appears when the instance allows anonymous browsing); the dialog also gained a
  crop preview showing exactly what the featured strip will display of your cover, and more
  breathing room (#1195, PR #1199).
- **A pack of one kind wears that kind's icon.** A multi-asset post whose visible contents are
  all 3D models (or all videos, all images…) shows that type's icon with its count — the
  generic "mixed" Shapes icon is reserved for genuinely mixed posts — across every view that
  draws the badge, with matching hover text (#1203, PR #1205).
- **Advanced search speaks plainly and scales.** Developer wording is gone from the page, and
  any metadata field with a large vocabulary becomes a type-to-filter box instead of an endless
  chip wall. The type filter also learned a power move: double-click an option to select only
  it. Multi-asset thumbnails' hover text now reads naturally — "7 mixed assets in this post"
  (#1191, PR #1196).
- **The type filter sees inside posts.** Filtering by a type now matches any asset in a post
  you're allowed to see, not just its cover — a post led by an image but containing an ebook
  answers the ebook filter. Hidden assets still can't be probed. Multi-asset thumbnails also
  name their shared file extension when everything inside agrees, or say "mixed" (#1190,
  PR #1192).
- **An empty filtered feed says why.** Filtering within the Following tab (or any narrow scope)
  used to claim "no posts yet" as if the instance were empty; the message now names the active
  filter and scope (#1190, PR #1192).
- **The feed's sort button now filters too.** Beside Newest/Oldest sits a type filter — check
  the asset types you want, all-checked means no filter, the button lights up when a subset is
  active, and the feed refilters in place with the choice kept in the address. Filtering matches
  what each card's badge shows, and a work whose cover is withheld from you matches no filter —
  it cannot be found by elimination (#1166 first cut, PR #1184).
- **Anonymous visitors can browse public work.** On an instance with public mode enabled, the
  browse feed now serves signed-out viewers exactly the posts marked Public — with every
  privacy rule (hidden names, restricted members, mature content, withheld covers) verified on
  the anonymous path, writes still refused in both modes, and an honest empty-state when
  nothing public matches (#1181 completing #1176, PR #1182).
- **The "Public" visibility option actually works now.** Choosing Public when posting had
  always been refused by the server (a leftover reservation from before public mode existed),
  so nobody could ever offer a post to anonymous viewers. The gate now accepts it, the seeded
  library carries a real share of public work, and choosing Public is covered by a test that
  reads the post back as an anonymous viewer (#1176 in part, PR #1180 — the anonymous feed
  route itself opens in a follow-up).
- **Seeded dates stay in the past.** The sample library had three dozen posts dated up to four
  months into the future, permanently pinned atop Newest; generated dates now reflect into the
  past (#1174, PR #1180).
- **Drag-select works on asset cards.** The marquee could not see personal asset tiles at all —
  and the profile page had no marquee wiring to begin with; sweeps now select posts and assets
  alike (#1177, PR #1180).
- **Mature-content settings moved to Community & moderation** in the admin, where policy
  belongs (#1179, PR #1180).
- **Grid tiles are sharp everywhere.** Grid view had been loading the smallest saved copy of
  every image (320px) and stretching it; tiles now request the right-sized copy for their
  actual size and screen density, on every page that shows cards — measured upscale at high
  density went from up to 5.8× down to the source's own limit (#1169, PR #1172).
- **Thumbnail band controls sit together.** The checkbox and menu glyphs are 4px apart on
  mouse screens; phones keep full-size touch targets (#1171, PR #1172).
- **Search-by-image hides when the instance can't do it.** The advanced page checks whether
  visual search is actually up — configured AND answering — before offering the drop zone
  (#1163, PR #1172).
- **Admin search results match admin suggestions.** Both use the same collection-readability
  rule, so a completion is never offered that the results refuse (#1164, PR #1172).
- **Endless scrolling stays ahead of the reader.** The next-page trigger had been watching the
  wrong scroll container since the facet rail shipped, so its lookahead never applied and fast
  wheel scrolling hit blank waits. It now watches the real one, 2.5 screens ahead: measured
  blank-frame rate went from 9.7–15.5% to zero at wheel speed, at one request per page
  (#1159, PR #1168).
- **Thumbnail tiles lost the extension label.** The top band is now the asset-type icon (with
  count on multi-asset posts) on the left and the checkbox + menu as a tight cluster on the
  right; the icon's tooltip names the type (#1158, PR #1168).
- **Search suggestions no longer offer terms that find nothing.** Suggestions are now backed by
  the same match rule the search itself executes, per viewer and per surface — on the seeded
  library the zero-result suggestion rate went from 9 in 25 to 0 (#1155, PR #1162).
- **A filter-only search now runs.** Selecting a filter with no search text used to land on a
  silent empty page — including plain extension filters, broken since the facet rail shipped.
  One authority now decides what counts as a runnable search (#1157, PR #1162).

## [v0.10.0] — 2026-08-16 — The browse experience release: search sealed, the wall rebuilt, every view given its own feel

### Added

- **Operators can run a promo strip in the feed.** A full-width band between feed pages — a
  title, a short blurb, a call-to-action button, and a row of hand-picked works — curated from
  the same admin surface as featuring, aimed at whichever audience the operator chooses, and
  invisible when empty or when nothing in it is visible to you. Scrolling stability is
  untouched. Featuring in general also now respects the mature-content rules — a featured
  mature work only shows to people who opted in (#1118).

- **Mature content is fully live.** Artists mark a work with one checkbox at upload (operators
  can override per asset); each account chooses whether to see mature work; the instance has a
  master switch. When you're not opted in — or not signed in — mature work is simply absent:
  from the feed, browsing, search results and counts, suggestions, similar-image results, and
  previews; a direct link shows a blurred tile and the file itself won't download. Owners always
  see their own work (#1114-#1117).

- **Thumbnail tiles got shorter and smarter.** Selection, type and the menu share one compact
  band above the preview (40px shorter per tile), the type icon names itself in a tooltip, and
  file extensions only show where they mean something (#1144).

- **Mature content support, part one.** The groundwork landed: works can carry a mature flag
  (posts inherit it from their files automatically), the instance has an operator switch for
  whether mature content is allowed at all, and each signed-in account has its own opt-in.
  The browse and viewing surfaces that USE these switches arrive next (#1115, ADR 0090).

- **Thumbnail view got its proper frame.** Type and format sit in a band above the preview, the
  artwork sits on a colour matte sampled from the image itself — nothing overlaps the picture —
  and the metadata reads in clean rows below, with selection and actions in a bottom strip. Grid
  and thumbnail also start at more compact, portfolio-standard sizes for new users; your own
  saved size is untouched (#1136, #1140).

### Fixed

- **A featured collection appears consistently everywhere it should.** The Collections hub's
  Featured tab had one extra, stale visibility condition the browse strip didn't have, so the
  same featured collection could show in one place and not the other. One rule now (#1121).
- **Hover-scrubbing a video follows your mouse.** Point anywhere on the preview and you see
  that moment; sweep right to play forward, left to rewind; hold still and it holds the frame
  (#1142). Phones keep tap-to-open.

- **Annotations respect asset visibility** — reading or writing text annotations now requires
  being able to see the asset's content, closing the sibling of the comments gap (#1135).
- **List view works inside collections** — it silently fell back to the grid; now it renders
  properly with columns and checkboxes (#1137).
- **Masonry's hover info no longer clips on short, wide tiles** — it compresses to fit or
  steps aside entirely, with measured thresholds (#1139).

- **Profiles got their three tabs.** Portfolio (the artist's posts — a visitor sees published
  work, not raw uploads), About (bio, links, location), and Likes (what they've liked, filtered
  by what YOU are allowed to see). The browse footer's controls come along, so a profile browses
  like the feed does (#1106).

- **Clicking a post inside a collection opens it now** — on collections, team pages, and
  profiles alike; four surfaces shared the same missing piece and now share one fix (#1130).
  Collection tiles also finally show the fields operators mark for cards (#1133).

### Security

- **Mature works stay hidden in every picture, not just every list.** Collection cover mosaics,
  chosen covers, team pictures, saved searches and document-search all now apply the same
  mature-content rules as everything else — and a post whose *cover* is mature is treated as
  mature even when its other files aren't (#1147).

- **Comment threads respect post visibility.** The comments list on a post no longer answers
  for callers who cannot see the post itself — and five sibling endpoints with the same gap,
  including two write paths, were closed in the same pass (#1132).

- **Every browse view has its own personality now.** Thumbnail shows the work AND its facts —
  type icon, artist (clickable), title, plus whichever fields the operator marks for cards;
  list keeps its image column a steady size; masonry strips down to pure art (with the full
  info overlay appearing on hover once tiles are large enough to read it); and feed became a
  proper social view — uniform post size, the description, and the first couple of comments
  under each post. Grid keeps its hover-reveal. Commenters' names in previews respect the same
  privacy rules as everywhere else (#1047).

- **Follow a hashtag.** Tags work like teams now: follow one from the strip's manage menu and
  its posts join your Following feed; a `#tag` chip joins your strip and filters the feed in
  place like a team chip. Following a tag never shows you anything you couldn't already see (#1123).

- **Select many posts at once.** Drag a selection box across the feed, or Shift-click one post
  and then another to select everything between them (in feed order); list view gained the
  checkbox column it was missing, and the column-resize handles are easier to see in both
  themes (#1127).

- **Cards point at people.** Hovering a grid card, the artist's name and avatar are now a link
  to their profile; long titles follow your cursor in full; and the card menu visibly reacts
  when you're over it (#1126).

- **The teams strip filters your feed in place.** Click a team and the page stays put while the
  feed narrows to that team's work, with the team's name as a heading and a follow button right
  there; click All teams (or the same chip again) to clear. The strip now shows every team you
  can see — your followed ones first — stays pinned to the top as you scroll, and pans by
  drag or arrow buttons with no scrollbar. Its ⋯ menu is a real manager: search teams, follow
  and unfollow inline, hide teams from your strip, and drag them into your own order — your
  arrangement follows your account, and hiding a team never hides its posts (#1113).

- **The featured strip is a proper showcase now.** Wide cinematic cards (the shape you'd expect
  from a portfolio site's top row) with the collection's name and description on the artwork,
  arrow buttons at the edges, and click-drag panning — no scrollbar. What a card reveals about a
  collection stays exactly within what you're allowed to see: a withheld title never brings a
  description or an honest item count along with it (#1110).

- **Grid view cards got the portfolio treatment.** At rest a card is just the artwork. Hovering
  (or keyboard-focusing) reveals what kind of work it is as an icon — with a count when a post
  holds several pieces — plus the title, the artist's avatar and name, and the card menu. No more
  text badges over your art in grid view (#1111).

- **List-view columns are resizable.** Drag the boundary between two column headers to resize,
  double-click it to reset that column, or use the arrow keys with the handle focused. Your
  widths are remembered across reloads, per column, alongside your column visibility choices.
  On touch screens the handles stay out of the way (#1100).

- **The teams strip leads with "All teams" and a manage menu.** The all-teams link moved from
  the end of the strip to the front where it is always visible, next to a small menu for
  managing what you follow, and the team chips got bigger — comfortable to read and to tap.
  Your featured team still comes first among the teams (#1097).

- **Featured collections wear their names on the artwork.** The name used to sit under the
  card; it now sits on the image itself over a soft dark fade, the way portfolio sites do it.
  The strip also keeps its own fixed size now — tuning the card-size control resizes the browse
  grid below without the featured strip jumping around (#1098).

- **Wide artwork gets the room it needs in masonry.** A panorama or a waveform used to be squeezed
  into one portrait-shaped column and came out a few pixels tall — technically present, practically
  invisible. About a third of a typical feed here is that wide. Wide pieces now take two columns
  when one column would render them below a readable height, and the threshold adapts as you change
  the tile size, so what counts as "too small" tracks what is actually on your screen (#1025).

  Under the hood the masonry wall was rebuilt to make this possible — a tile can now truly straddle
  columns — and the property that matters most was kept and re-measured: when more work loads in as
  you scroll, **nothing you are already looking at moves**. The screen-reader experience also
  improved: tiles now come in feed order again instead of column order (#747).

- **A team can be spotlighted in the teams strip.** Operators could already hand-pick assets and
  collections for a home surface; teams are now spotlightable the same way, and a spotlighted team
  leads the strip. The "All teams" link moved into the strip itself rather than sitting on a row
  of its own (#1084).

  A spotlighted team shows the same picture it shows everywhere else, and if that picture is later
  made private it falls back to the team's initials rather than breaking.

- **Teams can have a picture.** The followed-teams strip showed nothing but initials and a name.
  A team's managers can now choose an image to represent it, and it appears in the strip, the
  team directory, and the team's own page. Teams without one keep the initials tile.

  The picture has to be a public file belonging to that team, and that is re-checked every time
  it is shown — so if the file is later made private, the picture quietly disappears and the
  initials come back rather than a stale image lingering. Make it public again and the picture
  returns on its own; nobody has to re-pick it (#982).

- **Choose the picture on a collection.** A collection's thumbnail was built from whatever was
  inside it. Now a curator can pick the image that represents it — the one that reads well small,
  or the one that isn't a spoiler — from "Set cover" on the collection menu, or the cover section
  when editing it. Leave it unset and the built-from-members mosaic carries on as before; clear it
  later and the mosaic comes straight back.

  It points at a picture rather than being a separate upload, so anything already in the archive
  can be a cover — including an image you add for exactly that purpose. If the picture is one a
  particular viewer isn't allowed to see, they get the mosaic instead of an empty space, and if
  the picture is deleted the collection quietly goes back to the mosaic (#1027).

- **Search inside a collection.** You could find a collection and then the trail went cold. A
  collection page now has "Search in this collection", and the search page shows which collection
  you're inside with a way to step back out. It combines with everything else — a text query, a
  file type — so "PNGs in the Environment collection mentioning *wall*" is one search.

  A collection you aren't allowed to open returns nothing, even if you know its address, and it
  returns *nothing* rather than an error — an error would tell you the collection exists. That
  matters because the items inside might each be things you're allowed to see; what's private is
  the fact that someone gathered *those particular ones* together (#910).

- **Following means studios too.** The Following tab only ever considered people you follow, so
  an account that follows studios and no individuals saw an empty feed — with the studios it
  follows listed directly above it. It now means both (#1048).

- **Search filters actually filter.** Every facet beside a search — tag, file type, owner,
  sensitivity, extension — showed a real count and did nothing when you clicked it. They are
  controls now: tick one and the results narrow, and the number on the bucket is exactly how many
  results you get. That equivalence is guaranteed by construction rather than by care — the count
  and the filter are the same value applied to the same set, so they cannot drift apart (#907).

  Fixing it turned up five older problems that were invisible while the filters were inert: the
  tag list counted tags on posts but not on files, hiding roughly two thirds of everything tagged;
  searching by owner silently did nothing for a username and quietly matched the wrong person for
  a malformed one; "save as collection" saved a fraction of what the page showed; saved-search
  emails would have contained results the search itself doesn't return; and similarity search
  ignored the filter you had just set.

  One deliberate behaviour worth knowing: **while a filter is active, files you aren't allowed to
  open are left out of the results** rather than shown as locked placeholders. Without a filter
  they still appear, as before. The reason is that a filter asks a question *about* a file's
  details — "which of these are PNGs" — and answering that about a file whose details are withheld
  would give away the very thing being withheld.

### Changed

- **The images now run Node 24, the current long-term-support release.** They were on Node 22,
  which is heading into maintenance. Nothing about the app changes; the part worth stating is that
  the 3D preview renderer runs on this, and it was checked rather than assumed — every supported
  3D format re-rendered, and the output compared against the old build image by image (#1039).

- **Published images state the right licence.** They carried a label saying BSD-3-Clause. This
  project is AGPL-3.0. Release builds happened to report it correctly for an unrelated reason, so
  the wrong value only reached the rolling `edge` image and anything built from a copy of the
  source — which is most self-hosted installs. Registry pages, licence scanners and policy tools
  read that field, so it now says AGPL-3.0 everywhere, and the two build paths were also made to
  agree on the project's description, which had drifted apart (#1091).

- **Dependency updates.** `@playwright/test` 1.60.0 → 1.62.1 (#1034), `three` 0.169.0 → 0.185.1 in
  the 3D preview worker (#1035), and a group of four minor/patch bumps in the frontend (#1037).

  The `three` bump is the notable one: the preview worker had been sixteen minor versions behind
  the web app, and since both now import the *same* model-loading module, they were running one
  piece of code under two different versions of the library — the exact mismatch that makes a
  thumbnail disagree with what you see when you open the asset. They are aligned again. The full
  3D render chain was re-verified against every supported format, textures included.

### Security

- **Type-ahead suggested tags from posts you cannot see.** The search box's tag completions were
  drawn from every post on the instance — including private ones and drafts — so typing a few
  letters could reveal that a tag exists inside content you have no access to, and repeating it
  with different letters could recover the tag word by word. Completions now come only from posts
  you are allowed to read (#1075).

- **A vulnerable package is out of the published image.** The 3D preview renderer's browser
  driver pulled in an archive-unpacking library with a known flaw and no fixed release. It was
  never actually reachable here — the image uses the system browser and skips the download step
  that would have used it — but dead vulnerable code is still code somebody has to keep
  explaining, so it is gone. Updating the browser driver dropped it along with 74 other packages
  it no longer needs (#1070).

- **"Find similar" ranked files you aren't allowed to open.** Visual similarity search — the
  "more like this" panel, search-by-image, and the `similar to` search term — considered every
  file on the instance, including ones whose picture you're refused. It never showed them, but the
  *ranking itself* told you something: supply a picture, watch a locked file come back near the
  top, and you've learned it looks like yours without ever being shown it.

  It also worked in reverse — you could start *from* a file you can't open and harvest everything
  that resembles it. Both directions are now closed, on all three places this was reachable
  (#1066).

- **A name could still escape after its owner asked it not to be shown.** Someone who opts out of
  appearing to logged-out visitors was still named as the owner of files inside a **public
  collection or post** — the one route by which a logged-out visitor meets a restricted file at
  all. The name is now simply absent there, as it already was elsewhere.

  Behind this, the rule for "what do we call this person" had been hand-copied into three separate
  database queries, each missing the opt-out. There is one copy now, checked against the original
  by a test (#1023).

- **A restricted file's title could be reconstructed a word at a time through search.** Files you
  aren't cleared to open are deliberately still *listed* — you can see something is there and ask
  for access — but their titles and descriptions are hidden. The search index did not know that.
  Anyone could type a phrase that appears only in a hidden title, watch the result count go from
  zero to one, and confirm it — then repeat, word by word, until they had reconstructed the whole
  thing without ever being shown it.

  Search now only matches text you're allowed to read, everywhere it can be searched — the search
  page, the result count, and browse's search box. The file still appears in an ordinary browse
  with its blurred thumbnail and lock icon; it simply no longer answers questions about words it
  doesn't show you. Its owner, and anyone with the right permission, search it exactly as before
  (#902).

### Fixed

- **The feed's scrollbar no longer hides under the top bar.** Its top segment was painted
  behind the navbar — worse when the demo or impersonation banner added height. The scroll
  area now begins exactly where the bars end, in every banner state (#1122).

- **Featuring something now shows it everywhere it should.** A featured collection could appear
  on the browse page's featured strip but not in the Collections hub's Featured tab — or the
  other way round — because the two surfaces disagreed about which audience a featured item was
  for, and the admin screen could only write one of the audiences. All three surfaces now share
  one rule (signed-in viewers see internal + public featuring, visitors see public only), and an
  operator can choose the audience when featuring, with "internal" still the default (#1104,
  #1088). The list view's Author column also shows people's names now instead of an internal
  number (#1099), search suggestions can no longer omit private collections from the one person
  allowed to see everything — while deleted collections stay out of everyone's suggestions
  (#1078) — and the guarantee that search only matches text you may read is now enforced by the
  build rather than by convention (#1065).

- **Switching between Latest and Following no longer scrambles the masonry wall.** Changing the
  feed filter could leave tiles overlapping each other with stray holes, because the wall kept
  drawing the old feed's layout while the new feed's posts streamed in — and the mismatch
  crashed the very code that would have redrawn it. The wall now only draws tiles whose post is
  actually the one the layout was computed for, so a feed change redraws cleanly (#1103).

- **Buttons beside an open view panel work again.** With the view switcher open, clicking
  "Back to top" or the Latest/Following tabs only dismissed the panel and swallowed the click.
  The aimed button now does its job first, then the panel closes (#1105).

- **The masonry wall no longer opens bands of empty space as you scroll.** Pieces whose files
  carry no recorded dimensions were reserved a square amount of room, and when the real image
  arrived taller or shorter, the wall's shared row structure let that one piece push **every**
  column down — so gaps appeared across the full width, once per loaded page, getting worse the
  deeper you scrolled. The wall now checks its rendered layout against what it predicted and
  quietly corrects the difference before each new page, the way large photo-feed sites do it.
  Measured on a 14-column wall: 137 gaps down to 2, both being the small bounded seams a
  two-column-wide piece can legitimately leave (#1095).

- **The view switcher closes when you click away.** The panel used to stay open until its button
  was clicked a second time; it now dismisses on any click or tap outside it — and the click
  still does whatever you aimed it at — plus Escape, which returns focus to the button (#1096).

- **The admin area now turns away people who don't administer anything.** It let every signed-in
  account in and showed them a page with two tiles on it. Two of the permissions it recognised —
  listing teams and listing roles — are ones everyone has, so that they can browse the team
  directory, and holding either was enough to open the door. Those two now count towards opening
  a tile but not towards opening the admin area itself, so an ordinary account gets a plain "you
  don't have permission" page instead of a confusing near-empty one. Nobody's permissions changed
  and the team directory works exactly as before (#962).

- **The card-size control now resizes the whole page.** Making cards bigger or smaller changed the
  main grid while the featured strip above it stayed fixed, so one page showed two card sizes. The
  strip follows the control now — and because its pictures were capped at a small crop, they were
  also swapped for properly sized ones, so a large tile is a large picture rather than a stretched
  thumbnail (#909).

- **The followed-teams strip says "teams".** It called them "channels", which is not our word
  (#1029). The two strips also lost their small headings — the page already says what you are
  looking at — while keeping their names for screen readers (#1030).

- **An expiry date on a collection could be set but never removed.** Clearing it appeared to work
  — the request succeeded — and the date stayed. Removing it is now an explicit "clear expiry"
  action rather than sending an empty value, and the API documentation says so plainly instead of
  promising something that never worked (#1073).

- **Instance admins saw a collection they could open but could not search inside.** Opening
  someone else's private collection worked, while "Search in this collection" on that same page
  came back empty. The two now answer the same question, because they finally ask it in the same
  place (#1059).

- **Someone allowed to manage a file could not find it while typing, or filter to it.** A person
  given rights over a colleague's files can read those files' titles — but the search box offered
  no completions for them, and ticking a filter on the results page quietly dropped them. Both now
  match what search itself already did (#1064, #1056).

- **A collection of saved posts had no picture on it.** A collection's thumbnail is built from
  what's inside it, and the builder only ever looked at *files* — so a collection made of saved
  posts, which became an ordinary thing to have once you could save someone else's post, showed
  as an empty folder. Posts now contribute too, using the same picture the post shows on a feed
  card, and the tiles run in the order you added things regardless of which kind they are (#1026).

  Two things improved on the way past. A locked item used to take up one of the four tiles and
  render as a blank square, so a collection whose first few items were locked came out mostly
  empty even when there were perfectly good pictures further down — locked items are now skipped
  rather than reserved a space, and the tiles fill from whatever you can actually see. And the
  same picture reaching a collection by two routes — pinned directly *and* as a saved post's
  cover — no longer appears twice.

  The thumbnail is also built on the server now rather than each tile asking separately, so a page
  of collections is one request instead of one per card, and searched collections show their
  pictures for the first time.

- **The back button shows the results the address asks for.** Changing a search and pressing Back
  returned you to the previous address with the *newer* results still on screen — so the page and
  the address disagreed, and only a reload fixed it. Back and Forward now render what the address
  describes, and they do it **without re-running the search**, so the position you had scrolled to
  is still the position you get. Reloading the same address was always correct and still is (#1060).

  ⚠️ **One deliberate change worth knowing:** submitting the *same* query again no longer re-runs
  it. The address hasn't changed, so nothing is refetched. To pull in results that have appeared
  since, reload the page. If a dedicated Refresh button would be useful, that's worth asking for —
  it would be a clearer way to say "get me newer results" than retyping what you already searched.

- **A test that failed at random and mailed a failure notice each time.** The browser check for the
  search box occasionally clicked it while the top bar had slid out of view, then timed out. It now
  waits for the bar to actually be back before reaching for it (#1061).

- **You can refine a search on the search page again.** Adjusting your query while already on the
  search page threw you back to browse, losing your place and your filters — so the one screen
  built for refining a search was the one screen you couldn't refine one on. It now updates in
  place, keeping focus and scroll position. Searching from anywhere else still takes you to the
  results, as before (#1053).

- **The check that proves 3D previews actually work now runs when it matters.** Generating a
  preview for a 3D model is a chain — a headless browser renders the model and saves the picture —
  and every part of it fails at *render* time, where a successful build proves nothing. The check
  that exercises it end to end was, by an accident of two separate rules, running nowhere at all
  for dependency updates: it was switched off for pull requests deliberately (it is expensive),
  and the automatic merge of an approved update produced no follow-up run either. Three dependency
  updates reached the mainline that way, one of them moving the 3D library sixteen versions.

  A change that can affect 3D rendering now runs that check on the pull request, and an automatic
  merge is refused unless it passed. Everything else — a documentation edit, an unrelated fix —
  still skips the expensive build. Before merging, the check was deliberately broken to confirm it
  actually fails when the renderer is broken, which the previous arrangement had never
  demonstrated (#1049).

- **A search test that failed at random, and mailed a failure notice each time.** Typing in the
  site-wide search box starts a short timer before it acts. The test clicked through to the search
  page inside that window, the timer then fired and moved the page somewhere else, and the test
  reported a failure that had nothing wrong behind it. It now waits for the typing to have taken
  effect before clicking (#1024).

  The behaviour underneath it is a genuine annoyance in its own right and is filed separately:
  adjusting your search while already on the search page throws you back to browse (#1053).

- **CI can reach a verdict on dependency and release PRs.** Two separate faults had been making
  the checks lie, and both mailed the owner about failures that were not failures.

  A release PR could not merge because of a *cancelled* run rather than a failing one. The
  workflow's concurrency key named only the branch, so pushing to `dev` and opening the
  `dev → main` promotion PR landed in the same group and cancelled each other; whichever one
  lost left a cancelled result on the required check, and the PR stayed blocked with every real
  test green. The key now includes the target branch, so a push and its promotion PR are
  separate. Superseded runs of the same kind are still collapsed, which is what that setting was
  added for. The manual workaround people reach for — re-running the cancelled half — makes it
  worse, because the re-run rejoins the group and kills the survivor instead (#1043).

  The browser-based UI check could never pass on a dependency PR at all. It needs a path to the
  seed dataset, that path comes from a repository secret, and GitHub deliberately withholds
  secrets from dependency-bot runs — so the job died on an unrelated-looking Docker error every
  time. It now checks for the dataset up front and **skips** cleanly when it isn't reachable,
  and the error it raises otherwise names the secret and where to set it (#1040).

### Changed

- **The npm version is pinned.** Nothing said which npm to use, so contributors and the build
  container disagreed — and an older npm silently drops fields a newer one writes, quietly
  rewriting the lockfile every time anyone touched it. The project now declares npm 11, and CI
  runs its npm steps in a container built to match (#948).

- **Dependency updates now cover the two Python sidecar tools.** They were unwatched, because the
  updater does not search subdirectories on its own and each tool needed to be listed. Both are
  now checked monthly. They deliberately keep no lockfile: their images install from
  `pyproject.toml`, so a lockfile nothing reads would only drift from what actually ships (#928).

## [v0.9.1] - 2026-08-12

### Security

- **`js-yaml` 4.3.0 → 4.3.1** in both lockfiles, closing two open high-severity advisories
  (quadratic CPU consumption when resolving `!!omap`). Neither was covered by an open dependency
  PR: `js-yaml` arrives transitively via `cosmiconfig`, and the patch was already inside the
  declared range — so this was a stale lockfile resolution rather than a missing bump, the same
  shape as `nanoid` in #1001. Refreshed under npm 11 so no `libc` entries were stripped (#1038).

### Changed

- Self-reported version bumped to 0.9.1 in `web/package.json` and `openapi.yaml` (#1041).

No-spec-impact.

## [v0.9.0] — 2026-08-11 — Permissions made one rule, deletion made reversible, and the surfaces that were only half there

### Added

- **The feed tells you who made this.** Feed view was a wider grid tile — the same picture, no
  author, no way to react. It is now a proper post card: whoever made it at the top with their
  picture and handle, the image at its own shape rather than cropped square, and like, comment
  and share along the bottom. The ⋯ menu is where it should be (#557).

  Reacting works from the feed now — the heart reflects whether *you* have liked it, and the
  count moves when you press it. Previously that count could sit stale until the server
  restarted; it no longer can.

  Someone who has asked not to appear to logged-out visitors still doesn't: their card shows the
  picture without naming them, rather than quietly making an exception for the feed.

- **The view bar comes back when you reach for it.** The layout, sort and filter controls at the
  bottom of browse slide away when you scroll down, and used to return only when you scrolled
  back up — so reaching for a control meant scrolling in a direction you didn't want to go.
  Moving the pointer toward the bottom of the window now brings them back, and they slide away
  again when you move off (#1020).

  The bar at the top stays where it is. Tabbing to a control brings the bar back too, and
  pressing Escape dismisses it. On a touchscreen nothing changes — there is no pointer to
  approach with, and a hidden strip along the bottom edge of a phone would sit exactly where
  your thumbs do.

- **You choose which browse layouts your install offers.** All five — grid, masonry, thumbnail,
  list and feed — were shown to everyone, always. Admin → System → Browse layouts now lets you
  pick, and the view switcher offers only what you left on (#709).

  Anyone already using a layout you turn off is moved to one that is still on, so nobody lands
  on an empty page — and their old choice is remembered, so turning that layout back on gives it
  to them again. At least one layout has to stay on; turning them all off is refused rather than
  leaving nobody able to browse. An install that never touches this setting keeps all five.

- **You can save someone else's post to your own collection.** Collections could already hold
  another person's files; posts were the missing half. A post you are allowed to read now has a
  "Save to collection…" action, and what lands in your collection is a *reference* to their
  post, not a copy of it (#882).

  Saving a post and saving all of its files are deliberately separate actions on the same menu.
  Saving the post keeps the author's framing — their title, their description, the order they
  arranged the images in — as a reference that lives and dies with their post. Saving the files
  lifts the images out onto your own shelf, where they stay regardless of what the author does
  next.

  Note that a post card's "Save to collection" previously saved the post's *cover image*. It now
  saves the post.

  Saving something changes nothing about who can see it. You can only save what you could
  already read, and putting it in a collection you share does not pass your access on to anyone
  else. If the author deletes their post, it disappears from every collection that saved it — and
  if they restore it, it comes back to those collections intact.

### Security

- **Putting someone's work in a post or collection no longer makes it more visible.**
  A post carried a complete asset record for every member, gated by nothing. A
  collection carried the same fields flat. So attaching a **restricted** asset to a
  **public** post published its title, its description, its file extension, its exact
  byte size, its free-form metadata blob (EXIF, including GPS coordinates) and its
  thumbhash, which is a blurred rendering of the actual picture, to anyone who opened
  the post. Anonymous visitors included, for whom that asset does not exist at all
  anywhere else on the site (#883).

  A member you may not see is now a **placeholder**: a lock, the word *Restricted*, and
  the owner's display name. Nothing else. Not the title: that is the whole point, and
  it is why the fields are **absent** from the response rather than blanked, so there is
  no empty-versus-withheld difference to read anything off. The permitted key set is a
  closed list (the membership row's own columns, a `restricted` flag, and
  `owner_display_name`), checked by a test that asserts the payload is a **subset** of
  it. No column of the asset record can cross that boundary, including one added next
  year; denylisting the fields we know about today is exactly how the SSO `config` blob
  leaked credentials (fixed in v0.8.0).

  The placeholder is **visible, not hidden**. Dropping the member from the list would
  have been the smaller change and it is the wrong one: it conceals that a restriction
  exists, and there would be nothing to attach "request access" to (#881, below).

  Who sees a member is now decided in one place for the three surfaces that expose one
  (post contents, collection contents, and IIIF collection manifests), and it is the
  conjunction of the two rules an asset already lives under: could you have opened that
  asset on its own, **and** are you entitled to its content tier (ADR 0064). The IIIF
  manifest was leaking a restricted member's title as its label to every signed-in
  caller; the check there had only ever run for anonymous ones. It now omits such
  members rather than showing a placeholder, because a IIIF collection's entries are
  links that viewers follow and a placeholder would be a broken one.

  **Search counted them too, which is worse than showing them.** A post's search
  document absorbed the text of every member, so a public post containing a restricted
  asset was returned for a phrase that appeared only in that asset's title. Nothing in
  the response named the asset; the *result count* was the tell, and a stranger could
  walk a title token by token off it without ever being shown a field. Post documents
  now include only members that everyone can see, and (separately, because a filter is
  only worth as much as its refresh) a post's document is now rebuilt when a member
  asset is restricted, unpublished or renamed, which nothing did before. Renaming an
  asset used to leave every post containing it matching the old name indefinitely.

  Wire-format change: `PostMember.asset` is absent on a restricted member and
  `PostMember.restricted` is new; `CollectionResource`'s asset-derived fields moved out
  of `required` for the same reason and gained the same flag. On a member you *can* see,
  every one of those fields is sent exactly as before.

- **A vulnerable copy of a small library no longer ships.** One of the packages bundled into
  the site pulled in an outdated version of `nanoid` with a known flaw. Five other copies in
  the same build were already on the fixed version — this one had simply never been refreshed
  (#1001).

  Nothing about it was reachable through a feature you use; it is the kind of thing found by
  scanning what ships rather than by anything going wrong. It is now on the fixed version, and
  the shipped bundle reports no remaining high-severity findings.

- **You can edit a file's details.** Title, description and tags were changeable through the
  API and through nothing you could click — there was no edit screen, and the card's edit
  entry was a placeholder that opened a "coming soon" box (#549).

  There is now an edit page, reachable from the card. If someone else changes the file while
  you have it open, saving tells you rather than quietly overwriting their work.

  Whoever owns a file can also publish, archive or restore it from there. That control only
  appears to people who can actually use it.

- **Signing in now shows the site in your language straight away.** An account set to French
  saw English until something else happened to reload the page (#869).

- **A read-only administrator role now exists.** Seven permissions for reading admin
  screens — federation peers, the access-request queue, licence status, activity history and
  others — had been defined for months and given to nobody. The only way to let someone read
  those screens was to make them a full super-administrator, which is the opposite of what
  those permissions are for (#958).

  There is now an **Auditor** role that holds them. Someone with it can look at those screens
  and change nothing; they still cannot reach anything a super-administrator does.

  One of the seven was deliberately left out. Approving an access request writes a permission
  chosen by whoever filed it, and nothing prevents a request asking for super-administrator —
  so giving that power to a read-only role would have created a way out of it. It stays with
  the roles that already had it.

  The audit, jobs and storage screens are readable by it too — their permissions had the same
  gap, and their own notes said all along that they existed for exactly this kind of role
  (#961). Reading the audit log does **not** include the personal details inside it; that
  stays a separate permission nobody was given.

  Someone given the job of managing asset-type permissions can now also find the page for it.
  It was reachable only by a full super-administrator, so the permission could be handed out
  with no way to use it.

- **Changing a post's small cover picture did nothing, and said it worked.** The field was
  documented, accepted, and answered "saved" — while leaving the picture exactly as it was.
  Everything behind it was in place; the one step that actually writes the value had been
  missed (#946).

  It now saves. And, like the main cover picture before it, you can only point it at a file
  you are allowed to open — a file you cannot see answers the same "not found" a made-up one
  does, so it cannot be used to work out which files exist.

- **You could be told you lacked permission when the server simply couldn't tell.** If working
  out what an administrator was allowed to do failed — a momentary database hiccup was
  enough — the answer came back looking exactly like "you are allowed nothing", and the
  admin area told them, in red, that they did not have permission to view the page (#956).

  There was no way to tell that apart from genuinely lacking access: not for the person
  reading it, and not for our own tests, which is why a nightly failure caused by it took
  four rounds of investigation to pin down.

  The server now says which of the two it means. Being unable to determine your permissions
  still shows you nothing you are not entitled to — that part was already right and has not
  changed — but it now reads as a temporary problem to retry rather than an accusation.

- **You could label a post with a studio you have nothing to do with.** Creating a post let you
  name any team on the instance as its owner, and nothing checked whether you were in it. The
  only thing standing in the way was that the team had to exist (#954).

  Nothing became visible that wasn't already — but the label is not just a label. A post
  attached to a studio can be edited and deleted by the people who manage that studio's work.
  So the field quietly handed strangers authority over your post, and put your post in their
  space.

  You can now only attach something to a team you actually belong to, or one you have been
  given the job of managing. A team that exists but isn't yours answers exactly the same as one
  that doesn't exist, so the field can't be used to find out which studios are on an instance.

- **You can put your own upload in a team.** Files could belong to a team — the permission
  rules, the team-only visibility tier and the whole management story were built on it — but
  there was no way to say so when uploading. Only the sample-data tool could do it, which meant
  a demo could show something the product could not actually do (#953).

  Uploading now takes an optional team, under the same rule as posts above. A file in a team can
  be seen by that team when marked team-only, and managed by whoever manages that team's work.

  ⚠️ **This is set when the file is created and cannot be changed afterwards.** Moving a file
  between teams changes both who can edit it and who can see it, so it needs its own thought
  rather than being folded in here.

- **A post's cover picture skipped the check its other pictures got.** Naming a file as a
  post's cover — rather than as one of its contents — was never checked against whether
  you were allowed to open that file. The contents had been checked since the previous
  release; the cover had not, on either creating a post or editing one (#941).

  Nothing was ever shown that shouldn't have been: a viewer who isn't entitled to a file
  still sees a placeholder with its real owner's name. What it allowed was the same
  **unwanted association** the contents check closed — building your post around someone
  else's restricted work without their say-so.

  Both paths now apply the same rule, and a file you can't open answers the same "not
  found" a made-up ID does, so the endpoint can't be used to fish for which files exist.
  Nothing is written when a cover is refused.

### Fixed

- **Editing the site's code shows your change again (contributors only).** On Windows machines
  running the development stack, saving a file did nothing: the page kept showing the old code
  no matter how many times you reloaded, and the only way through was restarting a container.
  Everyone working on this had absorbed it as "hot reloading doesn't work here" and worked
  around it for months (#993).

  Hot reloading was never broken. The file watcher simply could not hear about changes, because
  change notifications do not cross from Windows into the Linux container. It now checks for
  changes itself instead of waiting to be told, and edits appear as you save them. It also skips
  the production-build folder while doing so, which on a machine that has built the site once was
  most of what it was checking (#997).

  This affects contributors' machines only. It changes nothing about the released application.

- **The Undo notice no longer disappears when you delete a file from its own page.** Deleting
  a file worked, and it went to your bin as it should — but if you had arrived at the file
  from somewhere else in the app, the confirmation that appears with the **Undo** button was
  swept away in the same instant the page closed. You were left with no acknowledgement and
  no one-click way back; the only recovery was to go and find the bin yourself (#991).

  The notice now outlives the page that raised it, on every delete.

- **Your deleted things have a place now.** Anything you delete goes to a trash page in
  your account, where it shows what it was, when you deleted it, and how long until it is
  gone for good — and a Restore button puts it back where it was (#937).

  Something removed by an administrator or a team manager shows up there too, but without
  the button: restoring those needs a request, which is coming next. The page says so
  plainly instead of pretending the button was forgotten.

  What it never does is show you anyone else's trash, or let the page be used to find out
  what other people deleted.

- **Studios have a home page now, and you can follow them.** Eleven studios' worth of work
  was reachable only through admin screens or tag search. There is now a studio directory,
  and each studio has its own page — its posts, its files, its members (#684).

  Following a studio adds it to a rail beside your feed, so the studios you care about are
  one click away. Following is just a bookmark: it grants nothing, changes nothing about
  what you can see, and unfollowing removes only itself (#577).

  What a studio's page shows you is exactly what you could already see of that studio's
  work elsewhere — restricted pieces stay as placeholders. A studio page never widens
  anything.

- **One keystroke, one action.** Pressing an arrow key on a video inside a feed both stepped
  a frame *and* moved to the next post — two things at once, whichever you wanted. The same
  double-firing hit the info toggle, page-turns in the book reader, and every key while the
  whiteboard was open, where a shortcut ran the whiteboard's action and the video player's
  underneath it (#885).

  A key now belongs to the surface that actually uses it: arrows step frames on video and
  audio, and move between posts on everything else. The whiteboard, while open, owns its
  keys outright.

  Two advertised shortcuts that never existed now do: `[` and `]` change the brush size on
  the whiteboard, and Ctrl+F opens Find in the document reader. The shortcuts cheatsheet was
  corrected to match reality — one entry had been describing the double-firing as intended.

- **When the sample-data step dies in testing, it now leaves a verdict.** An intermittent
  database crash during our own nightly test runs had gone undiagnosed for weeks because
  nothing recorded what happened — by the time anyone looked, the evidence was gone. The
  failure now captures the container's state, the kernel's memory counters and the decisive
  log lines at the moment it happens, so the next occurrence names its cause instead of
  starting an investigation (#886).

- **"Oldest first" now actually shows oldest first.** The feed's sort toggle sent its choice
  to a server that never read it, so both directions returned newest-first. Now the order —
  and the paging underneath it — genuinely follow the toggle, and scrolling deep in either
  direction neither skips nor repeats a post (#868).

- **A typo in an upload no longer prints database internals.** Creating a file with a bad
  type, workflow state or upload reference answered with a raw database-constraint message —
  the kind of text that names tables and columns to whoever sent the request. All three now
  answer with a plain sentence naming the field. Nothing else changed (#966).

- **The page now tells assistive tech what language it is in.** A screen reader on a French
  session was reading French text with English pronunciation rules, because the page still
  declared itself English. It declares the real language now, the first paint arrives in the
  right language instead of flashing English, and signing out returns a shared machine to the
  default rather than leaving the previous person's language behind (#967).

- **Building previews no longer pushes the server into being killed.** A catalogue-wide
  preview rebuild could take the app to its own memory ceiling and have the kernel
  terminate it mid-run — leaving half-finished jobs and errors that read as though they
  came from somewhere else entirely (#887).

  Resizing a picture needs a scratch buffer sized by the **source**, not by the thumbnail
  coming out of it: a 6780×7071 photo costs 889 MB of scratch to produce its largest
  preview. Eight workers doing that at once put several gigabytes in memory at the same
  instant, and Go's collector sizes its own next run against that — so several more
  gigabytes of already-finished work piled up behind it. A measured rebuild peaked at
  93.6 % of the ceiling and touched it.

  Resizes now share a memory budget derived from the container's limit, so the cheap ones
  — nine in ten — never wait and only the expensive ones take turns. The 3D turntable
  sheet, which resized 36 same-sized frames and threw its buffer away between every one,
  now keeps one buffer for the set. The same rebuild peaks at 78.8 % and finishes in the
  same time (158 s against 163 s), and every preview it writes is byte-for-byte the file
  it wrote before.

  An idle server also holds a gigabyte less afterwards. Once a rebuild finished — no
  children left running, the Go side collected back down to 165 MB — the container still
  held **1.02 GB** it never gave back. That memory belongs to the C image encoder, which
  keeps a separate pool per thread and only ever hands back the first one. Capped at two
  pools, the same idle server settles at **0.14 GB**, with no measurable cost in time.

- **A container that renders previews for weeks no longer runs out of process slots.**
  Rendering shells out to ffmpeg, ghostscript, unar and a headless browser, and those
  spawn children of their own. The app cleaned up the programs it started directly, but
  the grandchildren they left behind had nobody to collect them: one rebuild ended with
  328 dead-but-not-collected entries, climbing and never released (#890).

  Nothing visible went wrong until the table filled, at which point the next thing that
  needed to start a program simply couldn't — a failure that looks like a broken render
  or a broken upload, not like a leak. A short-lived CI container never lived long enough
  to notice; the demo box runs for weeks.

  The image now starts a small init process that collects them. The same rebuild ends with
  none, and a program that fails still reports the exit code it actually failed with.

- **Renaming a file left the old name showing everywhere else.** Editing a file's title
  or description updated the file — and nothing else. Every post containing it, and every
  IIIF manifest describing it, went on serving the old text until the server happened to
  restart (#935).

  This is the same staleness that was fixed for deleting and restoring a file in the
  previous release, on the path people actually use every day. It survived because
  attention went to the dramatic operations: deletion looks like it should invalidate
  things, an ordinary edit doesn't.

  Permanently deleting a file had a related gap. Because the database removes a file's
  subtitle tracks and post memberships automatically, that cleanup happened in parts of
  the system that never ran any code — so they kept answering from before the deletion.
  Those caches are now told explicitly.

- **A public collection handed out its guest list.** Listing the access grants on a
  collection passed for the owner, for an administrator — and for **anyone at all with
  an account**, as long as the collection was `public`. Every grant row came back: who
  the collection had been shared with, at what permission level, by whom, and when it
  expires (#933).

  Marking a collection `public` is a statement about what is *in* it. It is not a
  statement about **who the owner individually shared it with** — that is information
  about the owner's working relationships, and it was reaching people with no connection
  to the collection whatsoever. Posts settled this same question a while back; the
  collection surface never got the same treatment.

  Listing a collection's grants now requires **write** access — owner,
  `collections.admin`, or `system.admin`. Someone who holds only a read grant can still
  use the collection; they no longer learn who else was let in. The two surfaces now
  apply the same rule.

- **You could put someone else's restricted work in your post.** Creating a post, or
  attaching a file to an existing one, checked only that the file *existed* — never that
  you were allowed to see it. Any signed-in account could name any file on the instance
  as part of its own post (#922).

  This never exposed the file itself: viewers who are not independently entitled see a
  placeholder carrying the real owner's name, exactly as before. What it allowed is
  **unwanted association** — attaching an artist's restricted work to your post without
  their consent, so that everyone who *is* entitled to see it meets it framed by you.

  Both paths now apply the same rule the collection surface already applied: you may
  attach a file you can actually read. A file you cannot read answers the same "not
  found" a made-up ID does, so the endpoint cannot be used to probe which IDs are real.
  Nothing is written when a member is refused.

- **Anyone signed in could edit or delete anyone's assets.** `PATCH /assets/{id}` and
  `DELETE /assets/{id}` checked one thing: that you were logged in. Not that you owned
  the asset, not that you had any standing over it — just that you had an account. Any
  account could therefore retitle, re-tag, rewrite the metadata of, or soft-delete
  **every asset on the instance**. Posts have gated on `posts.admin` and collections on
  `collections.admin` since they were written; assets were the outlier (#930).

  The damage was lopsided. Deleting took an account. **Undoing** took `system.admin` —
  so one ordinary user could remove a studio's entire library and nobody below a
  super-administrator could put it back.

  Both endpoints now answer **403**, and the row is untouched. You may edit or delete an
  asset if you own it, if you hold the new `assets.admin` capability, or if you are a
  `system.admin`.

- **`assets.admin` — manage a team's files without owning them.** A new capability for
  the case the owner asked for: *"a concept art director should be able to manage a file
  of someone on their team"*, while *"members shouldn't be able to change other
  member['s work]"*. Grant it **scoped to a team** and it covers that team **and every
  team beneath it** — a grant on a division reaches its squads without granting anything
  outside the division. Grant it globally and it covers the instance.

  It does **not** confer publication. Changing an asset's `status` is what decides
  whether a stranger can see the asset at all, so it is a decision about disclosure
  rather than about content, and it stays with the owner and `system.admin`. A team lead
  can fix your title; they cannot push your unfinished work live. The same line is drawn
  for posts: a *team-scoped* `posts.admin` can now manage its team's posts but can
  neither change a post's `visibility` nor **grant anyone access to it** — both are the
  same lever reached through different endpoints. (A global `posts.admin` is the instance
  moderator role and is unchanged.)

  Sharing a team with someone still grants you nothing over their files. Only the
  capability does.

- **Team-scoped moderators could not moderate.** `posts.admin` was only ever consulted as
  a *global* grant, so an art director whose grant was scoped to one team could not touch
  that team's posts. It is now scope-aware, the same way `assets.admin` is.

- **`posts.admin` and `collections.admin` were impossible to grant.** Both existed only
  as strings inside the server. Neither was ever a row in the capabilities table, and
  every grant path is foreign-keyed to that table — so granting either one, to a person
  or to a role, failed outright. The two moderator gates that read them could only ever
  be satisfied by a full `system.admin`. Both are now real capabilities you can grant.
  Doing so is still a deliberate act: neither is attached to any role, and seeding a
  capability gives nobody anything until an administrator hands it out.

### Added

- **You choose which details show on a file's card.** Cards showed one fixed line — the date —
  and nothing else, however much metadata a file carried. An operator can now mark any metadata
  field as "show at a glance", and it appears on the card across every view density (#552).

  Values read as words rather than as internal codes: a field set to `pass-1` shows as
  "Pass 1". Cards with nothing configured look exactly as they did before.

  Files shared from another server now say so, on the card itself — in the grid, the details
  view and the tooltip. They use the same card and the same layout as local work, because
  federated content is not second-class; but you can always tell whose it is.

- **Every metadata field now has its own settings page.** Editing a field meant expanding a row
  inside a nine-column table, with the form, the options list and the tree editor all competing
  for the same cramped space (#854).

  Each field now opens its own full-width page, which you can link to and bookmark. The list
  becomes a list again — five columns, three on a phone — and everything that used to be
  squeezed into a cell has room: the vocabulary editor, the extraction settings, the upload
  default.

  Several settings that had no screen at all are editable for the first time, tucked into an
  Advanced section so the everyday ones stay uncluttered. And a field that mirrors a file's own
  title or description now says so plainly, explaining why it behaves differently instead of
  leaving you guessing.

- **A file's title and description can no longer disagree with themselves.** Title and
  description existed twice over: once as the file's own fields, and once as entries in the
  configurable metadata list. Nothing connected them, so the moment anything wrote to the
  second one you would have had two answers to the same question and no way to tell which was
  right (#822).

  They are now one thing. The metadata entry is a window onto the file's real title, not a copy
  of it — edit either and you are editing the same value. The database itself refuses to store a
  second copy, so this cannot quietly come back through an import, a script, or a future feature
  that has not been taught the rule.

  Nobody had hit this yet, which is why it was worth fixing now: there was no divergence to
  untangle, only one to prevent. Editing a title through the metadata screen also now requires
  the same permission as editing the file, which was not previously true.

- **Your account has an activity log.** The site has recorded who did what since the first
  release, and the only way to read any of it was to be a site administrator looking at the
  whole log. There was no way to answer "when was my account disabled", or "did I really delete
  that", without asking someone (#600).

  **Account → Activity log** now lists what you have done and what has been done to your
  account, newest first, as plain sentences — "You deleted an asset", "Your account was
  disabled" — rather than the raw log an administrator reads.

  It shows the act, not the other person. For something you did, you see the details, because
  they are yours. For something done to your account you see what happened and when, and
  nothing else: not who did it, and not the note they wrote about it. That is the same line the
  bin already draws when it tells you an item was removed without naming the remover — being
  told about a decision is not the same as being handed the file on it. Sign-in locations stay
  where they were, on the sessions page, which is the screen that can also end them.

- **Files opened on their own page can be deleted.** The delete entry added earlier in this
  release only appeared when a file was being viewed inside a post. Open the same file by its own link —
  a shared URL, a search result, a collection tile — and the entry was missing, for its owner
  and for moderators alike (#987).

  It is there now, and it behaves the same everywhere: the same confirmation, the same reason
  box when you are removing someone else's work, the same **Undo**. Deleting a file this way
  takes you back where you came from, since the page you were on no longer has anything to show.

  The reason it was missing is that the entry had been attached to posts rather than to files.
  It now belongs to the file viewer itself, so every screen that can show you a file offers the
  same thing.

- **If a moderator removed your work, you can now ask for it back.** Your bin already showed
  items someone else removed, but they were a dead end — no way to ask about them, and the
  reason the remover wrote (which the delete dialog promises you will see) was never actually
  shown (#931).

  Both are fixed. Each removed item in your bin now shows the reason it was removed, and items
  you can't restore yourself carry a **Request restoration** button. The request goes to the
  person who removed the item — only they, or a site administrator, can approve it; approving
  puts the item straight back. You're notified either way.

  The approval is deliberately narrow: the person asking can never approve their own request,
  and approving one restores that one item — it grants no lasting permission of any kind.

- **You can delete things by clicking Delete.** The delete entries on files, posts and
  collections were placeholders — two opened a "coming soon" box and the third was a greyed-out
  button — so the whole delete-and-restore arc built over the last releases was reachable only
  through the API (#981).

  All three now work. A confirmation dialog asks first, and when you delete someone else's
  work — something moderators can do — it also asks for a reason, which the owner will see.
  Deleting your own work skips that question; nobody needs to explain a deletion to themselves.

  After a delete, a small notice appears with an **Undo** button and a link to the bin, so a
  slip is one click to take back. And the bin gained a second tab, **Deleted by me**: if you
  removed a colleague's file, the undo right was yours, but the only bin it appeared in was the
  owner's — where it showed as not-restorable. Now the person who can undo a deletion can also
  find it. The new tab lists only your own past deletions and shows no more about each item
  than the delete itself already did.

- **When the server runs out of memory, it now leaves something to read.** The app was being
  killed by its own container ceiling roughly eleven times in sixteen hours, and from outside
  the process there was no way to tell an honest peak from a slow leak — both climb, both die
  at the ceiling. The previous answer was to raise the ceiling, which turns one of those into
  "fine" and the other into "the same crash, later" (#888).

  The server now writes a memory line every fifteen seconds carrying three different views:
  what the Go runtime thinks it is using, what the container is actually charged (the only
  number that decides whether it gets killed), and a per-command breakdown of the helper
  programs it has spawned — ffmpeg, ghostscript, headless Chromium and the rest. Those three
  regularly disagree by gigabytes, and the third is what explains the gap.

  When the container passes 80 % of its ceiling it also writes a heap profile and a full
  stack dump to a small ring of files that keeps the five most recent and deletes the rest.
  Nobody has to be watching, and nothing has to be switched on beforehand.

  The boot log now states the memory ceiling actually in force and where it came from, read
  back out of the running process rather than from what was intended.

  Every part of this is adjustable, and switching it off is one setting — see
  `AA_MEM_SAMPLE_INTERVAL` and its siblings in `docs/install/config/aa.env.example`.
  Profiles land in a container-local directory and never under the storage root, because a
  heap profile contains whatever the server was holding at the time.

- **Publishing can be handed to someone other than the owner.** Making a file live, retiring
  it, or bringing it back were reserved to whoever uploaded it and to system administrators.
  A team lead trusted to manage a library could edit and delete files, and could not publish
  one (#938).

  Three separate permissions now exist, and each covers only the moves it names — publish,
  archive, un-archive. Someone given the power to retire work cannot use it to make work
  public, which matters because making a file **live** is what makes it visible to people
  who are not signed in. That one act always requires the publish permission, by whichever
  route it is reached.

  The two halves of managing a file are also separated now. Being trusted to publish does
  not carry the power to rewrite a title, and being trusted to edit does not carry the power
  to publish. Previously the two came bundled, which is why neither could be delegated on
  its own.

  ⚠️ **Currently this only works for permissions granted across the whole instance, not for
  ones scoped to a single team** — nothing yet assigns a file to a team, so a team-scoped
  grant has nothing to match against. Being fixed (#953).

- **Someone who manages your team's files can now read their details — but still can't
  open them.** A team lead with permission to edit, delete and restore their team's work
  was, until now, shown the same blank placeholder as a stranger. They could rename a file
  they had never been allowed to see, and delete one they had never been shown (#939).

  They now see the **written details** — title, description, tags, the rest of the
  metadata — for exactly the files they are entitled to manage. They still cannot see the
  **picture**, not even the blurred preview, and still cannot download the original. The
  result is a fuller placeholder rather than an open door.

  This deliberately does not turn a management permission into a viewing permission. Those
  remain separate: being trusted to tidy up a library is not the same as being cleared to
  look at everything in it, and a great many studios need exactly that distinction for
  work under embargo or licensed from someone else.

  A permission granted on a parent team reaches the teams beneath it, as it already did
  everywhere else.

- **You can undo your own delete.** Assets, posts and collections now record **who**
  deleted them, and restoring is no longer administrators-only: if you deleted it, you
  can put it back. If someone else deleted it, you cannot — you ask for it back instead,
  which is the case the owner described as *"users should be able to recover their own
  deleted files, unless deleted by an admin. Then they would need to request for
  restoration"* (#931). The request-and-approve flow for that second case is not built
  yet; #931 stays open for it.

  Whoever could delete a thing can now reverse themselves, including a team lead acting
  under a scoped `assets.admin`. Anything deleted before this release, and anything
  removed by the automatic retention sweeper, has no recorded deleter and remains
  restorable by a `system.admin` only.

- **An asset you cannot open no longer hands you its metadata.** A `restricted` asset
  owned by someone else refused you its **bytes** — `/file`, `/download` and every
  `/variants/*` returned 404, correctly, and always had. It then described itself in full
  through every surface that lists it. `GET /assets/{id}` returned **200** carrying the
  title, the description, the complete SHA-256, the exact byte size, the original
  filename and the whole free-form `metadata` blob. Browse returned the same. Search
  returned the title and description; the autocomplete would **complete that title from a
  prefix**, letter by letter; and the sensitivity facet counted the asset as
  `restricted 1`. The card on screen said "restricted" the whole time — the API behind it
  did not (#899).

  The hash was the sharpest of these. It is a content identifier, so it confirms whether
  a file you already hold is the same one, and it would have survived any later
  tightening of the other fields.

  An asset you may not open now returns a **placeholder** carrying exactly three things:
  its id, a `restricted` marker, and **the owner's display name**. Nothing else — not the
  title, not the file type, not the dimensions, not the thumbnail blur. Fields are
  **absent** rather than blanked, so you cannot tell "withheld" from "genuinely empty" and
  infer from the difference. The same shape now comes back from the single asset, the
  browse list, a search hit, the similar-assets panel and a post or collection member —
  one rule, `visibility.FieldsReadable`, in one place, rather than a version of it per
  surface. Autocomplete is the one exception, and it drops the row instead: a completion
  *is* the title, so there is nothing to withhold.

  **The row is still there**, which is the half worth stating. Sensitivity gates content,
  not rows (ADR 0064), so a restricted asset stays in your feed and in your search
  results as a placeholder with its owner's name on it. That is deliberate: you are meant
  to be able to tell there is something there you cannot see, or "request access" has
  nothing to point at.

  **Nothing changes for people who can already open the asset.** Its owner sees their own
  work in full at every tier, including drafts; so do administrators and the read-all
  content role the public demo runs on. The facet counts moved with the same rule — they
  now count what *you* can open, so you still see `restricted 3` for your own work and no
  longer see a count of other people's.

  The viewer also stops offering a **Download original** button for an asset whose bytes
  it knows it cannot fetch. The download always 404'd; now it is not drawn.

  No-spec-impact for federation — asset metadata was never sent to peers. **Wire-format
  change:** the `Asset` schema's `required` list shrank to `id` and `restricted`, because
  a contract that demands `title` and `file_hash` cannot express a payload that withholds
  them. Every field a readable asset carried, it still carries.

- **You can only put something in a collection if you can actually see it.** Adding an
  asset to a collection was authorised against the **collection** — "is this your
  collection" — and never looked at the asset at all. Anyone who could create a
  collection could therefore pin any asset on the instance, including one they had never
  been allowed to view, given nothing but its UUID (#882).

  Adding now requires the asset to be **readable by you**: it has to exist, not be in the
  trash, and you have to be entitled to its content under its sensitivity tier — the same
  standard that decides whether a collection member renders for you at all, rather than a
  second, slightly different rule that could drift from it. Your own work is unaffected at
  every tier, including drafts.

  **Collecting other people's work still works**, which is the half worth stating: if you
  can view it, you can collect it. That is the whole point of the feature, and this only
  removes the cases where you could collect something you could never open.

  It also closes a probe. An asset you cannot read and a UUID that does not exist now
  produce the **identical** response — same status, same body — so the endpoint can no
  longer be used to confirm that a guessed asset id is real. Nothing was exposed by the
  old behaviour: a member you cannot read has rendered as a placeholder carrying only the
  owner's name since #883. What it leaked was **existence**, and what it broke was the
  integrity of the collection itself.

  No-spec-impact. Removing from a collection is deliberately unchanged and still needs no
  readability check: it only un-pins a row from a collection you already own, and gating
  it would strand a member whose sensitivity was raised after you collected it.

- **Sharing a collection with another instance now shares only the members you own.**
  A federated share on a collection granted the peer scope over **every** asset in it,
  and the only ownership check in the system sat on the container: you may share a
  collection because you own the collection. Nothing then re-checked the contents. The
  membership lookup that walks collection → asset carried no constraint on who owns the
  member at all (#893).

  Put someone else's asset in your own collection — which the API already allows, since
  adding to a collection is authorised against the collection and never against the
  asset — share the collection with a peer, and the peer was granted scope over an asset
  that was never yours to share. This matters more than the equivalent mistake against a
  local reader: a peer is a **separate instance**, which takes its own copy of that
  decision and can act on it afterwards — there is no single place to take it back.

  A container share now confers scope on a member only if the share's grantor could have
  shared that member **directly** — they own it, or they hold `system.admin`. That is the
  same pair of conditions the grant endpoint already enforces, and it is now asked from
  one place rather than two, so the two answers cannot drift. An asset with no local
  owner — a federated mirror, a system import — is nobody's to re-share and is refused.

  **Sharing a collection of your own work is unchanged**, which is the half worth
  stating: the fix is per member, not per collection, so a shared collection still
  carries every member its grantor owns, and an admin's share still reaches everything.
  A refusal on this ground carries its own reason — `grantor_not_owner` rather than the
  misleading "no share row" — so an operator reading a rejection can tell "the grant was
  never the grantor's to make" from "there is no grant".

  Nothing was exposed in a shipped release: the decision function this fixes has no
  caller yet — the inbox dispatcher does not consult it, so no inbound activity has ever
  been admitted or refused by it. The guard lands **before** that wiring and before the
  change that lets a collection hold someone else's work (#882), so the window in which
  the hole would have been reachable never opens. No-spec-impact — no wire format
  changes, and no existing share row is revoked or altered.

- **Three known CVEs stop shipping inside the published image, and the blind spot that
  let them sit there is closed.** `ip-address` — one **high**, two medium — reached us
  through puppeteer's proxy-resolution chain in the headless three.js preview renderer.
  That renderer is not developer tooling: both the release Dockerfile and the
  local-compose one install `scripts/threejs/package-lock.json` and copy the resulting
  `node_modules` into the runtime stage, so the vulnerable code was in the artifact an
  operator would actually run. It is now at 10.4.0, a plain transitive bump — the two
  direct dependencies, `puppeteer` and `three`, are untouched, and no `overrides` block
  was needed, because the range `socks` already declares admits the patched version.

  **The reason these sat open is the part worth fixing.** Dependabot raises security
  *alerts* for any lockfile in the repository, but it only opens a *fix* PR for
  directories listed in its config — and that config watched four directories, none of
  them this one. Nothing was ever going to bump it. `scripts/threejs`,
  `scripts/dogfood/ui` and `seed/scripts` each have their own `package.json` and
  lockfile and are now watched on the same weekly cadence as `web/`; the two
  `infra/docker/` images are now watched alongside the root Dockerfile, which the docker
  updater never covered because it does not recurse into subdirectories. Without that
  second half the next advisory would have waited exactly as long as these did.

  No behaviour change: the renderer's own smoke test — chromium launching and rendering
  all ten model formats, which is the code path the proxy chain sits in — passes against
  a locally built production image. No-spec-impact (#905).

### Changed

- **A search no longer answers with a shelf of things you did not ask about.** The
  **Featured** rail — the curated strip of collections an operator pins to the hub — sat
  at the top of the browse page whether or not the page was still browse. Typing into the
  navbar search box takes you to the same route with a `?q=`, so your results arrived
  underneath a row of curated collections that had nothing to do with what you typed, and
  the first thing on screen after a search was the thing you were looking at before it
  (#908).

  The rail now renders on **unfiltered browse only**. Search results are just the results.

  Nothing else changes about it. An unfiltered browse still opens on the rail for
  everyone, signed in or not — for a signed-out visitor it is the entire landing page
  (posts are members-only), which is the case the rail exists for and the one worth being
  careful about (ADR 0065, #417). Changing view mode, sort direction or the feed pill
  keeps it, because those rearrange the same set of posts rather than asking a question.

- **Creating a collection no longer asks you a question it already knows the answer to.**
  The New collection dialog offered four visibility buttons — Private, Org-only,
  Followers, Explicit share — pre-selected to **Private**, which is precisely what the
  server picks when you say nothing. It was a required-looking decision, in front of a
  collection that did not exist yet, whose default was already the safe answer and which
  is a click away from being changed afterwards from **Edit details** (#914).

  The dialog now asks for a name and a description. It says what you get — collections
  start private — instead of asking you to choose it.

- **Searching no longer feels like leaving the app.** Everywhere else in artist-alley,
  work is a wall of tiles: the artwork itself, at the size you chose, with the hover
  preview and the view mode you were last using. **/search** was the exception. It
  returned a column of text rows — a title, a line of description, and `score 1.000`
  beside each one — in a narrow column with a fixed filter rail down the left. The same
  piece of art you had been looking at as a tile a second earlier came back as a line of
  type. Search results are now the SAME grid, the SAME cards, and the SAME view modes as
  browse: grid, masonry, feed, thumbnail. Switch the home feed to masonry and your
  searches are masonry (#850).

  That was not a styling change. A search hit only ever carried a title, a summary and a
  blur-up thumbnail — nothing a tile could be drawn from — which is why the page rendered
  text in the first place. A hit now carries what a card needs: the file type (so the
  video and 3D badges appear and the hover scrub plays), the responsive image rungs, the
  recorded dimensions that let a masonry tile reserve its shape before the image loads,
  and — for a post — its cover art, its like and comment counts and how many pieces it
  bundles. A collection hit carries its visibility so the tile badges it. **None of that
  reaches a caller who cannot open the asset**: a restricted result is still a
  placeholder carrying its id, the marker and the owner's name, and nothing else. The
  widening went *through* the same permission check the rest of the app uses, not around
  it.

  Three more things changed with it:

  **The filter rail is gone.** It was a fixed 16rem column that could not fit beside a
  grid on a phone, so /search scrolled sideways at 390px (#901). Facet counts now open in
  a panel — the same panel at every width, so there is nothing to retrofit for small
  screens later — and the kind filter (**Everything / Artwork / Posts / Collections**)
  sits as chips over the results, where it filters for real and stays in the URL so a
  filtered result page is a link you can send someone. The facet counts themselves are
  counts, not controls: the search API accepts no facet filters yet, and the checkboxes
  that used to sit beside those numbers never filtered anything.

  **The advanced query builder is a panel, not a page.** It used to be its own
  destination at `/search/advanced`, which made "advanced" a separate *mode* of
  searching — you left your results, built a query somewhere else, and arrived back at a
  different page. It now opens over the results you are already looking at and composes
  the same query. Reverse-image search moved with it. `/search?advanced=1` opens it
  directly.

  The button beside the navbar search box changed with it. It read **Advanced search**
  and it has always gone to `/search` — so the label named a page that no longer exists,
  while the place it opens is now simply where you search. It reads **Search**, and it
  **carries whatever you have typed in the box** rather than dropping it: a control named
  after a search box next to it, that navigated away and lost your query, would be a
  trap.

  **The relevance score is no longer printed on every result.** An artist does not need
  to be told that their own drawing scored 1.000; the ordering it describes is the
  ordering on screen. Thumbs-up / thumbs-down feedback is still there, on hover over the
  tile.

  Results also use the whole window now instead of a ~1150px column, which on a wide
  display is the difference between five tiles and eleven.

  No-spec-impact for federation. **Wire-format change:** a `/search` hit's `extra` object
  gained per-type presentation fields, and its `thumbhash_b64` key is now spelled
  `thumbhash` — the name every other endpoint uses for the same value.

### Added

- **The feed no longer shows you doors you cannot open.** Since #899 and #883, a piece of
  work you are not entitled to see comes back as a **placeholder** — a tile that names its
  owner and says, in effect, "there is something here, and it is not for you". It is honest
  about what exists, and it is what #913's **Request access** button has to sit on. But on
  an instance where a lot of work is restricted, a feed can be mostly placeholders, and
  that is a wall of locked doors rather than a gallery. On our own seed data one account's
  feed was 82 posts of which **27 were entirely placeholders** — a third of the grid.

  So the browse feed **leaves them out by default** (#891 built it, #921 made it the
  default). The line we settled on, which is why the other screens behave differently: a
  placeholder belongs where you **asked a question** or **opened a container** — not where
  you were handed a feed.

  Three things happen in the feed, and the third is the one that took the thought:

  - A restricted item is **left out** of a post rather than drawn as a placeholder.
  - A post whose items are **all** restricted drops out of the feed entirely. The
    alternative — an empty card where a post used to be — is worse than the placeholder it
    replaced.
  - **Your own posts never disappear.** A post you wrote can contain someone else's
    restricted work, so the rule above, applied literally, would delete your own post from
    your own feed. It does not. Your post stays, with its restricted items hidden like
    anyone else's.

  **Where the placeholders still are, unchanged:** **open** a post and you see them, and
  can still ask for access. Look inside a **collection** and you see them there too — so
  you can tell there is restricted work in a project without it flooding your feed. Neither
  of those is an oversight. The reason an all-restricted post leaves the feed is that an
  empty card is worse than a placeholder, and hiding the items on the post page itself
  would put that empty card back on the one screen the rule could not reach.

  It cannot show you anything you could not already see. The rule about what you may read
  runs first and is completely untouched by this; the feed only decides how much of its own
  answer to draw.

  **Want them back?** **Settings → Preferences → Feed filters → Show items I don't have
  access to** restores the old feed exactly, placeholders and all. The trade is stated in
  the setting's own help text rather than left to be found: **Request access** lives on the
  placeholder tile, so while that setting is off the button is not in your feed — open the
  post, or a collection it is in, to ask.

  The setting travels with your account, so it is the same on every device you sign in
  from, and it applies from the first frame of the page rather than after a flicker.

- **You can now share a post with someone.** Three rounds of work built the whole
  receiving half of post sharing — an ACL row on a post grants read (#667), the person you
  share with gets a notification and the post lands on their "Shared with me" (#875), and
  they cannot enumerate the rest of the guest list (#876). All of it worked, and there was
  no way to create a grant. `GET/POST/DELETE /posts/{id}/acls` had **zero callers in the
  frontend**; "Share" on a card copied a link (#880).

  Posts now have **Manage access…**, on the post's own ⋮ menu and on the ⋮ of a post card
  you authored. It is the same dialog collections have always had, generalised rather than
  copied — one share surface for both, so the next change lands in one place.

  Three things the dialog does that the collection-only version did not:

  - **You type a username, not a database id.** The field used to be free text
    placeholdered "id or username", and a username typed into it wrote a row that granted
    nothing and notified nobody — the grant is keyed on the numeric user ref, which the
    typed name never matched. The name is now resolved before the grant is written: a
    typo is an error on screen, not a dead row nobody sees. The list of current grants
    reads back as names too, so you can tell who you shared with.
  - **A share can expire.** Never / 1 hour / 24 hours / 7 days / 30 days, or a date you
    pick. An expired grant stops granting on its own — the read rule checks it, so there
    is nothing to come back and revoke — and the post drops off the other person's
    "Shared with me" when it lapses. Expiry was always settable through the API and never
    offered in the app.
  - **It only offers grants that work.** The picker used to offer *user*, *role* and
    *team*. Only *user* confers anything: role and team are ADR 0010 Layer 5 and are
    unimplemented on both the post and the collection read rule, so those two options
    recorded a row that looked like access and was not. The dialog now grants to users
    only. Any role or team row already in a list is still shown, marked as granting
    nothing yet, rather than quietly hidden.

  Unchanged: who may grant (the author, or `posts.admin` / `system.admin`), what a grant
  confers, and who may see the guest list. This is an entry point onto the existing rules,
  not a new one.

- **A restricted item that says "no" now also says "you can ask".** A restricted asset you
  cannot open renders as a placeholder carrying its owner's name and nothing else (#883,
  #899). That was the whole of it: the tile stated a refusal and offered no way past it,
  and the request workflow behind it — a full typed lifecycle with a requester list, an
  approver queue and a decision dialog — had **no entry point anywhere in the app**.
  Nothing in the frontend had ever called `POST /assets/{id}/request-access` (#881).

  The placeholder now carries a **Request access** button, on the grid tile and on the
  restricted member inside a post. It opens a short dialog — an optional line about why
  you are asking — and files the request. Signed-in viewers only: an anonymous visitor
  has no account to ask from, so they get the plate as before rather than a button that
  cannot work.

  **The placeholder still leaks nothing.** The button's label, its aria-label and every
  word of the dialog are fixed strings plus the owner's display name. The asset's id is
  posted and never rendered. The rule is the owner's — *"the placeholder should never
  leak info. Not even title. Only the owner's name."* — and it is now held by a test that
  takes every string the tile puts in the DOM, attributes included, and requires each one
  to be on an allow-list, so a field added later fails by default instead of shipping.

- **Someone is told when a request arrives, and the artist can answer it themselves.**
  Two gaps made "request access" a message into a void even once it could be sent.

  **Nobody was notified.** The only notification in the request lifecycle fired on the
  *decision*, to the requester. Creating a request pinged no one — the approver queue
  filled in silence and `/admin/requests` was a page you had to think to visit. A new
  request now notifies the asset's **owner** and every approver, through the existing
  notification pipeline, so it inherits your channel preferences and block settings. The
  notification carries ids and nothing else: no title, no filename, not even the reason
  you wrote.

  **The owner could not decide it.** Deciding required `share.grant` or `system.admin` —
  operator capabilities an artist has no reason to hold — so the person with the
  strongest claim to answer a request about their own work was the one person who
  couldn't, and every request routed through an administrator who knows nothing about
  the piece. An asset's owner can now grant or deny requests on their own assets, from a
  new **Requests for your work** section on **/account/requests**, holding no capability
  at all. The section appears only when there is something to decide.

  That widening is deliberately narrow. A request names a capability, and that name is
  chosen by the *requester* — so an owner who could decide any request could be talked
  into granting `system.admin` from a panel that looks like it is about a picture. An
  owner can therefore decide only requests naming `content.access.request`, the code the
  Request access button submits, which grants nothing on its own. Everything else still
  needs a real approver.

  **Asking twice is not asking twice.** Repeating a request you already have pending
  returns the one you already sent, rather than filing a duplicate the approver would
  have to deny. A request that was **denied** does not block a new one: a refusal is
  final for that request, not for you.

  **What approval does not do — and we say so in the app.** Granting a request records
  that the owner agreed. It does **not** currently reveal the asset, because there is no
  way yet to say "this one person may view this one asset" — capability grants have no
  per-asset scope, and the only capability that opens restricted content opens *all* of
  it. That is a known deferral (ADR 0064), tracked as #912. Both the request dialog and
  the decision panel say it in as many words, because a granted request that silently
  changes nothing would be worse than no button at all.

- **Four more tiles on your account page now lead somewhere.** The grid at
  **/account** has always drawn every tile it knows about, whether or not the page
  behind it existed, so a good number of them were a click into a "coming in a later
  phase" panel. Four of those are now real (#600):

  **Account → Following** lists the people you follow and the people who follow you, on
  two tabs, with the date each connection started and an *Unfollow* button on your own
  list. Clicking anyone opens their profile. There is no *remove a follower* button:
  blocking is how you sever an incoming connection, and that lives on the profile page.
  Read-only over endpoints that already existed — `GET /users/{ref}/following` and
  `GET /users/{ref}/followers`, plus `DELETE /users/{ref}/follow` for the button.

  **Account → Keyboard shortcuts** is the cheatsheet, and this is the first time an
  ordinary signed-in user can reach one: the existing copy sits under **/admin/help**,
  which shows a "no permission" panel to anyone without an admin capability. It also
  got considerably longer, because the old list only covered video playback and the
  search box. It now documents the viewer's navigation keys, the ebook reader, sprite
  sheets, and the whole whiteboard — tools, clipboard, and zoom — grouped by where each
  key works, with the caveats spelled out (there is no global shortcut; arrow keys mean
  two things at once on a video in a feed; the whiteboard's F wins over the viewer's).
  Every row was checked against the handler that implements it, and rows for keys we
  never bound were dropped, including the old *Esc = exit fullscreen* line. Operators
  see the same list at **/admin/help/shortcuts** — it is one catalogue rendered twice.

  **Account → Help & support** points at the documentation site, the cheatsheet above,
  and the project's issue tracker. It deliberately does not mirror the /admin/help
  section, because every link there needs an admin capability to open.

  **Account → Access requests** is not new — the page has existed since 1.17.E — but it
  had no entry in the account menu, so nothing anywhere in the app linked to it. You
  could only reach it by typing the URL. It now sits next to *Shared with me*, which is
  its natural pair: one is access someone gave you, the other is access you asked for.
  Requesting access from an asset you cannot open is still a separate piece of work
  (#881).

  Still placeholders, because each needs a backend that does not exist yet: bookmarks,
  drafts, trash, activity log, stats, subscriptions, connected accounts, and AI
  preferences. No-spec-impact.

- **A post shared with you now tells you, and stays somewhere you can find it.**
  Since #667 a share genuinely grants read, but nothing announced it and nothing
  collected it: no notification was sent, and the browse grid shows the walled-garden
  `org-only` tier whatever you have been granted, so a shared post never appeared in
  it. Sharing only worked if the sharer separately sent you a link (#875).

  Two things change. Granting a person read on a post now sends them a notification —
  *A post was shared with you* — naming the post and linking straight to it, delivered
  through the same channel preferences and block rules as every other notification, so
  you can mute it in Account → Preferences like any other event. And **Account → Shared
  with me** is a new page listing every post someone has given you access to. Access
  that lapses or is revoked drops off that page immediately; there is nothing to tidy
  up. Grants to a `role` or `team` name no single recipient and notify nobody, matching
  the fact that they do not grant read yet either.

  The browse feed is deliberately unchanged. Shares are few and important, which makes
  them worth announcing rather than burying in the busiest grid in the app — every
  comparable tool reaches the same conclusion. New endpoint
  `GET /account/shared-posts` returns the same `PostList` shape as the feed; new
  notification verb `post_shared_with_me`. (Finding a shared post by *search* was a
  separate rule that did not honour grants; that is fixed below, in the same release,
  by #873.) No-spec-impact.

### Fixed

- **Deleting an asset now removes it from the posts it was in.** Deleting an asset
  reported success, and the asset really was deleted — its bytes stopped being served and
  it left the browse grid. But every **post** that included it went on showing it: the
  title, the description, the full SHA-256, the byte size, the dimensions, the metadata.
  Not a stale thumbnail — the whole record, served fresh on every request, to everyone,
  indefinitely. Restarting the server was the only thing that cleared it (#920).

  The database was right the entire time; the query that lists a post's contents has
  always skipped deleted assets. What was wrong is that deleting an asset never told the
  posts holding it that their cached copy was now wrong, because deleting an asset does
  not touch any post. Now it does, and so does **restoring** one — restore had the mirror
  image of the same fault, where an asset you brought back stayed missing from its posts
  until a restart.

  Worth stating plainly: for as long as a post outlived the asset in it, "delete" did not
  mean deleted anywhere someone was looking at that post. No-spec-impact; no wire-format
  change.

- **Sharing something with a username no longer silently does nothing.** `POST
  /posts/{id}/acls` and the collection equivalent take a `principal_id`, and that field
  wants a numeric user **reference**, not a name. Passing a username — the obvious thing
  to pass — was accepted, stored, and answered **204 No Content**, exactly as a successful
  share does. Nothing was shared. The row could never match anyone, the person was never
  notified, and there was no way to tell from the outside: the grant appeared in the
  access list looking real (#916).

  The API already knew. The notification step parses the same value, and when it failed to
  it wrote a line to the server log and returned — after the useless row had been written.
  It now rejects the request with **400** and says what the field wants, and writes
  nothing.

  The same check covers asset-type ACLs, where a role or team id must be a UUID.

  **`role` and `team` grants on a post or collection are now refused** rather than stored.
  They were in the same position as a username: recorded, and matched by nothing, because
  group-based access to content is not built yet. They now return 400 saying so. Grant to
  individual users instead. (Asset-type ACLs are unaffected — role and team work properly
  there and continue to.)

- **A post with nothing attached to it now opens.** Not "renders badly" — did not open at
  all. It showed a loading shimmer, forever, on a blank screen: no title, no description,
  no comments, no author, and for its own author no **Edit post**, no **Delete post** and
  no **Manage access**. Behind that shimmer the page was re-requesting the post as fast as
  the network would carry it — **over 1,600 requests in six seconds**, measured, for as
  long as the tab stayed open (#918).

  Two faults stacked, and it took both to hide either. The post loader skipped a re-fetch
  when it was already showing the post you asked for **and had at least one item to show**;
  for a post with no items that second half was never true, so it re-fetched, which
  re-rendered, which re-fetched. And every scrap of post detail — the header, the author,
  the ⋮ menu — is contributed by the viewer's details panel, which the shell only mounts
  when there is an item to view, so the empty state was a single grey sentence and nothing
  else.

  A post reaches this state without anyone doing anything strange: its last attachment gets
  deleted, or it never had one (a text post, ADR 0073). It now loads once and renders the
  post — description, likes, comments, and the author's own full menu — beside a plain "no
  assets in this playlist".

- **The ⋮ menu on a post no longer keys off how many items the post has.** The whole menu
  was drawn only when there was at least one visible item. The guard was about the
  **items**; the menu is about the **post**. The actions that operate on the contents (add
  all to a collection, download all, tag all) are still hidden when there are no contents.
  Everything that operates on the post — edit, delete, **Manage access** — stays (#918).

- **Share is no longer offered on a collection that is not yours.** The action toolbar's
  owner-only block closed one button early, so **Share** was drawn for every reader.
  Clicking it opened the dialog, and the server — correctly — refused with *"not the
  collection owner"*, which since #915 is now visible rather than silent. Nothing leaked;
  it was simply an offer that could not be accepted, and the refusal was the first anyone
  heard of it. Share now follows the same ownership rule as Edit and Upload here. **Copy
  link** is unchanged for everyone: if you can open a collection, you can link to it
  (#918).

- **A post you can read is now a post you can find.** Search asked a narrower question
  than the feed did. Browse, `GET /posts/{id}` and the post-by-asset lookup all applied
  the real rule — your own posts at every tier, public and **org-only**, `followers`
  posts by people you follow, `private` posts if you moderate, and anything explicitly
  **shared with you** — while `/search`, the search **facets** and the search-box
  **autocomplete** applied only "public, or written by me". Everything else was dropped
  from your results. No error, no message, no empty state that explained itself; the
  post was on your feed and simply did not exist as far as search was concerned (#873).

  `org-only` is the default tier for a post, so in practice most of the corpus was
  unfindable. Typing a post's exact title returned nothing. The tag counts beside your
  results were computed the same way, so a tag that appears only on org-only posts read
  `0` or went missing entirely — and an undercount looks exactly like a correct count.
  Autocomplete would not complete a title it had no business hiding.

  All four surfaces now compose **one expression of the rule**, in one place, so they
  can no longer answer differently. **This widens what search returns.** It returns more
  posts than it did — specifically, the posts you could already open from your feed and
  from their own page. It does **not** widen who may read a post: a post becoming
  findable does not make its restricted members' fields readable, an expired share still
  grants nothing, and administrators' trash view still applies the same authorization it
  did before. Nothing became readable that was not readable yesterday; things you could
  read became reachable through the search box. No-spec-impact for federation.

- **The app container's memory ceiling was too low, and it was killing itself.** On
  our own CI host the app process was OOM-killed by the kernel roughly once every 90
  minutes — eleven times in sixteen hours — always against the container's *own*
  ceiling, never because the machine was short of memory (that host had 40 GiB free
  throughout). A process that dies mid-render leaves connection errors, half-written
  data and timeouts behind it, so this was showing up as a scatter of unrelated-looking
  failures rather than as one problem.

  **The ceiling changed, so operators who did not set it get a new default:**
  `AA_APP_MEM_LIMIT` is now **8g**, up from 4g. Measuring a ~150-asset preview render
  storm put the peak at **5.4 GB** — which the old 4 GB default cannot hold at all, so
  any instance that renders previews was relying on the kernel's mercy. `mem_limit` is
  a ceiling and not a reservation, so a machine that never reaches it gives up nothing.
  If you pinned `AA_APP_MEM_LIMIT` yourself, your value still wins, and 4g is now known
  to be too small for preview work.

  **`AA_GOMEMLIMIT_RATIO` has been 0.9 and is now 0.8** — the share of that ceiling
  handed to the Go runtime. The reserve is not spare change: preview rendering shells
  out to ffmpeg, ghostscript, ImageMagick and a headless-browser 3D renderer, all of
  which live inside the same container and were measured holding a full **1.0 GB** at
  peak, none of it visible to the Go runtime's own accounting. 10 % of the ceiling
  never covered that.

  **And `AA_GOMEMLIMIT_RATIO` now actually does something in Docker.** It was
  documented as a knob but was never passed into the app container, so setting it had
  no effect on any containerised deployment — the process never saw the variable. It is
  forwarded now (#887).

  The peak itself is untouched by any of this: 3.3 GB of it is live, in-flight render
  buffers that no garbage collector can shrink. Bounding *that* is a separate piece of
  work. No-spec-impact.

- **Two account tiles were filed as unbuilt long after their pages shipped.** *Saved
  searches* and *Messages* were still marked "not built yet" in the account menu's
  registry even though both pages had been working for releases. **Nothing on screen
  changes** — the tile grid never filtered on that flag, so both tiles were already
  visible and already opened their real pages. This is bookkeeping, not a feature, and
  it is listed only because the flag now has teeth: a tile claiming to have a page is
  checked against the actual route tree on every test run, so the next tile that
  ships — or that is marked ready a release early — fails the build instead of waiting
  for someone to click it and get a 404. Three tiles carried a wrong flag for a full
  release with no signal at all (#600). The `mscrnt/artist-alley` GitHub links on the
  admin help pages, left over from the move to the `Artist-Alley-Org` organisation, now
  point at the current URLs. No-spec-impact.

- **Sharing a post no longer shows the recipient the rest of the guest list.** Wiring
  grants into the read rule (#667) had a side effect nobody wanted: `GET
  /posts/{id}/acls` let anyone who could read a post list its grants, so sharing a post
  with one person disclosed to them everybody else it was shared with, who granted each
  one, and when each expires (#876). Any signed-in user could do the same for any
  `org-only` post.

  Listing a post's grants now requires the ability to edit the post — its author, or an
  administrator. Who a post is shared with is management information about the post,
  not part of its content, which is the line collections have always drawn. Nothing
  about reading a shared post changes: the share still works, the post still opens, and
  it still appears on your *Shared with me* page. No-spec-impact.

- **Sharing a post with someone now actually shares it.** Granting a person read on
  one of your posts (`POST /posts/{id}/acls`) recorded the grant, listed it back, and
  changed nothing whatsoever for the person you granted it to (#667). The post stayed
  missing from their browse list and `GET /posts/{id}` still refused it, because no
  read path had ever consulted the grants table — share was a button that stored a row.

  A live grant now opens the post on both read paths at once: the link you send opens
  for them, and `GET /posts` hands the post back when asked for the tier it sits in.
  Grants are purely additive, per ADR 0010 Layer 6 — a share can only ever open a post
  that was closed, never close one that was open, and nothing you can see today becomes
  invisible. `expires_at` works as advertised, so a time-boxed share stops granting the
  moment it lapses without anyone having to revoke it. Grants to a `user` principal are
  what read paths honour; `role` and `team` principals can still be recorded but do not
  grant yet, exactly as for collections.

  One thing a share still does not do, unchanged by this and tracked separately: it
  does not put the post in the recipient's default browse grid (that feed shows the
  walled-garden `org-only` tier and only that, whatever you have been granted).
  Searching for it *does* now work — #873, later in this same release, made the search
  rule the browse rule. No-spec-impact.

- **Admin pages no longer accuse administrators of lacking permission.** Opening an
  `/admin` page directly — a bookmark, a pasted link, a reload — showed a red *"You
  don't have permission to view this page."* panel for a moment before the page
  appeared (#871). Nothing was actually denied and no action ever failed; the console
  simply asked the server *who are you* and *what may you do* as two separate
  questions, decided what to show the instant the first answer arrived, and had to
  correct itself when the second one landed. On a slower connection the wrong answer
  was on screen long enough to read, and long enough to file a bug about.

  Your permissions now arrive with your session, in the same response, so there is no
  moment at which the console knows who you are but not what you may do. The dedicated
  `GET /auth/me/capabilities` endpoint is unchanged and still published — this changes
  when the console learns the answer, not what the API offers. Wire change:
  `CurrentUser` (returned by `/auth/me`, `/auth/login` and `/auth/register`) gains a
  `capabilities` array of your global capability codes. No-spec-impact.

- **Your default browse view is now the view you get.** Account → Preferences has
  offered a home tab, a browse layout and a browse sort since 1.17.G. All three saved,
  survived a restart, and were read by nothing: browse hydrated purely from that
  browser's `localStorage`, so the setting changed what the preferences page said and
  nothing else (#706).

  They now seed the browse view — and only seed it. The rule is *explicit local choice
  beats the account preference beats the built-in default*: a device that has never had
  its view changed by hand opens in your account's layout, tab and order, while a device
  where you picked masonry stays on masonry through reloads even if the account says
  grid. Changing the view while browsing is still a local act and never rewrites the
  account setting; that stays a deliberate visit to the preferences page. Signing in
  applies the settings immediately, without a reload. `feed` — the single-column layout
  phones already default to — is selectable as an account default for the first time.
  No-spec-impact.

- **Preferences no longer offer views the server cannot produce.** The home-tab picker
  listed **Trending** and **For you**; the sort picker listed **Popular** and
  **Trending**. None of the four existed anywhere behind the API — `GET /posts` accepts
  only `latest` and `following` and takes no ranking parameter at all — so choosing one
  saved a durable preference, flashed "saved", and left you on the plain latest feed
  under a label that promised otherwise (#736). All four are gone; the remaining options
  are exactly what the app can serve. Ranking is a feature that needs a model, not a
  label, and a guessed one is worse than none.

  An account that already stored one of the removed values is not an error. The stored
  string now reads back as "use default", on both the preferences page and the browse
  view, and saving anything clears it for good.

- **Your theme follows your account, not just your browser.** The light / dark / system
  choice was written to a cookie and read back from it, so it stopped at whichever
  browser made it — signing in somewhere new put you back on the default, and the
  per-user `theme` the API had been returning all along was read by nothing (#677). The
  choice is now saved to your account and adopted by any device that has not been set
  by hand, with the same precedence as the browse settings: a browser where you have
  explicitly picked a theme keeps it.

  The cookie remains what actually paints the page, so there is no flash of the wrong
  theme: when a new device adopts your account's theme it writes the cookie too, and
  every load after the first resolves before the first paint. "System" is now stored as
  its own value rather than as the absence of one, so an explicit *follow my OS* travels
  between devices instead of being mistaken for never having chosen (migration `00033`).
  No-spec-impact.

## [v0.8.0] — 2026-08-03 — Operator configuration: field vocabularies, tree editor, site text, and email templates

### Security

- **postcss bumped past a path-traversal advisory.** The web build's copy of `postcss`
  was 8.5.17, which auto-loads source maps in a way that can be pointed at files outside
  the project. Build-time only — nothing shipped to a browser was affected, and an
  instance running artist-alley was never exposed — but it is a dependency of the tool
  that produces what does ship. Now 8.5.25 (#848). No-spec-impact.

- **SSO provider credentials are no longer readable.** `GET /admin/system/auth`
  returned each provider's whole configuration blob verbatim — which is where the
  OAuth client secret, the LDAP bind password and the SAML service-provider private
  key live. Setting one of those needs `system.auth.write`; reading the endpoint only
  needs `system.config.read`, so the narrower write capability was protecting nothing.
  The three secrets are now write-only: the response carries `client_secret_set`,
  `bind_password_set` and `sp_private_key_set` booleans and never the values, to any
  capability, `system.admin` included. Everything that is not a credential still comes
  back in full — including the OAuth client ID, the LDAP bind DN and the IdP
  certificate, which look like secrets and are not (#718).

  The blob was free-form, and that is the part that got fixed rather than patched.
  Denylisting the field names we know today fails open on the first one somebody adds,
  so `config` is now a closed, typed, per-kind schema — OAuth, LDAP and SAML fields
  named after their own protocol vocabulary, with no free-form remainder in which a
  credential could hide. The AI provider record's `config` had the identical shape and
  is closed the same way; #711 had made its `api_key` write-only but left the map
  beside it returned in full.

  Two knock-on changes come with it. Saving the auth settings now merges each
  provider's stored secrets in from the database when the request omits them (or sends
  them empty), because the admin page can no longer echo back what it never received —
  without the merge, the first display-name edit would have wiped every stored
  credential. And a failure to read the current settings during that save now aborts
  the write instead of being tolerated, since it is the merge input rather than only an
  audit record. The auth page grew the per-provider fields it never had; a configured
  secret shows as "configured" and stays untouched unless you type a new one.
  No-spec-impact.

### Added

- **Metadata field administration is now a grantable capability.** The field-management
  surface (Admin → Content → Fields) has always accepted either `fields.admin` or
  `system.admin`, but `fields.admin` was never a real row in the capabilities table, so
  the grant tables' foreign key rejected any attempt to hand it out — in practice field
  admin was superuser-only, with no way to delegate it. `fields.admin` now exists and is
  granted to the built-in Admin role, so an operator can give a non-superuser role the
  ability to create, edit, and delete field definitions without also handing over the
  whole install (#804). No-spec-impact.

- **The emails this instance sends can now be rewritten without forking.** Every
  transactional email — the verify-your-address message, the "send a test email"
  check, the saved-search and activity digests, the catch-all notification — rendered
  from a template compiled into the binary, so an operator who wanted to change a
  subject line or reword a body had no way to. Admin → Content → **Email templates**
  now lists each email with what it ships as, an editor for the subject, the plain-text
  body and the HTML body, the exact set of fields that email makes available, a live
  preview rendered against sample values in a sandboxed frame, and Revert. Your version
  replaces the shipped one on the next send — on this instance and on a second instance
  sharing the database, no restart (#795, ADR 0081 §2).

  A template may only reference the fields listed for its email — a small, typed
  view-model of strings, numbers and the odd list of rows, assembled per event. That
  list is the safety boundary: a template that names a field the email does not carry is
  refused **when you save it**, with the field named, rather than quietly rendering to
  nothing when the mail goes out. And if an override ever does fail at send time, the
  shipped template renders in its place so the mail still goes. This closes the
  operator-overrides epic (#519); locale-specific templates (#289) and email branding
  remain future work.

- **Any wording the interface ships with can now be changed without forking.** Every
  visible string came from a catalogue compiled into the build, so an operator who
  wanted "Collections" to read "Libraries" — or who simply wanted to fix confusing
  wording — had to fork the project and rebuild it. Admin → Content → **Site text**
  lists all ~2,150 strings beside what they ship as, with search, a "changed only"
  filter, and a Revert on anything you have touched. Changes take effect on the next
  page load, including for signed-out visitors, and including on a second instance
  sharing the database — no restart anywhere (#794, ADR 0081 §1).

  An override is stored per string *and per language*, so changing an English label
  cannot silently un-translate a Spanish one. An English change does still back a
  locale that has no translation for that string, because that locale was already
  rendering the English text. Overrides are plain text — they are never rendered as
  HTML, which stays exclusive to rich-text fields (ADR 0085).

  A change naming a string that does not exist is **refused, not quietly stored**: the
  save fails and names the key it could not find. That is the one behaviour this
  feature could not ship without — an override that appears to save and then does
  nothing is worse than no override at all, and is exactly the failure #774 fixed for
  the strings themselves. The server enforces it against a copy of the shipped
  catalogue embedded in the binary, so it holds for anything calling the API directly,
  not just the admin page. Per-group wording and federation of any of this are
  deliberately out (ADR 0081 §1): site text is how *this* install speaks.
  No-spec-impact.

- **A rich-text field renders as formatted text.** `rich_text` is the one field type
  whose entire purpose is formatting, and it was the one type that lost it: a value of
  `<p>Cleared for <strong>internal</strong> use.</p>` appeared on the post metadata panel
  as exactly those characters. Paragraphs, bold, italics, bulleted and numbered lists,
  block quotes, sub-headings and links now render as what they are (#816). The input is
  still the plain textarea it was — no editor toolbar in this change.

  What made this worth doing carefully rather than quickly is that it is the first
  surface in the app that renders stored markup instead of stored text, which is the
  place cross-site scripting lives. The markup is reduced to a fixed allowed set —
  `p br strong em ul ol li blockquote h3 h4` and links — by one policy on the server,
  applied both when a value is saved and again when it is served. Everything outside
  that set is removed rather than shown as escaped source. Links are limited to
  `http`, `https` and `mailto`, so a `javascript:` link is dropped, and every surviving
  link gets `rel="noopener noreferrer"` whether or not its author wrote one.

  Sanitising on the way out as well as on the way in is the deliberate part: not every
  writer is the API. Seeded datasets, imports, anything edited straight against the
  database and — later — a value arriving from a federated peer all reach the same
  column, and none of them pass the endpoint's checks. Doing it on read means a stored
  value is never trusted, which also means existing values need no migration. Other
  field types are untouched: `text` and `longtext` still render literally, tags and all.
  No-spec-impact.

- **A hierarchical field's nested terms are editable now.** `country` ships with 24
  nations under 5 continents, and until now the admin fields screen would show you every
  one of them and let you change none. You could see `gb / United Kingdom` sitting under
  `europe` and there was no way to rename it, retire it, move it, or put a term next to
  it — the controls were wired to the top of the list, so a continent was editable and a
  country was decoration. Every control now reaches a term at any depth: rename, the
  deprecate / archive lifecycle with its "use instead" successor, add a term under
  another, add one beside it, and reorder within a branch (#779, #825).

  Moving a term to a different branch is a **Move** button and a list of destinations,
  not a drag — a drag between nested lists is unusable with a thumb, and this has to work
  on a phone. The list leaves out the term you are moving and everything under it, so the
  one move that would corrupt the vocabulary (dropping a branch inside itself) is never
  offered rather than refused after the fact.

  Nothing you have already catalogued moves with it. An asset stores the term, not its
  position, so renaming Europe or moving the United Kingdom under a different continent
  rewrites zero asset records and every one of them keeps resolving — the new position
  simply shows up the next time the asset is read. New terms are typed as names, not
  codes: type "New Zealand", see the `new-zealand` it will be stored as before you commit
  it, and get told immediately if that term already exists somewhere else in the tree.
  Flat option lists (`select`, `multi_select`) are unchanged.

  Two saves at once are still caught the way they were: the editor sends the timestamp it
  loaded, and a field somebody else changed in the meantime — including a field that grew
  a term because someone typed a new keyword during an upload — comes back as a visible
  conflict with the choice to reload theirs or overwrite with yours. No-spec-impact.

- **You can now type a keyword in.** The previous entry taught the server to accept a
  keyword it had never seen; nothing in the interface could send it one. Upload's metadata
  panel drew every multi-pick field as a list of tick boxes over the terms that already
  existed, and a collection's fields used a plain multi-select list — both of which can
  only ever re-send a term the field already had. So the one field designed to grow could
  only be grown from the admin screen, one term at a time, which is the workflow that made
  the feature necessary in the first place.

  Both places now use a search box with chips. Type, and it narrows the terms on offer as
  you go, matching on the display name or the stored form and ignoring case and stray
  spaces — the same rule the server applies when it saves, so what the box offers is what
  actually gets stored. Typing `LANDSCAPE` where `landscape` exists offers you the keyword
  you already have. On an open field, a term that genuinely matches nothing gets an
  explicit **Create "…"** row showing the stored form it will take. Nothing is ever created
  because you pressed Enter near it — a vocabulary that grows by accident is how a
  catalogue ends up with *sunset*, *Sunset* and *sunsets* meaning one thing. Closed fields
  never offer to create anything, and say plainly when a term is retired rather than
  showing an empty list. The box is keyboard-driven (arrows, Enter, Escape, Backspace to
  drop the last chip) and sized for a thumb.

  A field is marked as an open vocabulary from **Fields & metadata → edit**, where
  multi-pick fields grew a *Let values add new terms* toggle. It appears on multi-pick
  fields only, because that is the only type the server honours it on.

  On a post, multi-pick values now read as separate chips instead of one comma-joined
  line — a set displayed as a sentence is a set in which no individual term is findable
  (#831).

- **Keywords can grow — by typing one, and from the files themselves.** `Keywords` shipped
  with a fixed list of 17 terms and no way to add an 18th except the admin options editor,
  one at a time. That is a workable rule for a field like `Country`, and the wrong one for
  the field whose whole job is to describe what is actually in your catalogue. A field can
  now be marked as an **open vocabulary**: a keyword it has never seen is *added* rather
  than refused, keeping the words you typed as its display name. `Keywords` is the first
  field set that way.

  Matching happens before adding, on the term's display name as well as its stored form,
  ignoring case and stray spaces — so `Character`, `character` and ` character ` are one
  keyword, not three, and typing the display name of a keyword you already have picks it
  rather than duplicating it. Every other field stays exactly as strict as it was: a term
  a closed vocabulary does not offer is still refused. Retired terms stay retired on open
  fields too — choosing a deprecated keyword afresh is still refused, and a keyword whose
  name collides with an archived one is refused rather than quietly resurrected or turned
  into a near-duplicate.

  Files can now fill the field in as well. Photographs, exports and just about every
  cataloguing tool write keywords into the picture itself (the IPTC 2:25 tag), and until
  now nothing read them — the extraction pipeline had no way to write a multi-value field
  at all, so `Keywords` was left deliberately unwired. It is wired now: uploading a picture
  that carries keywords matches each one against the field, adds the ones that are new, and
  records the change in the asset's history with `iptc` as the source, so you can see what
  came from the file and what somebody typed. Re-running extraction over the same file
  changes nothing (#830, #789).

- **The hover slideshow now fills the tile instead of floating between black bars.** In the
  grid, a video's cover picture fills its tile — but starting the hover slideshow used to swap
  in a letterboxed strip over a near-black backdrop, so more than half the tile went dark the
  moment you looked closely. The slideshow now fills the tile exactly the way the cover does,
  showing the same central region. (Investigating this also cleared the cover image itself of
  suspicion — it was never the problem.) And for anyone who prefers reduced motion, hovering
  now simply keeps the cover picture instead of animating (#834, #837).

- **Animated GIFs now play their hover slideshow, and their thumbnail is a frame worth
  looking at.** A GIF was treated as a still picture: the system decoded the first frame,
  made a thumbnail out of it, and stopped. For a screen recording the first frame is
  usually the empty window before anything happens, so a library of animated GIFs showed a
  library of blank rectangles — and hovering one did nothing, because the little slideshow
  of frames that videos and 3D models get was never generated. Animated GIFs now get both:
  a thumbnail chosen the same careful way a video's is (a representative frame from a
  tenth of the way in, skipped forward if that one is nearly black) and the full hover
  slideshow. Still GIFs are unaffected and cost nothing extra — the system checks whether
  the file actually moves before doing any of the expensive work (#832).

- **Hover slideshows are twice as sharp.** Hovering a video or 3D model plays a little
  slideshow of frames; those frames were generated at half the resolution of the still
  image they replace, so the moment you hovered, the picture went soft. The frames are
  now half again larger, which removes most of the visible blur, while the number of
  frames — the smoothness — is unchanged. The extra storage this costs came in under
  what was budgeted when the trade was approved (#811).

- **A freshly uploaded video shows its picture in seconds, not after the whole transcode.**
  Making a video ready to stream is the most expensive work in the system, and until now a
  video card showed nothing at all — not even the blurred placeholder — until every bit of
  that work finished. Grabbing one good frame takes under two seconds, so that now happens
  first, on its own fast track, and the heavy streaming work follows behind at a lower
  priority. Uploading a batch of videos shows pictures appearing within moments while the
  transcodes queue up (#818).

  **Film covers stop being black frames.** The cover image used to be whatever was exactly
  one second into the video — for anything that opens with a fade from black, that is a black
  frame, and several films' cards were literally solid black. The cover is now chosen by
  scanning for a representative frame and checking it is actually bright enough to see,
  looking deeper into the video if the opening is dark (#810).

  **Restoring a database backup no longer blanks every card.** Databases and stored files are
  backed up on different schedules, and restoring an older database left the system holding
  thousands of finished renders it had no record of — so it announced no previews, showed
  placeholders everywhere, and every background job reported success. It now notices renders
  it already has and records them, repairing itself on the next pass instead of staying
  broken silently (#827).

- **The information written inside a photo now actually gets read — all of it, not just the
  first kind found.** A photo usually carries several layers of embedded information: what the
  camera recorded (exposure, capture time), what an editor or newsroom added (credit, country),
  and what the rights holder attached (a copyright statement). The system only ever read the
  first layer it recognised, which in practice meant the camera's — the other two were parsed
  by code that no upload could ever reach. Now every layer is read, and each is kept separate
  and labelled with where it came from (#800).

  Four of the built-in fields fill themselves in from those layers on upload: capture date,
  credit, copyright, and country. Two rules keep this trustworthy. **A value a person chose is
  never overwritten** — automatic extraction only fills fields that are empty. And **a country
  name found inside a photo is stored as its standard two-letter code** by matching it against
  the field's vocabulary; a name that matches nothing is reported as unresolved rather than
  guessed at or stored raw (#799, #813).

  Under the hood, a leftover column that once described this wiring but was never read is gone,
  so there is now exactly one place that says where a field's automatic values come from (#813).

- **The built-in Country and Keywords fields now come with a starting vocabulary.** Both
  shipped with an empty list of choices, which for a pick-list is the same as not working:
  Country was a hierarchy with nothing in it, and Keywords had nothing to pick. Country now
  offers a two-level starting set — continent, then country — and Keywords a short list of
  general-purpose terms. Both are explicitly starting points for an operator to extend or
  prune, not an authority (#820).

  Country entries are stored under their standard two-letter ISO country codes rather than
  invented names, so a value recorded on one site means the same thing on any other site it
  travels to.

  Along the way, two related gaps were fixed: loading sample content could not attach values
  to any of the built-in fields (only to the fields the sample library itself defines), and
  the field admin could not display a hierarchical field's choices at all — it showed "a tree
  field has no option list" even when one existed. Editing nested entries is still to come
  (#825), and the system does not yet reject a value that isn't in a field's vocabulary
  (#824).

- **A field can now be a hierarchy, and the sample library exercises every kind of field
  there is.** Fields come in eleven kinds — plain text, long text, formatted text, numbers,
  yes/no, dates, timestamps, pick-one and pick-many lists, a hierarchical category, and a
  pointer to another asset. Six of those had never carried a value in any sample library, and
  the hierarchical kind could not even be *described* in one: the file that defines the sample
  fields could only express a flat list of choices, so a category with sub-categories was
  unwritable. That is fixed, and the sample library now defines and fills all eleven (#808).

  The sample media was regenerated to match: every video trimmed to two minutes, keeping its
  format and audio and subtitle tracks intact, and a deliberately rotated photograph added so
  that orientation handling is exercised by something real rather than by a square test image
  no camera would produce (#805).

  **This immediately paid for itself.** Filling in kinds of field that had never held data
  exposed four faults that no test could have found, because the situations they occur in did
  not exist: a malformed pointer was being stored as an empty value rather than rejected;
  formatted text is displayed as raw markup; a date is shown a day early for anyone west of
  UTC; and a pointer shows an internal identifier instead of the thing it points at. The first
  is fixed, and the other three are now tracked.

- **Fields can fill themselves in.** A field can carry a default that is applied when an
  asset is uploaded, and a team can override that default for its own uploads — so a studio's
  work lands tagged as that studio's without anyone typing it. A default is either a fixed value
  or one of a short list the server works out for itself, like whoever is uploading or today's
  date. There is no scripting: a default is a value, not a formula (#793).

  It never overwrites anything. A value you typed stays, and so does one read out of the file
  itself — a default only fills a blank. A field offering a retired option cannot be given that
  option as its default.

- **Profiling can be turned on when something needs investigating.** Set `AA_PPROF_ADDR` and
  the server exposes Go's standard profiling endpoints on that address — off by default, on its
  own listener, published by no deployment file, and it warns loudly if pointed anywhere other
  than loopback. Profile data can contain anything the process is holding, so it is deliberately
  not something that is simply on (#781).

- **Controlled vocabularies are editable.** The options behind a `select` or
  `multi_select` field could only be set when the field was created — after that they were
  frozen, and `/admin/fields` had no edit surface at all. There is one now: add a term,
  relabel one, reorder them.

  **Terms are retired, not deleted.** Deleting an option that assets already reference would
  orphan those values, and the orphan shows up as a blank on an asset nobody touched — so the
  editor does not offer deletion. Instead an option can be marked *deprecated*, which stops it
  being offered for new values while everything already carrying it keeps resolving and
  displaying normally, and it can name a successor that the editor then suggests in its place.
  *Archived* is the harder retire, for terms that were mistakes rather than terms that were
  superseded (#737).

  Saving is now conflict-checked. Changing one term rewrites the whole vocabulary, so two
  admins editing different terms used to silently overwrite each other — the loser never found
  out. The save now carries the version it was based on and is rejected if the field moved
  underneath it, offering to reload or to overwrite deliberately. Fields whose options nobody
  has edited are left byte-for-byte as they were.

- **Operators can set their own instance logo.** The mark in the navbar and on the
  sign-in page is no longer fixed to the icon that ships. Upload a PNG, JPEG, GIF or
  WebP under `Admin → Themes & branding` and it applies everywhere immediately; the
  shipped default returns the moment you clear it, and is always one click away
  (#517).

  The last five logos are kept so a previous mark can be picked back up without
  re-uploading it — including when the original file is long gone, which is the case
  the list exists for. Re-selecting one moves it to the front rather than adding a
  duplicate, and a sixth upload drops the oldest. Every listed logo is retained in
  storage for exactly as long as it is listed, so an entry the picker offers is an
  entry that actually still works. If a logo's image data does go missing anyway —
  a database restored against a fresh bucket, say — the picker says so in words and
  refuses to apply it, rather than showing a broken thumbnail or swapping your
  working logo for one.

  Uploads are treated as hostile input, because a logo is an operator-supplied file
  rendered on every page: the file must decode as a real raster image, its type is
  taken from decoding it rather than from anything the browser claimed, and it is
  capped at 2 MB and 1024px per edge. **SVG is not accepted** — it is an executable
  document format, and accepting one safely needs a sanitiser that is its own piece
  of work rather than a detail of this change. Rasterize vector art before uploading
  it. No-spec-impact.

### Changed

- **Internal release numbers no longer show up in the interface.** "Coming soon" spots
  across the admin console and the account area — the disabled tiles for features not yet
  built, several federation notices, the asset-type and AI intros, the placeholder shown
  in the asset viewer for file types without a dedicated viewer, and the pending
  whiteboard tools — used to carry the internal roadmap identifier for when the feature
  was scheduled (for example "Phase 1.22.C", "1.18.B-12", "C-1.14b"). Those meant nothing
  to an operator or a user and are gone; a not-yet-built area now simply reads as coming
  in a future release. The internal codenames also disappear from the federation copy
  (an "aa:Share" grant is now just a "share" grant). Dev-facing source comments are
  unchanged (#801). No-spec-impact.

- **The browse feed's "Team" and "Trending" buttons are gone; the filter is now
  Latest / Following.** Both removed buttons were decoration: neither value was ever
  in the server's `feed` enum, so clicking them sent a query param the API ignored and
  handed back the plain latest feed — the same posts, under a label that promised
  something else. Nothing is lost because nothing was there. Neither returns by
  re-adding a button: `trending` needs a ranking model (recency against engagement,
  and how fast it decays) decided first, and `team` returns with the teams browse
  surface (#684), where the team-scoped query gets designed once. A browser that
  remembers "Team" or "Trending" from before opens on Latest (#691).

### Fixed

- **Re-seeding an instance no longer leaves it serving stale data until a restart.**
  `aa seed --reset` wipes and rebuilds the content in the database, but a running app
  keeps its in-memory caches — so after a reset it went on answering from the pre-reset
  copy (old titles, deleted assets, missing new ones) until the process was restarted.
  The seeder is a separate process and cannot reach into the app's caches directly, so on
  `--reset` it now broadcasts a single flush over the same Postgres notification channel
  the caches already listen on, and every running instance drops all of its caches at
  once. The reseeded data shows up immediately, no restart or redeploy required. This is
  what lets the public demo reset cleanly (#845). No-spec-impact.

- **A reference field can no longer be pointed at an asset that does not exist.** A
  `reference` value is a bare asset id, and the write path accepted any id at all — so
  saving one that named nothing (a typo, a since-deleted asset, an id from another
  instance) returned success and stored a link to nowhere. The write is now refused with
  422 `dangling_reference` unless the target resolves. This is a WRITE gate only, and
  deliberately so: a reference that was valid when you saved it and whose target is
  deleted *later* still reads fine, degrading to the bare id with no fuss (the behaviour
  #839 chose) — deleting an asset does not retroactively break every record that pointed
  at it. Both the asset and the collection write paths enforce it identically (#842).

- **Collection metadata now shows labels and titles, not raw slugs and ids.** A pick-list
  value on a collection rendered its stored slug (`in_review`) instead of its label ("In
  Review"), and a reference value rendered a 36-character id instead of the linked
  asset's title — while the same field on an *asset* rendered both correctly. The
  collection read path simply never resolved them: the asset query joined the field
  definition and the referenced asset, the collection query did not. It does now, through
  the same query shape and the same shared formatter, so the two subject kinds render
  identically. A reference whose target has been deleted degrades to the bare id with no
  disclosure, exactly as on the asset side (#840).

- **Field-value history rows no longer outlive the asset or field they describe.**
  `asset_field_value_history` had no foreign keys, so a deleted asset or field left its
  history behind as orphan rows pointing at ids that no longer existed — and those rows
  survived `aa seed --reset` too, since a cascade cannot reach a table nothing references.
  It now carries the same two `ON DELETE CASCADE` foreign keys its collection counterpart
  always had, on `asset_id` and `field_id`; deleting either takes the history with it. The
  migration deletes any pre-existing orphans before adding the constraints, and the bespoke
  history sweep the reset used to run for this table is gone — the constraint does the job
  now (#821). No-spec-impact.

- **An upload no longer reports success when the server refused your metadata.** Per-file
  field values are written after the asset exists, and the upload modal sent those writes
  without ever looking at the answer. Every refusal — a term the field does not offer, a
  value in the wrong shape, a server error — was discarded, and the upload went on to
  report success while the value silently went nowhere. The comment excusing it said you
  could set the value from the asset page later; there is no asset edit page yet, so what
  was actually being dropped was dropped for good.

  Refusals are now read and shown on the file's row, one line per field, naming the field
  and saying what was wrong with it — and submitting stops so you can see them, rather
  than clearing the screen that was reporting the problem. Fix the value and submit again.
  Every field is still attempted, so one bad value shows you the rest of the problems
  instead of hiding them behind the first (#843).

- **A value that isn't one of a field's choices is now rejected instead of silently stored.**
  Writing to a pick-list, multi-pick, or hierarchical field with a term that isn't in the
  field's vocabulary used to succeed — the bogus value was stored, never resolved to a label,
  and displayed as a raw code forever. It now gets a clear rejection naming the field and the
  offending term. Retired terms follow the same rule the editor already uses: they can't be
  newly chosen, but a record that already holds one keeps it, and editing *other* parts of
  that record isn't blocked by it (#824).

- **Dates stop being a day early, and "derived from" names the actual asset.** A field that
  holds a calendar date (like a licence expiry) was being converted into the viewer's timezone,
  so anyone west of UTC saw the previous day. Calendar dates now display exactly as recorded,
  in the unambiguous `2026-10-22` form; fields that hold a real moment in time (like an ingest
  timestamp) still show in local time. And a field that points at another asset now shows that
  asset's title as a clickable link instead of an internal identifier — pointing at something
  that was later deleted degrades gracefully rather than breaking the panel (#815, #817).

- **Hovering a short clip no longer scrolls through blank frames.** The hover slideshow
  always stepped through a hundred frames, however many the clip actually had. A five-second
  video only has about twenty-five, so three quarters of the hover was empty black — and
  the shorter the clip, the more of it was nothing. The card now plays exactly the frames
  that exist. Nothing needs regenerating: the information was already stored alongside every
  slideshow, the card simply was not reading it (#835).

  Two related things fall out of the same change. The slideshow is no longer switched on by
  file extension — the card now asks the server whether this particular asset has one — so a
  video whose full processing has not finished yet stops requesting frames that are not there
  (previously a silent failed request), and any format that grows a slideshow later works
  with no further change. Animated GIFs are the first beneficiary (see #832 above).

- **A new installation starts with a small set of ready-made fields, and re-loading the
  sample library no longer deletes them.** Every installation has always been created with
  a handful of standard fields — title, description, credit, copyright, capture date,
  keywords, country, and the two that record an image's pixel dimensions. But loading the
  sample library wiped them and put its own fields in their place, so the arrangement an
  operator actually starts from was the one nobody ever ran. Loading sample content now
  adds to that set instead of replacing it (#812).

  **Six fields that were never meant to ship have been removed.** They came in with the
  original database snapshot — leftovers from testing, carrying a user reference no
  installation has — and appeared to every operator as *Text Field*, *Score*, *Due*,
  *Tags*, and two called *Fed Guard*. They are gone, along with any values recorded against
  them.

  A companion note for anyone tracking the details: the history of past edits to a field's
  value was never being cleared when its asset or field was removed, so it accumulated
  indefinitely. That is now cleaned up as well.

- **A seed run now says when it throws a field value away.** Loading a catalogue could
  discard a value in two different situations — the file named a field that does not
  exist, or it carried something that field's type cannot hold — and both were silent.
  The run reported success, the field was simply missing afterwards, and any check that
  counted rows agreed that everything was fine. A seeded instance could therefore be
  quietly missing data that nobody had any way to notice.

  Both cases now report themselves, and they report themselves *differently*, because
  the two need different fixes: one is a mismatch between the catalogue and the
  definitions, the other is a bad value. A run ends with a plain-language note saying
  how many values were dropped and which fields they belonged to. A single misconfigured
  field no longer floods the log either — a few examples are shown, while the count
  stays exact (#807).

  A date field also accepts an ordinary calendar date now, such as `2026-03-14`.
  Previously it required a full timestamp and would discard anything else — without
  saying so, which is precisely the trap above.

  While fixing this, one worse case turned up: a reference field given a malformed
  identifier was not being discarded at all. It was accepted, and stored a value that
  was empty in every respect — a field that reads as "deliberately set to nothing"
  rather than as absent, and the one shape a row count cannot detect. It is now refused
  like any other bad value.

- **A portrait phone photo would have tiled as a landscape one.** Two different parts of
  the system were writing the tile shape a browse page reserves for an image, and they
  disagreed for exactly one kind of file: a photo taken in portrait, which cameras store
  landscape with a tag telling the viewer to turn it. The preview pipeline recorded the
  shape you actually see; the metadata reader recorded the shape on disk, and it wrote
  last, so the wrong one won. Only the preview pipeline records it now (#765).

  Nothing in the catalogue was visibly wrong yet — the six affected rows were test
  images — so this is a trap removed before the first real phone photo hit it rather
  than a repair. The shape is now measured in one place, from the same image the
  thumbnails are built from, which is also the only place that can answer the question
  for the half of the catalogue with no source pixels at all: a 3D model, a font, an
  audio file and a document each produce exactly one picture on the way through, and its
  shape is what a tile reserves. No-spec-impact.

- **Portrait video previews were squashed into landscape.** The strip of thumbnails you
  scrub through was built at a fixed widescreen shape whatever the video actually was, so
  anything shot on a phone came out stretched. Thumbnails now keep the source's proportions —
  including the case that matters most in practice, a clip whose file says it is landscape and
  which plays portrait because of how the camera recorded it (#761).

  The same squash was happening on the browse grid, where hovering a video card scrubs through
  the same strip.

  **And in the viewer, the hover preview was not appearing at all** — it was being clipped to
  the height of the scrub bar itself, twelve pixels, ever since the scrubber gained zoom. It is
  a separate fix, and it is why the problem looked like it only affected the grid.

  Existing videos keep their old thumbnails until their previews are rebuilt.

- **Yes/no fields never worked either, and one of them failed louder than blank.** A field can
  be declared as a yes/no checkbox, and the parts of the system that write one disagreed about
  how. Setting one on an asset stored a number, while the panel that displays it looked for the
  words "true" and "false" — so it showed nothing. Setting one on a collection stored the words,
  in a different place from where an asset's went. And ticking the box in the upload window sent
  the words to a destination that only ever accepted the number, so that write was **rejected
  outright** rather than merely rendering blank — the one part of this that would have shown a
  user an error rather than an empty row.

  Ten places, and the two that were right were the ones nobody looked at. It survived for the
  same reason the hierarchy bug below did: no yes/no field has ever existed on a real instance,
  so the whole path had never once been run. A number, 1 or 0, everywhere now — which is what
  the design document said before any of the disagreeing code was written. Nothing to migrate:
  there was no stored value anywhere, in either form (#791).

  "Not set" and "no" stay different: an unset field shows nothing, a field set to no shows "No".

  The test that guards this used to check only *where* a value is stored. Two writers can agree
  on that and still disagree about what they put there, which is exactly what happened, so it
  now drives the writers with the same input and compares what each one actually produces. The
  list of tolerated exceptions is gone rather than emptied — an exception list is somewhere to
  put the next one.

  With this, all eleven field types agree across every writer and every screen, and the two that
  had never been exercised end-to-end now have a test that creates one, sets it, and reads it
  back out of the database.

- **Hierarchical fields never worked, and nothing had noticed.** A field can be declared as
  a hierarchy — country / region / city — and every part of the system disagreed about where
  such a value was stored. An asset put it in one place, a collection in another, and the panel
  that displays it read a third, so the value came back blank whichever way it had been entered.
  Two more places could not resolve a nested term at all, having only ever looked at the top
  level of the list.

  It survived because no hierarchy has ever held a value — a fresh install ships one, wired to
  read the country out of a photo's embedded metadata, and it had simply never fired. Settled
  now: a value is the single term it points at, and the path above it is worked out on the way
  out. Renaming a term, or moving one to a different parent, leaves every asset untouched (#778).

  There is a test that fails if any of the eight places disagrees again.

- **Five screens showed internal key names instead of English.** The AI configuration and
  AI usage pages under Admin displayed text like `admin.ai_inference.budget_hard_label` where
  their labels and help text should have been; the similar-assets panel, the collection field
  editor and the tag-source tooltips in the viewer had the same problem. The wording had been
  written all along — the screens were simply asking for it under the wrong name. Forty-six
  strings, now resolving (#774).

  Spanish and French translations moved with them, so nothing regressed to English.

  The reason this survived: the test meant to catch it only checked that text was *marked for
  translation*, never that the translation existed — so a screen asking for a name nothing
  answered to passed cleanly. It now checks that every requested name resolves, which is what
  turned up two of the five screens nobody had reported.

- **The server could be killed by its own memory limit while building previews.** Go decides
  when to collect garbage from how much memory is already in use, and it has no idea a container
  limit exists — so on a machine with plenty of RAM it would let the heap grow past the
  container's ceiling and be killed for it. Generating previews for large images is where that
  bit: resizing one holds a scratch buffer proportional to the image's dimensions, and several
  run at once. Symptom was the whole instance going unresponsive for a minute or two mid-render,
  health checks included, then recovering.

  The runtime is now told the container's own limit at startup, read from the container rather
  than written down somewhere that could drift out of step with it. Requests that previously took
  nearly five seconds during a heavy render now take a seventh of a second (#781).

  The default deployment also gains a memory limit, which it never had — only the CI
  configuration capped anything. That meant the failure was reproducible in CI and invisible to
  operators. Override with `AA_APP_MEM_LIMIT` if your host warrants something other than the 4 GB
  default.

- **Per-job-type concurrency limits were not actually limiting anything.** An operator can
  cap how many jobs of a given kind run at once — transcription at one, video and 3D previews
  at two — precisely because those are the jobs heavy enough to hurt a machine when several run
  together. The check and the counter were separated: a worker asked "is there room?", and the
  answer was only recorded once the job had been claimed. Every worker that asked during that
  window got the same stale answer and the same yes, so the real ceiling was however many
  workers happened to be polling — not the configured number. Observed in the wild: five
  concurrent 3D renders against a limit of two. The reservation is now taken at the moment the
  check passes, so a limit of two means two (#777).

  The old comment described this as a window that "can let one extra job through." A test that
  releases sixteen workers into it against a limit of two saw **all sixteen** admitted.

- **Vocabulary values showed their internal slug instead of their label.** A term is
  stored by slug so that renaming it is free and rewrites nothing on any asset — but only the
  editing screens ever turned that slug back into the label, because they happen to load the
  field definition to build their dropdown. Everywhere else, including the post and asset
  detail panels most people actually read, the raw slug came through. Labels now resolve on
  the server, so every surface gets them and none has to know a controlled vocabulary is
  involved. A term with no label of its own still shows its slug, unchanged (#775).

  This also completes the deprecation marking added above: a retired term now reads as
  deprecated on the detail panel, not only inside the picker.

- **Long metadata values were unreadable on a phone.** The detail panel's two-column
  layout gave the value column roughly two characters at 390px, so `N/A` broke across lines.
  It stacks below the small breakpoint now (#775).

- **Every dropdown in the collection field editor was empty.** The vocabularies were
  stored correctly and the editor could not read them: it expected each option to be an object
  and they are stored as plain strings, so it rendered one blank row per term. The upload
  form, which read the same data the other way, worked — which is why this survived. Both
  now accept either form (#737).

- **The admin tables were unusable on a phone.** At 390px the fields table was wider than
  the screen with nothing to scroll it, so the overflow was not merely off-screen — it was
  unreachable. The Save button sat at a negative x-coordinate with the document reporting no
  horizontal overflow at all. The tables scroll now (#737).

- **Masonry browse laid every tile out as a square.** The layout is supposed to respect each
  asset's real proportions, and it could not: nothing in the system had ever recorded a
  source's pixel dimensions. The `pixel_width` / `pixel_height` field definitions existed and
  every value was null across the whole catalogue, so the estimator fell through to 1:1 for
  every tile and masonry rendered as a plain grid. The preview pipeline now records the source
  dimensions as it decodes — it is the only producer that runs for *every* asset type, so this
  also covers the tiles EXIF could never describe: audio waveforms, video posters, SVG and 3D
  turntables, which are precisely the ones that looked worst squared off (#757).

  The same missing data was breaking IIIF for the entire catalogue. `info.json` is built from
  the asset's dimensions, and a 0×0 asset is rejected as unsupported — so every IIIF request
  had been 404-ing. It serves now. The UI test covering that endpoint had been asserting a
  JSON content type and passing *because* of the 404, which is a test defending the bug rather
  than the behaviour; it now asserts the IIIF media type.

- **nginx kept routing to a dead container address after any recreate.** Hostnames inside an
  `upstream` block are resolved once, when the config loads, and a `resolver` directive does
  not change that — the `resolve` parameter that would is NGINX Plus only. So when the app
  container came back with a different IP, nginx went on proxying to the old one. On the
  two-instance dev stack this surfaced as the worst possible symptom: traffic for one site
  silently served from the other, which reads as data corruption rather than a routing fault.
  The `upstream` block is gone; `proxy_pass` now goes through a variable, which defers
  resolution to request time (#756).

  Removing the block also removes connection reuse to the app — `keepalive` cannot be
  configured without it. That cost is recorded in the config beside the change rather than
  left to be rediscovered.

- **3D thumbnails rendered untextured while the viewer showed the materials.** ADR 0069
  chose headless three.js precisely so the browse-grid thumbnail and the interactive
  viewer would match, and both files said they shared code. They did not: the headless
  page reimplemented the viewer's loader, and the copy had no `MTLLoader` and no
  material-upgrade pass. So every OBJ rendered as untextured white (its `.mtl` was
  never fetched — OBJ references materials by name and the loader does not follow it),
  and every `KHR_materials_unlit` glTF rendered as a flat, unshaded silhouette, because
  the `MeshBasicMaterial` that extension produces ignores the entire lighting rig. The
  thumbnail also captured its frames before the textures had finished decoding, which
  would have kept OBJ untextured even once the `.mtl` loaded.
  The load path — loader choice, `.mtl` resolution, material normalisation — is now one
  module both surfaces import, so the drift cannot recur, and the release-image smoke
  test asserts materials came out normalised and the textured fixtures came out
  textured. Previously it only asserted the poster had non-transparent pixels, which is
  why an untextured catalogue shipped green twice: flat white geometry passes that
  check. Existing thumbnails are regenerated by re-running the preview job for an asset
  (#689). No-spec-impact.

  Correction: re-running the preview job did NOT regenerate anything until #760 landed,
  so this fix — and the two companion fixes below it — were invisible on every existing
  install. See "Recreating a preview now actually re-renders it".

- **Recreating a preview now actually re-renders it.** "Recreate previews" enqueued a
  job, returned a job id, and changed nothing. Every preview worker skips outputs that
  are already in storage — which is what makes an ordinary re-queue nearly free — and
  nothing could tell them not to. So the job ran, skipped everything, and completed
  successfully, and the thumbnail stayed exactly as it was. Three shipped renderer
  fixes (#689, #750, #753) therefore reached no existing asset: the only way to see
  them was to upload the file again under a different hash. The endpoint now forces a
  re-render by default, and `POST /assets/{id}/preview?force=false` selects the old
  gap-filling behaviour deliberately (#760).

  Nothing is deleted first. Each output is overwritten in place by an atomic write, so
  an interrupted rebuild leaves the previous — stale, but present — preview serving
  rather than an asset with no thumbnail at all.

  `aa rebuild-previews --ext glb,fbx,obj` re-renders a whole set, because the situation
  that produces this is "a renderer changed and every asset it ever touched is stale",
  which is not a click-once-per-asset problem. It reports how many of the assets it
  swept already had renders, i.e. how many of those jobs are replacing bytes rather
  than filling a hole. `scripts/preview-backfill.sql`, which could only enqueue
  raster jobs and whose own comment noted that a second run did nothing, is gone.

  Two smaller honesty fixes came with it. `storage_variants` gained `updated_at`: the
  table previously recorded only when a variant was FIRST written, so a successful
  re-render was invisible in the database and "have these bytes changed?" had no
  answer. And a completed job now logs what it wrote and what it skipped — `590 jobs,
  0 failures` used to look identical whether 590 renders happened or none did.
  No-spec-impact.

- **`aa seed` says when the previews it queues will do nothing.** `--reset` truncates
  the content tables but deliberately leaves the content-addressed variant store alone
  (the blobs are on the volume; a database truncate does not erase them, and pretending
  otherwise produced assets with no thumbnails at all). Re-seeding the same dataset
  therefore enqueues a preview job per asset whose output already exists, and every one
  of them skips. That was correct and silent — the seed reported "previews queued: 590"
  either way. It now reports how many of those will skip and points at
  `--force-previews`, which re-renders them (#760). No-spec-impact.

- **363 of 374 3D models were missing their textures, because "a GLB embeds everything"
  was written down as a fact and is not one.** A `.glb` is a binary wrapper around
  ordinary glTF JSON, so it can point at `Textures/foo.png` on disk exactly as a `.gltf`
  does — and almost all of ours do. Four separate places asserted the opposite: the Go
  companion resolver, the seeder that called it, and two dataset scripts, in one of which
  the claim had grown into a justification for how the library was assembled. Because the
  copier shared the belief, the texture folders were never even placed in the dataset, so
  fixing only the code would have found nothing and looked correct. The resolver now reads
  a GLB's JSON and asks, instead of assuming; the duplicated extension list in the seeder
  is gone, so there is one answer to "does this format have companions" rather than two
  that could drift apart. The test that should have caught this was checking an
  eleven-byte text file named `model.glb` — it passed because there was nothing to parse,
  and it kept the assumption alive; those same bytes are now a case that must fail.
  Existing thumbnails still need the preview job re-run to pick the textures up (#750).
  No-spec-impact.

- **The same was true of FBX: 105 of 109 named a texture and none of them found it.** FBX
  keeps its texture filenames inside binary node records, which nothing had ever read, so
  the comment saying FBX "embeds its resources" went unchallenged for the same reason the
  GLB one did. There is now a reader for it, and a matching one in the dataset copier so
  the texture folders actually get staged. Two subtler problems came out with it. Companion
  paths were being stored with the backslashes FBX writes, because the code normalised them
  with a call that does nothing on Linux — so `Textures\barrel.png` was one filename rather
  than a folder and a file, and nothing could match it. And the thumbnail renderer asks for
  textures by bare filename regardless of the folder they live in, so correcting the stored
  path was necessary but not sufficient; the renderer now resolves them explicitly. Proven
  by running the release-image smoke test with and without that step. As with the GLB fix,
  **existing thumbnails do not change until previews are re-rendered** — they are still the
  output of the renderer that shipped before July, which is tracked separately (#753).
  No-spec-impact.

- **Six seed images were showing a fraction of their own artwork.** The Kenney pack's
  Flash-exported sprite sheets carry a stale artboard — `viewBox="0 0 550 400"` on a
  drawing that actually spans 2248x1120 units — and the rasteriser honoured it, so the
  Platformer Pack Remastered background sheet shipped holding **8.8%** of its picture
  and the Physics Assets material sheets held 19.7%. They did not read as broken;
  they read as a legitimately cropped sheet, which is why two prior sweeps went past
  them. Every source that declares a canvas is now measured against what it actually
  draws, and reframed to its real extent when the two disagree. Sources whose canvas
  is correct — 800 of the pool's 806 — render byte-for-byte as before. `aa`'s pool
  builder grew `--rerender` so a rasteriser fix can reach a pool that already exists,
  instead of being skipped as "already on disk" (#685). No-spec-impact.

- **`detect_cropped_renders.mjs` is retired, not retuned.** It flagged 41% of a
  known-good pool, which trains everyone to ignore it — and that is how the above
  survived. Swept against ground truth over 9,504 combinations of its thresholds,
  alpha cutoff, agreeing-edge count and minimum pixel floor, **none** found all six
  genuinely lossy files and the best precision reached anywhere was 0.043. The signal
  is not there to be tuned: edge coverage measures a drawing's silhouette where it
  meets the frame, and that silhouette is identical whether the frame was right or
  cut. `seed/scripts/probe_render_loss.mjs` is the crop gate now — it compares the
  render against the source, covers all 1,031 pool sources rather than the 806 it used
  to, and no longer counts its own measurement boundary as lost artwork (#685).

## [v0.7.0] — 2026-07-28 — Browse correctness, visibility security, and a real seed catalogue

### Security

Four separate leaks, all found in one week and all the same underlying mistake: a
read path that wrote out the "who may see this" rule itself instead of asking the
one component that owns it. Each copy was correct when written, then the shared rule
moved and the copy didn't. None was caught by a test. They are grouped here because
the pattern matters more than any one of them (#665).

The last entry below is a different thing — a permission that was too broad rather
than a rule that drifted — but it is the same data class, so it belongs here.

- **Anyone signed in could read anyone else's private posts.** Adding
  `?visibility=private` to the post list returned other people's private posts —
  title and body — while opening the same post directly correctly refused. No special
  role was needed; an ordinary account was enough. The list and the single-post view
  now run the *same* rule, so they cannot disagree again, and a test enumerates the
  visibility tiers from the database itself so a tier added later is covered without
  anyone remembering (#660).

- **Any signed-in user could read other people's private collections.** The IIIF
  manifest route returned a collection's name, description and full member list with
  no permission check at all for signed-in callers (#661).

- **On a public install, adding a tag filter exposed unpublished work.** Browsing
  anonymously with `?tag=…` returned draft, archived and restricted assets that the
  unfiltered browse correctly hid, because the tag-filtered branch was a separate
  query that never got the visibility rule. Measured on the reference install: 34
  items including 17 drafts, versus 5 after the fix (#657).

- **Related-asset and IIIF manifest routes leaked unpublished assets anonymously**,
  including using a draft asset as a similarity anchor. Also fixed the same drift
  pointing the other way: genuinely public collections were returning "not found" to
  anonymous visitors (#661).

- **Session IP addresses are now a separately granted permission.** Viewing a user's
  sessions in the admin area required only the ordinary "read users" permission, yet
  it showed raw client IP addresses — personal data that the audit log had already
  been gating behind a dedicated permission. The two now match: the session list is
  still visible, the addresses need the additional grant, and a new decision record
  fixes the naming so the next surface carrying personal data doesn't invent a third
  standard (#573, ADR 0072).

- **The account sessions page no longer exposes client IP addresses.** `/account/sessions`
  returned the IP address of every session on the account. On the public demo, where every
  visitor shares one account, that showed each visitor the previous visitors' IP addresses,
  browsers and login times. Session lists no longer include IP addresses, and in demo mode the
  list and self-service revoke are limited to the session making the request (#567, PR #571).

### Operator-facing changes

- **The server image is half the size: 3.64 GB → 1.82 GB.** Blender is no longer
  packaged. It was 1.3 GB of the image — roughly a third — plus the ten X/GL
  libraries it loaded at startup, and since the three.js renderer landed (#498)
  nothing in the product invoked it: every 3D format in the reference catalogue
  (`glb`, `obj`, `fbx`, `gltf`) already rendered through the three.js worker, and
  a search of the whole catalogue for the Blender-only formats returned nothing.
  `stl`, `ply` and `dae` moved onto the worker with this change so they keep
  their thumbnails. Formats with no three.js loader (`.blend`, `.usd*`, `.abc`,
  `.x3d`) get no generated thumbnail for now — the file itself still uploads,
  downloads and serves normally — and regain one when the Blender converter
  ships as an optional plugin (#499). Nothing to do on upgrade; no configuration
  changed. (#500, ADR 0069 amended.)

  Two smaller consequences worth knowing: arm64 deployments are unaffected
  because they never had Blender in the first place (its tarball is x64-only) —
  they have had 3D previews since #498. And the `AA`-side escape hatch that
  forced the old renderer is gone; with one renderer there is nothing to switch
  to. Nobody had it set.

### User-facing changes

- **The seeded demo library now has eleven working studios instead of one.**
  site_a shipped 1,007 assets in which **Animation and Characters had none at
  all**, Marketing Art had 3 and Textures had 8, while Environment held **47.3%
  of everything**. Clicking a studio either showed an empty page or showed the
  whole dataset. It now holds **1,946** assets with every team between 116 and
  421, and Environment down to **21.6%** — a studio with a specialism rather
  than a studio plus ten placeholders (#572, closes #562).

  Two levers, because a floor alone would have left Environment at 37%. **55
  records were on the wrong team in the source data and said so in their own
  tags** — 34 minimap icons tagged `ui`, 18 tiling texture plates tagged
  `texture`, 3 voiceover clips tagged `voiceover` — and moving them to UI /
  Textures / Audio is a correctness fix that happens to cap the biggest team.
  The other 895 are new, drawn from the CC0 Kenney bundle the library already
  came from and of which only ~1.3% was in use. Nothing was deleted: posts,
  collections and sibling groups all reference those ids.

  The **floor is 60 per team, and it comes from the product** — `/search`
  returns 25 results a page and the browse rails render 24 tiles, so a team
  whose whole library fits in one response has nothing to scroll and nothing to
  narrow. It reads as a stub even when it is technically non-empty.

- **45 more video references, chosen to look like a game studio's.** Video
  coverage went from 47 clips to **92**. The additions are searched for
  deliberately — arcade cabinets, controllers and keyboards, neon and glitch
  plates, particles, smoke and sparks, pixel-art animation, esports floors —
  rather than generic stock, and each record records the search that found it.
  They land across Reference, VFX, UI, Marketing Art and Animation instead of
  piling into one bucket (#572).

- **Sponza renders instead of failing.** The canonical Khronos test scene was
  the one 3D asset in the instance stuck at `failed`, because its geometry
  buffer and 69 textures were never staged next to it — the copier attached a
  model's siblings only when it copied the model, so a model already present at
  the destination silently skipped its own companions. It now reaches `ready`
  with a turntable (#572, completes #486).

- **Assets with no preview picture now get a designed tile instead of a blank
  one.** Text and code files never get a rendered thumbnail, and a preview can
  also simply have failed — a 3D scene missing its geometry file, a photograph
  too large for the render cap. Both used to land on an anonymous grey landscape
  glyph that said "image missing" whether the asset was a CAD model, a README or
  a JPEG, which read as a broken tile rather than a deliberate one. The tile now
  states the two facts it actually has: the file's format, set as a wordmark, and
  its kind in plain language — `GLTF / 3D model`, `MD / Document`. Where the card
  does not already show the title next to the tile, the title is in it too, since
  a document is mostly its name. The tile composes itself to the space it has, so
  it holds up from a 60px masonry sliver to a full-width feed column. Rare on an
  image-heavy library — 3 of 1007 assets on the reference install — and much less
  rare on a document- or CAD-heavy one (#558).

### Accessibility

- **Form controls you could not see the edge of.** Inputs, selects and
  text areas drew their border in the same colour as a divider rule, which
  measured **1.38:1 in dark and 1.28:1 in light** against the surface behind it.
  On a divider that quietness is deliberate; on a control the border *is* the
  affordance — it is the only thing saying "you can type here" — and WCAG 2.2
  requires 3:1 for it (SC 1.4.11). 251 controls now use the strong border role,
  which was itself raised to clear the bar: measured on the rendered page,
  **1.38 → 3.98 (dark)** and **1.28 → 3.42 (light)**. Divider borders are
  unchanged; they carry no information and the low contrast there is intended.

- **Focus was easy to lose on those same controls.** 122 of them indicated
  focus by darkening that 1px border — a **1.95:1** change between the two
  states, and one that would have become invisible once the resting border was
  strengthened. They now draw the standard 2px focus ring, measured at
  **7.08:1 (dark)** and **3.39:1 (light)** against the page.

- **Secondary colour ramp fixed before anything used it.** Its white text
  measured 4.46:1 on the steel fill, under the 4.5:1 body-text floor. Now 4.85:1.
  No component is wired to this ramp yet, so nothing changes visually — the point
  is that the first one to reach for it does not ship a failure (#594).

### Fixes

- **The demo profile silently shipped 36 fewer assets than the studio profile it
  is a copy of.** `demo` and `dev` are aliases for `studio-a` and `studio-b`, but
  they were written before the dataset upgrade pass ran — so every upgrade since
  #604 landed on the studio profiles and missed its own aliases. A demo re-seed
  would have dropped all 36 added videos and nothing would have reported it. The
  aliases are re-copied after the upgrade, and a test asserts they match (#572).

- **A site could serve fewer posts than its dataset had.** `posts.json` was the
  one file the archive publisher never wrote — it was copied by hand — so site_a
  served 584 posts against a profile holding 859. The publisher now stages it
  (`--posts`), and warns when it is left stale (#572).

- **A missing source cache reported fully-staged assets as missing.** The
  internet-fetched cache is gitignored and usually absent on a machine that
  already has a populated site, so re-publishing reported 58 present-and-correct
  videos as MISSING and exited non-zero. Absence of a *source* is not absence of
  the *asset*; the check now confirms against the manifest's own byte count
  first (#572).

- **A few catalogue tiles showed a tiny graphic marooned in a big empty box.** The
  splat and line-pattern thumbnails rendered their artwork at about 1% of the tile,
  jammed into the top-left corner. Two separate things were wrong. The images the
  instance was serving had been rendered before the earlier canvas fix (#630) and were
  never re-loaded, so the catalogue was still handing out the old broken pictures. And
  the fix itself only went half way: it measures each drawing on a fixed-size search
  frame, so the safety margin it leaves is a fixed distance in the drawing's own
  coordinates — fine for a big drawing, a quarter of the picture for a small one. Small
  vectors came out filling half their frame. The renderer now measures a second time at
  the drawing's own scale, so the frame is tight whatever the size, and the 110 affected
  images were re-rendered and re-loaded. Images that were already correct are unchanged,
  including sprites whose source deliberately declares a padded canvas — those keep
  their padding. A new checker (`seed/scripts/detect_oversized_canvas.mjs`) measures how
  much of a frame the artwork actually fills; the existing one only sees artwork cut off
  at an edge and reads this failure as healthy (#672).

- **Resetting the demo left stale rows pointing at content that no longer existed.**
  `aa seed --reset` empties the content tables with `TRUNCATE ... CASCADE`, and CASCADE
  only follows foreign keys — so any table that names its target by a *kind + id* pair
  (which cannot have a foreign key) kept its rows while the things they referred to were
  deleted. Notifications about vanished posts, scheduled actions queued against deleted
  assets, workflow history for wiped assets, and featured placements for collections that
  were no longer there all survived every reset. Follower edges were worse: nothing linked
  them to the accounts they described, so each reset added a whole dataset's worth on top
  of the last (149 → 298 → 447 measured across three runs) while every earlier edge pointed
  at an account that no longer existed. A reset now finishes by deleting exactly the rows
  whose target is gone — rows that still point at something real, such as an action
  scheduled against the admin account, are left alone. Every such table in the database is
  now classified explicitly, with the storage pin table deliberately exempt, and a test
  fails if a new one is added without a decision (#569).

- **Search was broken for every signed-in user.** Every authenticated query returned
  an internal error and no results. A change months earlier had removed the "featured"
  flag from collections — featuring became a placement rather than a property — but the
  search query still asked for the old column, so the whole search failed rather than
  just the collection portion of it. Search works again; a test now pins the query
  against the real schema so a removed column cannot silently break it a second time
  (#650).

- **Masonry no longer reshuffles while you scroll.** Each time the feed loaded more
  results, the tiles you were already looking at jumped sideways into different columns.
  The layout balanced all columns by height across the entire list, so adding anything to
  the end genuinely changed where earlier items belonged. Tiles are now placed into
  columns as they arrive and stay put — loading more only ever grows one column downward.
  Measured: previously 30 of 36 visible tiles moved on each page load; now none do
  (#651).

- **Missing blur-up placeholders on posts.** Assets inside a post shipped without their
  tiny preview hash, so tiles popped in from blank instead of fading up from a blur, even
  though the data existed server-side (#648).

- **Masonry overlay controls no longer overflow thin tiles.** Giving each tile its true
  aspect ratio made audio waveforms genuinely thin — the narrowest measured 24px tall —
  while the selection checkbox and options menu need 44px each, so they spilled outside
  the tile they belonged to. Masonry tiles now have a floor tall enough to hold them,
  derived from the controls rather than picked; the overlay keeps only those two
  controls; and everything else about the asset moved into a tooltip that follows the
  cursor and sits outside the artwork it describes. The thinnest assets are slightly
  letterboxed as a result, which is the deliberate trade — a tile too small to click is
  worse than one slightly taller than its picture (#652).

- **Cards fetched images larger than the space they were drawn in.** The hint telling the
  browser how much room a picture would occupy advertised the largest size the install
  generates rather than the actual column width, so browsers downloaded oversized files —
  33% too large on a desktop wall, 113% on a phone. The hint now describes the real slot
  (#639).

- **A written post now returns the same shape a read does.** Creating or updating a post
  returned a response missing the preview availability, pixel dimensions and blur-up hash
  that every read path includes. Nothing visibly broke, because the app re-fetches after
  saving — but four such fields had quietly accumulated, and anything trusting the save
  response would have rendered a card with no picture and no placeholder. The same gap
  existed on two asset write paths and is fixed there too (#655).

- **Audio, 3D, video, fonts and ebooks had no blur-up placeholder at all.** The tiny
  preview hash was only ever computed when the uploaded file was itself an image, so
  every asset whose thumbnail is a *rendered* preview — an audio waveform, a 3D
  turntable, a video frame, a page render, a glyph specimen — had none, and its tile
  flashed blank before the picture arrived. Most visible on audio, which is both the
  largest group and the thinnest tile in masonry. Every preview format now computes the
  hash from the picture it just rendered, and a one-time sweep fills it in for assets
  already in the library — 618 of them on the reference install (#645).

- **The IIIF Image API returned 404 for every asset.** Both the image and
  `info.json` endpoints gated on `assets.has_image`, a column nothing in the
  codebase ever writes, so the condition was true for every asset and the whole
  Image API had been dead since it shipped — with no error, because "404" is also
  the correct answer for an asset that genuinely has no image. Image endpoints now
  serve real bytes, gated on whether a configured IIIF variant is actually stored.

  `info.json` had a **second, unrelated cause**, now also fixed: it reports an
  image's pixel dimensions, and nothing ever recorded them. The metadata
  extractor emits width and height, but no field definition existed to receive
  them, so the values were discarded and every `info.json` 404ed. The
  definitions are now seeded and wired to the extractor — on both fresh installs
  and existing ones. **The IIIF Image API is fully functional for the first time
  since it shipped** (#614, #618).

- **Widescreen art was square-cropped on cards.** Every card requested a
  single 320×320 centre-cropped thumbnail, because that was the only size
  guaranteed to exist. A 16:9 video or a wide illustration therefore displayed
  as a square — visibly disagreeing with its own hover preview, which used the
  true aspect ratio. Cards now pick an appropriately-sized image from the sizes
  this install actually generates, so wide art displays wide and large tiles
  stop showing upscaled thumbnails. The grid's contact-sheet view keeps its
  square crop, which is intentional (#502, #589).

- **Masonry now stacks tiles at their real proportions.** Previously every masonry
  tile was a fixed square, so a 16:9 video and a wide audio waveform were letterboxed
  into identical boxes and the view was indistinguishable from the grid. Tiles now
  follow each image's own aspect ratio — the space is reserved from recorded pixel
  dimensions before the image loads, so nothing jumps. The grid keeps its square
  contact-sheet tiles, which is intentional (#640).

- **Scroll position survives closing an asset or post.** Opening a post from deep in
  the feed and closing it returned you to the top, losing everything you had scrolled
  past. Position and loaded pages are now restored on the post, asset, collection and
  profile routes (#584).

- **The viewer's minimize button did nothing when the navbar was hidden.** Minimizing
  now brings the navbar back, with search usable, instead of leaving the viewer
  indistinguishable from its maximized state (#635).

- **Masonry view rendered as a single full-width column.** For five days the masonry
  layout showed one enormous tile per row instead of a multi-column wall — a CSS length
  property was given a percentage, which silently voided the whole declaration and fell
  back to "one column". Masonry now forms columns that track the tile-size control, on
  desktop and phone alike (#637).

- **Cropped artwork in the seeded catalogue.** Some vector-sourced thumbnails were
  missing chunks of their artwork — cut off mid-shape at the edges. The source files
  declare no canvas size, and the renderer was guessing one and clipping anything that
  fell outside it. 110 affected images were re-rendered; the renderer now measures each
  drawing's real extent first (#630).

- **Viewer gap when the navbar auto-hides.** Opening a post after scrolling far
  enough that the navbar had slid away left a navbar-sized gap above the viewer,
  with the feed's tiles bleeding through. The viewer's top edge was glued to a
  measured navbar height that never updated when the navbar hid (a transform,
  which resize observers can't see). It now tracks the navbar's actual state —
  expanding flush to the top of the screen when the navbar hides, and yielding
  the space again when it returns, with a matching animation (#628).

- **Regenerated previews never reached the browser.** Asset byte routes shipped
  `Cache-Control: immutable, max-age=31536000` with an ETag derived from the URL
  path — a validator that cannot change — and answered conditional requests with
  304 without ever consulting the stored bytes. Once a client had cached a
  variant, no sequence of requests could return updated content, so an operator
  who used "Recreate previews" after a renderer fix could never see the result.
  Validators are now derived from the stored bytes, and revalidation is permitted
  (#620).

- **EXIF metadata extraction processed zero assets.** The backfill selected on the
  same never-written `has_image` column, so a run would report success having
  enqueued nothing. It now selects on file format — the formats the metadata
  pipeline actually has an extractor for, EXIF plus camera raw. (Extracted values
  still need field definitions with an extraction source configured before they
  land anywhere; tracked in #618.) (#579)

- **Admin featured-content thumbnails.** The curation list at
  `/admin/content/featured` could not render a thumbnail for *any* subject:
  asset tiles were gated on the same never-written column (fixed with it), and
  collection tiles had no cover resolution at all — the public rail resolved
  covers since #559, but the admin list never received the same treatment.
  Operators now see real covers for both subject kinds, including team-tier
  covers the public rail rightly refuses to anonymous visitors (#619, #625).

- **AI asset hints never identified images.** The AI bridge derived its MIME hint
  from the same dead column, so it was never set. It now derives a real MIME from
  the file extension (`image/png` rather than the `image/*` wildcard it aspired
  to) (#579).

### Operator-facing changes

- **New capability `users.pii.read` — session IP addresses now need it.** The admin
  view of a user's sessions (`/admin/users/{ref}/sessions`, and the "Active sessions"
  panel on the user detail page) returned each session's raw client IP to anyone
  holding `users.read`, while the audit log has required a dedicated
  `system.audit.pii.read` for actor IPs since v0.5.0. Same data class, two different
  bars — so the looser one was raised rather than the stricter one lowered. `users.read`
  still lists the sessions, labels the devices, and revokes them; the address is
  additionally gated on `users.pii.read`, exactly as audit gates actor IPs. `system.admin`
  is unaffected (it satisfies every capability). **Operators who want an existing
  non-admin role to keep seeing session IPs must grant it the new capability** — the
  field is simply absent otherwise, never blank. Documented as a rule for every future
  IP-bearing surface in ADR 0072 (#573).

### API

- **Removed: `asset_has_image` from featured-item payloads.** It reported whether
  a raster thumbnail existed for a tile's cover asset, and it was **always
  false** — the underlying database column had no writer anywhere, in any
  install. Clients should use `preview_available`, which is computed from live
  variant existence and has been the trustworthy signal since it was added. No
  client behaviour changes, because nothing could have usefully depended on a
  field that was universally false. The column itself was dropped in the same
  change (#579).

- **`ladder_available` on asset payloads** — reports whether the *complete*
  configured preview ladder exists for an asset, so clients can build a responsive
  `srcset` instead of assuming a single thumbnail size. Computed against the
  operator's configured rungs rather than a hardcoded list, so an install that
  tunes its ladder is described accurately (#591).

- **`GET /previews`** — the rung keys and dimensions this install generates, so a
  client can build width descriptors without hardcoding defaults. Governed by
  public mode: anonymous on a public install, 401 on a private one (#591).

## [v0.6.0] — 2026-07-23 — Public read surface + demo hardening

### Security

- **IIIF tiles respect content permissions.** A signed-in user who could see that a
  restricted, team-only or embargoed asset existed could still download its full-resolution
  IIIF image tiles, because the tile endpoint streamed bytes without the content check the rest
  of the app applies. Tiles now return 404 to anyone who may not read the asset's content, the
  same answer as for an asset they cannot see at all (#476, PR #493).

### User-facing changes

- **Public user-profile pages.** Every user now has a profile page, reachable by
  username (`/users/by-username/{name}`) or stable ref, showing their display
  name, avatar, and the assets/posts/collections a viewer is allowed to see. It
  reuses the existing visibility rules — anonymous visitors see only public work
  (and only when public mode is on), and an owner can opt out of anonymous
  exposure. This also cleared the last of the dead author/similar-asset links
  (#478).

- **Shared view controls across every asset surface.** The browse view switcher
  (grid / masonry / thumbnail / list) and sort direction now appear on the
  profile and post-by-asset pages too, not just the main browse — one consistent
  control bar everywhere assets are shown (#511).

- **Faster 3D previews, and multi-file models fixed.** Open-format 3D previews
  (glTF/GLB, FBX, OBJ) now render through a headless three.js worker instead of
  Blender — much faster, and **arm64 deployments get 3D previews for the first
  time** (the Blender path was amd64-only). Multi-file glTF (a `.gltf` plus its
  external `.bin`/textures) now renders correctly, where before it failed
  silently (#497/#498/#507/#508, #486). Blender stays as an automatic fallback.

### Fixes

- **Federation-path query bug.** A metadata-adapter query referenced a
  nonexistent column (`owning_team_id` instead of the real `team_id`), so that
  path errored on every call. Pre-existing since ≤v0.5.2 and invisible to
  standard CI (which doesn't run federation); caught by the federation nightly
  and fixed before this release (#538).

- **CI reliability.** A large hardening pass on the test suite — shared-auth
  setup resilience, worker-isolation races, and timeout tuning — so a green run
  genuinely means green, not retry-masked (#485, #481, #505, #527, #535).

## [v0.5.2] — 2026-07-21

A content-visibility capability so read-only viewers (the public demo) can see
their whole catalogue.

- **`content.read.all` capability (#474).** A content-plane-only read cap,
  honored solely in `visibility.CanReadContent` alongside the `system.admin`
  wildcard — it grants asset-byte reads at every sensitivity tier and nothing
  else (no admin surfaces, no writes; it is not a wildcard). This lets a
  read-only role (e.g. the demo viewer) see `team`/`restricted` content that
  would otherwise return blank "Preview unavailable" tiles, without exposing
  any administrative surface. Migration `00014` defines the cap; granting it to
  a role is a deploy-side provisioning step (ADR 0060).

## [v0.5.1] — 2026-07-21

> **Correction (2026-10-07):** three statements in this section were inaccurate and are
> corrected below. Operators could not create scheduled actions in this release; the GDPR
> anonymisation path and setting a legal hold were not reachable; and 3D previews on
> published images were added for the first time, not restored.

Promoted all of `dev` since v0.5.0 — the foundation work below (audit
retention/export, scheduled actions) plus two demo-surfaced fixes and a
visibility-consolidation batch. A patch version number, a substantial release.

### Operator-facing changes

- **Audit-log retention and export.** The audit log now has a retention
  policy: retention periods stored per event category (a category without
  its own row keeps a 7-year default), and a nightly pass that purges
  expired events while skipping any event marked with a legal hold. This
  release added no API or admin screen to change a category's retention or
  to place a legal hold. A function that anonymises a user across the log
  for a GDPR erasure request exists in code, but nothing in the app calls
  it yet. The whole log can be exported as CSV or NDJSON over a date range,
  streamed so exports of millions of rows don't exhaust memory; IP
  addresses are withheld from the export for callers who can't see them in
  the live view.

- **Scheduled actions engine.** The engine that runs a stored action at a
  future time (change an asset's sensitivity, soft-delete, change state, or
  notify) shipped, with admin endpoints to list pending actions and cancel
  one before it fires. Each action executes atomically with its audit
  entry, so it either fully happens and is logged or fully does not; a
  failure is recorded rather than half-applied. This release added no way
  to create a scheduled action: the first creation path arrived in v0.11.0,
  when authors gained scheduled publishing for their posts. The
  asset-gating features that would use the engine (blur, reveal, timed
  embargo lift) are planned (ADR 0020).

### User-facing changes

- **Shareable, reloadable asset pages.** Assets now have a real
  `/assets/[id]` page, so a link to an asset opens, reloads, and shares
  correctly. Before this, clicking an asset inside a collection
  dead-ended on a "Not found" page — the tile linked to a route that
  never existed (#475). A build-time link-integrity check now guards
  against dead internal links (ADR 0068).

- **3D previews work on published builds.** Turntable thumbnails for 3D
  models (glTF / OBJ / FBX and more) had never been generated on released
  images, because the published image had always shipped without the
  renderer, so every 3D asset showed no preview (#470). This release added
  the renderer to the published image for the first time. Fixed for amd64,
  with a build-and-render smoke so it can't regress unnoticed.

### Fixes

- Content-visibility hardening: soft-deleted collections no longer
  appear to signed-in non-owners, and the IIIF image path enforces the
  same visibility rule as the browse grid (#451, #460), plus audit and
  admin-gating cleanups (#458, #431).

## [v0.5.0] - 2026-07-21 - Public mode: anonymous browsing

Content is now reachable without an account, on an operator's terms. The
visibility model got a single enforcement point, sensitivity moved to the
content plane, and opening the surface surfaced (and closed) three
pre-existing access holes in the foundation it was built on.

### Operator-facing changes

- **A `public` visibility tier now exists** for collections and posts, and
  anonymous callers have a defined, enforced view of content: published,
  public, ready assets and public collections/posts only. Content
  visibility is decided in exactly one place — the visibility predicate —
  which every read path splices in (ADR 0063).
  Authenticated behaviour is deliberately unchanged. An authenticated
  caller still *sees* assets of every sensitivity in listings — that is
  intended, not a gap: sensitivity gates the bytes, never the rows, so
  restricted material stays listed as a locked item rather than
  vanishing (ADR 0020 via ADR 0064).
- **Asset browse now goes through that same predicate.** The browse query was
  sqlc-generated static SQL, which cannot accept a runtime fragment — it was
  the one read path visibility could not reach. Converted to hand-built SQL and
  gated. The superadmin-only `include_deleted` flag waives the soft-delete
  check **and only that** — publication status, sensitivity and processing
  state still apply, so the flag cannot drift into meaning "skip authorization".

- **Asset sensitivity is now enforced when serving files.** Previously any
  authenticated caller could download any asset's bytes — including `draft`
  and `restricted` material — because the byte-streaming endpoints checked
  only that a caller was signed in. Sensitivity now gates **content**: `team`
  assets require team membership, and `restricted`/`embargo` are limited to
  the owner and system administrators. Listing is deliberately unchanged —
  restricted assets remain visible as locked items rather than vanishing
  (ADR 0064, following ADR 0020). Denials return 404 rather than 403 so a
  response cannot be used to confirm that a restricted asset exists.

- **Two remaining copies of the visibility rule were removed, and a
  latent IIIF gap was found in the process.** Reverse-image search
  carried its own hand-written "anonymous sees public only" filter; it
  now uses the same visibility predicate as every other read path,
  which also correctly hides draft and still-processing assets that the
  old copy let through. The IIIF manifest layer keeps its own
  sensitivity gate — investigation confirmed it is not a duplicate but
  the *only* thing refusing a restricted asset's manifest to an
  anonymous caller, and a misleading code comment that invited its
  removal was corrected.

- **Audit-log IP addresses are now gated behind their own capability.**
  A read-only auditor could previously see the IP of every actor in the
  log — personal data that identifies people and approximates their
  location — because it rode along with the ordinary
  `system.audit.read` view. Seeing *what happened* and seeing *from
  where* are now separate grants: `system.audit.read` returns the log
  without IPs, and a dedicated `system.audit.pii.read` is required to
  see them. The address is withheld at the API, not merely hidden in
  the UI.

- **Access requests can no longer name a capability that doesn't exist.**
  `requested_capability` on an asset-access request was free text stored
  verbatim, in a field that feeds an authorisation decision — so a
  requester could put anything at all in it. It is now constrained to
  the real capability registry by a foreign key, and a request naming an
  unknown capability is rejected with a clear 400 instead of failing
  deeper in. Deleting a capability that still has outstanding requests
  now fails loudly rather than silently discarding the record of who
  asked for what.
  This narrows the field rather than fully securing it: a request can
  still name a *real* capability the requester shouldn't be able to ask
  for. Which capabilities are legitimately requestable is decided with
  the access-grant flow, which remains deliberately unbuilt.

- **A logged-out visitor now has something to look at.** Curated
  content can be featured for a public audience, and the front page
  renders it. Featuring is now a placement rather than a flag on the
  thing featured — the same collection can be featured publicly and
  internally at once, with its own ordering in each, and an individual
  asset can be featured without wrapping it in a collection.
  Two separate featured mechanisms had grown up side by side; there is
  now one. Featuring never widens access: a featured item renders only
  if the viewer could already see it, so publishing the rail does not
  publish the library.

- **Public browsing is now an operator choice, and it is off by
  default.** Anonymous access had no switch: any instance running this
  code served its public content to the internet whether the operator
  wanted that or not, and an existing install would have had it turned
  on by an upgrade. There is now a setting for it, enforced at the API
  rather than by hiding pages — turning it off means anonymous requests
  are refused, not merely unlinked. A fresh install starts private, and
  first-boot, login and SSO keep working with it off.

- **Signing in no longer hid public collections, and logged-out
  visitors could no longer see private ones.** Two visibility defects
  surfaced while opening anonymous access, both now fixed. An
  authenticated user got "not found" on a public collection they did
  not own — signing in *removed* access, and an administrator saw less
  than a logged-out stranger. Separately, the collection **list**
  endpoint applied no visibility rule at all, so an anonymous request
  returned every collection in the system, private ones included, with
  their names. Listing now goes through the same single visibility
  decision as every other read path.

- **A collection's contents are now visible to logged-out visitors —
  and were previously readable by any signed-in account.** Listing what
  is inside a collection applied no visibility check at all: any
  authenticated caller could enumerate the full contents of any
  collection by id, including collections they had no access to, and the
  response carried titles, types and publication status for draft
  material. The endpoint now checks the caller may see the collection,
  and filters the contents themselves — so a public collection shows
  only its public items to an anonymous visitor, while its owner still
  sees everything. Public collection pages render their contents rather
  than appearing empty.

- **Browsing without an account now works.** Listing assets and
  collections, and opening a single asset or collection, no longer
  require a signed-in caller: `GET /assets`, `GET /assets/{id}`,
  `GET /collections` and `GET /collections/{id}` serve anonymous
  requests, with the visibility predicate deciding what comes back —
  published, public, ready content only. Every write path still
  requires authentication.
  **This also closed a pre-existing hole**, which is the more important
  half: the two detail endpoints previously checked only that *some*
  caller was signed in and then fetched by id, so any authenticated
  account could read any asset or collection — including another
  user's private collection — simply by knowing its id. Both now run a
  real visibility check, and a denial returns 404 rather than 403 so a
  response cannot confirm that a hidden item exists.
  One consequence to expect: a public collection's *contents* are not
  yet anonymous, so a logged-out collection page shows its title and an
  empty body until that lands separately.

- **Anonymous visitors can now load public images.** The byte-streaming
  endpoints previously required a signed-in caller before anything else
  ran; they now defer to the same content check, which admits anonymous
  callers to `public`-tier assets and nothing else. `team`, `restricted`
  and `embargo` bytes remain unreachable without an account, across
  every byte-serving path (originals, derivatives, HLS segments and
  archive entries). This is the first surface where an anonymous request
  receives real content rather than metadata — the metadata endpoints
  are still authenticated and land separately.

### Infrastructure / housekeeping

- **The site now rebuilds from a signal that can fail.** When docs
  this repo owns change, the marketing site was rebuilt by firing a
  Cloudflare deploy hook — a bare POST that reports success for having
  been sent, not for a build that worked. Nineteen production deploys
  failed over twenty-four hours behind that signal with nothing to show
  it. The trigger now dispatches to the site repository instead,
  carrying the exact commit that changed so a rapid second push cannot
  cause the wrong content to be built, and a rejected credential fails
  loudly rather than skipping silently.

- `app/schema.sql` refreshed from a cleanly migrated database. The
  committed copy had drifted in **column order** — Postgres physical
  order is creation order, so columns added by later migrations land at
  the tail, and the stale file described an order the migrations never
  produce. That silently changed which Go types sqlc generated. Query
  column lists were realigned with the real schema; pg_dump's
  `\restrict`/`\unrestrict` markers are stripped so the file is
  byte-reproducible.
- Version files corrected to 0.4.0 (they had been left at 0.3.1).

## [v0.4.0] — 2026-07-18

Operator visibility: the async pipeline and the storage layer are now
observable and manageable from the admin surface. No-spec-impact.

### Operator-facing changes

- **Jobs admin.** The whole async pipeline (derivatives, previews, AI
  tagging, federation outbox) runs on the job queue, and until now it could
  only be inspected with `psql`. New surfaces, read-gated on
  `system.jobs.read` so a read-only operator can watch without holding
  `system.admin`: **queue** (jobs by status/type with age and priority),
  **workers** (active workers, lease state, stale-lease flag), **live**
  (status counts), **failed** (with `last_error`), **kinds** (per-type
  concurrency), **schedules** (future-dated work). Requeue, cancel, and
  concurrency edits require `system.admin`; a job that is currently running
  is never touched by either action.
- **Storage admin.** **Usage** (deduplicated bytes on disk, originals vs
  derivatives, breakdowns by content type and backend) and **variants**
  (per-family inventory), read-gated on the new `system.storage.read`.
- **Storage integrity sweeps.** `orphan_scan` reconciles the object store
  against the database in both directions; `checksum_verify` re-hashes
  stored bytes against the content-addressed key. Both run as batched,
  resumable job kinds, so they appear in the jobs queue like any other work,
  and both report into an admin surface. Findings are **advisory** and
  record scan time; no destructive cleanup ships in this release.
- **About reports the real version.** The page previously showed a
  hard-coded placeholder. It now reads a new anonymous `GET /build-info`
  endpoint serving the version baked in at build time. The displayed licence
  was also corrected to AGPL-3.0-only, matching the repository.
- **Help is visible to read-only operators.** Documentation, shortcuts,
  about, release notes, and support are now explicitly public admin tiles
  rather than implicitly superuser-only, and appear identically on desktop
  and mobile (ADR 0061).

### Infrastructure / housekeeping

- Storage backends gained an ordered, cursor-resumable `List` (ADR 0062).
  Filesystem walk order is not lexicographic over the key space, so the fs
  backend prunes and sorts to honour the contract; a shared contract test
  enforces it for every backend.
- Dependabot grouped per ecosystem into minor-and-patch versus majors with a
  lower open-PR limit, so routine bumps stay auto-mergeable and a batch no
  longer starves the self-hosted runners ahead of a release.
- Pre-checkout stale-`.git`-lock sweep on every self-hosted job, fixing
  intermittent checkout failures caused by cancelled mid-fetch runs.

## [v0.3.1] - 2026-07-18

Admin read-cap UI + foundation cleanup. No-spec-impact.

### Operator-facing changes

- **Admin UI for read-cap holders.** The frontend half of v0.3.0's read
  capabilities: the admin menu + route guard now gate **per-tile on the
  capability each surface enforces**, so a read-only role (without
  `system.admin`) sees and can browse the admin sections its caps permit —
  the admin menu lights up on the public demo. Backend still enforces every
  write.

### Infrastructure / housekeeping

- Repo-wide `gofmt` normalization + a `gofmt -l` CI gate.
- `make release` target codifying the release prep (version bump, openapi
  regen, drift check, open the promotion PR) — does not tag or toggle
  protection.
- Dependabot `github-actions` group split (routine bumps auto-merge; majors
  gated); steel secondary token wired into the Alert info tone.
- CHANGELOG + roadmap reconciled to current (they had drifted two releases
  behind).

## [v0.3.0] — 2026-07-17

Derivatives, read-only admin, responsive UI. No-spec-impact.

### Operator-facing changes

- **Media derivatives generated on seed/upload.** `aa seed` (and the
  upload path) now produce `col`/`hires`/`screen` thumbnails plus
  `sprites.jpg` video hover-scrub sheets — the browse grid renders real
  thumbnails instead of 404ing, and videos get a slideshow preview.
- **Read-only admin access.** A role can hold `*.read` admin
  capabilities and browse the admin surface **without** the
  `system.admin` superuser cap — six previously superuser-only surfaces
  (activities, featured, license, metadata-extraction, federation,
  requests) now render read-only, and the admin menu + route guard show
  each section per the capability its handler enforces. Backend enforces
  every write regardless.
- **Responsive + accessible UI.** Browse + navbar are fluid from a 390px
  phone to a 3840px / 32:9 ultrawide — an `auto-fill` grid where size is
  the lever and column count is the outcome (no breakpoint cliffs), an
  Instagram-style single-column `feed` view, hide-on-scroll chrome, and
  WCAG 2.2 AA target sizing on coarse pointers. Desktop layout unchanged.
- **Featured content curation** is seeded, so the admin Featured rail and
  the public collections featured tab both show content on a fresh seed.
- **Operator-bug fixes.** `PATCH /admin/system/site` now merges instead
  of blanking omitted fields (was: updating base_url wiped the site
  name); unroutable file extensions no longer mint guaranteed-terminal
  preview jobs; the nightly `ref` dispatch footgun is closed.

### Infrastructure

- CI/nightly stability arc — per-run compose isolation + resource caps,
  and five stacked shared-daemon/host causes fixed; the federation
  nightly is green for the first time since 2026-06-21. Repo-wide `gofmt`
  normalization + a `gofmt -l` CI gate.

## [v0.2.0] — 2026-07-16 — Admin surface unlock + public demo

Post-v0.1.2 incremental work. No-spec-impact.

### Operator-facing changes

- **Admin tiles unlocked (Tier 1–2).** The admin surface is now fully
  navigable: audit-log viewer (`/admin/audit`), per-user active
  sessions + capability grants/revokes, resource requests, **trash**
  with soft-delete restore across assets/posts/collections, system
  log, and an **API explorer served from the Go binary**
  (`/api/v1/openapi.json`, replacing the external-spec fetch).
- **`AA_DEMO_MODE`.** Env-gated demo mode — a `demo`/`demo` credential
  hint + fill button on the sign-in screen and a read-only banner
  when signed in as the demo user. Off by default; zero footprint on
  real installs.
- **Public read-only demo** at `demo.artist-alley.org` — runs the
  release image behind a write-blocking nginx edge, seeded from the
  Layer-A dataset, and auto-redeploys on each release.

## [v0.1.2] — 2026-07-15

> Reconstructed from the `v0.1.1..v0.1.2` commit range — this release was
> tagged without CHANGELOG or GitHub release notes at the time.

Brand, polish, and dependency hygiene; no wire-format changes.

### User-facing changes

- **Burnt/Steel brand.** Repaletted to the burnt accent + steel secondary,
  wired through components; finalized the chevron mark and the configured
  site-name handling; enlarged the sign-in brand mark; added a `viewBox`
  to the favicon/logo SVGs so the browser-tab favicon renders.
- **API docs are cleaner.** A usable getting-started, clearer error
  documentation, and internal phase codes dropped from the published spec
  (the first pass of the ongoing scrub).
- **Install quickstart fixed** — corrected `AA_MASTER_KEY`, the image path,
  the cosign identity, and pgvector setup.

### Fixes

- **Per-type job concurrency caps** are now applied in the single-process
  worker pool.
- **Saved-search notifications** no longer hot-loop — reschedules are
  grid-aligned.

### Infrastructure / housekeeping

- Supply-chain forks retargeted from `mscrnt/*` to `Artist-Alley-Org`.
- `pdfjs-dist` upgraded to v6; dependency sweep clearing Dependabot alerts.
- Test suite isolated from the shared dev database (#291); CI prunes
  dangling images to stop a runner disk leak.
- Real-world IP scrubbed from published surfaces; ArchivePub stamped
  v1.0-final (spec-only).

## [v0.1.1] — 2026-07-13

> Reconstructed from the `v0.1.0..v0.1.1` commit range — tagged without
> notes at the time.

A patch release restoring media processing and clearing shipped-artifact
vulnerabilities.

### Fixes

- **In-process worker pool never claimed jobs** (nil `Types` + a gate
  guard), so media processing silently stalled after v0.1.0. Fixed (#279)
  — this is the reason v0.1.1 exists.
- **GHCR image owner casing** — the org rename broke edge + release image
  pushes; the owner is now lowercased (#280).

### Infrastructure / housekeeping

- Shipped-artifact vulnerabilities cleared (torch floor raised, `aa-clip`
  bumped, npm sweep) — all open Dependabot alerts closed.

## [v0.1.0] - 2026-07-12 - Encryption arc (Phase 1.22.I)

The full encrypted-federation arc (1.22.I-a through 1.22.I-i) is
shipped + dogfood-validated end-to-end. ArchivePub spec at
**v1.0-rc1** with Appendix A conformance test vectors locked.
Seven-day soak window through **2026-06-22**; v1.0 final ships
as a no-code spec-only commit if soak is clean (otherwise
v1.0-rc2 first).

### Operator-facing changes

- **New** `POST /account/security/rotate-federation-keys` —
  user self-rotation of the X25519 federation keypair. Previous
  key is retained for the configured grace window (default 30
  days) so in-flight envelopes still decrypt.
- **New** `POST /admin/federation/users/{ref}/rotate-keys` —
  operator-initiated rotation for compromised-key recovery.
  `rotated_by_user_ref` records the admin's `user.ref` so the
  audit feed distinguishes recovery from self-rotation.
- **New** `GET /admin/federation/key-health` — aggregate
  observability dashboard data: users without a keypair, remote
  actors missing encryption keys, peers without negotiated
  capabilities, retained keys near expiry. Drill-down rows for
  the first + last categories ride along.
- **Behavior** Federation activities for `restricted`-tier
  assets are now encrypted end-to-end via NaCl-box. Senders
  refuse to dispatch when the recipient peer hasn't negotiated
  the `nacl-box` capability OR the recipient's pubkey isn't
  cached locally.
- **Behavior** Receivers reject plaintext envelopes targeting
  `restricted`-tier assets with `reject_reason=encryption_required`
  + audit `federation.inbox.encryption_required_rejected`.
- **Behavior** Asset sensitivity is set at create time (default
  `public`) and consulted by both sender + receiver gates.
  Changing the tier post-create propagates to in-flight
  emissions automatically (intentional: simpler than copy-at-
  grant semantics; a follow-up phase can layer the alternate
  behavior on top if operator feedback demands).

### Wire-format additions

- `aa:encryptionPublicKey` block in actor profile JSON (v0.3).
- `supported_capabilities` field in peer handshake offer /
  confirm envelopes (v0.4).
- `encryption` block in envelope JSON — per-recipient NaCl-box
  ciphertext + sender/recipient key id+version + nonce (v0.5).
- New reject reasons: `decrypt_failed` (v0.6),
  `encryption_required` (active at v1.0-rc1).

### New conformance test vectors

Appendix A of the spec now lists the 8 active scenarios under
`scripts/dogfood/scenarios/` that any conformant ArchivePub
implementation MUST pass against a peer running the reference:

- `01-like-cross-instance` — wire signature + dispatch
- `05-restricted-asset-roundtrip` — receiver-side defense gate
- `06-wire-dispatch` — outbox dispatcher + sub-1s p99
- `07-encryption-key-distribution` — actor profile + remote-actor cache
- `08-capability-negotiation` — handshake intersection
- `09-outbox-encryption-sender-side` — NaCl-box envelope shape
- `11-refusal-flip` — sensitivity-driven sender refusal
- `12-rotation-lifecycle` — rotation + sweeper + admin observability

Scenarios 02, 03, 04 remain outline scripts pending product
wiring (collection share UI, cascade observability).

### Migrations

| # | Schema change | Phase |
|---|---|---|
| 00007 | `federation_user_keys` table — X25519 keypair storage with `is_current` partial unique + multi-version retention | 1.22.I-b |
| 00008 | `federation_remote_actors.encryption_public_key` columns | 1.22.I-c |
| 00009 | `federation_peers.capabilities` + `capabilities_negotiated_at` | 1.22.I-d |
| 00010 | `federation_outbox.was_encrypted` + sender/recipient key version observability | 1.22.I-e |
| 00011 | `federation_inbox.was_encrypted` + `decrypted_with_key_version` | 1.22.I-f |
| 00012 | `federation_outbox.refused_reason` + `status='refused'` admission | 1.22.I-g |
| 00013 | `federation_user_keys.rotated_at` + `rotated_by_user_ref` + `system_config.federation.user_keys.retained_until_days` | 1.22.I-h |
| 00014 | `assets.sensitivity` (tier vocabulary + partial index on restricted/embargo) | 1.22.I-i |

### Backend admin observability

- 3 new audit events: `federation.user.key_rotated`,
  `federation.user.key_retained_expired`,
  `federation.inbox.encryption_required_rejected`.
- Background `userkeys.Sweeper` goroutine — ticks every hour
  with a boot-time first sweep covering downtime expirations;
  emits one audit per non-zero reap (quiet steady state).
- Receiver-side dispatcher stage-3.5 — gates plaintext envelopes
  against the target object's sensitivity tier via the
  `SensitivityLookup` callback (currently resolves `asset`-kind
  objects; other kinds pass through pending their own
  sensitivity columns).

### Out of scope / deferred

- Per-peer policy overrides ("always encrypt to peer X")
- Cross-instance key revocation broadcasts
- Hardware-token / HSM integration
- Algorithm migration mechanics (X25519 → P256 / PQ)
- `federation_shares.sensitivity` copy-at-grant semantics
  (asset-axis sensitivity is the single source of truth at v1.0-rc1)
