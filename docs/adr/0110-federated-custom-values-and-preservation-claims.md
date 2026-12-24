---
id: "0110"
title: Custom field values travel only under an approved mapping - fixity checks stay the origin's claims
status: proposed
date: 2026-12-22
area: architecture
phases:
  - "1.22"
supersedes: []
related:
  - "0043"
  - "0044"
  - "0083"
  - "0085"
  - "0101"
  - "0103"
  - "0104"
  - "0109"
tags:
  - federation
  - metadata
  - preservation
  - fixity
  - archival
excerpt: >-
  A peer's custom field value means something here only when an operator
  explicitly approved mapping that peer's field, identified by code, type
  and the digest of its reviewed aa-field-schema/1 definition, onto a
  local definition that still gives the value the same meaning. Anything
  else is kept as an unmapped claim and shown nowhere ordinary. The first
  preservation events beyond transfers to travel are the origin's own
  fixity checks of an original, sent as the origin's claims and never
  merged with checks this instance made itself. The slices so far build
  the compatibility classifier, the wire contract, operator approvals and
  the sender's source policy; nothing sends or accepts a value yet.
---

## Status (2026-12-23)

**Current state.** Implemented end to end and advertised in the private
review candidate's normal capability set since the ninth slice below: two
candidate builds negotiate `asset-fields-1` in the ordinary handshake, and
it is in effect only with the three tokens it depends on. No published
build advertises it. The slices are recorded in order; each describes the
state when it landed.

**Proposed, first slice of #1776.** This slice adds the contract below and
one pure unit, `ClassifyFieldValueSource` in
`app/internal/metadata/federation_values.go`, with its tests. Nothing calls
it. No profile, wire member, migration, route, page, sender or receiver
behaviour changes, and `asset-metadata-1` (spec §18) is unchanged: its four
claims, its member and its negotiation stay exactly as they are.

**Second slice (2026-12-22): the wire contract.** Spec §19 now specifies
`asset-fields-1` and `aa:fields` (§4 below), with a strict parser and
placement check (`federation.ParseAssetFields` and
`federation.ValidateAssetFieldsMembers`) and conformance vectors. The
inbox's member check calls it, but the profile is disabled: a member
context applies it only when its `AssetFields` switch is set, which no
runtime context does, so every `aa:fields` is refused with
`profile_not_negotiated`. The token is not advertised and nothing sends the
member. The schema import receipt writer now computes its digest with
`PortableFieldDigest`, with the same bytes as before. Nothing implements
cross-instance custom values yet.

**Third slice (2026-12-22): durable approvals.** Migration 00143 stores
approvals, and the operator API records, lists, reads and revokes them
(§1, "Recorded approvals"). Nothing reads them to accept or show a value
yet, and `asset-fields-1` stays disabled and unadvertised.

**Fourth slice (2026-12-23): the sender's source policy.** Migration 00144
stores the operator's per-field opt-in, and the operator API reads and
changes it (§5, "Recorded opt-ins"). The sender's capture of a complete
snapshot for one named peer, and its re-check before a delivery, exist as
passive primitives (§5, "Capture and re-check"). Nothing calls them: no
obligation, outbox row or worker exists for `aa:fields`, no runtime
member context applies the profile, and the token is not advertised, so
no peer holds it. Nothing is sent, received or shown, and no receipt,
projection or existing profile behaves differently.

**Fifth slice (2026-12-23): the sender's obligations and delivery.**
Migration 00145 adds a fields work ledger (`federation_field_work`) and a
per-asset send state, with seven producers that queue work in the
transaction of a value change or clear, an opted-in definition change, an
opt-in or opt-out, a change to an asset column the policy reads, an asset
share's grant, a version seal, or a peer becoming able to carry the
profile. A change that concerns one peer (a grant, a pairing) queues work
for that peer only. Each producer first checks that some peer holds all
four stored tokens and adds nothing otherwise, so in production, where no
peer can hold `asset-fields-1`, an ordinary write queues nothing. The
processor (`assetsend.FieldsWork`, run by `FieldsWorkRunner` under the
server) pages that work in REPEATABLE READ transactions, coalescing only
what its snapshot saw, and records one `Update` per eligible peer with its
immutable capture (`assetsend.RecordFieldsUpdate`), ordered after every
earlier announcement and Update of the asset; pages of one asset
serialize. The delivery worker builds `aa:asset` and the recorded
`aa:fields` (`assetsend.Source.FieldsUpdateMembers`), calls the re-check
last, checks the envelope with `ValidateAssetFieldsMembers`, and sends it
unsealed; a stale grant, opt-out or new restriction refuses the whole
Update, and a transport failure retries the same activity. The token is
still not advertised and the receiver still refuses every `aa:fields`
with `profile_not_negotiated`, so nothing is sent in production. Asset,
descriptive metadata and provenance delivery are unchanged.

**Sixth slice (2026-12-23): the receiver's backend.** The inbox applies
the profile where the receiver's storage is wired (both member checks,
receipt and dispatch, through `SetAssetFieldsApplied`), still only under
all four stored tokens, and maps `fields_invalid` to its own status.
`assetingest.ApplyFlagUpdate` keeps an Update's `aa:fields` in its RFC
8785 form with the revision it left, in one transaction (migration 00146,
`federation_received_asset_fields`: immutable, apart from the descriptive
snapshot and from every local table), under the existing grant,
tombstone, version and file-set rules, with the peer re-read under the
locks; a redelivery with another member or published time is
`activity_conflict`. The current snapshot is chosen exactly as the
descriptive one is, so a snapshot naming a version not held yet stays
pending until that version is held verified, and a newer one, an empty
clear included, replaces the whole set. On every read, the received-asset
detail (`current_fields`), its IIIF manifest (`metadata`) and an operator
review (`GET /federation/received-assets/{id}/field-claims`, `fields.admin`
or `system.admin`) share one projection (`receivedassets` fields.go): the
record viewable by the caller, the bound version public and verified, an
active approval, a compatible verdict (`ClassifyFieldValueSource`), every
option code in the approved source, and the local definition's own read
capability. Every other claim is kept unmapped, shown only in the review
with its verdict. The token is still not advertised. A settings page, the
review page, fixity events and advertisement remain.

**Seventh slice (2026-12-23): fixity events and the preservation read.**
Migration 00147 adds a fixed cutoff and `federation_origin_fixity_work`:
the trigger on `asset_preservation_events` writes, with each local
`fixity-check` of an `original` after the cutoff, one obligation for each
peer then eligible (enabled, connected, unblocked, both profiles, a live
peer-wide original share, and an announcement listing those bytes
delivered strictly before the check), keeping that authority; nothing is
added later. `assetsend.FixityWork` (run by `FixityWorkRunner`) records
one `aa:Provenance` per obligation or declines it, as the transfer work
does, and the delivery worker builds the `fixity-check` event at send
with every check again (the pinned announcement still delivered at
exactly its recorded instant, strictly before the check and after the
cutoff, and, since the event names no version and the peer binds it to
its current record, the transfer event's own rule: the asset's current
original and the highest announcement delivered to the peer list the
checked bytes; a newer original or an incompatible newer announcement
refuses the stale event and keeps the local check): `contentUri` the checked bytes, no version,
`outcomeDetail` one fixed sentence per outcome reason, this instance's
actor as the executing program, nothing else of the check. The transfer
path is unchanged. On the receiver, `GET
/federation/received-assets/{id}/preservation` serves, under the detail's
rule, the origin's reported claims about that record and this instance's
own file states and arrival checks as two separate lists, each bounded
list the newest window of its history with its own truncation flag; a
claim changes nothing checked here. No new token; the pages remain.

**Eighth slice (2026-12-23): the pages.** The web app shows what the
earlier slices serve, through the reviewed routes only; no route, type or
rule changed. The received-asset page lists `current_fields` as the
server gives them, under the local labels and option labels (every value
as text, `false` and `0` included), never a claim, and links field
administrators to the claims review. On request it reads the preservation
history and shows "Reported by origin" and "Checked here" as two groups,
each with its own empty state and its own truncation notice, bound to the
read that showed the record. The claims review (`/admin/federation/received/{id}/field-claims`)
shows each claim's verdict, whose finding it is (the origin's claim, the
approval or the local field), whether readers see it, and the exact
current decision for the origin peer and code. The peer mappings page
(`/admin/fields/federation-mappings`, beside the import history) lists a
peer's decisions by code with their history and revokes the current
active one by its id. An approval is given only from an adopted receipt
item, on the schema exchange page (with the definition the preview
showed) or in the import history (with the reviewed definition supplied
again), after the operator chooses the peer, sees the current decision
sent as `expected` and confirms; the request is frozen and resent
unchanged after a lost answer, as the import's apply is. The field detail
page shows and changes the outgoing opt-in. A browser gate
(`scripts/dogfood/run-received-preservation-fields.sh`) drives these
pages on a disposable stack. The token was still not advertised then.

**Ninth slice (2026-12-23): negotiation.** `peer.CapAssetFields1` is in
`peer.KnownCapabilities`, after `asset-metadata-1`, with a dispatch
purpose, so the normal handshake negotiates `asset-fields-1` with a peer
that advertises it and stores the intersection on both sides; nothing is
forced into a stored set. Every sender and receiver decision still checks
all four stored tokens (§19.1). A pairing made before both sides advertised
it gains it only by negotiating again (spec §16.2), and the stored set
gaining all four queues the asset's current snapshot for that peer
(migration 00145's `federation_fields_peer_carryable`). A pairing whose
set lacks the token, or one of its three prerequisites, is sent no
`aa:fields` and refuses one, while its archival behaviour (announcements,
original transfer, descriptive metadata) is unchanged. The two-instance
gates now pair from the normal set alone and show this both ways
(`TestTwoStack_AssetFields_SenderToReceiver`,
`TestTwoStack_AssetFields_Renegotiation`). No route, member, migration or
rule changed.

What stays open is listed in "Integration scope" at the end.

## Context

#1577 delivered the descriptive baseline (title, description, rights URI,
required statement) and the provenance of completed transfers. #1776 asks
for the rest of v0.12.0's archival exchange: optional custom field values,
and preservation history beyond transfer records. Four things already
exist, and this design is built on them rather than beside them.

1. **Reviewed schemas (#1576, ADR 0083).** An operator exports a selection
   of active fields as `aa-field-schema/1`, and another operator previews
   and applies it with one explicit decision per code. The apply writes a
   receipt: one item per code, with its decision, its outcome (`created`,
   `matched`, `kept_local` or `skipped`), the local field id and the
   `sha256:` digest of the incoming portable field. Only `created` and
   `matched` mean this server holds the incoming shape. The preview
   document itself is erased after the apply, so a receipt keeps the
   digest of what was reviewed, not the definition. A receipt's source
   label and URI are untrusted notes, never a peer identity.
2. **The descriptive profile (#1577, spec §18).** `asset-metadata-1`
   carries a complete four-claim snapshot on an origin-owned asset
   `Update`, ordered by signed `published` then activity URI, captured
   under an explicit source policy (the peer is not a local identity and
   inherits no capability), re-checked at every delivery, and kept on the
   receiver as untrusted claims beside the immutable original record. It
   imports nothing into the receiver's fields, values or permissions.
3. **Local fixity history (#1598, ADR 0101).** `asset_preservation_events`
   (migration 00083) records this instance's own fixity checks of its own
   assets, one append-only row per (sweep run, asset, object, variant,
   generation, reason). Its CHECK constraints admit only `source = 'local'`
   and `event_type = 'fixity-check'`. Each row has a closed outcome reason:
   `digest_match` (success), `no_recorded_digest` (warning),
   `checksum_mismatch`, `size_mismatch`, `missing_object` and `read_error`
   (failure). It holds a content address and a variant name, never a
   storage path, and never an error's text.
4. **The completed-transfer claims path (#1577).** The origin records a
   PREMIS `transfer` when its CAS route finished writing an original to a
   peer (migration 00135), and an obligation (00136) makes it send one
   `aa:Provenance` (spec §17.4) under `archival-1` and
   `original-transfer-1`, only while the asset is live, public or team,
   owned by the announcing actor, shared peer-wide with its original and
   announced to that peer with those bytes. The event id is the asset's
   object URI, then `/events/`, then the event row's id. No version
   is named, because the same bytes can stand in several versions. The
   receiver keeps an accepted event as one immutable row of
   `federation_received_asset_provenance` (00134), the peer's claim,
   associated with the exact received record and, when it names bytes,
   the file with them. It never changes a record, a file, a grant, the
   receiver's own arrival ledger (`federation_transfer_events`, 00089) or
   its local history. Those rows are not shown on any API or page yet.

## Decision

### 1. A mapping is an explicit approval, bound to what was reviewed

A custom value from a peer is identified by three things the peer
declares with it: the field's **code**, its **type**, and the **schema
digest**, which is the `sha256:` digest of the field's portable
`aa-field-schema/1` projection. That is the digest a #1576 receipt
already records for an incoming field (`PortableFieldDigest`), so the
review and the wire use one definition of "the same field". Option values
are identified by their option **codes** (the stored `value` slugs), never
by labels or positions.

An approval is a separate, explicit operator act, per peer and per code.
It binds:

- the reviewed source definition (the full portable field), with its
  digest as recorded when the approval was given;
- the local definition it maps onto, by id;
- the peer, by its stored peer id.

An approval can be given only from a receipt item whose outcome is
`created` or `matched`, for exactly the source definition whose digest the
item recorded (`ApprovalFromReceiptItem`). The receipt proves what was
reviewed. It does not say which peer it came from, so binding the approval
to a peer is the operator's own explicit decision. An import alone
approves nothing, for any peer. A `kept_local` or `skipped` item can never
become an approval, which is how ADR 0083's "explicit decision for code,
type and option conflicts" carries over to values: a conflict has no
approval until the definitions are made to agree and reviewed again.

**Recorded approvals (third slice).** `federation_field_mapping_approvals`
(migration 00143) keeps one row per decision:
- **What it binds:** the stored peer id, the field code, the local
  definition id, the reviewed source definition as its exact bytes with
  their `PortableFieldDigest` (a CHECK binds the two), the receipt item
  (receipt id and ordinal), and who approved it and when.
- **One chain per peer and code:** each approval records the decision it
  followed (`predecessor_id`: the approval it replaced, or the revoked
  approval after which the operator approved again; none for the first).
  Each decision has at most one successor, each scope one first decision,
  and a predecessor is always in the same scope, all enforced by keys. The
  scope's current decision is the one nothing follows; state is never
  ordered by time or by id. At most one approval is `active`. An approval
  ends exactly once, as `revoked` or `replaced`, with who and when; a
  trigger keeps every other column, and every ended row, unchanged.
  History is kept.
- **No rebinding:** a removed peer takes its approvals with it (a peer
  paired again has a new id), and so does a deleted local definition (one
  created again under the code has a new id, which the classifier also
  refuses). The receipt item an approval cites cannot be removed while the
  approval exists.

The operator API is `GET` and `POST /fields/federation-mappings`, `GET
/fields/federation-mappings/{approval_id}` and `POST
.../{approval_id}/revoke`, raw routes like the schema import:
`fields.admin` or `system.admin` before any input is read, capped bodies
and strict decoding. Approve takes the peer, the receipt, the code and the
full source definition, and in one transaction, under a per-peer-and-code
lock:
1. checks that the peer is stored;
2. checks that the receipt has one item for the code, adopted (`created`
   or `matched`), with the digest of the supplied definition;
3. checks that `ClassifyFieldValueSource` finds the current local
   definition compatible;
4. then records the approval.

Every approve names, in `expected`, the decision the operator saw as
current: `none` (nothing was ever decided), the exact `active` approval it
replaces, or the exact `revoked` approval after which the operator
deliberately approves again. Any other current state is 409
`approval_changed` with nothing changed, so a delayed first request
cannot act after a revocation, a delayed replacement cannot revive an
approval revoked since, and a delayed reapproval cannot act after a newer
decision. The same request again is answered from the approval in force,
with nothing written, only while that approval is current and follows the
very decision the request names. A repeated revoke is answered the same
way only while the revoked approval is still the latest decision.
Revoking a replaced approval is refused, so a stale action never ends a
newer decision. (Corrected 2026-12-22: the first version took a
`replaces` id that was null after a revocation, so a delayed first
request could approve again; `expected` replaces it, before anything
shipped.) Each recorded decision writes one
audit event after commit (`metadata.field_mapping.approved` or
`metadata.field_mapping.revoked`); a replay writes none.

### 2. Compatibility is a pure check that fails closed

`ClassifyFieldValueSource` takes one declaration, the approvals supplied
for its (peer, code) and the local definition with that code. It returns
`compatible` or exactly one reason, checked in this order:

| step | reason | when |
|---|---|---|
| 1 | `source_invalid` | the code is not a field code, the type is not a field type, or the digest is not `sha256:` and 64 lower-case hex digits |
| 1 | `type_not_interoperable` | the type is `reference` (it names local records) or `rich_text` (it needs its own sanitisation contract, ADR 0085) |
| 2 | `not_approved` | no approval |
| 2 | `approval_invalid` | an approval for another code, with no local id, whose recorded digest is not that of the definition it carries, or whose definition is not an asset field of an interoperable type with a well-formed vocabulary |
| 2 | `approval_conflict` | two different approvals for the code (exact duplicates fold) |
| 3 | `approval_stale` | the declared digest is not the approved one |
| 3 | `source_contradiction` | the declared type is not the type of the approved definition the digest names |
| 4 | `local_missing` | no local definition has the code |
| 4 | `approval_stale` | the supplied local row's id or code is not the approval's (the field was deleted and created again, or the row was looked up some other way); callers still look the row up by the declared code |
| 4 | `local_retired` | the local definition is deprecated or archived |
| 4 | `local_mirrored` | the local definition is a view onto an assets column |
| 4 | `local_unreadable` | its stored data does not decode |
| 5 | `type_mismatch`, `subject_mismatch` | the local type or subject kind differs from the approved source |
| 5 | `option_mismatch` | an approved source term is missing locally (renamed, retired or removed) or has another parent |
| 5 | `pattern_mismatch` | the local `regexp_filter` differs from the approved source's |

The first profile carries values of `text`, `longtext`, `number`,
`boolean`, `date`, `datetime`, `select`, `multi_select` and `tree` fields.

What it does **not** compare is deliberate. Everything ADR 0083 §2 keeps
local stays local: ids, `applies_to`, capabilities, `read_only`,
extraction, defaults and team overrides, aliases, retired terms, and the
origin server id. Differences in presentation (label, description, group,
order, card and search hints, tab, condition) and active terms only the
local vocabulary has are the local server's own: they are reported to the
operator as portable differences and leave the verdict compatible, because
they change nothing about what a source value means. A value naming a term
the approved source did not have is unmapped
(`UnmappedOptionCodes`), and an open vocabulary does not add it.

**The verdict comes first, for every value.** A caller uses a value only
when the verdict is compatible, whatever the field's type and whether or
not the value names option codes. `UnmappedOptionCodes` is a diagnostic for
vocabulary values on top of that, never a substitute for it: a value that
names no option code (text, a number, a date, an empty selection) gets an
empty list under any verdict, so an empty list says nothing about whether
the value may be used.

The classifier confers no permission and imports nothing. A compatible
verdict says only that the value would mean the same thing here. Whether
anyone may see it is decided separately, on every read (§5).

### 3. A mismatch or a changed definition is never silent

- **The source changes** (any portable member, a renamed or added option
  code included): its digest changes and every approval for the old
  digest is stale. Values declared with the new digest are unmapped until
  an operator previews and applies the new definition, which writes a new
  receipt, and gives a new approval from it. There is no partial or
  automatic re-approval.
- **The local definition changes** in a way that changes a value's
  meaning (a term retired, renamed or moved, a pattern, a deletion and
  re-creation): the verdict becomes incompatible at once, because it is
  computed when a value is shown, from the current approval and the
  current definition, not stored as a fact at receipt. A local change of
  presentation does not.
- **An unmapped value is kept, not refused.** A well-formed value whose
  declaration is not compatible is kept with its delivery as an unmapped
  claim. It is shown on no ordinary surface: not the record page, not the
  API's current values, not search, not IIIF. Field administrators see it,
  with its reason, in a review list. A later approval maps kept claims
  without a redelivery, and a later incompatibility unmaps them. A
  malformed member (§4) is refused whole, never kept in part.
- **Provenance stays the sender's.** Each kept value records the peer,
  the activity, its signed `published` time, the declared code, type and
  digest, and the approval it was shown under. It never becomes a local
  value: nothing is written to `asset_field_value` or its history, and a
  received value is never an input to a local default, extraction,
  condition or workflow decision.

### 4. The wire: a separate token and a complete snapshot (spec §19)

- A new token, **`asset-fields-1`**, in effect only together with
  `asset-metadata-1`, `archival-1` and `original-transfer-1`. Neither
  `asset-metadata-1` nor any earlier profile changes.
- One new member, `aa:fields`, only on an origin-owned asset `Update`,
  beside the existing `aa:asset` companion under the rules §18.1 gives it,
  and **never beside `aa:metadata`**. A descriptive snapshot and a
  custom-value snapshot travel in separate Updates, so each keeps its own
  identity and ordering, and `asset-metadata-1`'s member set stays exactly
  as frozen. Each follows the identity, ordering, before-version hold,
  tombstone, version and activity conflict rules of spec §18.4.
- **A complete snapshot** of the asset's shareable custom values: an
  object with one key, `fields`, an array of at most 64 entries sorted
  strictly by code. Each entry has exactly `code`, `type`, `schema` (the
  digest) and `value`. A field with no entry has no shared value, an empty
  array clears them all, and a `null` value is refused, so a clear has one
  spelling.
- **One representation per type** (spec §19.3), chosen to match the stored
  values: text kept exactly; a number as a finite double; a boolean as
  `true` or `false`; a date as the UTC calendar date `YYYY-MM-DD`, as the
  web client already shows a date field; a datetime in UTC with `Z` and at
  most six fraction digits, with no trailing zero; `select` and `tree` as
  one option code (a tree node's own code, as stored, never a path); and
  `multi_select` as 1 to 64 codes sorted in byte order. Anything else,
  nested data included, is refused, never coerced.
- **The digest has a written byte form** (spec §19.2): the field's element
  bytes in an `aa-field-schema/1` document, with every member and escape
  spelled out, so another implementation can reproduce it. The schema
  import receipt writer and the classifier share one function for it,
  `PortableFieldDigest`.
- **Disabled until it is complete.** The member context has a switch,
  `AssetFields`, that is false by default, so a context that does not
  apply the profile refuses the member with `profile_not_negotiated`
  whatever a peer negotiated. The runtime receiver sets it once its
  storage exists (sixth slice), and the token is advertised only once the
  sender, the storage and the approvals all exist (ninth slice).

### 5. Visibility: filtered before the wire, checked again on every read

**Sender.** The peer is not a local identity, exactly as in spec §18.3.
A field's values leave this instance only when all of these hold at
capture and again at every delivery:

- the field is explicitly marked shareable with peers by an operator (a
  new local, non-exported setting; the default is not shared);
- it is active, not mirrored, applicable to the asset, of an
  interoperable type, and has **no** `read_capability`;
- the asset is local, live, `public` or `team`, owned, and shared
  peer-wide with its original under a live grant to that peer, which has
  all four tokens.

Restricted, embargoed, private, local-only and capability-gated values
therefore never reach the wire. A withheld value is absent from the
snapshot; why it was withheld is recorded only locally. A later
restriction refuses an already captured snapshot that still names the
value, and the next obligation captures one without it.

**Recorded opt-ins (fourth slice).** `federation_field_value_sharing`
(migration 00144) holds one row per opted-in definition; no row is the
default, not shared, for every definition that exists or is created
later. It is a table of its own, not a `field_definition` column, so the
portable projection, an export, an import and `PortableFieldDigest`
cannot see it. A definition deleted and created again under its code is
a new id with no opt-in. The operator API is `GET
/fields/federation-sharing` (the opted-in fields, paged by code) and `GET`
and `PUT /fields/federation-sharing/{field_id}` (`{"shared": true}` or
`false`), raw routes like the mapping approvals: `fields.admin` or
`system.admin` before any input is read, a 1,024-byte body decoded
strictly. Opting in a definition whose values can never travel (a
`reference` or `rich_text` field, a collection field, a mirrored field, a
code over 128 bytes, or stored data that does not decode) is refused with
nothing changed; a retired or gated field may be opted in and stays
withheld while it is so. Opting out is always accepted. A change writes
one audit event after commit (`metadata.field_sharing.enabled` or
`.disabled`). The setting is shown and changed on each field's detail
page (eighth slice).

An opt-in is never enough by itself. `metadata.DeclarePeerSharedField` is
the definition half of the policy above, applied to every opted-in
definition at capture and again at re-check: an active, unmirrored asset
field of a carried type that applies to the asset's type and that
`auth.FieldValueReadable` admits for no identity (no `read_capability`),
which every value read path already uses. It declares the field by code,
type and the `PortableFieldDigest` of its export projection: the digest a
schema import receipt records for that definition, so a change of any
portable member, a label included, changes it.

**Capture and re-check (fourth slice).** `assetsend.CaptureAssetFields`
reads, for one asset and one named peer, the asset (local, not deleted,
owned, public or team), the peer (enabled, connected, not blocked, its
stored intersection an array holding all four tokens), the oldest live,
peer-wide original-file share of the asset to it, and every opted-in
definition with the asset's stored value. An asset, peer or grant that
does not qualify refuses the capture with a closed reason; a field that
does not qualify is left out, counted by reason only, never named. Values
come from the one column their type stores, exactly, with vocabulary
values by their stored codes, which must be active terms of the
projection. Three outcomes are kept apart:
- **Malformed** (a value row that contradicts its field's type, a
  definition that does not decode, an intersection that is not an array,
  a read error): the capture fails and nothing is captured.
- **Unrepresentable** (a well-formed value of an eligible field that the
  wire cannot carry: over its bound, a control character, a retired or
  unknown term, a repeated term, more than 64 terms, a non-finite number,
  a date outside years 0000 to 9999): left out, with its code and a
  bounded reason recorded locally; never cut or coerced.
- **Over the member bounds** (more than 64 entries or 65,536 bytes): the
  snapshot is cleared whole with the reason `member_over_limit` for each
  field, as `aa:metadata` clears a snapshot that cannot be sent whole.

The member is the shared codec's canonical encoding, sorted by code. An
empty snapshot, `{"fields":[]}`, is a deliberate clear, distinct from a
refusal. The record keeps the member as its exact bytes, the asset, the
peer, the grant (share id and granting activity), the owner and the tier,
and the local definition id of each entry.

`Source.AssetFieldsMember` returns the recorded member byte for byte, or
refuses it whole; it never captures again, substitutes a value or drops
an entry. It requires the record to be for that asset and peer, the asset
still live on the recorded owner and tier, the peer still qualifying, the
recorded grant itself still live (a newer grant, even to the same peer,
does not reauthorize an older capture), and each entry's recorded
definition still opted in and eligible with the recorded code, type and
digest. An empty member is checked for its asset, peer and grant all the
same.

**The calling contract.** The authority, the opt-ins, the definitions and
the values must be one snapshot, so the capture requires a REPEATABLE
READ or SERIALIZABLE transaction and refuses any other; a caller that
records the result in that transaction should also hold the asset row.
The re-check opens its own REPEATABLE READ, READ ONLY transaction, which
is its linearization point: a restriction committed before it refuses the
delivery, one committed after is seen by the next attempt. Neither
writes anything.

**Receiver.** A kept value is shown on the record page, in the API and in
the record's IIIF manifest only when the record is viewable by that caller
under its own rule (ADR 0104), its bound version is held as `public` and
verified, the declaration is compatible now, and the local definition's
own read capability allows the caller. The local server's permissions and
workflow authority stay its own: no received value, approval or schema
grants, widens or narrows anything.

### 6. Preservation events: the first allowlist is the origin's own fixity checks

For v0.12.0 one event type travels beyond `transfer`: **`fixity-check`**,
from the origin's own `asset_preservation_events`, under the existing
`archival-1` `aa:Provenance` of spec §17.4. That shape already allows it,
and a v0.12.0 receiver already keeps all eight event types as claims, so no
new token is needed.

- **Which events.** Only events about the `original` variant of an asset
  announced to the peer, whose content address is a file of that peer's
  delivered announcement, recorded after that announcement was delivered.
  Derived variants never travel (ADR 0103). Earlier history is not
  backfilled. All three outcomes may travel.
- **The source revision.** The bytes are the revision: `contentUri` is
  the `cas://` address of the checked original. The event `id` names one
  immutable local row (the asset's object URI, `/events/`, the row id),
  so it is stable across every attempt. No version is named, for the
  reason the transfer event gives. The sweep run, the generation and the
  recorded digest stay local.
- **What it says.** `dateTime` is when the check was made, `outcome` is
  the row's, and `outcomeDetail` is one fixed sentence per outcome
  reason, never a path, an error's text or a software version unless the
  operator chose to send it (ADR 0101). The one agent is this instance's
  actor as the executing program.
- **Eligibility** is the transfer event's, unchanged: live asset, owner
  and actor, tier, both profiles, live peer-wide original share, and the
  delivered announcement with those bytes, checked again at each attempt.

**Claims and checks stay apart.** On the receiver a fixity-check from a
peer is one more row of `federation_received_asset_provenance`, labelled
as reported by that origin. A check this instance actually made (its
arrival check in `federation_transfer_events`, or its own sweeps of its own
assets in `asset_preservation_events`) is labelled as checked here. A
claim never sets, clears or improves a local fixity status, and a failure
claim does not make a held file unreadable. Showing both is a later slice;
a backend read of both, kept apart, exists since the seventh slice
(`getReceivedAssetPreservation`); no page shows it yet.

### 7. Correction, removal, retries and older peers

- **Values.** A correction is a new complete snapshot with a later signed
  `published` time; delivery order cannot restore an older one. Removing a
  value is a snapshot without its entry. A retry resends the same activity
  with the same bytes; a duplicate has no effect, and the same id with
  another payload is `activity_conflict`. A peer without the token
  receives no custom values: a sender never strips the member from an
  existing activity and never falls back to sending live values. Removing
  the token on renegotiation stops new deliveries and admission and erases
  nothing.
- **Events.** An event is never edited or withdrawn on the wire; PREMIS
  has no retraction. A correction is a later check. A retry resends the
  same event id and bytes, and the receiver's one row per (peer, activity)
  and per (peer, event id) makes it a duplicate. A tombstone stops new
  events. Kept claims go with their received record. A peer without
  `archival-1` and `original-transfer-1` receives no events, and an
  instance older than v0.12.0 cannot pair with this one at all.

### 8. Verification later slices must show

Each surface is checked on its own, for a matching peer and for an
incompatible one, in both directions: the record page, the received-asset
API and the IIIF manifest each show only compatible, permitted values, and
each shows nothing from an unmapped, stale, restricted or capability-gated
source. The gates also cover private and missing values, a source and a
local definition change, an approval removed, a replay, a same-id
conflict, out-of-order delivery and malformed members, as spec §18.6 does
for the baseline.

## Integration scope (later slices)

This slice could not touch any other path, so these remain:

1. **One digest function.** Done (second slice): the receipt writer calls
   `PortableFieldDigest`, and spec §19.2 pins its byte form.
2. **Approvals.** Done (third slice): migration 00143 and the operator
   API. The page beside the import history: done (eighth slice). Still
   open: the audit event names in the audit package and
   `docs/observability/audit-events.md` (they are constants in
   `metadata` for now).
3. **Spec and validator.** Done (second slice): spec §19, the strict
   parser and placement check, and conformance vectors. The inbox's own
   `fields_invalid` status and the runtime switch: done (sixth slice).
4. **Sender.** Done (fourth and fifth slices): the opt-in and its API,
   the capture for one named peer, the re-check, the work ledger and its
   producers (migration 00145), the Update recorder with its ordering and
   the hold until a sealed version is announced and the `aa:Share` is
   delivered, fan-out per peer, and the outbox delivery calling the
   re-check. The settings page: done (eighth slice, on the field detail
   page).
5. **Receiver.** Done (sixth slice): kept claims per revision, the
   classifier at projection, the review read, and the API and IIIF
   projection. The record page and the review page: done (eighth
   slice).
6. **Fixity events.** Done (seventh slice): the obligation for local
   `fixity-check` rows next to the transfer one, its sender, and the
   separated read of claims and local checks. Their labelled display:
   done (eighth slice).
7. **Gates and advertisement.** Done (ninth slice): the token is
   advertised, and the two-instance gates pair through the normal
   handshake, negotiate again, and cover the record page's API, IIIF, an
   approval, a revoke, an incompatible local change and a missing token or
   prerequisite. Still open: the hosted release gates of the release-prep
   PR (`docs/operator/federation-release-verification.md`).

## Consequences

- No custom value leaves an instance unless an operator chose to share
  its field, and none is shown on a receiver unless an operator approved
  its mapping and the local definition still agrees.
- Schema exchange stays operator-initiated (ADR 0083). Values never carry
  a definition, and the receiver never adopts one from them.
- A field whose definitions drift between two peers goes quiet, visibly:
  the values are kept, the reason is shown to administrators, and nothing
  wrong is displayed.
- Preservation history gains the origin's fixity checks without a new
  table or token, and without blurring whose check is whose.

## Alternatives considered

- **Map by code alone, or by code and type.** Rejected: ADR 0083 §3 makes
  a collision the normal case, and two peers' `select` fields with the
  same code can have different terms.
- **Carry the definition with every value and adopt it.** Rejected: that
  is automatic schema propagation, which ADR 0083 leaves to its own trust
  model.
- **Write received values into local field values.** Rejected: it would
  hand a peer the receiver's search, defaults, conditions and workflow,
  and erase the line between claims and local data.
- **A new table for remote fixity.** Rejected: 00134 already keeps every
  event type as the peer's claim.

## References

- ADR 0083 and its amendments (#1576, #1577), ADR 0101 (#1598).
- Spec v1 §17.4 (events), §17.6 (fixity on arrival), §18 (`asset-metadata-1`).
- Migrations 00083, 00089, 00134, 00135, 00136, 00143 and 00144.
- `app/internal/metadata/federation_values.go`,
  `federation_field_mapping_approvals.go`,
  `federation_field_value_sharing.go` and
  `app/internal/federation/assetsend/asset_fields.go`, with their tests.
