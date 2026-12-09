// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// Handler serves GET /federation/received-posts and
// GET /federation/received-posts/{id} (#1608, proposed). Every answer,
// refusals included, is Cache-Control: no-store: each is decided on its
// request, a cached refusal would hide a later regrant and a cached
// answer would outlive its grant.
type Handler struct {
	Service Service
}

func callerRef(ctx context.Context) int64 {
	if id := auth.IdentityFromContext(ctx); id != nil && id.UserRef > 0 {
		return id.UserRef
	}
	return 0
}

// noStoreJSON writes status and body as JSON with Cache-Control: no-store.
func noStoreJSON(w http.ResponseWriter, status int, body any) error {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(body)
}

type listResponse struct {
	status int
	body   any
}

func (r listResponse) VisitListReceivedPostsResponse(w http.ResponseWriter) error {
	return noStoreJSON(w, r.status, r.body)
}

type getResponse struct {
	status int
	body   any
}

func (r getResponse) VisitGetReceivedPostResponse(w http.ResponseWriter) error {
	return noStoreJSON(w, r.status, r.body)
}

var (
	unauthorized = openapi.UnauthorizedJSONResponse{Error: "authentication required"}
	notFound     = openapi.NotFoundJSONResponse{Error: "received post not found"}
)

func (p authorizedPost) wire() openapi.ReceivedPost {
	return openapi.ReceivedPost{
		Id: p.id, PeerId: p.peerID, ObjectUri: p.objectURI, AuthorActorUri: p.author,
		Title: p.title, Description: p.desc, CommentsEnabled: p.commentsEnabled,
		PublishedAt: p.published, UpdatedAt: p.updated,
	}
}

// listLimit bounds one list answer; authorisation is applied before it.
const listLimit = 200

// readTx runs fn in one read-only, repeatable-read transaction, so the
// authorised post and the conversation it shows are read from one
// snapshot of the grants.
func (h *Handler) readTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, h.Service.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, fn)
}

// ListReceivedPosts lists the received posts the caller may read now,
// newest first.
func (h *Handler) ListReceivedPosts(ctx context.Context, _ openapi.ListReceivedPostsRequestObject) (openapi.ListReceivedPostsResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return listResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	items := []openapi.ReceivedPost{}
	err := h.readTx(ctx, func(tx pgx.Tx) error {
		posts, err := h.Service.Authorized(ctx, tx, caller, nil, listLimit)
		for _, p := range posts {
			items = append(items, p.wire())
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return listResponse{http.StatusOK, openapi.ReceivedPostList{Items: items}}, nil
}

// GetReceivedPost returns one received post and, while both its original
// grant and its current one cover comment scope, the conversation
// delivered under that grant, from the same read.
func (h *Handler) GetReceivedPost(ctx context.Context, req openapi.GetReceivedPostRequestObject) (openapi.GetReceivedPostResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return getResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	id := uuid.UUID(req.Id)
	var out *openapi.ReceivedPostDetail
	err := h.readTx(ctx, func(tx pgx.Tx) error {
		posts, err := h.Service.Authorized(ctx, tx, caller, &id, 1)
		if err != nil || len(posts) == 0 {
			return err
		}
		p := posts[0]
		d := openapi.ReceivedPostDetail{Post: p.wire(), ConversationVisible: p.conversation, Comments: []openapi.ReceivedPostComment{}}
		if p.conversation {
			rows, err := tx.Query(ctx, `SELECT activity_uri, actor_uri, content, parent_activity_uri, published_at
				 FROM federation_received_post_comments
				 WHERE received_post_id = $1 AND peer_id = $2 AND grant_activity_uri = $3
				   AND deleted_at IS NULL
				 ORDER BY published_at, activity_uri`, p.id, p.peerID, p.grantURI)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var c openapi.ReceivedPostComment
				if err := rows.Scan(&c.ActivityUri, &c.ActorUri, &c.Content, &c.InReplyTo, &c.PublishedAt); err != nil {
					return err
				}
				d.Comments = append(d.Comments, c)
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		out = &d
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return getResponse{http.StatusNotFound, notFound}, nil
	}
	return getResponse{http.StatusOK, *out}, nil
}

func jsonString(raw json.RawMessage, out *string) error {
	return json.Unmarshal(raw, out)
}
