// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// A signed-in user's own Like of a received asset (#1608, ADR 0108
// owner-directed actions): the federation v1 Like (#1611) of the asset's
// URI on its origin, and its withdrawal, the v1 Undo of that Like (#1572),
// both recorded by the activities writer and sent to the record's own peer
// by the outbox. The caller's own state is federation_received_asset_likes
// (00132), keyed by peer and origin asset URI, so every received version of
// one asset is one Like. Nothing here is a count, a local like or the
// owner's ledger.

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// LikeTarget is a received asset a caller may like (or, comment.go,
// comment on) now, bound from the received record and never from a
// request: the peer it came from, the asset's URI on that peer's origin,
// and the verified actor of the record's announcement, the Like's (or the
// comment's) recipient. It is never the local identity the files were
// fetched as (signer_actor_uri).
type LikeTarget struct {
	PeerID         uuid.UUID
	OriginAssetURI string
	RecipientURI   string
}

// readViewable reads record id under the viewing rule (ViewableSQL) for
// caller inside tx; ok false for anything the caller cannot view now.
func readViewable(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (LikeTarget, bool, error) {
	var t LikeTarget
	err := tx.QueryRow(ctx, `SELECT r.peer_id, r.origin_asset_uri, r.actor_uri
		  FROM federation_received_assets r
		 WHERE r.id = $2 AND `+ViewableSQL("r", "$1"), caller, id).Scan(&t.PeerID, &t.OriginAssetURI, &t.RecipientURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return LikeTarget{}, false, nil
	}
	if err != nil {
		return LikeTarget{}, false, fmt.Errorf("receivedassets: viewable: %w", err)
	}
	return t, true, nil
}

// AuthorizeLike decides, inside tx (the transaction that records the
// Like), whether caller may like received record id now, and binds the
// Like's target from the record. View scope is enough.
//
// It reads the record under the viewing rule, then takes, in this order,
// the peer row, every grant of the asset received from that peer (by
// grant_activity_uri) and the record FOR SHARE, and reads the rule again:
// a peer disable (its row FOR UPDATE), a grant end (FOR UPDATE), a
// withdrawal or a supersession of the record (FOR UPDATE, after the
// asset's advisory lock) is then either committed before the second read,
// which sees it, or waits for this transaction. None of them waits on a
// lock this order holds first, so there is no cycle.
//
// The final decision is made only over the grant rows this transaction
// holds: the ids its FOR SHARE statement returned, which stay locked until
// commit. One of them must still be live, cover the caller (peer-wide or
// bound to the caller) and be unexpired by clock_timestamp(), read in its
// own statement once those locks are held (the rule's now() is the
// transaction's start). A grant committed after that statement began (a
// replacement share, say) is not among them and authorises nothing here,
// even though the second read may see it: the request is refused, and the
// next request locks and decides on it. The record, its announcing actor
// and the peer must share one origin (validated at receipt; checked again,
// failing closed), and the announcing actor must be a recipient the
// outbox can address: a canonical actor of that origin (RecipientOK, the
// rule Resolver.likeRecipient applies to an asset Like). ok false is the
// read's own not-found answer.
func AuthorizeLike(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (LikeTarget, bool, error) {
	t, held, instanceURL, ok, err := lockViewable(ctx, tx, caller, id)
	if err != nil || !ok {
		return LikeTarget{}, false, err
	}
	live, _, _, err := heldScope(ctx, tx, t, caller, held)
	if err != nil {
		return LikeTarget{}, false, err
	}
	if !live || !boundToItsOrigin(t, instanceURL) {
		return LikeTarget{}, false, nil
	}
	return t, true, nil
}

// lockViewable is the locking part of AuthorizeLike and AuthorizeComment:
// it reads record id under the viewing rule for caller, then takes, in
// this order, the peer row, every grant of the asset received from that
// peer (lockAssetGrants) and the record FOR SHARE, and reads the rule
// again. It answers the record's target as the second read saw it, the
// grant ids this transaction holds and the peer's instance URL; ok false
// when the record is not viewable at either read, it changed between
// them, the peer is gone, or no grant of it is held. The decision itself
// is the caller's, over exactly those held ids (heldScope).
func lockViewable(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (t LikeTarget, held []uuid.UUID, instanceURL string, ok bool, err error) {
	if caller <= 0 {
		return LikeTarget{}, nil, "", false, nil
	}
	before, ok, err := readViewable(ctx, tx, caller, id)
	if err != nil || !ok {
		return LikeTarget{}, nil, "", false, err
	}
	err = tx.QueryRow(ctx, `SELECT instance_url FROM federation_peers WHERE id = $1 FOR SHARE`, before.PeerID).Scan(&instanceURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return LikeTarget{}, nil, "", false, nil
	}
	if err != nil {
		return LikeTarget{}, nil, "", false, fmt.Errorf("receivedassets: lock peer: %w", err)
	}
	held, err = lockAssetGrants(ctx, tx, before.PeerID, before.OriginAssetURI)
	if err != nil {
		return LikeTarget{}, nil, "", false, err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM federation_received_assets WHERE id = $1 FOR SHARE`, id); err != nil {
		return LikeTarget{}, nil, "", false, fmt.Errorf("receivedassets: lock record: %w", err)
	}
	t, ok, err = readViewable(ctx, tx, caller, id)
	if err != nil || !ok || t.PeerID != before.PeerID || t.OriginAssetURI != before.OriginAssetURI || len(held) == 0 {
		return LikeTarget{}, nil, "", false, err
	}
	return t, held, instanceURL, true, nil
}

// heldScope reads, over only the grant ids in held (the rows lockViewable's
// FOR SHARE returned, locked until commit), whether one of them is a live
// direct grant of t's asset from t's peer that covers caller (peer-wide, or
// bound to caller) and is unexpired by clock_timestamp(), read in this
// statement once those locks are held (the rule's now() is the
// transaction's start): live; whether such a grant is also at comment
// scope or above (comment, annotate or remix): comment; and whether one is
// at annotate scope or above (annotate or remix, #1578): annotate. A grant
// committed after the locking statement began is not in held and counts
// for none of them.
func heldScope(ctx context.Context, tx pgx.Tx, t LikeTarget, caller int64, held []uuid.UUID) (live, comment, annotate bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(TRUE), FALSE), COALESCE(bool_or(g.scope IN ('comment', 'annotate', 'remix')), FALSE),
		       COALESCE(bool_or(g.scope IN ('annotate', 'remix')), FALSE)
		  FROM federation_inbound_grants g
		 WHERE g.id = ANY($4::uuid[])
		   AND g.peer_id = $1 AND g.object_kind = 'asset' AND g.object_uri = $2 AND g.state = 'live'
		   AND (g.expires_at IS NULL OR g.expires_at > clock_timestamp())
		   AND ((g.recipient_user_ref IS NULL AND g.target_user_uri IS NULL) OR g.recipient_user_ref = $3)`,
		t.PeerID, t.OriginAssetURI, caller, held).Scan(&live, &comment, &annotate); err != nil {
		return false, false, false, fmt.Errorf("receivedassets: grant clock: %w", err)
	}
	return live, comment, annotate, nil
}

// boundToItsOrigin reports whether t's record, its announcing actor and its
// peer (instanceURL) share one origin and that actor is a recipient the
// outbox can address (RecipientOK), failing closed.
func boundToItsOrigin(t LikeTarget, instanceURL string) bool {
	origin := federation.OriginOf(instanceURL)
	return origin != "" && federation.OriginOf(t.OriginAssetURI) == origin && RecipientOK(t.RecipientURI, instanceURL)
}

// lockAssetGrants takes every grant of the asset uri received from peer
// FOR SHARE, in grant_activity_uri order, and returns the ids it holds
// until the transaction ends: the only grants AuthorizeLike and
// AuthorizeComment decide on.
func lockAssetGrants(ctx context.Context, tx pgx.Tx, peer uuid.UUID, uri string) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM federation_inbound_grants
		 WHERE peer_id = $1 AND object_kind = 'asset' AND object_uri = $2
		 ORDER BY grant_activity_uri FOR SHARE`, peer, uri)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: lock grants: %w", err)
	}
	defer rows.Close()
	var held []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("receivedassets: lock grants: %w", err)
		}
		held = append(held, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedassets: lock grants: %w", err)
	}
	return held, nil
}

// RecipientOK reports whether actor is a recipient an owner-directed Like
// of a received asset may be addressed to: a canonical actor
// (https://<origin>/users/<name>, no query, fragment or user info) of the
// origin of the peer instanceURL, as federation.LocalUsername reads one.
// Recording (AuthorizeLike) and queueing (outbox Resolver.likeRecipient,
// for the asset kind) both decide with it, so a Like is never recorded for
// a recipient the outbox would refuse. There is no peer-wide fallback.
func RecipientOK(actor, instanceURL string) bool {
	origin := federation.OriginOf(instanceURL)
	if origin == "" {
		return false
	}
	_, ok := federation.LocalUsername(actor, origin)
	return ok
}

// LikeState reads, inside tx, whether caller has a Like that is not
// withdrawn of the asset received record id is a version of: first the
// record under the viewing rule, and only when it is viewable now the
// caller's own Like of it, by its peer and origin asset URI, through any
// received version. viewable false is the read's own not-found answer, and
// then no Like state is read. Never another user's Like, and never a count.
func LikeState(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (liked, viewable bool, err error) {
	if caller <= 0 {
		return false, false, nil
	}
	t, ok, err := readViewable(ctx, tx, caller, id)
	if err != nil || !ok {
		return false, false, err
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_asset_likes
		 WHERE actor_user_ref = $1 AND peer_id = $2 AND origin_asset_uri = $3 AND withdrawn_at IS NULL)`,
		caller, t.PeerID, t.OriginAssetURI).Scan(&liked); err != nil {
		return false, false, fmt.Errorf("receivedassets: like state: %w", err)
	}
	return liked, true, nil
}

// RecordLike records, inside tx, caller's Like of t as likeActivityURI,
// unless caller already has a Like of the same asset (the same peer and
// origin asset URI, through any received version) that is not withdrawn:
// then it records nothing and returns false. A concurrent Like of the same
// asset by the same caller waits on the active-Like key and then records
// nothing.
func RecordLike(ctx context.Context, tx pgx.Tx, caller int64, t LikeTarget, likeActivityURI string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO federation_received_asset_likes
		 (actor_user_ref, peer_id, origin_asset_uri, recipient_uri, like_activity_uri)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (actor_user_ref, peer_id, origin_asset_uri) WHERE withdrawn_at IS NULL DO NOTHING`,
		caller, t.PeerID, t.OriginAssetURI, t.RecipientURI, likeActivityURI)
	if err != nil {
		return false, fmt.Errorf("receivedassets: record like: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ActiveLike is a caller's Like of a received asset that is not withdrawn,
// as it was sent: its activity id and the recipient it was addressed to.
type ActiveLike struct {
	id              uuid.UUID
	LikeActivityURI string
	RecipientURI    string
}

// activeLikeSQL selects caller's ($1) Like that is not withdrawn of the
// asset received record $2 is a version of, by its peer and origin asset
// URI, whatever the record's state. No grant is read.
const activeLikeSQL = `SELECT l.id, l.like_activity_uri, l.recipient_uri
	  FROM federation_received_assets r
	  JOIN federation_received_asset_likes l
	    ON l.peer_id = r.peer_id AND l.origin_asset_uri = r.origin_asset_uri
	 WHERE r.id = $2 AND l.actor_user_ref = $1 AND l.withdrawn_at IS NULL`

// lockLike runs query (activeLikeSQL or ownLikeSQL: caller $1, key $2, the
// Like row as l) FOR UPDATE OF l: caller's one Like row that is not
// withdrawn that query names, locked until tx ends; ok false when there is
// none. Neither query reads a grant, and neither reads or locks another
// user's Like: with activeLikeSQL the received record may be in any state
// (complete, superseded, withdrawn, its grant ended), and ownLikeSQL reads
// no received record at all, so a Like can be withdrawn after the share has
// ended. Both name the same Like row, so a concurrent withdrawal of the same
// Like, through either, waits on the row lock, reads the row again and
// finds none.
func lockLike(ctx context.Context, tx pgx.Tx, query string, caller int64, key uuid.UUID) (ActiveLike, bool, error) {
	if caller <= 0 {
		return ActiveLike{}, false, nil
	}
	var l ActiveLike
	err := tx.QueryRow(ctx, query+`
		 FOR UPDATE OF l`, caller, key).Scan(&l.id, &l.LikeActivityURI, &l.RecipientURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return ActiveLike{}, false, nil
	}
	if err != nil {
		return ActiveLike{}, false, fmt.Errorf("receivedassets: lock like: %w", err)
	}
	return l, true, nil
}

// WithdrawLike marks l, locked by lockLike in tx, withdrawn by the Undo
// undoActivityURI.
func WithdrawLike(ctx context.Context, tx pgx.Tx, l ActiveLike, undoActivityURI string) error {
	tag, err := tx.Exec(ctx, `UPDATE federation_received_asset_likes
		   SET withdrawn_at = now(), undo_activity_uri = $2
		 WHERE id = $1 AND withdrawn_at IS NULL`, l.id, undoActivityURI)
	if err != nil {
		return fmt.Errorf("receivedassets: withdraw like: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("receivedassets: withdraw like: the locked Like is gone")
	}
	return nil
}

// The capabilities a received asset's Like needs, as a received post's
// Like checks them (social.CapPostsLike, social.CapSystemAdmin).
const (
	capPostsLike   = "posts.like"
	capSystemAdmin = "system.admin"
)

var (
	// errLikeUnchanged rolls the Like transaction back with nothing
	// recorded: a repeat, or (with the not-viewable flag) a refusal.
	errLikeUnchanged = errors.New("receivedassets: like unchanged")
	// errRecorderNotWired: no activities writer or no base URL source.
	errRecorderNotWired = errors.New("receivedassets: like recording is not wired")
	// errNoBaseURL: no public origin is configured to mint under.
	errNoBaseURL = errors.New("receivedassets: no public base URL to mint the like under")
)

func unauthorized() openapi.UnauthorizedJSONResponse {
	return openapi.UnauthorizedJSONResponse{Error: "authentication required"}
}

// GetReceivedAssetLike answers the caller's own Like state of the asset
// received record id is a version of (#1608): 401 anonymous; then, from
// one read transaction, 404 (the same as GetReceivedAsset) unless the
// record is viewable now, else {liked}. Needs no capability.
func (h *Handler) GetReceivedAssetLike(ctx context.Context, req openapi.GetReceivedAssetLikeRequestObject) (openapi.GetReceivedAssetLikeResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return openapi.GetReceivedAssetLike401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	var liked, viewable bool
	err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		liked, viewable, err = LikeState(ctx, tx, caller, uuid.UUID(req.Id))
		return err
	})
	if err != nil {
		return nil, err
	}
	if !viewable {
		return openapi.GetReceivedAssetLike404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	return openapi.GetReceivedAssetLike200JSONResponse{Body: openapi.PostLikeState{Liked: liked},
		Headers: openapi.GetReceivedAssetLike200ResponseHeaders{CacheControl: noStore()}}, nil
}

// LikeReceivedAsset records the caller's Like of the asset received record
// id is a version of and leaves it to the outbox to send to the record's
// own peer (#1608).
//
// The gate order is LikeReceivedPost's: 401 anonymous, 403 no capability,
// then, in the recording transaction, AuthorizeLike: 404 not viewable now
// (the read's own answer, whatever the reason, a withdrawn record
// included). Nothing about the Like's target comes from the request: the
// actor is the session's user, and the peer, the asset's origin URI and the
// recipient (the record's verified announcing actor) are the record's.
//
// The Like is the federation v1 Like of another instance's object (#1611),
// built by the same emitter with the asset kind: `object` is the asset's
// URI on its origin, `to` the recipient, and target_peer_id the record's
// peer, so the outbox addresses it to exactly that peer while it is
// enabled, connected, the asset's origin, a live direct asset grant from
// it covers the caller and the recipient is an actor of that origin
// (Resolver.likeRecipient). The caller's own state is recorded in the same
// transaction (RecordLike): while it is not withdrawn a repeat answers 204
// and records nothing.
func (h *Handler) LikeReceivedAsset(ctx context.Context, req openapi.LikeReceivedAssetRequestObject) (openapi.LikeReceivedAssetResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return openapi.LikeReceivedAsset401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if !caller.Can(capPostsLike) && !caller.Can(capSystemAdmin) {
		return openapi.LikeReceivedAsset403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.like capability required"}}, nil
	}
	if h.Activities == nil || h.SiteBaseURL == nil {
		return nil, errRecorderNotWired
	}
	base := h.SiteBaseURL(ctx)
	if base == "" {
		return nil, errNoBaseURL
	}
	id := uuid.UUID(req.Id)
	var notViewable bool
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		target, ok, err := AuthorizeLike(ctx, tx, caller.UserRef, id)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			notViewable = true
			return activities.EmissionInput{}, errLikeUnchanged
		}
		em := emit.Like(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base}, emit.PostRef{
			AuthorURI:   target.RecipientURI,
			TargetURI:   target.OriginAssetURI,
			OwnerPeerID: target.PeerID.String(),
			TargetKind:  activities.ObjectKindAsset,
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
		if notViewable {
			return openapi.LikeReceivedAsset404JSONResponse{NotFoundJSONResponse: notFound()}, nil
		}
		return openapi.LikeReceivedAsset204Response{Headers: openapi.LikeReceivedAsset204ResponseHeaders{CacheControl: noStore()}}, nil
	}
	if err != nil {
		return nil, err
	}
	return openapi.LikeReceivedAsset204Response{Headers: openapi.LikeReceivedAsset204ResponseHeaders{CacheControl: noStore()}}, nil
}

// UnlikeReceivedAsset withdraws the caller's own Like of the asset
// received record id is a version of, if one is not withdrawn (#1608).
//
// The withdrawal is the federation v1 Undo of that Like (#1572), built by
// the same emitter: its object is the Like's activity id and its `to` the
// recipient the Like was addressed to, both as recorded with the Like. It
// is recorded in the transaction that marks the Like withdrawn; the outbox
// sends it to exactly the recipients the Like was queued for
// (Resolver.priorRecipients), with no grant needed. The record may be in
// any state. 401 anonymous; otherwise 204 whether a Like was withdrawn now
// or there was none (an unknown id, another user's Like, a repeat), so the
// answer says nothing about the record. No capability is needed.
//
// The activities writer and a public origin are needed only to withdraw a
// Like that exists: with nothing to withdraw, an unwired recorder or an
// unset base URL still answers 204 and records nothing.
func (h *Handler) UnlikeReceivedAsset(ctx context.Context, req openapi.UnlikeReceivedAssetRequestObject) (openapi.UnlikeReceivedAssetResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return openapi.UnlikeReceivedAsset401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	done := openapi.UnlikeReceivedAsset204Response{Headers: openapi.UnlikeReceivedAsset204ResponseHeaders{CacheControl: noStore()}}
	if err := h.withdrawLike(ctx, caller, activeLikeSQL, uuid.UUID(req.Id)); err != nil {
		return nil, err
	}
	return done, nil
}

// withdrawLike withdraws caller's own Like that query (activeLikeSQL, keyed
// by a received record, or ownLikeSQL, keyed by the Like record itself)
// selects for key, if there is one that is not withdrawn: the federation v1
// Undo of that Like (#1572), built by the same emitter, whose object is the
// Like's activity id and whose `to` is the recipient the Like was addressed
// to, both as recorded with the Like. It is recorded in the activity
// transaction that locks the Like row (lockLike) and marks it withdrawn, so
// the row stays locked until its one Undo and the withdrawn marker commit
// together, and the outbox sends it to exactly the recipients the Like was
// queued for (Resolver.priorRecipients), with no grant needed. When there
// is none, nothing is recorded and nil is returned.
//
// The activities writer and a public origin are needed only to withdraw a
// Like that exists: with nothing to withdraw, an unwired recorder or an
// unset base URL still succeeds and records nothing; with a Like to
// withdraw, either fails the request with nothing recorded.
func (h *Handler) withdrawLike(ctx context.Context, caller *auth.Identity, query string, key uuid.UUID) error {
	if h.Activities == nil || h.SiteBaseURL == nil {
		// No recorder: a no-op is still a no-op; a Like to withdraw is a
		// wiring fault.
		var found bool
		if err := h.Pool.QueryRow(ctx, `SELECT EXISTS (`+query+`)`, caller.UserRef, key).Scan(&found); err != nil {
			return fmt.Errorf("receivedassets: like lookup: %w", err)
		}
		if found {
			return errRecorderNotWired
		}
		return nil
	}
	base := h.SiteBaseURL(ctx)
	err := h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		like, ok, err := lockLike(ctx, tx, query, caller.UserRef, key)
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
			like.LikeActivityURI, emit.PostRef{AuthorURI: like.RecipientURI})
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
