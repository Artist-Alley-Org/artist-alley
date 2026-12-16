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
