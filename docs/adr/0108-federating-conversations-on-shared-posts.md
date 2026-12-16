---
id: "0108"
title: Conversations on shared posts federate under a negotiated profile
status: proposed
date: 2026-12-08
area: architecture
phases:
  - "1.22"
supersedes: []
related:
  - "0043"
  - "0044"
  - "0049"
  - "0064"
  - "0104"
  - "0106"
tags:
  - federation
  - comments
  - likes
  - shares
  - received-posts
excerpt: >-
  People act on objects another instance shared with them through the
  existing owner-directed v1 activities. The origin of a shared post sends
  the post and its local conversation only to the exact grants that authorize
  them, under an opt-in negotiated profile. Each delivery binds what it
  carries to the grant it was sent under, and every read and action is
  decided per request from that binding and the live grant.
---

# ADR 0108: Conversations on shared posts federate under a negotiated profile

## Status (2026-12-08)

Proposed for #1608, which the release owner kept in v0.12.0 on 2026-12-08
after being told that propagating conversations on local posts needs a
negotiated protocol extension and a received-post model. This record is
architecture only. It changes no code, no normative v1 text, no capability
set and no production wiring. Advertising the profile is a later decision
with its own gate.

**Amendment (2026-12-16, private review candidate).** For the bilateral
negotiation review of #1608, the private review candidate adds the exact
`conversation-1` token to the reference implementation's normal
capability set (`peer.KnownCapabilities`, with a dispatch purpose). Two
candidate builds negotiate it in the normal handshake, and the profile is
in effect only where the stored intersection holds both `conversation-1`
and `share-lifecycle-1`, under the unchanged peer, owner and grant scope
rules; a pairing with a build that does not advertise it, or without
`share-lifecycle-1`, stays quiet. The two-instance gates below run on that
normal handshake, with no test-only advertisement; the one test of a peer
without the profile suppresses the token for its own handshake. No
published build advertises it, so this is not the advertisement decision
above, not a release and not a freeze of the v1 §16.8 draft. It enables no
asset profile: `archival-1`, `original-transfer-1`, `derived-transfer-1`
and `asset-metadata-1` stay unadvertised, and the received-asset release
gates (#1574, #1582) still apply. No wire, member, schema, API or UI
change comes with it.

## Context

#1608 asks for two directions. A person on the receiving instance acts on
an object another instance shared with them. The comments and likes made
on a shared local post reach the peers it was shared with. Its acceptance
requires both directions through two production-wired instances, including
grant, downgrade, revoke, expiry, wrong-peer, insufficient-scope, duplicate
and reordered cases, and an explicit statement of unsupported target kinds.

What exists at dev `410bb7cc`:

- **Comments go to the commented object's owner only.** v1 §7.5.5
  (docs/spec/federation/v1.md:1477, the #1604 clarification) makes `object`
  the commented object on the receiving instance and sends a comment on an
  object of the sender's own instance nowhere. `commentRecipient`
  (app/internal/federation/outbox/resolver.go:620) routes by the origin of
  `target_uri`, so a comment on a local post resolves to
  `recipient_set_empty`. The dispatcher computes visibility and sensitivity
  on the comment row (outbox/dispatcher.go:290 and :301), and the comment
  branch (resolver.go:393) never reads them.
- **Likes of another instance's object** go to the owning peer only, after
  a live inbound grant covers the liking user at view scope
  (`likeRecipient`, resolver.go:675).
- **Retractions follow the original.** `priorRecipients` (resolver.go:734)
  sends an `Undo` of a Like, and a `Delete` or `Update` of a comment, to the
  recipients of the original's outbox rows, with no current-grant check.
- **A share's audience is its row.** `explicitShares` (resolver.go:854)
  reads live, unrevoked, unexpired share rows on an enabled, connected peer
  on every call, and the share branch addresses by the share row
  (resolver.go:366). Scopes rank `view` below `comment`, `annotate` and
  `remix` (`ShareScope.Covers`, app/internal/federation/vocab.go:412).
- **The sender queues one row per recipient.** The outbox is unique on
  activity and peer for a peer-wide row, and on activity, peer and target
  user for a named one (app/schema.sql:8397 and :8404). The named target
  user selects the key an encrypted delivery is sealed to
  (outbox/delivery.go:590). The envelope's `to` comes from the activity
  (delivery.go:1033), so a plaintext delivery does not say which grant it
  was sent under.
- **Delivery retries only transient answers.** A 2xx marks the row sent. A
  4xx other than 429 is terminal (delivery.go:679 and :871). A 429, a 5xx
  or a timeout is retried on the backoff schedule, at most five attempts
  (delivery.go:892).
- **The receiver answers at receipt and applies later.** An authenticated
  envelope is stored and answered 202 (app/internal/federation/inbox/handler.go:570).
  A duplicate activity id is answered from the stored row (handler.go:56),
  because the inbox is unique on `activity_uri` alone (app/schema.sql:4160).
  Dispatch runs afterwards. A transient failure is retried up to five times
  (inbox/dispatcher.go:140), and a refusal such as `unknown_object` is
  recorded on the row and never reaches the sender (inbox/handler_social.go:17).
  A reply whose parent is not held is refused that way
  (`ErrRemoteParentNotFound`, app/internal/http/api.go:2475), so today it
  is dropped, not retried.
- **The receiver keeps grants, not posts.** `federation_inbound_grants`
  (app/internal/db/migrations/00077_federation_inbound_grants.sql:40)
  records each grant's object, recipient, scope and supersession under
  `share-lifecycle-1` (peer/capabilities.go:131), and authorization reads it
  on every decision (`inboundgrants.Store.Allows`,
  app/internal/federation/inboundgrants/store.go:535). The only
  received-object record is the received asset (00086), read under its own
  per-request rule (receivedassets/rule.go:15, ADR 0104). The asset receiver
  waits a bounded time for a grant that may arrive late (`awaiting_grant`,
  24 hours, app/internal/federation/assetingest/ingest.go:249), and the
  grant's arrival wakes exactly the waiting records
  (`WakeAwaiting`, assetingest/await.go:163).
- **The owner applies inbound social activity to its own objects.**
  `extractObjectRef` (inbox/handler.go:768) classifies `posts` and `assets`
  targets on the receiver's own origin. The comment and like records accept
  both kinds (the `comments_target_kind_check` and `likes_target_kind_check`
  constraints, migration 00001). The owner authorizes each write against
  its own shares in `InsertRemoteComment` and `InsertRemoteLike`
  (app/internal/social/inbound.go:541 and :94). An `Update` of a comment
  adds content and needs a live share at comment scope
  (inbox/handler_social.go:361).
- **The user entry points are local.** `LikePost`, `UnlikePost` and
  `CreatePostComment` (app/internal/social/handler.go:254, :356 and :530)
  take local post ids and require a readable local post. Implementation
  status D3 (v1.md:41) records that no page or API yet likes or comments on
  another instance's object.

## Decision

### Owner-directed actions on received objects

A local user likes, unlikes, comments on, replies to, edits or deletes
their comment on a received object through new page and API entry points.
The activity goes to the object's owner over v1 §7.5.5 and §7.5.6, routed
by `commentRecipient` and `likeRecipient` as today, with the #1572
lifecycle. Comments use `Update` and `Delete`. Likes use `Undo`. No v1 wire
text changes.

This direction depends on the owner's implementation. The reference
implementation applies these activities to `post` and `asset` targets it
holds and has shared with the sender at the needed scope, since #1604,
#1572 and #1570. Another peer may refuse a kind or not apply the activity
at all, and a refusal at its dispatch never reaches the sender. The sender
therefore shows such an action as sent, not as applied, and states every
kind other than received posts and received assets as unsupported.

Coverage differs by kind (clarified 2026-12-16 for #1608):

- **A received post.** A user likes it, comments on it, replies to a
  comment its conversation shows, and edits or withdraws their own
  contribution. The origin's own conversation on the post reaches them
  under `conversation-1`.
- **A received asset.** A user likes it, comments on it at top level, and
  edits or withdraws their own contribution. Replies are not offered: this
  record carries the conversation of shared posts only, so no comment of
  the asset's origin reaches the receiver to be replied to.
- **Every other kind** (collections, annotations and whiteboards among
  them) has no action and is stated as unsupported.

The answer to each action is its local result: the activity is recorded
for asynchronous delivery, which the grant the object was received under
does not guarantee. Withdrawing one's own contribution follows
Retracting one's own contribution below for both kinds. The receiving
profiles of both kinds are advertised by no published build (the private
review candidate advertises `conversation-1` only, see the Status
amendment), so these actions remain experimental until each profile passes
its own advertisement gate.

### Profile `conversation-1`

`conversation-1` is a new profile token, in effect only together with
`share-lifecycle-1`, which supplies the grants and their order. It does not
depend on `archival-1`. While it is in effect between two peers, it permits:

- **`aa:post`** on an `aa:Share` of a post (the bootstrap) and on an
  `Update` of that post (a revision). It is a snapshot the receiver shows:
  the post's id (equal to the envelope `object`), author actor, `published`,
  `updated`, title and description within bounds, tier and whether comments
  are enabled.
- **Conversation activities on a post of the sender's origin**, with the
  object shapes of the v1 lifecycle (v1.md:1434, :1521 and :1626):
  - a `Create` of a comment and a `Like` name the post in `object`. A
    comment carries the §7.5.5 members, and a reply's `inReplyTo` is the
    `id` of the Create that delivered the parent under the same grant.
  - an `Update` and a `Delete` of a comment name that comment's `Create`
    `id` in `object`, and an `Undo` names the `Like` `id`. They locate the
    post through the activity they name.
- **An `Update` and a `Delete` of the post**, naming the post. The `Delete`
  carries a tombstone.
- **`aa:audience`** on every delivery of these activities except the
  bootstrap `aa:Share`. It names the `aa:Share` id of the grant the delivery
  is sent under. It is part of the signed envelope, because the per-actor
  signature is added after the envelope is built for that recipient
  (delivery.go:1039). The bootstrap carries none: its audience is its own
  `id` and grant tuple.

The §16.3 rules apply. A sender decides from the stored intersection only
(§16.4) and never strips members to fit a peer. A receiver answers
`profile_not_negotiated` to these members from a peer without the profile.
Under the profile it validates them strictly. v1 §7.5.5 keeps its text, and
nothing changes for a peer without the profile. The spec slice reserves the
token in §16.5 and specifies it in §16.8, with conformance vectors in
app/internal/federation/testdata/conformance/conversation-1/, beside the
existing profile vectors. The wire draft there is a proposal. It is not
frozen, no published build advertises it (the private review candidate
does, see the Status amendment), and v1 §7.5.5 and §7.5.6 keep
their owner-directed behaviour.

### Audience binding

Every admitted conversation activity is bound to the exact grants it was
delivered under, never to its peer or post alone.

- **The bootstrap establishes the first binding.** An `aa:Share` carrying
  `aa:post` is authenticated and admitted like any `aa:Share`. Its grant and
  its snapshot arrive in that one delivery, so it needs no earlier evidence.
  The snapshot is bound to that grant and becomes visible only after the
  grant is applied under the `share-lifecycle-1` rules and is live.
- **The binding comes from the authenticated delivery.** The receiver
  stores the `aa:audience` each delivery claims with the delivery. At
  dispatch it resolves that claim to its own inbound grant row from the same
  peer, for the activity's post, by the grant's `aa:Share` id. It then
  records an association of the logical activity with that grant. A claim
  that resolves to a grant for another post, another peer or an ended grant
  is refused, and a grant not yet applied is waited for (see Order and late
  dependencies).
- **One activity, several audiences.** The logical activity is keyed by the
  sending peer and its `id`, and its content is stored once. A second named
  recipient's outbox row delivers the same `id` again under another grant.
  See Repeated deliveries of one activity.
- **A user reads an activity only through its own association.** The user
  needs an association to a grant that is live, unexpired, on an enabled
  and connected peer, and either peer-wide or bound to that user. Grants are
  never combined. A live grant of the same peer for the same post that the
  activity was not delivered under shows nothing. A superseding grant counts
  only when it names the associated grant through the signed `aa:supersedes`
  chain for the same peer, post and recipient.
- **Revisions are scoped to their audience.** A snapshot revision (an
  `Update` of the post) and a comment edit are stored with the association
  they were delivered under. A read through a grant shows the latest
  revision admitted for that exact grant, or for a same-tuple successor
  named by the signed `aa:supersedes` chain that kept the needed scope. A
  revision delivered under one grant never changes what another grant
  shows.
- **Notifications** are keyed by activity and local user, so a second
  association never notifies a user twice. A user is notified only while
  they can read the activity.

### Repeated deliveries of one activity

Both ingress paths answer a stored activity id from its stored row before
any parse or signature check: `PostInbox` at stage 7
(app/internal/federation/inbox/handler.go:368) and `PostInboxBatch`
(inbox/batch_handler.go:209). For v1 this stays exactly as it is.

For a stored id whose row is a `conversation-1` activity, both paths make
one exception. They do not answer from the stored row, and instead process
the delivery as a new one:

- **Full verification.** The delivery passes every receipt stage on its
  own: the instance signature, the actor's envelope signature, the members
  and the `aa:audience` prerequisite (see Order and late dependencies).
- **Matching logical content.** The first admission stores a digest of the
  delivery's logical content, taken after decryption. That is the RFC 8785
  canonical form of the envelope with exactly these removed: `aa:audience`,
  the envelope `signature` (it covers `aa:audience`, so it differs per
  delivery), and the encryption wrapper. The HTTP request signature is
  outside the envelope and is verified, not compared. Every other member
  must be identical, including the origin, actor, type, `object` (the
  target or the lifecycle reference), `inReplyTo`, `published`, content and
  `aa:post`. A later delivery with the same `id` is compared against it.
- **A match adds only an association.** If the digest matches, the delivery
  stores its claim. Its association is added at dispatch, idempotently on
  activity and grant. A repeat of the same claim changes nothing.
- **A mismatch changes nothing.** If the digest differs, the delivery is
  refused at receipt as `conversation_invalid`, and the refusal is
  audited. The
  stored activity, its associations, its visibility and its notifications
  stay as they were.

A user sees one contribution per logical activity, whatever the number of
associations, and gets at most one notification for it.

### Reading and acting on a received post

Each decision is made per request in SQL, with no positive cache and
`Cache-Control: no-store`. The rule is the received-asset rule (ADR 0104)
applied through the audience binding:

- **The post** is readable by a signed-in user with a live association
  between its `aa:post` snapshot and a grant of scope `view` or above. A
  `view` grant shows the post and allows a Like. It never allows a comment
  or a reply, and conversation content is not delivered under it.
- **Conversation content** (comments and likes from the origin) is
  delivered only under grants whose scope covers `comment`. Each
  contribution keeps that minimum scope at read time. The user's current
  grant, reached through the association or its signed supersession chain,
  must still cover `comment`. After a downgrade from `comment` to `view`,
  content already received is hidden from that user, and the snapshot
  stays readable.
- **Commenting, replying and editing one's own comment** need a live grant
  of scope `comment` or above for that user. **Liking** needs `view` or
  above.
- **Refusals look alike.** A missing record, another user's grant, an ended
  grant, a disabled peer and an insufficient scope all give the same `404`,
  so no answer reveals a private object.
- **Access ends with the grant.** When a grant ends, the post and every
  action on it disappear on the next request. A `team` snapshot is held and
  shown to nobody, as for received assets.

### Retracting one's own contribution

The author of a comment or like on a received post may retract it after
losing access. This is not access to the object.

- It is offered from the author's own list of contributions, never from the
  object, which stays hidden.
- It is a `Delete` of the comment or an `Undo` of the like, addressed only
  to the prior delivery (`priorRecipients`).
- It carries no new content and adds no reader.
- An edit is not a retraction and needs live access.

The same exception applies in the profile's direction. A receiver accepts a
`Delete` or `Undo` from the origin under a grant that has since ended only
when all of these hold:

- It is signed by the same authenticated actor as the activity it names.
- It names the exact prior activity the receiver accepted.
- Its `aa:audience` names the exact grant that activity was accepted under.

It then removes only that prior state, under that association, and shows
nothing new to anyone.

### Fan-out from the origin

The sender adds one resolver branch, before `commentRecipient`, for a
conversation activity on a post of this instance.

- **Binding from the database, never the payload.** The comment is bound to
  its post from the `comments` row: `target_kind = 'post'`, its
  `target_id`, not deleted, and authored by the activity's actor. It is
  joined through the activity's `object_local_id` inside the dispatcher's
  batch transaction. A mismatch skips with the resolver's per-peer skip
  audit.
- **Recipients are exact grants.** `explicitShares('post', post_id)`
  (resolver.go:854) gives the candidate grants. A comment or like goes to
  each grant whose scope covers `comment`, on a peer with the profile. Each
  outbox row carries that grant's `aa:Share` id for `aa:audience`. A
  snapshot goes to every grant of scope `view` or above. No recipient is
  added by default.
- **The target is decided again, at resolution and at send.** The post must
  exist, not be deleted, and be published (the fail-closed
  `postPublishedExpr`, app/internal/visibility/post_rule.go:212). Its
  visibility must allow the slice, and a comment or reply needs
  `comments_enabled` (app/schema.sql:5847, checked under the lock
  `CreatePostComment` already takes, social/handler.go:662). Its sensitivity
  must allow the row's tier. These hold in addition to the live grant, its
  scope and the negotiated profile. A grant never widens the post's
  visibility. The first slice sends only public, published posts. A
  non-public post that was shared explicitly needs its own affirmative
  policy and routing rules, added to this record before it is enabled.
- **Sensitivity comes from the post** (`objectSensitivity('post', ...)`,
  http/api.go:2140), never from the comment row. It is stamped on each row
  so the existing delivery worker encrypts or refuses per recipient.
  Restricted and embargoed posts are never sent in plaintext.
- **Queued rows are checked again at send.** When the delivery worker builds
  the envelope, it repeats the target decision above. It also confirms the
  grant is still live, its scope still covers the activity, and the peer
  still has the profile. A row that fails is refused for good and
  nothing is sent, as an asset announcement already is
  (app/internal/federation/assetsend/assetsend.go:63).
- **The grant is delivered first.** A conversation row is sent to a peer
  only after the `aa:Share` of its grant was delivered to that peer, as an
  asset announcement already waits (assetsend/assetsend.go:63). Until then
  the row waits within the outbox backoff.
- **Only locally authored activity is sent.** A comment the origin received
  from one peer is not relayed to another.
- **Replies are addressed per grant.** A reply goes under a grant only if
  its parent was delivered under that grant, and names the Create `id` that
  delivered it there. Otherwise it is skipped for that grant.
- **Retractions never widen readership.** A `Delete` of a comment and an
  `Undo` of a like go to the original's recipients (`priorRecipients`), each
  under the grant of its original row. An `Update` of a comment, and an
  `Update` of the post, carry new content. They go only to the intersection
  of the original recipients with grants that are live and still of
  sufficient scope at send.

### Order and late dependencies

A conversation activity can arrive before what it depends on: its grant
applied, its post snapshot, or a reply's parent. The rule that tells a late
dependency from an unknown or denied target is a receipt prerequisite for
every activity after the bootstrap: the `aa:Share` that `aa:audience` names
must already have been admitted. That means stored by this receiver from the
same peer, for the same post, after its own authentication.

The sender's side of this is a claim about delivery, not about timing. The
sender sends a dependent row only after the `aa:Share` row to that peer was
marked sent, and a row is marked sent only on a 2xx answer. A 2xx answer to
an `aa:Share` means the receiver stored it. So every dependent activity the
sender sends finds its `aa:Share` admitted.

- **Terminal validation at receipt.** These are refused with their 4xx
  reasons, which the sender treats as terminal:
  - malformed members, or a peer without the profile.
  - an `object` that is not on the sender's origin.
  - an `aa:audience` naming no admitted `aa:Share` of that peer for that
    post, which is an unknown target (`audience_refused`).
  - a named grant that is already applied and ended, expired, superseded or
    stored ended, or whose scope does not cover the activity, which is a
    denied target (`audience_refused`). The retraction exception above is
    the only case that passes.
- **The two ingress paths.** `PostInbox` answers that refusal as the HTTP
  status of the request. `PostInboxBatch` answers it in that envelope's
  entry of the batch result, and the other envelopes are unaffected.
  Everything that passes is stored and answered 202 (or `accepted` in a
  batch).
- **Asynchronous state after a stored receipt.** Dispatch then records the
  activity as applied, pending or refused. None of these reach the sender,
  as today.
  - **Pending** is allowed only after the prerequisite holds, in exactly
    three states. The admitted `aa:Share` is not yet applied
    (`awaiting_grant`). The grant is applied but has no snapshot yet, as for
    a grant made before the profile was negotiated, whose snapshot follows
    in a post `Update` (`awaiting_post`). Or a reply's parent under the same
    grant has not arrived (`awaiting_parent`). Nothing is shown while it
    waits.
  - A receiver bounds its pending work per peer. When the bound is reached,
    it answers new dependent deliveries 429, which the sender retries.
  - The arrival of the dependency wakes exactly the activities waiting for
    it. They check the grant and the target again before they apply.
  - The wait is bounded at 24 hours from receipt, like the asset receiver's
    `awaiting_grant`. After that the activity is refused, and the refusal is
    audited.
  - A grant that is applied ended, or that ends, expires or is superseded
    while an activity waits, refuses it at once.
- **The sender's behaviour does not change.** It retries only 429, 5xx and
  timeouts, up to five attempts, and treats any other 4xx as terminal.

v1 activities keep their current handling, including the refusal of a
reply that arrives before its parent. A test of a real v1 path pins this.

### Lifecycle

- **Idempotent.** A logical activity is keyed by the sending peer and its
  `id`. A duplicate adds no row, no association it already has, and no
  notification.
- **Monotonic.** A snapshot or a comment edit replaces the current one only
  when it is newer by signed `published`, then by activity `id`, the order
  `asset-metadata-1` uses. A tombstone of a comment or a post is final for
  that identity, and later activities with the same identity are refused.
  An `Undo` is final for its `Like` id.
- **Deletion marks only what was accepted.** A `Delete` marks the comments
  the receiver accepted, under the associations they already have. It never
  reveals or creates anything.

### Retention

Conversation records are a new kind of received data, and no retention
policy covers them yet. This record proposes, for the owner to decide:

- **Hiding at once.** Content becomes unreadable as soon as its grant ends
  or it is tombstoned.
- **A later purge.** A daily sweep removes the text and the snapshot once
  no live association remains.
- **Keeping only approved markers.** Only the markers the approved policy
  allows, such as the peer, the activity `id` and its tombstone state, stay
  so that a replay is still refused.

A slice that adds a conversation event ledger may follow the asset
ledger's retention pattern (`AA_FEDERATION_EVENT_RETENTION_DAYS`,
app/internal/config/config.go:206). That ledger does not record
conversations today.

### Implementation order

Slices may stay under #1608, and follow the repository's normal branch and
gate policy.

| Slice | Scope (paths) | Done when |
|---|---|---|
| 1. Spec and vectors | `docs/spec/federation/v1.md` (the §16.5 reservation, §16.8, status S5), app/internal/federation/testdata/conformance/conversation-1/, the pure member validator in `app/internal/federation/` | the vectors pass and the token is reserved |
| 2. First vertical path | a new migration, `app/internal/federation/inbox/`, `app/internal/federation/outbox/`, `app/internal/activities/emit/`, a received-post read package and its API | under a peer-wide grant of a public, published post at comment scope, the bootstrap `aa:Share` with its snapshot, a comment and a reply are delivered and read through the API, with the audience binding, the receipt prerequisite and late dependencies, between two instances, with the profile added in-process for the tests only |
| 3. Likes, edits and retractions | the same packages | `Like` and `Undo`, comment `Update` and `Delete`, and the author's retraction surface |
| 4. Named and view audiences | the resolver, delivery and receiver for grants bound to one user, view-only grants | named grants, view grants and several users of one peer |
| 5. Owner-directed actions | `app/internal/social/`, `app/internal/federation/receivedassets/`, the received-post package, `app/api/openapi.yaml`, `web/` | users act on received posts and received assets through the page and API, and unsupported kinds are stated |

The draft in §16.8 already covers the whole lifecycle and the named and
view audiences. It is completed and reviewed before the contract is frozen
or advertised, whatever the order the slices are built in. Through every
slice, v1 owner-directed social activity and the refusal of unsupported base
activity stay as they are. #1608 is accepted only after the gate below
passes over all five slices, with real user paths in both directions.

### The gate

The gate uses two-instance tests beside the existing ones:
`TestTwoStack_CommentInterop`
(app/internal/federation/twostack/comment_interop_gate_test.go:178),
`TestTwoStack_UpdateComment` (update_comment_gate_test.go:89),
`TestTwoStack_DeleteComment` (delete_comment_gate_test.go:174), the Like and
Undo gates (like_wire_gate_test.go:303 and undo_like_gate_test.go:202), and
the inbound authorization gate (inbound_authz_gate_test.go:305). Each starts
from the real user action and runs through outbox delivery and inbox
application on production wiring. It checks these invariants:

- **Scope.**
  - A `view` grant shows the snapshot and allows a Like, and never a
    comment, a reply or conversation content.
  - A downgrade from `comment` to `view` stops new conversation content at
    send, including rows already queued, and hides content already received
    from that user.
- **Target.**
  - A post that is unpublished, deleted, made non-public or closed to
    comments after a row was queued is refused at send, and nothing reaches
    the peer.
  - A grant on a non-public post sends no conversation in the first slice.
- **Revocation.**
  - A revoke, an expiry or a peer disable hides the post, its conversation
    and every action on the next request.
  - Retraction stays available from the author's own list and reaches only
    the prior delivery.
- **Audience.**
  - An activity delivered under a named grant is not readable by another
    user of the same peer, even one holding a peer-wide grant for the post
    that the activity was not delivered under.
  - One activity delivered to two named users is stored once, bound to both
    grants, and notifies each user once.
  - A snapshot revision or comment edit delivered under one grant does not
    change what another grant shows.
  - A second delivery of a stored `id` whose logical content differs is
    refused at both ingress paths, and nothing stored changes.
- **Order.**
  - The bootstrap `aa:Share` is admitted with no earlier evidence, and its
    snapshot appears only once the grant is applied and live.
  - A comment before its grant is applied, before its snapshot, and a reply
    before its parent wait and then apply.
  - A `Delete` from the origin under an ended grant removes only the named
    prior activity when its actor, activity and grant match, and is refused
    otherwise.
  - A dependency that never arrives is refused after the bound.
  - An `aa:audience` naming no admitted `aa:Share`, and an ended or
    insufficient grant, are refused at receipt, in a singleton request and
    in a batch entry. No sender-side retry is assumed.
- **Compatibility.**
  - A peer without the profile receives none of these members.
  - A v1 reply before its parent is still refused.
  - Owner-directed actions work against the reference implementation for
    posts and assets.
- **Other cases.** Duplicate delivery, the wrong peer, a private post with
  no share, a restricted or embargoed post toward a peer without
  encryption, an anonymous caller, and counts, notifications and UI state
  on both instances.

## Consequences

### Positive

- People can act on what was shared with them, and a shared post's
  conversation reaches exactly the grants it was sent under.
- Authorization reuses the live grant on the receiver and the share row on
  the origin, and adds the delivery's own audience binding.
- Peers without the profile see no change.

### Negative

- New tables, inbox handlers and a read rule for received posts, parallel
  to received assets.
- A per-delivery member and an extended duplicate answer for the profile's
  activities.
- Each peer sees the origin's conversation and its own users' part of it,
  not other peers' comments.

## Alternatives considered

- **Sending under v1 without a profile.** Every current receiver refuses an
  `object` that is not on its own origin (§7.5.5).
- **Binding by peer and post.** Any live grant would then expose what was
  delivered under another user's named grant.
- **Answering a missing dependency with a 4xx.** The sender treats it as
  terminal, so the activity would be lost, not retried.
- **Receiving posts as rows of `posts`.** It would widen local readers and
  mix a peer's identity into local records, as ADR 0104 describes for
  assets.
- **Relaying third-party comments through the origin.** The author is
  unknown to the other peers, and their readers are not the author's
  audience.

## Not decided here

- The retention policy for received conversation content (see Retention
  above).
- Sending a post's earlier comments when it is shared. This record sends
  activity from the grant on.
- Conversations on shared assets, collections, annotations and
  whiteboards. The owner-directed actions on a received asset (above) are
  not a conversation of the asset.

## References

- #1608, #1604, #1572, #1570, #1571, #1574.
- docs/spec/federation/v1.md: §7.5.5 (:1477), §16.1 (:2730), §16.5
  (:2793), §16.6 (:2802), §16.8 (:2967), implementation status D3 (:41).
- ADR 0043 (federation protocol), ADR 0044 (activities ledger), ADR 0049
  (encrypted federation), ADR 0064 (sensitivity gates content), ADR 0104
  (received assets use their own read rule), ADR 0106 (observed unsupported
  share delivery).
