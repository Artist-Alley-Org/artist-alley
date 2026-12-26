# Sharing policies: operator guide

This guide is for administrators of Artist Alley instances that pair
with other instances. It explains how content reaches a paired peer,
how to let a sharing policy share with a peer, what a policy never
shares, and how exclusions, the preview, suspension and held peers work.

Sharing policies are new in v0.12.1. The design and its reasons are in
[ADR 0111](../adr/0111-sharing-policies-make-ordinary-shares.md). A
policy changes nothing on the wire: it makes ordinary per-object shares,
so a peer receives them as it receives any share, and a v0.12.0 peer
needs no upgrade to receive them (see
[Upgrading federation peers](federation-upgrade.md)). API paths below are
relative to the instance's `/api/v1` base.

## How content reaches a peer

Pairing alone shares nothing. Every pairing starts at the `connected`
tier, and nothing flows until an administrator shares something. There
are five levels, widest first:

| Level | What it shares | Made by |
|---|---|---|
| Whole library | Every eligible asset and every eligible post of this instance, including those made later | a sharing policy |
| Team | The eligible assets and posts of one team | a sharing policy |
| Rule | The eligible assets that match every one of the rule's includes, by custom field value or workflow state. A rule covers assets only. | a sharing policy |
| Collection | One collection, and through it the member assets its grantor owns (or all of them when the grantor holds `system.admin`) | a manual share, Admin, Federation, Shares |
| Object | One asset, post or other object | a manual share, Admin, Federation, Shares |

A policy makes one ordinary share per object it covers, each with its
own `aa:Share`, and ends it with an `aa:Unshare` when the object leaves
it. It keeps the shares current as the library changes: a new asset or
post that is eligible is shared without anyone granting it, and one that
stops being eligible is withdrawn. A policy makes no collection share,
and no workspace, brand kit or user share. Manual shares work as they
did before.

## Two opt-ins

A policy shares with a peer only after two separate decisions. A fresh
install, a newly paired peer and an upgraded instance share nothing,
because no policy exists until an administrator creates one.

1. **Set the peer to `auto-sync`.** Admin, Federation, Peers: the peer's
   trust tier, **Auto-sync (allows sharing policies)**
   (`PATCH /admin/federation/peers/{id}` with `trust_tier`). This needs
   `system.admin`. The tier is local to this instance; the peer is not
   told.
2. **Create a sharing policy for it.** Admin, Federation, Shares, the
   **Sharing policies** section, **New sharing policy**
   (`POST /admin/federation/policies`). This needs
   `federation.policies.admin`, held globally.

A policy can be created or edited only for a peer that is enabled,
connected, not blocked, at `auto-sync`, and has negotiated
`share-lifecycle-1`. Otherwise the request is refused with the reason.

### Who can do what

`federation.policies.admin` is in the capability catalogue with no role
grant. `system.admin` counts for it, so out of the box only the Admin
role, which holds `system.admin`, has it. Giving it to another role is
your decision. A team-scoped grant of it authorises nothing in v0.12.1.

| Action | Needs |
|---|---|
| Set a peer to `auto-sync`, or clear it | `system.admin` |
| Create, edit or revoke a policy; preview a draft; add or remove an exclusion | `federation.policies.admin` |
| Revoke a share a policy made (which makes an exclusion) | `federation.policies.admin` |
| Read policies, their exclusions and the shares they made | `federation.read` or `federation.policies.admin` |
| List peers and shares | `federation.read` |
| Grant or revoke a manual share | unchanged: the owner or `system.admin` grants, the grantor or `system.admin` revokes |

A role meant to manage policies needs `federation.read` as well, to see
the peers and the share list.

## What a policy carries

- **Level:** whole library, team (with one team) or rule (with its
  includes).
- **Scope:** `view`, `comment`, `annotate` or `remix`, `view` by
  default.
- **Expiry:** optional. An expired policy covers nothing and cannot be
  edited.
- **Original files and access copies:** each off unless you turn it on.
  They apply to the asset shares the policy makes; a post share carries
  neither.
- **Exclude criteria:** at any level, by custom field value or workflow
  state.

The policy's creator is the grantor of every share it makes, for the
policy's whole life, even when another administrator edits it. Every
share goes to the peer as a whole, never to one person on it. Nothing
about the policy itself is sent: the peer sees ordinary shares from the
creator's account.

The peer, the level and the team cannot be edited. To change them,
revoke the policy and create a new one.

## What a policy never shares

These rules have no override.

- **Restricted and embargoed assets.** An asset whose tier is raised to
  `restricted` or `embargo` after it was shared is withdrawn. That is not
  an exclusion: lower the tier again and it is shared again.
- **Objects from another instance.** A policy shares only this
  instance's own assets and posts, never one it received from a peer.
- **Deleted objects.** Restoring one makes it eligible again.
- **Assets in a terminal workflow state**, and assets in a state of a
  domain that is not an asset domain. An asset with no workflow state,
  as every upload starts, is eligible. A non-terminal state of any asset
  domain is eligible, whatever the asset's type.
- **Posts that are not public.** Only a `public` post is shared.
  `explicit-share`, `followers`, `org-only` and `private` posts are the
  author's choice to keep a post from a peer, and a policy never
  overrides it.
- **Posts that are not published.** A post in the `wip` state is not
  shared; unpublishing a shared post withdraws it.
- **Posts whose tier is restricted or embargoed.** A post's tier is the
  strictest of its attached assets, its cover and its cover thumbnail.
  Attaching a restricted asset to a shared post withdraws the post.
- **Collections, workspaces, brand kits and users.**

A post share shares only the post. Its attached assets reach the peer
only if the policy covers them as assets: at the library level when each
is eligible, at the team level when each belongs to the team.

The library and team levels share every non-terminal workflow state,
drafts included. To keep drafts back, add an exclude criterion on the
draft state.

## Exclusions

An exclusion wins over every include and every level: the policy never
covers an excluded object while the exclusion exists.

- **Object exclusions** name one asset or post. You add one in two ways:
  directly, on the policy's exclusions, or by revoking a share the policy
  made. A revoke adds an exclusion to **every** policy the share was kept
  for, so another policy of the same creator cannot grant the object
  again at once. The revoke confirmation says how many policies it
  affects.
- **Exclude criteria** exclude every asset that matches any one of them,
  by custom field value or workflow state.
- **Removing an exclusion** (Remove exclusion, or
  `DELETE /admin/federation/policies/{id}/exclusions/{object_kind}/{object_id}`)
  is an explicit decision that lets the policy share the object again.

These are not exclusions, and the object can be shared again when the
condition clears: revoking a whole policy, a suspension, an expiry, a
tier rise, and revoking a manual share. Revoking a manual share of an
object a policy covers does not stop the policy.

An exclusion never affects a collection share: an excluded asset can
still reach the peer through a collection share that holds it. Revoking
a share stops new access; it cannot recall files the peer already
received.

## The preview

Before you save a policy, **Preview what it would share**
(`POST /admin/federation/policies/preview`, the same body as a create).
It answers, for assets and for posts, how many objects the policy would
cover today and the first of them, and how many of those already have a
live manual share from you to the peer, for which the policy makes no
share while that manual share lasts. It also says whether the policy
would be active, and whether the peer can receive now.

The preview runs in a read-only transaction under the same rule the
background processor applies, and writes nothing. It does not merge
with the peer's other policies. In the admin page, Save is offered only
after a preview of the current draft, and not when the preview says the
policy would be suspended or the peer is held.

## Overlapping policies and manual shares

The peer holds at most one live share per creator, object and peer.

- **Two policies of the same creator** that cover one object make one
  share whose attributes are the union of theirs: the highest scope, the
  latest expiry (none if either has none), and original files or access
  copies if either allows them. When one of them is revoked, edited or
  expires, the share is kept or re-issued with the rest's attributes; it
  ends only when no policy covers the object.
- **Policies of different creators** make one share each. The peer
  holds both, and either authorises.
- **A manual share from the policy's creator** of the same object to
  the peer as a whole holds the slot: the policy makes nothing for that
  object while it lasts. When it is revoked or expires, the policy shares
  the object.
- **A manual share from someone else** (for example the asset's owner)
  is a separate share. The policy never revokes, edits or replaces a
  manual share.

## Editing, re-issues and pacing

A share is never changed in place. An edit that changes what a share
carries re-issues it: a new `aa:Share` names the old one in
`aa:supersedes`, and the peer replaces the old grant with the new one in
one step, so it holds the object throughout. An edit of a policy's
includes or excludes changes what it covers: objects that leave it are
withdrawn, objects that join it are shared.

All of this happens in the background. New grants and re-issues are
paced a page at a time, and a page starts only while the peer's queued
deliveries are below one page, so a whole-library policy does not flood
the peer. Withdrawals are not paced: revoking or suspending a policy, or
raising an asset's tier, ends access as fast as the transactions allow.

## Suspended policies and held peers

A live policy is **active** only while all of these hold. Otherwise it
is **suspended**, and its card on the Shares page says why:

| Condition | Suspended when |
|---|---|
| the peer is at `auto-sync` | the tier is cleared to `connected` or `directory-listed` |
| the creator is active and holds `federation.policies.admin` | the creator loses it, or is disabled, pending or archived |
| a team policy's team exists | the team is deleted |
| every field and state its criteria name exists | one is deleted, so a deletion never widens what is shared |

A suspended policy is kept and listed, shares nothing, and withdraws
every share it alone made. Those withdrawals are not exclusions. When
the condition clears, the policy is active again and shares everything
it covers, its exclusions still applying. A policy whose creator left
stays suspended: to continue, create a new one; the peer then sees the
old shares withdrawn and the new ones granted from the new creator.

A **held** peer is a state of the peer, not of a policy. A peer is held
while it is paused (disabled), blocked, not connected, or has not
negotiated `share-lifecycle-1`. While it is held, nothing is sent to it
or withdrawn from it, because a withdrawal sent then would never reach
it; the work waits and runs once the peer can receive again. Meanwhile
this instance refuses the peer every access to what it was shared, as
it does for any paused or blocked peer. The policy cards say **Peer
held** and why.

Removing a peer (Defederate) deletes its policies and their shares with
it. Pairing again creates a new peer record at the `connected` tier,
with no policy and nothing shared.

## Seeing what a policy did

- The Shares list marks a policy-made share **Via policy**, with a link
  to each policy it is kept for.
- Each policy lists the shares it made or kept, live and ended, with why
  each ended and the delivery of its `aa:Share` or `aa:Unshare`
  (`GET /admin/federation/policies/{id}/shares`), and its exclusions
  (`GET /admin/federation/policies/{id}/exclusions`).
- The audit log records `federation.policy.created`, `.updated`,
  `.revoked`, `.exclusion_added`, `.exclusion_removed`, `.suspended` and
  `.resumed`, and each share's `federation.share.granted` and
  `federation.share.revoked`.
