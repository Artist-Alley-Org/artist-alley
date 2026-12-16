// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

// The receiver's in-app notice of a received conversation comment (#1608,
// ADR 0108 Audience binding, "Notifications"): "keyed by activity and local
// user, so a second association never notifies a user twice. A user is
// notified only while they can read the activity."
//
// This slice notifies only the user of a grant bound to one user (a named
// grant), the one recipient the delivery itself names: a comment or a reply
// sealed to that user and applied under that grant. A peer-wide grant names
// no recipient and notifies nobody here (who to notify for one is an open
// product decision, and no local account is enumerated). Likes, their Undo,
// edits, retractions and post snapshots notify nobody on the receiver.

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// ConversationNotifier writes the received conversation notice inside the
// apply transaction and invalidates the recipient's unread count after it
// committed. *notifications.Writer implements it.
type ConversationNotifier interface {
	ReceivedPostCommentInTx(ctx context.Context, tx pgx.Tx, recipient int64, receivedPostID uuid.UUID) (bool, error)
	InvalidateUnread(ctx context.Context, recipient int64)
}

// notifyNamedComment decides, inside tx and after the association of the
// logical comment commentID with the received post postID of grant g was
// inserted by this transaction, whether g's user is notified, and records
// it. It answers that user when a notice row was written (for the unread
// count after the commit), else 0.
//
// Nothing is done unless a notifier is wired, g is bound to one local user,
// and the association is not already deleted (deletedBy: a retraction that
// arrived first, which shows nothing). That user is then notified only when
// they can read the comment at this decision: g, the exact grant
// (peerID, grant) this association was bound to and that this transaction
// holds FOR SHARE since lockGrant, is live, at comment scope and still bound
// to that user, with its expiry judged again here by clock_timestamp() read
// now (lockGrant's reading and SQL now() can both predate this point,
// since the apply may have waited on the activity's lock after lockGrant);
// and the received post's own read rule (Authorized, the same one the read
// API uses) shows that user the post's conversation through exactly this
// association: the peer enabled and connected, the snapshot public and not
// retracted, and the grant chain live and still at comment scope. No other
// grant, user, successor or peer-wide visibility stands in for g here.
//
// The marker (00133, one per logical comment and user) is inserted first,
// also when the user muted the notice; a marker already present means the
// user was considered for this comment before, under this or another grant
// or delivery, and nothing more is written. The notice row itself is
// written by the notifier in tx, so the association, the marker and the
// notice commit or roll back together.
func (s Service) notifyNamedComment(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, grant string, g grantRow, commentID, postID uuid.UUID, deletedBy *string) (int64, error) {
	if s.Notifier == nil || g.recipient == nil || g.target == nil || *g.recipient <= 0 || deletedBy != nil {
		return 0, nil
	}
	if !g.live || !g.scope.Covers(federation.ShareScopeComment) {
		return 0, nil
	}
	user := *g.recipient
	// The exact grant at this decision, by the database's current clock:
	// its row is held FOR SHARE by this transaction, so only time can have
	// ended it since lockGrant.
	var liveNow bool
	if err := tx.QueryRow(ctx, `SELECT state = 'live' AND (expires_at IS NULL OR expires_at > clock_timestamp())
		   AND scope IN ('comment', 'annotate', 'remix') AND recipient_user_ref IS NOT DISTINCT FROM $3
		 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`, peerID, grant, user).Scan(&liveNow); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("receivedposts: notice grant: %w", err)
	}
	if !liveNow {
		return 0, nil
	}
	readable, err := s.Authorized(ctx, tx, user, &postID, 1)
	if err != nil {
		return 0, fmt.Errorf("receivedposts: notice eligibility: %w", err)
	}
	if len(readable) != 1 || readable[0].id != postID || !readable[0].conversation || !readable[0].named {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO federation_received_conversation_notifications (comment_id, user_ref)
		 VALUES ($1, $2) ON CONFLICT (comment_id, user_ref) DO NOTHING`, commentID, user)
	if err != nil {
		return 0, fmt.Errorf("receivedposts: notice marker: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, nil
	}
	wrote, err := s.Notifier.ReceivedPostCommentInTx(ctx, tx, user, postID)
	if err != nil {
		return 0, fmt.Errorf("receivedposts: notice: %w", err)
	}
	if !wrote {
		return 0, nil
	}
	return user, nil
}
