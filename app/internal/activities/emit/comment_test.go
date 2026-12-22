// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package emit

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// A comment on a received post keeps its shape exactly: the post keys
// (target_post_id, target_post_title), the local inReplyTo naming the post
// and the post author's notification; no asset key.
func TestCreateComment_ReceivedPostShapeUnchanged(t *testing.T) {
	actor := ActorContext{UserRef: 7, Username: "bob", BaseURL: "https://b.example"}
	em := CreateComment(actor, CommentRef{ID: "c-1", PostID: "p-1", PostTitle: "Harbour", PostAuthorURI: "https://a.example/users/alice",
		Body: "hello", TargetURI: "https://a.example/posts/1"})
	want := map[string]any{
		"object_type": "Note", "inReplyTo": "https://b.example/posts/p-1", "content": "hello", "comment_depth": int32(1),
		"target_post_id": "p-1", "target_post_title": "Harbour", "target_uri": "https://a.example/posts/1",
	}
	if !reflect.DeepEqual(em.Activity.Payload, want) {
		t.Fatalf("received post comment payload %v, want %v", em.Activity.Payload, want)
	}
	if len(em.Notifications) != 1 || em.Notifications[0].Verb != "comment_on_my_post" {
		t.Fatalf("received post comment notifications %+v", em.Notifications)
	}
}

// A top-level comment on a received asset (#1608) is the comment Create of
// the asset's URI to the record's announcing actor, naming the local record
// and the asset kind instead of a post: no target_post_id or title (so the
// post-only own-comment lists never select it), no local inReplyTo, no
// parent even when parent fields are set, and no notification. On the wire
// it is an ordinary v1 comment: object the asset URI, members content and
// object_type only (no inReplyTo), the record, kind and peer keys local.
func TestCreateComment_ReceivedAsset(t *testing.T) {
	actor := ActorContext{UserRef: 7, Username: "bob", BaseURL: "https://b.example"}
	asset := "https://a.example/assets/5b7e2c1a-9d34-4f60-8a21-3c4d5e6f7a80"
	em := CreateComment(actor, CommentRef{ID: "c-2", PostID: "ignored", PostTitle: "ignored", PostAuthorRef: 3,
		PostAuthorURI: "https://a.example/users/alice", ParentID: "p", ParentURI: "https://a.example/activities/x", Depth: 1,
		Body: "a note", TargetURI: asset, ReceivedAssetID: "rec-1"})
	a := em.Activity
	if a.Type != federation.ActivityCreate || a.Object == nil || a.Object.Kind != activities.ObjectKindComment ||
		a.Object.LocalID != "c-2" || a.Object.URI != "https://b.example/comments/c-2" {
		t.Fatalf("asset comment activity %+v object %+v", a, a.Object)
	}
	if !reflect.DeepEqual(a.To, []string{"https://a.example/users/alice"}) || len(a.CC) != 0 || len(em.Notifications) != 0 {
		t.Fatalf("asset comment to %v cc %v notifications %+v", a.To, a.CC, em.Notifications)
	}
	want := map[string]any{
		"object_type": "Note", "content": "a note", "comment_depth": 1, "target_uri": asset,
		ReceivedAssetIDKey: "rec-1", TargetObjectKindKey: "asset",
	}
	if !reflect.DeepEqual(a.Payload, want) {
		t.Fatalf("asset comment payload %v, want %v", a.Payload, want)
	}
	// As the handler records it, with its bound peer.
	a.Payload["target_peer_id"] = "peer-1"
	raw, err := json.Marshal(a.Payload)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := federation.WireObject(federation.ActivityCreate, string(activities.ObjectKindComment), a.Object.URI, raw)
	if err != nil || obj != asset {
		t.Fatalf("wire object %q (%v), want %s", obj, err, asset)
	}
	members, err := federation.WireMembers(federation.ActivityCreate, string(activities.ObjectKindComment), raw, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for k := range members {
		names = append(names, k)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"content", "object_type"}) {
		t.Fatalf("wire members %v, want content and object_type only", names)
	}
}

// The retraction of a comment on a received asset (#1608) is the comment
// Delete naming its Create, to the Create's recorded `to`, with the
// comment's own identity and actor and the local received record; it never
// names a post (no target_post_id, empty or otherwise) and fires no
// notification. On the wire it is the v1 Delete of that Create: object the
// Create's id, member object_type only.
func TestDeleteReceivedAssetComment(t *testing.T) {
	actor := ActorContext{UserRef: 7, Username: "bob", BaseURL: "https://b.example"}
	create := "https://b.example/activities/c-create"
	em := DeleteReceivedAssetComment(actor, "c-3", "rec-1", create, []string{"https://a.example/users/alice"})
	a := em.Activity
	if a.Type != federation.ActivityDelete || a.ActorURI != "https://b.example/users/bob" || a.Object == nil ||
		a.Object.Kind != activities.ObjectKindComment || a.Object.LocalID != "c-3" || a.Object.URI != "https://b.example/comments/c-3" {
		t.Fatalf("asset comment Delete %+v object %+v", a, a.Object)
	}
	if !reflect.DeepEqual(a.To, []string{"https://a.example/users/alice"}) || len(em.Notifications) != 0 {
		t.Fatalf("asset comment Delete to %v notifications %+v", a.To, em.Notifications)
	}
	want := map[string]any{"object_type": "Note", "create_activity_uri": create, ReceivedAssetIDKey: "rec-1"}
	if !reflect.DeepEqual(a.Payload, want) {
		t.Fatalf("asset comment Delete payload %v, want %v", a.Payload, want)
	}
	raw, err := json.Marshal(a.Payload)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := federation.WireObject(federation.ActivityDelete, string(activities.ObjectKindComment), a.Object.URI, raw)
	if err != nil || obj != create {
		t.Fatalf("wire object %q (%v), want %s", obj, err, create)
	}
	members, err := federation.WireMembers(federation.ActivityDelete, string(activities.ObjectKindComment), raw, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for k := range members {
		names = append(names, k)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"object_type"}) {
		t.Fatalf("wire members %v, want object_type only", names)
	}
	// The post comment Delete is unchanged: it still names its post.
	post := DeleteComment(actor, "c-4", "p-1", create, []string{"https://a.example/users/alice"})
	if post.Activity.Payload["target_post_id"] != "p-1" {
		t.Fatalf("post comment Delete payload %v", post.Activity.Payload)
	}
}

// An edit of a comment on a received asset (#1608) is the comment Update
// naming its Create, to the Create's recorded `to`, with the new text, the
// given published time, the comment's own identity and actor and the local
// received record; it never names a post and fires no notification. On the
// wire it is the v1 Update of that Create: object the Create's id, members
// content and object_type only, even with the routing keys its handler adds.
func TestUpdateReceivedAssetComment(t *testing.T) {
	actor := ActorContext{UserRef: 7, Username: "bob", BaseURL: "https://b.example"}
	create := "https://b.example/activities/c-create"
	published := time.Date(2026, 12, 16, 9, 0, 0, 1000, time.UTC)
	em := UpdateReceivedAssetComment(actor, "c-5", "rec-1", create, []string{"https://a.example/users/alice"}, "New text.", published)
	a := em.Activity
	if a.Type != federation.ActivityUpdate || a.ActorURI != "https://b.example/users/bob" || a.Object == nil ||
		a.Object.Kind != activities.ObjectKindComment || a.Object.LocalID != "c-5" || a.Object.URI != "https://b.example/comments/c-5" ||
		!a.Published.Equal(published) {
		t.Fatalf("asset comment Update %+v object %+v", a, a.Object)
	}
	if !reflect.DeepEqual(a.To, []string{"https://a.example/users/alice"}) || len(em.Notifications) != 0 {
		t.Fatalf("asset comment Update to %v notifications %+v", a.To, em.Notifications)
	}
	want := map[string]any{"object_type": "Note", "content": "New text.", "create_activity_uri": create, ReceivedAssetIDKey: "rec-1"}
	if !reflect.DeepEqual(a.Payload, want) {
		t.Fatalf("asset comment Update payload %v, want %v", a.Payload, want)
	}
	a.Payload["target_peer_id"] = "peer-1"
	a.Payload["target_uri"] = "https://a.example/assets/1"
	a.Payload[TargetObjectKindKey] = "asset"
	raw, err := json.Marshal(a.Payload)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := federation.WireObject(federation.ActivityUpdate, string(activities.ObjectKindComment), a.Object.URI, raw)
	if err != nil || obj != create {
		t.Fatalf("wire object %q (%v), want %s", obj, err, create)
	}
	members, err := federation.WireMembers(federation.ActivityUpdate, string(activities.ObjectKindComment), raw, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for k := range members {
		names = append(names, k)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"content", "object_type"}) {
		t.Fatalf("wire members %v, want content and object_type only", names)
	}
	post := UpdateComment(actor, "c-6", "p-1", create, []string{"https://a.example/users/alice"}, "x", published)
	if post.Activity.Payload["target_post_id"] != "p-1" {
		t.Fatalf("post comment Update payload %v", post.Activity.Payload)
	}
}
