---
id: "0111"
title: Sharing policies make ordinary per-object shares for an auto-sync peer
status: accepted
date: 2026-12-24
area: architecture
phases:
  - "1.22"
supersedes: []
related:
  - "0020"
  - "0043"
  - "0063"
  - "0091"
  - "0103"
  - "0108"
  - "0109"
  - "0110"
tags:
  - federation
  - sharing
  - policies
  - auto-sync
  - permissions
excerpt: >-
  A studio can share its whole library, a team, or the assets a rule
  matches with a paired peer in one decision, behind two opt-ins: an
  administrator sets the peer to the auto-sync tier, and each policy is
  created on its own. A policy is evaluated on the sending instance only
  and makes and withdraws ordinary per-object shares, so nothing changes
  on the wire. Exclusions always win, a revoked policy-made share becomes
  an exclusion, and restricted and embargoed assets are never shared by a
  policy. Amends ADR 0043's deferred phase 1.22.J.
---

# ADR 0111: Sharing policies make ordinary per-object shares for an auto-sync peer

## Status (2026-12-24)

**Accepted** by the project owner on 2026-12-24, as written, after review
of #1801. This is the specification for v0.12.1 sprints 3 to 5: #1791 (the policy engine
for the library and team levels), #1792 (rules and the preview) and #1793
(the web UI and the per-peer opt-in). Sprint 6 (#1794) updates the
protocol docs and closes the old tracker #76.

**What exists today and what does not.** Every statement below that
describes current code carries a `file:line` on `dev` and was checked
against the code. Everything else (the policy store, the ledger, the
processor, the new capability, the new audit events, every rule in the
*Decision* section that is not cited) is the design #1791 to #1793
implement. None of it exists yet.

**What it amends.** ADR 0043, in two places:

- The *Trust model* section's description of the `auto-sync` tier
  (`docs/adr/0043-federation-walled-garden-protocol.md:780-786`) says
  "rather than blanket auto-share". That clause is superseded: a policy
  may cover a peer's whole library, behind the same two opt-ins as any
  other policy.
- Phase 1.22.J, "Auto-sync policies (deferred)"
  (`docs/adr/0043-federation-walled-garden-protocol.md:1127-1131`), is
  replaced by this ADR. The manual `aa:Share` flow stays the default and
  is unchanged.

ADR 0043 records this as its amendment of 2026-12-24 (#1790).

### Decisions recorded here

From the owner, 2026-12-24 (#1790, and the plan on #1787). Not reopened
here.

1. **Two opt-ins, never on by default.** A policy works only with a peer
   an administrator has explicitly set to the `auto-sync` tier. Each
   policy is a separate decision. A fresh install and a newly paired peer
   share nothing.
2. **Levels**, widest to narrowest: the whole library; a team; a rule,
   which includes or excludes by custom field value and by workflow
   state. Object shares (asset, collection, post) are unchanged. Excludes
   apply at every level.
3. **The amendment:** a whole-library policy is allowed, behind the same
   two opt-ins. This supersedes ADR 0043's "rather than blanket
   auto-share".
4. **The whole library covers assets and posts.** Original files are off
   unless the policy turns them on (`allow_original`).
5. **Exclusions always win.** Revoking one share that a policy made turns
   into an exclusion on that policy, so the policy never grants that
   object again.
6. **Restricted and embargoed assets are never shared by a policy** in
   v0.12.1, with no override.
7. **Permission:** a new `federation.policies.admin`, granted to the
   Admin role only.
8. **Materialisation:** a policy is evaluated on the sending instance
   only. It creates and revokes ordinary per-object shares, each with its
   own `aa:Share` / `aa:Unshare` and tagged with the policy that made it.
9. **Wire compatibility:** receivers see normal shares. There is no
   protocol change, and a v0.12.0 peer receives policy-made shares
   unchanged.
10. **Reacting to changes:** a work ledger fed by database triggers in the
    transaction of each change, on the pattern of #1776's fields ledger
    (migration 00145).
11. **Paced backfill:** a whole-library policy on a large library sends
    its grants a page at a time, so a peer is not flooded.
12. **Attributes attach to the policy:** scope, expiry and
    `allow_original` apply to every share the policy makes. Revoking the
    policy revokes them all.

From the operator, 2026-12-24, filling two gaps in the issue text. The
owner accepted both with this ADR.

13. **Scope:** a policy carries any scope an object share can, `view`,
    `comment`, `annotate` or `remix`, default `view`. #1790 lists three
    because ADR 0043's original text predates its #1524 amendment, which
    made `remix` the fourth scope
    (`docs/adr/0043-federation-walled-garden-protocol.md:78-132`); the
    share scope CHECK already holds all four (`app/schema.sql:6893`).
14. **Byte grants:** a policy carries both `allow_original` and
    `allow_access_copies`, each off unless set. ADR 0103 makes access
    copies a separate grant of the same kind as originals, and the share
    row already holds both (`app/schema.sql:6888-6891`).

## Context

Today a share always names one object. `GrantFederationShare`
(`app/internal/federation/shares/admin.go:216-408`) is the only way to
make one. It:

- lets `system.admin`, or the object's owner, grant
  (`app/internal/federation/shares/admin.go:231-244`);
- requires the peer enabled and connected
  (`app/internal/federation/shares/admin.go:253-257`);
- checks an asset's sensitivity tier only when a byte grant is requested
  (`app/internal/federation/shares/admin.go:305-329`). A plain `view`
  share of a restricted asset is accepted, and is gated only at
  delivery, where restricted and embargoed material goes only sealed or
  not at all (`app/internal/federation/outbox/resolver.go:430-441`;
  ADR 0043's #1525 status correction,
  `docs/adr/0043-federation-walled-garden-protocol.md:52-67`);
- records the `aa:Share` activity, the share row and the
  `federation.share.granted` audit row in one transaction
  (`app/internal/federation/shares/admin.go:414-551`).

Facts the design has to fit:

- **One live share per grant tuple.**
  `federation_shares_active_uniq_idx` admits one unrevoked row per
  (grantor, object kind, object, peer, recipient)
  (`app/schema.sql:10254`). The receiver keeps the same tuple, with the
  grantor's actor in place of the user ref, and fails closed when an
  `aa:Share` arrives for a tuple that already holds a live grant it does
  not name (`app/internal/federation/inboundgrants/store.go:382-399`). Two
  live grants from one grantor for one object and one recipient are
  therefore impossible on both ends.
- **Shares are immutable apart from ending.** The only UPDATEs of
  `federation_shares` are `RevokeShare` and `RevokeExpiredShare`
  (`app/internal/federation/shares/queries.sql:75-108`). A new grant of a
  tuple names the previous one (`aa:supersedes`,
  `app/internal/federation/shares/admin.go:444-465`), and the receiver
  ends a live grant that a new one supersedes
  (`app/internal/federation/inboundgrants/store.go:338-342`).
- **The grantor is the actor.** The `aa:Share` and `aa:Unshare` are
  emitted as the grantor (`app/internal/federation/shares/admin.go:331-336`,
  `app/internal/federation/shares/regrant.go:75-79`).
  `grantor_user_ref` is NOT NULL (`app/schema.sql:6874`) and has no
  foreign key (the table's three foreign keys are at
  `app/schema.sql:12590-12607`).
- **Byte fetches check the grantor's authority now.** An original or
  access-copy fetch needs a share whose grantor owns the asset or holds
  `system.admin` at fetch time
  (`app/internal/federation/shares/original.go:270-310`,
  `app/internal/federation/shares/owner.go:125-144`), as an active user
  (`app/internal/auth/queries.sql:393-415`). An asset with no owner is
  refused (`app/internal/federation/shares/original.go:236-239`,
  `app/internal/federation/shares/access.go:243-245`). A `view` access
  decision on a direct share does not check the grantor
  (`app/internal/federation/shares/gate.go:236-270, 401-456`).
- **The `auto-sync` tier exists, is settable, and does nothing.**
  `TrustAutoSync` (`app/internal/federation/vocab.go:256-260`) is in the
  `federation_peers.trust_tier` CHECK (`app/schema.sql:5097`), in the
  peer create and update API enums
  (`app/api/openapi.yaml:27590, 28006, 28035`), and in both forms of the
  Peers page (`web/src/routes/admin/federation/peers/+page.svelte:834, 944`).
  No Go code outside `vocab.go` reads it. The handshake creates a peer
  row at the `connected` tier (`app/internal/federation/peer/handshake.go:351, 528`).
  Changing a peer needs `system.admin`
  (`app/internal/federation/peer/admin.go:195`).
- **Shares already feed two ledgers.** Every asset share insert or
  update of a grant attribute queues a metadata row, ungated
  (`app/internal/db/migrations/00100_federation_metadata_producers.sql:181-220`),
  and a fields row for its peer when some peer can carry asset fields
  (`app/internal/db/migrations/00145_federation_field_work.sql:119-128, 256-290`).

## Decision

### 1. What a policy is

A **policy** belongs to one peer and has:

- a **level**: `library`, `team` (with one team) or `rule` (with its
  includes, section 8);
- its **attributes**: scope (default `view`), an optional expiry,
  `allow_original` and `allow_access_copies` (both default off);
- its **exclusions**: objects (asset or post) it never covers, and, for
  any level, exclude criteria on custom field values and workflow states
  (section 8);
- its **grantor**: the user who created it (section 2);
- `created_by`, `updated_by`, `revoked_by` and their times.

A policy **covers** an object when the policy is active (section 12), the
object is eligible at the policy's level (sections 6 to 8), and no
exclusion of the policy matches it. Every rule in this ADR is a rule
about that one predicate or about what the processor does with it.

**Storage, for #1791.** Besides the policy, its exclusions and its rule
criteria:

- a **link set**, one row per (share, policy), recording which policies a
  policy-made share was made for. #1791's body names a single
  `policy_id` on `federation_shares`; that is not enough, because one
  share can be made for two or more policies (section 4). The link set
  can change while the share row stays the same (section 4).
- a **policy-made marker** on `federation_shares`, set at insert and
  never changed, so a manual share and a policy-made share are told apart
  without a join.

Neither the policy nor the link is sent anywhere. A policy-made share's
`notes` is empty.

### 2. The grantor is the policy's creator, for the policy's whole life

Every share a policy makes has `grantor_user_ref` = the policy's
creator. It does not change when another administrator edits the policy
(the audit names the editor). The reasons, from the facts in *Context*:
the grantor is the actor the partner sees and the tuple both ends key
on, and a re-issued share (section 10) can supersede its predecessor
only within one tuple, so the grantor of a policy's shares has to be
stable. The asset owner is not used, because the owner did not make the
decision and owners are the most common manual sharers, so their tuples
would collide most often (section 5).

Cases:

| The creator | Effect on the policy | Effect on its shares |
|---|---|---|
| active (`approved = 1`) and holds `federation.policies.admin` globally, directly or through `system.admin` | active | made and kept as the policy says |
| loses `federation.policies.admin` (and does not hold `system.admin`) | suspended (section 12) | withdrawn, none made |
| disabled (`approved = 2`, `app/internal/users/userstate.go:66-81`) or pending (`approved = 0`) | suspended | withdrawn, none made |
| archived (`approved = 3`) | suspended | withdrawn, none made |
| hard-deleted (the soft-delete GC removes users archived past retention, `app/internal/softdelete/service.go:496, 529`) | suspended long before, at archiving | already withdrawn |
| regains the authority | active again | re-granted by a full pass, exclusions still applying |

Authority is checked by the processor on every page it processes and by
a sweep at the share sweeper's cadence (hourly,
`app/internal/federation/shares/sweeper.go:76-79`); there are no triggers
on the user and role tables. Byte fetches do not wait for the sweep:
section 16 extends the fetch-time grantor check so a policy-made share's
bytes stop the moment its grantor loses the authority.

An administrator who wants a lapsed creator's policy to continue creates
a new policy. The old one stays suspended until it is revoked. The
partner sees the old shares withdrawn and the new ones granted from the
new grantor.

### 3. The recipient is the peer as a whole

Every policy-made share has `target_user_url` NULL: the peer as a whole.
A policy never names a person. Precedents: the original-file grant
announces the asset's version only for a share to the peer as a whole
(`app/internal/federation/shares/admin.go:503-517`), and ADR 0109 makes
archival asset announcements peer-wide. A policy that names a person
would need recipient-specific announcements that ADR 0109 defers.

### 4. Overlapping policies: one share per grantor, object and peer

Because of the one-live-share tuple, all active policies of one peer
**with the same grantor** that cover one object share **one** row. Its
attributes are the **merge** of those policies, so every policy grants at
least what it says and the partner gets the union, as overlapping grants
already work on the receiver: it authorises on any live grant that
matches (`app/internal/federation/inboundgrants/store.go:600-616`).

| Attribute | Merge over the covering policies |
|---|---|
| scope | the highest on `view < comment < annotate < remix` |
| expiry | NULL when any covering policy has none; otherwise the latest |
| `allow_original` | true when any covering policy sets it; assets only |
| `allow_access_copies` | true when any covering policy sets it; assets only |
| recipient | always the peer as a whole (section 3) |

Number of covering policies, per (grantor, object, peer):

| Covering policies | Rows | Attributes | Link set |
|---|---|---|---|
| none | none; a live policy-made row is withdrawn (`aa:Unshare`) | none | unchanged history |
| one | one | that policy's | that policy |
| two or more | one | the merge | every covering policy |

Policies of **different grantors** that cover one object are different
tuples: one row each, each merged over its own grantor's policies. The
partner holds two grants from two actors, and either authorises
(`app/internal/federation/inboundgrants/store.go:600-616`).

When the covering set changes, because one policy is revoked, edited,
expires, is suspended, or stops covering the object:

| New covering set | Merge compared with the live row | What the processor does | What the partner sees |
|---|---|---|---|
| empty | not applicable | withdraws the row: `aa:Unshare`, no exclusion | the grant ends |
| non-empty | equal | updates the link set only; no activity | nothing |
| non-empty | different | re-issues the share (section 10) | the grant is replaced by its successor, with no gap |

The live row's expiry is the merge's, so a share never outlives every
policy it was made for. A covering policy that expires before the others
is handled at its expiry time by the ledger's due work (sections 11 and
14), not by the share's own `expires_at`.

### 5. Policies and manual shares of the same object

Object shares are unchanged. A policy never revokes, edits or
supersedes a manual share, and an exclusion never touches one.

| Situation | Rows | What the partner holds |
|---|---|---|
| a manual share by the policy's grantor exists for the same object and peer, peer-wide | the manual row only; the policy covers the object but makes nothing while the manual share holds the slot | the manual grant only |
| the policy's grantor then makes a manual grant while a policy-made row holds the slot | `GrantFederationShare` answers 409 with the policy-made row, as it does for any live row of the tuple (`app/internal/federation/shares/admin.go:371-374`); #1793 shows the row as "via policy". To replace it, the administrator revokes it (an exclusion, section 9) and then grants manually | the policy-made grant until then |
| a manual share by another user (for example the owner) of the same object and peer | two rows, two tuples | two grants, either authorises |
| a manual share to a named person on the peer | two rows (the recipient differs) | both |
| the manual share of the policy's grantor is revoked or expires | the slot is free; the share's change queues work (section 14), and the processor grants the policy-made share, whose `aa:Share` supersedes the manual one as today's grant path already does (`app/internal/federation/shares/admin.go:553-570`) | the manual grant ends, then the policy-made grant starts |
| a manual share of another user is revoked | the policy-made row is untouched | the policy-made grant |

A revoke of a manual share is never an exclusion, even when a policy
covers the object, because it is not a policy-made share. Revoking a
manual share of a covered object therefore does not stop the policy.
The revoke control says so (#1793) and offers the exclusion instead.

### 6. Asset eligibility

An asset is eligible only when every row of this table allows it. The
levels differ only in the team row; the rule level adds its includes and
excludes (section 8).

| Asset fact | Value | Library | Team T | Rule |
|---|---|---|---|---|
| origin (`origin_server_id`, `app/schema.sql:3826`; NULL means this instance is the origin, as the fetch gate reads it, `app/internal/federation/shares/queries.sql:263`, `app/internal/federation/shares/original.go:220-222`) | NULL | eligible | eligible | eligible |
| | not NULL (a copy from a peer) | never | never | never |
| deletion (`deleted_at`, `app/schema.sql:3829`) | NULL | eligible | eligible | eligible |
| | set | never; a live share is withdrawn | never | never |
| | restored to NULL (`app/internal/softdelete/service.go:128`) | eligible again, granted again | same | same |
| sensitivity (`app/schema.sql:3839, 3853`) | `public`, `team` | eligible | eligible | eligible |
| | `restricted`, `embargo` | never, no override | never | never |
| | raised after the grant (for example `team` to `restricted`) | the share is withdrawn; no exclusion is made | same | same |
| | lowered again (`restricted` to `team`) | granted again | same | same |
| workflow state (`state_id`, `app/schema.sql:3831`) | a non-terminal state of any asset domain (`asset:<type>`, whichever type it names, not only the asset's own; on the coding stack only `asset:1` has states: `draft`, `pending_review`, `published`, `archived`; amended 2026-12-25, #1813) | eligible unless excluded | eligible unless excluded | as the rule's state criteria say |
| | a terminal state of any asset domain (on the coding stack `asset:1`: `deleted`) | never | never | never |
| | a state of a non-asset domain (on the coding stack `post`) | never | never | never |
| | NULL (never given a workflow state, as every upload is born: `app/internal/assets/handler.go:425-428`; amended 2026-12-25) | eligible | eligible | as the rule's state criteria say |
| team (`team_id`, `app/schema.sql:3832`) | T | eligible | eligible | eligible |
| | another team | eligible | not covered | eligible |
| | NULL (4 assets on the coding stack) | eligible | not covered | eligible |
| | moved from T to U after the grant | unchanged | T's policy withdraws it; U's policy, if any, grants it | unchanged |
| the policy's team | T soft-deleted (`app/internal/teams/queries.sql:24-27`) | not applicable | the policy is suspended (section 12) and covers nothing | not applicable |
| owner (`owner_user_ref`, `app/schema.sql:3818`) | NULL | eligible for its scope; byte fetches are refused as today (`app/internal/federation/shares/original.go:236-239`) | same | same |

Notes on the choices in this table:

- **Workflow state is not publication for an asset.** The visibility
  code has a publication predicate over a named workflow state for
  posts only (`app/internal/visibility/post_rule.go:212-218`, domain
  `post`), and the asset read rule reads no workflow state at all
  (`app/internal/visibility/predicate.go:89-116`). So the
  library and team levels share every non-terminal state, and an
  operator who does not want drafts shared excludes the draft state,
  which is #1787's own example ("share everything except
  `Confidential = yes` and the `Draft` state").
- **Terminal states are never shared; a NULL state is.** A terminal
  state admits no further transition; on the coding stack the only one
  is `deleted`. A NULL state means the asset was never given a workflow
  state, which is how `POST /assets` creates every asset whose caller
  names none (`app/internal/assets/handler.go:425-428`), and the web
  upload names none (`web/src/lib/stores/upload.svelte.ts:1178-1211`).
  Such an asset is not in any state, terminal or not, and the asset read
  rule reads no workflow state
  (`app/internal/visibility/predicate.go:89-116`), so it is eligible at
  the library and team levels; deletion is `deleted_at`, checked in its
  own row. The seeded assets on the coding stack all have a state (263
  `draft`, 406 `pending_review`, 1,316 `published`, 25 `archived`, none
  terminal); uploaded ones have none. This replaces the first version's
  "never" for NULL; see the amendment of 2026-12-25.
- **Any asset domain, not the asset's own.** Nothing keeps an asset's
  state in the domain of its type: `POST /assets` stores any state id
  (`app/internal/assets/handler.go:418-428`), a transition reads no
  domain (`app/internal/workflow/service.go:176-235`), and on the coding
  stack only `asset:1` has states. So a non-terminal state of any `asset:` domain
  makes an asset eligible, whatever its type, and the criterion
  validation accepts the same set
  (`app/internal/federation/policies/criteria.go:337`). A state of a
  non-asset domain is never eligible. This replaces the first version's
  own-type rule; see the amendment of 2026-12-25 (#1813).
- **`assets.status` is not read.** The `draft` / `active` / `archived`
  column (`app/schema.sql:3854`) is one of the conditions an anonymous
  reader needs (`status = 'active'`,
  `app/internal/visibility/anon_asset.go:53-57`, applied at
  `app/internal/visibility/predicate.go:90-105`); an authenticated local
  user's rule is the soft-delete check alone
  (`app/internal/visibility/predicate.go:106-116`), and a whole-library
  policy is for a peer the operator trusts with "everything they can
  see" (#1787). A rule on it is not part of v0.12.1.
- **"Never by a policy" is stricter than today's object-share rule.**
  An object share of a restricted asset at `view` is accepted today and
  is gated only at delivery (*Context*). A policy never makes one, at
  any scope, and withdraws the share it made when the tier rises. This
  extends today's rule; it does not copy it.
- A withdrawn share's `aa:Unshare` is subject to the same sensitivity
  refusal as any share activity
  (`app/internal/federation/outbox/resolver.go:430-453`): for an asset
  whose tier rose to restricted, it goes sealed or not at all. When it is
  refused, the partner's record of the grant stays live, and this
  instance's gates refuse everything under it, because the row is
  revoked and the tier is refused at every fetch
  (`app/internal/federation/shares/original.go:145-150`).

### 7. Post eligibility

Posts are covered at the library and team levels. The rule level covers
assets only in v0.12.1 (#1792): its criteria are asset custom fields and
asset workflow states.

| Post fact | Value | Library | Team T |
|---|---|---|---|
| origin (`origin_server_id`, `app/schema.sql:7410`) | NULL | eligible | eligible |
| | not NULL | never | never |
| deletion (`deleted_at`, `app/schema.sql:7411`) | NULL | eligible | eligible |
| | set | never; withdrawn | never |
| | restored (`app/internal/softdelete/service.go:163`) | granted again | same |
| visibility (`app/schema.sql:7404, 7428`) | `public` | eligible | eligible |
| | `explicit-share`, `followers`, `org-only`, `private` | never | never |
| | changed after the grant | re-evaluated: withdrawn when it leaves `public`, granted when it returns | same |
| state (`state_id`, `app/schema.sql:7414`; publication is the state `published` of domain `post`, `app/internal/visibility/post_rule.go:158-161, 212-218`) | `published` | eligible | eligible |
| | `wip` | never; unpublishing withdraws | never |
| | NULL or any other state | never | never |
| tier: the strictest of its attached assets, its cover and its cover thumbnail, with a dangling reference counted as restricted (`app/internal/visibility/post_sensitivity.go:19-42`) | `public`, `team` | eligible | eligible |
| | `restricted`, `embargo` | never | never |
| | an asset attached, or a cover set, after the grant raises it | withdrawn | same |
| | an attached asset's own tier rises after the grant | every post carrying it is re-evaluated and withdrawn | same |
| | the restricted asset is detached again | granted again | same |
| team (`team_id`, `app/schema.sql:7415`) | T | eligible | eligible |
| | another team or NULL | eligible | not covered |
| the policy's team | T soft-deleted | not applicable | suspended, covers nothing |

Notes:

- **Only `public` posts.** Every other visibility is the author's choice
  to keep the post from a paired peer: `private` and `org-only` posts
  federate to nobody (`app/internal/federation/outbox/resolver.go:520-524`),
  `followers` reaches followers only, and `explicit-share` means the
  author picks the recipients. A policy never overrides that. It also
  matches what a post share can carry: a post's snapshot is sent only
  while the post is live, public and published
  (`app/internal/federation/outbox/post_snapshot_delivery.go:210`).
- **`wip` is a draft.** For posts, and only for posts, the two states are
  draft and published, and only the state `published` counts as
  published (`app/internal/visibility/post_rule.go:158-161, 212-218`).
- A post share carries no byte grant: the CHECKs allow them only on
  asset and collection shares (`app/schema.sql:6890-6891`). The policy's
  byte flags apply to the asset shares it makes.
- A post share shares only the post. Its attached assets are covered
  only if the policy covers them as assets: at the library level when
  each is eligible, at the team level only when each belongs to the
  team.
- Coding-stack scale: 224 local live posts are `public` and 698
  `org-only`, all `published`.

### 8. Rules (#1792)

A rule level policy has **includes**; every level can have **exclude
criteria**. Two kinds of criterion:

- **field value:** one asset custom field and one value or a set of
  values;
- **workflow state:** one or more states, by state id, of any asset
  domain. A state code that two domains share is two states, each its
  own row; the domain is not an eligibility boundary (amendment of
  2026-12-25, #1813), so a state of `asset:1` matches an asset of any
  type that holds it.

Evaluation:

| Part | Semantics |
|---|---|
| values inside one criterion | OR: the asset's value is any of them; for a multi-valued field, any of its values is any of them |
| two or more include criteria | AND: each one narrows |
| zero include criteria on a rule policy | refused (400); a rule with no includes is the library level |
| exclude criteria | OR: any one that matches excludes |
| zero exclude criteria | nothing excluded by criteria |
| an asset with no value for the field | matches no include and no exclude of that field |
| an asset whose state is terminal | not eligible at any level (section 6) |
| an asset whose state is NULL | matches no state criterion that names states; a rule with no state criterion admits it (amendment of 2026-12-25) |
| comparison | exact, on the typed value as stored in `asset_field_value` (`app/schema.sql:3440-3451`) |

Validation, refused with 400:

- a field or state that does not exist (#1792);
- a field that is not an asset field held in `asset_field_value`;
- a field whose `read_capability` the creator does not hold, so a policy
  cannot match on a value its own creator may not read;
- an include of a terminal state, which can never match.

**A rule that loses its reference.** If a field or a state a rule names
is deleted later, an include of it would match nothing and an exclude of
it would exclude nothing, widening what is shared. Either way the policy
is suspended (section 12) until it is edited, so a deletion never widens
a share.

### 9. Exclusions, and which revokes make one

An **object exclusion** names one asset or post on one policy. It wins
over every include and every level: the policy never covers that object
while the exclusion exists. Criteria exclusions (section 8) win the same
way. An administrator can also add an object exclusion directly, and
remove one (#1793); removing one is an explicit decision that lets the
policy cover the object again.

Exactly one path makes an exclusion: **revoking a policy-made share**
through `RevokeFederationShare`
(`app/internal/federation/shares/admin.go:594-694`). In the same
transaction as the revoke, it adds an object exclusion to **every
policy in the share's current link set**. Excluding only one of them
would let another covering policy of the same grantor grant the object
again at once, and the revoke would not stick.

| Revoke path | Code today | Policy-made share | Exclusion |
|---|---|---|---|
| administrator revoke, `DELETE /admin/federation/shares/{id}` | `app/internal/federation/shares/admin.go:594-694`, reason `user_revoked` at `:681` | revoked, `aa:Unshare` | yes, on every linked policy |
| the grantor's own revoke | allowed today to the grantor or `system.admin` (`app/internal/federation/shares/admin.go:614-618`) | for a policy-made share, allowed to holders of `federation.policies.admin` (section 16) | yes |
| the object's owner, not the grantor | refused today (`app/internal/federation/shares/admin.go:614-618`) | refused, unchanged; an owner can still raise the asset to `restricted`, which takes it out of every policy (section 6) | not applicable |
| hourly expiry sweeper | `app/internal/federation/shares/sweeper.go`, retiring through `app/internal/federation/shares/regrant.go:68-145`, reason `expired` at `:129` | retired the same way | no |
| regrant retirement (#1586) | `app/internal/federation/shares/admin.go:375-390` | retired the same way, when a manual grant meets an expired policy-made row | no |
| the processor withdrawing a share the policy no longer covers | new | `aa:Unshare`, reason `policy_withdrawn` | no |
| revoking or suspending the policy | new | as the processor | no |
| a re-issue (section 10) | new | the row is closed, superseded, with no `aa:Unshare` | no |
| peer removal | `app/internal/federation/peer/peer.go:619-645`, rows removed by the cascade (`app/schema.sql:12598-12599`) | deleted, no `aa:Unshare` | no; the policy and its exclusions go with the peer |

### 10. Editing a policy

A policy is editable. Shares are immutable, so an edit that changes what
a share carries **re-issues** that share; it is never applied in place.

| Edit | Effect |
|---|---|
| scope, expiry, `allow_original`, `allow_access_copies` | the merge (section 4) of each object the policy covers is recomputed; where it differs from the live row, the share is re-issued |
| rule includes or exclude criteria; adding or removing an object exclusion | the covered set changes: objects that leave it are withdrawn, objects that join it are granted, the rest are unchanged |
| peer, level, team | not editable; revoke and create a new policy |
| any edit of a revoked or expired policy | refused; it is history |

**A re-issue** is one transaction: record a new `aa:Share` with the new
attributes and `aa:supersedes` naming the live share's `aa:Share`,
insert the new row, and close the old row with `revoked_at` set and
`revoked_activity_id` naming the new `aa:Share` (no `aa:Unshare` is
recorded; the column is a nullable reference to `activities`,
`app/schema.sql:12606-12607`, and no code reads it beyond listing it).
The partner applies the new grant as the successor and ends the old one
as superseded (`app/internal/federation/inboundgrants/store.go:318-342`),
with no window in which it holds nothing. Today's grant path never
supersedes a live row (it answers 409,
`app/internal/federation/shares/admin.go:371-374`), so this is a new
sender primitive; the receiving side is unchanged. A live row that has
already expired is not superseded: it is retired as expired
(`app/internal/federation/shares/regrant.go:68-145`) and a new grant
follows, as the regrant path does today.

An edit is one policy write and its work; the re-issues are paced like a
backfill (section 14), so for a large policy the partner sees the change
arrive object by object.

### 11. Expiry

- **A policy's expiry** ends the policy at that instant by the database
  clock. An expired policy covers nothing and cannot be edited. Its
  creation or an edit of its expiry queues due work for that instant
  (section 14), so the processor acts on it then, without waiting for a
  sweep.
- **A share's `expires_at`** is the merge (section 4). Both ends judge it
  by their own clocks, so a share made for one policy stops at the
  policy's expiry on both instances even before anything is sent.
- **The hourly share sweeper** (`app/internal/federation/shares/sweeper.go:76-79`)
  retires an expired policy-made share as it does any share, reason
  `expired`. That is not an exclusion.
- **The processor and the sweeper never close a row twice:** the expiry
  retirement is conditional on the row still being expired
  (`app/internal/federation/shares/queries.sql:89-108`).

| Covering policies of one share | One of them expires | Result |
|---|---|---|
| one, expiry T | at T | the share expires at T at both ends; the processor or the sweeper retires it, reason `expired` |
| one, no expiry | not applicable | the share has no expiry |
| two or more, the expiring one is not the last to expire | at its expiry | the due work recomputes the merge from the rest; re-issued if it differs, relinked if not |
| two or more, the expiring one is the last to expire | at that time | the share expires too, and is retired as expired |
| two or more, one has no expiry | at the other's expiry | the share stays, with no expiry; re-issued if the expired one had raised the scope or a byte flag |

### 12. Active, suspended and held

A live policy (not revoked, not expired) is **active** only while all of
these hold; otherwise it is **suspended**:

1. its peer's trust tier is `auto-sync`;
2. its creator is active and holds `federation.policies.admin` globally
   (section 2);
3. a team policy's team exists and is not soft-deleted;
4. every field and state its rule and exclude criteria name exists
   (section 8).

**Suspended** means: the policy and its exclusions are kept and listed,
it covers nothing, so the shares it alone made are withdrawn
(`aa:Unshare`, reason `policy_withdrawn`, never an exclusion), and it
makes none. When the condition holds again it is active again and a
full pass grants everything it covers, exclusions still applying. This
is what #1793's "clearing it suspends that peer's policies" means.

**Held** is a state of the peer, not of a policy: while the peer cannot
receive, the processor changes nothing for it, neither grants nor
withdrawals, and its work waits. A peer is held while it is disabled,
blocked, not `connected`, or lacks `share-lifecycle-1` in its stored
capabilities. The reason: an `aa:Unshare` recorded while a peer is not
enabled and connected is addressed to nobody and never retried
(`app/internal/federation/outbox/resolver.go:596-612`; the dispatcher
writes no outbox row for a skipped activity and moves on,
`app/internal/federation/outbox/dispatcher.go:448-498`), and one recorded
while it lacks `share-lifecycle-1` is not sent either
(`app/internal/federation/outbox/resolver.go:614-619`). Withdrawing then
would leave the partner holding a live grant this instance believes it
revoked. Meanwhile this instance already refuses that peer every access:
the share gate refuses a disabled or unconnected peer
(`app/internal/federation/shares/gate.go:206-212`), as does every byte
fetch (`app/internal/federation/shares/access.go:178-183`).

| Peer change | Policies | Their shares | New grants | When it comes back |
|---|---|---|---|---|
| tier cleared to `connected` or `directory-listed`, peer otherwise usable | suspended | withdrawn | none | tier set to `auto-sync` again: active, full pass |
| tier cleared while the peer is held | suspended | withdrawn once the peer is no longer held | none | as above |
| disabled (`enabled` false) | unchanged | kept as rows; every access refused | none | re-enabled: a full pass for the peer, granting and withdrawing what changed meanwhile |
| blocked (a blocked peer is never enabled, `app/schema.sql:5094`) | unchanged | as disabled | none | unblocked and re-enabled: as above |
| not `connected` | a policy cannot be created for it; a connected peer is never moved back today (only the handshake sets the status, `app/internal/federation/peer/handshake.go:596`), and if a later change does, it is held | as disabled | none | as above |
| loses `share-lifecycle-1` | unchanged | kept as rows and, the peer being enabled and connected, still authorising as any share does; neither withdrawn nor re-issued, since nothing would reach the partner | none | regains it: a full pass |
| any other capability change | unchanged | re-issued where the change alters what the partner can be told (a byte grant now carried as `aa:originalTransfer` or `aa:accessTransfer` only with its profile, `app/internal/federation/members.go:1641-1655`) | as usual | not applicable |
| removed (`DELETE /admin/federation/peers/{id}`, `system.admin`, `app/internal/federation/peer/admin.go:253-280`) | deleted with the peer | deleted by the cascade, no `aa:Unshare`, as for every share today | not applicable | re-pairing creates a new peer row at the `connected` tier (`app/internal/federation/peer/handshake.go:351, 528`): no policy, nothing shared |

Creating or editing a policy is refused unless the peer is enabled,
`connected`, not blocked, at `auto-sync`, and holds `share-lifecycle-1`.
The last is added to #1791's list because without it every grant would
be recorded as `unsupported` and not sent
(`app/internal/federation/outbox/dispatcher.go:448-473`,
`app/internal/federation/shares/delivery_status.go:87-95`).

### 13. Collections

Policies make no collection shares, and no workspace, brand kit or user
shares. What a collection share already does, checked against the code
rather than the 1.22.C proposal's prose
(`docs/proposals/1.22.C-shares-design.md:147-166`):

- It reaches a member asset at check time, through
  `FindContainingCollections`
  (`app/internal/federation/shares/queries.sql:196-203`), with no row per
  member (`app/internal/federation/shares/gate.go:236-270, 297-361`).
- It reaches a member only when the share's grantor owns that asset or
  holds `system.admin`, and a member with no resolvable owner is refused
  (`app/internal/federation/shares/gate.go:318-361`,
  `app/internal/federation/shares/owner.go:125-144`); the same
  bound applies to byte fetches
  (`app/internal/federation/shares/original.go:270-310`).
- The direct share is checked first and the container second
  (`app/internal/federation/shares/gate.go:236-270`), so the two are
  independent decisions, as the proposal's "two different decisions"
  rule says (`docs/proposals/1.22.C-shares-design.md:174-182`).

So: an object exclusion or a criteria exclusion on a policy never
affects a collection share. An asset excluded from a policy can still
reach the partner through a collection share that covers it, and #1793's
preview and exclusion controls say so when it does. A policy-made asset
share and a collection share of a collection holding that asset coexist.

### 14. The work ledger

A table of UUID references and cursors only, no values, with no foreign
keys, following migration 00145's `federation_field_work`
(`app/internal/db/migrations/00145_federation_field_work.sql:83-107`).
Rows name an asset, a post, a policy (a full pass, with a cursor) or a
peer (a full pass over its policies, with a cursor), optionally a peer,
and optionally a due time before which the row is not taken.

**Producers**, each adding rows in the transaction of the change:

| Change | Work |
|---|---|
| `assets` INSERT of a local asset; UPDATE of `origin_server_id`, `deleted_at`, `sensitivity`, `team_id`, `state_id` or `asset_type` (owner's list, plus insert and asset type; a type change no longer alters eligibility since the amendment of 2026-12-25 for #1813, so this producer queues a decision that comes out unchanged, kept rather than removed by a migration) | the asset |
| `asset_field_value` INSERT, UPDATE, DELETE of a field some rule or exclude criterion names (#1792) | the asset |
| `posts` INSERT of a local post; UPDATE of `origin_server_id`, `deleted_at`, `visibility`, `state_id`, `team_id`, `cover_asset_id` or `cover_thumbnail_asset_id` | the post |
| `post_assets` INSERT, DELETE, or UPDATE of its keys | each affected post |
| an asset's `sensitivity` change | also every post carrying it, expanded by the processor when it takes the asset's row |
| `teams` UPDATE of `deleted_at` | a full pass of each policy of that team |
| a policy INSERT, UPDATE or revoke; an exclusion INSERT or DELETE; a criterion change | a full pass of the policy, or the one object for an object exclusion |
| a policy created or its expiry edited | due work for that policy at its expiry |
| `federation_peers` UPDATE of `trust_tier`, `enabled`, `status`, `blocked` or `capabilities`, for a peer with a live policy | a full pass of the peer |
| a manual share's revoke or expiry retirement | the object, for that peer (section 5) |
| `field_definition` DELETE, or `workflow_states` DELETE, of a field or state a criterion names | a full pass of each policy naming it (section 8: it is suspended) |

Not trigger-fed: the creator's authority (section 2) is checked by the
processor on every page and by the hourly sweep. A change the processor
makes itself (its grants, re-issues and withdrawals) queues no policy
work.

**Cheap checks that cannot race.** As in 00145, where each check takes
a shared advisory lock (`app/internal/db/migrations/00145_federation_field_work.sql:123, 136`)
and the changes that make it true take the exclusive one
(`app/internal/db/migrations/00145_federation_field_work.sql:210, 216, 308`),
each content producer first checks that a live policy exists (for a
field value, that a live criterion names the field) and adds nothing
otherwise, so an instance with no policy writes no row. Each check takes
the shared form of a transaction-scoped advisory lock first; the changes
that make a check true (creating a policy, adding a criterion on a
field) take the exclusive form and queue their own full pass. The key
space is new (for example `(17910, 0)` and `(17910, hashtext(field_id))`,
from #1791).

**Lock order**, after 00145:

1. the 00145 producer locks, `(17760, 0)` before `(17760, field)` (00100
   takes none); the policy producer triggers are named to fire after
   theirs on the same table (Postgres fires a table's triggers of one
   event and timing in name order), so `federation_policy_*` follows
   `federation_fields_*` and `federation_metadata_*`;
2. the policy locks, `(17910, 0)` before `(17910, field)`;
3. in the processor, for one object and peer: an exclusive
   transaction-scoped advisory lock on that (peer, object), then the
   policy rows and the peer row FOR SHARE, then the object row FOR SHARE,
   then its writes, whose own share triggers take only the shared forms
   above. `RevokeFederationShare` on a policy-made share and a direct
   exclusion take the same (peer, object) lock, so a revoke and the
   processor's decision about that object never interleave, and a
   concurrent change to the object either commits first (and is seen) or
   waits.

No path takes an exclusive policy lock while holding a fields lock, so
the two ledgers cannot deadlock each other.

**Pacing.**

- **Grants are paced.** A full pass works in pages of a bounded number
  of objects, ordered by id, each page one transaction that commits its
  grants and its cursor together. A peer's next grant page starts only
  while that peer's queued outbound deliveries are below one page, so a
  backfill runs at most about one page ahead of delivery. Page size and
  bound are #1791's to set and test.
- **Withdrawals are not paced** beyond bounded transactions: revoking or
  suspending a policy, or a tier rise, removes access as fast as the
  transactions allow, because ending access must not wait behind a
  budget. Their `aa:Unshare` activities drain through the outbox as
  usual.
- **Fan-out per policy-made asset grant:** one `aa:Share` activity, its
  dispatch work, one outbox row, one audit row, one metadata work row
  (`app/internal/db/migrations/00100_federation_metadata_producers.sql:181-220`,
  ungated), one fields work row for that peer when some peer can carry
  asset fields (`app/internal/db/migrations/00145_federation_field_work.sql:256-290`),
  and, with `allow_original` to the peer as a whole, one
  `aa:AssetVersion` announcement
  (`app/internal/federation/shares/admin.go:503-517`). A withdrawal or a
  re-issue queues the same ledger rows again (both producers fire on an
  update of `revoked_at` or a new row). A post grant adds no metadata or
  fields rows (both producers handle asset shares only). On the coding
  stack a whole-library policy would make 1,824 asset grants (local,
  live, `public` or `team`, none terminal) and 224 post grants,
  so the bound is what keeps those ledgers and the peer's inbox level.
  The 1,824 holds because every one of those assets is in a
  non-terminal `asset:1` state and a state of any asset domain is
  eligible (amendment of 2026-12-25, #1813). Under the first version's
  rule, a state of the asset's own type only, 820 of them were not
  eligible and the count was 1,004.

**Restart safety.** A row is deleted when its last page commits, and
each page commits its cursor with its writes, so a crash repeats at most
the page that was running. Every decision is recomputed from current
state, so a repeated page finds the share it made and does nothing.
Work naming an object, policy or peer that no longer exists is dropped.

### 15. Audit and the delivery record

**Policy writes** record new audit events in the transaction of the
write, actor = the caller: `federation.policy.created`, `.updated` (with
before and after of each changed attribute or criterion), `.revoked`,
`.exclusion_added` (with whether it came from a share revoke, and the
share id) and `.exclusion_removed`. The processor records
`federation.policy.suspended` and `.resumed`, with the condition, when it
notices one. Ids only: field and state ids, never field values.

**Policy-made shares** use the existing events
(`app/internal/audit/events.go:201-202`), actor = the grantor, as the
sweeper's are (`app/internal/federation/shares/regrant.go:123`):

- `federation.share.granted`, with its existing metadata
  (`app/internal/federation/shares/admin.go:519-540`) plus the link set's
  policy ids and the cause (`backfill`, `object_changed`,
  `policy_changed`, `peer_changed`, `manual_share_ended`, `reissue`);
- `federation.share.revoked`, reason `policy_withdrawn` (with the cause),
  `superseded` (with the successor's share id), `expired`, or
  `user_revoked` with the exclusion it made.

Nothing about the policy is added to the `aa:Share` or `aa:Unshare`, in
its local payload or on the wire.

**What "every change is visible in the share's delivery record" (#1787)
means.** Each start, change and end of a policy-made grant is a share
row or the end of one, and each has an activity whose delivery is
observed the way #1583 observes a grant
(`app/internal/federation/shares/delivery_status.go:61-169`):

| Change | Record |
|---|---|
| an object starts to match | a new share row, linked to its policies; its `aa:Share` delivery state (`pending`, `queued`, `delivered`, `refused`, `failed`, `cancelled`, `unsupported`, `unknown`) |
| an attribute changes | the old row closed as superseded and pointing at its successor; the successor's own delivery state |
| an object stops matching, or is excluded | the row ended, with its reason, and the delivery state of its `aa:Unshare`, matched by that activity, peer and recipient exactly as `DeliveryOf` matches a grant |

Today the admin list shows live shares only
(`app/internal/federation/shares/queries.sql:110-150`) and only the
grant's delivery (`app/internal/federation/shares/admin.go:186-212`).
So #1791 adds a per-policy list of the shares a policy made, live and
ended, with the `aa:Unshare` delivery of an ended row, and #1793 shows
it.

### 16. Permissions

`federation.policies.admin` is seeded into the capability catalogue only,
as migration 00003 seeds its capabilities: an INSERT into `capabilities`
and no role grant (`app/internal/db/migrations/00003_admin_read_capabilities.sql:35`).
"Granted to the Admin role only" is satisfied without a role grant,
because `system.admin` is a global wildcard for every capability check
(`app/internal/auth/middleware.go:107-120`), and on the coding stack the
Admin role holds `system.admin`. Handing it to another role is an
operator decision, as it is for every catalogue capability.

What a holder without `system.admin` can do:

| Action | Needs |
|---|---|
| set a peer to `auto-sync` (the first opt-in) | `system.admin`, unchanged (`app/internal/federation/peer/admin.go:195`) |
| create, edit, revoke a policy; add or remove exclusions; preview | `federation.policies.admin`, held globally |
| revoke a policy-made share (and so make an exclusion) | `federation.policies.admin`; the grantor rule of manual shares does not apply |
| read policies, their exclusions and their share history | `federation.read` or `federation.policies.admin` (the read-only account of #1793 holds `federation.read`) |
| list peers and shares | `federation.read`, unchanged (`app/internal/federation/peer/admin.go:59`, `app/internal/federation/shares/admin.go:128`), so a role meant to manage policies holds both |
| grant or revoke a manual share | unchanged: owner or `system.admin` to grant, grantor or `system.admin` to revoke |

A team-scoped grant of `federation.policies.admin` authorises nothing in
v0.12.1: a check without a team accepts only a global grant
(`app/internal/auth/middleware.go:126-143`). Scoping policies to a team
holder is a later decision.

**No per-object share permission is needed.** Holding the capability is
the authority to share every object a policy can cover; that is why it is
its own capability, held by Admin only unless an operator decides
otherwise. For the byte fetch gate to agree, #1791 extends its grantor
check: for a policy-made share, the grantor's authority is that the
grantor is an active user holding `federation.policies.admin` globally
now (with `system.admin` counting), in addition to today's owner and
`system.admin` cases (`app/internal/federation/shares/owner.go:125-144`).
Without that, a holder who is not `system.admin` could share others'
assets for viewing but never their files.

### 17. The preview (#1792)

The preview and the processor evaluate the same coverage predicate, from
one definition, as ADR 0063 keeps one read rule in one place. For a draft
policy (stored nothing yet) it answers, in a read-only transaction that
writes nothing (no ledger row, no audit row, no share):

- the count of covered objects by kind, and the first page of them;
- how many of those already have a live manual share by the same
  grantor to that peer, where no policy-made share would be made
  (section 5);
- the peer's state, if the policy would be suspended or the peer held
  (section 12), so the count is not read as what the peer will receive
  now.

It does not merge with the peer's other policies. #1792's test that the
preview matches what the processor grants compares the preview's covered
set with the processor's at the same snapshot. Wording such as a
whole-library policy's count (#1793) comes from it.

### 18. Upgrade and the wire

- **Upgrade.** A peer may already be at `auto-sync` on an existing
  install, with no effect today (*Context*). After v0.12.1 the tier
  allows policies, but no policy exists until an administrator creates
  one, so nothing is shared on upgrade.
- **The wire.** Policy-made shares are `aa:Share` and `aa:Unshare` from
  the grantor's actor, exactly as manual ones; a re-issue uses
  `aa:supersedes`, which `share-lifecycle-1` already defines. A v0.12.0
  peer receives them unchanged and cannot tell a policy-made share from a
  manual one.

## Amendment 2026-12-25 (#1791): a NULL workflow state is eligible

Section 6 as accepted made an asset whose `state_id` is NULL never
eligible, on the premise that NULL arises when the asset's state row is
deleted (`ON DELETE SET NULL`, `app/schema.sql:12127`). Building #1791
showed the premise false:

- **No application path deletes a workflow state.** The only
  `DELETE FROM workflow_states` in `app/` is in a test
  (`app/internal/search/workflow_state_filter_test.go:125, 514`).
- **NULL is how every upload is born.** `POST /assets` sets `state_id`
  only when the caller names one
  (`app/internal/assets/handler.go:425-428`), and the web upload names
  none (`web/src/lib/stores/upload.svelte.ts:1178-1211`). The coding
  stack's live assets have states only because the seed sets them; the
  two-instance gate's database, filled through the API, held 140 assets,
  none with a state. Under the first version a library or team policy
  would never have shared an uploaded asset.
- **Nothing else reads it as unknown.** The asset read rule reads no
  workflow state (`app/internal/visibility/predicate.go:89-116`), and
  deletion is `deleted_at`, which the eligibility table checks on its own
  row.

Ruling, recorded by the operator on #1791: an asset with a NULL
`state_id` is eligible for library and team policies. Only a state with
`is_terminal = true` excludes an asset; a state of another asset type's
domain still does too, as before. Every other row of the section 6 table
is unchanged. The table row and its note above now say so.
(Superseded for other asset domains by the amendment of 2026-12-25 for
#1813, below: a non-terminal state of any asset domain is eligible.)

**Rejected alternative: give uploads the initial state.** It would keep
"NULL is never" true by making NULL rare, but it changes every way an
asset is created, needs a backfill of every existing asset, and is an
upload and workflow change rather than a sharing one. It is filed as
#1804, outside v0.12.1's sharing sprints.

**Residual case.** A terminal state row removed by a direct database edit
would leave its assets NULL, and so eligible. No application path does
this; an operator who edits workflow rows by hand takes that on.

**For #1792 (rules).** A rule's state criterion matches only assets in a
state it names: an asset whose state is NULL matches no include and no
exclude that names states, so an include by state never admits it and an
exclude by state never removes it. A rule with no state criterion admits a
NULL-state asset, as the library and team levels do. Section 8's table
records this.

## Amendment 2026-12-25 (#1813): any asset workflow state is eligible

Section 6 as accepted, and as the amendment of 2026-12-25 for #1791 kept
it, made an asset eligible only when its state is NULL or "a non-terminal
state of the asset type's domain" (`'asset:' || asset_type`). #1792
implemented that in the one coverage definition,
`app/internal/federation/policies/coverage.go:49-50` on `dev` at
`abe72c8c`. Nothing in the application keeps an asset's state inside its
own type's domain, and only one asset domain has states:

- **One asset domain has states.** `workflow_states` on the coding stack
  holds `asset:1` (`draft`, `pending_review`, `published`, `archived`
  and the terminal `deleted`) and `post` (`wip`, `published`), queried
  2026-12-25. The read-only admin list offers the domains `post` and
  `asset:1` to `asset:3` (`web/src/routes/admin/workflow/+page.svelte:52-55`);
  `asset:2` and `asset:3` hold no state.
- **Create stores any state.** `POST /assets` takes the caller's
  `state_id` verbatim, checked only by the foreign key
  (`app/internal/assets/handler.go:418-428`). Its comment said the domain
  check "kicks in on Transition() later"; it does not:
  `workflow.Service.TransitionInTx`
  (`app/internal/workflow/service.go:176-235`) never compares the target
  state's domain with the asset's type, and `workflow.AssetDomain`
  (`app/internal/workflow/service.go:47`) has no caller outside tests.
  The comment is corrected by #1813.
- **Type promotion runs after the state is chosen**
  (`app/internal/assets/handler.go:438` onward), so a `.glb` sent as type
  1 with a state becomes a type 5 asset holding an `asset:1` state.
- **The seed maps every asset's state onto `asset:1`**
  (`app/internal/seed/queries.sql:126-130`).
- **The published contract was wrong too.** `AssetCreate.state_id` in
  `app/api/openapi.yaml` said the state must be of a domain `asset`,
  which does not exist, and that an omitted state takes that domain's
  initial state; the handler stores NULL (the amendment above). #1813
  makes it say what the handler does.

So every non-Image asset that has a state was ineligible by construction.
Measured on the coding stack (schema 149): of 1,824 local, live,
`public` or `team` assets, 820 hold an `asset:1` state on another type
(type 2: 19, type 3: 92, type 4: 151, type 5: 530, type 7: 28), and a
whole-library draft previewed 1,004 assets instead of 1,824.

Ruling, recorded by the operator on #1813: an asset's workflow state
makes it eligible when the state is NULL, or is a non-terminal state of
**any asset domain** (`ws.domain LIKE 'asset:%' AND NOT ws.is_terminal`).
A state of a non-asset domain (today `post`) is never eligible, and
neither is a terminal state. Every other row of section 6 is unchanged.
The criterion validation #1792 ships already accepts a state of any
`asset:` domain (`app/internal/federation/policies/criteria.go:337`), so
eligibility now agrees with it.

| asset's state | eligible |
|---|---|
| NULL | yes (unchanged) |
| non-terminal, `asset:<own type>` | yes (unchanged) |
| non-terminal, `asset:<other type>` | **yes (was no)** |
| terminal, any `asset:` domain | no (unchanged) |
| any state of a non-asset domain (`post`) | no (unchanged) |

Section 6's table and its notes, section 8's state criterion and section
14's producer row and whole-library count now say so.

**Rejected alternative: enforce per-type domains.** There are no per-type
state sets to enforce against: enforcing would refuse a state on every
non-Image asset, would need per-type workflows nobody has defined and a
backfill of the 820 seeded assets, and is an upload and workflow change,
the class #1804 holds, outside v0.12.1's sharing sprints.

**The `asset_type` producer stays.** Migration 00148's asset trigger
queues work on an `asset_type` change
(`app/internal/db/migrations/00148_federation_sharing_policies.sql:285`),
because a type change moved the asset into another state domain. After
this amendment a type change cannot alter eligibility, so the producer
queues a decision that comes out unchanged. Removing it would need a
migration for no gain in correctness, so it is kept.

## Consequences

### Positive

- One decision shares a library, a team or a rule set, and new assets
  and posts follow it without anyone granting them.
- No protocol change: every receiver, including v0.12.0, keeps working.
- Every grant is still an ordinary share with its own activity, audit
  row and delivery state, so the existing gates, the existing receiver
  and the existing admin views apply to it unchanged.
- Fail-closed throughout: a tier rise, an unpublished or deleted object,
  a lost reference or a lapsed creator takes access away; nothing widens
  a share without an administrator's explicit act.

### Negative

- Overlapping policies of one grantor give the partner the union of
  their attributes on one row, so a policy's attributes are a lower
  bound, not the exact grant, whenever another policy of the same grantor
  covers the same object.
- A policy whose creator leaves is suspended, and its shares withdrawn,
  until an administrator re-creates it; the partner sees a withdrawal and
  a fresh grant.
- A policy-made share and a manual share of the same grantor cannot
  coexist, so the manual one wins the slot and the policy's attributes do
  not apply to that object while it exists.
- Disabling a peer leaves its policy-made rows in place, so the share
  list shows them as live while the peer is held, although every access
  is refused.
- The re-issue is a new sender primitive, and the fetch gate gains a
  policy-made case: both need their own tests in #1791.
- A whole-library grant multiplies ledger and outbox rows, which the
  pacing bound has to keep level.

## Alternatives considered

- **One share row per policy.** Impossible for one grantor: the unique
  index and the receiver's tuple allow one live grant per grantor, object
  and recipient (*Context*).
- **The first policy holds the share; others stand by.** Rejected: a rule
  policy made to give originals for final assets would silently do
  nothing whenever an older library policy without originals covered
  them.
- **Merging with the earliest expiry instead of the latest.** Rejected:
  it opens a gap in the partner's access whenever one of several
  policies expires; due work at each policy's expiry gives the exact
  result without one.
- **The object's owner as grantor.** Rejected: the owner did not decide,
  the partner would see a decision attributed to them, an owner-less
  asset could not be shared, and owners' own manual shares would collide.
- **Editing by revoking and re-granting.** Rejected: the partner would
  lose access between the two and the receiver would treat the old grant
  as revoked rather than superseded; `aa:supersedes` exists for this.
- **Withdrawing shares when a peer is disabled.** Rejected: the
  `aa:Unshare` would be addressed to nobody and never retried, leaving
  the two instances' records out of step.
- **Keeping a suspended policy's shares live.** Rejected: the policy
  would keep working while its opt-in is off, against decision 1.
- **Sharing `org-only` and `explicit-share` posts in a whole-library
  policy.** Rejected: it overrides the author's choice, and the post's
  snapshot is not sent for them anyway.

## References

- ADR 0043, amendments #1524, #1571, #1573 and #1570, and its #1525
  status correction.
- ADR 0063 (one visibility rule in one place), ADR 0091 (a post is the
  unit of publication), ADR 0103 (access copies need their own grant),
  ADR 0109 (archival announcements are peer-wide), ADR 0110 (the fields
  ledger whose pattern section 14 follows).
- `docs/proposals/1.22.C-shares-design.md` (containment and revocation).
- Issues #1787 (umbrella), #1790 (this ADR), #1791, #1792, #1793, #1794,
  and #76 (the old 1.22.J tracker).
