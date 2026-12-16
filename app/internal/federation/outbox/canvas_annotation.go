// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package outbox

// A holder's canvas annotation of a received asset (#1578, spec v1 §17.5,
// receivedassets annotation.go): addressed to exactly the peer its emitter
// bound (the record's own peer, the asset's origin) and the record's
// announcing actor there, and checked again before every delivery attempt.

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// CanvasAnnotationCheckFunc decides, before each delivery attempt of a
// canvas annotation to peerID, that the record, the grant and the media it
// was authorised under still hold (receivedassets.AnnotationSendCheck.Check).
// An error wrapping federation.ErrNotFederated refuses the delivery for
// good; any other error retries it under the usual backoff. Boot wires it;
// unwired, no canvas annotation is sent.
type CanvasAnnotationCheckFunc func(ctx context.Context, peerID uuid.UUID, actorUserRef *int64, actorURI, object string, to []string, payload []byte) error

// SetCanvasAnnotationCheck wires the send-time check of canvas annotations.
func (w *Worker) SetCanvasAnnotationCheck(f CanvasAnnotationCheckFunc) { w.canvasAnnotationCheck = f }

// checkCanvasAnnotation runs the send-time check for one attempt, refusing
// for good when none is wired. First, before any check, key lookup or wire
// payload, the attempt's delivery recipient (recipientActorURI, the
// delivery row's target_user_url, which tryEncryptFor seals to) must be
// exactly the envelope's one non-empty recipient (its `to`, which the check
// binds to the record's announcing actor and the signature covers): a row
// with no recipient, or with another one, is refused for good, so an
// annotation is never sealed to, or sent for, anyone but that actor.
func (w *Worker) checkCanvasAnnotation(ctx context.Context, peerID uuid.UUID, recipientActorURI string, actorUserRef *int64, env *federation.Envelope, payload []byte) error {
	var to []string
	for _, u := range env.To {
		if u != "" {
			to = append(to, u)
		}
	}
	if recipientActorURI == "" || len(to) != 1 || to[0] != recipientActorURI {
		return fmt.Errorf("%w: canvas annotation: the delivery recipient is not the envelope's one recipient", federation.ErrNotFederated)
	}
	if w.canvasAnnotationCheck == nil {
		return fmt.Errorf("%w: aa:Annotation: no send check wired", federation.ErrNotFederated)
	}
	return w.canvasAnnotationCheck(ctx, peerID, actorUserRef, env.Actor, env.Object, env.To, payload)
}

// canvasAnnotationRecipient addresses a canvas annotation (#1578) to
// exactly the peer its emitter named (TargetPeerID) and the actor in its
// `to` (RecipientActor), and only when all of these hold, read live before
// anything is queued:
//
//   - it is an annotation of an asset (TargetKind asset) on another
//     instance (an absolute target_uri) with a named peer;
//   - that peer is enabled and connected, its instance is the target's
//     origin, and archival-1 is in its stored intersection
//     (profile_not_negotiated otherwise, audited per peer);
//   - the recipient is a canonical actor of that origin
//     (federation.LocalUsername, the rule receivedassets.RecipientOK
//     applies when the annotation is recorded);
//   - a live, unexpired, direct asset grant of that URI received from that
//     peer covers the author at annotate scope or above.
//
// Anything else has no recipient: a peer is never inferred from the
// target's host, and the annotation never goes to the peer as a whole. A
// whiteboard annotation of a local post never reaches here (it is not
// federated, federation.Federated).
func (r *Resolver) canvasAnnotationRecipient(ctx context.Context, in Input) (Result, error) {
	origin := federation.OriginOf(in.TargetURI)
	if in.TargetKind != string(federation.ShareObjectKindAsset) || origin == "" || in.TargetPeerID == (uuid.UUID{}) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	var instanceURL, enc string
	var usable, profile bool
	err := r.pool.QueryRow(ctx, `SELECT instance_url, encryption_policy, (enabled AND status = 'connected'), capabilities ? $2
		FROM federation_peers WHERE id = $1`, in.TargetPeerID, federation.ProfileArchival1).Scan(&instanceURL, &enc, &usable, &profile)
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{Skipped: SkippedNoReceivedGrant}, nil
	}
	if err != nil {
		return Result{}, fmt.Errorf("resolve canvas annotation recipient: %w", err)
	}
	if !usable || federation.OriginOf(instanceURL) != origin || r.receivedGrant == nil {
		return Result{Skipped: SkippedNoReceivedGrant}, nil
	}
	if !profile {
		if r.emissionSkippedForPeer != nil {
			r.emissionSkippedForPeer(ctx, in.TargetPeerID, SkippedProfileNotNegotiated, in.Verb)
		}
		return Result{Skipped: SkippedProfileNotNegotiated}, nil
	}
	if _, ok := federation.LocalUsername(in.RecipientActor, origin); !ok {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	ok, err := r.receivedGrant(ctx, in.TargetPeerID, in.AuthorURI, in.TargetURI, federation.ShareScopeAnnotate, federation.ShareObjectKindAsset)
	if err != nil {
		return Result{}, fmt.Errorf("resolve canvas annotation recipient: received grant: %w", err)
	}
	if !ok {
		return Result{Skipped: SkippedNoReceivedGrant}, nil
	}
	out := r.applyCapabilityGate(ctx, in, []Recipient{{PeerID: in.TargetPeerID, TargetUserURL: in.RecipientActor, EncryptionTier: enc}})
	if len(out) == 0 {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	return Result{Recipients: out}, nil
}
