// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package receivedposts is the receiver of the proposed profile
// conversation-1, first slice (#1608, spec v1 §16.8, ADR 0108; the profile
// is not advertised).
//
// It stores two things a paired peer sends under conversation-1, each
// bound to the exact grant it arrived under, never to the peer or the
// post alone, and never into the local posts or comments tables:
//
//   - the aa:post snapshot of a bootstrap aa:Share, bound to the grant that
//     aa:Share established (federation_received_posts);
//   - a comment or reply the peer sent under the grant its aa:audience
//     named (federation_received_post_comments).
//
// Both are written in one transaction that holds the peer, the exact
// grant and the received post FOR SHARE, so a revoke or a downgrade (each
// takes the grant row's lock) is either before the write, which then
// refuses, or after it; expiry is judged by the database clock read after
// that lock is held.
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
}

// grantRow is one inbound grant as the rules read it.
type grantRow struct {
	// live: state live and unexpired by this database's clock read after
	// the row was locked (lockGrant).
	live            bool
	kind, objectURI string
	scope           federation.ShareScope
	target          *string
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
	err := tx.QueryRow(ctx, `SELECT state, expires_at, object_kind, object_uri, scope, target_user_uri
		 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 FOR SHARE`,
		peerID, activityURI).Scan(&state, &expires, &g.kind, &g.objectURI, &scope, &g.target)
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
// aa:Share established, when that grant is applied, live, peer-wide, of a
// post and for exactly this post. Anything else stores nothing.
// Repeating it changes nothing.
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
	pub, _ := time.Parse(time.RFC3339Nano, snap.Published)
	upd, _ := time.Parse(time.RFC3339Nano, snap.Updated)
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		g, ok, err := lockGrant(ctx, tx, peerID, env.ID)
		if err != nil {
			return err
		}
		if !ok || !g.live || g.target != nil || g.kind != string(federation.ShareObjectKindPost) ||
			g.objectURI != env.Object || !g.scope.Covers(federation.ShareScopeView) {
			return nil
		}
		_, err = tx.Exec(ctx, `INSERT INTO federation_received_posts
			 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
			  comments_enabled, published_at, updated_at, logical_digest)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			 ON CONFLICT (peer_id, grant_activity_uri) DO NOTHING`,
			peerID, env.ID, env.Object, snap.AttributedTo, snap.Title, snap.Description, snap.Sensitivity,
			snap.CommentsEnabled, pub, upd, digest)
		return err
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
func (s Service) ApplyComment(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	var dec inbox.ConversationDecision
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		dec, err = s.applyComment(ctx, tx, peerID, env)
		return err
	})
	return dec, err
}

func (s Service) applyComment(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	// 1. The peer: enabled and connected, with both profiles.
	var enabled bool
	var status string
	var caps []string
	err := tx.QueryRow(ctx, `SELECT enabled, status, ARRAY(SELECT jsonb_array_elements_text(capabilities))
		 FROM federation_peers WHERE id = $1 FOR SHARE`, peerID).Scan(&enabled, &status, &caps)
	if errors.Is(err, pgx.ErrNoRows) {
		return refused(federation.InboxStatusUnknownPeer, "the peer is gone"), nil
	}
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if !enabled || status != "connected" {
		return refused(federation.InboxStatusPeerDisabled, "the peer is not enabled and connected"), nil
	}
	if !federation.ConversationInEffect(func(t string) bool { return slices.Contains(caps, t) }) {
		return refused(federation.InboxStatusProfileNotNegotiated, "conversation-1 is not negotiated"), nil
	}
	// 2. The exact grant aa:audience names.
	audience := federation.ConversationAudience(env)
	g, ok, err := lockGrant(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if !ok {
		st, err := inboxState(ctx, tx, peerID, audience, string(federation.ActivityAAShare))
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		if st == "pending" {
			return waiting("awaiting_grant", audience), nil
		}
		return refused(federation.InboxStatusAudienceRefused, "aa:audience names no grant of this peer"), nil
	}
	if !g.live {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not live"), nil
	}
	if g.target != nil || !g.scope.Covers(federation.ShareScopeComment) {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not peer-wide at comment scope"), nil
	}
	// 3. The post is the grant's post.
	if g.kind != string(federation.ShareObjectKindPost) || g.objectURI != env.Object {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is for another object"), nil
	}
	// 4. The grant's own snapshot of this post, and its commentsEnabled.
	var postID uuid.UUID
	var commentsEnabled bool
	err = tx.QueryRow(ctx, `SELECT id, comments_enabled FROM federation_received_posts
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3 FOR SHARE`,
		peerID, audience, env.Object).Scan(&postID, &commentsEnabled)
	if errors.Is(err, pgx.ErrNoRows) {
		st, err := inboxState(ctx, tx, peerID, audience, string(federation.ActivityAAShare))
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		if st == "pending" {
			return waiting("awaiting_post", audience), nil
		}
		return refused(federation.InboxStatusConversationInvalid, "the grant carries no snapshot of this post"), nil
	}
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if !commentsEnabled {
		return refused(federation.InboxStatusConversationInvalid, "the received post does not take comments"), nil
	}
	// 5. A reply's parent: accepted under the same grant on the same post.
	var parent *string
	if raw, ok := env.Extra[federation.MemberInReplyTo]; ok {
		var p string
		if err := jsonString(raw, &p); err != nil {
			return refused(federation.InboxStatusConversationInvalid, "inReplyTo is not a string"), nil
		}
		var parentPost uuid.UUID
		var parentGrant string
		err := tx.QueryRow(ctx, `SELECT received_post_id, grant_activity_uri FROM federation_received_post_comments
			 WHERE peer_id = $1 AND activity_uri = $2`, peerID, p).Scan(&parentPost, &parentGrant)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			st, err := inboxState(ctx, tx, peerID, p, string(federation.ActivityCreate))
			if err != nil {
				return inbox.ConversationDecision{}, err
			}
			if st == "rejected" || st == "failed" {
				return refused(federation.InboxStatusConversationInvalid, "the reply's parent was refused"), nil
			}
			// Not received yet, or received and not yet applied: an exact
			// in-profile dependency of this peer, under this grant.
			return waiting("awaiting_parent", p), nil
		case err != nil:
			return inbox.ConversationDecision{}, err
		}
		if parentPost != postID || parentGrant != audience {
			return refused(federation.InboxStatusConversationInvalid, "the reply's parent is under another post or grant"), nil
		}
		parent = &p
	}
	var content string
	if err := jsonString(env.Extra[federation.MemberContent], &content); err != nil {
		return refused(federation.InboxStatusConversationInvalid, "content is not a string"), nil
	}
	digest, err := federation.ConversationLogicalDigest(env)
	if err != nil {
		return refused(federation.InboxStatusConversationInvalid, err.Error()), nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_received_post_comments
		 (received_post_id, peer_id, activity_uri, grant_activity_uri, actor_uri, content, parent_activity_uri,
		  published_at, logical_digest)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT (peer_id, activity_uri) DO NOTHING`,
		postID, peerID, env.ID, audience, env.Actor, content, parent, env.Published, digest); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("store received comment: %w", err)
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
// comment scope.
const authorizedSQL = `
SELECT rp.id, rp.peer_id, rp.grant_activity_uri, rp.object_uri, rp.author_actor_uri, rp.title, rp.description,
       rp.comments_enabled, rp.published_at, rp.updated_at,
       og.scope IN ('comment', 'annotate', 'remix') AND eg.scope IN ('comment', 'annotate', 'remix') AS conversation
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
    )
    SELECT g.scope
      FROM chain c
      JOIN federation_inbound_grants g ON g.peer_id = og.peer_id AND g.grant_activity_uri = c.uri
     WHERE g.state = 'live' AND (g.expires_at IS NULL OR g.expires_at > now())
       AND (g.target_user_uri IS NULL OR g.recipient_user_ref = $1)
     ORDER BY c.depth DESC
     LIMIT 1
  ) eg
 WHERE rp.sensitivity = 'public' AND ($2::uuid IS NULL OR rp.id = $2::uuid)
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
			&p.commentsEnabled, &p.published, &p.updated, &p.conversation); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
