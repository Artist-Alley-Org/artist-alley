// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package visibility

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PostSensitivitySQL is the post's sensitivity tier (ADR 0020) as a
// scalar subquery over the post whose id is the SQL expression postID (a
// column such as "p.id", or a placeholder). PostSensitivity runs it, and a
// caller that decides many posts in one statement (the sharing policy
// coverage predicate, #1792) embeds it, so the tier has one definition.
//
// The tier is the strictest of the post's post_assets members, its cover
// and its cover thumbnail (embargo > restricted > team > public). A post with none is
// public. An attached id with no assets row counts as restricted, so a
// dangling reference never lowers the tier. A soft-deleted post or asset
// still counts: the tier of something already shared does not drop
// because it was deleted. A post that does not exist has no tier (NULL).
func PostSensitivitySQL(postID string) string {
	return `(
	SELECT CASE MAX(
	         CASE
	           WHEN tm.asset_id IS NULL THEN 1
	           WHEN ta.id IS NULL THEN 3
	           WHEN ta.sensitivity = 'public' THEN 1
	           WHEN ta.sensitivity = 'team' THEN 2
	           WHEN ta.sensitivity = 'embargo' THEN 4
	           ELSE 3
	         END)
	         WHEN 4 THEN 'embargo'
	         WHEN 3 THEN 'restricted'
	         WHEN 2 THEN 'team'
	         ELSE 'public'
	       END
	  FROM posts tp
	  LEFT JOIN LATERAL (
	         SELECT tpa.asset_id FROM post_assets tpa WHERE tpa.post_id = tp.id
	         UNION SELECT tp.cover_asset_id WHERE tp.cover_asset_id IS NOT NULL
	         UNION SELECT tp.cover_thumbnail_asset_id WHERE tp.cover_thumbnail_asset_id IS NOT NULL
	       ) tm ON TRUE
	  LEFT JOIN assets ta ON ta.id = tm.asset_id
	 WHERE tp.id = ` + postID + `
	 GROUP BY tp.id)`
}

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
	var tier *string
	if err := q.QueryRow(ctx, `SELECT `+PostSensitivitySQL("$1")+` FROM posts WHERE id = $1`, postID).Scan(&tier); err != nil {
		return "", err
	}
	if tier == nil {
		return "", pgx.ErrNoRows
	}
	return *tier, nil
}
