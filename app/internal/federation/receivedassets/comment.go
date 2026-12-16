// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// A signed-in user's top-level comment on a received asset (#1608, ADR 0108
// owner-directed actions): the federation v1 comment Create (spec v1
// §7.5.5) of the asset's URI on its origin, recorded by the activities
// writer and sent by the outbox to the record's own peer, which decides
// from its own shares whether it applies it (#1570). Nothing here is a
// local comment row, a count or a setting of the asset: the commented
// asset is another studio's, and only that studio keeps its comments.
// Replies are not part of v1 here; the author's own list and retraction are
// in own_comment.go, and the author's read and edit in own_comment_edit.go.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// CommentDecision is AuthorizeComment's answer.
type CommentDecision int

const (
	// CommentNotFound: the record is not viewable by the caller now, or it
	// cannot be bound to its origin (the same opaque 404 as the read).
	CommentNotFound CommentDecision = iota
	// CommentOutOfScope: the record is viewable, but no held grant covering
	// the caller is at comment scope or above (403).
	CommentOutOfScope
	// CommentAllowed: the comment may be recorded.
	CommentAllowed
)

// AuthorizeComment decides, inside tx (the transaction that records the
// comment), whether caller may comment on received record id now, and binds
// the comment's target from the record: its peer, the asset's URI on that
// peer's origin and the record's verified announcing actor (the recipient).
//
// It takes AuthorizeLike's locks in AuthorizeLike's order (lockViewable:
// the record under the viewing rule, the peer, every grant of the asset
// from that peer and the record, each FOR SHARE, then the rule again) and
// decides over exactly the grant rows its FOR SHARE statement returned,
// with the database clock read once they are held (heldScope): a grant
// committed after that statement began authorises nothing here. The record
// must be viewable at both reads and one held grant must be live, cover the
// caller and be unexpired, else CommentNotFound; one of those must be at
// comment scope or above, else CommentOutOfScope (a view-only share lets
// the caller see and like the asset, not comment on it). The record, its
// announcing actor and the peer share one origin and the actor is a
// canonical actor of it (RecipientOK), else CommentNotFound.
func AuthorizeComment(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (LikeTarget, CommentDecision, error) {
	t, held, instanceURL, ok, err := lockViewable(ctx, tx, caller, id)
	if err != nil || !ok {
		return LikeTarget{}, CommentNotFound, err
	}
	live, comment, _, err := heldScope(ctx, tx, t, caller, held)
	if err != nil {
		return LikeTarget{}, CommentNotFound, err
	}
	if !live || !boundToItsOrigin(t, instanceURL) {
		return LikeTarget{}, CommentNotFound, nil
	}
	if !comment {
		return LikeTarget{}, CommentOutOfScope, nil
	}
	return t, CommentAllowed, nil
}

// ReadableCommentTarget is AuthorizeComment for a read, inside a read-only
// transaction: the same record, rule and decision, taking no lock. The
// record must be viewable by caller now, and one of the direct asset grants
// of it from its peer must be live, cover the caller (peer-wide or bound to
// the caller) and be unexpired by clock_timestamp(), else CommentNotFound;
// one such grant must be at comment scope or above, else CommentOutOfScope;
// the record, its announcing actor and the peer share one origin and the
// actor is canonical (boundToItsOrigin), else CommentNotFound. Its answer
// holds for the transaction's snapshot; anything recorded uses
// AuthorizeComment.
func ReadableCommentTarget(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (LikeTarget, CommentDecision, error) {
	if caller <= 0 {
		return LikeTarget{}, CommentNotFound, nil
	}
	t, ok, err := readViewable(ctx, tx, caller, id)
	if err != nil || !ok {
		return LikeTarget{}, CommentNotFound, err
	}
	var instanceURL string
	var live, comment bool
	err = tx.QueryRow(ctx, `SELECT p.instance_url,
		       EXISTS (SELECT 1 FROM federation_inbound_grants g
		         WHERE g.peer_id = $1 AND g.object_kind = 'asset' AND g.object_uri = $2 AND g.state = 'live'
		           AND (g.expires_at IS NULL OR g.expires_at > clock_timestamp())
		           AND ((g.recipient_user_ref IS NULL AND g.target_user_uri IS NULL) OR g.recipient_user_ref = $3)),
		       EXISTS (SELECT 1 FROM federation_inbound_grants g
		         WHERE g.peer_id = $1 AND g.object_kind = 'asset' AND g.object_uri = $2 AND g.state = 'live'
		           AND (g.expires_at IS NULL OR g.expires_at > clock_timestamp())
		           AND ((g.recipient_user_ref IS NULL AND g.target_user_uri IS NULL) OR g.recipient_user_ref = $3)
		           AND g.scope IN ('comment', 'annotate', 'remix'))
		  FROM federation_peers p WHERE p.id = $1`, t.PeerID, t.OriginAssetURI, caller).Scan(&instanceURL, &live, &comment)
	if errors.Is(err, pgx.ErrNoRows) {
		return LikeTarget{}, CommentNotFound, nil
	}
	if err != nil {
		return LikeTarget{}, CommentNotFound, fmt.Errorf("receivedassets: readable comment target: %w", err)
	}
	if !live || !boundToItsOrigin(t, instanceURL) {
		return LikeTarget{}, CommentNotFound, nil
	}
	if !comment {
		return LikeTarget{}, CommentOutOfScope, nil
	}
	return t, CommentAllowed, nil
}

// canComment is the detail view's comment affordance (#1608): whether the
// signed-in caller may open the comment composer for received record id now.
// It is never a permission of its own: CreateReceivedAssetComment rechecks
// everything atomically. True only when the caller holds posts.comment (or
// system.admin) and ReadableCommentTarget, the edit read's decision, run in
// its own read-only repeatable-read snapshot, answers CommentAllowed: the
// record still complete and viewable by the caller, a live, unexpired,
// direct asset grant at comment scope or above covering the caller, and the
// owner origin and canonical recipient checks. A record lost by that
// snapshot answers false. No capability means no read.
func (h *Handler) canComment(ctx context.Context, id uuid.UUID) (bool, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 || (!caller.Can(capPostsComment) && !caller.Can(capSystemAdmin)) {
		return false, nil
	}
	decision := CommentNotFound
	err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		_, d, err := ReadableCommentTarget(ctx, tx, caller.UserRef, id)
		decision = d
		return err
	})
	if err != nil {
		return false, err
	}
	return decision == CommentAllowed, nil
}

// maxCommentRunes bounds a comment's trimmed body, as a received post's
// comment and the wire do (federation.CommentContentMaxRunes).
const maxCommentRunes = federation.CommentContentMaxRunes

// capPostsComment is the capability a received asset's comment needs, as a
// received post's comment checks it (social.CapPostsComment); system.admin
// also passes.
const capPostsComment = "posts.comment"

var (
	// errCommentRefused rolls the comment transaction back with nothing
	// recorded; commentDecision says why.
	errCommentRefused = errors.New("receivedassets: comment refused")
	// errCommentRecorderNotWired: no activities writer or no base URL source.
	errCommentRecorderNotWired = errors.New("receivedassets: comment recording is not wired")
	// errCommentNoBaseURL: no public origin is configured to mint under.
	errCommentNoBaseURL = errors.New("receivedassets: no public base URL to mint the comment under")
)

func badRequest(msg string) openapi.CreateReceivedAssetComment400JSONResponse {
	return openapi.CreateReceivedAssetComment400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg}}
}

// CreateReceivedAssetComment records the caller's top-level comment on the
// asset received record id is a version of and leaves it to the outbox to
// send to the record's own peer (#1608).
//
// The gate order is CreateReceivedPostComment's: 401 anonymous, 403 without
// posts.comment (system.admin also passes), 400 for a missing body, a body
// that is blank once trimmed or longer than 10,000 runes, and for any
// in_reply_to (this operation records top-level comments only: a request
// naming a parent is refused, never recorded as a top-level comment); then,
// in the recording transaction, AuthorizeComment: 404 not viewable now (the
// read's own answer), 403 viewable but no comment scope. Nothing about the
// target comes from the request: the actor is the session's user, and the
// peer, the asset's URI and the recipient are the record's.
//
// The comment is the federation v1 comment Create built by the comment
// emitter with the record set (emit.CommentRef.ReceivedAssetID): `object`
// on the wire is the asset's URI, `to` the recipient, no inReplyTo, and the
// local payload binds it to the record's peer (target_peer_id) and names
// the asset kind, so the outbox addresses it to exactly that peer while it
// is enabled, connected, the asset's origin, a live direct asset grant from
// it at comment scope still covers the caller and the recipient is a
// canonical actor of that origin (Resolver.boundCommentPeer). 201 answers
// the Create's id and the recorded content; it says nothing about delivery
// or whether the owning studio applies it.
func (h *Handler) CreateReceivedAssetComment(ctx context.Context, req openapi.CreateReceivedAssetCommentRequestObject) (openapi.CreateReceivedAssetCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return openapi.CreateReceivedAssetComment401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if !caller.Can(capPostsComment) && !caller.Can(capSystemAdmin) {
		return openapi.CreateReceivedAssetComment403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	}
	if req.Body == nil {
		return badRequest("missing body"), nil
	}
	if req.Body.InReplyTo != nil {
		return badRequest("in_reply_to is not accepted: a comment on a received asset is top-level only"), nil
	}
	body := strings.TrimSpace(req.Body.Body)
	if body == "" {
		return badRequest("body is required"), nil
	}
	if utf8.RuneCountInString(body) > maxCommentRunes {
		return badRequest("body is too long"), nil
	}
	if h.Activities == nil || h.SiteBaseURL == nil {
		return nil, errCommentRecorderNotWired
	}
	base := h.SiteBaseURL(ctx)
	if base == "" {
		return nil, errCommentNoBaseURL
	}
	id := uuid.UUID(req.Id)
	decision := CommentNotFound
	var created openapi.ReceivedAssetCommentCreated
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		target, d, err := AuthorizeComment(ctx, tx, caller.UserRef, id)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if d != CommentAllowed {
			decision = d
			return activities.EmissionInput{}, errCommentRefused
		}
		em := emit.CreateComment(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base}, emit.CommentRef{
			ID:              uuid.NewString(),
			PostAuthorURI:   target.RecipientURI,
			Body:            body,
			TargetURI:       target.OriginAssetURI,
			ReceivedAssetID: id.String(),
		})
		// Bound to the peer the record came from, as AuthorizeComment
		// authorised it: the internal target_peer_id the dispatcher reads,
		// never a wire member.
		em.Activity.Payload["target_peer_id"] = target.PeerID.String()
		created = openapi.ReceivedAssetCommentCreated{ReceivedAssetId: id, ActivityUri: em.Activity.ActivityURI, Content: body}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if errors.Is(err, errCommentRefused) {
		if decision == CommentOutOfScope {
			return openapi.CreateReceivedAssetComment403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "commenting on this received asset is not allowed"}}, nil
		}
		return openapi.CreateReceivedAssetComment404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	if err != nil {
		return nil, err
	}
	return openapi.CreateReceivedAssetComment201JSONResponse{Body: created,
		Headers: openapi.CreateReceivedAssetComment201ResponseHeaders{CacheControl: noStore()}}, nil
}
