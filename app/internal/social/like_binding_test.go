// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a local Like of a local post is recorded only for the like row
// its request inserted, bound to that row by its id (like_id), and an
// Unlike names exactly the Like recorded with the row it removes, read in
// the same transaction. Real handler, real Postgres (setupActivitiesFixture).

package social_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// likedPost is a post by another user that the fixture's user may like.
func (f *activitiesFixture) likedPost(t *testing.T) uuid.UUID {
	t.Helper()
	var author int64
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Author', 1) RETURNING ref`,
		"like-author-"+randHex(t, 6)).Scan(&author); err != nil {
		t.Fatal(err)
	}
	post := uuid.New()
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO posts (id, author_user_ref, title, description, visibility) VALUES ($1, $2, 'Liked', '', 'org-only')`,
		post, author); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM activities WHERE object_local_id = $1 OR payload ->> 'target_post_id' = $1`, post.String())
		_, _ = f.pool.Exec(c, `DELETE FROM likes WHERE target_id = $1`, post)
		_, _ = f.pool.Exec(c, `DELETE FROM posts WHERE id = $1`, post)
		_, _ = f.pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, author)
	})
	return post
}

func (f *activitiesFixture) like(t *testing.T, post uuid.UUID) {
	t.Helper()
	resp, err := f.social.LikePost(f.withIdentity(f.ctx), openapi.LikePostRequestObject{Id: openapi_types.UUID(post)})
	if _, ok := resp.(openapi.LikePost204Response); err != nil || !ok {
		t.Fatalf("LikePost: %T %v", resp, err)
	}
}

func (f *activitiesFixture) unlike(t *testing.T, post uuid.UUID) {
	t.Helper()
	resp, err := f.social.UnlikePost(f.withIdentity(f.ctx), openapi.UnlikePostRequestObject{Id: openapi_types.UUID(post)})
	if _, ok := resp.(openapi.UnlikePost204Response); err != nil || !ok {
		t.Fatalf("UnlikePost: %T %v", resp, err)
	}
}

// likes is every Like activity by the fixture's user of post, oldest first:
// its id and the like row it is bound to.
func (f *activitiesFixture) likes(t *testing.T, post uuid.UUID) [][2]string {
	t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT activity_uri, COALESCE(payload ->> 'like_id', '') FROM activities
		 WHERE actor_user_ref = $1 AND activity_type = 'Like' AND object_local_id = $2 ORDER BY published_at, id`,
		f.userRef, post.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var a [2]string
		if err := rows.Scan(&a[0], &a[1]); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

// undos is the object of every Undo by the fixture's user of a Like of
// post, oldest first ("" for an Undo that names none).
func (f *activitiesFixture) undos(t *testing.T, post uuid.UUID) []string {
	t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT COALESCE(object_uri, '') FROM activities
		 WHERE actor_user_ref = $1 AND activity_type = 'Undo' AND payload ->> 'target_post_id' = $2 ORDER BY published_at, id`,
		f.userRef, post.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (f *activitiesFixture) likeRow(t *testing.T, post uuid.UUID) string {
	t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(f.ctx, `SELECT id FROM likes WHERE target_kind = 'post' AND target_id = $1 AND user_ref = $2`,
		post, f.userRef).Scan(&id); err != nil {
		t.Fatalf("like row: %v", err)
	}
	return id.String()
}

// A repeated like records no second Like: one like row, one Like activity,
// bound to that row. Each Unlike names exactly the Like recorded with the
// row it removes, never an earlier one: like, unlike, like, unlike gives
// two Likes and two Undos, each Undo naming its own Like.
func TestLikePost_RecordsOneLikeBoundToItsRow(t *testing.T) {
	fx := setupActivitiesFixture(t)
	post := fx.likedPost(t)
	fx.like(t, post)
	first := fx.likeRow(t, post)
	fx.like(t, post)
	likes := fx.likes(t, post)
	if len(likes) != 1 || likes[0][1] != first {
		t.Fatalf("after two like requests: %v; want one Like bound to %s", likes, first)
	}
	var n int
	if err := fx.pool.QueryRow(fx.ctx, `SELECT like_count FROM posts WHERE id = $1`, pgtype.UUID{Bytes: post, Valid: true}).Scan(&n); err != nil || n != 1 {
		t.Fatalf("like_count %d (%v); want 1", n, err)
	}
	fx.unlike(t, post)
	fx.like(t, post)
	second := fx.likeRow(t, post)
	fx.unlike(t, post)
	likes = fx.likes(t, post)
	if len(likes) != 2 || likes[1][1] != second || second == first {
		t.Fatalf("Likes %v; want a second Like bound to the new row %s", likes, second)
	}
	if undos := fx.undos(t, post); len(undos) != 2 || undos[0] != likes[0][0] || undos[1] != likes[1][0] {
		t.Fatalf("Undos %v; want %s then %s", undos, likes[0][0], likes[1][0])
	}
}

// A like that predates the binding (a likes row with no Like recorded for
// it) is removed by an Unlike that names no Like: never another Like of
// the same post by the same user.
func TestUnlikePost_LikeWithoutItsLikeNamesNone(t *testing.T) {
	fx := setupActivitiesFixture(t)
	post := fx.likedPost(t)
	fx.like(t, post)
	fx.unlike(t, post)
	// The legacy like: a row written with no Like recorded for it.
	if _, err := fx.pool.Exec(fx.ctx, `INSERT INTO likes (target_kind, target_id, user_ref) VALUES ('post', $1, $2)`, post, fx.userRef); err != nil {
		t.Fatal(err)
	}
	fx.unlike(t, post)
	likes := fx.likes(t, post)
	undos := fx.undos(t, post)
	if len(likes) != 1 || len(undos) != 2 || undos[0] != likes[0][0] || undos[1] != "" {
		t.Fatalf("Likes %v, Undos %v; want the legacy Unlike to name no Like", likes, undos)
	}
}

// Concurrent like requests insert one like row and record exactly one
// Like, bound to it.
func TestLikePost_ConcurrentRequestsRecordOneLike(t *testing.T) {
	fx := setupActivitiesFixture(t)
	post := fx.likedPost(t)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := fx.social.LikePost(fx.withIdentity(fx.ctx), openapi.LikePostRequestObject{Id: openapi_types.UUID(post)})
			if _, ok := resp.(openapi.LikePost204Response); err == nil && !ok {
				err = errUnexpected(resp)
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	row := fx.likeRow(t, post)
	if likes := fx.likes(t, post); len(likes) != 1 || likes[0][1] != row {
		t.Fatalf("Likes %v; want exactly one, bound to %s", likes, row)
	}
}

// Concurrent like requests on the production stack sharing a pool of
// four connections (as on a small hosted runner) all complete well
// inside an explicit deadline, with exactly one like row, one Like
// bound to it and one like notification for the post's author: the
// winning request never waits for a second connection (the cache
// NOTIFY) while its transaction holds the row the other requests,
// holding the remaining connections, wait on.
func TestLikePost_ConcurrentRequestsOnAFourConnectionPool(t *testing.T) {
	fx := setupActivitiesFixture(t, 4)
	if got := fx.pool.Config().MaxConns; got != 4 {
		t.Fatalf("pool MaxConns %d; want 4", got)
	}
	post := fx.likedPost(t)
	var author int64
	if err := fx.pool.QueryRow(fx.ctx, `SELECT author_user_ref FROM posts WHERE id = $1`, post).Scan(&author); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(fx.withIdentity(fx.ctx), 30*time.Second)
	defer cancel()
	errs := make([]error, 8)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := fx.social.LikePost(ctx, openapi.LikePostRequestObject{Id: openapi_types.UUID(post)})
			if _, ok := resp.(openapi.LikePost204Response); err == nil && !ok {
				err = errUnexpected(resp)
			}
			errs[i] = err
		}(i)
	}
	go func() { wg.Wait(); close(done) }()
	start := time.Now()
	select {
	case <-done:
	case <-time.After(40 * time.Second):
		t.Fatal("concurrent like requests on a four-connection pool did not finish within 40s")
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("concurrent like requests took %s on a four-connection pool", d)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	row := fx.likeRow(t, post)
	if likes := fx.likes(t, post); len(likes) != 1 || likes[0][1] != row {
		t.Fatalf("Likes %v; want exactly one, bound to %s", likes, row)
	}
	var notified int
	if err := fx.pool.QueryRow(fx.ctx, `SELECT count(*) FROM notifications
		 WHERE recipient_user_ref = $1 AND actor_user_ref = $2 AND verb = 'like_on_my_post' AND target_id = $3`,
		author, fx.userRef, post.String()).Scan(&notified); err != nil || notified != 1 {
		t.Fatalf("like notifications to the author: %d (%v); want 1", notified, err)
	}
}

type unexpectedResponse struct{ resp any }

func (e unexpectedResponse) Error() string { return "unexpected response" }

func errUnexpected(resp any) error { return unexpectedResponse{resp} }
