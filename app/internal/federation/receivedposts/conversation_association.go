// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Exact-grant associations of received conversation contributions (#1608,
// spec v1 §16.8, ADR 0108 "One activity, several audiences"; migration
// 00126; the profile is not advertised).
//
// A received comment and a received conversation Like stay one row per
// (peer, activity id): the logical root, whose identity, actor, Create
// time, parent and logical digest never change. Each is associated with the
// received post of the exact grant it was applied under, and that
// association holds what the grant shows: a comment's latest edit admitted
// under it and its retraction, a Like's Undo. The read API shows a
// conversation through these associations only (handler.go).
//
// A comment is associated with every exact grant it is applied under: the
// same logical Create applied under a further grant (its canonical digest,
// which leaves out aa:audience, equal to the root's) adds that grant's
// association once, initialized from that Create and from that grant's own
// early retraction; a repeated delivery never changes an association that
// exists. An edit or a retraction applies to the association of its exact
// grant and received post only, compared with the root's Create time and
// that association's own latest edit. A retraction from the root's own
// actor under a further applied grant whose Create has not been applied
// under it yet is that grant's early retraction (a tombstone), when the
// root is proven to be of that grant's very post: by the grant it was first
// applied under, or by an association with a received post of that post.
// The root's own content, edit and retraction columns mirror its first
// association (the received post and grant it was first applied under)
// while compatibility readers use them, and only a write to that first
// association changes them.
//
// A Like is associated the same way: one logical root per (peer, Like
// id), the same logical Like applied under a further grant (its digest
// equal to the root's) adding that grant's association once, initialized
// only from that grant's own early Undo; an Undo applies to the association
// of its exact grant and received post, also after that grant was
// downgraded or ended; and an Undo from the Like's own actor under a
// further applied, live, peer-wide comment grant of the same post, before
// that grant's Like, is that grant's early Undo (the same proof as for a
// comment). The root's undo columns mirror its first association only.
//
// The contribution's lifetime is its peer's, not its first received
// post's (00127): received_post_id still names the post it was first
// applied under, ON DELETE SET NULL, so removing that post removes only its
// own associations and the contribution stays for any other one. With its
// first post gone, a comment is followed up or replied to only through an
// association that survives; with none for the grant named, the receiver
// refuses.

package receivedposts

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// receivedComment is the logical received comment a write names, locked,
// and, once read (lockCommentAssociation), the association of the exact
// grant and received post that write applies to.
type receivedComment struct {
	id       uuid.UUID
	createID string
	actor    string
	digest   string
	// firstPost and firstGrant: the received post and grant the comment was
	// first applied under; firstPost is nil once that post is gone (00127).
	firstPost  *uuid.UUID
	firstGrant string
	// The Create's signed published time: to the nanosecond when stored,
	// else (a row stored before the columns) publishedAt, to the
	// microsecond. Shared by every association.
	pubSeconds  *int64
	pubNanos    *int32
	publishedAt time.Time
	// The association's own state.
	deleted     bool
	revSeconds  *int64
	revNanos    *int32
	revActivity *string
}

// lockReceivedComment reads the logical comment this peer delivered with
// the Create id createURI, FOR UPDATE inside tx, after the identity lock.
func lockReceivedComment(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, createURI string) (receivedComment, bool, error) {
	c := receivedComment{createID: createURI}
	err := tx.QueryRow(ctx, `SELECT id, actor_uri, logical_digest, received_post_id, grant_activity_uri,
		        published_seconds, published_nanos, published_at
		 FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2 FOR UPDATE`,
		peerID, createURI).Scan(&c.id, &c.actor, &c.digest, &c.firstPost, &c.firstGrant, &c.pubSeconds, &c.pubNanos, &c.publishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return receivedComment{}, false, nil
	}
	return c, err == nil, err
}

// associationState is what a comment holds for one received post.
type associationState int

const (
	// associationNone: no association with that received post.
	associationNone associationState = iota
	// associationExact: an association with that received post and grant.
	associationExact
	// associationMismatch: an association with that received post under
	// another grant, which no write may take for this grant's.
	associationMismatch
)

// lockCommentAssociation reads, FOR UPDATE, comment c's association with
// the received post postID and, when it is exactly grant's, its state into
// c. A received post is one grant's record, so an association with it
// under another grant is reported, never read as this grant's or replaced.
func lockCommentAssociation(ctx context.Context, tx pgx.Tx, c *receivedComment, postID uuid.UUID, grant string) (associationState, error) {
	var stored string
	var deleted bool
	var revSeconds *int64
	var revNanos *int32
	var revActivity *string
	err := tx.QueryRow(ctx, `SELECT grant_activity_uri, deleted_at IS NOT NULL, revision_published_seconds, revision_published_nanos, revision_activity_uri
		 FROM federation_received_comment_associations
		 WHERE comment_id = $1 AND received_post_id = $2 FOR UPDATE`,
		c.id, postID).Scan(&stored, &deleted, &revSeconds, &revNanos, &revActivity)
	if errors.Is(err, pgx.ErrNoRows) {
		return associationNone, nil
	}
	if err != nil {
		return associationNone, err
	}
	if stored != grant {
		return associationMismatch, nil
	}
	c.deleted, c.revSeconds, c.revNanos, c.revActivity = deleted, revSeconds, revNanos, revActivity
	return associationExact, nil
}

// insertCommentAssociation adds the association of comment commentID with
// the received post postID of grant, as an authenticated Create applied
// under that grant shows it: its content, no edit, and deleted when that
// grant's early retraction deletedBy was recorded. The caller holds the
// locks and found no association with that post (lockCommentAssociation),
// so a conflicting row is an error that rolls the transaction back, never a
// silent success.
func insertCommentAssociation(ctx context.Context, tx pgx.Tx, commentID, postID uuid.UUID, grant, content string, deletedBy *string) error {
	if deletedBy != nil {
		content = ""
	}
	_, err := tx.Exec(ctx, `INSERT INTO federation_received_comment_associations
		 (comment_id, received_post_id, grant_activity_uri, content, deleted_at, deleted_activity_uri)
		 VALUES ($1, $2, $3, $4, CASE WHEN $5::text IS NULL THEN NULL ELSE now() END, $5)`,
		commentID, postID, grant, content, deletedBy)
	return err
}

// mirrorFirstAssociation copies the state of comment c's association with
// the received post postID of grant onto the comment's own row, for the
// readers of those columns, only when that association is the comment's
// first one (its received_post_id and grant_activity_uri). A write to any
// other association, or to a comment whose first post is gone, changes no
// root column.
func mirrorFirstAssociation(ctx context.Context, tx pgx.Tx, c receivedComment, postID uuid.UUID, grant string) error {
	if c.firstPost == nil || *c.firstPost != postID || c.firstGrant != grant {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE federation_received_post_comments c
		 SET content = a.content, revision_published_seconds = a.revision_published_seconds,
		     revision_published_nanos = a.revision_published_nanos, revision_activity_uri = a.revision_activity_uri,
		     deleted_at = a.deleted_at, deleted_activity_uri = a.deleted_activity_uri
		 FROM federation_received_comment_associations a
		 WHERE c.id = $1 AND c.received_post_id = $2 AND c.grant_activity_uri = $3
		   AND a.comment_id = c.id AND a.received_post_id = $2 AND a.grant_activity_uri = $3`, c.id, postID, grant)
	return err
}

// ofObject reports whether comment c is proven to be a comment on the post
// objectURI of this peer: the grant it was first applied under (authenticated
// and checked to be of its post when the comment was stored) is this peer's
// grant of that post, or one of its associations is with a received post of
// that post under that received post's own grant.
func ofObject(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, c receivedComment, objectURI string) (bool, error) {
	return provenOfObject(ctx, tx, peerID, c.id, c.firstGrant, objectURI, commentAssociationOfObject)
}

// The association tables provenOfObject reads: a root's association with
// a received post ($1 peer, $3 object, $4 root id).
const (
	commentAssociationOfObject = `SELECT 1 FROM federation_received_comment_associations a
		     JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.grant_activity_uri = a.grant_activity_uri
		     WHERE a.comment_id = $4 AND rp.peer_id = $1 AND rp.object_uri = $3`
	likeAssociationOfObject = `SELECT 1 FROM federation_received_conversation_like_associations a
		     JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.grant_activity_uri = a.grant_activity_uri
		     WHERE a.like_id = $4 AND rp.peer_id = $1 AND rp.object_uri = $3`
)

// provenOfObject reports whether the logical contribution rootID, first
// applied under originalGrant, is proven to be on the post objectURI of
// this peer: originalGrant (authenticated and checked to be of its post
// when the root was stored) is this peer's grant of that post, or one of
// the root's associations (associatedSQL) is with a received post of that
// post under that received post's own grant.
func provenOfObject(ctx context.Context, tx pgx.Tx, peerID, rootID uuid.UUID, originalGrant, objectURI, associatedSQL string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_inbound_grants
		     WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_kind = 'post' AND object_uri = $3)
		  OR EXISTS (`+associatedSQL+`)`,
		peerID, originalGrant, objectURI, rootID).Scan(&ok)
	return ok, err
}

// receivedLike is the logical received conversation Like a write names,
// locked, and, once read (lockLikeAssociation), whether its association of
// the exact grant and received post that write applies to is undone.
type receivedLike struct {
	id     uuid.UUID
	actor  string
	digest string
	// firstPost and firstGrant: the received post and grant the Like was
	// first applied under; firstPost is nil once that post is gone (00127).
	firstPost  *uuid.UUID
	firstGrant string
	undone     bool
}

// lockReceivedLike reads the logical Like this peer delivered with the id
// likeURI, FOR UPDATE inside tx, after the identity lock.
func lockReceivedLike(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, likeURI string) (receivedLike, bool, error) {
	var l receivedLike
	err := tx.QueryRow(ctx, `SELECT id, actor_uri, logical_digest, received_post_id, grant_activity_uri
		 FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $2 FOR UPDATE`,
		peerID, likeURI).Scan(&l.id, &l.actor, &l.digest, &l.firstPost, &l.firstGrant)
	if errors.Is(err, pgx.ErrNoRows) {
		return receivedLike{}, false, nil
	}
	return l, err == nil, err
}

// lockLikeAssociation reads, FOR UPDATE, Like l's association with the
// received post postID and, when it is exactly grant's, whether it is
// undone, into l. An association with that post under another grant is
// reported, never read as this grant's or replaced.
func lockLikeAssociation(ctx context.Context, tx pgx.Tx, l *receivedLike, postID uuid.UUID, grant string) (associationState, error) {
	var stored string
	var undone bool
	err := tx.QueryRow(ctx, `SELECT grant_activity_uri, undone_at IS NOT NULL FROM federation_received_conversation_like_associations
		 WHERE like_id = $1 AND received_post_id = $2 FOR UPDATE`, l.id, postID).Scan(&stored, &undone)
	if errors.Is(err, pgx.ErrNoRows) {
		return associationNone, nil
	}
	if err != nil {
		return associationNone, err
	}
	if stored != grant {
		return associationMismatch, nil
	}
	l.undone = undone
	return associationExact, nil
}

// insertLikeAssociation adds the association of Like likeID with the
// received post postID of grant, undone when that grant's own early Undo
// undoneBy was recorded and otherwise not. The caller holds the locks and
// found no association with that post (lockLikeAssociation), so a
// conflicting row is an error that rolls the transaction back, never a
// silent success.
func insertLikeAssociation(ctx context.Context, tx pgx.Tx, likeID, postID uuid.UUID, grant string, undoneBy *string) error {
	_, err := tx.Exec(ctx, `INSERT INTO federation_received_conversation_like_associations
		 (like_id, received_post_id, grant_activity_uri, undone_at, undo_activity_uri)
		 VALUES ($1, $2, $3, CASE WHEN $4::text IS NULL THEN NULL ELSE now() END, $4)`,
		likeID, postID, grant, undoneBy)
	return err
}

// mirrorFirstLikeAssociation copies the Undo of Like l's association with
// the received post postID of grant onto the Like's own row, for the
// readers of those columns, only when that association is the Like's
// first one (its received_post_id and grant_activity_uri).
func mirrorFirstLikeAssociation(ctx context.Context, tx pgx.Tx, l receivedLike, postID uuid.UUID, grant string) error {
	if l.firstPost == nil || *l.firstPost != postID || l.firstGrant != grant {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE federation_received_conversation_likes l
		 SET undone_at = a.undone_at, undo_activity_uri = a.undo_activity_uri
		 FROM federation_received_conversation_like_associations a
		 WHERE l.id = $1 AND l.received_post_id = $2 AND l.grant_activity_uri = $3
		   AND a.like_id = l.id AND a.received_post_id = $2 AND a.grant_activity_uri = $3`, l.id, postID, grant)
	return err
}
