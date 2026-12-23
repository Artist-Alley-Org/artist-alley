// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// LikeTarget is a received post a caller may like now, bound from the
// received record and never from a request: the peer the snapshot came
// from, the post's URI on that peer and its author there.
type LikeTarget struct {
	ReceivedID uuid.UUID
	PeerID     uuid.UUID
	ObjectURI  string
	AuthorURI  string
	Title      string
}

// AuthorizeLike decides, inside tx (the transaction that records the
// Like), whether caller may like received post id now (#1608): exactly
// when the post is readable now under lockAuthorized, at any scope. View
// scope is enough; the conversation's comment scope and the snapshot's
// comments_enabled do not apply to a Like. ok false is the read's own
// not-found answer.
func (s Service) AuthorizeLike(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (LikeTarget, bool, error) {
	p, ok, err := s.lockAuthorized(ctx, tx, caller, id)
	if err != nil || !ok {
		return LikeTarget{}, false, err
	}
	return LikeTarget{ReceivedID: p.id, PeerID: p.peerID, ObjectURI: p.objectURI, AuthorURI: p.author, Title: p.title}, true, nil
}

// LikeState reads, inside tx (a read transaction), whether caller has a
// Like that is not withdrawn of received post id (#1608): first the post
// under the read rule (Authorized), and only when it is readable now the
// caller's own Like of it, by its peer and object URI, through any received
// copy. readable false is the read's own not-found answer, and then no Like
// state is read. Never another user's Like, and never a count.
func (s Service) LikeState(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (liked, readable bool, err error) {
	posts, err := s.Authorized(ctx, tx, caller, &id, 1)
	if err != nil || len(posts) == 0 {
		return false, false, err
	}
	p := posts[0]
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_post_likes
		 WHERE actor_user_ref = $1 AND peer_id = $2 AND object_uri = $3 AND withdrawn_at IS NULL)`,
		caller, p.peerID, p.objectURI).Scan(&liked); err != nil {
		return false, false, fmt.Errorf("receivedposts: like state: %w", err)
	}
	return liked, true, nil
}

// RecordLike records, inside tx, caller's Like of t as likeActivityURI,
// unless caller already has a Like of the same post (the same peer and
// object URI, through any received copy of it) that is not withdrawn: then
// it records nothing and returns false. A concurrent Like of the same post
// by the same caller waits on the active-Like key and then records nothing.
func RecordLike(ctx context.Context, tx pgx.Tx, caller int64, t LikeTarget, likeActivityURI string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO federation_received_post_likes
		 (actor_user_ref, peer_id, object_uri, author_uri, like_activity_uri)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (actor_user_ref, peer_id, object_uri) WHERE withdrawn_at IS NULL DO NOTHING`,
		caller, t.PeerID, t.ObjectURI, t.AuthorURI, likeActivityURI)
	if err != nil {
		return false, fmt.Errorf("receivedposts: record like: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ActiveLike is a caller's Like of a received post that is not withdrawn,
// as it was sent: its activity id and the author it was addressed to.
type ActiveLike struct {
	id              uuid.UUID
	LikeActivityURI string
	AuthorURI       string
}

// LockActiveLike finds, inside tx, caller's Like that is not withdrawn of
// the post received record id is a copy of (by its peer and object URI)
// and locks it FOR UPDATE; ok false when there is none. It needs no grant
// and reads the record whatever its grant's state, so a Like can be
// withdrawn after the share has ended; it never reads or locks another
// user's Like. A concurrent withdrawal of the same Like waits on the row
// lock and then finds none.
func (s Service) LockActiveLike(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (ActiveLike, bool, error) {
	if caller <= 0 {
		return ActiveLike{}, false, nil
	}
	var l ActiveLike
	err := tx.QueryRow(ctx, `SELECT l.id, l.like_activity_uri, l.author_uri
		  FROM federation_received_posts rp
		  JOIN federation_received_post_likes l
		    ON l.peer_id = rp.peer_id AND l.object_uri = rp.object_uri
		 WHERE rp.id = $2 AND l.actor_user_ref = $1 AND l.withdrawn_at IS NULL
		 FOR UPDATE OF l`, caller, id).Scan(&l.id, &l.LikeActivityURI, &l.AuthorURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return ActiveLike{}, false, nil
	}
	if err != nil {
		return ActiveLike{}, false, fmt.Errorf("receivedposts: lock like: %w", err)
	}
	return l, true, nil
}

// OwnLike is one of a caller's Likes of a received post that is not
// withdrawn, as the caller's own list of contributions shows it (#1608,
// ADR 0108): only the Like record's id and when it was recorded, never the
// post, its snapshot, its peer or its author.
type OwnLike struct {
	ID      uuid.UUID
	LikedAt time.Time
}

// OwnLikesAfter is the position after which OwnLikes continues: the
// liked_at and id of the last Like of the previous page.
type OwnLikesAfter struct {
	LikedAt time.Time
	ID      uuid.UUID
}

// OwnLikes lists, inside tx, caller's own Likes of received posts that are
// not withdrawn, newest first by liked_at and then id, at most limit of
// them and only those after after when it is set. It reads the caller's
// Like records alone: no received post, snapshot or grant is read, so a
// Like is listed (and can be withdrawn) after the share has ended or the
// snapshot is gone. Never another user's Like.
func (s Service) OwnLikes(ctx context.Context, tx pgx.Tx, caller int64, after *OwnLikesAfter, limit int) ([]OwnLike, error) {
	if caller <= 0 || limit <= 0 {
		return nil, nil
	}
	var at *time.Time
	atID := uuid.Nil
	if after != nil {
		at, atID = &after.LikedAt, after.ID
	}
	rows, err := tx.Query(ctx, `SELECT id, liked_at FROM federation_received_post_likes
		 WHERE actor_user_ref = $1 AND withdrawn_at IS NULL
		   AND ($2::timestamptz IS NULL OR (liked_at, id) < ($2::timestamptz, $3::uuid))
		 ORDER BY liked_at DESC, id DESC
		 LIMIT $4`, caller, at, atID, limit)
	if err != nil {
		return nil, fmt.Errorf("receivedposts: own likes: %w", err)
	}
	defer rows.Close()
	var out []OwnLike
	for rows.Next() {
		var l OwnLike
		if err := rows.Scan(&l.ID, &l.LikedAt); err != nil {
			return nil, fmt.Errorf("receivedposts: own likes: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedposts: own likes: %w", err)
	}
	return out, nil
}

// LockOwnLike finds, inside tx, caller's Like record likeID when it is not
// withdrawn and locks it FOR UPDATE; ok false when there is none: an
// unknown id, a Like already withdrawn or another user's Like are alike.
// Unlike LockActiveLike it is keyed by the Like record itself, so it reads
// no received post and no grant: it works when the post's snapshot is gone.
// A concurrent withdrawal of the same Like waits on the row lock and then
// finds none.
func (s Service) LockOwnLike(ctx context.Context, tx pgx.Tx, caller int64, likeID uuid.UUID) (ActiveLike, bool, error) {
	if caller <= 0 {
		return ActiveLike{}, false, nil
	}
	var l ActiveLike
	err := tx.QueryRow(ctx, `SELECT id, like_activity_uri, author_uri
		  FROM federation_received_post_likes
		 WHERE id = $2 AND actor_user_ref = $1 AND withdrawn_at IS NULL
		 FOR UPDATE`, caller, likeID).Scan(&l.id, &l.LikeActivityURI, &l.AuthorURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return ActiveLike{}, false, nil
	}
	if err != nil {
		return ActiveLike{}, false, fmt.Errorf("receivedposts: lock own like: %w", err)
	}
	return l, true, nil
}

// WithdrawLike marks l, locked by LockActiveLike or LockOwnLike in tx,
// withdrawn by the Undo undoActivityURI.
func WithdrawLike(ctx context.Context, tx pgx.Tx, l ActiveLike, undoActivityURI string) error {
	tag, err := tx.Exec(ctx, `UPDATE federation_received_post_likes
		   SET withdrawn_at = now(), undo_activity_uri = $2
		 WHERE id = $1 AND withdrawn_at IS NULL`, l.id, undoActivityURI)
	if err != nil {
		return fmt.Errorf("receivedposts: withdraw like: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("receivedposts: withdraw like: the locked Like is gone")
	}
	return nil
}
