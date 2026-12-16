// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// Handler serves GET /federation/received-posts,
// GET /federation/received-posts/{id},
// POST /federation/received-posts/{id}/comments and
// GET, POST and DELETE /federation/received-posts/{id}/like, and the
// author's own contributions: GET /federation/received-post-contributions/likes,
// DELETE /federation/received-post-contributions/likes/{id},
// GET /federation/received-post-contributions/comments,
// DELETE, PATCH and GET /federation/received-post-contributions/comments/{id}
// (#1608, proposed). Every
// answer, refusals included, is Cache-Control: no-store: each is decided
// on its request, a cached refusal would hide a later regrant and a
// cached answer would outlive its grant.
type Handler struct {
	Service Service
	// Activities records a comment's Create, a Like or its Undo in the
	// transaction that authorises it (the writer every social handler
	// uses). BaseURL is this instance's public origin, which the caller's
	// actor and the activity id are minted under. Each is refused (500)
	// while either is unset.
	Activities *activities.Writer
	BaseURL    func(context.Context) string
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
// delivered under that grant, from the same read: its comments and
// conversation_like_count, the number of distinct origin actors with an
// active (not undone) conversation Like of this record under its own grant
// (§16.8). Several active Likes of one actor count once; no actor and no
// other grant's Like is shown or counted. A view-only answer omits the
// count, as it shows no comments. A record of a grant bound to one user
// shows the comments delivered sealed to that user under it, and the count
// of the Likes delivered sealed to that user under it (#1608, 00131): its
// own grant's associations only, zero included.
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
			// #1608 (00126): the conversation of exactly this record's
			// grant, through its associations, with what that grant shows.
			rows, err := tx.Query(ctx, `SELECT c.activity_uri, c.actor_uri, a.content, c.parent_activity_uri, c.published_at
				 FROM federation_received_comment_associations a
				 JOIN federation_received_post_comments c ON c.id = a.comment_id
				 WHERE a.received_post_id = $1 AND c.peer_id = $2 AND a.grant_activity_uri = $3
				   AND a.deleted_at IS NULL
				 ORDER BY c.published_at, c.activity_uri`, p.id, p.peerID, p.grantURI)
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
			var likes int
			if err := tx.QueryRow(ctx, `SELECT count(DISTINCT l.actor_uri)
				 FROM federation_received_conversation_like_associations a
				 JOIN federation_received_conversation_likes l ON l.id = a.like_id
				 WHERE a.received_post_id = $1 AND l.peer_id = $2 AND a.grant_activity_uri = $3
				   AND a.undone_at IS NULL`, p.id, p.peerID, p.grantURI).Scan(&likes); err != nil {
				return err
			}
			d.ConversationLikeCount = &likes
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

type createCommentResponse struct {
	status int
	body   any
}

func (r createCommentResponse) VisitCreateReceivedPostCommentResponse(w http.ResponseWriter) error {
	return noStoreJSON(w, r.status, r.body)
}

// The capabilities social.CapPostsComment and social.CapSystemAdmin name,
// checked as CreatePostComment checks them.
const (
	capPostsComment = "posts.comment"
	capSystemAdmin  = "system.admin"
)

// maxCommentRunes is CommentCreate's and ReceivedPostCommentCreate's
// maxLength.
const maxCommentRunes = 10000

// commentsDisabled is the stable error value CreatePostComment answers a
// post that takes no comments with.
const commentsDisabled = "comments_disabled"

// errCommentRefused rolls the comment transaction back before anything is
// recorded; the decision it carries becomes the response.
var errCommentRefused = errors.New("receivedposts: comment refused")

// CreateReceivedPostComment records the caller's comment on a received
// post, top-level or a reply to a comment of its conversation, and leaves
// it to the outbox to send to the post's own peer (#1608).
//
// The gate order is CreatePostComment's: 401 anonymous, 403 no
// capability, 400 empty body (or an empty in_reply_to), then, in the
// recording transaction, AuthorizeComment: 404 not readable (the read's
// own answer), 403 below comment scope, 409 comments disabled. Nothing
// about the comment's target comes from the request: the actor is the
// session's user and the peer, the target and its author are the
// received record's.
//
// A reply's in_reply_to is only looked up, never trusted: once the
// comment is allowed, LockConversationParent must find it, in the same
// transaction, among the comments this record's conversation shows (the
// record's peer and own grant, not deleted), and holds that association
// until the reply is recorded. Otherwise the answer is the same 404 as an
// unknown post and nothing is recorded; a reply is never recorded as a
// top-level comment instead. The parent's exact id becomes the Create's
// in_reply_to_uri, the v1 wire inReplyTo (spec v1 §7.5.5).
//
// The comment is the federation v1 comment Create the comment gate
// (#1604) sends, built by the same emitter and recorded by the same
// writer: `object` is the post's URI on its peer and `to` its author
// there. It is recorded with the authorised peer's id as target_peer_id,
// so the outbox, asynchronously after the 201, addresses it to exactly
// that peer while it is enabled, connected and the post's origin
// (Resolver.commentRecipient), and that peer decides from its own shares
// (#1570). It is not a conversation-1 delivery and adds nothing to that
// profile. No notification fires here: the post's author is on the peer.
func (h *Handler) CreateReceivedPostComment(ctx context.Context, req openapi.CreateReceivedPostCommentRequestObject) (openapi.CreateReceivedPostCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return createCommentResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	if !caller.Can(capPostsComment) && !caller.Can(capSystemAdmin) {
		return createCommentResponse{http.StatusForbidden, openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	}
	if req.Body == nil {
		return createCommentResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "missing body"}}, nil
	}
	body := strings.TrimSpace(req.Body.Body)
	if body == "" {
		return createCommentResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "body is required"}}, nil
	}
	if utf8.RuneCountInString(body) > maxCommentRunes {
		return createCommentResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "body is too long"}}, nil
	}
	// The parent is named exactly as the conversation shows it: never
	// trimmed or rewritten, and present only for a reply.
	var parentURI string
	if req.Body.InReplyTo != nil {
		if *req.Body.InReplyTo == "" {
			return createCommentResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "in_reply_to must not be empty"}}, nil
		}
		parentURI = *req.Body.InReplyTo
	}
	if h.Activities == nil || h.BaseURL == nil {
		return nil, errors.New("receivedposts: comment recording is not wired")
	}
	base := h.BaseURL(ctx)
	if base == "" {
		return nil, errors.New("receivedposts: no public base URL to mint the comment under")
	}
	id := uuid.UUID(req.Id)
	var decision CommentDecision
	var created openapi.ReceivedPostCommentCreated
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		target, d, err := h.Service.AuthorizeComment(ctx, tx, caller.UserRef, id)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if d != CommentAllowed {
			decision = d
			return activities.EmissionInput{}, errCommentRefused
		}
		ref := emit.CommentRef{
			ID:            uuid.NewString(),
			PostID:        target.ReceivedID.String(),
			PostTitle:     target.Title,
			PostAuthorURI: target.AuthorURI,
			Body:          body,
			TargetURI:     target.ObjectURI,
		}
		if parentURI != "" {
			ok, err := h.Service.LockConversationParent(ctx, tx, target, parentURI)
			if err != nil {
				return activities.EmissionInput{}, err
			}
			if !ok {
				decision = CommentNotFound
				return activities.EmissionInput{}, errCommentRefused
			}
			// A reply (the received conversation keeps no depth of its
			// own), to exactly the parent's Create id on the wire.
			ref.ParentURI, ref.Depth = parentURI, 1
		}
		em := emit.CreateComment(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base}, ref)
		// Bound to the peer the post came from, as AuthorizeComment
		// authorised it: the internal target_peer_id the dispatcher reads
		// (as for a Like, #1611), never a wire member.
		em.Activity.Payload["target_peer_id"] = target.PeerID.String()
		created = openapi.ReceivedPostCommentCreated{ReceivedPostId: target.ReceivedID, ActivityUri: em.Activity.ActivityURI, Content: body}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if errors.Is(err, errCommentRefused) {
		switch decision {
		case CommentOutOfScope:
			return createCommentResponse{http.StatusForbidden, openapi.ForbiddenJSONResponse{Error: "commenting on this received post is not allowed"}}, nil
		case CommentsDisabled:
			return createCommentResponse{http.StatusConflict, openapi.Error{Error: commentsDisabled}}, nil
		default:
			return createCommentResponse{http.StatusNotFound, notFound}, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return createCommentResponse{http.StatusCreated, created}, nil
}

type likeResponse struct {
	status int
	body   any
}

func (r likeResponse) VisitLikeReceivedPostResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r likeResponse) VisitUnlikeReceivedPostResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r likeResponse) write(w http.ResponseWriter) error {
	if r.body == nil {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(r.status)
		return nil
	}
	return noStoreJSON(w, r.status, r.body)
}

func (r likeResponse) VisitGetReceivedPostLikeResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r likeResponse) VisitListOwnReceivedPostLikesResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r likeResponse) VisitWithdrawOwnReceivedPostLikeResponse(w http.ResponseWriter) error {
	return r.write(w)
}

// likeResponse also writes the own-comment list and retraction: every
// answer is no-store, an empty one has no body.
func (r likeResponse) VisitListOwnReceivedPostCommentsResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r likeResponse) VisitRetractOwnReceivedPostCommentResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r likeResponse) VisitEditOwnReceivedPostCommentResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r likeResponse) VisitGetOwnReceivedPostCommentResponse(w http.ResponseWriter) error {
	return r.write(w)
}

// GetReceivedPostLike answers whether the caller has a Like that is not
// withdrawn of the post received record id is a copy of (#1608): 401
// anonymous; otherwise, in one read-only transaction, the read rule first
// (404, the read's own answer, when the post is not readable now) and only
// then the caller's own Like state. It needs no capability, never names
// another user's Like and carries no count.
func (h *Handler) GetReceivedPostLike(ctx context.Context, req openapi.GetReceivedPostLikeRequestObject) (openapi.GetReceivedPostLikeResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	id := uuid.UUID(req.Id)
	var liked, readable bool
	err := h.readTx(ctx, func(tx pgx.Tx) error {
		var err error
		liked, readable, err = h.Service.LikeState(ctx, tx, caller, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !readable {
		return likeResponse{http.StatusNotFound, notFound}, nil
	}
	return likeResponse{http.StatusOK, openapi.PostLikeState{Liked: liked}}, nil
}

// capPostsLike is the capability social.CapPostsLike names, checked as
// LikePost checks it.
const capPostsLike = "posts.like"

// errLikeUnchanged rolls a Like or withdrawal transaction back before
// anything is recorded: there was nothing to do (or, with likeNotFound
// set, the post is not readable).
var errLikeUnchanged = errors.New("receivedposts: like unchanged")

var (
	// errRecorderNotWired: the handler has no activities writer or no
	// BaseURL source (a wiring fault, an internal error).
	errRecorderNotWired = errors.New("receivedposts: like recording is not wired")
	// errNoBaseURL: this instance has no public origin configured yet, so
	// no activity can be minted.
	errNoBaseURL = errors.New("receivedposts: no public base URL to mint the like under")
)

// recorderBase is the public origin a Like or its withdrawal is minted
// under, or an error while the recorder is not wired or no origin is
// configured.
func (h *Handler) recorderBase(ctx context.Context) (string, error) {
	if h.Activities == nil || h.BaseURL == nil {
		return "", errRecorderNotWired
	}
	base := h.BaseURL(ctx)
	if base == "" {
		return "", errNoBaseURL
	}
	return base, nil
}

// LikeReceivedPost records the caller's Like of a received post and
// leaves it to the outbox to send to the post's own peer (#1608).
//
// The gate order is LikePost's: 401 anonymous, 403 no capability, then,
// in the recording transaction, AuthorizeLike: 404 not readable now (the
// read's own answer, whatever the reason). Nothing about the Like's
// target comes from the request: the actor is the session's user and the
// peer, the target and its author are the received record's.
//
// The Like is the federation v1 Like of another instance's post (#1611),
// built by the same emitter and recorded by the same writer: `object` is
// the post's URI on its peer, `to` its author there, and target_peer_id
// the authorised peer, so the outbox addresses it to exactly that peer
// while it is enabled, connected, the post's origin and a live grant from
// it covers the caller (Resolver.likeRecipient). The caller's own Like
// state is recorded in the same transaction (RecordLike), keyed by that
// peer and URI: while it is not withdrawn a repeat answers 204 and records
// nothing. No local like, count or notification is touched here; the
// post's owner keeps the count and notifies on receipt.
func (h *Handler) LikeReceivedPost(ctx context.Context, req openapi.LikeReceivedPostRequestObject) (openapi.LikeReceivedPostResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	if !caller.Can(capPostsLike) && !caller.Can(capSystemAdmin) {
		return likeResponse{http.StatusForbidden, openapi.ForbiddenJSONResponse{Error: "posts.like capability required"}}, nil
	}
	base, err := h.recorderBase(ctx)
	if err != nil {
		return nil, err
	}
	id := uuid.UUID(req.Id)
	var notReadable bool
	err = h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		target, ok, err := h.Service.AuthorizeLike(ctx, tx, caller.UserRef, id)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			notReadable = true
			return activities.EmissionInput{}, errLikeUnchanged
		}
		em := emit.Like(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base}, emit.PostRef{
			Title:       target.Title,
			AuthorURI:   target.AuthorURI,
			TargetURI:   target.ObjectURI,
			OwnerPeerID: target.PeerID.String(),
		})
		recorded, err := RecordLike(ctx, tx, caller.UserRef, target, em.Activity.ActivityURI)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !recorded {
			return activities.EmissionInput{}, errLikeUnchanged
		}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if errors.Is(err, errLikeUnchanged) {
		if notReadable {
			return likeResponse{http.StatusNotFound, notFound}, nil
		}
		return likeResponse{status: http.StatusNoContent}, nil
	}
	if err != nil {
		return nil, err
	}
	return likeResponse{status: http.StatusNoContent}, nil
}

// UnlikeReceivedPost withdraws the caller's own Like of the post received
// record id is a copy of, if one is not withdrawn (#1608).
//
// The withdrawal is the federation v1 Undo of that Like (#1572), built by
// the same emitter: its object is the Like's activity id and its `to` the
// author the Like was addressed to, both as recorded with the Like, and it
// names no local post. It is recorded in the transaction that marks the
// Like withdrawn; the outbox sends it to exactly the recipients the Like
// was queued for (Resolver.priorRecipients), with no grant needed, so it
// works after the share has ended. 401 anonymous; otherwise 204 whether a
// Like was withdrawn now or there was none, so the answer says nothing
// about the record. No capability is needed to withdraw one's own Like.
func (h *Handler) UnlikeReceivedPost(ctx context.Context, req openapi.UnlikeReceivedPostRequestObject) (openapi.UnlikeReceivedPostResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	id := uuid.UUID(req.Id)
	if err := h.withdrawLike(ctx, caller, func(tx pgx.Tx) (ActiveLike, bool, error) {
		return h.Service.LockActiveLike(ctx, tx, caller.UserRef, id)
	}); err != nil {
		return nil, err
	}
	return likeResponse{status: http.StatusNoContent}, nil
}

// withdrawLike withdraws the caller's Like that lock finds and locks
// inside the activity transaction, if there is one: the federation v1 Undo
// of that Like (#1572), built by the same emitter, whose object is the
// Like's activity id and whose `to` is the author the Like was addressed
// to, both as recorded with the Like, naming no local post. It is recorded
// in the transaction that marks the Like withdrawn, and the outbox sends
// it to exactly the recipients the Like was queued for
// (Resolver.priorRecipients). When lock finds none, nothing is recorded.
//
// The public origin the Undo is minted under is read before the
// transaction (no second read while the Like's row is locked) and is
// needed only when lock finds a Like to withdraw: with none configured, a
// request with nothing to withdraw still succeeds, and one that matches a
// Like fails (errNoBaseURL) with the transaction rolled back, so the Like
// stays as it was and nothing is recorded. A handler with no activities
// writer or BaseURL source fails before the transaction.
func (h *Handler) withdrawLike(ctx context.Context, caller *auth.Identity, lock func(pgx.Tx) (ActiveLike, bool, error)) error {
	if h.Activities == nil || h.BaseURL == nil {
		return errRecorderNotWired
	}
	base := h.BaseURL(ctx)
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		like, ok, err := lock(tx)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			return activities.EmissionInput{}, errLikeUnchanged
		}
		if base == "" {
			return activities.EmissionInput{}, errNoBaseURL
		}
		em := emit.UndoLike(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base},
			like.LikeActivityURI, emit.PostRef{AuthorURI: like.AuthorURI})
		if err := WithdrawLike(ctx, tx, like, em.Activity.ActivityURI); err != nil {
			return activities.EmissionInput{}, err
		}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if err != nil && !errors.Is(err, errLikeUnchanged) {
		return err
	}
	return nil
}

// ownContributionsLimit is the default page of the caller's own
// contribution lists (ListOwnReceivedPostLikes, ListOwnReceivedPostComments);
// a caller may ask for 1 to listLimit.
const ownContributionsLimit = 50

// encodeContributionCursor is the position after an item of an own
// contribution list, (its time, its id), base64url, as the received-asset
// list encodes its cursor.
func encodeContributionCursor(at time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(at.UnixNano(), 10) + "." + id.String()))
}

func decodeContributionCursor(s string) (time.Time, uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	ts, idStr, ok := strings.Cut(string(b), ".")
	if !ok {
		return time.Time{}, uuid.Nil, errors.New("malformed cursor")
	}
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	return time.Unix(0, n).UTC(), id, nil
}

// ListOwnReceivedPostLikes lists the caller's own Likes of received posts
// that are not withdrawn (#1608, ADR 0108's retraction surface), newest
// first, a page at a time: 401 anonymous, 400 a bad limit or cursor, then
// from the caller's own Like records alone (OwnLikes), whether or not the
// post is still readable or its snapshot still held. Each item is the Like
// record's id and when it was recorded, nothing else. No capability is
// needed to see one's own Likes.
func (h *Handler) ListOwnReceivedPostLikes(ctx context.Context, req openapi.ListOwnReceivedPostLikesRequestObject) (openapi.ListOwnReceivedPostLikesResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	limit := ownContributionsLimit
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	if limit < 1 || limit > listLimit {
		return likeResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "limit must be 1 to 200"}}, nil
	}
	var after *OwnLikesAfter
	if req.Params.Cursor != nil && *req.Params.Cursor != "" {
		at, id, err := decodeContributionCursor(*req.Params.Cursor)
		if err != nil {
			return likeResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "invalid cursor"}}, nil
		}
		after = &OwnLikesAfter{LikedAt: at, ID: id}
	}
	var likes []OwnLike
	err := h.readTx(ctx, func(tx pgx.Tx) error {
		var err error
		likes, err = h.Service.OwnLikes(ctx, tx, caller, after, limit+1)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := openapi.OwnReceivedPostLikeList{Items: []openapi.OwnReceivedPostLike{}}
	for i, l := range likes {
		if i == limit {
			c := encodeContributionCursor(likes[i-1].LikedAt, likes[i-1].ID)
			out.NextCursor = &c
			break
		}
		out.Items = append(out.Items, openapi.OwnReceivedPostLike{Id: l.ID, LikedAt: l.LikedAt})
	}
	return likeResponse{http.StatusOK, out}, nil
}

// WithdrawOwnReceivedPostLike withdraws the caller's own Like record id,
// if it is one that is not withdrawn (#1608, ADR 0108's retraction
// surface), as UnlikeReceivedPost does but keyed by the Like record
// (LockOwnLike): no received post, snapshot or grant is read, so it works
// after the post is gone from view. 401 anonymous; otherwise 204 whether
// the Like was withdrawn now, was already withdrawn, does not exist or is
// another user's, so the answer says nothing about the record. No
// capability is needed to withdraw one's own Like.
func (h *Handler) WithdrawOwnReceivedPostLike(ctx context.Context, req openapi.WithdrawOwnReceivedPostLikeRequestObject) (openapi.WithdrawOwnReceivedPostLikeResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	id := uuid.UUID(req.Id)
	if err := h.withdrawLike(ctx, caller, func(tx pgx.Tx) (ActiveLike, bool, error) {
		return h.Service.LockOwnLike(ctx, tx, caller.UserRef, id)
	}); err != nil {
		return nil, err
	}
	return likeResponse{status: http.StatusNoContent}, nil
}

// ListOwnReceivedPostComments lists the caller's own comments on received
// posts that are not retracted (#1608, ADR 0108's retraction surface),
// newest first, a page at a time, as ListOwnReceivedPostLikes does: 401
// anonymous, 400 a bad limit or cursor, then from the caller's own
// recorded comment activities alone (OwnComments), whether or not the post
// is still readable or its snapshot still held. Each item is the record's
// id and when it was recorded, nothing else. No capability is needed to
// see one's own comments.
func (h *Handler) ListOwnReceivedPostComments(ctx context.Context, req openapi.ListOwnReceivedPostCommentsRequestObject) (openapi.ListOwnReceivedPostCommentsResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	limit := ownContributionsLimit
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	if limit < 1 || limit > listLimit {
		return likeResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "limit must be 1 to 200"}}, nil
	}
	var after *OwnCommentsAfter
	if req.Params.Cursor != nil && *req.Params.Cursor != "" {
		at, id, err := decodeContributionCursor(*req.Params.Cursor)
		if err != nil {
			return likeResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "invalid cursor"}}, nil
		}
		after = &OwnCommentsAfter{RecordedAt: at, ID: id}
	}
	var comments []OwnComment
	err := h.readTx(ctx, func(tx pgx.Tx) error {
		var err error
		comments, err = h.Service.OwnComments(ctx, tx, caller, after, limit+1)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := openapi.OwnReceivedPostCommentList{Items: []openapi.OwnReceivedPostComment{}}
	for i, c := range comments {
		if i == limit {
			nc := encodeContributionCursor(comments[i-1].RecordedAt, comments[i-1].ID)
			out.NextCursor = &nc
			break
		}
		out.Items = append(out.Items, openapi.OwnReceivedPostComment{Id: c.ID, RecordedAt: c.RecordedAt})
	}
	return likeResponse{http.StatusOK, out}, nil
}

// errCommentUnchanged rolls a retraction transaction back before anything
// is recorded: there was no own comment to retract.
var errCommentUnchanged = errors.New("receivedposts: comment unchanged")

// RetractOwnReceivedPostComment retracts the caller's own comment record id
// on a received post, if it is one that is not retracted (#1608, ADR
// 0108's retraction surface).
//
// The retraction is the federation v1 Delete of that comment (#1572),
// built by the same emitter the local comment Delete uses: it names the
// Create (create_activity_uri), is addressed to that Create's recorded
// `to` and carries the comment's internal identity (object_local_id) and
// local received record (target_post_id) as the Create recorded them. It
// is recorded in one activity transaction that first locks that exact
// Create and reads, after the lock, that it was not already retracted
// (LockOwnComment), so concurrent retractions record one Delete. The
// outbox sends it to exactly the recipients the Create was queued for
// (Resolver.priorRecipients); no grant, snapshot or readable post is
// needed, and no capability.
//
// 401 anonymous; otherwise 204 when there was nothing to retract (an
// unknown id, another user's record, a comment on a local post, one
// already retracted), which needs no public base URL. A matching record
// needs the configured origin, and the Delete minted under it must carry
// exactly the Create's recorded actor and comment URI: when the origin is
// missing, the recorded metadata is malformed, or either differs, the
// transaction rolls back with nothing marked or recorded and the request
// fails. A handler with no activities writer or BaseURL source fails.
func (h *Handler) RetractOwnReceivedPostComment(ctx context.Context, req openapi.RetractOwnReceivedPostCommentRequestObject) (openapi.RetractOwnReceivedPostCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	if h.Activities == nil || h.BaseURL == nil {
		return nil, errRecorderNotWired
	}
	base := h.BaseURL(ctx)
	id := uuid.UUID(req.Id)
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		c, ok, err := h.Service.LockOwnComment(ctx, tx, caller.UserRef, id)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			return activities.EmissionInput{}, errCommentUnchanged
		}
		if base == "" {
			return activities.EmissionInput{}, errNoBaseURL
		}
		em := emit.DeleteComment(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base},
			c.CommentID, c.PostID, c.ActivityURI, c.To)
		// The Delete names the Create by its recorded identity; one minted
		// under another actor or comment URI (a changed origin or username)
		// would not be that comment's, and is never invented.
		if em.Activity.ActorURI != c.ActorURI || em.Activity.Object == nil || em.Activity.Object.URI != c.ObjectURI {
			return activities.EmissionInput{}, errMalformedOwnComment
		}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if err != nil && !errors.Is(err, errCommentUnchanged) {
		return nil, err
	}
	return likeResponse{status: http.StatusNoContent}, nil
}

// errEditRefused rolls an edit transaction back before anything is
// recorded: the record is not the caller's own comment on a received post
// that is not retracted, or that comment may not be edited now.
var errEditRefused = errors.New("receivedposts: comment edit refused")

// ownCommentNotFound is the one refusal of an edit: it says nothing about
// whether the record exists, whose it is, or its post or peer.
var ownCommentNotFound = openapi.NotFoundJSONResponse{Error: "comment not found"}

// EditOwnReceivedPostComment records the caller's edit of their own comment
// record id on a received post (#1608): a federation v1 Update of that
// comment (#1572), with the new text.
//
// The gates are the local comment edit's (social.UpdateComment) and the
// comment's own: 401 anonymous; 403 without posts.comment (system.admin
// also passes that check and no other); 400 a missing, blank or too long
// body (the same bound as a new comment); then, in one activity transaction,
// the same lock as a retraction (LockOwnComment: only the caller's own
// comment Create that is not retracted, so an edit and a retraction of one
// comment are serialized), and the comment's post must still be one the
// caller may comment on now: its received record (the Create's
// target_post_id, never one from the request) readable under the read rule
// with its successor chain, the grant it arrived under and the current one
// both at comment scope or above, the current one live, and the snapshot
// taking comments (AuthorizeComment), with exactly the peer, post URI and
// author the Create was bound to and addressed to. Anything else is the same
// 404, with nothing recorded and nothing said about the record or its post.
//
// The Update is built by the emitter the local edit uses, bound to the
// recorded Create (create_activity_uri, its `to`, the comment's internal
// identity and received record), with a published time strictly after the
// comment's previous edit (activities.NextCommentEditPublished). Like the
// Create it carries the internal target_peer_id and target_uri, never wire
// members, so the resolver rechecks that peer and a live comment grant from
// it covering the author before anything is queued, and addresses it only
// to the Create's own recipients on that peer. No notification. The minted
// Update must carry exactly the Create's recorded actor and comment URI, and
// this instance's public base URL is needed to mint it: otherwise the
// transaction rolls back and the request fails. 204 means the edit is
// recorded here; delivery is asynchronous.
func (h *Handler) EditOwnReceivedPostComment(ctx context.Context, req openapi.EditOwnReceivedPostCommentRequestObject) (openapi.EditOwnReceivedPostCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	if !caller.Can(capPostsComment) && !caller.Can(capSystemAdmin) {
		return likeResponse{http.StatusForbidden, openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	}
	if req.Body == nil {
		return likeResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "missing body"}}, nil
	}
	body := strings.TrimSpace(req.Body.Body)
	if body == "" {
		return likeResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "body is required"}}, nil
	}
	if utf8.RuneCountInString(body) > maxCommentRunes {
		return likeResponse{http.StatusBadRequest, openapi.BadRequestJSONResponse{Error: "body is too long"}}, nil
	}
	if h.Activities == nil || h.BaseURL == nil {
		return nil, errRecorderNotWired
	}
	base := h.BaseURL(ctx)
	id := uuid.UUID(req.Id)
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		c, ok, err := h.Service.LockOwnComment(ctx, tx, caller.UserRef, id)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			return activities.EmissionInput{}, errEditRefused
		}
		post, err := uuid.Parse(c.PostID)
		if err != nil {
			return activities.EmissionInput{}, errEditRefused
		}
		target, d, err := h.Service.AuthorizeComment(ctx, tx, caller.UserRef, post)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !BoundToTarget(c, target, d) {
			return activities.EmissionInput{}, errEditRefused
		}
		if base == "" {
			return activities.EmissionInput{}, errNoBaseURL
		}
		published, err := activities.NextCommentEditPublished(ctx, tx, caller.UserRef, c.CommentID)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		em := emit.UpdateComment(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base},
			c.CommentID, c.PostID, c.ActivityURI, c.To, body, published)
		if em.Activity.ActorURI != c.ActorURI || em.Activity.Object == nil || em.Activity.Object.URI != c.ObjectURI {
			return activities.EmissionInput{}, errMalformedOwnComment
		}
		// Internal, as on the Create: the peer and post the resolver
		// rechecks before queueing (never wire members).
		em.Activity.Payload["target_peer_id"] = c.PeerID.String()
		em.Activity.Payload["target_uri"] = c.TargetURI
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if errors.Is(err, errEditRefused) {
		return likeResponse{http.StatusNotFound, ownCommentNotFound}, nil
	}
	if err != nil {
		return nil, err
	}
	return likeResponse{status: http.StatusNoContent}, nil
}

// GetOwnReceivedPostComment answers the current text of the caller's own
// comment record id on a received post (#1608), for the editor, and
// nothing else: 200 {body}.
//
// It is gated exactly like EditOwnReceivedPostComment, as a read: 401
// anonymous, 403 without posts.comment (system.admin also passes), then, in
// one read-only repeatable-read transaction and taking no lock, the caller's
// own comment Create that is not retracted (ReadOwnComment) whose own
// received record the caller may comment on now with the exact peer, post
// and author the comment was bound and addressed to (ReadableCommentTarget,
// BoundToTarget). Anything else is the same 404 as the edit's, saying
// nothing about the record or its post. Only then is the text read
// (OwnCommentBody): the newest edit naming that Create, or its own content.
// It records nothing and needs no activities writer or public base URL.
func (h *Handler) GetOwnReceivedPostComment(ctx context.Context, req openapi.GetOwnReceivedPostCommentRequestObject) (openapi.GetOwnReceivedPostCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return likeResponse{http.StatusUnauthorized, unauthorized}, nil
	}
	if !caller.Can(capPostsComment) && !caller.Can(capSystemAdmin) {
		return likeResponse{http.StatusForbidden, openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	}
	id := uuid.UUID(req.Id)
	var body string
	var found bool
	err := h.readTx(ctx, func(tx pgx.Tx) error {
		c, ok, err := h.Service.ReadOwnComment(ctx, tx, caller.UserRef, id)
		if err != nil || !ok {
			return err
		}
		post, err := uuid.Parse(c.PostID)
		if err != nil {
			return nil
		}
		target, d, err := h.Service.ReadableCommentTarget(ctx, tx, caller.UserRef, post)
		if err != nil || !BoundToTarget(c, target, d) {
			return err
		}
		body, err = h.Service.OwnCommentBody(ctx, tx, caller.UserRef, c)
		found = err == nil
		return err
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return likeResponse{http.StatusNotFound, ownCommentNotFound}, nil
	}
	return likeResponse{http.StatusOK, openapi.OwnReceivedPostCommentBody{Body: body}}, nil
}

func jsonString(raw json.RawMessage, out *string) error {
	return json.Unmarshal(raw, out)
}
