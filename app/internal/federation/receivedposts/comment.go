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
// snapshot came from, the post's URI on that peer and its author there,
// and the grant the record arrived under, whose conversation the record
// shows (GrantURI).
type CommentTarget struct {
	ReceivedID uuid.UUID
	PeerID     uuid.UUID
	ObjectURI  string
	AuthorURI  string
	Title      string
	GrantURI   string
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
//
// The decision is made only on grant rows this transaction holds: the
// grant the snapshot arrived under and the current (effective) grant the
// second read resolves must both be among the rows the locking statement
// returned, which stay locked FOR SHARE until commit. A successor committed
// after that statement began (a routine signed replacement of the grant)
// is not among them even when the second read selects it, so it
// authorises nothing here: the request gets the read's own answer, and the
// next request locks the successor and decides on it.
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
	held, err := lockPostGrants(ctx, tx, p.peerID, p.objectURI)
	if err != nil {
		return authorizedPost{}, false, err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM federation_received_posts WHERE id = $1 FOR SHARE`, p.id); err != nil {
		return authorizedPost{}, false, fmt.Errorf("receivedposts: lock received post: %w", err)
	}
	after, err := s.Authorized(ctx, tx, caller, &id, 1)
	if err != nil || len(after) == 0 {
		return authorizedPost{}, false, err
	}
	p = after[0]
	if !held[p.grantURI] || !held[p.effectiveGrant] {
		return authorizedPost{}, false, nil
	}
	ok, err := liveAndSameOrigin(ctx, tx, p, instanceURL)
	if err != nil || !ok {
		return authorizedPost{}, false, err
	}
	return p, true, nil
}

// lockPostGrants takes every grant of the post objectURI received from
// peer FOR SHARE, in grant_activity_uri order, and returns the grant
// activity ids it holds until the transaction ends: the only grants
// lockAuthorized decides on.
func lockPostGrants(ctx context.Context, tx pgx.Tx, peer uuid.UUID, objectURI string) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT grant_activity_uri FROM federation_inbound_grants
		 WHERE peer_id = $1 AND object_kind = $2 AND object_uri = $3
		 ORDER BY grant_activity_uri FOR SHARE`, peer, string(federation.ShareObjectKindPost), objectURI)
	if err != nil {
		return nil, fmt.Errorf("receivedposts: lock grants: %w", err)
	}
	defer rows.Close()
	held := map[string]bool{}
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return nil, fmt.Errorf("receivedposts: lock grants: %w", err)
		}
		held[uri] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedposts: lock grants: %w", err)
	}
	return held, nil
}

// liveAndSameOrigin is the last check of a received post readable under
// the read rule (p): its current grant is live and has not expired, judged
// by clock_timestamp() in its own statement, and the post, its author and
// its peer (instanceURL) share one origin (validated at receipt; checked
// again here, failing closed).
func liveAndSameOrigin(ctx context.Context, tx pgx.Tx, p authorizedPost, instanceURL string) (bool, error) {
	var live bool
	err := tx.QueryRow(ctx, `SELECT state = 'live' AND (expires_at IS NULL OR expires_at > clock_timestamp())
		 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`, p.peerID, p.effectiveGrant).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("receivedposts: grant clock: %w", err)
	}
	origin := federation.OriginOf(instanceURL)
	return live && origin != "" && federation.OriginOf(p.objectURI) == origin && federation.OriginOf(p.author) == origin, nil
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
	t, d := commentDecision(p)
	return t, d, nil
}

// commentDecision is whether the caller may comment on p, a received post
// readable by the caller now: its conversation must be readable and the
// snapshot must take comments.
func commentDecision(p authorizedPost) (CommentTarget, CommentDecision) {
	// A grant bound to one user is read only by that user (authorizedSQL),
	// so its conversation, and with it the comment action, is that
	// user's alone; a named view grant shows no conversation (#1608).
	if !p.conversation {
		return CommentTarget{}, CommentOutOfScope
	}
	if !p.commentsEnabled {
		return CommentTarget{}, CommentsDisabled
	}
	return CommentTarget{ReceivedID: p.id, PeerID: p.peerID, ObjectURI: p.objectURI, AuthorURI: p.author, Title: p.title, GrantURI: p.grantURI}, CommentAllowed
}

// LockConversationParent reports, inside tx, whether parentURI is the
// Create id of a comment the conversation of target shows now, exactly as
// GetReceivedPost reads it: delivered by target's peer, associated with
// target's received record under the grant that record arrived under, and
// not deleted. target is AuthorizeComment's allowed answer in the same
// transaction, which holds the peer, the post's grants and the received
// post. The association is then read FOR SHARE (its own row only), so a
// concurrent deletion of that comment under this record either committed
// before, and is seen, or waits until the reply is recorded. Anything else
// (an unknown id, a comment of another peer, post, record or grant, or a
// deleted one) is false, all alike.
func (s Service) LockConversationParent(ctx context.Context, tx pgx.Tx, target CommentTarget, parentURI string) (bool, error) {
	if parentURI == "" || target.GrantURI == "" {
		return false, nil
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1
		 FROM federation_received_comment_associations a
		 JOIN federation_received_post_comments c ON c.id = a.comment_id
		 WHERE a.received_post_id = $1 AND c.peer_id = $2 AND a.grant_activity_uri = $3
		   AND a.deleted_at IS NULL AND c.activity_uri = $4
		 FOR SHARE OF a`, target.ReceivedID, target.PeerID, target.GrantURI, parentURI).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("receivedposts: conversation parent: %w", err)
	}
	return true, nil
}

// ReadableCommentTarget is AuthorizeComment for a read: the same decision
// on received post id for caller (the read rule with its successor chain,
// the current grant live and not expired, one origin, the conversation
// readable and the snapshot taking comments), taking no lock, so it can run
// in a read-only transaction. Its answer holds for that transaction's
// snapshot; anything recorded must use AuthorizeComment.
func (s Service) ReadableCommentTarget(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (CommentTarget, CommentDecision, error) {
	posts, err := s.Authorized(ctx, tx, caller, &id, 1)
	if err != nil || len(posts) == 0 {
		return CommentTarget{}, CommentNotFound, err
	}
	p := posts[0]
	var instanceURL string
	err = tx.QueryRow(ctx, `SELECT instance_url FROM federation_peers WHERE id = $1`, p.peerID).Scan(&instanceURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return CommentTarget{}, CommentNotFound, nil
	}
	if err != nil {
		return CommentTarget{}, CommentNotFound, fmt.Errorf("receivedposts: read peer: %w", err)
	}
	ok, err := liveAndSameOrigin(ctx, tx, p, instanceURL)
	if err != nil || !ok {
		return CommentTarget{}, CommentNotFound, err
	}
	t, d := commentDecision(p)
	return t, d, nil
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
	return s.ownComment(ctx, tx, caller, id, true)
}

// ReadOwnComment is LockOwnComment for a read: the same record, rule,
// retraction check and validation, taking no lock, so it can run in a
// read-only transaction. Its answer holds for that transaction's snapshot;
// anything recorded must use LockOwnComment.
func (s Service) ReadOwnComment(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (OwnCommentCreate, bool, error) {
	return s.ownComment(ctx, tx, caller, id, false)
}

// ownComment is LockOwnComment and ReadOwnComment: lock is whether the
// Create row is locked FOR NO KEY UPDATE before the retraction is read.
func (s Service) ownComment(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID, lock bool) (OwnCommentCreate, bool, error) {
	if caller <= 0 {
		return OwnCommentCreate{}, false, nil
	}
	forUpdate := ""
	if lock {
		forUpdate = "\n\t\t FOR NO KEY UPDATE"
	}
	var c OwnCommentCreate
	var objectURI, localID *string
	var to []byte
	var peer, post string
	err := tx.QueryRow(ctx, `SELECT a.activity_uri, a.actor_uri, a.object_uri, a.object_local_id, a.to_uris,
		       a.payload->>'target_peer_id', a.payload->>'target_post_id', a.payload->>'target_uri'
		  FROM activities a
		 WHERE a.id = $2 AND `+ownReceivedCommentSQL+forUpdate, caller, id).Scan(&c.ActivityURI, &c.ActorURI, &objectURI, &localID, &to, &peer, &post, &c.TargetURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnCommentCreate{}, false, nil
	}
	if err != nil {
		return OwnCommentCreate{}, false, fmt.Errorf("receivedposts: own comment: %w", err)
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

// BoundToTarget is whether own comment c may be edited on target, the
// decision on c's own received record: commenting is allowed now, and the
// snapshot names exactly the peer and post URI c was bound to and the
// author c was addressed to (its single `to`). The edit and the read of the
// text to edit use it alike.
func BoundToTarget(c OwnCommentCreate, target CommentTarget, d CommentDecision) bool {
	return d == CommentAllowed && target.PeerID == c.PeerID && target.ObjectURI == c.TargetURI &&
		len(c.To) == 1 && c.To[0] == target.AuthorURI
}

// OwnCommentBody is the current text of own comment c, inside tx: the
// content of the newest local Update its actor recorded of that comment
// naming exactly its Create (newest by published time, then id, the order
// edits are signed in), or else the Create's own content. Only c's own
// records are read.
func (s Service) OwnCommentBody(ctx context.Context, tx pgx.Tx, caller int64, c OwnCommentCreate) (string, error) {
	var body *string
	err := tx.QueryRow(ctx, `SELECT COALESCE(
		  (SELECT u.payload->>'content' FROM activities u
		    WHERE u.source = 'local' AND u.activity_type = 'Update' AND u.object_kind = 'comment'
		      AND u.actor_user_ref = $1 AND u.object_local_id = $2 AND u.payload->>'create_activity_uri' = $3
		    ORDER BY u.published_at DESC, u.id DESC LIMIT 1),
		  (SELECT a.payload->>'content' FROM activities a
		    WHERE a.source = 'local' AND a.activity_type = 'Create' AND a.object_kind = 'comment'
		      AND a.actor_user_ref = $1 AND a.object_local_id = $2 AND a.activity_uri = $3))`,
		caller, c.CommentID, c.ActivityURI).Scan(&body)
	if err != nil {
		return "", fmt.Errorf("receivedposts: own comment body: %w", err)
	}
	if body == nil {
		return "", errMalformedOwnComment
	}
	return *body, nil
}
