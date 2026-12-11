// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// PostSensitivity (#1608): the post tier rule moved here from
// http.objectSensitivity, same SQL and semantics, read through a pool or a
// transaction. Skips without AA_DB_PASSWORD.

package visibility

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func psAsset(t *testing.T, pool *pgxpool.Pool, sensitivity string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(), `INSERT INTO assets (id, title, asset_type, sensitivity)
		 VALUES ($1, 'ps', (SELECT MIN(ref) FROM asset_types), $2)`, id, sensitivity); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, id) })
	return id
}

func psPost(t *testing.T, pool *pgxpool.Pool, cover, thumb *uuid.UUID, members ...uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(), `INSERT INTO posts (id, author_user_ref, title, visibility,
		    cover_asset_id, cover_thumbnail_asset_id) VALUES ($1, 1, 'ps', 'public', $2, $3)`, id, cover, thumb); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM posts WHERE id = $1`, id) })
	for i, m := range members {
		if _, err := pool.Exec(context.Background(), `INSERT INTO post_assets (post_id, asset_id, sort_order) VALUES ($1, $2, $3)`,
			id, m, i); err != nil {
			t.Fatalf("seed member: %v", err)
		}
	}
	return id
}

// TestPostSensitivity_Rule: the strictest tier of the members, the cover
// and the cover thumbnail; none is public; a soft-deleted asset or post
// still counts; a post that does not exist is pgx.ErrNoRows.
func TestPostSensitivity_Rule(t *testing.T) {
	pool := contentPool(t)
	ctx := context.Background()
	pub, team, restricted, embargo := psAsset(t, pool, "public"), psAsset(t, pool, "team"),
		psAsset(t, pool, "restricted"), psAsset(t, pool, "embargo")
	deletedTeam := psAsset(t, pool, "team")
	if _, err := pool.Exec(ctx, `UPDATE assets SET deleted_at = NOW() WHERE id = $1`, deletedTeam); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		post func() uuid.UUID
		want string
	}{
		"no member":            {func() uuid.UUID { return psPost(t, pool, nil, nil) }, "public"},
		"public member":        {func() uuid.UUID { return psPost(t, pool, nil, nil, pub) }, "public"},
		"team member":          {func() uuid.UUID { return psPost(t, pool, nil, nil, pub, team) }, "team"},
		"restricted member":    {func() uuid.UUID { return psPost(t, pool, nil, nil, team, restricted) }, "restricted"},
		"embargo member":       {func() uuid.UUID { return psPost(t, pool, nil, nil, restricted, embargo) }, "embargo"},
		"team cover":           {func() uuid.UUID { return psPost(t, pool, &team, nil, pub) }, "team"},
		"team cover thumbnail": {func() uuid.UUID { return psPost(t, pool, nil, &team, pub) }, "team"},
		"soft-deleted member":  {func() uuid.UUID { return psPost(t, pool, nil, nil, pub, deletedTeam) }, "team"},
		"soft-deleted the post": {func() uuid.UUID {
			id := psPost(t, pool, nil, nil, team)
			if _, err := pool.Exec(ctx, `UPDATE posts SET deleted_at = NOW() WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
			return id
		}, "team"},
	} {
		got, err := PostSensitivity(ctx, pool, tc.post())
		if err != nil || got != tc.want {
			t.Errorf("%s: %q (%v), want %q", name, got, err, tc.want)
		}
	}
	if _, err := PostSensitivity(ctx, pool, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a post that does not exist: %v, want pgx.ErrNoRows", err)
	}
}

// TestPostSensitivity_InsideATransaction: read through a transaction, the
// tier is the one its own uncommitted writes produce (a cover change),
// while the pool still reads the committed tier.
func TestPostSensitivity_InsideATransaction(t *testing.T) {
	pool := contentPool(t)
	ctx := context.Background()
	pub, team := psAsset(t, pool, "public"), psAsset(t, pool, "team")
	id := psPost(t, pool, &pub, nil, pub)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE posts SET cover_asset_id = $2 WHERE id = $1`, id, team); err != nil {
		t.Fatal(err)
	}
	if got, err := PostSensitivity(ctx, tx, id); err != nil || got != "team" {
		t.Fatalf("in the transaction: %q (%v), want team", got, err)
	}
	if got, err := PostSensitivity(ctx, pool, id); err != nil || got != "public" {
		t.Fatalf("through the pool before commit: %q (%v), want public", got, err)
	}
}
