// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 (spec v1 §16.8): the Update an author's edit records captures the
// post revision conversation-1 sends, in the edit's own transaction, from
// the row its UPDATE returned, and only for the author's own published,
// public post whose tier, read in that transaction, is public. Every
// other edit records the Update it always did, with no capture, and so
// stays local (federation.Federated). Real handler, real Postgres. Skips
// without AA_DB_PASSWORD.

package posts

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

const prBase = "https://test.example"

// prUser is a real user row, so the activity's actor URI names a user.
func prUser(t *testing.T, pool *pgxpool.Pool, caps ...string) (*auth.Identity, string) {
	t.Helper()
	name := "pr-" + uuid.NewString()[:8]
	var ref int64
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Post Revision', 1) RETURNING ref`, name).Scan(&ref); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref = $1`, ref)
		_, _ = pool.Exec(c, `DELETE FROM posts WHERE author_user_ref = $1`, ref)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, ref)
	})
	return &auth.Identity{UserRef: ref, Username: name, AuthMethod: "session",
		Capabilities: append([]string{CapPostsPublish}, caps...)}, prBase + "/users/" + name
}

// prPost is a published post of author at visibility, with members.
func prPost(t *testing.T, pool *pgxpool.Pool, author int64, visibility string, members ...uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO posts (id, author_user_ref, title, description, visibility, posted_at)
		 VALUES ($1, $2, 'Harbour', 'First pass.', $3, NOW() - INTERVAL '1 hour')`, id, author, visibility); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	for i, m := range members {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO post_assets (post_id, asset_id, sort_order) VALUES ($1, $2, $3)`, id, m, i); err != nil {
			t.Fatalf("seed member: %v", err)
		}
	}
	return id
}

func prPatch(t *testing.T, h *Handler, who *auth.Identity, id uuid.UUID, body openapi.PostUpdate) {
	t.Helper()
	resp, err := h.UpdatePost(auth.WithIdentity(context.Background(), who), openapi.UpdatePostRequestObject{
		Id: openapi_types.UUID(id), Body: &body,
	})
	if err != nil {
		t.Fatalf("UpdatePost: %v", err)
	}
	if _, ok := resp.(openapi.UpdatePost200JSONResponse); !ok {
		t.Fatalf("UpdatePost: %T, want 200", resp)
	}
}

// prLastUpdate is the newest Update the post's edits recorded: its actor
// and its stored payload.
func prLastUpdate(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) (string, []byte) {
	t.Helper()
	var actor string
	var payload []byte
	if err := pool.QueryRow(context.Background(), `SELECT actor_uri, payload FROM activities
		 WHERE activity_type = 'Update' AND object_kind = 'post' AND object_local_id = $1
		 ORDER BY created_at DESC, id DESC LIMIT 1`, id.String()).Scan(&actor, &payload); err != nil {
		t.Fatalf("read the Update: %v", err)
	}
	return actor, payload
}

func prNoCapture(t *testing.T, what string, payload []byte) {
	t.Helper()
	var local map[string]json.RawMessage
	if err := json.Unmarshal(payload, &local); err != nil {
		t.Fatalf("%s: payload %s: %v", what, payload, err)
	}
	if _, ok := local[federation.PostRevisionCaptureKey]; ok {
		t.Fatalf("%s: the Update holds a revision capture: %s", what, payload)
	}
	if federation.Federated(federation.ActivityUpdate, "post", payload) {
		t.Fatalf("%s: an Update without a capture is federated", what)
	}
	for _, k := range []string{"object_type", "title", "visibility"} {
		if _, ok := local[k]; !ok {
			t.Fatalf("%s: the local record lost %s: %s", what, k, payload)
		}
	}
}

func strp(s string) *string { return &s }

// TestPostRevisionCapture_AuthorEditOfPublicPost: the capture is the row
// the edit's UPDATE returned, attributed to the editing author and naming
// the post, with comments disabled carried as false; a later edit records
// its own capture and leaves the earlier one as it was.
func TestPostRevisionCapture_AuthorEditOfPublicPost(t *testing.T) {
	h := wireWriteHandler(t)
	author, actorURI := prUser(t, h.Pool)
	member := seedPreviewAssetOwned(t, h.Pool, "public", false, author.UserRef)
	id := prPost(t, h.Pool, author.UserRef, "public", member)

	prPatch(t, h, author, id, openapi.PostUpdate{Title: strp("Harbour at night"), Description: strp("Second pass."),
		CommentsEnabled: boolp(false)})
	actor, payload := prLastUpdate(t, h.Pool, id)
	raw, snap, ok := federation.PostRevisionCapture(payload)
	if !ok {
		t.Fatalf("the author's edit recorded no valid capture: %s", payload)
	}
	var title, description string
	var comments bool
	var posted, updated time.Time
	if err := h.Pool.QueryRow(context.Background(), `SELECT title, description, comments_enabled, posted_at, updated_at
		 FROM posts WHERE id = $1`, id).Scan(&title, &description, &comments, &posted, &updated); err != nil {
		t.Fatal(err)
	}
	want := federation.PostSnapshot{
		ID: prBase + "/posts/" + id.String(), AttributedTo: actorURI,
		Published: posted.UTC().Format(time.RFC3339Nano), Updated: updated.UTC().Format(time.RFC3339Nano),
		Title: title, Description: description, Sensitivity: "public", CommentsEnabled: comments,
	}
	if snap != want || title != "Harbour at night" || comments {
		t.Fatalf("capture %+v\nwant     %+v", snap, want)
	}
	if actor != actorURI {
		t.Fatalf("the Update's actor %q, want the author %q", actor, actorURI)
	}
	if !federation.Federated(federation.ActivityUpdate, "post", payload) {
		t.Fatal("a captured revision is not federated")
	}
	if wire, err := federation.WireMembers(federation.ActivityUpdate, "post", payload,
		func(string) bool { return true }); err == nil {
		t.Fatalf("the stored record projected by itself: %v", wire)
	}

	// A later edit records its own capture; the first is unchanged.
	prPatch(t, h, author, id, openapi.PostUpdate{Title: strp("Harbour, final")})
	_, later := prLastUpdate(t, h.Pool, id)
	if _, s2, ok := federation.PostRevisionCapture(later); !ok || s2.Title != "Harbour, final" || s2.CommentsEnabled {
		t.Fatalf("the later edit's capture %+v (%v)", s2, ok)
	}
	var first []byte
	if err := h.Pool.QueryRow(context.Background(), `SELECT payload->'`+federation.PostRevisionCaptureKey+`' FROM activities
		 WHERE activity_type = 'Update' AND object_local_id = $1 ORDER BY created_at, id LIMIT 1`, id.String()).Scan(&first); err != nil {
		t.Fatal(err)
	}
	var stored, recorded federation.PostSnapshot
	if json.Unmarshal(first, &stored) != nil || json.Unmarshal(raw, &recorded) != nil || stored != recorded || stored != want {
		t.Fatalf("the first capture changed: %s, was %s", first, raw)
	}
}

// TestPostRevisionCapture_OnlyTheAuthorsPublicPost: an admin's edit of
// another user's post, and the author's edit of a post that is not
// public, record the same local Update as before, with no capture.
func TestPostRevisionCapture_OnlyTheAuthorsPublicPost(t *testing.T) {
	h := wireWriteHandler(t)
	author, _ := prUser(t, h.Pool)
	admin, _ := prUser(t, h.Pool, CapPostsAdmin)

	public := prPost(t, h.Pool, author.UserRef, "public")
	prPatch(t, h, admin, public, openapi.PostUpdate{Title: strp("Edited by an admin")})
	prNoCapture(t, "admin edit", func() []byte { _, p := prLastUpdate(t, h.Pool, public); return p }())

	for _, vis := range []string{"explicit-share", "private", "followers", "org-only"} {
		id := prPost(t, h.Pool, author.UserRef, vis)
		prPatch(t, h, author, id, openapi.PostUpdate{Title: strp("Edited " + vis)})
		_, payload := prLastUpdate(t, h.Pool, id)
		prNoCapture(t, vis+" post", payload)
	}
}

// TestPostRevisionCapture_TierReadInTheEditTransaction: the tier is the
// one the edit's own UPDATE produced. A PATCH that puts a team asset on
// the cover of a public post captures nothing; lowering that asset later
// does not create a capture for that Update. A PATCH that replaces a team
// cover with a public one captures, although the committed state before
// the edit was team.
func TestPostRevisionCapture_TierReadInTheEditTransaction(t *testing.T) {
	h := wireWriteHandler(t)
	author, _ := prUser(t, h.Pool)
	public := seedPreviewAssetOwned(t, h.Pool, "public", false, author.UserRef)
	team := seedPreviewAssetOwned(t, h.Pool, "team", false, author.UserRef)

	id := prPost(t, h.Pool, author.UserRef, "public", public)
	teamCover := openapi_types.UUID(team)
	prPatch(t, h, author, id, openapi.PostUpdate{Title: strp("Under a team cover"), CoverAssetId: &teamCover})
	_, saved := prLastUpdate(t, h.Pool, id)
	prNoCapture(t, "edit that set a team cover", saved)
	// The tier becomes public after the edit: the recorded Update still
	// holds no capture, so nothing the edit wrote can be sent.
	if _, err := h.Pool.Exec(context.Background(), `UPDATE assets SET sensitivity = 'public' WHERE id = $1`, team); err != nil {
		t.Fatal(err)
	}
	_, after := prLastUpdate(t, h.Pool, id)
	if string(after) != string(saved) {
		t.Fatalf("the saved Update changed after the tier change: %s, was %s", after, saved)
	}
	prNoCapture(t, "the same Update after the tier became public", after)

	// The other direction, in one PATCH: team cover replaced by a public
	// one. Only a read inside the transaction sees the new cover.
	team2 := seedPreviewAssetOwned(t, h.Pool, "team", false, author.UserRef)
	id2 := prPost(t, h.Pool, author.UserRef, "public", public)
	if _, err := h.Pool.Exec(context.Background(), `UPDATE posts SET cover_asset_id = $2 WHERE id = $1`, id2, team2); err != nil {
		t.Fatal(err)
	}
	publicCover := openapi_types.UUID(public)
	prPatch(t, h, author, id2, openapi.PostUpdate{Title: strp("Public cover now"), CoverAssetId: &publicCover})
	_, payload := prLastUpdate(t, h.Pool, id2)
	if _, snap, ok := federation.PostRevisionCapture(payload); !ok || snap.Title != "Public cover now" {
		t.Fatalf("the edit that left the post public tier recorded no capture: %s", payload)
	}
}
