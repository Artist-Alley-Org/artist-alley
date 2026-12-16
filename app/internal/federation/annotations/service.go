// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package annotations applies a peer grantee's W3C Web Annotation on the
// canonical IIIF canvas of a local asset (#1578, spec v1 §17.5, ADR 0053
// amendment 2026-11-17), received as an aa:Annotation under archival-1.
//
// # The first slice
//
// One new immutable annotation about a known local canvas is applied and
// kept (federation_asset_annotations, migration 00137). Nothing is shown,
// sent, edited or withdrawn here: display and the lifecycle (edits,
// withdrawal) need their own protocol rules first. Local post whiteboards,
// local text-range annotations and comments are separate and untouched;
// a comment Update or Delete naming an annotation's activity id reaches
// only comment storage.
//
// # What is checked (Service.Apply)
//
// Before any transaction, on the verified plaintext envelope:
//
//   - aa:annotation passes the §17.5 member checks (ValidateArchivalMembers,
//     ParseArchivalAnnotation): Annotation, a closed motivation, a text/plain
//     body, a canvas source and an optional FragmentSelector;
//   - the envelope object is exactly `{origin}/assets/{uuid}` of this
//     instance, and the target source is exactly that asset's canonical
//     canvas URI as the Presentation builder names it
//     (presentation.AssetCanvasURI). Another asset's canvas on this origin,
//     another origin, or any other URI is refused; the URI is never fetched;
//   - the selector is absent (the whole canvas) or an xywh= region; a time
//     selector is refused (no verified duration exists for this slice).
//
// Then in ONE transaction:
//
//  1. The activity's identity (peer, envelope id) under an advisory lock: the
//     same activity already kept with the same actor, asset, canvas, signed
//     published time (to the nanosecond), member and media binding (the kept
//     hash and version number, never the asset's media now) is a duplicate
//     and nothing more is written; the same id with anything else is
//     refused (replay). An accepted annotation is never overwritten.
//  2. shares.Registry.AuthorizeInboundWrite at `annotate` scope: the peer row,
//     the asset row (live) and every share row it relies on are read FOR
//     SHARE, and a live share admits this peer's actor (a named share to it,
//     or a peer-wide one) at `annotate` or above. A lower scope, an ended or
//     revoked share, a disabled or disconnected peer, or a missing or deleted
//     asset refuses.
//  3. Under those locks: the asset is local; its canvas exists now (a backing
//     original, file_hash with its stored object, and a current version);
//     its tier is public or team, the only tiers this first receiver
//     applies (restricted and embargo, which has no end time on an asset,
//     stay unsupported until their visibility and sealed paths are proven);
//     the peer still holds archival-1; and the actor is on the peer's
//     origin. Share expiry was judged by the database clock after the
//     share locks (AuthorizeInboundWrite).
//     The annotation's media (aa:annotationMedia) must be exactly the
//     asset's current version, sealed, of this asset, with that number and
//     that original, which is also the asset's backing file; a moved
//     version (even to the same bytes), other bytes or an unfinished
//     version is refused as invalid, and nothing is written.
//  4. A region is checked against the asset's measured canvas in the same
//     transaction (presentation.CanvasDimensionsTx: the computed pixel
//     dimensions IIIF uses, never the placeholder size): unmeasured, or a
//     region outside it, is refused. The whole canvas of an existing canvas
//     needs no dimensions.
//  5. The row is inserted, with the member as received and a non-public
//     snapshot of the backing original's hash and the current version read
//     in 3, so a later replacement of the asset's media never stands in for
//     what was annotated.
//
// Every refusal of 4 and of the canvas or selector checks is one opaque
// reason (ErrInvalid); authorization refusals are ErrUnknownTarget or
// ErrUnshared, as for any inbound write. A database failure is returned as
// is: retryable, never a refusal.
package annotations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/iiif/presentation"
)

// Refusals. The inbox records them as unknown_object, unshared_object,
// archival_invalid, profile_not_negotiated and replay.
var (
	ErrUnknownTarget = errors.New("annotations: the target is not a live local asset")
	ErrUnshared      = errors.New("annotations: no live share admits this annotation")
	ErrInvalid       = errors.New("annotations: the annotation does not fit the asset's canvas")
	ErrProfile       = errors.New("annotations: the peer does not hold archival-1")
	ErrConflict      = errors.New("annotations: the activity id was kept with another annotation")
)

// Authorizer is the inbound write gate (shares.Registry).
type Authorizer interface {
	AuthorizeInboundWrite(ctx context.Context, tx pgx.Tx, w shares.InboundWrite) error
}

// Service applies received annotations (file header).
type Service struct {
	Pool   *pgxpool.Pool
	Shares Authorizer
	// Origin returns this instance's base URL.
	Origin func(ctx context.Context) string
}

// Result is what Apply kept: the row, and whether it was already kept.
type Result struct {
	ID        uuid.UUID
	Duplicate bool
}

// Apply keeps one aa:Annotation from peerID; see the file header.
func (s Service) Apply(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (Result, error) {
	if s.Pool == nil || s.Shares == nil || s.Origin == nil {
		return Result{}, errors.New("annotations: the service is not wired")
	}
	if env == nil || peerID == uuid.Nil || env.Type != federation.ActivityAAAnnotation || env.ID == "" || env.Published.IsZero() {
		return Result{}, fmt.Errorf("%w: not an aa:Annotation with its id and published time", ErrInvalid)
	}
	if err := federation.ValidateArchivalMembers(env, true); err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	raw := env.Extra[federation.MemberArchivalAnnotation]
	a, err := federation.ParseArchivalAnnotation(raw)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	// The exact media it was made on (§17.5 aa:annotationMedia).
	mediaNumber, mediaHash, err := federation.ParseArchivalAnnotationMedia(env.Extra[federation.MemberArchivalAnnotationMedia], env.Object)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	// The same canonical https origin rule as the envelope's (OriginOf); a
	// configured base that is not exactly its own canonical origin applies
	// nothing.
	base := strings.TrimRight(s.Origin(ctx), "/")
	if base == "" || federation.OriginOf(base) != base {
		return Result{}, fmt.Errorf("%w: this instance's origin is not a canonical https origin", ErrUnknownTarget)
	}
	assetID, ok := localAsset(base, env.Object)
	if !ok {
		return Result{}, fmt.Errorf("%w: the object is not an asset of this instance", ErrUnknownTarget)
	}
	canvas := presentation.AssetCanvasURI(base, assetID)
	if a.Target.Source != canvas {
		return Result{}, fmt.Errorf("%w: the target is not the asset's canvas", ErrInvalid)
	}
	var selector *string
	var region *[4]int
	if sel := a.Target.Selector; sel != nil {
		x, y, w, h, ok := federation.ArchivalXYWH(sel.Value)
		if !ok {
			return Result{}, fmt.Errorf("%w: only a whole canvas or an xywh= region is applied", ErrInvalid)
		}
		selector, region = &sel.Value, &[4]int{x, y, w, h}
	}
	var language *string
	if a.Body.Language != "" {
		language = &a.Body.Language
	}
	seconds, nanos := env.Published.Unix(), int32(env.Published.Nanosecond())

	var out Result
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// 1. The activity's identity.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 1578))`,
			"annotation "+peerID.String()+" "+env.ID); err != nil {
			return err
		}
		// A replay is compared with what was kept, the media binding
		// included (the kept hash and the kept version's number), never with
		// the asset's media now: the same binding stays a duplicate after the
		// asset moved on, and a changed binding under the same id conflicts.
		var same bool
		err := tx.QueryRow(ctx, `SELECT id, COALESCE(actor_uri = $3 AND asset_id = $4 AND canvas_uri = $5 AND published_seconds = $6
		        AND published_nanos = $7 AND annotation = $8::jsonb AND asset_file_hash = $9
		        AND (SELECT v.number FROM asset_versions v WHERE v.id = asset_version_id) = $10, FALSE)
		  FROM federation_asset_annotations WHERE peer_id = $1 AND activity_uri = $2`,
			peerID, env.ID, env.Actor, assetID, canvas, seconds, nanos, []byte(raw), mediaHash, mediaNumber).Scan(&out.ID, &same)
		switch {
		case err == nil && same:
			out.Duplicate = true
			return nil
		case err == nil:
			return ErrConflict
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		// 2. The share, peer and asset, locked.
		if err := s.Shares.AuthorizeInboundWrite(ctx, tx, shares.InboundWrite{Verb: federation.ActivityAAAnnotation, PeerID: peerID,
			ActorURI: env.Actor, TargetKind: federation.ShareObjectKindAsset, TargetID: assetID}); err != nil {
			switch {
			case errors.Is(err, shares.ErrInboundUnknownTarget):
				return fmt.Errorf("%w: %w", ErrUnknownTarget, err)
			case errors.Is(err, shares.ErrInboundUnshared):
				return fmt.Errorf("%w: %w", ErrUnshared, err)
			}
			return err
		}
		// 3. Local asset, its canvas and tier, profile and actor, under
		// those locks.
		var (
			local, stored bool
			tier          string
			fileHash      *string
			versionID     *uuid.UUID
			instanceURL   string
			caps          []string
		)
		if err := tx.QueryRow(ctx, `SELECT a.origin_server_id IS NULL, a.sensitivity, a.file_hash, a.current_version_id,
		        EXISTS (SELECT 1 FROM storage_objects so WHERE so.hash = a.file_hash),
		        p.instance_url, ARRAY(SELECT jsonb_array_elements_text(p.capabilities))
		   FROM assets a, federation_peers p WHERE a.id = $1 AND p.id = $2`, assetID, peerID).
			Scan(&local, &tier, &fileHash, &versionID, &stored, &instanceURL, &caps); err != nil {
			return err
		}
		if !local {
			return fmt.Errorf("%w: the asset is not local", ErrUnknownTarget)
		}
		if fileHash == nil || *fileHash == "" || !stored || versionID == nil {
			return fmt.Errorf("%w: the asset has no canvas now", ErrUnknownTarget)
		}
		if tier != "public" && tier != "team" {
			return fmt.Errorf("%w: the asset's tier is not applied by this receiver", ErrUnshared)
		}
		// The bound media is the asset's current, sealed version of this
		// asset, with that number and that original, which is the asset's
		// backing file. A version moved since (even to the same bytes),
		// other bytes, an unfinished version or another asset's version is
		// refused; nothing is written and nothing is relabelled.
		var (
			vAsset  uuid.UUID
			vNumber int64
			vHash   string
			vSealed bool
		)
		if err := tx.QueryRow(ctx, `SELECT asset_id, number, original_hash, sealed_at IS NOT NULL FROM asset_versions WHERE id = $1`,
			*versionID).Scan(&vAsset, &vNumber, &vHash, &vSealed); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: the asset's current version is not readable", ErrInvalid)
			}
			return err
		}
		if vAsset != assetID || !vSealed || vNumber != mediaNumber || vHash != mediaHash || *fileHash != mediaHash {
			return fmt.Errorf("%w: the annotation's media is not the asset's current media", ErrInvalid)
		}
		if !slices.Contains(caps, federation.ProfileArchival1) {
			return ErrProfile
		}
		if origin := federation.OriginOf(env.Actor); origin == "" || origin != federation.OriginOf(instanceURL) {
			return fmt.Errorf("%w: the actor is not on the peer's origin", ErrUnshared)
		}
		// 4. The region, against the measured canvas.
		var rx, ry, rw, rh *int
		if region != nil {
			cw, ch, ok, err := presentation.CanvasDimensionsTx(ctx, tx, assetID)
			if err != nil {
				return err
			}
			r := *region
			if !ok || r[0]+r[2] > cw || r[1]+r[3] > ch {
				return fmt.Errorf("%w: the region is not inside the measured canvas", ErrInvalid)
			}
			rx, ry, rw, rh = &r[0], &r[1], &r[2], &r[3]
		}
		// 5. The row.
		err = tx.QueryRow(ctx, `INSERT INTO federation_asset_annotations
			(peer_id, actor_uri, activity_uri, asset_id, canvas_uri, asset_file_hash, asset_version_id, published, published_seconds,
			 published_nanos, motivation, body_value, body_language, selector_value, region_x, region_y, region_w, region_h, annotation)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19::jsonb)
			ON CONFLICT (peer_id, activity_uri) DO NOTHING RETURNING id`,
			peerID, env.Actor, env.ID, assetID, canvas, *fileHash, versionID, env.Published, seconds, nanos,
			a.Motivation, a.Body.Value, language, selector, rx, ry, rw, rh, []byte(raw)).Scan(&out.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		return err
	})
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

// localAsset returns the asset id of objectURI when it is exactly
// `{base}/assets/{uuid}` in canonical form; base is a canonical https
// origin (Apply).
func localAsset(base, objectURI string) (uuid.UUID, bool) {
	rest, ok := strings.CutPrefix(objectURI, base+"/assets/")
	if !ok {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(rest)
	if err != nil || id.String() != rest {
		return uuid.Nil, false
	}
	return id, true
}

// ApplyAnnotation is Apply for the inbox (inbox.AnnotationReceiver): the
// refusal's §12.1 status, or "" with a nil error when the annotation is kept
// (or was already). A database failure is returned with no status: the
// dispatcher retries it.
func (s Service) ApplyAnnotation(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (federation.InboxStatus, error) {
	_, err := s.Apply(ctx, peerID, env)
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, ErrUnknownTarget):
		return federation.InboxStatusUnknownObject, err
	case errors.Is(err, ErrUnshared):
		return federation.InboxStatusUnsharedObject, err
	case errors.Is(err, ErrInvalid):
		return federation.InboxStatusArchivalInvalid, err
	case errors.Is(err, ErrProfile):
		return federation.InboxStatusProfileNotNegotiated, err
	case errors.Is(err, ErrConflict):
		return federation.InboxStatusReplay, err
	}
	return "", err
}
