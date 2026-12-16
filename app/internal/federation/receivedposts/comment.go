// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// CommentTarget is a received post a caller may comment on now, bound
// from the received record and never from a request: the peer the
// snapshot came from, the post's URI on that peer and its author there.
type CommentTarget struct {
	ReceivedID uuid.UUID
	PeerID     uuid.UUID
	ObjectURI  string
	AuthorURI  string
	Title      string
}

// CommentDecision is AuthorizeComment's answer.
type CommentDecision int

const (
	// CommentAllowed: the caller may comment now.
	CommentAllowed CommentDecision = iota
	// CommentNotFound: the post is not readable by the caller (the same
	// answer as a read of it).
	CommentNotFound
	// CommentOutOfScope: the post is readable but its conversation is
	// not: the grant it arrived under or the current one is below
	// comment scope.
	CommentOutOfScope
	// CommentsDisabled: the snapshot says the post takes no comments.
	CommentsDisabled
)

// lockAuthorized reads received post id for caller inside tx (the
// transaction that records what the caller does with it) and returns it
// only when it is readable now and its current grant has not expired.
//
// It reads the post under the read rule (authorizedSQL), then takes, in
// the order ApplyComment takes them, the peer, every grant received from
// that peer for that post and the received post FOR SHARE, and reads the
// rule again: a disable of the peer, a revoke, a supersede or a downgrade
// of a grant (each updates the row it locks) is then either committed
// before the second read, which sees it, or waits for this transaction.
// The current grant's expiry is judged by clock_timestamp() in its own
// statement once those locks are held, as lockGrant judges it. The post's
// own origin, its author's and the peer's must agree (validated at
// receipt; checked again here, failing closed).
func (s Service) lockAuthorized(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (authorizedPost, bool, error) {
	before, err := s.Authorized(ctx, tx, caller, &id, 1)
	if err != nil || len(before) == 0 {
		return authorizedPost{}, false, err
	}
	p := before[0]
	var instanceURL string
	err = tx.QueryRow(ctx, `SELECT instance_url FROM federation_peers WHERE id = $1 FOR SHARE`, p.peerID).Scan(&instanceURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return authorizedPost{}, false, nil
	}
	if err != nil {
		return authorizedPost{}, false, fmt.Errorf("receivedposts: lock peer: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM federation_inbound_grants
		 WHERE peer_id = $1 AND object_kind = $2 AND object_uri = $3
		 ORDER BY grant_activity_uri FOR SHARE`, p.peerID, string(federation.ShareObjectKindPost), p.objectURI); err != nil {
		return authorizedPost{}, false, fmt.Errorf("receivedposts: lock grants: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM federation_received_posts WHERE id = $1 FOR SHARE`, p.id); err != nil {
		return authorizedPost{}, false, fmt.Errorf("receivedposts: lock received post: %w", err)
	}
	after, err := s.Authorized(ctx, tx, caller, &id, 1)
	if err != nil || len(after) == 0 {
		return authorizedPost{}, false, err
	}
	p = after[0]
	var live bool
	err = tx.QueryRow(ctx, `SELECT state = 'live' AND (expires_at IS NULL OR expires_at > clock_timestamp())
		 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`, p.peerID, p.effectiveGrant).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return authorizedPost{}, false, nil
	}
	if err != nil {
		return authorizedPost{}, false, fmt.Errorf("receivedposts: grant clock: %w", err)
	}
	origin := federation.OriginOf(instanceURL)
	if !live || origin == "" || federation.OriginOf(p.objectURI) != origin || federation.OriginOf(p.author) != origin {
		return authorizedPost{}, false, nil
	}
	return p, true, nil
}

// AuthorizeComment decides, inside tx (the transaction that records the
// comment), whether caller may comment on received post id now (#1608).
//
// The post must be readable now under lockAuthorized, which takes the
// peer, the post's grants and the received post in ApplyComment's order.
// Commenting needs exactly what reading the conversation needs (the grant
// the snapshot arrived under and the current one both at comment scope or
// above, the peer enabled and connected) and the snapshot's
// comments_enabled.
func (s Service) AuthorizeComment(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (CommentTarget, CommentDecision, error) {
	p, ok, err := s.lockAuthorized(ctx, tx, caller, id)
	if err != nil {
		return CommentTarget{}, 0, err
	}
	if !ok {
		return CommentTarget{}, CommentNotFound, nil
	}
	// A grant bound to one user is read only by that user (authorizedSQL),
	// so its conversation, and with it the comment action, is that
	// user's alone; a named view grant shows no conversation (#1608).
	if !p.conversation {
		return CommentTarget{}, CommentOutOfScope, nil
	}
	if !p.commentsEnabled {
		return CommentTarget{}, CommentsDisabled, nil
	}
	return CommentTarget{ReceivedID: p.id, PeerID: p.peerID, ObjectURI: p.objectURI, AuthorURI: p.author, Title: p.title}, CommentAllowed, nil
}

// ownReceivedCommentSQL selects, as activities a, caller's ($1) own
// comments on received posts (#1608, ADR 0108's retraction surface): the
// local Create of a comment by that exact local user that carries the
// binding CreateReceivedPostComment records with it, the received post's
// peer (target_peer_id), its URI on that peer (target_uri) and the local
// received record (target_post_id), each a non-empty string. Only that
// handler records target_peer_id on a comment Create, so a comment on a
// local post, or another user's, is never selected. No received post,
// snapshot, grant or peer is read: the record is found after the share
// has ended and the snapshot is gone.
const ownReceivedCommentSQL = `a.source = 'local' AND a.activity_type = 'Create' AND a.object_kind = 'comment'
	   AND a.actor_user_ref = $1
	   AND jsonb_typeof(a.payload->'target_peer_id') = 'string' AND a.payload->>'target_peer_id' <> ''
	   AND jsonb_typeof(a.payload->'target_uri') = 'string' AND a.payload->>'target_uri' <> ''
	   AND jsonb_typeof(a.payload->'target_post_id') = 'string' AND a.payload->>'target_post_id' <> ''`

// ownCommentRetractedSQL is true when the comment Create a has been
// retracted: its own actor recorded a local Delete of a comment naming
// that Create (create_activity_uri), as RetractOwnReceivedPostComment
// records it.
const ownCommentRetractedSQL = `EXISTS (SELECT 1 FROM activities d
	   WHERE d.source = 'local' AND d.activity_type = 'Delete' AND d.object_kind = 'comment'
	     AND d.actor_user_ref = a.actor_user_ref AND d.payload->>'create_activity_uri' = a.activity_uri)`

// OwnComment is one of a caller's comments on a received post that is not
// retracted, as the caller's own list of contributions shows it: only the
// local Create's id and when it was recorded, never the comment's text,
// the post, its peer or its author.
type OwnComment struct {
	ID         uuid.UUID
	RecordedAt time.Time
}

// OwnCommentsAfter is the position after which OwnComments continues: the
// recorded time and id of the last comment of the previous page.
type OwnCommentsAfter struct {
	RecordedAt time.Time
	ID         uuid.UUID
}

// OwnComments lists, inside tx, caller's own comments on received posts
// that are not retracted, newest first by recorded time (the Create's
// published_at) and then id, at most limit of them and only those after
// after when it is set. Never another user's comment, and never a comment
// on a local post.
func (s Service) OwnComments(ctx context.Context, tx pgx.Tx, caller int64, after *OwnCommentsAfter, limit int) ([]OwnComment, error) {
	if caller <= 0 || limit <= 0 {
		return nil, nil
	}
	var at *time.Time
	atID := uuid.Nil
	if after != nil {
		at, atID = &after.RecordedAt, after.ID
	}
	rows, err := tx.Query(ctx, `SELECT a.id, a.published_at FROM activities a
		 WHERE `+ownReceivedCommentSQL+` AND NOT `+ownCommentRetractedSQL+`
		   AND ($2::timestamptz IS NULL OR (a.published_at, a.id) < ($2::timestamptz, $3::uuid))
		 ORDER BY a.published_at DESC, a.id DESC
		 LIMIT $4`, caller, at, atID, limit)
	if err != nil {
		return nil, fmt.Errorf("receivedposts: own comments: %w", err)
	}
	defer rows.Close()
	var out []OwnComment
	for rows.Next() {
		var c OwnComment
		if err := rows.Scan(&c.ID, &c.RecordedAt); err != nil {
			return nil, fmt.Errorf("receivedposts: own comments: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedposts: own comments: %w", err)
	}
	return out, nil
}

// OwnCommentCreate is a caller's comment Create on a received post that is
// not retracted, locked by LockOwnComment, as it was recorded: what its
// Delete or Update must name, be addressed to and be bound to.
type OwnCommentCreate struct {
	ActivityURI string    // the Create's id, which the Delete names
	ActorURI    string    // the Create's actor, which the Delete must carry
	ObjectURI   string    // the comment's local object URI
	CommentID   string    // the comment's internal identity (object_local_id)
	PostID      string    // the local received record it was made on (target_post_id)
	PeerID      uuid.UUID // the received post's peer it was bound to (target_peer_id)
	TargetURI   string    // the received post's URI on that peer (target_uri)
	To          []string  // the Create's recorded to
}

// errMalformedOwnComment: a matching own comment Create whose recorded
// metadata cannot produce its withdrawal. Nothing is marked or emitted.
var errMalformedOwnComment = errors.New("receivedposts: own comment: the recorded Create cannot be withdrawn")

// LockOwnComment finds, inside tx, caller's own comment Create id on a
// received post (ownReceivedCommentSQL) and locks that exact row (FOR NO
// KEY UPDATE, which concurrent withdrawals and edits of it wait on, so an
// edit and a retraction of one comment are serialized). Only then, in a
// statement of its own, it reads whether that Create was already
// retracted, so a concurrent withdrawal that held the lock and committed
// its Delete is seen. ok false for an unknown id, another user's record, a
// comment on a local post or one already retracted, all alike. A matching
// record whose metadata is missing or malformed fails closed
// (errMalformedOwnComment): no identity is invented for it.
func (s Service) LockOwnComment(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (OwnCommentCreate, bool, error) {
	if caller <= 0 {
		return OwnCommentCreate{}, false, nil
	}
	var c OwnCommentCreate
	var objectURI, localID *string
	var to []byte
	var peer, post string
	err := tx.QueryRow(ctx, `SELECT a.activity_uri, a.actor_uri, a.object_uri, a.object_local_id, a.to_uris,
		       a.payload->>'target_peer_id', a.payload->>'target_post_id', a.payload->>'target_uri'
		  FROM activities a
		 WHERE a.id = $2 AND `+ownReceivedCommentSQL+`
		 FOR NO KEY UPDATE`, caller, id).Scan(&c.ActivityURI, &c.ActorURI, &objectURI, &localID, &to, &peer, &post, &c.TargetURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnCommentCreate{}, false, nil
	}
	if err != nil {
		return OwnCommentCreate{}, false, fmt.Errorf("receivedposts: lock own comment: %w", err)
	}
	var retracted bool
	if err := tx.QueryRow(ctx, `SELECT `+ownCommentRetractedSQL+` FROM activities a WHERE a.id = $1`, id).Scan(&retracted); err != nil {
		return OwnCommentCreate{}, false, fmt.Errorf("receivedposts: own comment retracted: %w", err)
	}
	if retracted {
		return OwnCommentCreate{}, false, nil
	}
	peerID, err := uuid.Parse(peer)
	if err != nil || post == "" || c.TargetURI == "" || c.ActivityURI == "" || c.ActorURI == "" ||
		objectURI == nil || *objectURI == "" || localID == nil || *localID == "" ||
		json.Unmarshal(to, &c.To) != nil || len(c.To) == 0 {
		return OwnCommentCreate{}, false, errMalformedOwnComment
	}
	for _, r := range c.To {
		if r == "" {
			return OwnCommentCreate{}, false, errMalformedOwnComment
		}
	}
	c.ObjectURI, c.CommentID, c.PostID, c.PeerID = *objectURI, *localID, post, peerID
	return c, true, nil
}
