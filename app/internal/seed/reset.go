// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Content reset for `aa seed --reset` (#566, #568, #569).
//
// # The bug class this file exists to close
//
// Reset clears the seeded content tables so a re-seed starts from a
// clean slate. It does that with TRUNCATE ... CASCADE, and CASCADE
// only follows FOREIGN KEYS. A POLYMORPHIC table — one that names its
// target as a (kind, id) PAIR — cannot have a foreign key on the id
// column by construction, because the id means a different table
// depending on the kind. So:
//
//   - TRUNCATE ... CASCADE never reaches it, and
//   - the row-level triggers that sweep a deleted row's dependants
//     (social_sweep_after_post_delete, acl_sweep_after_team_delete, …)
//     do NOT fire for TRUNCATE, which is statement-level.
//
// Its rows therefore SURVIVE the reset while their targets are wiped,
// and become orphans pointing at ids that no longer exist. `likes` was
// exactly this (#566/#568, ~82 orphans + a ~3.5k like_count
// undercount). This file generalises the fix so the NEXT polymorphic
// table cannot silently inherit the bug.
//
// # The policy (#569)
//
// EXPLICIT REGISTRY + DERIVED ENFORCEMENT + SWEEP-NOT-TRUNCATE.
//
//  1. Every polymorphic column in the schema is CLASSIFIED, by hand,
//     in polymorphicRefs / nonReferenceKindColumns below. Classifying
//     cannot be derived: whether an orphan should be deleted is a
//     judgement call (storage_pins must be left alone — see its
//     entry), so a purely information_schema-driven reset would make
//     the WRONG call as often as the right one.
//
//  2. DETECTION is derived, which is the half a hand-maintained list
//     gets wrong. TestPolymorphicRegistry_CoversSchema queries
//     information_schema for every text `…kind` / `…type` column on a
//     base table and fails if one is not classified here. A future
//     polymorphic table therefore fails CI with "classify me" instead
//     of silently orphaning rows. (Deriving detection from a NAMING
//     convention alone is not enough either — activities pairs
//     object_kind with object_local_id, not object_id — so the
//     registry names the id column explicitly.)
//
//  3. Cleanup is a SWEEP, not a truncate: delete the rows whose
//     (kind, id) no longer RESOLVES. Naming another table in the
//     TRUNCATE list (what #568 did for likes) is the blunt version of
//     this and is wrong for tables that also hold rows about content
//     the reset deliberately keeps — a scheduled_action against the
//     bootstrap admin must survive a content reset, an identical row
//     against a wiped asset must not. The sweep predicate is also
//     EXACTLY the assertion the test makes afterwards, so the reset
//     cannot leave behind an orphan the invariant test would catch.
//
// Kinds that are not in a ref's Targets map are LEFT ALONE by design:
// notifications.target_kind can be "license", which is an external
// identifier with no local table, and deleting rows we cannot resolve
// would be a guess.
//
// # field_definition: the same policy, applied to the table that named
// it and then broke it (#812)
//
// field_definition was in the TRUNCATE list. It is exactly the shape
// point 3 above warns about — a table holding BOTH rows the reset must
// keep (the nine definitions the migrations ship: title, description,
// credit, copyright, capture_date, keywords, country, pixel_width,
// pixel_height) and rows it should remove (the studio fields
// seed/profiles/dataset.field_definitions.json adds). Truncating it
// deleted the shipped catalogue on every dev, CI and demo instance and
// installed the seed's instead, so production ran one field catalogue
// and every instance we tested ran a different one, neither a subset of
// the other. That is the unreal-fixture class inverted: not a fixture
// production cannot reach, but a production state no test ever built.
//
// So field_definition is SWEPT, against the same registry/derived-
// enforcement pattern: db.ShippedFieldCodes names the shipped codes by
// hand (classification is a judgement call — see the discussion of
// rejected heuristics in app/internal/db/shippedfields.go) and
// TestShippedFieldCatalogue_MatchesMigrations reads the codes a fresh
// migration run actually produces and fails if the two disagree. A
// future migration that ships a definition without registering it gets
// a "classify me" CI failure instead of a row this reset silently
// deletes.
//
// The registry lives in internal/db, not here, because the migrations
// are its authority: the reset DEFERS to what the migrations ship, it
// does not decide it.

package seed

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/db"
)

// polyTarget is the table + primary-key column a single kind value
// resolves to. Comparison is done as text on both sides so a uuid
// target, a bigint target and a text id column all work through one
// code path (and a malformed id string can never raise a cast error
// mid-reset).
type polyTarget struct {
	Table  string // quoted where Postgres needs it, e.g. `"user"`
	Column string
}

// polymorphicRef is one (kind, id) column pair, with the decision of
// what a reset should do about it.
type polymorphicRef struct {
	Table      string
	KindColumn string
	IDColumn   string

	// Targets maps a kind VALUE to the row it names. A kind not
	// present here is deliberately unresolvable and its rows are
	// never swept — see Reason.
	Targets map[string]polyTarget

	// Sweep false means "this table keeps its rows even when they
	// dangle". Reason is mandatory either way: for Sweep it records
	// why the rows are seed-scoped, for a keep it records why the
	// orphan is acceptable, so the next reader does not "fix" it.
	Sweep  bool
	Reason string
}

// polymorphicRefs is the classified set. Adding a polymorphic table
// without adding it here fails TestPolymorphicRegistry_CoversSchema.
var polymorphicRefs = []polymorphicRef{
	{
		// Seeded content in its own right (applyComments /
		// applyPostComments) and already named in the TRUNCATE below;
		// the sweep is a backstop for comments on anything the
		// truncate list ever stops covering.
		Table: "comments", KindColumn: "target_kind", IDColumn: "target_id",
		Targets: map[string]polyTarget{
			"post":       {"posts", "id"},
			"asset":      {"assets", "id"},
			"collection": {"collections", "id"},
		},
		Sweep:  true,
		Reason: "seeded content; a comment on a wiped post is unreachable",
	},
	{
		// The original bug (#566/#568). Seeded by applyLikes.
		Table: "likes", KindColumn: "target_kind", IDColumn: "target_id",
		Targets: map[string]polyTarget{
			"post":    {"posts", "id"},
			"asset":   {"assets", "id"},
			"comment": {"comments", "id"},
		},
		Sweep:  true,
		Reason: "seeded content; surviving likes orphan AND undercount like_count on re-seed",
	},
	{
		// #1572: the per-activity record of an inbound remote Like
		// (migration 00078). peer_id has an FK (it cascades with its
		// peer, and peers survive this reset), but the target has none,
		// so the TRUNCATE of posts/assets/comments never reaches it. The
		// record follows its aggregate `likes` row, which this reset
		// wipes with the target: a surviving record would claim a live
		// like with no like row behind it, and bind a reused target id.
		// A tombstone (an Undo whose Like never arrived) has NULL
		// target_kind, matches no Targets key, and is never swept: it
		// is scoped to its peer and stays until that peer goes.
		Table: "federation_remote_likes", KindColumn: "target_kind", IDColumn: "target_id",
		Targets: map[string]polyTarget{
			"post":    {"posts", "id"},
			"asset":   {"assets", "id"},
			"comment": {"comments", "id"},
		},
		Sweep:  true,
		Reason: "per-activity record of a remote like; follows its likes row, which is wiped with the target. NULL-target tombstones are peer-scoped and kept",
	},
	{
		// Seeded by applyFeatured, and NOT covered before this change:
		// featured_items' only FK is team_id, so placements survived
		// every reset. Reproduced as a live orphan when a reset swaps
		// datasets (a site_a collection stayed on the public rail
		// after site_b was seeded).
		Table: "featured_items", KindColumn: "subject_kind", IDColumn: "subject_id",
		Targets: map[string]polyTarget{
			"asset":      {"assets", "id"},
			"collection": {"collections", "id"},
		},
		Sweep:  true,
		Reason: "seeded content (applyFeatured); an orphan placement is a broken landing-page tile",
	},
	{
		// #569's first named table. Notifications are DERIVED from
		// content activity ("X commented on your post"): once the post
		// is gone the card cannot render and its deep link 404s, so a
		// dangling notification has no standalone value. Swept rather
		// than truncated so a notification about something the reset
		// keeps (the bootstrap admin) survives.
		//
		// "license" is intentionally absent from Targets: license
		// notifications carry an external licence identifier with no
		// local table, so they are unresolvable, not orphaned.
		Table: "notifications", KindColumn: "target_kind", IDColumn: "target_id",
		Targets: map[string]polyTarget{
			"post":       {"posts", "id"},
			"comment":    {"comments", "id"},
			"asset":      {"assets", "id"},
			"collection": {"collections", "id"},
			"user":       {`"user"`, "ref"},
			"request":    {"resource_request", "id"},
		},
		Sweep:  true,
		Reason: "derived from content activity; unrenderable once the target is wiped",
	},
	{
		// #569's second named table. The issue guessed "operator
		// config, leave it" — on reading it, that is not what this
		// table is. A scheduled_action is a PENDING OPERATION queued
		// against one specific target id (restrict/delete/change_state
		// on an asset, post, collection or user). It is far closer to
		// `jobs` (which this reset already prunes) than to
		// system_config, and a state='pending' row against a truncated
		// asset can only fail or no-op forever.
		//
		// The operator-config worry is real but is answered by the
		// SWEEP, not by an exemption: an action scheduled against the
		// bootstrap admin — or any user/asset the reset keeps — still
		// resolves and is left untouched. Only the ones whose target
		// the reset just deleted go.
		Table: "scheduled_actions", KindColumn: "target_kind", IDColumn: "target_id",
		Targets: map[string]polyTarget{
			"asset":      {"assets", "id"},
			"post":       {"posts", "id"},
			"collection": {"collections", "id"},
			"user":       {`"user"`, "ref"},
		},
		Sweep:  true,
		Reason: "pending operation against one content id; unrunnable once the target is wiped",
	},
	{
		// A resource_request names its target with no foreign key —
		// the baseline never had one, and #931 turned the column
		// polymorphic (target_asset_id → target_kind + target_id) so
		// an appeal can name a post or a collection.
		//
		// THE ORPHANING PREDATES #931. `assets` has been in the
		// TRUNCATE list all along and this column has never had an FK,
		// so every reset since 1.17.E has left request rows pointing
		// at wiped asset ids. It was invisible to the completeness
		// test only because that test finds polymorphic columns by
		// their `…kind` / `…type` NAME, and until now there was no
		// kind column here to find — the exact blind spot the registry
		// comment warns about when it says a naming convention alone
		// is not enough. Adding the discriminator is what made the
		// pre-existing bug detectable.
		//
		// SWEEP, for the scheduled_actions reason: a request is a
		// pending or decided decision ABOUT one content id. Against a
		// target the reset just wiped it can never be actioned, cannot
		// render in either queue (both JOIN their target), and for an
		// appeal it is worse than inert — the row would keep the
		// owner's trash claiming an appeal is pending on something
		// that no longer exists.
		//
		// Deleting these is safe for the grants that reference them:
		// user_capability_grants.request_ref is ON DELETE SET NULL.
		Table: "resource_request", KindColumn: "target_kind", IDColumn: "target_id",
		Targets: map[string]polyTarget{
			"asset":      {"assets", "id"},
			"post":       {"posts", "id"},
			"collection": {"collections", "id"},
		},
		Sweep:  true,
		Reason: "a decision about one content id; unactionable and unrenderable once the target is wiped",
	},
	{
		// Per-resource workflow history, rendered on the asset /
		// collection page. Not seeded, but the app writes it, and with
		// the resource truncated the rows are unreachable — there is
		// no surface that can display a transition on a nonexistent
		// asset. Compliance-grade audit lives in audit_events, which
		// this reset does not touch.
		Table: "workflow_audit", KindColumn: "resource_kind", IDColumn: "resource_id",
		Targets: map[string]polyTarget{
			"asset":      {"assets", "id"},
			"collection": {"collections", "id"},
		},
		Sweep:  true,
		Reason: "per-resource history with no surface once the resource is gone; audit_events is the durable trail",
	},
	{
		// ACL grants name their PRINCIPAL polymorphically. The object
		// side is FK'd (post_acls.post_id / collection_acls
		// .collection_id), so CASCADE already empties these two when
		// posts/collections are truncated — the sweep covers the
		// principal side, which nothing else does: a grant to a
		// fictional user the reset deletes would otherwise dangle.
		Table: "post_acls", KindColumn: "principal_type", IDColumn: "principal_id",
		Targets: map[string]polyTarget{
			"user": {`"user"`, "ref"},
			"role": {"roles", "id"},
			"team": {"teams", "id"},
		},
		Sweep:  true,
		Reason: "grant to a principal the reset deleted",
	},
	{
		Table: "collection_acls", KindColumn: "principal_type", IDColumn: "principal_id",
		Targets: map[string]polyTarget{
			"user": {`"user"`, "ref"},
			"role": {"roles", "id"},
			"team": {"teams", "id"},
		},
		Sweep:  true,
		Reason: "grant to a principal the reset deleted",
	},
	{
		// asset_type_acls has no object-side FK into anything the
		// reset touches (asset_types are baseline lookups that
		// survive), so unlike the other two ACL tables NOTHING cleans
		// its principal side. The team/role sweep triggers fire on the
		// per-row `DELETE FROM teams` below, but there is no
		// equivalent for a deleted user.
		Table: "asset_type_acls", KindColumn: "principal_type", IDColumn: "principal_id",
		Targets: map[string]polyTarget{
			"user": {`"user"`, "ref"},
			"role": {"roles", "id"},
			"team": {"teams", "id"},
		},
		Sweep:  true,
		Reason: "grant to a principal the reset deleted; no trigger covers the user case",
	},

	// ── Deliberate keeps ──────────────────────────────────────────

	{
		// KEEP — the #355 exemption, and the reason this policy is a
		// registry rather than "truncate every polymorphic table for
		// symmetry". storage_pins belongs to the CONTENT-ADDRESSED
		// store, not to the content tables: it is what stops the
		// storage orphan_scan sweep from reclaiming a blob. Deleting
		// pins here would unpin every seeded blob, the sweep would be
		// free to delete the bytes, and the re-seed — which relies on
		// re-uploading the SAME hashes and deduping onto the existing
		// objects — would find them gone. That is precisely the
		// desync #355 fixed by keeping storage_objects /
		// storage_variants / storage_pins out of the truncate.
		//
		// The dangling window is bounded: seed asset ids are stable
		// (from MANIFEST.json), so a re-seed re-pins the same
		// (subject, hash) pairs and the pins resolve again.
		Table: "storage_pins", KindColumn: "pin_subject_type", IDColumn: "pin_subject_id",
		Targets: map[string]polyTarget{
			"asset": {"assets", "id"},
			// #1596: a version's pin. Released by the database itself when
			// its version goes, TRUNCATE included (migration 00084), so it
			// never dangles; the seeded asset's own "asset" pin above keeps
			// protecting the blob across a reset.
			"asset_version": {"asset_versions", "id"},
			// #1574: a complete received asset record's pin. Released by
			// the database itself when its record goes, with its peer or a
			// TRUNCATE (migration 00086), so it never dangles.
			"federation_received_asset": {"federation_received_assets", "id"},
		},
		Sweep:  false,
		Reason: "#355: pins guard blobs against the storage sweep; unpinning here lets a re-seed's dedup target be reclaimed",
	},
	{
		// KEEP — federation state. object_id names an object in the
		// SENDING PEER's namespace; resolving it against local tables
		// is a category error, and the row is a received-activity
		// transport log, not content.
		Table: "federation_inbox", KindColumn: "object_kind", IDColumn: "object_id",
		Targets: map[string]polyTarget{},
		Sweep:   false,
		Reason:  "remote object ids; inbox is a transport log, not content",
	},
	{
		// KEEP — federation state. This reset does not clear
		// federation at all (peers, activities, outbox, inbox, shares
		// all survive), because deleting an activity we have already
		// signed and delivered to a peer desyncs
		// federation_dispatch_state.last_dispatched_activity_id and
		// leaves peers holding objects we claim never existed.
		// Resetting a FEDERATING instance is a separate decision from
		// resetting seed content and is deliberately not made here.
		Table: "activities", KindColumn: "object_kind", IDColumn: "object_local_id",
		Targets: map[string]polyTarget{},
		Sweep:   false,
		Reason:  "append-only delivered-activity ledger; deleting entries desyncs peers + dispatch state",
	},
	{
		// KEEP — same family. A revoked-vs-live share is meaningful
		// history for the peer that holds the grant.
		Table: "federation_shares", KindColumn: "object_kind", IDColumn: "object_id",
		Targets: map[string]polyTarget{},
		Sweep:   false,
		Reason:  "outbound grant history held by peers; federation state is out of scope for a content reset",
	},
	{
		// KEEP (#1791): a sharing policy's object exclusion names the asset
		// or post it never covers by kind and id, with no foreign key on
		// purpose (migration 00148): it is part of the policy, federation
		// state this reset does not clear, like the shares above. An
		// exclusion whose object a reset wiped matches nothing and widens
		// nothing; the row cascades with its policy, and the policy with
		// its peer.
		Table: "federation_share_policy_exclusions", KindColumn: "object_kind", IDColumn: "object_id",
		Targets: map[string]polyTarget{},
		Sweep:   false,
		Reason:  "#1791: a sharing policy's exclusions are federation state; a dangling one matches nothing; cascades with its policy",
	},
	{
		// KEEP (#73): a local abuse report names the received post or
		// asset it is about by id, with no foreign key on purpose
		// (migration 00142): the report is moderation history for this
		// instance's administrators and outlives its target, so it must
		// not be swept when the target is gone. Its other references are
		// real foreign keys and stay in charge: a report is removed with
		// its reporter's account (ON DELETE CASCADE), and a decision
		// keeps no reference to a removed administrator (ON DELETE SET
		// NULL).
		Table: "federation_abuse_reports", KindColumn: "target_kind", IDColumn: "target_id",
		Targets: map[string]polyTarget{
			"received_post":  {"federation_received_posts", "id"},
			"received_asset": {"federation_received_assets", "id"},
		},
		Sweep:  false,
		Reason: "#73: moderation reports deliberately outlive their received target (00142); removed only with the reporter's account",
	},
}

// nonReferenceKindColumns are the text `…kind` / `…type` columns that
// are plain enums/discriminators, NOT polymorphic references. They are
// listed so the completeness test can prove every such column in the
// schema was looked at by a human, rather than skipped by a heuristic.
var nonReferenceKindColumns = map[string]string{
	"activities.activity_type":          "ActivityPub verb (Create/Follow/…)",
	"asset_alternates.content_type":     "MIME type",
	"asset_alternates.kind":             "alternate role (preview/proxy/…)",
	"asset_companions.content_type":     "MIME type",
	"audit_events.event_type":           "audit verb",
	"comments.annotation_type":          "annotation geometry (point/rect/…)",
	"extraction_failure.error_kind":     "failure classification",
	"federation_inbox.activity_type":    "ActivityPub verb",
	"field_definition.subject_kind":     "which entity TYPE the field applies to; no companion id",
	"field_definition.type":             "field data type",
	"jobs.type":                         "job name",
	"mcp_server_registration.auth_kind": "auth scheme",
	"storage_objects.content_type":      "MIME type",
	"storage_sweep_runs.kind":           "sweep mode (orphan_scan/checksum_verify)",
	"storage_variants.content_type":     "MIME type",

	// #1596: MIME types of a version's original and of its file-set
	// entries, not references.
	"asset_version_files.media_type":     "MIME type",
	"asset_versions.original_media_type": "MIME type",

	// #1598: a spec §17.4 PREMIS event token (fixity-check/…), not a
	// reference; the row's asset is a real FK with ON DELETE CASCADE, so
	// a reset reaches it.
	"asset_preservation_events.event_type": "PREMIS event type token; asset is a cascading FK",

	// #1571: the kind of the PEER's object, named by object_uri on the
	// peer's origin; there is no local id column, so nothing local to
	// orphan. The rows cascade with their peer.
	"federation_inbound_grants.object_kind": "kind of a remote object (object_uri); no local id",
	"federation_inbound_tombstones.kind":    "tombstone reason (revoked/superseded)",

	// #1574: the media type a peer declared for a received file, a claim
	// and not a reference; the row cascades with its record and peer.
	"federation_received_asset_files.declared_media_type": "declared MIME type (sender claim)",
	"federation_received_asset_files.detected_media_type": "detected MIME type (this instance's identification, #1574)",
	// #1575: the type of the activity a received asset revision came
	// with (aa:AssetVersion or Update), not a reference; the row cascades
	// with its peer.
	"federation_received_asset_revisions.activity_type": "type of the received activity (aa:AssetVersion / Update); cascades with its peer",
	// #1577: a peer's preservation event claim (spec §17.4): a PREMIS event
	// token, not a reference; the row cascades with its received record and
	// its peer.
	"federation_received_asset_provenance.event_type": "PREMIS event type token (sender claim); cascades with its received record and peer",
	// #1577: this instance's own record of a completed original transfer to
	// a peer: a PREMIS event token ('transfer'), not a reference; its asset,
	// owner, peer and share are cascading FKs.
	"federation_origin_transfer_events.event_type": "PREMIS event type token ('transfer'); asset, owner, peer and share are cascading FKs",
	// #1608 (00123, 00129): what a sealed inbox row's receipt evidence is
	// about (share / revision / retraction / comment) and the kind of a
	// sealed comment's identity ('comment'): constrained discriminators,
	// not references. Each row's inbox_id is a real FK to federation_inbox
	// with ON DELETE CASCADE, and neither names a local polymorphic row.
	"federation_inbox_sealed_post_evidence.kind":    "sealed receipt evidence type (share / revision / retraction / comment); inbox_id is a cascading FK",
	"federation_inbox_conversation_identities.kind": "sealed comment identity kind ('comment'); inbox_id is a cascading FK",
	// #1574 slice 2: the transfer and fixity event ledger. Snapshots with
	// no foreign key by design (migration 00089): kept across content
	// resets, removed only by the retention sweep.
	"federation_transfer_events.event_type":          "ledger event type (transfer / fixity-check / ingestion)",
	"federation_transfer_events.declared_media_type": "declared MIME type snapshot (sender claim)",
	// #1577: the shape of a metadata work row ('asset' or 'all'), not a
	// reference. asset_id always names an asset and has no foreign key by
	// design (migration 00099); a row whose asset is gone completes as a
	// no-op, so a content reset orphans nothing that matters.
	"federation_metadata_work.kind": "work row shape (asset / all); asset_id is always an asset, unenforced by design",
	// #1776: the shape of a fields work row ('asset', 'field' or 'all'),
	// not a reference. Each shape sets one fixed-target column, asset_id
	// (always an asset), field_id (always a field definition) or peer_id
	// (always a peer), none with a foreign key, by design (migration
	// 00145). A row whose target is gone records nothing and is deleted
	// by the processor (assetsend.FieldsWork), so a content reset orphans
	// nothing that matters.
	"federation_field_work.kind": "work row shape (asset / field / all); asset_id, field_id and peer_id are fixed targets, unenforced by design",
	// #1791: the shape of a sharing policy work row ('asset', 'post',
	// 'policy' or 'peer'), not a reference. Each shape sets one fixed-target
	// column, asset_id (always an asset), post_id (always a post),
	// policy_id (always a policy) or peer_id (always a peer), none with a
	// foreign key, by design (migration 00148). Work naming a target that
	// is gone decides nothing and is deleted by the processor
	// (policies.Processor), so a content reset orphans nothing that matters.
	"federation_policy_work.kind": "work row shape (asset / post / policy / peer); asset_id, post_id, policy_id and peer_id are fixed targets, unenforced by design",
	// #1792: what a sharing policy criterion compares ('field_value' or
	// 'workflow_state'), not a reference. field_id and state_ids name a
	// field definition and asset workflow states with no foreign key, by
	// design (migration 00149): a criterion whose field or state a reset
	// deletes suspends its policy (criterion_reference_missing) rather than
	// vanishing and widening the share. The row cascades with its policy.
	"federation_share_policy_criteria.kind": "criterion shape (field_value / workflow_state); field_id and state_ids are unenforced by design, a missing one suspends the policy",
}

// sweepStmt is one orphan-delete: the SQL plus the kind value it is
// scoped to. The kind travels as a BIND PARAMETER — every identifier in
// the SQL comes from this file's own registry, nothing from a row.
type sweepStmt struct {
	Table string
	Kind  string
	SQL   string
}

// sweepStatements renders the orphan-delete for every sweepable ref, in
// a stable order. The predicate is shared with the invariant test,
// which asserts the same NOT EXISTS finds nothing afterwards.
func sweepStatements() []sweepStmt {
	var out []sweepStmt
	for _, ref := range polymorphicRefs {
		if !ref.Sweep {
			continue
		}
		kinds := make([]string, 0, len(ref.Targets))
		for k := range ref.Targets {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		for _, kind := range kinds {
			t := ref.Targets[kind]
			out = append(out, sweepStmt{
				Table: ref.Table,
				Kind:  kind,
				SQL: fmt.Sprintf(
					`DELETE FROM %s src WHERE src.%s = $1 AND NOT EXISTS (`+
						`SELECT 1 FROM %s tgt WHERE tgt.%s::text = src.%s::text)`,
					ref.Table, ref.KindColumn, t.Table, t.Column, ref.IDColumn),
			})
		}
	}
	return out
}

// Reset clears the content tables so a re-seed starts from a clean
// slate. Baseline lookups (workflow_states, asset_types) and the
// bootstrap admin survive; every fictional user + all their content is
// removed. CASCADE handles the FK-linked dependants; the polymorphic
// sweep at the end handles the ones CASCADE structurally cannot reach.
func Reset(ctx context.Context, pool *pgxpool.Pool, adminUsername string) error {
	// storage_objects is deliberately NOT truncated (#355). The content
	// store is content-addressed and asset-independent: storage_objects
	// / storage_variants are keyed by object_hash and describe what is
	// physically on the storage volume, which a DB truncate obviously
	// does not erase. Truncating them (CASCADE also took storage_variants
	// + storage_pins) desynced the two — the blobs stayed on disk while
	// their rows vanished, and because the preview handlers skip any
	// variant whose blob already exists, a re-seed would then regenerate
	// nothing and leave the instance with originals and zero variant
	// rows: /variants/col 404s.
	//
	// Leaving them alone is also idempotent: the seed's asset ids are
	// stable (from MANIFEST.json), so a re-seed re-uploads the same
	// hashes, dedups onto the existing objects, and re-pins identically.
	//
	// likes is named explicitly (#566/#568) and stays named: it is
	// seeded content, so a truncate is the honest statement of intent
	// and RESTART IDENTITY applies. The polymorphic sweep below would
	// reach the same end state and is the backstop, not the mechanism.
	//
	// field_definition is NOT in the list (#812) — see the header. It
	// is swept below instead, so the shipped catalogue survives a
	// content reset and only the seed's studio fields go.
	const truncate = `TRUNCATE
	    assets, posts, comments, collections, likes
	    RESTART IDENTITY CASCADE`
	if _, err := pool.Exec(ctx, truncate); err != nil {
		return fmt.Errorf("truncate content: %w", err)
	}
	// The field-definition sweep. Everything that is not shipped is
	// seed-added or operator-added; on a reset both are content.
	//
	// Deleting the DEFINITIONS cascades to asset_field_value,
	// collection_field_value, collection_field_value_history,
	// field_default_override AND — since #821 gave it the FKs its
	// collection sibling always had — asset_field_value_history, all of
	// which now carry a real ON DELETE CASCADE FK. The TRUNCATE assets
	// above also reaches asset_field_value_history via its new asset_id
	// FK. Both paths together leave nothing for the bespoke history
	// sweep this file used to run here to do, so it is gone (#821): the
	// constraint is the structural guarantee the hand-written DELETE was
	// standing in for while it was absent.
	//
	// deprecated_replacement_id is the table's one self-FK and it is ON
	// DELETE RESTRICT, so a SURVIVING definition that names a doomed one
	// as its replacement would abort the whole reset. Clear the pointer
	// rather than let the delete fail: the replacement it named is about
	// to stop existing either way.
	if _, err := pool.Exec(ctx, `
	    UPDATE field_definition
	       SET deprecated_replacement_id = NULL, updated_at = now()
	     WHERE deprecated_replacement_id IN (
	         SELECT id FROM field_definition WHERE code <> ALL($1::text[]))`,
		db.ShippedFieldCodes()); err != nil {
		return fmt.Errorf("clear field_definition replacements: %w", err)
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM field_definition WHERE code <> ALL($1::text[])`,
		db.ShippedFieldCodes()); err != nil {
		return fmt.Errorf("sweep field_definition: %w", err)
	}
	// teams gets a per-row DELETE, NOT a slot in the TRUNCATE above.
	// TRUNCATE ... CASCADE empties dependent tables WHOLESALE, and
	// user_roles / user_capability_grants / user_capability_revokes all
	// carry a team_id FK — so naming teams in the TRUNCATE wiped every
	// role and capability grant in the install, including the bootstrap
	// admin's GLOBAL (team_id IS NULL) role. The instance then answered
	// needs_setup=true and nobody could log in, after every --reset.
	//
	// A per-row DELETE follows the same FK with ON DELETE CASCADE but
	// only removes the rows that actually reference a deleted team, so
	// global roles + grants survive. It also lets the row-level
	// acl_sweep_after_team_delete / asset_type_acl_sweep_after_team_delete
	// triggers fire, which a TRUNCATE would have skipped.
	if _, err := pool.Exec(ctx, `DELETE FROM teams`); err != nil {
		return fmt.Errorf("delete teams: %w", err)
	}
	// Fictional users (everyone but the bootstrap admin). Their
	// federation keys cascade.
	if _, err := pool.Exec(ctx, `DELETE FROM "user" WHERE username <> $1`, adminUsername); err != nil {
		return fmt.Errorf("delete users: %w", err)
	}
	// user_follows is the SAME bug class as the polymorphic tables
	// without being polymorphic: follower_user_ref / followee_user_ref
	// carry no FK to "user", so the DELETE above never reaches them.
	// Seeded (applyFollows) against fictional users whose `ref` is a
	// SERIAL — a re-seed mints NEW refs, so every previous run's follow
	// edges survived pointing at dead refs AND the table grew by a full
	// dataset on every reset (measured: 149 -> 298 -> 447 across three
	// runs).
	//
	// Swept, not truncated, for the same reason the polymorphic tables
	// are: an edge whose BOTH ends still exist is not this reset's to
	// delete. With every non-admin user gone that is currently the empty
	// set, but stating the rule rather than the consequence keeps it
	// correct if the reset ever spares more users.
	if _, err := pool.Exec(ctx, `
	    DELETE FROM user_follows f
	     WHERE NOT EXISTS (SELECT 1 FROM "user" u WHERE u.ref = f.follower_user_ref)
	        OR NOT EXISTS (SELECT 1 FROM "user" u WHERE u.ref = f.followee_user_ref)`); err != nil {
		return fmt.Errorf("sweep user_follows: %w", err)
	}
	// Preview jobs for the content we just truncated (#355). Every
	// preview job names an asset_id; with the assets gone they'd churn
	// through their retries and land in `failed`. Now that a seed
	// dispatches one per asset, skipping this would orphan a whole
	// dataset's worth on every --reset.
	if _, err := pool.Exec(ctx, `DELETE FROM jobs WHERE type LIKE 'preview.%'`); err != nil {
		return fmt.Errorf("delete preview jobs: %w", err)
	}
	// Polymorphic sweep — LAST, so every deletion above is already
	// visible to the NOT EXISTS predicates (#569).
	for _, stmt := range sweepStatements() {
		if _, err := pool.Exec(ctx, stmt.SQL, stmt.Kind); err != nil {
			return fmt.Errorf("polymorphic sweep (%s/%s): %w", stmt.Table, stmt.Kind, err)
		}
	}
	return nil
}
