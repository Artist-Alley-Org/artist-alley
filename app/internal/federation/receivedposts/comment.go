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
