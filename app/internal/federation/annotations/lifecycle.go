// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package annotations

// The lifecycle of a received canvas annotation (#1578, spec v1 §17.5
// aa:annotationChange, migration 00138): an aa:Annotation that carries
// aa:annotationChange revises or withdraws an earlier annotation by the
// same author. The create (federation_asset_annotations) stays immutable;
// every accepted change is one row of the append-only ledger
// federation_asset_annotation_changes, and the view shows the latest
// accepted revision of a create, or nothing once it is withdrawn.
//
// # Identity
//
// An annotation is named by its bound peer, its verified original author
// (the actor of the create) and the create's activity id, never by a local
// id or an origin alone; a change applies to a create only when all three,
// the asset, the canonical canvas and the create's media binding are equal.
// The create, its revisions and its withdrawal take one advisory lock on
// (peer, author, create id) (identityLock) before anything else, so they
// are decided one at a time, in arrival order, and then the locks the
// inbound write gate takes (the asset, then the peer and its shares).
//
// # A revision (operation revise)
//
// Carries the whole new aa:annotation and the media it was made on. It is
// applied only when, in one transaction: the change activity is new (the
// same id with the same signed content is a duplicate; with other content,
// or the same revision under another id, a conflict); a create of this
// author on this peer is kept (see "Before its create" below); it is not
// withdrawn (unknown_object: a withdrawn annotation is never revived); its
// asset, canvas and media are the create's; its revision is above the
// annotation's sequence (below); and, as for a create, a live
// share admits the author at annotate scope or above, the asset is local,
// public or team, the signed media is still its current sealed version and
// original (so a revision follows the media it was made on, never a later
// replacement), the peer holds archival-1, the author is on its origin, and
// a region lies inside the measured canvas.
//
// # Before its create
//
// A sender delivers a change only after its create's delivery was admitted,
// but admission is receipt, not application: the create may still be
// waiting in this instance's inbox when its revision is dispatched. A
// revision of a create not kept yet is therefore checked as far as it can be
// now, under the identity lock: a create id kept for another actor refuses
// it for good (unknown_object), and so does anything the create itself would
// fail (no live share at annotate scope, media other than the asset's
// current sealed version and original, a region outside the measured
// canvas), and a withdrawal kept on its binding (unknown_object). A revision
// that passes is neither applied nor refused: ErrCreatePending, which the
// receiver answers with no status, so the inbox keeps the row pending under
// its existing bounded retry and decides it again later, from the start.
// Nothing is written for it, and once the retries are spent the row fails
// without ever being reported applied.
//
// # The binding
//
// Every ledger read (the same revision under another id, withdrawn, the
// sequence) and the unique revision key are scoped to the exact binding:
// peer, author, create id, asset, canonical canvas, original hash and the
// local version id. For a kept create the binding is the create's own; for a
// create not seen yet it is the version the signed media names. A marker
// left by an early withdrawal on other media therefore never makes the
// actual create's revisions stale or taken, and never hides it.
//
// # The sequence
//
// The author's revision numbers order every change of one annotation on its
// binding: a revision or a withdrawal is applied only when its revision is
// above the highest revision of any change of that annotation on that
// binding already accepted (the create being 1), read under the identity
// lock after the exact-duplicate, binding, same-revision and withdrawn
// checks. A lower or equal one is stale
// (replay) and changes nothing: a late withdrawal below an accepted revision
// leaves that revision shown, and a higher withdrawal is terminal.
//
// # A withdrawal (operation withdraw)
//
// Carries no body. Of a known create of this author, it is terminal and
// needs no live share (a grant that ended, or a media replacement since,
// does not keep an author's annotation shown): the asset, canvas and media
// it names must be exactly the create's, and the peer must be enabled,
// connected and hold archival-1 with the author on its origin. Another
// actor's annotation, even on the same peer, is never touched.
//
// A withdrawal that arrives before its create is kept as a marker only
// when the author could annotate the asset now (a live share at annotate
// scope or above, the asset's current media exactly as signed, archival-1,
// the author on the peer's origin), and never when that create id is
// already kept for another actor. The marker suppresses only a later create
// of the same author, id, asset, canvas and media: that create is kept
// (immutable history) and never shown. It reserves nothing for anyone else.
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/iiif/presentation"
)

var (
	// ErrStale: a revision or withdrawal at or below the highest revision
	// already accepted for the same annotation. Recorded as replay.
	ErrStale = errors.New("annotations: the revision is not newer than the annotation's latest")
	// ErrWithdrawn: the annotation is withdrawn; no later revision or
	// withdrawal changes it. Recorded as unknown_object.
	ErrWithdrawn = errors.New("annotations: the annotation is withdrawn")
	// ErrCreatePending: a revision that would apply once its create is kept,
	// received before that create (file header, "Before its create").
	// Nothing is written; it carries no inbox status, so the inbox retries
	// it under its bounded retry.
	ErrCreatePending = errors.New("annotations: the annotation's create is not kept yet")
)

// identityLock takes the transaction's advisory lock on one annotation's
// identity: the bound peer, its author and its create id.
func identityLock(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, actor, create string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 1578))`,
		"annotation-identity "+peerID.String()+" "+actor+" "+create)
	return err
}

// authorizeAnnotate is the inbound write gate at annotate scope, its
// refusals mapped as the create maps them.
func (s Service) authorizeAnnotate(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, actor string, assetID uuid.UUID) error {
	err := s.Shares.AuthorizeInboundWrite(ctx, tx, shares.InboundWrite{Verb: federation.ActivityAAAnnotation, PeerID: peerID,
		ActorURI: actor, TargetKind: federation.ShareObjectKindAsset, TargetID: assetID})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, shares.ErrInboundUnknownTarget):
		return fmt.Errorf("%w: %w", ErrUnknownTarget, err)
	case errors.Is(err, shares.ErrInboundUnshared):
		return fmt.Errorf("%w: %w", ErrUnshared, err)
	}
	return err
}

// keptCreate is the create a change names, as kept.
type keptCreate struct {
	id         uuid.UUID
	assetID    uuid.UUID
	canvas     string
	fileHash   string
	versionID  uuid.UUID
	versionNum int64
}

// applyChange applies one revision or withdrawal (file header).
func (s Service) applyChange(ctx context.Context, peerID uuid.UUID, env *federation.Envelope, rawChange json.RawMessage) (Result, error) {
	c, err := federation.ParseArchivalAnnotationChange(rawChange, env.Actor, env.ID)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	mediaNumber, mediaHash, err := federation.ParseArchivalAnnotationMedia(env.Extra[federation.MemberArchivalAnnotationMedia], env.Object)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	base, assetID, err := s.localTarget(ctx, env.Object)
	if err != nil {
		return Result{}, err
	}
	canvas := presentation.AssetCanvasURI(base, assetID)
	// A revision's whole new annotation, checked as a create's is.
	var (
		raw      json.RawMessage
		a        *federation.ArchivalAnnotation
		selector *string
		region   *[4]int
		language *string
	)
	if c.Operation == federation.AnnotationChangeRevise {
		raw = env.Extra[federation.MemberArchivalAnnotation]
		if a, err = federation.ParseArchivalAnnotation(raw); err != nil {
			return Result{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if a.Target.Source != canvas {
			return Result{}, fmt.Errorf("%w: the target is not the asset's canvas", ErrInvalid)
		}
		if sel := a.Target.Selector; sel != nil {
			x, y, w, h, ok := federation.ArchivalXYWH(sel.Value)
			if !ok {
				return Result{}, fmt.Errorf("%w: only a whole canvas or an xywh= region is applied", ErrInvalid)
			}
			selector, region = &sel.Value, &[4]int{x, y, w, h}
		}
		if a.Body.Language != "" {
			language = &a.Body.Language
		}
	}
	var annotationParam any
	if raw != nil {
		annotationParam = string(raw)
	}
	seconds, nanos := env.Published.Unix(), int32(env.Published.Nanosecond())

	var out Result
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if err := identityLock(ctx, tx, peerID, env.Actor, c.Create); err != nil {
			return err
		}
		// The change activity itself: the same id with the same signed
		// content is a duplicate; with anything else, a conflict.
		var changeID uuid.UUID
		var same bool
		err := tx.QueryRow(ctx, `SELECT id, COALESCE(actor_uri = $3 AND create_activity_uri = $4 AND revision = $5 AND operation = $6
		        AND asset_id = $7 AND canvas_uri = $8 AND published_seconds = $9 AND published_nanos = $10
		        AND annotation IS NOT DISTINCT FROM $11::jsonb AND asset_file_hash = $12
		        AND (SELECT v.number FROM asset_versions v WHERE v.id = asset_version_id) = $13, FALSE)
		  FROM federation_asset_annotation_changes WHERE peer_id = $1 AND activity_uri = $2`,
			peerID, env.ID, env.Actor, c.Create, c.Revision, c.Operation, assetID, canvas, seconds, nanos,
			annotationParam, mediaHash, mediaNumber).Scan(&changeID, &same)
		switch {
		case err == nil && same:
			out.Duplicate = true
			return nil
		case err == nil:
			return ErrConflict
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		// The create of this author on this peer, as kept.
		var k keptCreate
		err = tx.QueryRow(ctx, `SELECT a.id, a.asset_id, a.canvas_uri, a.asset_file_hash, a.asset_version_id,
		        COALESCE((SELECT v.number FROM asset_versions v WHERE v.id = a.asset_version_id), 0)
		  FROM federation_asset_annotations a
		 WHERE a.peer_id = $1 AND a.activity_uri = $2 AND a.actor_uri = $3`, peerID, c.Create, env.Actor).
			Scan(&k.id, &k.assetID, &k.canvas, &k.fileHash, &k.versionID, &k.versionNum)
		known := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// The binding every ledger read below is scoped to (file header,
		// "The binding"): the kept create's asset, canvas, original hash and
		// version, which the change must name exactly; for a create not seen
		// yet, the version of this asset the signed media names (its number
		// and original), or none.
		bindVersion := uuid.Nil
		if known {
			out.ID = k.id
			if k.assetID != assetID || k.canvas != canvas || k.fileHash != mediaHash || k.versionNum != mediaNumber {
				return fmt.Errorf("%w: the change does not name the annotation's asset, canvas and media", ErrInvalid)
			}
			bindVersion = k.versionID
		} else {
			err := tx.QueryRow(ctx, `SELECT id FROM asset_versions WHERE asset_id = $1 AND number = $2 AND original_hash = $3`,
				assetID, mediaNumber, mediaHash).Scan(&bindVersion)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		// bound is the ledger rows of this annotation on exactly this
		// binding: $1 peer, $2 author, $3 create id, $4 asset, $5 canvas,
		// $6 original hash, $7 version.
		const bound = `peer_id = $1 AND actor_uri = $2 AND create_activity_uri = $3 AND asset_id = $4 AND canvas_uri = $5
		          AND asset_file_hash = $6 AND asset_version_id = $7`
		args := []any{peerID, env.Actor, c.Create, assetID, canvas, mediaHash, bindVersion}
		// The same revision of this annotation under another id.
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_asset_annotation_changes WHERE `+bound+` AND revision = $8)`,
			append(args, c.Revision)...).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("%w: revision %d of this annotation was kept under another id", ErrConflict, c.Revision)
		}
		// Withdrawn already, on exactly this binding.
		var withdrawn bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_asset_annotation_changes WHERE `+bound+` AND operation = 'withdraw')`,
			args...).Scan(&withdrawn); err != nil {
			return err
		}
		if withdrawn {
			return ErrWithdrawn
		}
		// The sequence (file header): above the highest accepted change of
		// this annotation on this binding, revision or withdrawal, the create
		// being 1.
		var latest int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(revision), 1) FROM federation_asset_annotation_changes WHERE `+bound,
			args...).Scan(&latest); err != nil {
			return err
		}
		if c.Revision <= latest {
			return fmt.Errorf("%w: revision %d after %d", ErrStale, c.Revision, latest)
		}
		if c.Operation == federation.AnnotationChangeRevise {
			return s.revise(ctx, tx, peerID, env, c, k, known, assetID, canvas, mediaNumber, mediaHash,
				a, selector, region, language, raw, seconds, nanos)
		}
		return s.withdraw(ctx, tx, peerID, env, c, k, known, assetID, canvas, mediaNumber, mediaHash, seconds, nanos)
	})
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

// revise applies a revision inside applyChange's transaction.
func (s Service) revise(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope, c federation.ArchivalAnnotationChange,
	k keptCreate, known bool, assetID uuid.UUID, canvas string, mediaNumber int64, mediaHash string,
	a *federation.ArchivalAnnotation, selector *string, region *[4]int, language *string, raw json.RawMessage, seconds int64, nanos int32) error {
	if !known {
		return s.reviseBeforeCreate(ctx, tx, peerID, env, c, assetID, mediaNumber, mediaHash, region)
	}
	if err := s.authorizeAnnotate(ctx, tx, peerID, env.Actor, assetID); err != nil {
		return err
	}
	fileHash, versionID, err := currentMedia(ctx, tx, assetID, peerID, env.Actor, mediaNumber, mediaHash)
	if err != nil {
		return err
	}
	if versionID != k.versionID || fileHash != k.fileHash {
		return fmt.Errorf("%w: the asset's media is no longer the annotation's", ErrInvalid)
	}
	rx, ry, rw, rh, err := checkRegion(ctx, tx, assetID, region)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO federation_asset_annotation_changes
		(peer_id, actor_uri, create_activity_uri, activity_uri, revision, operation, asset_id, canvas_uri, asset_file_hash, asset_version_id,
		 published, published_seconds, published_nanos, motivation, body_value, body_language, selector_value, region_x, region_y, region_w,
		 region_h, annotation)
		VALUES ($1, $2, $3, $4, $5, 'revise', $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21::jsonb)
		ON CONFLICT DO NOTHING`,
		peerID, env.Actor, c.Create, env.ID, c.Revision, assetID, canvas, fileHash, versionID, env.Published, seconds, nanos,
		a.Motivation, a.Body.Value, language, selector, rx, ry, rw, rh, string(raw))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

// reviseBeforeCreate decides, inside applyChange's transaction, a revision
// of a create not kept yet (file header, "Before its create"): a refusal
// for good when the create id is another actor's or the revision fails what
// its create would need now, otherwise ErrCreatePending with nothing
// written.
func (s Service) reviseBeforeCreate(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope, c federation.ArchivalAnnotationChange,
	assetID uuid.UUID, mediaNumber int64, mediaHash string, region *[4]int) error {
	var other bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_asset_annotations
	        WHERE peer_id = $1 AND activity_uri = $2 AND actor_uri <> $3)`, peerID, c.Create, env.Actor).Scan(&other); err != nil {
		return err
	}
	if other {
		return fmt.Errorf("%w: that create id is another actor's annotation", ErrUnknownTarget)
	}
	if err := s.authorizeAnnotate(ctx, tx, peerID, env.Actor, assetID); err != nil {
		return err
	}
	if _, _, err := currentMedia(ctx, tx, assetID, peerID, env.Actor, mediaNumber, mediaHash); err != nil {
		return err
	}
	if _, _, _, _, err := checkRegion(ctx, tx, assetID, region); err != nil {
		return err
	}
	return fmt.Errorf("%w: revision %d of %s", ErrCreatePending, c.Revision, c.Create)
}

// withdraw applies a withdrawal inside applyChange's transaction.
func (s Service) withdraw(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope, c federation.ArchivalAnnotationChange,
	k keptCreate, known bool, assetID uuid.UUID, canvas string, mediaNumber int64, mediaHash string, seconds int64, nanos int32) error {
	var fileHash string
	var versionID uuid.UUID
	if known {
		// The author's own known annotation: no live share needed. The
		// asset (if it is still there), then the peer, in the gate's order.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM assets WHERE id = $1 FOR SHARE`, assetID); err != nil {
			return err
		}
		var instanceURL string
		var usable, profile bool
		err := tx.QueryRow(ctx, `SELECT instance_url, (enabled AND status = 'connected'), capabilities ? $2
		    FROM federation_peers WHERE id = $1 FOR SHARE`, peerID, federation.ProfileArchival1).Scan(&instanceURL, &usable, &profile)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: the peer is gone", ErrUnshared)
		}
		if err != nil {
			return err
		}
		if !usable {
			return fmt.Errorf("%w: the peer is not enabled and connected", ErrUnshared)
		}
		if !profile {
			return ErrProfile
		}
		if origin := federation.OriginOf(env.Actor); origin == "" || origin != federation.OriginOf(instanceURL) {
			return fmt.Errorf("%w: the actor is not on the peer's origin", ErrUnshared)
		}
		fileHash, versionID = k.fileHash, k.versionID
	} else {
		// Before its create: a marker, only when that create id is not
		// another actor's and this author could annotate the asset now.
		var other bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_asset_annotations
		        WHERE peer_id = $1 AND activity_uri = $2 AND actor_uri <> $3)`, peerID, c.Create, env.Actor).Scan(&other); err != nil {
			return err
		}
		if other {
			return fmt.Errorf("%w: that create id is another actor's annotation", ErrUnshared)
		}
		if err := s.authorizeAnnotate(ctx, tx, peerID, env.Actor, assetID); err != nil {
			return err
		}
		var err error
		if fileHash, versionID, err = currentMedia(ctx, tx, assetID, peerID, env.Actor, mediaNumber, mediaHash); err != nil {
			return err
		}
	}
	tag, err := tx.Exec(ctx, `INSERT INTO federation_asset_annotation_changes
		(peer_id, actor_uri, create_activity_uri, activity_uri, revision, operation, asset_id, canvas_uri, asset_file_hash, asset_version_id,
		 published, published_seconds, published_nanos)
		VALUES ($1, $2, $3, $4, $5, 'withdraw', $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT DO NOTHING`,
		peerID, env.Actor, c.Create, env.ID, c.Revision, assetID, canvas, fileHash, versionID, env.Published, seconds, nanos)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
