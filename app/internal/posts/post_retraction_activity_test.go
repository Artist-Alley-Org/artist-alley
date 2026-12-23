// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 (spec v1 §16.8): deleting or unpublishing a post through the real
// handler records, in the same transaction as the domain write and beside
// the v1 Delete it always recorded, one retraction of the post per
// association its snapshot was delivered, or may have been delivered,
// under (federation_conversation_snapshot_deliveries), attributed to the
// post's author whoever removes it, and none for an association with no
// such evidence. A second removal records none again. Real handler, real
// Postgres. Skips without AA_DB_PASSWORD.

package posts

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sort"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/workflow"
)

// retrPeer is a connected peer row with both profiles.
func retrPeer(t *testing.T, pool *pgxpool.Pool, by int64) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref, capabilities)
		 VALUES ($1, 'Retraction Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2, $3::jsonb) RETURNING id`,
		"https://retr-"+uuid.NewString()[:8]+".example", by,
		`["`+federation.ProfileShareLifecycle1+`","`+federation.ProfileConversation1+`"]`).Scan(&id); err != nil {
		t.Fatalf("seed peer: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
	return id
}

// retrEvidence records one snapshot delivery of post by author to peer
// under a new share and aa:Share id (as the delivery worker records it),
// delivered or with unconfirmed attempts left; it returns the route.
func retrEvidence(t *testing.T, h *Handler, author int64, post, peer uuid.UUID, delivered bool, unconfirmed int) federation.PostRetractionRoute {
	t.Helper()
	ctx := context.Background()
	share := uuid.New()
	audience := prBase + "/activities/" + uuid.NewString()
	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rec, err := h.activities.RecordActivity(ctx, tx, activities.Input{
		Type: federation.ActivityAAShare, ActivityURI: audience, ActorUserRef: &author, ActorURI: prBase + "/users/x",
		Object:  &activities.ObjectRef{URI: prBase + "/posts/" + post.String(), Kind: activities.ObjectKindPost, LocalID: post.String()},
		Payload: map[string]any{"share_id": share.String()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_conversation_snapshot_deliveries
		    (activity_id, peer_id, share_id, audience_activity_uri, post_id, author_user_ref, carried_snapshot, unconfirmed_attempts, delivered_at)
		 VALUES ($1, $2, $3, $4, $5, $6, TRUE, $7, CASE WHEN $8 THEN now() END)`,
		rec.ID, peer, share, audience, post, author, unconfirmed, delivered); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return federation.PostRetractionRoute{PeerID: peer.String(), ShareID: share.String(), Audience: audience}
}

type retraction struct {
	actor   string
	route   federation.PostRetractionRoute
	uri     string
	payload []byte
}

// retrRecorded is every retraction of the post recorded so far, ordered
// by audience.
func retrRecorded(t *testing.T, pool *pgxpool.Pool, post uuid.UUID) []retraction {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT actor_uri, activity_uri, payload FROM activities
		 WHERE activity_type = 'Delete' AND object_kind = 'post' AND object_local_id = $1
		   AND payload ? '`+federation.PostRetractionKey+`'`, post.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []retraction
	for rows.Next() {
		var r retraction
		if err := rows.Scan(&r.actor, &r.uri, &r.payload); err != nil {
			t.Fatal(err)
		}
		route, ok := federation.ParsePostRetractionRoute(r.payload)
		if !ok {
			t.Fatalf("a recorded retraction with no valid route: %s", r.payload)
		}
		r.route = route
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].route.Audience < out[j].route.Audience })
	return out
}

// v1Deletes is the number of v1 Deletes of the post (object_type
// "aa:Post"), which stay local.
func v1Deletes(t *testing.T, pool *pgxpool.Pool, post uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM activities
		 WHERE activity_type = 'Delete' AND object_kind = 'post' AND object_local_id = $1
		   AND payload ->> 'object_type' = 'aa:Post'`, post.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantRoutes(t *testing.T, what, author string, got []retraction, want ...federation.PostRetractionRoute) {
	t.Helper()
	sort.Slice(want, func(i, j int) bool { return want[i].Audience < want[j].Audience })
	if len(got) != len(want) {
		t.Fatalf("%s: %d retractions, want %d: %+v", what, len(got), len(want), got)
	}
	ids := map[string]bool{}
	for i, r := range got {
		if r.route != want[i] || r.actor != author || ids[r.uri] {
			t.Fatalf("%s: retraction %d %+v by %s (%s); want %+v by %s, its own id", what, i, r.route, r.actor, r.uri, want[i], author)
		}
		ids[r.uri] = true
		var local map[string]json.RawMessage
		if err := json.Unmarshal(r.payload, &local); err != nil || len(local) != 1 {
			t.Fatalf("%s: the local record holds more than its route: %s", what, r.payload)
		}
		if !federation.Federated(federation.ActivityDelete, "post", r.payload) {
			t.Fatalf("%s: a recorded retraction is not federated", what)
		}
	}
}

// Deleting a post, here by an administrator, records the v1 Delete as
// before and one retraction by the author per association with evidence:
// a delivered snapshot and an unconfirmed attempt, two associations of
// one peer getting two retractions with their own ids. An association
// whose every attempt was refused unstored, and another post's evidence,
// get none. Restoring and deleting again records no retraction again.
func TestPostRetraction_DeleteRetractsEveryAssociationWithEvidence(t *testing.T) {
	h := wireWriteHandler(t)
	author, actorURI := prUser(t, h.Pool)
	admin, _ := prUser(t, h.Pool, CapSystemAdmin)
	id := prPost(t, h.Pool, author.UserRef, "public")
	other := prPost(t, h.Pool, author.UserRef, "public")
	peerA, peerB := retrPeer(t, h.Pool, author.UserRef), retrPeer(t, h.Pool, author.UserRef)
	delivered := retrEvidence(t, h, author.UserRef, id, peerA, true, 0)
	unconfirmed := retrEvidence(t, h, author.UserRef, id, peerA, false, 1)
	retrEvidence(t, h, author.UserRef, id, peerB, false, 0) // every attempt refused unstored
	retrEvidence(t, h, author.UserRef, other, peerB, true, 0)

	del := func(who *auth.Identity) {
		t.Helper()
		resp, err := h.DeletePost(auth.WithIdentity(context.Background(), who), openapi.DeletePostRequestObject{Id: openapi_types.UUID(id)})
		if err != nil {
			t.Fatalf("DeletePost: %v", err)
		}
		if _, ok := resp.(openapi.DeletePost204Response); !ok {
			t.Fatalf("DeletePost: %T", resp)
		}
	}
	del(admin)
	if n := v1Deletes(t, h.Pool, id); n != 1 {
		t.Fatalf("%d v1 Deletes, want the one the deletion always recorded", n)
	}
	wantRoutes(t, "after the deletion", actorURI, retrRecorded(t, h.Pool, id), delivered, unconfirmed)
	if got := retrRecorded(t, h.Pool, other); len(got) != 0 {
		t.Fatalf("another post was retracted: %+v", got)
	}

	if _, err := h.Pool.Exec(context.Background(), `UPDATE posts SET deleted_at = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	del(author)
	wantRoutes(t, "after a second deletion", actorURI, retrRecorded(t, h.Pool, id), delivered, unconfirmed)
}

// Unpublishing retracts the same way; publishing records none; a second
// unpublication after republishing records no retraction again; a post
// whose snapshot was never sent records none.
func TestPostRetraction_UnpublishRetracts(t *testing.T) {
	h := wireWriteHandler(t)
	h.SetWorkflow(workflow.NewService(h.Pool, slog.New(slog.NewTextHandler(io.Discard, nil))))
	author, actorURI := prUser(t, h.Pool)
	id := prPost(t, h.Pool, author.UserRef, "public")
	silent := prPost(t, h.Pool, author.UserRef, "public")
	peer := retrPeer(t, h.Pool, author.UserRef)
	route := retrEvidence(t, h, author.UserRef, id, peer, true, 0)
	move := func(post uuid.UUID, publish bool) {
		t.Helper()
		ctx := auth.WithIdentity(context.Background(), author)
		if publish {
			resp, err := h.PublishPost(ctx, openapi.PublishPostRequestObject{Id: openapi_types.UUID(post)})
			if _, ok := resp.(openapi.PublishPost200JSONResponse); err != nil || !ok {
				t.Fatalf("PublishPost: %T %v", resp, err)
			}
			return
		}
		resp, err := h.UnpublishPost(ctx, openapi.UnpublishPostRequestObject{Id: openapi_types.UUID(post)})
		if _, ok := resp.(openapi.UnpublishPost200JSONResponse); err != nil || !ok {
			t.Fatalf("UnpublishPost: %T %v", resp, err)
		}
	}
	move(id, false)
	wantRoutes(t, "after the unpublication", actorURI, retrRecorded(t, h.Pool, id), route)
	move(id, true)
	move(id, false)
	wantRoutes(t, "after republishing and unpublishing again", actorURI, retrRecorded(t, h.Pool, id), route)
	move(silent, false)
	if got := retrRecorded(t, h.Pool, silent); len(got) != 0 {
		t.Fatalf("a post never sent with a snapshot was retracted: %+v", got)
	}
}
