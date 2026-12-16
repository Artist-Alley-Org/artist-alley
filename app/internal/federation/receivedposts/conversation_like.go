// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// ApplyLike decides and stores a conversation Like (a Like of the post
// carrying aa:audience, §16.8) in one transaction, against the received
// post of exactly the grant its aa:audience names. It is the origin's own
// Like of the post it shared, signed by an actor of that peer, and is kept
// in federation_received_conversation_likes: never a local user's Like of
// a received post (federation_received_post_likes) and never a Like of a
// local object.
//
// Every decision is made here, under the transaction's locks, in the order
// §16.8 gives and every writer of a received post takes them: the peer
// (enabled, connected, both profiles), the exact grant (lockAudienceGrant:
// when it is not applied, read again under the per-peer lock every grant
// apply holds, with its aa:Share), the grant's received post FOR SHARE (a
// retraction or a revision of it waits for this transaction, or this one
// sees its result), the Like's identity, then the Like row.
//
//   - It waits only for an exact in-profile dependency: the named grant
//     while its admitted aa:Share is pending (awaiting_grant), and that
//     grant's snapshot while it has none (awaiting_post).
//   - The grant must be applied, live (by the database clock after its
//     lock), at comment scope or above, and of this very post, and the
//     delivery bound to it by its own receipt: a peer-wide grant takes a
//     Like in clear, a grant bound to one user only a Like sealed to that
//     user (#1608, 00131; deliveryBinding); anything else is refused with
//     audience_refused, and nothing is ever bound to another grant. A view
//     grant receives no conversation Like.
//   - The received post must be public and not retracted: a post its
//     author retracted under this grant never acquires a Like
//     (conversation_invalid), and a Like waiting for it is refused.
//   - An Undo of this Like that arrived first, from the same peer and actor
//     under the same grant (a tombstone), stores it already undone: it is
//     never counted. A tombstone of another actor or grant does not touch
//     it.
//
// The Like is stored once per peer and id, its logical root, and
// associated with the received post of each exact grant it is applied
// under (conversation_association.go): the same logical Like (its digest,
// which leaves out aa:audience, equal to the root's) applied under a
// further admissible grant adds that grant's association once, undone only
// by that grant's own early Undo, and never touches another association. A
// repeated delivery under a grant already associated changes nothing (an
// Undo stays); another activity under the id, or an association with this
// received post under another grant, is refused (conversation_invalid).
func (s Service) ApplyLike(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	var dec inbox.ConversationDecision
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		dec, err = s.applyLike(ctx, tx, peerID, env)
		return err
	})
	return dec, err
}

func (s Service) applyLike(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	// 1. The peer: enabled and connected, with both profiles.
	if dec, err := lockPeerLive(ctx, tx, peerID); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		return *dec, nil
	}
	// 2. The exact grant aa:audience names; when it is not applied, read
	// again with its aa:Share under the per-peer lock.
	audience := federation.ConversationAudience(env)
	g, ok, st, err := lockAudienceGrant(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if !ok {
		if st == "pending" {
			return waiting("awaiting_grant", audience), nil
		}
		return refused(federation.InboxStatusAudienceRefused, "aa:audience names no grant of this peer"), nil
	}
	if !g.live {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not live"), nil
	}
	if !g.scope.Covers(federation.ShareScopeComment) {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not at comment scope"), nil
	}
	// 3. The post is the grant's post, and this delivery is bound to that
	// grant by its own receipt (#1608, 00131): under a grant bound to one
	// user only a Like sealed to that user, under a peer-wide grant only
	// one in clear (deliveryBinding).
	if g.kind != string(federation.ShareObjectKindPost) || g.objectURI != env.Object {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is for another object"), nil
	}
	if dec, err := deliveryBinding(ctx, tx, peerID, env.ID, audience, g); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		return *dec, nil
	}
	// 4. The grant's own snapshot of this post: public, not retracted.
	var postID uuid.UUID
	var sensitivity string
	var retracted bool
	err = tx.QueryRow(ctx, `SELECT id, sensitivity, retracted_at IS NOT NULL FROM federation_received_posts
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3 FOR SHARE`,
		peerID, audience, env.Object).Scan(&postID, &sensitivity, &retracted)
	if errors.Is(err, pgx.ErrNoRows) {
		return waiting("awaiting_post", audience), nil
	}
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if retracted {
		return refused(federation.InboxStatusConversationInvalid, "the received post was retracted by its author"), nil
	}
	if sensitivity != "public" {
		return refused(federation.InboxStatusAudienceRefused, "the grant's received post is not public; this receiver applies no Like to it"), nil
	}
	digest, err := federation.ConversationLogicalDigest(env)
	if err != nil {
		return refused(federation.InboxStatusConversationInvalid, err.Error()), nil
	}
	// 5. An Undo that arrived first, from this peer and actor, for this
	// id, under this grant: the Like is stored already undone. The
	// identity lock makes that Undo either committed before this read or
	// waiting for this transaction.
	if err := lockActivityIdentity(ctx, tx, peerID, env.ID); err != nil {
		return inbox.ConversationDecision{}, err
	}
	var undoneBy *string
	if err := tx.QueryRow(ctx, `SELECT undo_activity_uri FROM federation_received_conversation_like_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4`,
		peerID, env.ID, env.Actor, audience).Scan(&undoneBy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return inbox.ConversationDecision{}, err
	}
	// 6. The logical Like, under the identity lock: stored once; applied
	// under a further grant only as the same logical activity.
	l, found, err := lockReceivedLike(ctx, tx, peerID, env.ID)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if found {
		if l.digest != digest {
			return refused(federation.InboxStatusConversationInvalid, "another activity was applied under this Like's id"), nil
		}
		state, err := lockLikeAssociation(ctx, tx, &l, postID, audience)
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		switch state {
		case associationExact:
			// Applied under this grant already: a repeated delivery never
			// changes that association, nor resets its Undo.
			return inbox.ConversationDecision{Applied: true}, nil
		case associationMismatch:
			return refused(federation.InboxStatusConversationInvalid, "the Like is associated with this received post under another grant"), nil
		}
		if err := insertLikeAssociation(ctx, tx, l.id, postID, audience, undoneBy); err != nil {
			return inbox.ConversationDecision{}, fmt.Errorf("associate received conversation like: %w", err)
		}
		return inbox.ConversationDecision{Applied: true}, nil
	}
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO federation_received_conversation_likes
		 (received_post_id, peer_id, activity_uri, grant_activity_uri, actor_uri, logical_digest, undone_at, undo_activity_uri)
		 VALUES ($1, $2, $3, $4, $5, $6, CASE WHEN $7::text IS NULL THEN NULL ELSE now() END, $7)
		 RETURNING id`,
		postID, peerID, env.ID, audience, env.Actor, digest, undoneBy).Scan(&id); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("store received conversation like: %w", err)
	}
	if err := insertLikeAssociation(ctx, tx, id, postID, audience, undoneBy); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("associate received conversation like: %w", err)
	}
	return inbox.ConversationDecision{Applied: true}, nil
}

// ApplyLikeUndo decides and applies an Undo of a conversation Like (an
// Undo with object_type "Like" carrying aa:audience, §16.8) in one
// transaction, against that Like's exact association only. It never waits.
//
// It takes the locks in the order every writer of a Like takes them: the
// peer (enabled, connected, both profiles), the exact grant aa:audience
// names (lockAudienceGrant), that applied grant's received post FOR SHARE
// (when it has one), the Like's identity, the Like row, then the Like's
// association with that received post.
//
//   - The grant must be a grant of a post, applied, with this Undo bound
//     to it by its own receipt (in clear under a peer-wide grant, sealed to
//     the grant's user under a grant bound to one user: #1608, 00131,
//     deliveryBinding), or the exact admitted aa:Share still pending as a
//     peer-wide share of a post at comment scope or above (the only
//     pending share a Like can later be accepted under, and only in clear);
//     anything else is refused with audience_refused.
//   - With the Like received, the Undo must be signed by that Like's actor
//     and name an applied grant whose received post the Like is associated
//     with (conversation_invalid otherwise, and the Like is untouched). It
//     then marks that association undone, finally, also under a grant that
//     has since been downgraded or ended (§16.8 Retraction: the Like this
//     receiver accepted from that actor under that grant); no other
//     association changes. A repeated Undo changes nothing.
//   - With the Like received but not under this applied grant yet, an Undo
//     from the Like's actor under a live grant of the same post at comment
//     scope or above (proven as for a comment: provenOfObject)
//     is that grant's early Undo, the tombstone below, for that grant only.
//     Under a pending aa:Share, or for another actor or object, it is
//     refused (conversation_invalid).
//   - With the Like not received yet, it is recorded as a tombstone for
//     this peer, Like id, actor and grant, only while that grant is still
//     pending (peer-wide) or applied, live and at comment scope or above (the
//     only grants a Like can still be accepted under), so the Like, if it
//     arrives later from that actor under that grant, is stored undone. It
//     never suppresses another actor's Like or a Like under another grant.
//     Under a grant that is no longer live there is nothing this receiver
//     accepted to undo: refused with audience_refused.
//
// It never touches the local users' Likes or a Like of a local object.
func (s Service) ApplyLikeUndo(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	var dec inbox.ConversationDecision
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		dec, err = s.applyLikeUndo(ctx, tx, peerID, env)
		return err
	})
	return dec, err
}

func (s Service) applyLikeUndo(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	// 1. The peer: enabled and connected, with both profiles.
	if dec, err := lockPeerLive(ctx, tx, peerID); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		return *dec, nil
	}
	// 2. The exact grant aa:audience names, peer-wide, of a post; its
	// absence and the pending aa:Share are decided together under the
	// per-peer lock.
	audience := federation.ConversationAudience(env)
	g, applied, _, err := lockAudienceGrant(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if applied {
		if g.kind != string(federation.ShareObjectKindPost) {
			return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not a grant of a post"), nil
		}
		// #1608 (00131): this Undo is bound to that grant by its own
		// receipt: under a grant bound to one user only an Undo sealed to
		// that user, under a peer-wide grant only one in clear.
		if dec, err := deliveryBinding(ctx, tx, peerID, env.ID, audience, g); dec != nil || err != nil {
			if err != nil {
				return inbox.ConversationDecision{}, err
			}
			return *dec, nil
		}
	} else {
		_, scope, peerWidePost, pending, err := pendingShareObject(ctx, tx, peerID, audience)
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		if !pending {
			return refused(federation.InboxStatusAudienceRefused, "aa:audience names no applied grant and no pending aa:Share of this peer"), nil
		}
		if !peerWidePost || !scope.Covers(federation.ShareScopeComment) {
			return refused(federation.InboxStatusAudienceRefused, "the pending aa:Share aa:audience names is not a peer-wide share of a post at comment scope"), nil
		}
	}
	// 3. That applied grant's received post, the only post its Likes are
	// associated with, before the Like's identity.
	var postID uuid.UUID
	hasPost := false
	if applied {
		err := tx.QueryRow(ctx, `SELECT id FROM federation_received_posts
			 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3 FOR SHARE`,
			peerID, audience, g.objectURI).Scan(&postID)
		hasPost = err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return inbox.ConversationDecision{}, err
		}
	}
	// 4. The Like's identity, the logical Like, then its association.
	if err := lockActivityIdentity(ctx, tx, peerID, env.Object); err != nil {
		return inbox.ConversationDecision{}, err
	}
	l, found, err := lockReceivedLike(ctx, tx, peerID, env.Object)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if found {
		state := associationNone
		if l.actor == env.Actor && hasPost {
			if state, err = lockLikeAssociation(ctx, tx, &l, postID, audience); err != nil {
				return inbox.ConversationDecision{}, err
			}
		}
		if l.actor != env.Actor || state == associationMismatch || !applied {
			return refused(federation.InboxStatusConversationInvalid, "the Undo names a Like of another actor or grant"), nil
		}
		if state == associationExact {
			if l.undone {
				return inbox.ConversationDecision{Applied: true}, nil // final already for this association
			}
			if _, err := tx.Exec(ctx, `UPDATE federation_received_conversation_like_associations
				 SET undone_at = now(), undo_activity_uri = $4
				 WHERE like_id = $1 AND received_post_id = $2 AND grant_activity_uri = $3 AND undone_at IS NULL`,
				l.id, postID, audience, env.ID); err != nil {
				return inbox.ConversationDecision{}, fmt.Errorf("apply received conversation like undo: %w", err)
			}
			if err := mirrorFirstLikeAssociation(ctx, tx, l, postID, audience); err != nil {
				return inbox.ConversationDecision{}, fmt.Errorf("mirror received conversation like undo: %w", err)
			}
			return inbox.ConversationDecision{Applied: true}, nil
		}
		// Not applied under this grant (yet): this actor's early Undo for
		// this grant only, of a Like proven to be of this grant's post.
		same, err := provenOfObject(ctx, tx, peerID, l.id, l.firstGrant, g.objectURI, likeAssociationOfObject)
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		if !same {
			return refused(federation.InboxStatusConversationInvalid, "the Undo names a Like of another actor or grant"), nil
		}
	}
	// Not arrived yet, or not applied under this grant yet (§16.8: an Undo
	// waits for nothing): a tombstone for this grant only, only where that
	// Like can still be accepted.
	if applied && (!g.live || !g.scope.Covers(federation.ShareScopeComment)) {
		return refused(federation.InboxStatusAudienceRefused,
			"an Undo of a Like not received is recorded only under a pending peer-wide aa:Share or a live grant of a post at comment scope"), nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_received_conversation_like_tombstones
		 (peer_id, original_activity_uri, actor_uri, grant_activity_uri, undo_activity_uri)
		 VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
		peerID, env.Object, env.Actor, audience, env.ID); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("record received conversation like tombstone: %w", err)
	}
	return inbox.ConversationDecision{Applied: true}, nil
}
