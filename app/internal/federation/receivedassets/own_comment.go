// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// A signed-in user's own top-level comments on received assets (#1608, ADR
// 0108's retraction surface): the list of those not retracted, and the
// retraction of one, the federation v1 Delete of that comment (#1572). Both
// read only the caller's own recorded comment Creates (comment.go records
// them), never the received record, a grant or a peer, so the author can
// still list and retract after the share has ended, the record was
// superseded or withdrawn, or the posting capability was lost. Comments on
// received posts and on local posts have their own surfaces and are never
// read here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// ownAssetCommentSQL selects, as activities a, caller's ($1) own comments
// on received assets: the local Create of a comment by that exact local user
// carrying the complete binding CreateReceivedAssetComment records with it:
// the asset kind (emit.TargetObjectKindKey), the local received record
// (emit.ReceivedAssetIDKey), the owning peer (target_peer_id) and the
// asset's URI on it (target_uri), each a non-empty string; no post key (a
// comment on a received or local post records target_post_id); the
// comment's local object URI and identity; and exactly one recorded
// recipient, a non-empty JSON string. A comment on a post, another user's,
// an external activity or a record missing any of these is never selected.
//
// to_uris has no shape constraint in storage, so its shape is read in a
// CASE, in order: not an array (or SQL NULL), then not exactly one member,
// are each false before jsonb_array_length or the member is read, so no
// stored value makes the statement fail. The list and the withdrawal both
// use this one predicate.
const ownAssetCommentSQL = `a.source = 'local' AND a.activity_type = 'Create' AND a.object_kind = 'comment'
	   AND a.actor_user_ref = $1
	   AND a.payload->>'` + emit.TargetObjectKindKey + `' = 'asset'
	   AND jsonb_typeof(a.payload->'` + emit.ReceivedAssetIDKey + `') = 'string' AND a.payload->>'` + emit.ReceivedAssetIDKey + `' <> ''
	   AND jsonb_typeof(a.payload->'target_peer_id') = 'string' AND a.payload->>'target_peer_id' <> ''
	   AND jsonb_typeof(a.payload->'target_uri') = 'string' AND a.payload->>'target_uri' <> ''
	   AND NOT (a.payload ? 'target_post_id')
	   AND a.object_uri IS NOT NULL AND a.object_uri <> '' AND a.object_local_id IS NOT NULL AND a.object_local_id <> ''
	   AND CASE WHEN a.to_uris IS NULL OR jsonb_typeof(a.to_uris) <> 'array' THEN FALSE
	            WHEN jsonb_array_length(a.to_uris) <> 1 THEN FALSE
	            ELSE jsonb_typeof(a.to_uris->0) = 'string' AND a.to_uris->>0 <> '' END`

// ownAssetCommentRetractedSQL is true when the comment Create a has been
// retracted: its own actor recorded a local Delete of a comment naming
// that Create (create_activity_uri), as RetractOwnReceivedAssetComment
// records it.
const ownAssetCommentRetractedSQL = `EXISTS (SELECT 1 FROM activities d
	   WHERE d.source = 'local' AND d.activity_type = 'Delete' AND d.object_kind = 'comment'
	     AND d.actor_user_ref = a.actor_user_ref AND d.payload->>'create_activity_uri' = a.activity_uri)`

// OwnAssetComment is one of a caller's comments on a received asset that is
// not retracted, as the caller's own list shows it: only the Create's id and
// when it was recorded, never its text, the asset, its peer or recipient.
type OwnAssetComment struct {
	ID         uuid.UUID
	RecordedAt time.Time
}

// OwnAssetComments lists, inside tx, caller's own comments on received
// assets that are not retracted, newest first by recorded time (the
// Create's published_at) and then id, at most limit of them and only those
// after (afterAt, afterID) when afterAt is set.
func OwnAssetComments(ctx context.Context, tx pgx.Tx, caller int64, afterAt *time.Time, afterID uuid.UUID, limit int) ([]OwnAssetComment, error) {
	if caller <= 0 || limit <= 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT a.id, a.published_at FROM activities a
		 WHERE `+ownAssetCommentSQL+` AND NOT `+ownAssetCommentRetractedSQL+`
		   AND ($2::timestamptz IS NULL OR (a.published_at, a.id) < ($2::timestamptz, $3::uuid))
		 ORDER BY a.published_at DESC, a.id DESC
		 LIMIT $4`, caller, afterAt, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: own comments: %w", err)
	}
	defer rows.Close()
	var out []OwnAssetComment
	for rows.Next() {
		var c OwnAssetComment
		if err := rows.Scan(&c.ID, &c.RecordedAt); err != nil {
			return nil, fmt.Errorf("receivedassets: own comments: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedassets: own comments: %w", err)
	}
	return out, nil
}

// OwnAssetCommentCreate is a caller's comment Create on a received asset
// that is not retracted, locked by LockOwnAssetComment, as it was recorded:
// what its Delete must name, carry and be addressed to.
type OwnAssetCommentCreate struct {
	ActivityURI string    // the Create's id, which the Delete names
	ActorURI    string    // the Create's actor, which the Delete must carry
	ObjectURI   string    // the comment's local object URI, which the Delete must carry
	CommentID   string    // the comment's internal identity (object_local_id)
	RecordID    string    // the local received asset record (emit.ReceivedAssetIDKey)
	PeerID      uuid.UUID // the owning peer it was bound to (target_peer_id)
	TargetURI   string    // the asset's URI on that peer (target_uri)
	To          []string  // the Create's recorded to: the canonical recipient
}

// errMalformedOwnAssetComment: a matching own comment Create whose recorded
// metadata cannot produce its withdrawal. Nothing is marked or emitted.
var errMalformedOwnAssetComment = errors.New("receivedassets: own comment: the recorded Create cannot be withdrawn")

// LockOwnAssetComment finds, inside tx, caller's own comment Create id on a
// received asset (ownAssetCommentSQL) and locks that exact row FOR NO KEY
// UPDATE, which a concurrent withdrawal of it waits on. Only then, in a
// statement of its own, it reads whether that Create was already retracted,
// so a concurrent withdrawal that held the lock and committed its Delete is
// seen. ok false for an unknown id, another user's record, a comment on a
// post or one already retracted, all alike. A selected record whose
// metadata is inconsistent (a peer that is not a uuid, a record id that is
// not one, a target that is not an https URI, a recipient that is not a
// canonical actor of the target's origin) fails closed
// (errMalformedOwnAssetComment): no identity or recipient is invented.
func LockOwnAssetComment(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (OwnAssetCommentCreate, bool, error) {
	return ownAssetComment(ctx, tx, caller, id, true)
}

// ReadOwnAssetComment is LockOwnAssetComment for a read: the same record,
// rule, retraction check and validation, taking no lock, so it can run in a
// read-only transaction. Its answer holds for that transaction's snapshot;
// anything recorded must use LockOwnAssetComment.
func ReadOwnAssetComment(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (OwnAssetCommentCreate, bool, error) {
	return ownAssetComment(ctx, tx, caller, id, false)
}

// ownAssetComment is LockOwnAssetComment and ReadOwnAssetComment: lock is
// whether the Create row is locked FOR NO KEY UPDATE before the retraction
// is read.
func ownAssetComment(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID, lock bool) (OwnAssetCommentCreate, bool, error) {
	if caller <= 0 {
		return OwnAssetCommentCreate{}, false, nil
	}
	forUpdate := ""
	if lock {
		forUpdate = "\n\t\t FOR NO KEY UPDATE"
	}
	var c OwnAssetCommentCreate
	var to []byte
	var peer string
	err := tx.QueryRow(ctx, `SELECT a.activity_uri, a.actor_uri, a.object_uri, a.object_local_id, a.to_uris,
		       a.payload->>'`+emit.ReceivedAssetIDKey+`', a.payload->>'target_peer_id', a.payload->>'target_uri'
		  FROM activities a
		 WHERE a.id = $2 AND `+ownAssetCommentSQL+forUpdate, caller, id).Scan(&c.ActivityURI, &c.ActorURI, &c.ObjectURI, &c.CommentID, &to, &c.RecordID, &peer, &c.TargetURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnAssetCommentCreate{}, false, nil
	}
	if err != nil {
		return OwnAssetCommentCreate{}, false, fmt.Errorf("receivedassets: own comment: %w", err)
	}
	var retracted bool
	if err := tx.QueryRow(ctx, `SELECT `+ownAssetCommentRetractedSQL+` FROM activities a WHERE a.id = $1`, id).Scan(&retracted); err != nil {
		return OwnAssetCommentCreate{}, false, fmt.Errorf("receivedassets: own comment retracted: %w", err)
	}
	if retracted {
		return OwnAssetCommentCreate{}, false, nil
	}
	peerID, perr := uuid.Parse(peer)
	_, rerr := uuid.Parse(c.RecordID)
	origin := federation.OriginOf(c.TargetURI)
	if perr != nil || rerr != nil || origin == "" || c.ActivityURI == "" || c.ActorURI == "" ||
		json.Unmarshal(to, &c.To) != nil || len(c.To) != 1 {
		return OwnAssetCommentCreate{}, false, errMalformedOwnAssetComment
	}
	if _, ok := federation.LocalUsername(c.To[0], origin); !ok {
		return OwnAssetCommentCreate{}, false, errMalformedOwnAssetComment
	}
	c.PeerID = peerID
	return c, true, nil
}

// errOwnCommentUnchanged rolls the retraction transaction back with nothing
// recorded: there was nothing to retract.
var errOwnCommentUnchanged = errors.New("receivedassets: own comment unchanged")

// ListOwnReceivedAssetComments answers the caller's own comments on
// received assets that are not retracted (#1608): 401 anonymous, 400 for a
// limit outside 1 to 200 or a malformed cursor, else a page newest first
// (default 50) with the received-asset list's cursor, each item only an id
// and when it was recorded. Read from one read-only transaction of the
// caller's own records alone; needs no capability.
func (h *Handler) ListOwnReceivedAssetComments(ctx context.Context, req openapi.ListOwnReceivedAssetCommentsRequestObject) (openapi.ListOwnReceivedAssetCommentsResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return openapi.ListOwnReceivedAssetComments401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	limit := 50
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	if limit < 1 || limit > 200 {
		return openapi.ListOwnReceivedAssetComments400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "limit must be 1 to 200"}}, nil
	}
	var afterAt *time.Time
	afterID := uuid.Nil
	if req.Params.Cursor != nil && *req.Params.Cursor != "" {
		at, id, err := decodeCursor(*req.Params.Cursor)
		if err != nil {
			return openapi.ListOwnReceivedAssetComments400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "invalid cursor"}}, nil
		}
		afterAt, afterID = &at, id
	}
	var comments []OwnAssetComment
	err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		comments, err = OwnAssetComments(ctx, tx, caller, afterAt, afterID, limit+1)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := openapi.OwnReceivedAssetCommentList{Items: []openapi.OwnReceivedAssetComment{}}
	for i, c := range comments {
		if i == limit {
			next := encodeCursor(comments[i-1].RecordedAt, comments[i-1].ID)
			out.NextCursor = &next
			break
		}
		out.Items = append(out.Items, openapi.OwnReceivedAssetComment{Id: c.ID, RecordedAt: c.RecordedAt})
	}
	return openapi.ListOwnReceivedAssetComments200JSONResponse{Body: out,
		Headers: openapi.ListOwnReceivedAssetComments200ResponseHeaders{CacheControl: noStore()}}, nil
}

// RetractOwnReceivedAssetComment retracts the caller's own comment record
// id on a received asset, if it is one that is not retracted (#1608).
//
// The retraction is the federation v1 Delete of that comment (#1572), built
// by the comment Delete emitter (emit.DeleteReceivedAssetComment): it names
// the Create (create_activity_uri), is addressed to that Create's recorded
// `to` (its canonical recipient) and carries the comment's internal
// identity and local received record as the Create recorded them, and no
// post id. It is recorded in one activity transaction that first locks that
// exact Create and reads, after the lock, that it was not already retracted
// (LockOwnAssetComment), so concurrent retractions record one Delete. The
// outbox sends it to exactly the recipients the Create was queued for, at
// their recorded tier (Resolver.priorRecipients); no grant, readable record
// or capability is needed.
//
// 401 anonymous; otherwise 204 when there was nothing to retract (an unknown
// id, another user's record, a comment on a post, one already retracted),
// which needs no activities writer or public base URL. A matching record
// needs both, and the Delete minted under the base URL must carry exactly
// the Create's recorded actor and comment URI: when either is missing, the
// recorded metadata is inconsistent, or either differs, the transaction
// rolls back with nothing recorded and the request fails.
func (h *Handler) RetractOwnReceivedAssetComment(ctx context.Context, req openapi.RetractOwnReceivedAssetCommentRequestObject) (openapi.RetractOwnReceivedAssetCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return openapi.RetractOwnReceivedAssetComment401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	id := uuid.UUID(req.Id)
	done := openapi.RetractOwnReceivedAssetComment204Response{Headers: openapi.RetractOwnReceivedAssetComment204ResponseHeaders{CacheControl: noStore()}}
	if h.Activities == nil || h.SiteBaseURL == nil {
		// No recorder: a no-op is still a no-op; a comment to retract is a
		// wiring fault.
		var found bool
		if err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM activities a WHERE a.id = $2 AND `+ownAssetCommentSQL+`
				 AND NOT `+ownAssetCommentRetractedSQL+`)`, caller.UserRef, id).Scan(&found)
		}); err != nil {
			return nil, fmt.Errorf("receivedassets: own comment lookup: %w", err)
		}
		if found {
			return nil, errCommentRecorderNotWired
		}
		return done, nil
	}
	base := h.SiteBaseURL(ctx)
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		c, ok, err := LockOwnAssetComment(ctx, tx, caller.UserRef, id)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			return activities.EmissionInput{}, errOwnCommentUnchanged
		}
		if base == "" {
			return activities.EmissionInput{}, errCommentNoBaseURL
		}
		em := emit.DeleteReceivedAssetComment(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base},
			c.CommentID, c.RecordID, c.ActivityURI, c.To)
		// The Delete names the Create by its recorded identity; one minted
		// under another actor or comment URI (a changed origin or username)
		// would not be that comment's, and is never invented.
		if em.Activity.ActorURI != c.ActorURI || em.Activity.Object == nil || em.Activity.Object.URI != c.ObjectURI {
			return activities.EmissionInput{}, errMalformedOwnAssetComment
		}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if err != nil && !errors.Is(err, errOwnCommentUnchanged) {
		return nil, err
	}
	return done, nil
}
