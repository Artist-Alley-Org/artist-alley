// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (ADR 0108), the named-view post lifecycle, on two
// real instances wired as in production, with conversation-1 advertised
// in this test only: A's admin shares a public post with two users of B,
// each through A's real share API naming that user (view scope). Each
// aa:Share reaches B sealed to its named user and carries the snapshot,
// which B binds to exactly that user's grant. The author's edit through
// A's real PATCH records one revision per named association, each sealed
// to its user and applied to its own record; the author's deletion
// through A's real DELETE retracts each association, also one that was
// revoked since. Each user reads only their own record, never the other's
// (even holding a grant of the same post), without a conversation, and
// their Like follows their own current grant. The author disables the
// post's comments first, through A's real PATCH: a named view snapshot
// depends on the view grant alone. Every delivery is addressed by A to
// exactly its association's user.

package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

func TestTwoStack_ConversationNamedView(t *testing.T) {
	// TEST-ONLY ADVERTISEMENT of conversation-1, before the handshake.
	prev := append(peer.CapabilitySet(nil), peer.KnownCapabilities...)
	peer.KnownCapabilities = append(peer.KnownCapabilities, peer.PeerCapability(federation.ProfileConversation1))
	t.Cleanup(func() { peer.KnownCapabilities = prev })
	c := newCluster(t)
	ctx := context.Background()
	peerBonA, peerAonB := c.peerID(c.a, c.b), c.peerID(c.b, c.a)
	// The sender of every activity here is A's admin (the share API, the
	// post's author).
	var adminName string
	if err := c.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, c.a.admin).Scan(&adminName); err != nil {
		t.Fatal(err)
	}
	adminURIOnA := c.a.url + "/users/" + adminName
	viewer, viewerURI, viewerTok := userOnB(t, c, "viewer", true)
	other, otherURI, otherTok := userOnB(t, c, "other", true)
	// TEST-ONLY key bootstrap, as the Like gate's: each user's own
	// encryption key and each side's cache of the other's public key (B
	// opens what A's admin seals; A seals to each named user of B).
	adminPub := encKey(t, c.a, c.a.admin)
	cacheRemoteKey(t, c.b, peerAonB, adminURIOnA, adminPub)
	cacheRemoteKey(t, c.a, peerBonA, viewerURI, encKey(t, c.b, viewer))
	cacheRemoteKey(t, c.a, peerBonA, otherURI, encKey(t, c.b, other))
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	post := publicPostOnA(t, c)
	// The author's own action: comments disabled before any share.
	revisePostOnA(t, c, post, map[string]any{"comments_enabled": false})
	// addressedTo wants A's one delivery row of activity addressed to
	// exactly recipient.
	addressedTo := func(t *testing.T, activity, recipient string) {
		t.Helper()
		rows, err := c.a.pool.Query(ctx, `SELECT COALESCE(o.target_user_url, '') FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			 WHERE a.activity_uri = $1`, activity)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var r string
			if err := rows.Scan(&r); err != nil {
				t.Fatal(err)
			}
			got = append(got, r)
		}
		rows.Close()
		if len(got) != 1 || got[0] != recipient {
			t.Fatalf("A's delivery rows of %s are addressed to %q, want only %q", activity, got, recipient)
		}
	}
	share := func(t *testing.T, target string) (uuid.UUID, string) {
		t.Helper()
		var out struct {
			ID uuid.UUID `json:"id"`
		}
		if st := c.api(c.a, http.MethodPost, "/admin/federation/shares",
			map[string]any{"object_kind": "post", "object_id": post, "peer_id": peerBonA, "scope": "view", "target_user_url": target}, &out); st != http.StatusCreated {
			t.Fatalf("named share: %d", st)
		}
		var activity string
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
			 WHERE s.id = $1`, out.ID).Scan(&activity); err != nil {
			t.Fatal(err)
		}
		return out.ID, activity
	}
	// notRefusedOnB fails at once, with B's refusal, when B stored
	// activity rejected or failed: it will never reach the state waited for.
	notRefusedOnB := func(t *testing.T, activity string) {
		t.Helper()
		var status, reason, lastErr string
		if err := c.b.pool.QueryRow(ctx, `SELECT status, coalesce(reject_reason, ''), coalesce(last_error, '')
			 FROM federation_inbox WHERE activity_uri = $1`, activity).Scan(&status, &reason, &lastErr); err == nil &&
			(status == "rejected" || status == "failed") {
			t.Fatalf("B stored %s %s (%s): %s", activity, status, reason, lastErr)
		}
	}
	record := func(t *testing.T, grant string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		eventually(t, "B holds the received post of "+grant, func() bool {
			notRefusedOnB(t, grant)
			return c.b.pool.QueryRow(ctx, `SELECT id FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
				peerAonB, grant).Scan(&id) == nil
		})
		return id
	}
	// sealedTo wants B's stored delivery of activity sealed (no member in
	// clear) with receipt evidence of kind naming user.
	sealedTo := func(t *testing.T, activity, kind string, user int64) {
		t.Helper()
		var sealed, clearPost bool
		var ref int64
		var evKind string
		eventually(t, "B stores "+activity+" with its evidence", func() bool {
			notRefusedOnB(t, activity)
			return c.b.pool.QueryRow(ctx, `SELECT i.envelope_json ? 'encryption', i.envelope_json ? 'aa:post', e.kind, e.recipient_user_ref
				 FROM federation_inbox i JOIN federation_inbox_sealed_post_evidence e ON e.inbox_id = i.id
				 WHERE i.activity_uri = $1`, activity).Scan(&sealed, &clearPost, &evKind, &ref) == nil
		})
		if !sealed || clearPost || evKind != kind || ref != user {
			t.Fatalf("%s: sealed %v, aa:post in clear %v, evidence %s for %d; want sealed %s evidence for %d", activity, sealed, clearPost, evKind, ref, kind, user)
		}
	}
	type detail struct {
		Post struct {
			Title string `json:"title"`
		} `json:"post"`
		ConversationVisible bool `json:"conversation_visible"`
	}
	read := func(t *testing.T, token string, id uuid.UUID) (int, detail) {
		t.Helper()
		st, raw, _ := onBAs(t, c, token, http.MethodGet, "/federation/received-posts/"+id.String(), nil)
		var d detail
		_ = json.Unmarshal(raw, &d)
		return st, d
	}
	listed := func(t *testing.T, token string) []uuid.UUID {
		t.Helper()
		st, raw, _ := onBAs(t, c, token, http.MethodGet, "/federation/received-posts", nil)
		if st != http.StatusOK {
			t.Fatalf("list: %d %s", st, raw)
		}
		var out struct {
			Items []struct {
				ID uuid.UUID `json:"id"`
			} `json:"items"`
		}
		_ = json.Unmarshal(raw, &out)
		var ids []uuid.UUID
		for _, it := range out.Items {
			ids = append(ids, it.ID)
		}
		return ids
	}
	only := func(t *testing.T, what string, got []uuid.UUID, want uuid.UUID) {
		t.Helper()
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s lists %v, want only %s", what, got, want)
		}
	}

	_, viewerGrant := share(t, viewerURI)
	otherShare, otherGrant := share(t, otherURI)
	outboxOnA(t, c, viewerGrant, "sent")
	outboxOnA(t, c, otherGrant, "sent")
	var viewerRecord, otherRecord uuid.UUID

	t.Run("each named aa:Share carries its snapshot sealed to its own user", func(t *testing.T) {
		sealedTo(t, viewerGrant, "share", viewer)
		sealedTo(t, otherGrant, "share", other)
		addressedTo(t, viewerGrant, viewerURI)
		addressedTo(t, otherGrant, otherURI)
		viewerRecord, otherRecord = record(t, viewerGrant), record(t, otherGrant)
		if viewerRecord == otherRecord {
			t.Fatal("two named grants share one record")
		}
	})

	t.Run("each user reads only their own association, with no conversation", func(t *testing.T) {
		st, d := read(t, viewerTok, viewerRecord)
		if st != http.StatusOK || d.Post.Title == "" || d.ConversationVisible {
			t.Fatalf("viewer reads own record: %d %+v", st, d)
		}
		if st, _ := read(t, viewerTok, otherRecord); st != http.StatusNotFound {
			t.Fatalf("viewer reads the other user's record: %d", st)
		}
		if st, _ := read(t, otherTok, viewerRecord); st != http.StatusNotFound {
			t.Fatalf("other user reads the viewer's record: %d", st)
		}
		only(t, "viewer", listed(t, viewerTok), viewerRecord)
		only(t, "other user", listed(t, otherTok), otherRecord)
	})

	t.Run("the author's edit revises each association sealed to its own user", func(t *testing.T) {
		revisePostOnA(t, c, post, map[string]any{"title": "Named revision"})
		rows, err := c.a.pool.Query(ctx, `SELECT activity_uri, payload -> '`+federation.PostRevisionRouteKey+`' ->> 'audience'
			 FROM activities WHERE activity_type = 'Update' AND object_kind = 'post' AND object_local_id = $1
			   AND payload ? '`+federation.PostRevisionRouteKey+`'`, post.String())
		if err != nil {
			t.Fatal(err)
		}
		named := map[string]string{}
		for rows.Next() {
			var uri, audience string
			if err := rows.Scan(&uri, &audience); err != nil {
				t.Fatal(err)
			}
			named[audience] = uri
		}
		rows.Close()
		if len(named) != 2 || named[viewerGrant] == "" || named[otherGrant] == "" {
			t.Fatalf("named revisions recorded: %v", named)
		}
		outboxOnA(t, c, named[viewerGrant], "sent")
		outboxOnA(t, c, named[otherGrant], "sent")
		addressedTo(t, named[viewerGrant], viewerURI)
		addressedTo(t, named[otherGrant], otherURI)
		sealedTo(t, named[viewerGrant], "revision", viewer)
		sealedTo(t, named[otherGrant], "revision", other)
		eventually(t, "both records revised", func() bool {
			notRefusedOnB(t, named[viewerGrant])
			notRefusedOnB(t, named[otherGrant])
			_, a := read(t, viewerTok, viewerRecord)
			_, b := read(t, otherTok, otherRecord)
			return a.Post.Title == "Named revision" && b.Post.Title == "Named revision"
		})
	})

	t.Run("access and the Like follow each user's own current grant", func(t *testing.T) {
		likePath := func(id uuid.UUID) string { return "/federation/received-posts/" + id.String() + "/like" }
		if st, raw, _ := onBAs(t, c, viewerTok, http.MethodPost, likePath(viewerRecord), nil); st != http.StatusNoContent {
			t.Fatalf("viewer Like: %d %s", st, raw)
		}
		if st, _, _ := onBAs(t, c, otherTok, http.MethodPost, likePath(viewerRecord), nil); st != http.StatusNotFound {
			t.Fatalf("other user Likes the viewer's record: %d", st)
		}
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+otherShare.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke the other user's share: %d", st)
		}
		eventually(t, "the other user's grant ends on B", func() bool {
			st, _ := read(t, otherTok, otherRecord)
			return st == http.StatusNotFound
		})
		if st, _, _ := onBAs(t, c, otherTok, http.MethodPost, likePath(otherRecord), nil); st != http.StatusNotFound {
			t.Fatalf("Like under the revoked grant: %d", st)
		}
		if st, d := read(t, viewerTok, viewerRecord); st != http.StatusOK || d.Post.Title != "Named revision" {
			t.Fatalf("viewer after the other user's revocation: %d %+v", st, d)
		}
	})

	t.Run("the author's deletion retracts each association it reached", func(t *testing.T) {
		if st := c.api(c.a, http.MethodDelete, "/posts/"+post.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("DELETE post on A: %d", st)
		}
		retractions := map[string]string{}
		eventually(t, "A records one retraction per association", func() bool {
			rows, err := c.a.pool.Query(ctx, `SELECT activity_uri, payload -> '`+federation.PostRetractionKey+`' ->> 'audience'
				 FROM activities WHERE activity_type = 'Delete' AND object_kind = 'post' AND object_local_id = $1
				   AND payload ? '`+federation.PostRetractionKey+`'`, post.String())
			if err != nil {
				return false
			}
			defer rows.Close()
			for rows.Next() {
				var uri, audience string
				if rows.Scan(&uri, &audience) == nil {
					retractions[audience] = uri
				}
			}
			return len(retractions) == 2
		})
		recipients := map[string]string{viewerGrant: viewerURI, otherGrant: otherURI}
		for grant, user := range map[string]int64{viewerGrant: viewer, otherGrant: other} {
			outboxOnA(t, c, retractions[grant], "sent")
			addressedTo(t, retractions[grant], recipients[grant])
			sealedTo(t, retractions[grant], "retraction", user)
			eventually(t, "B retracts the record of "+grant, func() bool {
				notRefusedOnB(t, retractions[grant])
				var by *string
				return c.b.pool.QueryRow(ctx, `SELECT retracted_activity_uri FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
					peerAonB, grant).Scan(&by) == nil && by != nil && *by == retractions[grant]
			})
		}
		if st, _ := read(t, viewerTok, viewerRecord); st != http.StatusNotFound {
			t.Fatalf("viewer reads the retracted record: %d", st)
		}
		if ids := listed(t, viewerTok); len(ids) != 0 {
			t.Fatalf("viewer lists %v after the retraction", ids)
		}
	})
}
