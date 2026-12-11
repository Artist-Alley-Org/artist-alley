// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package emit

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

func revisionActor() ActorContext {
	return ActorContext{UserRef: 7, Username: "alice", BaseURL: "https://studio-a.example"}
}

const revisionPostID = "6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"

func revisionPayload(t *testing.T, em Emission) []byte {
	t.Helper()
	raw, err := json.Marshal(em.Activity.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestUpdatePost_WithoutRevisionUnchanged: with no revision the Update is
// the local record it always was: the same three payload members, and
// not federated.
func TestUpdatePost_WithoutRevisionUnchanged(t *testing.T) {
	em := UpdatePost(revisionActor(), PostRef{ID: revisionPostID, Title: "Harbour"}, PostVisibilityPublic, nil)
	if len(em.Activity.Payload) != 3 || em.Activity.Payload["object_type"] != "aa:Post" ||
		em.Activity.Payload["title"] != "Harbour" || em.Activity.Payload["visibility"] != "public" {
		t.Fatalf("payload %v", em.Activity.Payload)
	}
	if federation.Federated(federation.ActivityUpdate, "post", revisionPayload(t, em)) {
		t.Fatal("an Update without a revision is federated")
	}
}

// TestUpdatePost_RevisionCapture: the capture names the activity's own
// object and actor, is public, carries comments disabled as false, never
// shows an updated time before the published time, and is a valid
// snapshot.
func TestUpdatePost_RevisionCapture(t *testing.T) {
	pub := time.Date(2026, 12, 8, 9, 0, 0, 123456000, time.FixedZone("x", 3600))
	em := UpdatePost(revisionActor(), PostRef{ID: revisionPostID, Title: "Harbour at night"}, PostVisibilityPublic,
		&PostRevision{Published: pub, Updated: pub.Add(-time.Minute), Title: "Harbour at night",
			Description: "Second pass.", CommentsEnabled: false})
	payload := revisionPayload(t, em)
	_, snap, ok := federation.PostRevisionCapture(payload)
	if !ok {
		t.Fatalf("no valid capture: %s", payload)
	}
	want := federation.PostSnapshot{
		ID: em.Activity.Object.URI, AttributedTo: em.Activity.ActorURI,
		Published: "2026-12-08T08:00:00.123456Z", Updated: "2026-12-08T08:00:00.123456Z",
		Title: "Harbour at night", Description: "Second pass.", Sensitivity: "public", CommentsEnabled: false,
	}
	if snap != want || want.ID != "https://studio-a.example/posts/"+revisionPostID || want.AttributedTo != "https://studio-a.example/users/alice" {
		t.Fatalf("capture %+v\nwant     %+v", snap, want)
	}
	if !federation.Federated(federation.ActivityUpdate, "post", payload) {
		t.Fatal("a captured revision is not federated")
	}
}

// TestUpdatePost_RevisionOutOfBoundsNotCaptured: a revision the snapshot
// rules refuse is not recorded; the Update stays local.
func TestUpdatePost_RevisionOutOfBoundsNotCaptured(t *testing.T) {
	now := time.Now()
	for name, r := range map[string]PostRevision{
		"title":       {Published: now, Updated: now, Title: strings.Repeat("t", federation.PostSnapshotTitleMaxRunes+1)},
		"description": {Published: now, Updated: now, Title: "ok", Description: strings.Repeat("d", federation.PostSnapshotDescriptionMaxRunes+1)},
	} {
		em := UpdatePost(revisionActor(), PostRef{ID: revisionPostID}, PostVisibilityPublic, &r)
		if _, ok := em.Activity.Payload[federation.PostRevisionCaptureKey]; ok {
			t.Errorf("%s out of bounds: captured", name)
		}
	}
	// An actor that names no user (no username) captures nothing either.
	r := PostRevision{Published: now, Updated: now, Title: "ok"}
	em := UpdatePost(ActorContext{UserRef: 7, BaseURL: "https://studio-a.example"}, PostRef{ID: revisionPostID}, PostVisibilityPublic, &r)
	if _, ok := em.Activity.Payload[federation.PostRevisionCaptureKey]; ok {
		t.Error("an actor with no username captured a revision")
	}
}
