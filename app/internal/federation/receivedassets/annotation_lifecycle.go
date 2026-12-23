// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// The holder side of a received annotation's lifecycle (#1578, spec v1 §17.5
// aa:annotationChange): the author of a canvas annotation of a received
// asset revises or withdraws it. Each change is a new aa:Annotation activity
// of its own, recorded by the activities writer in the transaction that
// decides it and sent by the shared outbox to exactly where the create went,
// sealed or not at all, after the delivery worker has checked it again
// (AnnotationSendCheck). There is no HTTP route here: the author-facing
// route, the list of one's annotations and its controls are separate.
//
// # Identity and binding
//
// A change names the caller's own original create, as recorded on this
// instance: a local aa:Annotation of a received asset, by the caller (its
// user ref and its canonical actor), carrying a body and no change. Every
// part of the change is bound from that create and never from the request:
// the received record, the object (the asset's URI on its origin), the
// peer, the one recipient, the canonical canvas and the exact media (the
// create's aa:annotationMedia, byte for byte). A revision's new body and
// region are the request's, checked as a create's are.
//
// # The sequence
//
// The create is revision 1. Each change takes the next number: one above
// the highest recorded change of that create by its author. The decision
// locks the create's activity row first (FOR NO KEY UPDATE, which an
// outbox insert's key-share lock does not wait for), so two requests about
// one annotation are decided one at a time and never take the same number.
// A revision may name the revision its author last saw (ExpectedRevision);
// when another change was recorded since, it is refused and nothing is
// recorded, so a newer edit is never overwritten unseen.
//
// # A revision
//
// Needs what a create needs now, in the same transaction: the sealed route
// (sealedRouteReady), the live direct grant at annotate scope or above, the
// record complete and viewable, its media still exactly the create's (a
// superseded record, or other media, refuses), mature content only for a
// viewer who may see it (AuthorizeAnnotation), and the new body and region
// valid on the measured original (members). A withdrawn annotation is
// never revised.
//
// # A withdrawal
//
// Needs only the caller's own create: no live grant, no current media and
// no viewable record (a grant that ended or a record superseded does not
// keep the author's annotation in place). It carries no body, names exactly
// the create and its media, and so can only hide that same contribution.
// Asking again when one is recorded records nothing and answers the
// recorded one (Existing). A recorded withdrawal is terminal on this
// instance: no later revision is recorded, and the delivery worker sends no
// create or revision of that annotation after it (AnnotationSendCheck).
// "Recorded" is all an answer says: nothing about sending or the origin.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

var (
	// ErrAnnotationWithdrawn: the annotation is withdrawn on this instance;
	// nothing revises it. Nothing is recorded.
	ErrAnnotationWithdrawn = errors.New("receivedassets: annotation: the annotation is withdrawn")
	// ErrAnnotationRevisionConflict: a revision named the revision its
	// author last saw (ExpectedRevision), and another change was recorded
	// since. Nothing is recorded.
	ErrAnnotationRevisionConflict = errors.New("receivedassets: annotation: the annotation changed since that revision")
)

// AnnotationRevision is a revision of the caller's own annotation.
type AnnotationRevision struct {
	// Create is the activity id of the annotation's original create.
	Create string
	// ExpectedRevision, when above zero, is the revision the author last
	// saw (1 is the create); another latest revision refuses the request
	// (ErrAnnotationRevisionConflict). Zero does not check.
	ExpectedRevision int64
	// Annotation is the whole new annotation, checked as a create's.
	Annotation AnnotationInput
}

// AnnotationChangeRecorded is what a revision or withdrawal recorded.
type AnnotationChangeRecorded struct {
	// ActivityURI is the change activity's id, Revision its number and
	// Operation revise or withdraw.
	ActivityURI string
	Revision    int64
	Operation   string
	// Existing is true when a withdrawal was already recorded: nothing new
	// is recorded and the fields name that withdrawal.
	Existing bool
}

// ownCreate is the caller's original create, as recorded and locked.
type ownCreate struct {
	id         uuid.UUID
	uri        string
	object     string
	peerID     uuid.UUID
	recipient  string
	received   uuid.UUID
	annotation json.RawMessage
	media      json.RawMessage
	mature     bool
}

// readOwnCreate reads, inside tx, the create a change names (file header,
// "Identity and binding"), locking its row when lock is set: a local
// aa:Annotation with activity id create, by caller as actorURI, of an asset
// (no local id), with one recipient, a body and media, no change, and the
// received record id. ok false for anything else, which is not the caller's
// annotation of that record.
func readOwnCreate(ctx context.Context, tx pgx.Tx, caller int64, actorURI, create string, id uuid.UUID, lock bool) (ownCreate, bool, error) {
	var c ownCreate
	var to []string
	var payload []byte
	var objectKind, objectURI *string
	var localID *string
	q := `SELECT id, activity_uri, object_kind, object_uri, object_local_id, to_uris, payload
		  FROM activities
		 WHERE activity_uri = $1 AND source = 'local' AND activity_type = $2 AND actor_user_ref = $3 AND actor_uri = $4`
	if lock {
		q += ` FOR NO KEY UPDATE`
	}
	err := tx.QueryRow(ctx, q, create, string(federation.ActivityAAAnnotation), caller, actorURI).
		Scan(&c.id, &c.uri, &objectKind, &objectURI, &localID, &to, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return ownCreate{}, false, nil
	}
	if err != nil {
		return ownCreate{}, false, fmt.Errorf("receivedassets: annotation create: %w", err)
	}
	var rec annotationRecord
	if objectKind == nil || *objectKind != "asset" || objectURI == nil || localID != nil || len(to) != 1 ||
		json.Unmarshal(payload, &rec) != nil || rec.Change != nil || rec.Annotation == nil || rec.Media == nil || rec.Mature == nil ||
		rec.TargetURI != *objectURI || rec.ReceivedID != id.String() {
		return ownCreate{}, false, nil
	}
	if c.peerID, err = uuid.Parse(rec.TargetPeerID); err != nil {
		return ownCreate{}, false, nil
	}
	c.object, c.recipient, c.received = *objectURI, to[0], id
	c.annotation, c.media, c.mature = rec.Annotation, rec.Media, *rec.Mature
	return c, true, nil
}

// recordedChange is one change of a create recorded on this instance.
type recordedChange struct {
	uri       string
	revision  int64
	operation string
}

// recordedChanges reads, inside tx, every change of create recorded by
// caller. A recorded change that does not parse is an error: the sequence
// is never decided over a record this instance cannot read.
func recordedChanges(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, caller int64, create string) ([]recordedChange, error) {
	rows, err := q.Query(ctx, `SELECT activity_uri, actor_uri, payload->'`+federation.CanvasAnnotationChangeKey+`'
		  FROM activities
		 WHERE source = 'local' AND activity_type = $1 AND actor_user_ref = $2
		   AND payload->'`+federation.CanvasAnnotationChangeKey+`'->>'create' = $3`,
		string(federation.ActivityAAAnnotation), caller, create)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: annotation changes: %w", err)
	}
	defer rows.Close()
	var out []recordedChange
	for rows.Next() {
		var uri, actor string
		var raw json.RawMessage
		if err := rows.Scan(&uri, &actor, &raw); err != nil {
			return nil, fmt.Errorf("receivedassets: annotation changes: %w", err)
		}
		c, err := federation.ParseArchivalAnnotationChange(raw, actor, uri)
		if err != nil || c.Create != create {
			return nil, fmt.Errorf("receivedassets: annotation changes: the recorded change %s does not parse", uri)
		}
		out = append(out, recordedChange{uri: uri, revision: c.Revision, operation: c.Operation})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedassets: annotation changes: %w", err)
	}
	return out, nil
}

// latestOf answers the highest recorded revision (1, the create, when there
// is no change) and the recorded withdrawal, if any.
func latestOf(changes []recordedChange) (latest int64, withdrawal *recordedChange) {
	latest = 1
	for i, c := range changes {
		if c.revision > latest {
			latest = c.revision
		}
		if c.operation == federation.AnnotationChangeWithdraw && withdrawal == nil {
			withdrawal = &changes[i]
		}
	}
	return latest, withdrawal
}

// changeMember is the aa:annotationChange of a change of create.
func changeMember(create string, revision int64, operation string) (json.RawMessage, error) {
	return json.Marshal(struct {
		Create    string          `json:"create"`
		Revision  json.RawMessage `json:"revision"`
		Operation string          `json:"operation"`
	}{create, json.RawMessage(strconv.FormatInt(revision, 10)), operation})
}

// ReviseReceivedAssetAnnotation records a revision of the caller's own
// annotation of received record id (file header) and leaves it to the
// outbox. The gate order is AnnotateReceivedAsset's: ErrAnnotationUnauthenticated,
// ErrAnnotationForbidden without posts.comment (or system.admin), the
// request's own checks (ErrAnnotationInvalid), the sealed route
// (ErrAnnotationNotFound when this instance cannot seal or the record's
// peer does not advertise end-to-end encryption), then, in the recording
// transaction, the caller's own create of that record (ErrAnnotationNotFound),
// the sequence (ErrAnnotationWithdrawn, ErrAnnotationRevisionConflict),
// AuthorizeAnnotation and the binding (ErrAnnotationNotFound for every
// refusal, including media other than the create's) and the members
// (ErrAnnotationInvalid). Nothing is recorded on a refusal.
func (h *Handler) ReviseReceivedAssetAnnotation(ctx context.Context, id uuid.UUID, in AnnotationRevision) (AnnotationChangeRecorded, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return AnnotationChangeRecorded{}, ErrAnnotationUnauthenticated
	}
	admin := caller.Can(capSystemAdmin)
	if !caller.Can(capPostsComment) && !admin {
		return AnnotationChangeRecorded{}, ErrAnnotationForbidden
	}
	if in.Create == "" || in.ExpectedRevision < 0 {
		return AnnotationChangeRecorded{}, fmt.Errorf("%w: a revision names its create and a non-negative expected revision", ErrAnnotationInvalid)
	}
	body, err := in.Annotation.normalized()
	if err != nil {
		return AnnotationChangeRecorded{}, err
	}
	if h.Activities == nil || h.SiteBaseURL == nil {
		return AnnotationChangeRecorded{}, errRecorderNotWired
	}
	base := h.SiteBaseURL(ctx)
	if base == "" {
		return AnnotationChangeRecorded{}, errNoBaseURL
	}
	ready, err := h.sealedRouteReady(ctx, id)
	if err != nil {
		return AnnotationChangeRecorded{}, err
	}
	if !ready {
		return AnnotationChangeRecorded{}, ErrAnnotationNotFound
	}
	actor := emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base}
	viewer := visibility.MatureFromContext(ctx)
	var out AnnotationChangeRecorded
	var refusal error
	err = h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		refuse := func(err error) (activities.EmissionInput, error) {
			refusal = err
			return activities.EmissionInput{}, err
		}
		c, ok, err := readOwnCreate(ctx, tx, caller.UserRef, actor.URI(), in.Create, id, true)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			return refuse(ErrAnnotationNotFound)
		}
		changes, err := recordedChanges(ctx, tx, caller.UserRef, c.uri)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		latest, withdrawal := latestOf(changes)
		if withdrawal != nil {
			return refuse(ErrAnnotationWithdrawn)
		}
		if in.ExpectedRevision > 0 && in.ExpectedRevision != latest {
			return refuse(ErrAnnotationRevisionConflict)
		}
		if latest >= federation.AnnotationChangeMaxRevision {
			return refuse(fmt.Errorf("%w: the annotation has no revision number left", ErrAnnotationInvalid))
		}
		target, ok, err := AuthorizeAnnotation(ctx, tx, caller.UserRef, id, viewer, admin)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok || target.PeerID != c.peerID || target.OriginAssetURI != c.object || target.RecipientURI != c.recipient {
			return refuse(ErrAnnotationNotFound)
		}
		annotation, media, err := target.members(body)
		if err != nil {
			return refuse(err)
		}
		// The create's media, exactly: a revision follows the media its
		// annotation was made on, never a later replacement.
		cn, ch, err := federation.ParseArchivalAnnotationMedia(c.media, c.object)
		if err != nil {
			return refuse(ErrAnnotationNotFound)
		}
		mn, mh, err := federation.ParseArchivalAnnotationMedia(media, c.object)
		if err != nil || mn != cn || mh != ch {
			return refuse(ErrAnnotationNotFound)
		}
		createAnn, err := federation.ParseArchivalAnnotation(c.annotation)
		if err != nil || createAnn.Target.Source != target.canvas() {
			return refuse(ErrAnnotationNotFound)
		}
		revision := latest + 1
		change, err := changeMember(c.uri, revision, federation.AnnotationChangeRevise)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		em := emit.ReceivedAssetAnnotation(actor, emit.ReceivedAssetAnnotationRef{
			ReceivedAssetID: id.String(),
			OriginAssetURI:  c.object,
			OwnerPeerID:     c.peerID.String(),
			OwnerActorURI:   c.recipient,
			Annotation:      annotation,
			Media:           c.media,
			Change:          change,
		})
		em.Activity.Payload[AnnotationMatureKey] = target.mature
		out = AnnotationChangeRecorded{ActivityURI: em.Activity.ActivityURI, Revision: revision, Operation: federation.AnnotationChangeRevise}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if refusal != nil {
		return AnnotationChangeRecorded{}, refusal
	}
	if err != nil {
		return AnnotationChangeRecorded{}, err
	}
	return out, nil
}

// WithdrawReceivedAssetAnnotation records the withdrawal of the caller's
// own annotation (activity id create) of received record id (file header)
// and leaves it to the outbox. ErrAnnotationUnauthenticated without a
// signed-in caller, ErrAnnotationNotFound unless create is the caller's own
// create of that record. A withdrawal already recorded is answered as it
// is (Existing) and nothing new is recorded. It needs no capability beyond
// being the author, no live grant, no current media and no viewable
// record, and carries no body.
func (h *Handler) WithdrawReceivedAssetAnnotation(ctx context.Context, id uuid.UUID, create string) (AnnotationChangeRecorded, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return AnnotationChangeRecorded{}, ErrAnnotationUnauthenticated
	}
	if create == "" {
		return AnnotationChangeRecorded{}, ErrAnnotationNotFound
	}
	if h.Activities == nil || h.SiteBaseURL == nil {
		return AnnotationChangeRecorded{}, errRecorderNotWired
	}
	base := h.SiteBaseURL(ctx)
	if base == "" {
		return AnnotationChangeRecorded{}, errNoBaseURL
	}
	actor := emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base}
	var out AnnotationChangeRecorded
	var refusal error
	errExisting := errors.New("receivedassets: annotation: the withdrawal is already recorded")
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		c, ok, err := readOwnCreate(ctx, tx, caller.UserRef, actor.URI(), create, id, true)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			refusal = ErrAnnotationNotFound
			return activities.EmissionInput{}, refusal
		}
		changes, err := recordedChanges(ctx, tx, caller.UserRef, c.uri)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		latest, withdrawal := latestOf(changes)
		if withdrawal != nil {
			// Repeat-safe: the recorded withdrawal, nothing new.
			out = AnnotationChangeRecorded{ActivityURI: withdrawal.uri, Revision: withdrawal.revision,
				Operation: federation.AnnotationChangeWithdraw, Existing: true}
			return activities.EmissionInput{}, errExisting
		}
		if latest >= federation.AnnotationChangeMaxRevision {
			refusal = fmt.Errorf("%w: the annotation has no revision number left", ErrAnnotationInvalid)
			return activities.EmissionInput{}, refusal
		}
		revision := latest + 1
		change, err := changeMember(c.uri, revision, federation.AnnotationChangeWithdraw)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		em := emit.ReceivedAssetAnnotation(actor, emit.ReceivedAssetAnnotationRef{
			ReceivedAssetID: id.String(),
			OriginAssetURI:  c.object,
			OwnerPeerID:     c.peerID.String(),
			OwnerActorURI:   c.recipient,
			Media:           c.media,
			Change:          change,
		})
		em.Activity.Payload[AnnotationMatureKey] = c.mature
		out = AnnotationChangeRecorded{ActivityURI: em.Activity.ActivityURI, Revision: revision, Operation: federation.AnnotationChangeWithdraw}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if errors.Is(err, errExisting) {
		return out, nil
	}
	if refusal != nil {
		return AnnotationChangeRecorded{}, refusal
	}
	if err != nil {
		return AnnotationChangeRecorded{}, err
	}
	return out, nil
}
