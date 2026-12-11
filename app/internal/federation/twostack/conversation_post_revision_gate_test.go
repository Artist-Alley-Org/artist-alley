// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, conversation-1 (spec v1 §16.8, ADR 0108): a post revision from
// the author's edit on A to B's received-post read, on two production
// servers.
//
// TestTwoStack_ConversationPostRevision: A's author creates a public,
// published post through A's real API and grants it to B peer-wide at
// view scope through A's admin share API; B holds the bootstrap snapshot.
// The author then edits the post through A's real PATCH /posts/{id}: A
// records the Update with its captured snapshot in the edit's
// transaction, A's outbox sends it to B under the view grant's aa:Share
// (aa:post and aa:audience, no object_type and nothing of A's local
// record), and B's signed-in user reads the new title and description
// through B's received-post API. A second edit turns comments off; B
// reads commentsEnabled false. The first revision's capture on A is
// unchanged by the second edit. An edit made after the post was made
// private captures nothing and is sent nowhere; B keeps the last public
// revision.
//
// Test-only, labelled where installed: TEST-ONLY ADVERTISEMENT of
// conversation-1, before the real handshake. Production does not
// advertise it.
package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

type revisedPost struct {
	ID              uuid.UUID `json:"id"`
	Title           string    `json:"title"`
	Description     string    `json:"description"`
	CommentsEnabled bool      `json:"comments_enabled"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func revisedOnB(t *testing.T, c *cluster, id uuid.UUID) revisedPost {
	t.Helper()
	var out struct {
		Post revisedPost `json:"post"`
	}
	if st := c.api(c.b, http.MethodGet, "/federation/received-posts/"+id.String(), nil, &out); st != http.StatusOK {
		t.Fatalf("detail on B: %d", st)
	}
	return out.Post
}

// revisePostOnA edits the post through A's real PATCH as its author and returns
// the Update the edit recorded.
func revisePostOnA(t *testing.T, c *cluster, post uuid.UUID, body map[string]any) string {
	t.Helper()
	if st := c.api(c.a, http.MethodPatch, "/posts/"+post.String(), body, nil); st != http.StatusOK {
		t.Fatalf("PATCH post: %d", st)
	}
	var uri string
	if err := c.a.pool.QueryRow(context.Background(), `SELECT activity_uri FROM activities
		 WHERE activity_type = 'Update' AND object_kind = 'post' AND object_local_id = $1
		 ORDER BY created_at DESC, id DESC LIMIT 1`, post.String()).Scan(&uri); err != nil {
		t.Fatal(err)
	}
	return uri
}

func TestTwoStack_ConversationPostRevision(t *testing.T) {
	// TEST-ONLY ADVERTISEMENT of conversation-1, before the handshake.
	prev := append(peer.CapabilitySet(nil), peer.KnownCapabilities...)
	peer.KnownCapabilities = append(peer.KnownCapabilities, peer.PeerCapability(federation.ProfileConversation1))
	t.Cleanup(func() { peer.KnownCapabilities = prev })
	c := newCluster(t)
	ctx := context.Background()
	for _, side := range []struct{ in, other *instance }{{c.a, c.b}, {c.b, c.a}} {
		caps := c.capabilities(side.in, side.other)
		if !slices.Contains(caps, federation.ProfileConversation1) || !slices.Contains(caps, federation.ProfileShareLifecycle1) {
			t.Fatalf("%s did not negotiate conversation-1 and share-lifecycle-1 with %s: %v", side.in.name, side.other.name, caps)
		}
	}
	peerBonA, peerAonB := c.peerID(c.a, c.b), c.peerID(c.b, c.a)
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	post := publicPostOnA(t, c)
	postURI := c.a.url + "/posts/" + post.String()
	shareID := shareOnA(t, c, post, peerBonA, "view")
	var shareActivity string
	if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1`, shareID).Scan(&shareActivity); err != nil {
		t.Fatal(err)
	}
	outboxOnA(t, c, shareActivity, "sent")
	var received uuid.UUID
	eventually(t, "B holds the bootstrap snapshot", func() bool {
		items := listOnB(t, c)
		if len(items) == 1 && items[0].Title == "Harbour at dusk" {
			received = items[0].ID
			return true
		}
		return false
	})

	var rev1 string
	t.Run("the author's edit is sent under the view grant and read on B", func(t *testing.T) {
		rev1 = revisePostOnA(t, c, post, map[string]any{"title": "Harbour at night", "description": "Second pass."})
		outboxOnA(t, c, rev1, "sent")
		eventually(t, "B reads the revision", func() bool {
			p := revisedOnB(t, c, received)
			return p.Title == "Harbour at night" && p.Description == "Second pass." && p.CommentsEnabled
		})
		var env []byte
		if err := c.b.pool.QueryRow(ctx, `SELECT envelope_json FROM federation_inbox WHERE activity_uri = $1`, rev1).Scan(&env); err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(env, &m); err != nil {
			t.Fatal(err)
		}
		var audience, object, published string
		_ = json.Unmarshal(m[federation.MemberAudience], &audience)
		_ = json.Unmarshal(m["object"], &object)
		_ = json.Unmarshal(m["published"], &published)
		if audience != shareActivity || object != postURI {
			t.Fatalf("aa:audience %q object %q, want %q %q", audience, object, shareActivity, postURI)
		}
		for _, k := range []string{federation.MemberObjectType, federation.PostRevisionCaptureKey, "title", "visibility"} {
			if _, ok := m[k]; ok {
				t.Fatalf("the revision carries %s: %s", k, env)
			}
		}
		var snap federation.PostSnapshot
		if err := json.Unmarshal(m[federation.MemberPost], &snap); err != nil || snap.Title != "Harbour at night" || snap.ID != postURI {
			t.Fatalf("aa:post %s (%v)", m[federation.MemberPost], err)
		}
		// The envelope's published time is the activity's own.
		var at time.Time
		if err := c.a.pool.QueryRow(ctx, `SELECT published_at FROM activities WHERE activity_uri = $1`, rev1).Scan(&at); err != nil {
			t.Fatal(err)
		}
		if p, err := time.Parse(time.RFC3339Nano, published); err != nil || !p.Equal(at) {
			t.Fatalf("published %q (%v), the activity's %v", published, err, at)
		}
		var version string
		if err := c.b.pool.QueryRow(ctx, `SELECT version_activity_uri FROM federation_received_posts WHERE id = $1`, received).Scan(&version); err != nil || version != rev1 {
			t.Fatalf("B's version %q (%v), want %s", version, err, rev1)
		}
	})

	t.Run("turning comments off is sent as commentsEnabled false", func(t *testing.T) {
		before := revisedOnB(t, c, received)
		rev2 := revisePostOnA(t, c, post, map[string]any{"comments_enabled": false})
		outboxOnA(t, c, rev2, "sent")
		eventually(t, "B reads comments off", func() bool {
			p := revisedOnB(t, c, received)
			return !p.CommentsEnabled && p.Title == "Harbour at night" && p.UpdatedAt.After(before.UpdatedAt)
		})
		// The first revision's capture is unchanged by the second edit.
		var title string
		var comments bool
		if err := c.a.pool.QueryRow(ctx, `SELECT payload->'`+federation.PostRevisionCaptureKey+`'->>'title',
			       (payload->'`+federation.PostRevisionCaptureKey+`'->>'commentsEnabled')::boolean
			  FROM activities WHERE activity_uri = $1`, rev1).Scan(&title, &comments); err != nil || title != "Harbour at night" || !comments {
			t.Fatalf("the first capture now %q %v (%v)", title, comments, err)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_received_posts WHERE peer_id = $1`, peerAonB); n != 1 {
			t.Fatalf("B holds %d received posts, want the one record revised in place", n)
		}
	})

	t.Run("an edit after the post was made private is sent nowhere", func(t *testing.T) {
		private := revisePostOnA(t, c, post, map[string]any{"visibility": "private"})
		hidden := revisePostOnA(t, c, post, map[string]any{"title": "Not for B"})
		for _, a := range []string{private, hidden} {
			var captured bool
			if err := c.a.pool.QueryRow(ctx, `SELECT payload ? $2 FROM activities WHERE activity_uri = $1`, a,
				federation.PostRevisionCaptureKey).Scan(&captured); err != nil || captured {
				t.Fatalf("%s holds a capture (%v)", a, err)
			}
		}
		// Both are acknowledged by A's dispatcher with nothing queued.
		eventually(t, "A's dispatcher handles both edits", func() bool {
			return c.countRows(c.a, `SELECT count(*) FROM federation_dispatch_work w JOIN activities a ON a.id = w.activity_id
				 WHERE a.activity_uri IN ($1, $2)`, private, hidden) == 0
		})
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			 WHERE a.activity_uri IN ($1, $2)`, private, hidden); n != 0 {
			t.Fatalf("%d outbox rows for edits of a private post", n)
		}
		if p := revisedOnB(t, c, received); p.Title != "Harbour at night" || p.CommentsEnabled {
			t.Fatalf("B now reads %+v", p)
		}
	})
}
