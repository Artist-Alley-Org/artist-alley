// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package visibility

import (
	"context"

	"github.com/google/uuid"
)

// postSensitivitySQL is the post's sensitivity tier (ADR 0020): the
// strictest tier of its post_assets members, its cover and its cover
// thumbnail (embargo > restricted > team > public). A post with none is
// public. An attached id with no assets row counts as restricted, so a
// dangling reference never lowers the tier. A soft-deleted post or asset
// still counts: the tier of something already shared does not drop
// because it was deleted.
const postSensitivitySQL = `
	SELECT CASE MAX(
	         CASE
	           WHEN m.asset_id IS NULL THEN 1
	           WHEN a.id IS NULL THEN 3
	           WHEN a.sensitivity = 'public' THEN 1
	           WHEN a.sensitivity = 'team' THEN 2
	           WHEN a.sensitivity = 'embargo' THEN 4
	           ELSE 3
	         END)
	         WHEN 4 THEN 'embargo'
	         WHEN 3 THEN 'restricted'
	         WHEN 2 THEN 'team'
	         ELSE 'public'
	       END
	  FROM posts p
	  LEFT JOIN LATERAL (
	         SELECT pa.asset_id FROM post_assets pa WHERE pa.post_id = p.id
	         UNION SELECT p.cover_asset_id WHERE p.cover_asset_id IS NOT NULL
	         UNION SELECT p.cover_thumbnail_asset_id WHERE p.cover_thumbnail_asset_id IS NOT NULL
	       ) m ON TRUE
	  LEFT JOIN assets a ON a.id = m.asset_id
	 WHERE p.id = $1
	 GROUP BY p.id`

// PostSensitivity is the one home of a post's sensitivity tier, read
// through q: a pool, or a transaction, which then sees its own
// uncommitted writes (#1608: a post edit reads the tier its own UPDATE
// produced, a cover change included). The federation outbox, the
// delivery worker and the inbox read it through the pool
// (http.objectSensitivity).
//
// The error is the query's own, unwrapped: pgx.ErrNoRows when the post
// does not exist.
func PostSensitivity(ctx context.Context, q Pool, postID uuid.UUID) (string, error) {
	var tier string
	if err := q.QueryRow(ctx, postSensitivitySQL, postID).Scan(&tier); err != nil {
		return "", err
	}
	return tier, nil
}
