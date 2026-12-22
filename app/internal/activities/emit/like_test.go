// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package emit

import (
	"reflect"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// A Like of another instance's object (#1611) keeps its post shape when no
// kind is named: the post kind and the post title kept. Naming the asset
// kind (#1608, a received asset) changes only the recorded object kind and
// drops the post-only title; the object, `to`, target and owning peer are
// the same, and no notification fires for either.
func TestLike_RemoteTargetKind(t *testing.T) {
	actor := ActorContext{UserRef: 7, Username: "bob", BaseURL: "https://b.example"}
	ref := PostRef{Title: "Harbour", AuthorURI: "https://a.example/users/alice", TargetURI: "https://a.example/assets/1", OwnerPeerID: "peer-1"}

	post := Like(actor, ref)
	if post.Activity.Object == nil || post.Activity.Object.Kind != activities.ObjectKindPost || post.Activity.Object.LocalID != "" {
		t.Fatalf("legacy remote Like object: %+v", post.Activity.Object)
	}
	wantPost := map[string]any{"post_title": "Harbour", "target_uri": ref.TargetURI, "target_peer_id": "peer-1"}
	if !reflect.DeepEqual(post.Activity.Payload, wantPost) {
		t.Fatalf("legacy remote Like payload %v, want %v", post.Activity.Payload, wantPost)
	}

	ref.TargetKind = activities.ObjectKindAsset
	asset := Like(actor, ref)
	if asset.Activity.Object == nil || asset.Activity.Object.Kind != activities.ObjectKindAsset || asset.Activity.Object.URI != ref.TargetURI {
		t.Fatalf("asset Like object: %+v", asset.Activity.Object)
	}
	wantAsset := map[string]any{"target_uri": ref.TargetURI, "target_peer_id": "peer-1"}
	if !reflect.DeepEqual(asset.Activity.Payload, wantAsset) {
		t.Fatalf("asset Like payload %v, want %v", asset.Activity.Payload, wantAsset)
	}
	for _, em := range []Emission{post, asset} {
		if em.Activity.Type != federation.ActivityLike || !reflect.DeepEqual(em.Activity.To, []string{ref.AuthorURI}) || len(em.Notifications) != 0 {
			t.Fatalf("remote Like %+v", em)
		}
	}
	if post.Activity.ActivityURI == asset.Activity.ActivityURI {
		t.Fatal("two Likes share an activity id")
	}
}
