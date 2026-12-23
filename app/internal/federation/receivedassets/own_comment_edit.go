// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// A signed-in user's read and edit of their own top-level comment on a
// received asset (#1608, ADR 0108): the comment's current text, for the
// editor, and the federation v1 Update of that comment (#1572, spec v1
// §7.5.5) with new text. Unlike the list and the retraction (own_comment.go),
// an edit adds content, so both need current access to the comment's own
// received record (the Create's recorded record id, never one from the
// request) at comment scope, bound to exactly the peer, asset URI and
// canonical recipient the comment was recorded with.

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
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// boundToRecord is whether own comment c may be read for editing or edited
// on target, the decision on c's own received record: commenting is allowed
// now, and the record names exactly the peer and asset URI c was bound to
// and the recipient c was addressed to (its single `to`). The read and the
// edit use it alike; no recipient, peer or newer version is inferred.
func boundToRecord(c OwnAssetCommentCreate, target LikeTarget, d CommentDecision) bool {
	return d == CommentAllowed && target.PeerID == c.PeerID && target.OriginAssetURI == c.TargetURI &&
		len(c.To) == 1 && c.To[0] == target.RecipientURI
}

// ownAssetCommentBody is the current text of own comment c, inside tx: the
// content of the newest local Update its actor recorded of that comment
// naming exactly its Create (newest by published time, then id, the order
// edits are signed in), or else the Create's own content. Only c's own
// records are read.
func ownAssetCommentBody(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID, c OwnAssetCommentCreate) (string, error) {
	var body *string
	err := tx.QueryRow(ctx, `SELECT COALESCE(
		  (SELECT u.payload->>'content' FROM activities u
		    WHERE u.source = 'local' AND u.activity_type = 'Update' AND u.object_kind = 'comment'
		      AND u.actor_user_ref = $1 AND u.object_local_id = $2 AND u.payload->>'create_activity_uri' = $3
		    ORDER BY u.published_at DESC, u.id DESC LIMIT 1),
		  (SELECT a.payload->>'content' FROM activities a WHERE a.id = $4 AND a.actor_user_ref = $1))`,
		caller, c.CommentID, c.ActivityURI, id).Scan(&body)
	if err != nil {
		return "", fmt.Errorf("receivedassets: own comment body: %w", err)
	}
	if body == nil {
		return "", errMalformedOwnAssetComment
	}
	return *body, nil
}

// ownAssetCommentNotFound is every refusal of the read and the edit after
// the capability check: it says nothing about the record or its asset.
func ownAssetCommentNotFound() openapi.NotFoundJSONResponse {
	return openapi.NotFoundJSONResponse{Error: "comment not found"}
}

// errEditRefused rolls the edit transaction back with nothing recorded.
var errEditRefused = errors.New("receivedassets: own comment edit refused")

// GetOwnReceivedAssetComment answers the current text of the caller's own
// comment record id on a received asset (#1608), for the editor, and
// nothing else: 200 {body}.
//
// It is gated exactly like EditOwnReceivedAssetComment, as a read: 401
// anonymous, 403 without posts.comment (system.admin also passes), then, in
// one read-only repeatable-read transaction and taking no lock, the caller's
// own complete comment Create that is not retracted (ReadOwnAssetComment)
// whose own received record the caller may comment on now
// (ReadableCommentTarget on the Create's record id) with exactly the peer,
// asset URI and recipient the comment was bound and addressed to
// (boundToRecord). Anything else is the same 404 as the edit's, including a
// retained Create whose stored metadata is malformed (an invalid record or
// peer id, a recipient that is not canonical) or whose recorded text is
// unavailable (errMalformedOwnAssetComment); a database failure is still an
// error. Only then is the text read: the newest edit naming that Create, or
// its own content. It records nothing and needs no activities writer or
// public base URL.
func (h *Handler) GetOwnReceivedAssetComment(ctx context.Context, req openapi.GetOwnReceivedAssetCommentRequestObject) (openapi.GetOwnReceivedAssetCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return openapi.GetOwnReceivedAssetComment401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if !caller.Can(capPostsComment) && !caller.Can(capSystemAdmin) {
		return openapi.GetOwnReceivedAssetComment403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	}
	id := uuid.UUID(req.Id)
	var body string
	var found bool
	err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		c, ok, err := ReadOwnAssetComment(ctx, tx, caller.UserRef, id)
		if errors.Is(err, errMalformedOwnAssetComment) {
			return nil // malformed retained metadata: the uniform 404
		}
		if err != nil || !ok {
			return err
		}
		record, err := uuid.Parse(c.RecordID)
		if err != nil {
			return nil
		}
		target, d, err := ReadableCommentTarget(ctx, tx, caller.UserRef, record)
		if err != nil || !boundToRecord(c, target, d) {
			return err
		}
		body, err = ownAssetCommentBody(ctx, tx, caller.UserRef, id, c)
		if errors.Is(err, errMalformedOwnAssetComment) {
			return nil // no recorded text: the uniform 404
		}
		found = err == nil
		return err
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return openapi.GetOwnReceivedAssetComment404JSONResponse{NotFoundJSONResponse: ownAssetCommentNotFound()}, nil
	}
	return openapi.GetOwnReceivedAssetComment200JSONResponse{Body: openapi.OwnReceivedAssetCommentBody{Body: body},
		Headers: openapi.GetOwnReceivedAssetComment200ResponseHeaders{CacheControl: noStore()}}, nil
}

// EditOwnReceivedAssetComment records the caller's edit of their own comment
// record id on a received asset (#1608): a federation v1 Update of that
// comment (#1572), with the new text.
//
// The gates are a new comment's and the comment's own: 401 anonymous; 403
// without posts.comment (system.admin also passes that check and no other);
// 400 a missing, blank or too long body (the same trim and rune bound as a
// new comment); then, in one activity transaction, the same lock as a
// retraction (LockOwnAssetComment: only the caller's own complete comment
// Create that is not retracted, so an edit and a retraction of one comment
// are serialized), and the comment's own received record (the Create's
// recorded record id) must still be one the caller may comment on now,
// decided under AuthorizeComment's locks over the grants this transaction
// holds, with exactly the peer, asset URI and recipient the Create was bound
// and addressed to (boundToRecord). Anything else is the same 404, with
// nothing recorded and nothing said about the record or its asset: another
// user's record, a missing, incomplete or retracted Create, a retained Create
// whose stored metadata is malformed (errMalformedOwnAssetComment), an
// unavailable, superseded or withdrawn record, a view-only or ended grant.
//
// The Update is built by the comment Update emitter
// (emit.UpdateReceivedAssetComment), bound to the recorded Create (its id,
// its `to`, the comment's internal identity and received record), with a
// published time strictly after the comment's previous edit
// (activities.NextCommentEditPublished). Like the Create it carries the
// internal target_peer_id, target_uri and asset kind, never wire members, so
// the resolver rechecks that peer, a live direct asset grant from it at
// comment scope covering the author and the canonical recipient before
// anything is queued, and addresses it only to the Create's own recipients
// on that peer. No notification. The minted Update must carry exactly the
// Create's recorded actor and comment URI: otherwise it would not be that
// comment's edit, and the request is the same 404 with nothing recorded.
// This instance's public base URL is needed to mint it, and a database
// failure or an unwired recorder fails the request as before. 204 means the
// edit is recorded here; delivery is asynchronous.
func (h *Handler) EditOwnReceivedAssetComment(ctx context.Context, req openapi.EditOwnReceivedAssetCommentRequestObject) (openapi.EditOwnReceivedAssetCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return openapi.EditOwnReceivedAssetComment401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if !caller.Can(capPostsComment) && !caller.Can(capSystemAdmin) {
		return openapi.EditOwnReceivedAssetComment403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	}
	bad := func(msg string) openapi.EditOwnReceivedAssetComment400JSONResponse {
		return openapi.EditOwnReceivedAssetComment400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg}}
	}
	if req.Body == nil {
		return bad("missing body"), nil
	}
	body := strings.TrimSpace(req.Body.Body)
	if body == "" {
		return bad("body is required"), nil
	}
	if utf8.RuneCountInString(body) > maxCommentRunes {
		return bad("body is too long"), nil
	}
	if h.Activities == nil || h.SiteBaseURL == nil {
		return nil, errCommentRecorderNotWired
	}
	base := h.SiteBaseURL(ctx)
	id := uuid.UUID(req.Id)
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		c, ok, err := LockOwnAssetComment(ctx, tx, caller.UserRef, id)
		if errors.Is(err, errMalformedOwnAssetComment) {
			return activities.EmissionInput{}, errEditRefused
		}
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			return activities.EmissionInput{}, errEditRefused
		}
		record, err := uuid.Parse(c.RecordID)
		if err != nil {
			return activities.EmissionInput{}, errEditRefused
		}
		target, d, err := AuthorizeComment(ctx, tx, caller.UserRef, record)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !boundToRecord(c, target, d) {
			return activities.EmissionInput{}, errEditRefused
		}
		if base == "" {
			return activities.EmissionInput{}, errCommentNoBaseURL
		}
		published, err := activities.NextCommentEditPublished(ctx, tx, caller.UserRef, c.CommentID)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		em := emit.UpdateReceivedAssetComment(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base},
			c.CommentID, c.RecordID, c.ActivityURI, c.To, body, published)
		if em.Activity.ActorURI != c.ActorURI || em.Activity.Object == nil || em.Activity.Object.URI != c.ObjectURI {
			return activities.EmissionInput{}, errEditRefused
		}
		// Internal, as on the Create: the peer, asset and kind the resolver
		// rechecks before queueing (never wire members).
		em.Activity.Payload["target_peer_id"] = c.PeerID.String()
		em.Activity.Payload["target_uri"] = c.TargetURI
		em.Activity.Payload[emit.TargetObjectKindKey] = "asset"
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if errors.Is(err, errEditRefused) {
		return openapi.EditOwnReceivedAssetComment404JSONResponse{NotFoundJSONResponse: ownAssetCommentNotFound()}, nil
	}
	if err != nil {
		return nil, err
	}
	return openapi.EditOwnReceivedAssetComment204Response{Headers: openapi.EditOwnReceivedAssetComment204ResponseHeaders{CacheControl: noStore()}}, nil
}
