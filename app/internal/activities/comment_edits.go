// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package activities

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// NextCommentEditPublished is the published time of a new Update of a
// comment by its author: now, or one microsecond after that author's
// newest local Update of the comment (object_local_id commentID) when that
// is not earlier (a clock step back, or two edits in one microsecond).
// Edits of one comment are thereby strictly ordered by published, which is
// what a receiver orders them by (spec v1 §7.5.5).
//
// The caller serializes edits of the comment before calling it, in the
// same transaction tx: the local comment edit (social) by its UPDATE of
// the comment row, the edit of a comment on a received post (#1608) by
// locking that comment's Create record.
func NextCommentEditPublished(ctx context.Context, tx pgx.Tx, authorRef int64, commentID string) (time.Time, error) {
	var last pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `SELECT max(published_at) FROM activities
		WHERE source = 'local' AND activity_type = 'Update' AND object_kind = 'comment'
		  AND object_local_id = $1 AND actor_user_ref = $2`, commentID, authorRef).Scan(&last); err != nil {
		return time.Time{}, fmt.Errorf("activities: last comment edit: %w", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if last.Valid && !now.After(last.Time) {
		now = last.Time.UTC().Add(time.Microsecond)
	}
	return now, nil
}
