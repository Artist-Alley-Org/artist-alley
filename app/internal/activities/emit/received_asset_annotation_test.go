// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package emit

import (
	"encoding/json"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// #1578: a holder's canvas annotation of a received asset is an
// aa:Annotation of the asset's URI on its origin (kind asset, no local id),
// to the record's announcing actor, bound to the record's peer, carrying the
// two members as given; it is federated and projects to exactly those
// members. A whiteboard annotation of a local post shares the type and is
// not federated.
func TestReceivedAssetAnnotation(t *testing.T) {
	object := "https://studio-a.example/assets/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c"
	annotation := json.RawMessage(`{"type":"Annotation","motivation":"commenting","body":{"type":"TextualBody","value":"x","format":"text/plain"},` +
		`"target":{"source":"https://studio-a.example/iiif/3/asset/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c/manifest.json/canvas/1"}}`)
	media := json.RawMessage(`{"version":"` + object + `/versions/2","contentUri":"cas://` +
		"0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f" + `"}`)
	actor := ActorContext{UserRef: 7, Username: "ann", BaseURL: "https://studio-b.example"}
	em := ReceivedAssetAnnotation(actor, ReceivedAssetAnnotationRef{
		ReceivedAssetID: "rec-1", OriginAssetURI: object, OwnerPeerID: "peer-1", OwnerActorURI: "https://studio-a.example/users/alice",
		Annotation: annotation, Media: media,
	})
	a := em.Activity
	if a.Type != federation.ActivityAAAnnotation || a.ActorURI != "https://studio-b.example/users/ann" || *a.ActorUserRef != 7 ||
		a.Object == nil || a.Object.URI != object || a.Object.Kind != activities.ObjectKindAsset || a.Object.LocalID != "" ||
		len(a.To) != 1 || a.To[0] != "https://studio-a.example/users/alice" || len(em.Notifications) != 0 {
		t.Fatalf("activity %+v", a)
	}
	if a.Payload["target_uri"] != object || a.Payload["target_peer_id"] != "peer-1" || a.Payload[ReceivedAssetIDKey] != "rec-1" {
		t.Fatalf("payload %+v", a.Payload)
	}
	payload, err := json.Marshal(a.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if !federation.Federated(a.Type, string(a.Object.Kind), payload) {
		t.Fatal("not federated")
	}
	out, err := federation.WireMembers(a.Type, string(a.Object.Kind), payload, func(tok string) bool { return tok == federation.ProfileArchival1 })
	if err != nil || len(out) != 2 || string(out[federation.MemberArchivalAnnotation]) != string(annotation) ||
		string(out[federation.MemberArchivalAnnotationMedia]) != string(media) {
		t.Fatalf("projected %v (%v)", out, err)
	}

	wb := CreateAnnotation(actor, AnnotationRef{CommentID: "c-1", PostID: "p-1", AnnotationKind: "whiteboard"}).Activity
	wbPayload, _ := json.Marshal(wb.Payload)
	if wb.Type != federation.ActivityAAAnnotation || federation.Federated(wb.Type, string(wb.Object.Kind), wbPayload) {
		t.Fatal("a whiteboard annotation of a local post is federated")
	}
}

// #1578: a revision of the holder's own annotation is the same activity
// shape with its own id, carrying the whole new annotation, the create's
// media and the aa:annotationChange; a withdrawal carries the media and the
// change and no body. Both are federated and project to exactly those
// members; a withdrawal recorded with a body, a revision without one, or a
// change of another operation is not federated.
func TestReceivedAssetAnnotationChanges(t *testing.T) {
	object := "https://studio-a.example/assets/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c"
	annotation := json.RawMessage(`{"type":"Annotation","motivation":"commenting","body":{"type":"TextualBody","value":"two","format":"text/plain"},` +
		`"target":{"source":"https://studio-a.example/iiif/3/asset/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c/manifest.json/canvas/1"}}`)
	media := json.RawMessage(`{"version":"` + object + `/versions/2","contentUri":"cas://` +
		"0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f" + `"}`)
	create := "https://studio-b.example/activities/create-1"
	actor := ActorContext{UserRef: 7, Username: "ann", BaseURL: "https://studio-b.example"}
	ref := ReceivedAssetAnnotationRef{ReceivedAssetID: "rec-1", OriginAssetURI: object, OwnerPeerID: "peer-1",
		OwnerActorURI: "https://studio-a.example/users/alice", Media: media}
	project := func(what string, a activities.Input) map[string]json.RawMessage {
		t.Helper()
		payload, err := json.Marshal(a.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if !federation.Federated(a.Type, string(a.Object.Kind), payload) {
			t.Fatalf("%s: not federated", what)
		}
		out, err := federation.WireMembers(a.Type, string(a.Object.Kind), payload, func(tok string) bool { return tok == federation.ProfileArchival1 })
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return out
	}

	revise := ref
	revise.Annotation = annotation
	revise.Change = json.RawMessage(`{"create":"` + create + `","revision":2,"operation":"revise"}`)
	r := ReceivedAssetAnnotation(actor, revise).Activity
	if r.Type != federation.ActivityAAAnnotation || r.Object.URI != object || r.Object.LocalID != "" || r.To[0] != ref.OwnerActorURI || r.ActivityURI == create {
		t.Fatalf("revision %+v", r)
	}
	out := project("revision", r)
	if len(out) != 3 || string(out[federation.MemberArchivalAnnotation]) != string(annotation) ||
		string(out[federation.MemberArchivalAnnotationMedia]) != string(media) || string(out[federation.MemberArchivalAnnotationChange]) != string(revise.Change) {
		t.Fatalf("revision projected %v", out)
	}

	withdraw := ref
	withdraw.Change = json.RawMessage(`{"create":"` + create + `","revision":3,"operation":"withdraw"}`)
	w := ReceivedAssetAnnotation(actor, withdraw).Activity
	if _, body := w.Payload[federation.CanvasAnnotationMemberKey]; body {
		t.Fatalf("a withdrawal recorded a body: %+v", w.Payload)
	}
	out = project("withdrawal", w)
	if len(out) != 2 || string(out[federation.MemberArchivalAnnotationMedia]) != string(media) ||
		string(out[federation.MemberArchivalAnnotationChange]) != string(withdraw.Change) {
		t.Fatalf("withdrawal projected %v", out)
	}

	for what, p := range map[string]map[string]any{
		"a withdrawal with a body": {federation.CanvasAnnotationMediaKey: media, federation.CanvasAnnotationMemberKey: annotation,
			federation.CanvasAnnotationChangeKey: withdraw.Change},
		"a revision without a body": {federation.CanvasAnnotationMediaKey: media, federation.CanvasAnnotationChangeKey: revise.Change},
		"another operation": {federation.CanvasAnnotationMediaKey: media, federation.CanvasAnnotationMemberKey: annotation,
			federation.CanvasAnnotationChangeKey: json.RawMessage(`{"create":"` + create + `","revision":2,"operation":"delete"}`)},
		"a change that is not an object": {federation.CanvasAnnotationMediaKey: media, federation.CanvasAnnotationMemberKey: annotation,
			federation.CanvasAnnotationChangeKey: json.RawMessage(`"withdraw"`)},
	} {
		payload, _ := json.Marshal(p)
		if federation.Federated(federation.ActivityAAAnnotation, "asset", payload) {
			t.Fatalf("%s is federated", what)
		}
	}
}
