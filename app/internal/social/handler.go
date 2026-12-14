// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package social implements the likes + comments HTTP surface on top
// of the polymorphic data plane from Phase 1.13.D-4. The schema and
// triggers are in migration 00001; this file is the handler layer.
//
// Endpoints (rooted under /api/v1):
//
//	GET    /posts/{id}/like              — whether the caller has liked
//	POST   /posts/{id}/like              — idempotent like
//	DELETE /posts/{id}/like              — unlike (404 if no like)
//	GET    /posts/{id}/comments          — list thread, cursor-paginated
//	POST   /posts/{id}/comments          — create (optionally a reply)
//	DELETE /comments/{id}                — soft-delete (own or moderator)
//
// Capability gates (seeded in 00001):
//   - posts.like           — Base default
//   - posts.comment        — Base default
//   - comments.delete.own  — Base default (gates the own-delete branch)
//   - comments.delete.any  — Admin only (moderator override)
//
// All counter maintenance happens in DB triggers; this handler never
// touches posts.like_count or posts.comment_count directly.
//
// ⚠️ It does have to INVALIDATE for them. The triggers move
// posts.like_count / posts.comment_count on the posts row, and `posts`
// serves that row from a by-id LRU that nothing here was telling. A
// like therefore incremented the database and left every reader on the
// old number until an unrelated post write evicted the entry — visible
// as a heart that fills but a count that does not move (#557). Every
// mutation below that a trigger follows calls invalidatePostCache.
package social

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/social/mention"
)

const (
	CapPostsLike         = "posts.like"
	CapPostsComment      = "posts.comment"
	CapCommentsDeleteOwn = "comments.delete.own"
	CapCommentsDeleteAny = "comments.delete.any"
	CapSystemAdmin       = "system.admin"
)

const maxListLimit = 200

// Cache domains for the social graph (Phase 1.17.G2). Each domain
// invalidates independently so a follow doesn't blow away the block
// cache, and vice versa. cache.Registry NOTIFY broadcasts every
// invalidation across federated peers — same federation-prep
// pattern the rest of the codebase uses.
const (
	// cacheDomainFollowEdge holds boolean follow membership, keyed
	// by "<follower>:<followee>". Single hottest social-graph read:
	// posts.handler.go consults it for every visibility='followers'
	// post served; the browse-feed Following filter consults it per
	// page render. ~1 byte per entry → 50k entries comfortable.
	cacheDomainFollowEdge = "social.follow_edge"

	// cacheDomainBlockEdge holds bidirectional block presence, keyed
	// by the canonical "<min(a,b)>:<max(a,b)>" pair so the cache hit
	// is identical regardless of which side asks. Consumers ALWAYS
	// check the bidirectional gate; the per-direction split in
	// GetUserRelationship intentionally bypasses this cache.
	cacheDomainBlockEdge = "social.block_edge"

	// cacheDomainFollowerCount + cacheDomainFollowingCount feed
	// profile-page badges and (in I2+) digest selection. Keyed by
	// the subject user's ref.
	cacheDomainFollowerCount  = "social.follower_count"
	cacheDomainFollowingCount = "social.following_count"
)

type Handler struct {
	Pool   *pgxpool.Pool
	Logger *slog.Logger

	registry       *cache.Registry
	followEdge     *cache.Cache[bool]
	blockEdge      *cache.Cache[bool]
	followerCount  *cache.Cache[int64]
	followingCount *cache.Cache[int64]

	// notifier is the Phase 1.17.I2 cross-package seam — when a
	// comment / like / follow lands, the relevant emit method here
	// calls notifier.Notify to fan a notification out to the
	// affected user(s). Local interface with primitive args so this
	// package doesn't import notifications directly (would be a
	// cycle: notifications imports social for HasBlockBetween). Boot
	// wires an adapter struct that converts to notifications.Input.
	//
	// nil-safe: when no notifier is attached the emit calls are
	// no-ops — the comment / like / follow itself still lands.
	notifier Notifier

	// postTargetLookup is the cross-package author lookup used
	// by inbound-federation handlers to fire post-author
	// notifications without importing the posts package
	// (would be a cycle: posts already imports social for
	// the follow checker). Boot wires it via SetPostTargetLookup.
	// Phase 1.22.D-a-4.
	postTargetLookup PostTargetLookup

	// Activities ledger writer + baseURL resolver (Phase 1.22.A-bis-2
	// per ADR 0044). When wired, social handlers route their domain
	// writes through h.activities.WithEmission so the activity row
	// commits atomically with the domain row + notifications fire
	// after commit through the same notifier above.
	//
	// When NOT wired (tests), social handlers fall back to direct
	// pool.Exec + the separate fireNotification path — pre-ADR-0044
	// behaviour.
	activities *activities.Writer
	baseURLFn  func(ctx context.Context) string

	// mentions fires @-mention notifications after a comment insert
	// commits (Phase 1.55.X). A comment-body mention deep-links to the
	// containing post. nil-safe: unwired means no mention
	// notifications; the comment still lands.
	mentions *mention.Service
}

// Notifier is the cross-package contract the notifications package
// implements (via an adapter at boot). Primitive args only so the
// interface stays small + the package boundary stays one-way.
type Notifier interface {
	Notify(ctx context.Context, recipient int64, actor *int64, verb, targetKind, targetID string, payload map[string]any) error
}

// SetMentions installs the @-mention notification service (Phase
// 1.55.X). Post-construction setter, same shape as SetNotifier.
func (h *Handler) SetMentions(m *mention.Service) { h.mentions = m }

// SetNotifier installs the cross-package notifications writer.
// Post-construction setter mirrors SetFollowChecker on posts.Handler.
func (h *Handler) SetNotifier(n Notifier) { h.notifier = n }

// SetActivitiesWriter installs the federation activity-ledger
// writer + baseURL resolver per ADR 0044. Same shape as the
// posts.Handler setter.
func (h *Handler) SetActivitiesWriter(w *activities.Writer, baseURLFn func(ctx context.Context) string) {
	h.activities = w
	h.baseURLFn = baseURLFn
}

// actorContext builds an emit.ActorContext from the authenticated
// caller + the configured baseURL. Returns the zero value when
// h.activities or h.baseURLFn isn't wired (test path) — callers
// check h.activities != nil before invoking emit helpers.
func (h *Handler) actorContext(ctx context.Context, caller *auth.Identity) emit.ActorContext {
	if h.baseURLFn == nil {
		return emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username}
	}
	return emit.ActorContext{
		UserRef:  caller.UserRef,
		Username: caller.Username,
		BaseURL:  h.baseURLFn(ctx),
	}
}

func NewHandler(pool *pgxpool.Pool, logger *slog.Logger, registry *cache.Registry) *Handler {
	h := &Handler{Pool: pool, Logger: logger, registry: registry}
	if registry != nil {
		// Edge caches dominate the working set (one entry per
		// active (a,b) pair the request stream touches); counts
		// are bounded by the active-user population.
		h.followEdge = cache.Register[bool](registry, cacheDomainFollowEdge, 50_000)
		h.blockEdge = cache.Register[bool](registry, cacheDomainBlockEdge, 20_000)
		h.followerCount = cache.Register[int64](registry, cacheDomainFollowerCount, 10_000)
		h.followingCount = cache.Register[int64](registry, cacheDomainFollowingCount, 10_000)
	}
	return h
}

// --- cache key helpers ----------------------------------------------------

func followKey(follower, followee int64) string {
	return strconv.FormatInt(follower, 10) + ":" + strconv.FormatInt(followee, 10)
}

// canonicalBlockKey produces the same string regardless of argument
// order so HasBlockBetween's symmetric semantics get a single cache
// row per pair (rather than two stale rows after one invalidation).
func canonicalBlockKey(a, b int64) string {
	lo, hi := a, b
	if lo > hi {
		lo, hi = b, a
	}
	return strconv.FormatInt(lo, 10) + ":" + strconv.FormatInt(hi, 10)
}

func countKey(ref int64) string { return strconv.FormatInt(ref, 10) }

// ---------------------------------------------------------------------------
// Likes
// ---------------------------------------------------------------------------

func (h *Handler) GetPostLike(
	ctx context.Context,
	req openapi.GetPostLikeRequestObject,
) (openapi.GetPostLikeResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.GetPostLike401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	// Confirm the post exists so we can return a proper 404 rather
	// than silently saying "not liked" for a missing target.
	if ok, err := h.postReadablePG(ctx, caller, pgID); err != nil {
		return nil, err
	} else if !ok {
		return openapi.GetPostLike404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "post not found"},
		}, nil
	}
	liked, err := New(h.Pool).HasUserLikedTarget(ctx, HasUserLikedTargetParams{
		TargetKind: "post",
		TargetID:   pgID,
		UserRef:    &caller.UserRef,
	})
	if err != nil {
		return nil, fmt.Errorf("social: has liked: %w", err)
	}
	return openapi.GetPostLike200JSONResponse(openapi.PostLikeState{Liked: liked}), nil
}

func (h *Handler) LikePost(
	ctx context.Context,
	req openapi.LikePostRequestObject,
) (openapi.LikePostResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.LikePost401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !caller.Can(CapPostsLike) && !caller.Can(CapSystemAdmin) {
		return openapi.LikePost403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.like capability required"},
		}, nil
	}
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	if ok, err := h.postReadablePG(ctx, caller, pgID); err != nil {
		return nil, err
	} else if !ok {
		return openapi.LikePost404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "post not found"},
		}, nil
	}

	// Look up the post author + title BEFORE the tx so the
	// emit.Like input is fully built. One round-trip; tiny.
	postRef := emit.PostRef{ID: uuid.UUID(pgID.Bytes).String()}
	if author, err := New(h.Pool).GetPostAuthorAndTitle(ctx, pgID); err == nil {
		postRef.AuthorUserRef = author.AuthorUserRef
		postRef.Title = author.Title
		postRef.AuthorURI = h.actorURIForUserRef(ctx, author.AuthorUserRef)
	}

	// Gold-standard path: WithEmissionFn wraps the LikeTarget insert
	// + activity row in one transaction. Notification fires AFTER
	// commit through the writer's notifier. 1.22.B-cleanup made
	// activities required.
	//
	// #1608: the Like is recorded only for a like this request inserted,
	// bound to that likes row by its id (federation.LocalLikeIDKey), so a
	// repeated request records no second Like (nothing more to federate
	// or notify), and an Unlike names exactly this Like.
	em := emit.Like(h.actorContext(ctx, caller), postRef)
	err := h.activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		likeID, err := New(tx).LikeTarget(ctx, LikeTargetParams{
			TargetKind: "post",
			TargetID:   pgID,
			UserRef:    &caller.UserRef,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return activities.EmissionInput{}, errLikePresent
		}
		if err != nil {
			return activities.EmissionInput{}, err
		}
		em.Activity.Payload[federation.LocalLikeIDKey] = uuid.UUID(likeID.Bytes).String()
		return activities.EmissionInput{
			Activity:      em.Activity,
			Notifications: convertNotifications(em.Notifications),
		}, nil
	})
	if errors.Is(err, errLikePresent) {
		// Already liked: idempotent, nothing recorded.
		return openapi.LikePost204Response{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("social: like: %w", err)
	}
	// The trigger just moved posts.like_count; the post cache does not
	// know that (#557).
	h.invalidatePostCache(ctx, uuid.UUID(pgID.Bytes).String())
	return openapi.LikePost204Response{}, nil
}

// convertNotifications adapts the emit subpackage's
// NotificationFanout slice into the activities.NotificationInput
// slice the dispatch helper consumes. Cycle-avoidance: the emit
// subpackage doesn't import activities/dispatch internals.
func convertNotifications(ns []emit.NotificationFanout) []activities.NotificationInput {
	if len(ns) == 0 {
		return nil
	}
	out := make([]activities.NotificationInput, len(ns))
	for i, n := range ns {
		out[i] = activities.NotificationInput{
			Recipient:  n.Recipient,
			Verb:       n.Verb,
			TargetKind: n.TargetKind,
			TargetID:   n.TargetID,
			Payload:    n.Payload,
		}
	}
	return out
}

// actorURIForUserRef resolves a user's federation actor URI from
// their user_ref. Routed through h.activities.ResolveUsername
// (which uses the wired UsernameResolver, typically users.Handler
// with its existing UserPublic cache) so the hot federation
// emission path doesn't slam the user table on every Like /
// Follow / DM / Block / Block-unblock cycle.
//
// Empty string return on miss is the contract — caller treats
// that as "skip federated addressing for this user" and the
// activity records with a NULL-shaped to/cc field.
func (h *Handler) actorURIForUserRef(ctx context.Context, userRef int64) string {
	if h.baseURLFn == nil || h.activities == nil {
		return ""
	}
	base := h.baseURLFn(ctx)
	if base == "" {
		return ""
	}
	username := h.activities.ResolveUsername(ctx, userRef)
	if username == "" {
		return ""
	}
	return base + "/users/" + username
}

func (h *Handler) UnlikePost(
	ctx context.Context,
	req openapi.UnlikePostRequestObject,
) (openapi.UnlikePostResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.UnlikePost401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	postIDStr := uuid.UUID(pgID.Bytes).String()

	// Gold-standard path: WithEmissionFn so we can check the
	// UnlikeTarget result inside the tx and skip the Undo emission
	// (returning a sentinel error) when there was no like to remove:
	// the tx rolls back, no spurious activity. 1.22.B-cleanup made
	// activities required.
	//
	// #1608: the Undo names exactly the Like recorded with the like this
	// transaction removes (its likes row id, federation.LocalLikeIDKey),
	// read in the same transaction, never the most recent Like by time. A
	// like that predates that binding has no recorded Like: its Undo names
	// none and goes nowhere.
	var notFound bool
	err := h.activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		likeID, err := New(tx).UnlikeTarget(ctx, UnlikeTargetParams{
			TargetKind: "post",
			TargetID:   pgID,
			UserRef:    &caller.UserRef,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			notFound = true
			return activities.EmissionInput{}, errLikeAbsent
		}
		if err != nil {
			return activities.EmissionInput{}, fmt.Errorf("social: unlike: %w", err)
		}
		objectKind := string(activities.ObjectKindPost)
		originalURI, err := New(tx).LikeActivityForLike(ctx, LikeActivityForLikeParams{
			ActorUserRef:  &caller.UserRef,
			ObjectKind:    &objectKind,
			ObjectLocalID: &postIDStr,
			Column4:       uuid.UUID(likeID.Bytes).String(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			originalURI = ""
		} else if err != nil {
			return activities.EmissionInput{}, fmt.Errorf("social: unlike: the like's Like: %w", err)
		}
		em := emit.UndoLike(h.actorContext(ctx, caller), originalURI, emit.PostRef{ID: postIDStr})
		return activities.EmissionInput{
			Activity: em.Activity,
		}, nil
	})
	if notFound {
		return openapi.UnlikePost404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "no like to remove"},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	h.invalidatePostCache(ctx, postIDStr)
	return openapi.UnlikePost204Response{}, nil
}

// errLikeAbsent is the sentinel the WithEmissionFn closure
// returns when the UnlikeTarget query reports 0 rows — the
// handler treats this as the 404 path rather than a real error.
// Used as an internal signal only; never escapes the handler.
var errLikeAbsent = errors.New("social: like row absent")

// errLikePresent is the sentinel the LikePost closure returns when the
// like already existed: nothing is recorded and the request is answered
// as done.
var errLikePresent = errors.New("social: like row present")

// ---------------------------------------------------------------------------
// Comments
// ---------------------------------------------------------------------------

func (h *Handler) ListPostComments(
	ctx context.Context,
	req openapi.ListPostCommentsRequestObject,
) (openapi.ListPostCommentsResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.ListPostComments401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	if ok, err := h.postReadablePG(ctx, caller, pgID); err != nil {
		return nil, err
	} else if !ok {
		return openapi.ListPostComments404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "post not found"},
		}, nil
	}

	limit := int32(50)
	if req.Params.Limit != nil {
		l := *req.Params.Limit
		if l < 1 {
			l = 1
		}
		if l > maxListLimit {
			l = maxListLimit
		}
		limit = int32(l)
	}

	var cursorCreatedAt pgtype.Timestamptz
	if req.Params.Cursor != nil && *req.Params.Cursor != "" {
		t, err := decodeCommentCursor(*req.Params.Cursor)
		if err != nil {
			// Malformed cursor is a client error — return 401 path
			// (we have no 400 in this spec; fall back via the
			// general 401 since auth was OK but data was bad).
			// Actually the simplest defensible answer: empty page.
			cursorCreatedAt = pgtype.Timestamptz{Valid: false}
			_ = err
		} else {
			cursorCreatedAt = pgtype.Timestamptz{Time: t, Valid: true}
		}
	}

	// thread_limit is the number of root threads to return; we ask for
	// one extra to know whether there's a next page.
	rows, err := New(h.Pool).ListThreadForTarget(ctx, ListThreadForTargetParams{
		TargetKind:          "post",
		TargetID:            pgID,
		CursorRootCreatedAt: cursorCreatedAt,
		ThreadLimit:         limit + 1,
	})
	if err != nil {
		return nil, fmt.Errorf("social: list thread: %w", err)
	}

	// The query orders root_created_at DESC then depth/created_at
	// within each root, so we can detect "more pages" by collecting
	// distinct root_ids and stopping at the (limit+1)th.
	out := make([]openapi.Comment, 0, len(rows))
	rootsSeen := map[uuid.UUID]struct{}{}
	var lastRootCreatedAt time.Time
	rootCount := 0
	for _, r := range rows {
		rootID := uuid.UUID(r.RootID.Bytes)
		if _, ok := rootsSeen[rootID]; !ok {
			if rootCount == int(limit) {
				// We've now seen limit+1th root — stop, but record the
				// previous root's timestamp as the next cursor anchor.
				break
			}
			rootsSeen[rootID] = struct{}{}
			rootCount++
		}
		out = append(out, threadRowToAPI(r))
		// The created_at on the LAST included row will be on the
		// last included root (since rows within a root come together).
		// For cursor purposes we want the root's created_at; the root
		// itself is always present in the result so we capture its
		// timestamp when we see it.
		if uuid.UUID(r.ID.Bytes) == rootID {
			lastRootCreatedAt = r.CreatedAt.Time
		}
	}

	resp := openapi.CommentList{Items: out}
	if rootCount > int(limit)-1 && !lastRootCreatedAt.IsZero() && len(rows) > len(out) {
		c := encodeCommentCursor(lastRootCreatedAt)
		resp.NextCursor = &c
	}
	return openapi.ListPostComments200JSONResponse(resp), nil
}

// commentsDisabledError is the stable `error` value of the 409 that
// POST /posts/{id}/comments answers when the post does not take
// comments (#1119 sprint 21d). A client keys on this string, so it is
// a constant and not a sentence.
const commentsDisabledError = "comments_disabled"

// errCommentsDisabled and errCommentPostGone are the two ways the
// comment-create transaction refuses from inside its closure. Each
// rolls the transaction back (WithEmissionFn returns before recording
// the activity or committing) and is translated to its response by the
// handler; neither is ever returned to the router as a 500.
var (
	errCommentsDisabled = errors.New("social: comments disabled on this post")
	errCommentPostGone  = errors.New("social: post gone before comment insert")
)

func (h *Handler) CreatePostComment(
	ctx context.Context,
	req openapi.CreatePostCommentRequestObject,
) (openapi.CreatePostCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.CreatePostComment401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !caller.Can(CapPostsComment) && !caller.Can(CapSystemAdmin) {
		return openapi.CreatePostComment403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.CreatePostComment400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}
	body := strings.TrimSpace(req.Body.Body)
	if body == "" {
		return openapi.CreatePostComment400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "body is required"},
		}, nil
	}
	pgPostID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	if ok, err := h.postReadablePG(ctx, caller, pgPostID); err != nil {
		return nil, err
	} else if !ok {
		return openapi.CreatePostComment404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "post not found"},
		}, nil
	}

	// Generate the new comment's id up front so a top-level comment
	// can satisfy the NOT NULL root_id constraint with root_id = id at
	// INSERT time. Replies copy the parent's root_id.
	newID := pgtype.UUID{Bytes: uuid.New(), Valid: true}

	var parentID pgtype.UUID
	rootID := newID
	depth := int32(0)
	if req.Body.ParentId != nil {
		parentID = pgtype.UUID{Bytes: uuid.UUID(*req.Body.ParentId), Valid: true}
		parentRow, err := New(h.Pool).GetComment(ctx, parentID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return openapi.CreatePostComment404JSONResponse{
					NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "parent comment not found"},
				}, nil
			}
			return nil, fmt.Errorf("social: get parent: %w", err)
		}
		// Parent must be on the same target.
		if parentRow.TargetKind != "post" || parentRow.TargetID != pgPostID {
			return openapi.CreatePostComment400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "parent not on this post"},
			}, nil
		}
		rootID = parentRow.RootID
		depth = parentRow.Depth + 1
	}

	// Look up post + (optional) parent info BEFORE the tx so the
	// emit input is fully built. These are 1-2 small indexed reads.
	commentRef := emit.CommentRef{
		ID:     uuid.UUID(newID.Bytes).String(),
		PostID: uuid.UUID(pgPostID.Bytes).String(),
		Body:   body,
		Depth:  depth,
	}
	if post, err := New(h.Pool).GetPostAuthorAndTitle(ctx, pgPostID); err == nil {
		commentRef.PostAuthorRef = post.AuthorUserRef
		commentRef.PostTitle = post.Title
		commentRef.PostAuthorURI = h.actorURIForUserRef(ctx, post.AuthorUserRef)
	}
	if parentID.Valid {
		if parentInfo, err := New(h.Pool).GetCommentAuthorAndContext(ctx, parentID); err == nil {
			commentRef.ParentID = uuid.UUID(parentID.Bytes).String()
			// AuthorUserRef is nullable (remote comments don't
			// have one); we only fire the parent-author-reply
			// notification + URI when it's a local author.
			if parentInfo.AuthorUserRef != nil {
				commentRef.ParentAuthorRef = *parentInfo.AuthorUserRef
				commentRef.ParentAuthorURI = h.actorURIForUserRef(ctx, *parentInfo.AuthorUserRef)
			}
		}
	}

	// Gold-standard path: WithEmissionFn wraps CreateComment +
	// activity row in one tx. Both notifications (post-author +
	// parent-comment-author for replies) fire AFTER commit.
	// 1.22.B-cleanup made activities required.
	//
	// THE POST'S COMMENTS SETTING IS THE FIRST STATEMENT OF THAT
	// TRANSACTION (#1119 sprint 21d), and its place in this handler's
	// gate order is deliberate:
	//
	//   401 anonymous, 403 no capability, 400 empty body,
	//   404 post unreadable, 404/400 bad parent, THEN 409 disabled.
	//
	// After the readability 404, so a post the caller may not see
	// answers exactly what it answered before and never discloses its
	// setting through the error ordering. After the parent checks,
	// because those are about the request being well-formed and a
	// malformed reply is refused as malformed whether or not the post
	// takes comments.
	//
	// Inside the transaction and under the row lock rather than as a
	// read before it, because a read before it is a check-then-insert:
	// a PATCH that disables comments could commit between the check
	// and the insert and the comment would land on a post whose author
	// had already said no. LockPostCommentsEnabled takes FOR NO KEY
	// UPDATE on the post row, the same lock the comment_count trigger
	// takes one statement later, so once a disable has committed no
	// comment transaction can read anything but false, and one that
	// read true holds the lock until its own commit, which the disable
	// then waits for. See the query's comment for why FOR SHARE would
	// deadlock two commenters.
	//
	// Returning errCommentsDisabled from the closure rolls the
	// transaction back before RecordActivity runs, so on this path
	// there is no comment row, no comment_count change, no activity
	// row and no notification; the @-mention pass and the cache
	// invalidation below are only reached on success.
	//
	// `system.admin` is not consulted. It bypassed the capability check
	// above and it does not bypass this: the setting is the author's
	// decision about their post, not a permission a role can hold.
	var savedRow Comment
	err := h.activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		enabled, err := New(tx).LockPostCommentsEnabled(ctx, pgPostID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return activities.EmissionInput{}, errCommentPostGone
			}
			return activities.EmissionInput{}, fmt.Errorf("social: lock post for comment: %w", err)
		}
		if !enabled {
			return activities.EmissionInput{}, errCommentsDisabled
		}
		r, err := New(tx).CreateComment(ctx, CreateCommentParams{
			ID:             newID,
			TargetKind:     "post",
			TargetID:       pgPostID,
			ParentID:       parentID,
			RootID:         rootID,
			Depth:          depth,
			AuthorUserRef:  &caller.UserRef,
			Body:           body,
			BodyHtml:       "",
			AnnotationType: nil,
			AnnotationData: nil,
		})
		if err != nil {
			return activities.EmissionInput{}, fmt.Errorf("social: create comment: %w", err)
		}
		savedRow = r
		em := emit.CreateComment(h.actorContext(ctx, caller), commentRef)
		return activities.EmissionInput{
			Activity:      em.Activity,
			Notifications: convertNotifications(em.Notifications),
		}, nil
	})
	if errors.Is(err, errCommentsDisabled) {
		return openapi.CreatePostComment409JSONResponse{Error: commentsDisabledError}, nil
	}
	if errors.Is(err, errCommentPostGone) {
		// Deleted between the readability gate and the lock. The same
		// body the gate answers with, so the two are indistinguishable.
		return openapi.CreatePostComment404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "post not found"},
		}, nil
	}
	if err != nil {
		return nil, err
	}

	// Fire @-mention notifications after the comment commits (Phase
	// 1.55.X). Best-effort; a notify failure must not fail the saved
	// comment. The mention deep-links to the containing post (comments
	// have no dedicated route), so the bell routes to /posts/{id}.
	if h.mentions != nil {
		postID := uuid.UUID(pgPostID.Bytes).String()
		h.mentions.ProcessForPost(ctx, caller.UserRef, body, postID, map[string]any{
			"post_title": commentRef.PostTitle,
		})
	}

	// The trigger just moved posts.comment_count (#557).
	h.invalidatePostCache(ctx, uuid.UUID(pgPostID.Bytes).String())
	return openapi.CreatePostComment201JSONResponse(commentRowToAPI(savedRow)), nil
}

func (h *Handler) DeleteComment(
	ctx context.Context,
	req openapi.DeleteCommentRequestObject,
) (openapi.DeleteCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.DeleteComment401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	row, err := New(h.Pool).GetComment(ctx, pgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return openapi.DeleteComment404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "comment not found"},
			}, nil
		}
		return nil, fmt.Errorf("social: get comment: %w", err)
	}
	// Already soft-deleted — treat as 404 to match REST semantics.
	if row.DeletedAt.Valid {
		return openapi.DeleteComment404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "comment not found"},
		}, nil
	}

	// Authorization: own (with the .own cap) OR any (moderator) OR
	// system.admin. Remote-author rows (AuthorUserRef == nil)
	// can never be "own" for a local caller.
	isOwn := row.AuthorUserRef != nil && *row.AuthorUserRef == caller.UserRef
	canDeleteOwn := isOwn && caller.Can(CapCommentsDeleteOwn)
	canDeleteAny := caller.Can(CapCommentsDeleteAny) || caller.Can(CapSystemAdmin)
	if !canDeleteOwn && !canDeleteAny {
		return openapi.DeleteComment403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "cannot delete this comment"},
		}, nil
	}

	commentIDStr := uuid.UUID(pgID.Bytes).String()
	postIDStr := uuid.UUID(row.TargetID.Bytes).String()

	// Federate the Delete only when its actor wrote the comment (#1572):
	// bound to the Create that federated it and addressed like it. A
	// moderator's Delete of someone else's comment, or of a remote
	// comment, stays a local record.
	var createURI string
	var createTo []string
	if isOwn {
		if createURI, createTo, err = h.localCommentCreate(ctx, caller.UserRef, commentIDStr); err != nil {
			return nil, err
		}
	}

	// Gold-standard path: wrap SoftDeleteComment + Delete(Note)
	// activity in one tx per AP §6.4 (Tombstone semantics).
	// 1.22.B-cleanup made activities required.
	var notFound bool
	em := emit.DeleteComment(h.actorContext(ctx, caller), commentIDStr, postIDStr, createURI, createTo)
	err = h.activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		rows, err := New(tx).SoftDeleteComment(ctx, pgID)
		if err != nil {
			return activities.EmissionInput{}, fmt.Errorf("social: soft delete comment: %w", err)
		}
		if rows == 0 {
			notFound = true
			return activities.EmissionInput{}, errCommentAbsent
		}
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if notFound {
		return openapi.DeleteComment404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "comment not found"},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	h.invalidatePostCache(ctx, postIDStr)
	return openapi.DeleteComment204Response{}, nil
}

// UpdateComment is the author's edit of their own comment (#1572). Only
// the comment's own local author may edit it, with what let them write it
// (posts.comment, or system.admin, as for CreatePostComment). Nobody else
// can, a moderator or system.admin included: a moderator removes a comment, it never puts words in its
// author's mouth, and a remote comment is edited only on its author's
// instance. The body is validated like a new comment's. Counts and
// notifications do not change.
//
// The edit is recorded as an Update activity in the same transaction. It
// is federated (bound to the comment's Create and addressed like it)
// when that Create is on record; its published time is the edit's, kept
// strictly after the comment's previous Update so receivers apply edits
// in order (spec v1 §7.5.5).
func (h *Handler) UpdateComment(
	ctx context.Context,
	req openapi.UpdateCommentRequestObject,
) (openapi.UpdateCommentResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.UpdateComment401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.UpdateComment400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}
	body := strings.TrimSpace(req.Body.Body)
	if body == "" {
		return openapi.UpdateComment400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "body is required"},
		}, nil
	}
	if utf8.RuneCountInString(body) > maxCommentRunes {
		return openapi.UpdateComment400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "body is too long"},
		}, nil
	}
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	row, err := New(h.Pool).GetComment(ctx, pgID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.DeletedAt.Valid) {
		return openapi.UpdateComment404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "comment not found"},
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("social: get comment: %w", err)
	}
	// As for DeleteComment, the gate is ownership: only the author edits,
	// and a comment of theirs on another instance's post names a post this
	// instance does not hold, so no post readability is asked.
	isOwn := row.AuthorUserRef != nil && *row.AuthorUserRef == caller.UserRef
	if !isOwn || !(caller.Can(CapPostsComment) || caller.Can(CapSystemAdmin)) {
		return openapi.UpdateComment403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "only the comment's author can edit it"},
		}, nil
	}

	commentIDStr := uuid.UUID(pgID.Bytes).String()
	postIDStr := uuid.UUID(row.TargetID.Bytes).String()
	createURI, createTo, err := h.localCommentCreate(ctx, caller.UserRef, commentIDStr)
	if err != nil {
		return nil, err
	}
	var saved Comment
	var gone bool
	err = h.activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		r, err := New(tx).EditComment(ctx, EditCommentParams{ID: pgID, Body: body})
		if errors.Is(err, pgx.ErrNoRows) {
			gone = true
			return activities.EmissionInput{}, errCommentAbsent
		}
		if err != nil {
			return activities.EmissionInput{}, fmt.Errorf("social: edit comment: %w", err)
		}
		saved = r
		published, err := nextEditPublished(ctx, tx, caller.UserRef, commentIDStr)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		em := emit.UpdateComment(h.actorContext(ctx, caller), commentIDStr, postIDStr, createURI, createTo, body, published)
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if gone {
		return openapi.UpdateComment404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "comment not found"},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	if row.TargetKind == "post" {
		h.invalidatePostCache(ctx, postIDStr)
	}
	return openapi.UpdateComment200JSONResponse(commentRowToAPI(saved)), nil
}

// maxCommentRunes bounds a comment body, the same bound as
// openapi.yaml CommentCreate.body and federation.CommentContentMaxRunes.
const maxCommentRunes = 10000

// nextEditPublished is the published time of a new Update of a comment:
// now, or one microsecond after the comment's newest Update when that is
// not earlier (a clock step back, or two edits in one microsecond). Edits
// of one comment are thereby strictly ordered by published, which is
// what a receiver orders them by (spec v1 §7.5.5). The comment row is
// locked by the caller's UPDATE, so two edits of it never race here.
func nextEditPublished(ctx context.Context, tx pgx.Tx, authorRef int64, commentID string) (time.Time, error) {
	var last pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `SELECT max(published_at) FROM activities
		WHERE source = 'local' AND activity_type = 'Update' AND object_kind = 'comment'
		  AND object_local_id = $1 AND actor_user_ref = $2`, commentID, authorRef).Scan(&last); err != nil {
		return time.Time{}, fmt.Errorf("social: last comment edit: %w", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if last.Valid && !now.After(last.Time) {
		now = last.Time.UTC().Add(time.Microsecond)
	}
	return now, nil
}

// localCommentCreate returns the id and `to` of the newest Create this
// instance recorded for a comment by its author, or "" and nil when there
// is none (a comment from before the activity ledger).
func (h *Handler) localCommentCreate(ctx context.Context, authorRef int64, commentID string) (string, []string, error) {
	var uri string
	var to []byte
	err := h.Pool.QueryRow(ctx, `SELECT activity_uri, to_uris FROM activities
		WHERE source = 'local' AND activity_type = 'Create' AND object_kind = 'comment'
		  AND object_local_id = $1 AND actor_user_ref = $2
		ORDER BY published_at DESC, id DESC LIMIT 1`, commentID, authorRef).Scan(&uri, &to)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("social: look up comment create: %w", err)
	}
	var recipients []string
	if len(to) > 0 {
		_ = json.Unmarshal(to, &recipients)
	}
	return uri, recipients, nil
}

// errCommentAbsent is the sentinel signalling "rows==0 from
// SoftDeleteComment" inside the WithEmissionFn closure. Used to
// roll back the tx + return 404 without treating the absent row
// as a server error.
var errCommentAbsent = errors.New("social: comment row absent")

// ---------------------------------------------------------------------------
// Whiteboards — top-level comments with annotation_type='whiteboard'
// ---------------------------------------------------------------------------
//
// Whiteboards are stored as comments so they inherit threading (reply
// to a sketch), likes, soft-delete, federation, and audit for free.
// Migration 00001 extended the comments.annotation_type CHECK to
// include 'whiteboard'; this is the HTTP surface that drives it.
//
// Capability: posts.comment (same gate as a regular comment).
// Whiteboards ARE comments at the storage layer — if we ever want to
// gate them separately a future migration can split the capability
// without restructuring the data.

func (h *Handler) ListPostWhiteboards(
	ctx context.Context,
	req openapi.ListPostWhiteboardsRequestObject,
) (openapi.ListPostWhiteboardsResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.ListPostWhiteboards401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	pgPostID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	if ok, err := h.postReadablePG(ctx, caller, pgPostID); err != nil {
		return nil, err
	} else if !ok {
		return openapi.ListPostWhiteboards404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "post not found"},
		}, nil
	}
	rows, err := New(h.Pool).ListWhiteboardsForPost(ctx, pgPostID)
	if err != nil {
		return nil, fmt.Errorf("social: list whiteboards: %w", err)
	}
	out := make(openapi.ListPostWhiteboards200JSONResponse, 0, len(rows))
	for _, r := range rows {
		out = append(out, commentRowToAPI(r))
	}
	return out, nil
}

func (h *Handler) CreatePostWhiteboard(
	ctx context.Context,
	req openapi.CreatePostWhiteboardRequestObject,
) (openapi.CreatePostWhiteboardResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.CreatePostWhiteboard401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !caller.Can(CapPostsComment) && !caller.Can(CapSystemAdmin) {
		return openapi.CreatePostWhiteboard403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.CreatePostWhiteboard400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}
	// Marshal the content payload back to JSON for storage. The
	// generated type is the validated WhiteboardContent struct; re-
	// marshalling preserves the schema-validated shape without us
	// re-walking each field.
	contentBytes, err := json.Marshal(req.Body.Content)
	if err != nil {
		return openapi.CreatePostWhiteboard400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "invalid content payload"},
		}, nil
	}
	// Light client-side-validation backstop — we trust openapi-codegen's
	// validation for shape, but defend against an empty layers array
	// slipping through (the schema requires minItems=1 but a malicious
	// client could still send raw bytes via a different path later).
	if len(contentBytes) < 2 {
		return openapi.CreatePostWhiteboard400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "content is required"},
		}, nil
	}

	pgPostID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	if ok, err := h.postReadablePG(ctx, caller, pgPostID); err != nil {
		return nil, err
	} else if !ok {
		return openapi.CreatePostWhiteboard404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "post not found"},
		}, nil
	}

	title := ""
	if req.Body.Title != nil {
		title = strings.TrimSpace(*req.Body.Title)
	}

	// Whiteboards are top-level by definition — we don't reply to a
	// whiteboard with another whiteboard. Replies are normal comments
	// threaded under it via parent_id (handled by the regular
	// CreatePostComment handler).
	newID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	annotationType := "whiteboard"
	postIDStr := uuid.UUID(pgPostID.Bytes).String()

	// Look up post author/title before the tx so emit input is built.
	annRef := emit.AnnotationRef{
		CommentID:      uuid.UUID(newID.Bytes).String(),
		PostID:         postIDStr,
		AnnotationKind: annotationType,
	}
	if post, err := New(h.Pool).GetPostAuthorAndTitle(ctx, pgPostID); err == nil {
		annRef.PostAuthorRef = post.AuthorUserRef
		annRef.PostTitle = post.Title
		annRef.PostAuthorURI = h.actorURIForUserRef(ctx, post.AuthorUserRef)
	}

	// Gold-standard path: CreateComment row + aa:Annotation
	// activity per ADR 0043 + comment_on_my_post notification
	// (annotations surface in the same inbox). 1.22.B-cleanup
	// made activities required.
	var saved Comment
	em := emit.CreateAnnotation(h.actorContext(ctx, caller), annRef)
	err = h.activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		r, err := New(tx).CreateComment(ctx, CreateCommentParams{
			ID:             newID,
			TargetKind:     "post",
			TargetID:       pgPostID,
			ParentID:       pgtype.UUID{},
			RootID:         newID,
			Depth:          0,
			AuthorUserRef:  &caller.UserRef,
			Body:           title,
			BodyHtml:       "",
			AnnotationType: &annotationType,
			AnnotationData: contentBytes,
		})
		if err != nil {
			return activities.EmissionInput{}, fmt.Errorf("social: create whiteboard: %w", err)
		}
		saved = r
		return activities.EmissionInput{
			Activity:      em.Activity,
			Notifications: convertNotifications(em.Notifications),
		}, nil
	})
	if err != nil {
		return nil, err
	}
	return openapi.CreatePostWhiteboard201JSONResponse(commentRowToAPI(saved)), nil
}

// ---------------------------------------------------------------------------
// Text-range annotations — doc-viewer review tools.
// ---------------------------------------------------------------------------
//
// Same storage trick as whiteboards: a text annotation is a top-level
// comments row with annotation_type='text-range'. annotation_data
// carries { style, color, start_line, start_col, end_line, end_col,
// resolved }. Replies on annotations thread under it via the regular
// comment thread query — only the top-level anchors surface here.

func (h *Handler) ListAssetTextAnnotations(
	ctx context.Context,
	req openapi.ListAssetTextAnnotationsRequestObject,
) (openapi.ListAssetTextAnnotationsResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.ListAssetTextAnnotations401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	pgAssetID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	if ok, err := h.assetContentReadablePG(ctx, caller, pgAssetID); err != nil {
		return nil, err
	} else if !ok {
		return openapi.ListAssetTextAnnotations404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "asset not found"},
		}, nil
	}
	rows, err := New(h.Pool).ListTextAnnotationsForAsset(ctx, pgAssetID)
	if err != nil {
		return nil, fmt.Errorf("social: list text annotations: %w", err)
	}
	out := make(openapi.ListAssetTextAnnotations200JSONResponse, 0, len(rows))
	for _, r := range rows {
		out = append(out, commentRowToAPI(r))
	}
	return out, nil
}

func (h *Handler) CreateAssetTextAnnotation(
	ctx context.Context,
	req openapi.CreateAssetTextAnnotationRequestObject,
) (openapi.CreateAssetTextAnnotationResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.CreateAssetTextAnnotation401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !caller.Can(CapPostsComment) && !caller.Can(CapSystemAdmin) {
		return openapi.CreateAssetTextAnnotation403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.CreateAssetTextAnnotation400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}
	pgAssetID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	if ok, err := h.assetContentReadablePG(ctx, caller, pgAssetID); err != nil {
		return nil, err
	} else if !ok {
		return openapi.CreateAssetTextAnnotation404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "asset not found"},
		}, nil
	}
	anchorBytes, err := json.Marshal(req.Body.Anchor)
	if err != nil {
		return openapi.CreateAssetTextAnnotation400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "invalid anchor payload"},
		}, nil
	}
	body := ""
	if req.Body.Body != nil {
		body = *req.Body.Body
	}
	newID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	annotationType := "text-range"
	row, err := New(h.Pool).CreateComment(ctx, CreateCommentParams{
		ID:             newID,
		TargetKind:     "asset",
		TargetID:       pgAssetID,
		ParentID:       pgtype.UUID{},
		RootID:         newID,
		Depth:          0,
		AuthorUserRef:  &caller.UserRef,
		Body:           body,
		BodyHtml:       "",
		AnnotationType: &annotationType,
		AnnotationData: anchorBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("social: create text annotation: %w", err)
	}
	return openapi.CreateAssetTextAnnotation201JSONResponse(commentRowToAPI(row)), nil
}

func (h *Handler) UpdateTextAnnotation(
	ctx context.Context,
	req openapi.UpdateTextAnnotationRequestObject,
) (openapi.UpdateTextAnnotationResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.UpdateTextAnnotation401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.UpdateTextAnnotation400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	existing, err := New(h.Pool).GetComment(ctx, pgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return openapi.UpdateTextAnnotation404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "annotation not found"},
			}, nil
		}
		return nil, fmt.Errorf("social: load annotation: %w", err)
	}
	if existing.DeletedAt.Valid {
		return openapi.UpdateTextAnnotation404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "annotation not found"},
		}, nil
	}
	if existing.AnnotationType == nil || *existing.AnnotationType != "text-range" {
		return openapi.UpdateTextAnnotation400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "not a text-range annotation"},
		}, nil
	}
	// The asset gate (#1135), and it runs BEFORE the author/moderator
	// check on purpose. This handler echoes the stored row back, so an
	// update is also a read; the moderator disjunct below is exactly the
	// principal who would otherwise edit — and read — annotations on a
	// document they were never admitted to. Placing the gate after it
	// would also make the refusal distinguishable (403 "not the author"
	// on an asset you cannot reach vs 404 on one that does not exist),
	// which is the oracle #1132 closed.
	//
	// A row whose target is not an asset is not this endpoint's object
	// at all; it collapses into the same 404 rather than reaching a gate
	// that would ask the assets table about a post id.
	if existing.TargetKind != "asset" {
		return openapi.UpdateTextAnnotation404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "annotation not found"},
		}, nil
	}
	if ok, gerr := h.assetContentReadablePG(ctx, caller, existing.TargetID); gerr != nil {
		return nil, gerr
	} else if !ok {
		return openapi.UpdateTextAnnotation404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "annotation not found"},
		}, nil
	}
	// Author can always update; moderators (comments.delete.any holders)
	// can also update — we treat the moderator cap as "manage any
	// comment" for now since we don't have a separate update gate.
	isAuthor := existing.AuthorUserRef != nil && *existing.AuthorUserRef == caller.UserRef
	isMod := caller.Can(CapCommentsDeleteAny) || caller.Can(CapSystemAdmin)
	if !isAuthor && !isMod {
		return openapi.UpdateTextAnnotation403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "not the author"},
		}, nil
	}

	// Resolve next anchor — caller can pass a full anchor or omit it
	// to keep the existing blob.
	anchorBytes := existing.AnnotationData
	if req.Body.Anchor != nil {
		nb, err := json.Marshal(req.Body.Anchor)
		if err != nil {
			return openapi.UpdateTextAnnotation400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "invalid anchor payload"},
			}, nil
		}
		anchorBytes = nb
	}

	params := UpdateAnnotationDataParams{
		ID:             pgID,
		AnnotationData: anchorBytes,
	}
	if req.Body.Body != nil {
		params.Body = req.Body.Body
	}
	row, err := New(h.Pool).UpdateAnnotationData(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return openapi.UpdateTextAnnotation404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "annotation not found"},
			}, nil
		}
		return nil, fmt.Errorf("social: update annotation: %w", err)
	}
	return openapi.UpdateTextAnnotation200JSONResponse(commentRowToAPI(row)), nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// commentRowToAPI converts the sqlc-generated Comment model (used by
// both ListThreadForTarget and CreateComment — sqlc returns the same
// shape for both queries) into the openapi response shape.
func commentRowToAPI(r Comment) openapi.Comment {
	// Federation: local-authored rows have AuthorUserRef set +
	// PeerID/ActorUri NULL. Remote-authored rows (per phase
	// 1.22.D) have AuthorUserRef NULL + PeerID + ActorUri
	// populated. The display_name comes from the per-thread
	// query's LEFT JOIN against federation_remote_actors —
	// commentRowToAPI doesn't see it directly, so the caller
	// (commentThreadRowToAPI for ListThreadForTarget) overrides
	// after this builder runs.
	out := openapi.Comment{
		Id:            openapi_types.UUID(r.ID.Bytes),
		TargetKind:    openapi.CommentTargetKind(r.TargetKind),
		TargetId:      openapi_types.UUID(r.TargetID.Bytes),
		RootId:        openapi_types.UUID(r.RootID.Bytes),
		Depth:         int(r.Depth),
		AuthorUserRef: r.AuthorUserRef,
		Body:          r.Body,
		BodyHtml:      r.BodyHtml,
		LikeCount:     r.LikeCount,
		CreatedAt:     r.CreatedAt.Time,
		UpdatedAt:     r.UpdatedAt.Time,
	}
	if r.PeerID.Valid {
		pid := openapi_types.UUID(r.PeerID.Bytes)
		out.PeerId = &pid
	}
	out.ActorUri = r.ActorUri
	if r.ParentID.Valid {
		v := openapi_types.UUID(r.ParentID.Bytes)
		out.ParentId = &v
	}
	if r.AnnotationType != nil {
		v := openapi.CommentAnnotationType(*r.AnnotationType)
		out.AnnotationType = &v
	}
	if len(r.AnnotationData) > 0 {
		// JSONB → generic map. The schema is per-annotation_type and
		// validated client-side; we don't want to bake every variant
		// into the Go type system.
		var data map[string]interface{}
		if err := json.Unmarshal(r.AnnotationData, &data); err == nil && data != nil {
			out.AnnotationData = &data
		}
	}
	if r.EditedAt.Valid {
		t := r.EditedAt.Time
		out.EditedAt = &t
	}
	return out
}

// threadRowToAPI projects a ListThreadForTargetRow (the per-
// thread query that LEFT-JOINs federation_remote_actors for
// display_name) onto openapi.Comment. Mirrors commentRowToAPI
// but also populates DisplayName for remote-authored rows so
// the UI can render "<display_name> @ <peer host>" without a
// follow-up fetch.
func threadRowToAPI(r ListThreadForTargetRow) openapi.Comment {
	out := commentRowToAPI(Comment{
		ID:             r.ID,
		TargetKind:     r.TargetKind,
		TargetID:       r.TargetID,
		ParentID:       r.ParentID,
		RootID:         r.RootID,
		Depth:          r.Depth,
		AuthorUserRef:  r.AuthorUserRef,
		Body:           r.Body,
		BodyHtml:       r.BodyHtml,
		AnnotationType: r.AnnotationType,
		AnnotationData: r.AnnotationData,
		LikeCount:      r.LikeCount,
		EditedAt:       r.EditedAt,
		DeletedAt:      r.DeletedAt,
		OriginServerID: r.OriginServerID,
		CreatedAt:      r.CreatedAt,
		UpdatedAt:      r.UpdatedAt,
		PeerID:         r.PeerID,
		ActorUri:       r.ActorUri,
		ActivityUri:    r.ActivityUri,
	})
	if r.RemoteDisplayName != "" {
		dn := r.RemoteDisplayName
		out.DisplayName = &dn
	}
	return out
}

// Cursor: just the root_created_at — the thread query advances by
// strictly-older roots. base64-url-encoded RFC3339Nano so it survives
// in URL params cleanly.
func encodeCommentCursor(t time.Time) string {
	return base64.RawURLEncoding.EncodeToString([]byte(t.UTC().Format(time.RFC3339Nano)))
}

func decodeCommentCursor(s string) (time.Time, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, string(raw))
}

// Compile-time strict-server interface assertion.
var _ interface {
	GetPostLike(context.Context, openapi.GetPostLikeRequestObject) (openapi.GetPostLikeResponseObject, error)
	LikePost(context.Context, openapi.LikePostRequestObject) (openapi.LikePostResponseObject, error)
	UnlikePost(context.Context, openapi.UnlikePostRequestObject) (openapi.UnlikePostResponseObject, error)
	ListPostComments(context.Context, openapi.ListPostCommentsRequestObject) (openapi.ListPostCommentsResponseObject, error)
	CreatePostComment(context.Context, openapi.CreatePostCommentRequestObject) (openapi.CreatePostCommentResponseObject, error)
	DeleteComment(context.Context, openapi.DeleteCommentRequestObject) (openapi.DeleteCommentResponseObject, error)
	ListPostWhiteboards(context.Context, openapi.ListPostWhiteboardsRequestObject) (openapi.ListPostWhiteboardsResponseObject, error)
	CreatePostWhiteboard(context.Context, openapi.CreatePostWhiteboardRequestObject) (openapi.CreatePostWhiteboardResponseObject, error)
} = (*Handler)(nil)

// invalidatePostCache drops the `posts` by-id cache entry for one post,
// locally and on every peer instance, after a mutation whose DB trigger
// moved a counter on the posts row.
//
// Why it lives here and not in `posts`: `posts` imports `social`, so
// `social` cannot import `posts` back. The registry takes a plain
// domain string, and that string is cache.DomainPostByID — a shared
// constant precisely so the two packages cannot drift apart on it. See
// its doc comment.
//
// InvalidateNow, not Emit: the reader's next request can be the very
// next one — a feed reload immediately after clicking the heart is the
// normal case — so the local LRU has to be dropped synchronously rather
// than via a NOTIFY round trip.
//
// Best-effort and nil-safe, the same discipline posts.cacheInvalidate
// applies: a cache invalidation that fails must not turn a completed
// like into a 500. It logs and returns.
func (h *Handler) invalidatePostCache(ctx context.Context, postID string) {
	if h.registry == nil || postID == "" {
		return
	}
	if err := h.registry.InvalidateNow(ctx, cache.DomainPostByID, postID); err != nil {
		h.Logger.LogAttrs(ctx, slog.LevelWarn, "social.post_cache.invalidate.error",
			slog.String("domain", cache.DomainPostByID),
			slog.String("key", postID),
			slog.String("err", err.Error()),
		)
	}
}
