// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// A signed-in user's own Likes of received assets (#1608, ADR 0108's
// retraction surface): the list of those not withdrawn, and the withdrawal
// of one by its Like record id. Both read only the caller's own Like rows
// (like.go records them), never a received record, a grant or a peer, so the
// author can still list and withdraw a Like after the share has ended, the
// record was superseded or withdrawn, or no record of the asset is held any
// more. The withdrawal is the same one the asset page's DELETE makes
// (withdrawLike): the same row lock, Undo, recipients and tier. Likes of
// received posts have their own surface and are never read here.

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// ownLikeSQL selects caller's ($1) Like record $2 when it is not withdrawn,
// by that exact id and actor, as l, for lockLike: the same row activeLikeSQL
// names for the asset page's withdrawal. It reads no received record and no
// grant, and never another user's Like: an unknown id, a Like already
// withdrawn and another user's Like select nothing alike. A Like withdrawn
// earlier keeps its row withdrawn, so its id never selects a Like recorded
// later for the same asset (a new row with its own id).
const ownLikeSQL = `SELECT l.id, l.like_activity_uri, l.recipient_uri
	  FROM federation_received_asset_likes l
	 WHERE l.id = $2 AND l.actor_user_ref = $1 AND l.withdrawn_at IS NULL`

// OwnAssetLike is one of a caller's Likes of a received asset that is not
// withdrawn, as the caller's own list shows it: only the Like record's id
// and when it was recorded.
type OwnAssetLike struct {
	ID      uuid.UUID
	LikedAt time.Time
}

// OwnAssetLikes lists, inside tx, caller's own Likes of received assets that
// are not withdrawn, newest first by liked_at and then id, at most limit of
// them and only those after (afterAt, afterID) when afterAt is set. It reads
// the caller's Like rows alone.
func OwnAssetLikes(ctx context.Context, tx pgx.Tx, caller int64, afterAt *time.Time, afterID uuid.UUID, limit int) ([]OwnAssetLike, error) {
	if caller <= 0 || limit <= 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT id, liked_at FROM federation_received_asset_likes
		 WHERE actor_user_ref = $1 AND withdrawn_at IS NULL
		   AND ($2::timestamptz IS NULL OR (liked_at, id) < ($2::timestamptz, $3::uuid))
		 ORDER BY liked_at DESC, id DESC
		 LIMIT $4`, caller, afterAt, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: own likes: %w", err)
	}
	defer rows.Close()
	var out []OwnAssetLike
	for rows.Next() {
		var l OwnAssetLike
		if err := rows.Scan(&l.ID, &l.LikedAt); err != nil {
			return nil, fmt.Errorf("receivedassets: own likes: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedassets: own likes: %w", err)
	}
	return out, nil
}

// ListOwnReceivedAssetLikes answers the caller's own Likes of received
// assets that are not withdrawn (#1608): 401 anonymous, 400 for a limit
// outside 1 to 200 or a malformed cursor, else a page newest first (default
// 50) with the received-asset list's cursor, each item only an id and when
// it was recorded. Read from one read-only transaction of the caller's own
// Like rows alone; needs no capability.
func (h *Handler) ListOwnReceivedAssetLikes(ctx context.Context, req openapi.ListOwnReceivedAssetLikesRequestObject) (openapi.ListOwnReceivedAssetLikesResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return openapi.ListOwnReceivedAssetLikes401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	limit := 50
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	if limit < 1 || limit > 200 {
		return openapi.ListOwnReceivedAssetLikes400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "limit must be 1 to 200"}}, nil
	}
	var afterAt *time.Time
	afterID := uuid.Nil
	if req.Params.Cursor != nil && *req.Params.Cursor != "" {
		at, id, err := decodeCursor(*req.Params.Cursor)
		if err != nil {
			return openapi.ListOwnReceivedAssetLikes400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "invalid cursor"}}, nil
		}
		afterAt, afterID = &at, id
	}
	var likes []OwnAssetLike
	err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		likes, err = OwnAssetLikes(ctx, tx, caller, afterAt, afterID, limit+1)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := openapi.OwnReceivedAssetLikeList{Items: []openapi.OwnReceivedAssetLike{}}
	for i, l := range likes {
		if i == limit {
			next := encodeCursor(likes[i-1].LikedAt, likes[i-1].ID)
			out.NextCursor = &next
			break
		}
		out.Items = append(out.Items, openapi.OwnReceivedAssetLike{Id: l.ID, LikedAt: l.LikedAt})
	}
	return openapi.ListOwnReceivedAssetLikes200JSONResponse{Body: out,
		Headers: openapi.ListOwnReceivedAssetLikes200ResponseHeaders{CacheControl: noStore()}}, nil
}

// WithdrawOwnReceivedAssetLike withdraws the caller's own Like record id, if
// it is one that is not withdrawn (#1608), exactly as UnlikeReceivedAsset
// withdraws a Like (withdrawLike: the same row lock, the same Undo to the
// recorded recipient, recorded with the withdrawn marker in one
// transaction), but keyed by the Like record (ownLikeSQL): no received
// record or grant is read, so it works after the share has ended or when no
// record of the asset is held any more.
//
// 401 anonymous; otherwise 204 when there was nothing to withdraw (an
// unknown id, another user's Like, one already withdrawn), which needs no
// activities writer or public base URL. A matching Like needs both: when
// either is missing, nothing is recorded and the request fails.
func (h *Handler) WithdrawOwnReceivedAssetLike(ctx context.Context, req openapi.WithdrawOwnReceivedAssetLikeRequestObject) (openapi.WithdrawOwnReceivedAssetLikeResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return openapi.WithdrawOwnReceivedAssetLike401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if err := h.withdrawLike(ctx, caller, ownLikeSQL, uuid.UUID(req.Id)); err != nil {
		return nil, err
	}
	return openapi.WithdrawOwnReceivedAssetLike204Response{Headers: openapi.WithdrawOwnReceivedAssetLike204ResponseHeaders{CacheControl: noStore()}}, nil
}
