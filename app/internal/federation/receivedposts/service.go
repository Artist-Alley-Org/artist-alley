// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package receivedposts is the receiver of the proposed profile
// conversation-1, first slice (#1608, spec v1 §16.8, ADR 0108; the profile
// is advertised by this private review candidate only, and not frozen).
//
// It stores what a paired peer sends under conversation-1, each
// bound to the exact grant it arrived under, never to the peer or the
// post alone, and never into the local posts or comments tables:
//
//   - the aa:post snapshot of a bootstrap aa:Share, bound to the grant that
//     aa:Share established, or carried by an Update of the post (a
//     revision) under the grant its aa:audience named, the latest in the
//     signed (published, id) order shown (federation_received_posts);
//   - a comment or reply the peer sent under the grant its aa:audience
//     named (federation_received_post_comments), with the latest edit
//     the peer sent for it and its final deletion, applied to that grant
//     association only, and a deletion that arrived before its comment
//     (federation_received_post_comment_tombstones);
//   - a Like the peer sent of the post it shared, under the grant its
//     aa:audience named (federation_received_conversation_likes), and its
//     final Undo by the same actor under the same grant, or an Undo that
//     arrived before its Like (federation_received_conversation_like_tombstones),
//     kept apart from the local users' own Likes of a received post;
//   - the author's retraction of the post (a Delete carrying aa:audience),
//     final for the received post of exactly that grant: the record is
//     kept, retracted, with no title or description, and neither it nor
//     its conversation is read again; one that arrived before that
//     grant's snapshot is a tombstone for that peer, grant, post and actor
//     (federation_received_post_retractions), and a snapshot that arrives
//     later from that author is stored already retracted.
//
// Both are written in one transaction that holds the peer, the exact
// grant and the received post FOR SHARE, so a revoke or a downgrade (each
// takes the grant row's lock) is either before the write, which then
// refuses, or after it; expiry is judged by the database clock read after
// that lock is held. A grant not applied yet is read again, with its
// aa:Share, under the per-peer lock every grant apply holds
// (lockAudienceGrant), so a grant applied concurrently is never taken for
// missing.
//
// Reading ([Service.Authorized]) is one statement per request, inside the
// caller's read-only transaction: the caller signed in, the peer enabled
// and connected, and the exact grant, or a successor that names it through
// aa:supersedes in exactly the same tuple (peer, object kind, object,
// grantor and recipient), live and unexpired now. The original grant and
// the current one must both cover the scope a read needs: view for the
// snapshot, comment for the conversation. A successor never adds anything
// the original did not have.
package receivedposts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// Service stores and reads received posts and their conversation.
type Service struct {
	Pool *pgxpool.Pool
	// Notifier writes the in-app notice of a received conversation comment
	// to the user of the grant it was applied under (notification.go);
	// nil writes none and records no marker.
	Notifier ConversationNotifier
}

// grantRow is one inbound grant as the rules read it.
type grantRow struct {
	// live: state live and unexpired by this database's clock read after
	// the row was locked (lockGrant).
	live            bool
	kind, objectURI string
	scope           federation.ShareScope
	target          *string
	// recipient: the local account a grant bound to one user is bound to.
	recipient *int64
}

// lockGrant reads the exact grant FOR SHARE inside tx. A revoke, a
// supersede or a downgrade updates that row, so it waits for tx or tx
// sees its result.
//
// Expiry is judged as inboundgrants.Store.AllowsTx judges it (#1571
// review): by clock_timestamp(), read in its own statement once the
// locking statement has returned. now() is the transaction's start time,
// and clock_timestamp() inside the locking statement can be evaluated
// before the wait for the row, so either would accept a grant that
// expired while this transaction waited for it.
func lockGrant(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, activityURI string) (grantRow, bool, error) {
	var g grantRow
	var state, scope string
	var expires pgtype.Timestamptz
	err := tx.QueryRow(ctx, `SELECT state, expires_at, object_kind, object_uri, scope, target_user_uri, recipient_user_ref
		 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 FOR SHARE`,
		peerID, activityURI).Scan(&state, &expires, &g.kind, &g.objectURI, &scope, &g.target, &g.recipient)
	if errors.Is(err, pgx.ErrNoRows) {
		return grantRow{}, false, nil
	}
	if err != nil {
		return grantRow{}, false, err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return grantRow{}, false, fmt.Errorf("receivedposts: grant clock: %w", err)
	}
	g.live = state == "live" && (!expires.Valid || expires.Time.After(now))
	g.scope = federation.ShareScope(scope)
	return g, true, nil
}

// inboxState is the status of this peer's stored activity, "" when the
// receiver never stored it.
func inboxState(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, activityURI, activityType string) (string, error) {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM federation_inbox
		 WHERE peer_id = $1 AND activity_uri = $2 AND activity_type = $3`, peerID, activityURI, activityType).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return status, err
}

// StoreSnapshot binds a bootstrap aa:Share's aa:post to the grant that
// aa:Share established, when that grant is applied, live, of a post and
// for exactly this post, and peer-wide or, for a grant bound to one user
// (#1608 named view), sealed to that very user (namedBound: the receipt
// evidence of this aa:Share names the grant's recipient). Anything else
// stores nothing. Repeating it changes nothing.
//
// The bootstrap is the first version of its grant's snapshot, at its own
// signed (published, id). When a revision under that grant was applied
// first, the bootstrap replaces it only when it comes after that revision
// in that order and names the same author; a newer revision is never
// overwritten. A retraction is final: a record its author retracted is
// never replaced, and a bootstrap whose author's retraction of this post
// under this grant arrived first (a tombstone) is stored already
// retracted.
func (s Service) StoreSnapshot(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) error {
	origin := federation.OriginOf(env.Actor)
	snap, err := federation.ParsePostSnapshot(env.Extra[federation.MemberPost], env.Object, origin)
	if err != nil {
		return nil // validated at receipt; a snapshot that fails now is not stored
	}
	digest, err := federation.ConversationLogicalDigest(env)
	if err != nil {
		return nil
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		g, ok, err := lockGrant(ctx, tx, peerID, env.ID)
		if err != nil {
			return err
		}
		if !ok || !g.live || g.kind != string(federation.ShareObjectKindPost) ||
			g.objectURI != env.Object || !g.scope.Covers(federation.ShareScopeView) {
			return nil
		}
		if bound, err := namedBound(ctx, tx, peerID, env.ID, evidenceKindShare, g); err != nil || !bound {
			return err
		}
		if err := lockSnapshotIdentity(ctx, tx, peerID, env.ID); err != nil {
			return err
		}
		cur, found, err := lockStoredSnapshot(ctx, tx, peerID, env.ID)
		if err != nil {
			return err
		}
		v := versionOf(env)
		if !found {
			gone, err := postTombstone(ctx, tx, peerID, env.ID, env.Object, snap.AttributedTo)
			if err != nil {
				return err
			}
			return writeSnapshot(ctx, tx, peerID, env.ID, nil, snap, digest, v, gone)
		}
		if cur.retracted || cur.objectURI != env.Object || cur.author != snap.AttributedTo || !v.after(cur.version) {
			return nil
		}
		return writeSnapshot(ctx, tx, peerID, env.ID, &cur, snap, digest, v, nil)
	})
}

func refused(status federation.InboxStatus, msg string) inbox.ConversationDecision {
	return inbox.ConversationDecision{Refused: status, Message: msg}
}

func waiting(reason, on string) inbox.ConversationDecision {
	return inbox.ConversationDecision{Wait: reason, WaitingFor: on}
}

// ApplyComment decides a conversation Create in the §16.8 order (peer,
// grant, post, snapshot, parent) and stores it, in one transaction that
// holds the peer, the grant and the received post. It waits only for an
// exact in-profile dependency of the same peer: the named grant while its
// admitted aa:Share is not applied, that grant's snapshot while the
// aa:Share is still pending, or a reply's parent. Anything that names a
// wrong peer, post or grant, or that the current grant does not
// authorise, is refused, and nothing is ever bound to another grant.
//
// The comment is one logical root per peer and Create id, associated with
// each exact grant it is applied under (conversation_association.go). A
// Create for a root already stored is applied under this grant only when
// its logical digest equals the root's: it adds this grant's association
// once, from this Create and this grant's own early retraction, and a
// repeated delivery under a grant already associated changes nothing. A
// reply's parent is resolved only through the parent's association with
// this grant's received post.
func (s Service) ApplyComment(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	var dec inbox.ConversationDecision
	var notified int64 // the user whose notice the committed apply wrote, if any
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		dec, notified, err = s.applyComment(ctx, tx, peerID, env)
		return err
	})
	if err == nil && notified > 0 {
		s.Notifier.InvalidateUnread(ctx, notified)
	}
	return dec, err
}

// deliveryBinding decides, inside the apply transaction and after grant g
// (aa:audience) is locked, whether this peer's stored delivery of
// activityURI under exactly that grant may apply to it, from that
// delivery's own receipt (00125, 00129): under a grant bound to one user,
// only a receipt that names exactly that user (a comment, a comment's edit
// or retraction, a Like or an Undo sealed to that account, opened for it at
// receipt and again at dispatch; 00129 to 00131); under a peer-wide grant,
// only a delivery in clear (a receipt naming no account, or a plaintext
// delivery stored before 00125 with no receipt). No other grant's receipt
// and no other activity is read. nil admits it.
func deliveryBinding(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, activityURI, grant string, g grantRow) (*inbox.ConversationDecision, error) {
	var recipient *int64
	err := tx.QueryRow(ctx, `SELECT r.recipient_user_ref
		 FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id
		 WHERE i.peer_id = $1 AND i.activity_uri = $2 AND r.grant_activity_uri = $3`, peerID, activityURI, grant).Scan(&recipient)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("receivedposts: delivery receipt: %w", err)
	}
	if receiptBinds(g, found, recipient) {
		return nil, nil
	}
	if g.target != nil {
		d := refused(federation.InboxStatusAudienceRefused, "a grant bound to one user takes only deliveries sealed to that user")
		return &d, nil
	}
	d := refused(federation.InboxStatusAudienceRefused, "a peer-wide grant takes only deliveries in clear")
	return &d, nil
}

// receiptBinds is whether a delivery's receipt under grant g (found, naming
// the account recipient, nil for none) may stand for g: under a grant bound
// to one user only a receipt that names exactly that user, under a
// peer-wide grant only a delivery in clear (a receipt naming no account, or
// none for a plaintext row stored before 00125). deliveryBinding applies it
// to the delivery being applied, parentUnder to a sealed reply's parent.
func receiptBinds(g grantRow, found bool, recipient *int64) bool {
	if g.target != nil {
		return found && recipient != nil && g.recipient != nil && *recipient == *g.recipient
	}
	return !found || recipient == nil
}

// lockPeerLive reads the peer FOR SHARE inside tx and returns a refusal
// unless it is enabled and connected with both profiles in its stored
// intersection. This, not the dispatcher's earlier snapshot, decides the
// write: a peer paused or renegotiated meanwhile is refused here.
func lockPeerLive(ctx context.Context, tx pgx.Tx, peerID uuid.UUID) (*inbox.ConversationDecision, error) {
	var enabled bool
	var status string
	var caps []string
	err := tx.QueryRow(ctx, `SELECT enabled, status, ARRAY(SELECT jsonb_array_elements_text(capabilities))
		 FROM federation_peers WHERE id = $1 FOR SHARE`, peerID).Scan(&enabled, &status, &caps)
	if errors.Is(err, pgx.ErrNoRows) {
		d := refused(federation.InboxStatusUnknownPeer, "the peer is gone")
		return &d, nil
	}
	if err != nil {
		return nil, err
	}
	if !enabled || status != "connected" {
		d := refused(federation.InboxStatusPeerDisabled, "the peer is not enabled and connected")
		return &d, nil
	}
	if !federation.ConversationInEffect(func(t string) bool { return slices.Contains(caps, t) }) {
		d := refused(federation.InboxStatusProfileNotNegotiated, "conversation-1 is not negotiated")
		return &d, nil
	}
	return nil, nil
}

// lockActivityIdentity serializes, inside tx, everything that decides one
// original activity of one peer and what retracts it: a comment's Create,
// its edits and its retraction, or a conversation Like and its Undo (a
// transaction-scoped advisory lock on the peer and the original's id).
// Every writer takes the locks in one order: peer, grant, received post,
// this identity, then the comment or Like row, so an original and an
// early retraction can never both miss each other.
func lockActivityIdentity(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, originalURI string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text || ' ' || $2, 0))`, peerID, originalURI)
	return err
}

// applyComment also answers the user whose in-app notice it wrote in tx
// (notifyNamedComment), 0 for none, for the unread count after the commit.
func (s Service) applyComment(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, int64, error) {
	// 1. The peer: enabled and connected, with both profiles.
	if dec, err := lockPeerLive(ctx, tx, peerID); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, 0, err
		}
		return *dec, 0, nil
	}
	// 2. The exact grant aa:audience names; when it is not applied, read
	// again with its aa:Share under the per-peer lock (lockAudienceGrant).
	audience := federation.ConversationAudience(env)
	g, ok, st, err := lockAudienceGrant(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, 0, err
	}
	if !ok {
		if st == "pending" {
			return waiting("awaiting_grant", audience), 0, nil
		}
		return refused(federation.InboxStatusAudienceRefused, "aa:audience names no grant of this peer"), 0, nil
	}
	if !g.live {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not live"), 0, nil
	}
	if !g.scope.Covers(federation.ShareScopeComment) {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not at comment scope"), 0, nil
	}
	// The delivery's own receipt under exactly this grant, read under the
	// grant's lock: a grant bound to one user takes only a comment sealed to
	// that user, a peer-wide grant only one in clear (#1608, 00129).
	if dec, err := deliveryBinding(ctx, tx, peerID, env.ID, audience, g); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, 0, err
		}
		return *dec, 0, nil
	}
	// 3. The post is the grant's post.
	if g.kind != string(federation.ShareObjectKindPost) || g.objectURI != env.Object {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is for another object"), 0, nil
	}
	// 4. The grant's own snapshot of this post, and its commentsEnabled.
	// The grant passed 2 and 3 under its lock: applied, live, peer-wide,
	// at comment scope, of this very post. With no snapshot yet (its
	// bootstrap is not applied, or the grant predates the profile and
	// waits for its first revision, §16.8 Compatibility) the comment waits
	// for that grant's snapshot (awaiting_post), bounded like every wait;
	// the revision that stores it, the grant's end and the bound wake it.
	var postID uuid.UUID
	var commentsEnabled, retracted bool
	err = tx.QueryRow(ctx, `SELECT id, comments_enabled, retracted_at IS NOT NULL FROM federation_received_posts
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3 FOR SHARE`,
		peerID, audience, env.Object).Scan(&postID, &commentsEnabled, &retracted)
	if errors.Is(err, pgx.ErrNoRows) {
		return waiting("awaiting_post", audience), 0, nil
	}
	if err != nil {
		return inbox.ConversationDecision{}, 0, err
	}
	// Its author retracted the post under this grant: final, so a comment
	// waiting for it, or arriving after it, is refused, never kept waiting.
	if retracted {
		return refused(federation.InboxStatusConversationInvalid, "the received post was retracted by its author"), 0, nil
	}
	if !commentsEnabled {
		return refused(federation.InboxStatusConversationInvalid, "the received post does not take comments"), 0, nil
	}
	// 5. A reply's parent: applied under this very grant on this very post,
	// read through its association with this grant's received post only, so
	// a parent applied under another grant, or whose association went with
	// its post, is under no post this reply can name, unless the parent's
	// own delivery under this very grant is still pending: then the reply
	// waits for it (conversation_dependencies.go).
	var parent *string
	if raw, ok := env.Extra[federation.MemberInReplyTo]; ok {
		var p string
		if err := jsonString(raw, &p); err != nil {
			return refused(federation.InboxStatusConversationInvalid, "inReplyTo is not a string"), 0, nil
		}
		// Its existence, its exact association and its delivery under this
		// grant, in one statement (one snapshot): a parent applied
		// concurrently is read associated or still pending, never as
		// processed without its association (conversation_dependencies.go).
		pr, err := parentUnder(ctx, tx, peerID, p, audience, g, postID)
		if err != nil {
			return inbox.ConversationDecision{}, 0, err
		}
		if !pr.associated {
			// Not received yet, received and not yet applied, or applied
			// under another grant only: decided by its delivery under this
			// very grant.
			return dependencyDecision(pr.create, p, audience, env.Object, "awaiting_parent", nil, pr.rooted), 0, nil
		}
		parent = &p
	}
	var content string
	if err := jsonString(env.Extra[federation.MemberContent], &content); err != nil {
		return refused(federation.InboxStatusConversationInvalid, "content is not a string"), 0, nil
	}
	digest, err := federation.ConversationLogicalDigest(env)
	if err != nil {
		return refused(federation.InboxStatusConversationInvalid, err.Error()), 0, nil
	}
	// A Delete that arrived first, from this peer and actor, for this id,
	// under this grant: the comment is stored already deleted (§16.8), so
	// it is never read and no edit applies to it. The identity lock makes
	// that Delete either committed before this read or waiting for this
	// transaction.
	if err := lockActivityIdentity(ctx, tx, peerID, env.ID); err != nil {
		return inbox.ConversationDecision{}, 0, err
	}
	var deletedBy *string
	if err := tx.QueryRow(ctx, `SELECT delete_activity_uri FROM federation_received_post_comment_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4`,
		peerID, env.ID, env.Actor, audience).Scan(&deletedBy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return inbox.ConversationDecision{}, 0, err
	}
	// The logical comment, under the identity lock: stored once; applied
	// under a further grant only as the same logical activity.
	c, found, err := lockReceivedComment(ctx, tx, peerID, env.ID)
	if err != nil {
		return inbox.ConversationDecision{}, 0, err
	}
	if found {
		if c.digest != digest {
			return refused(federation.InboxStatusConversationInvalid, "another activity was applied under this comment's id"), 0, nil
		}
		state, err := lockCommentAssociation(ctx, tx, &c, postID, audience)
		if err != nil {
			return inbox.ConversationDecision{}, 0, err
		}
		switch state {
		case associationExact:
			// Applied under this grant already: a repeated delivery never
			// changes what that association shows.
			return inbox.ConversationDecision{Applied: true}, 0, nil
		case associationMismatch:
			return refused(federation.InboxStatusConversationInvalid, "the comment is associated with this received post under another grant"), 0, nil
		}
		if err := insertCommentAssociation(ctx, tx, c.id, postID, audience, content, deletedBy); err != nil {
			return inbox.ConversationDecision{}, 0, fmt.Errorf("associate received comment: %w", err)
		}
		notified, err := s.notifyNamedComment(ctx, tx, peerID, audience, g, c.id, postID, deletedBy)
		if err != nil {
			return inbox.ConversationDecision{}, 0, err
		}
		return inbox.ConversationDecision{Applied: true}, notified, nil
	}
	stored := content
	if deletedBy != nil {
		stored = ""
	}
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO federation_received_post_comments
		 (received_post_id, peer_id, activity_uri, grant_activity_uri, actor_uri, content, parent_activity_uri,
		  published_at, published_seconds, published_nanos, logical_digest, deleted_at, deleted_activity_uri)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, CASE WHEN $12::text IS NULL THEN NULL ELSE now() END, $12)
		 RETURNING id`,
		postID, peerID, env.ID, audience, env.Actor, stored, parent, env.Published,
		env.Published.Unix(), int32(env.Published.Nanosecond()), digest, deletedBy).Scan(&id); err != nil {
		return inbox.ConversationDecision{}, 0, fmt.Errorf("store received comment: %w", err)
	}
	if err := insertCommentAssociation(ctx, tx, id, postID, audience, content, deletedBy); err != nil {
		return inbox.ConversationDecision{}, 0, fmt.Errorf("associate received comment: %w", err)
	}
	notified, err := s.notifyNamedComment(ctx, tx, peerID, audience, g, id, postID, deletedBy)
	if err != nil {
		return inbox.ConversationDecision{}, 0, err
	}
	return inbox.ConversationDecision{Applied: true}, notified, nil
}

// ApplyCommentFollowUp decides and applies an edit (Update) or a
// retraction (Delete) of a conversation comment (§16.8, §7.5.5) in one
// transaction, against that comment's exact grant association only.
//
// Every decision is made here, under the transaction's locks, in the one
// order every writer of a comment uses: the peer (enabled, connected, both
// profiles), the exact grant aa:audience names, that grant's received
// post, the comment identity (peer and Create id), then the comment row.
// The comment must be this peer's and this actor's, and applied under this
// very grant on this very post: the follow-up applies to that exact
// association (conversation_association.go) and to no other, compared with
// the comment's shared Create time and that association's own latest edit.
// A comment with no association for this grant and post (never applied
// under it, or its post gone, 00127) is refused, and nothing is ever bound
// to another grant, except that an edit waits (awaiting_original) while
// the comment's own delivery under this very grant and post is pending
// (conversation_dependencies.go), and one more exception: a retraction from the comment's own
// actor under a further grant it was not applied under yet is that grant's
// early retraction (the tombstone below), when the comment is proven to be
// on that grant's very post (ofObject); its other associations are never
// touched.
//
//   - An edit adds content: it needs the grant applied, live (by the
//     database clock after its lock), peer-wide and at comment scope on a
//     post, as for a Create. It applies only when its signed published
//     time, to the nanosecond, then its id byte by byte, is greater than
//     that of the version the comment shows: its last edit, or its
//     Create; an older or equal one changes nothing. A deleted comment refuses every further edit. An edit whose
//     comment has not arrived waits for it (awaiting_original), and is
//     refused once a retraction of that comment was recorded.
//   - A retraction removes the comment for that association, finally: its
//     text is cleared and it is marked deleted, also under a grant that has
//     since ended. One whose comment has not arrived is recorded as a
//     tombstone only under an applied, live, peer-wide comment grant of a
//     post, also before that grant's snapshot is stored, so the comment,
//     if it arrives later under that grant, is stored deleted. With no
//     applied grant and no accepted comment it is refused.
func (s Service) ApplyCommentFollowUp(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	var dec inbox.ConversationDecision
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		dec, err = s.applyCommentFollowUp(ctx, tx, peerID, env)
		return err
	})
	return dec, err
}

// tombstoned reports whether a retraction of createURI was recorded for
// this peer, actor and grant before the comment arrived.
func tombstoned(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, createURI, actor, grant string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_post_comment_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4)`,
		peerID, createURI, actor, grant).Scan(&ok)
	return ok, err
}

// editAfter reports whether an edit published at (seconds, nanos) with id
// comes after the version a comment shows (ADR 0108 Lifecycle: newer by
// signed published, then by activity id byte by byte). The version shown
// is the last applied edit, or, before any edit, the comment's Create
// itself: a first edit that sorts before its Create changes nothing. The
// Create's time is compared to the nanosecond when it was stored so; a
// row stored before that compares at the microsecond its published_at
// keeps, the edit's time truncated to match.
func editAfter(c receivedComment, seconds int64, nanos int32, id string) bool {
	var cur signedVersion
	switch {
	case c.revSeconds != nil && c.revNanos != nil && c.revActivity != nil:
		cur = signedVersion{seconds: *c.revSeconds, nanos: *c.revNanos, id: *c.revActivity}
	case c.pubSeconds != nil && c.pubNanos != nil:
		cur = signedVersion{seconds: *c.pubSeconds, nanos: *c.pubNanos, id: c.createID}
	default:
		pub := c.publishedAt.UTC()
		cur = signedVersion{seconds: pub.Unix(), nanos: int32(pub.Nanosecond()), id: c.createID}
		nanos -= nanos % 1000
	}
	return signedVersion{seconds: seconds, nanos: nanos, id: id}.after(cur)
}

func (s Service) applyCommentFollowUp(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	retraction := env.Type == federation.ActivityDelete
	// The peer, current and authoritative for this write.
	if dec, err := lockPeerLive(ctx, tx, peerID); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		return *dec, nil
	}
	// The exact grant aa:audience names; when it is not applied, read
	// again with its aa:Share under the per-peer lock (lockAudienceGrant).
	audience := federation.ConversationAudience(env)
	g, applied, st, err := lockAudienceGrant(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if !applied && !retraction && st == "pending" {
		return waiting("awaiting_grant", audience), nil
	}
	if !applied {
		return refused(federation.InboxStatusAudienceRefused, "aa:audience names no applied grant of this peer"), nil
	}
	if g.kind != string(federation.ShareObjectKindPost) {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not a grant of a post"), nil
	}
	// The delivery's own receipt under exactly this grant, read under the
	// grant's lock (#1608, 00130): a grant bound to one user takes an edit or
	// a retraction only sealed to that user (its receipt names exactly that
	// account, also after the grant ended), a peer-wide grant only one in
	// clear. Another grant's or another account's receipt never stands in.
	if dec, err := deliveryBinding(ctx, tx, peerID, env.ID, audience, g); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		return *dec, nil
	}
	peerWideComment := g.target == nil && g.scope.Covers(federation.ShareScopeComment)
	// namedComment: a grant bound to one user at comment scope (00130), the
	// named counterpart of peerWideComment.
	namedComment := g.target != nil && g.scope.Covers(federation.ShareScopeComment)
	if !retraction {
		if !g.live {
			return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not live"), nil
		}
		if !peerWideComment && !namedComment {
			return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not peer-wide at comment scope"), nil
		}
	}
	// That grant's received post, the only post its comments are on.
	var postID uuid.UUID
	var postRetracted bool
	err = tx.QueryRow(ctx, `SELECT id, retracted_at IS NOT NULL FROM federation_received_posts
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3 FOR SHARE`,
		peerID, audience, g.objectURI).Scan(&postID, &postRetracted)
	hasPost := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return inbox.ConversationDecision{}, err
	}
	// An edit adds content to a conversation whose post its author
	// retracted under this grant: refused (final), never kept waiting. A
	// retraction of a comment still removes it.
	if !retraction && postRetracted {
		return refused(federation.InboxStatusConversationInvalid, "the received post was retracted by its author"), nil
	}
	// The comment identity, then the comment.
	if err := lockActivityIdentity(ctx, tx, peerID, env.Object); err != nil {
		return inbox.ConversationDecision{}, err
	}
	c, found, err := lockReceivedComment(ctx, tx, peerID, env.Object)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if found {
		state := associationNone
		if c.actor == env.Actor && hasPost {
			if state, err = lockCommentAssociation(ctx, tx, &c, postID, audience); err != nil {
				return inbox.ConversationDecision{}, err
			}
		}
		if c.actor != env.Actor || state == associationMismatch {
			return refused(federation.InboxStatusConversationInvalid, "the follow-up names a comment of another actor, grant or post"), nil
		}
		if state == associationNone {
			// Not applied under this grant (yet): only this actor's
			// retraction, of a comment proven to be on this grant's very
			// post, is taken, as this grant's early retraction.
			same := false
			if retraction {
				if same, err = ofObject(ctx, tx, peerID, c, g.objectURI); err != nil {
					return inbox.ConversationDecision{}, err
				}
			}
			if !same {
				if !retraction {
					// An edit of a comment applied under another grant only:
					// waited for only while the comment's own delivery under
					// this very grant is pending (conversation_dependencies.go).
					sc, err := createUnderGrant(ctx, tx, peerID, env.Object, audience, g)
					if err != nil {
						return inbox.ConversationDecision{}, err
					}
					return dependencyDecision(sc, env.Object, audience, g.objectURI, "awaiting_original", &env.Actor, true), nil
				}
				return refused(federation.InboxStatusConversationInvalid, "the follow-up names a comment of another actor, grant or post"), nil
			}
			found = false
		}
	}
	if retraction {
		return applyRetraction(ctx, tx, peerID, env, audience, postID, g, peerWideComment || namedComment, c, found)
	}
	return applyEdit(ctx, tx, peerID, env, audience, g, postID, c, found)
}

func applyEdit(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope, audience string, g grantRow, postID uuid.UUID, c receivedComment, found bool) (inbox.ConversationDecision, error) {
	objectURI := g.objectURI
	var content string
	if err := jsonString(env.Extra[federation.MemberContent], &content); err != nil {
		return refused(federation.InboxStatusConversationInvalid, "content is not a string"), nil
	}
	if !found {
		gone, err := tombstoned(ctx, tx, peerID, env.Object, env.Actor, audience)
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		if gone {
			return refused(federation.InboxStatusConversationInvalid, "the edited comment was retracted"), nil
		}
		// Not received yet, or received and not yet applied: decided by the
		// comment's delivery under this very grant.
		sc, err := createUnderGrant(ctx, tx, peerID, env.Object, audience, g)
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		return dependencyDecision(sc, env.Object, audience, objectURI, "awaiting_original", &env.Actor, false), nil
	}
	if c.deleted {
		return refused(federation.InboxStatusConversationInvalid, "the edited comment was retracted"), nil
	}
	seconds, nanos := env.Published.Unix(), int32(env.Published.Nanosecond())
	if !editAfter(c, seconds, nanos, env.ID) {
		return inbox.ConversationDecision{Applied: true}, nil // an older or equal edit changes nothing
	}
	if _, err := tx.Exec(ctx, `UPDATE federation_received_comment_associations
		 SET content = $4, revision_published_seconds = $5, revision_published_nanos = $6, revision_activity_uri = $7
		 WHERE comment_id = $1 AND received_post_id = $2 AND grant_activity_uri = $3 AND deleted_at IS NULL`,
		c.id, postID, audience, content, seconds, nanos, env.ID); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("apply received comment edit: %w", err)
	}
	if err := mirrorFirstAssociation(ctx, tx, c, postID, audience); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("mirror received comment edit: %w", err)
	}
	return inbox.ConversationDecision{Applied: true}, nil
}

func applyRetraction(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope, audience string, postID uuid.UUID, g grantRow, commentGrant bool, c receivedComment, found bool) (inbox.ConversationDecision, error) {
	if found {
		if c.deleted {
			return inbox.ConversationDecision{Applied: true}, nil // final already for this association
		}
		if _, err := tx.Exec(ctx, `UPDATE federation_received_comment_associations
			 SET content = '', deleted_at = now(), deleted_activity_uri = $4
			 WHERE comment_id = $1 AND received_post_id = $2 AND grant_activity_uri = $3 AND deleted_at IS NULL`,
			c.id, postID, audience, env.ID); err != nil {
			return inbox.ConversationDecision{}, fmt.Errorf("apply received comment retraction: %w", err)
		}
		if err := mirrorFirstAssociation(ctx, tx, c, postID, audience); err != nil {
			return inbox.ConversationDecision{}, fmt.Errorf("mirror received comment retraction: %w", err)
		}
		return inbox.ConversationDecision{Applied: true}, nil
	}
	// Not arrived yet, or not applied under this grant yet (§16.8: a Delete
	// waits for nothing; the comment proven to be on this grant's post):
	// recorded for this grant only, under an applied, live comment grant of
	// a post, peer-wide or bound to one user (commentGrant; its delivery
	// bound to that user's receipt, deliveryBinding), whether or not
	// that grant's snapshot is stored yet; the snapshot is a Create's
	// prerequisite, not a retraction's. Under a grant that ended, a
	// retraction removes only a comment this receiver already accepted.
	if !g.live || !commentGrant {
		return refused(federation.InboxStatusAudienceRefused, "a retraction of a comment not received is recorded only under a live grant of a post"), nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_received_post_comment_tombstones
		 (peer_id, original_activity_uri, actor_uri, grant_activity_uri, delete_activity_uri)
		 VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
		peerID, env.Object, env.Actor, audience, env.ID); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("record received comment tombstone: %w", err)
	}
	return inbox.ConversationDecision{Applied: true}, nil
}

// authorizedPost is a received post the caller may read now.
type authorizedPost struct {
	id, peerID                     uuid.UUID
	grantURI                       string
	objectURI, author, title, desc string
	commentsEnabled                bool
	published, updated             time.Time
	conversation                   bool
	// named: the record's grant is bound to one user (the caller). Its
	// conversation is the comments delivered sealed to that user under it,
	// with the conversation Like count of exactly its own grant's
	// associations (00131), and, while it is shown, the record takes that
	// user's own top-level comment (AuthorizeComment); a named view grant
	// shows no conversation and takes none.
	named bool
	// effectiveGrant is the grant that authorises the read now: the
	// original one or its newest live successor (eg in authorizedSQL).
	effectiveGrant string
}

// authorizedSQL is the read rule, one statement. $1 caller, $2 one post id
// or NULL, $3 the limit. It walks federation_received_posts in its
// (received_at DESC, id) index order and keeps a row only when the peer is
// enabled and connected and the grant the snapshot arrived under (og), or
// a successor that names it through aa:supersedes in exactly og's tuple
// (object kind, object, grantor, recipient), is live, unexpired and covers
// the caller (eg). The tuple has at most one live grant. Grants are never
// combined: each received post is one association, read on its own. The
// limit applies to the rows kept. A successor never adds anything og did
// not have: the conversation is readable only while og and eg both cover
// comment scope. For a grant bound to one user (named), the conversation
// is the comments delivered sealed to that user under og (#1608, 00129),
// read only by that user (og's recipient, and eg in its tuple); named
// marks it. Such a record's conversation Like count is of exactly its own
// grant's associations (00131), and while its conversation is shown it
// takes that user's own top-level comment (AuthorizeComment); at view
// scope it shows neither.
//
// The list (no id) shows a post once per live grant: a row read through a
// successor (eg is not its own grant) is left out when that successor's own
// snapshot is held, the same peer and post under exactly eg's
// (peer_id, grant_activity_uri) key, which is then read on its own grant.
// While the successor has no snapshot, the earlier row is listed. A read
// by id is unchanged, so an earlier row's own link keeps its own scope.
//
// A retraction of the post by its author (00120) is final for its
// association: a retracted row is never kept, so neither its snapshot nor
// its conversation is read, and a row read through a successor is not
// kept either, by id or in the list, once that author retracted the same
// post under any later grant of its chain up to eg (a retracted row or a
// tombstone of that grant, eg.retracted_since): the earlier snapshot never
// stands in for one its author retracted. A retracted successor row still
// counts as eg's own snapshot in the list rule above. A retraction by
// another actor never hides the author's row.
const authorizedSQL = `
SELECT rp.id, rp.peer_id, rp.grant_activity_uri, rp.object_uri, rp.author_actor_uri, rp.title, rp.description,
       rp.comments_enabled, rp.published_at, rp.updated_at,
       (og.target_user_uri IS NULL OR og.recipient_user_ref = $1)
         AND og.scope IN ('comment', 'annotate', 'remix') AND eg.scope IN ('comment', 'annotate', 'remix') AS conversation,
       eg.grant_activity_uri, og.target_user_uri IS NOT NULL AS named
  FROM federation_received_posts rp
  JOIN federation_peers p ON p.id = rp.peer_id AND p.enabled = TRUE AND p.status = 'connected'
  JOIN federation_inbound_grants og ON og.peer_id = rp.peer_id AND og.grant_activity_uri = rp.grant_activity_uri
  CROSS JOIN LATERAL (
    WITH RECURSIVE chain(uri, depth) AS (
        SELECT og.grant_activity_uri, 0
        UNION ALL
        SELECT n.grant_activity_uri, c.depth + 1
          FROM chain c
          JOIN federation_inbound_grants n ON n.peer_id = og.peer_id AND n.supersedes_activity_uri = c.uri
           AND n.object_kind = og.object_kind AND n.object_uri = og.object_uri
           AND n.grantor_actor_uri = og.grantor_actor_uri
           AND n.target_user_uri IS NOT DISTINCT FROM og.target_user_uri
           AND n.recipient_user_ref IS NOT DISTINCT FROM og.recipient_user_ref
         WHERE c.depth < 32
    ), cur AS (
    SELECT g.scope, g.grant_activity_uri, c.depth
      FROM chain c
      JOIN federation_inbound_grants g ON g.peer_id = og.peer_id AND g.grant_activity_uri = c.uri
     WHERE g.state = 'live' AND (g.expires_at IS NULL OR g.expires_at > now())
       AND (g.target_user_uri IS NULL OR g.recipient_user_ref = $1)
     ORDER BY c.depth DESC
     LIMIT 1
    )
    SELECT cur.scope, cur.grant_activity_uri,
           EXISTS (SELECT 1 FROM chain s
                    WHERE s.depth > 0 AND s.depth <= cur.depth
                      AND (EXISTS (SELECT 1 FROM federation_received_posts x
                                    WHERE x.peer_id = og.peer_id AND x.grant_activity_uri = s.uri
                                      AND x.object_uri = rp.object_uri AND x.author_actor_uri = rp.author_actor_uri
                                      AND x.retracted_at IS NOT NULL)
                        OR EXISTS (SELECT 1 FROM federation_received_post_retractions t
                                    WHERE t.peer_id = og.peer_id AND t.grant_activity_uri = s.uri
                                      AND t.object_uri = rp.object_uri AND t.actor_uri = rp.author_actor_uri))) AS retracted_since
      FROM cur
  ) eg
 WHERE rp.sensitivity = 'public' AND rp.retracted_at IS NULL AND NOT eg.retracted_since
   AND ($2::uuid IS NULL OR rp.id = $2::uuid)
   AND ($2::uuid IS NOT NULL OR eg.grant_activity_uri = rp.grant_activity_uri OR NOT EXISTS (
        SELECT 1 FROM federation_received_posts cur
         WHERE cur.peer_id = rp.peer_id AND cur.grant_activity_uri = eg.grant_activity_uri
           AND cur.object_uri = rp.object_uri AND cur.sensitivity = 'public'))
 ORDER BY rp.received_at DESC, rp.id
 LIMIT $3`

// Authorized returns, in one statement, the received posts caller may read
// now (one, when id is set), newest first, at most limit, each with
// whether its conversation is readable too.
func (s Service) Authorized(ctx context.Context, q pgx.Tx, caller int64, id *uuid.UUID, limit int) ([]authorizedPost, error) {
	if caller <= 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, authorizedSQL, caller, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []authorizedPost
	for rows.Next() {
		var p authorizedPost
		if err := rows.Scan(&p.id, &p.peerID, &p.grantURI, &p.objectURI, &p.author, &p.title, &p.desc,
			&p.commentsEnabled, &p.published, &p.updated, &p.conversation, &p.effectiveGrant, &p.named); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
