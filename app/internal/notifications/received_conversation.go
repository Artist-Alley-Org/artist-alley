// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package notifications

// The receiver's in-app notice of a received conversation comment (#1608,
// ADR 0108 Audience binding, "Notifications"): a comment or a reply that
// another instance sent under conversation-1 to a grant bound to one local
// user, applied by this receiver. It is written inside the transaction that
// applies the comment's association and records its dedup marker
// (receivedposts), so the notice, the marker and the applied association
// commit or roll back together, under the locks that transaction holds. The
// recipient's preference is read on that same transaction's connection, so
// no second pooled connection is taken while the locks are held.
//
// In-app only: no email job and no digest row in this slice. Nothing the
// peer sent is copied into it: the target is the local received post, the
// actor is none and the payload is empty, so what the notice leads to is
// decided again by the received post's own read rule when it is opened.

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// txPrefsResolver resolves the channels ref wants verb delivered through,
// reading inside tx (in production userprefs.ChannelsInTx): an absent
// preference takes the system default and an explicit empty list is a mute.
type txPrefsResolver func(ctx context.Context, tx pgx.Tx, ref int64, verb string) ([]string, error)

// ReceivedPostCommentInTx writes, inside tx, recipient's in-app notice of a
// received conversation comment on the received post receivedPostID, unless
// recipient's preference for VerbReceivedPostComment leaves out in_app. It
// answers whether a row was written; the caller invalidates the unread
// count (InvalidateUnread) once tx has committed, and never otherwise.
func (w *Writer) ReceivedPostCommentInTx(ctx context.Context, tx pgx.Tx, recipient int64, receivedPostID uuid.UUID) (bool, error) {
	channels := []string{"in_app"}
	if w.txPrefs != nil {
		var err error
		if channels, err = w.txPrefs(ctx, tx, recipient, VerbReceivedPostComment); err != nil {
			return false, err
		}
	}
	if !containsString(channels, "in_app") {
		return false, nil
	}
	if _, err := New(tx).InsertNotification(ctx, InsertNotificationParams{
		RecipientUserRef: recipient,
		Verb:             VerbReceivedPostComment,
		TargetKind:       stringPtrOrNil("received_post"),
		TargetID:         stringPtrOrNil(receivedPostID.String()),
		Payload:          []byte("{}"),
	}); err != nil {
		return false, err
	}
	return true, nil
}
