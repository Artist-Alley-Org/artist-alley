// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package federation

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	convOrigin = "https://studio-a.example"
	convPost   = convOrigin + "/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	convShare  = convOrigin + "/activities/1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"
	convCreate = convOrigin + "/activities/3d4e5f6a-7b8c-4d9e-8f0a-1b2c3d4e5f6a"
	convAlice  = convOrigin + "/users/alice"
)

func convSnapshot() map[string]any {
	return map[string]any{"id": convPost, "attributedTo": convAlice, "published": "2026-12-08T09:00:00Z",
		"updated": "2026-12-08T09:00:00Z", "title": "Harbour", "description": "Lighting pass.",
		"sensitivity": "public", "commentsEnabled": true}
}

func rawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func convMC(tokens ...string) MemberContext {
	return MemberContext{
		Negotiated: func(tok string) bool {
			for _, x := range tokens {
				if x == tok {
					return true
				}
			}
			return false
		},
		Applied:     func(ActivityType) bool { return true },
		LocalOrigin: "https://studio-b.example",
	}
}

func bootstrapShare(t *testing.T, snap map[string]any) *Envelope {
	return &Envelope{Context: ContextV1, Type: ActivityAAShare, ID: convShare, Actor: convAlice,
		Published: time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC), Object: convPost,
		Extra: map[string]json.RawMessage{
			MemberObjectKind: rawJSON(t, "post"), MemberTargetPeer: rawJSON(t, "https://studio-b.example"),
			MemberScope: rawJSON(t, "comment"), MemberPost: rawJSON(t, snap),
		}}
}

func conversationCreate(t *testing.T, audience string) *Envelope {
	return &Envelope{Context: ContextV1, Type: ActivityCreate, ID: convCreate, Actor: convAlice,
		Published: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Object: convPost,
		Extra: map[string]json.RawMessage{
			MemberObjectType: rawJSON(t, "Note"), MemberContent: rawJSON(t, "Nice lighting."),
			MemberAudience: rawJSON(t, audience),
		}}
}

func TestParsePostSnapshot(t *testing.T) {
	if _, err := ParsePostSnapshot(rawJSON(t, convSnapshot()), convPost, convOrigin); err != nil {
		t.Fatalf("valid snapshot refused: %v", err)
	}
	bad := map[string]func(map[string]any){
		"extra key":           func(m map[string]any) { m["extra"] = 1 },
		"missing key":         func(m map[string]any) { delete(m, "updated") },
		"id is not object":    func(m map[string]any) { m["id"] = convOrigin + "/posts/00000000-0000-4000-8000-000000000000" },
		"author off origin":   func(m map[string]any) { m["attributedTo"] = "https://studio-c.example/users/eve" },
		"updated before":      func(m map[string]any) { m["updated"] = "2026-12-07T09:00:00Z" },
		"not UTC":             func(m map[string]any) { m["published"] = "2026-12-08T09:00:00+01:00" },
		"title too long":      func(m map[string]any) { m["title"] = strings.Repeat("x", PostSnapshotTitleMaxRunes+1) },
		"unknown sensitivity": func(m map[string]any) { m["sensitivity"] = "embargo" },
		"comments not bool":   func(m map[string]any) { m["commentsEnabled"] = "yes" },
		"comments as number":  func(m map[string]any) { m["commentsEnabled"] = 1 },
		"title as number":     func(m map[string]any) { m["title"] = 7 },
		"description as bool": func(m map[string]any) { m["description"] = false },
		"sensitivity as list": func(m map[string]any) { m["sensitivity"] = []string{"public"} },
	}
	// JSON null for every required scalar: Go's decoder would read it as
	// "" or false, so each is refused by its exact JSON type.
	for _, k := range []string{"id", "attributedTo", "published", "updated", "title", "description", "sensitivity", "commentsEnabled"} {
		bad["null "+k] = func(m map[string]any) { m[k] = nil }
	}
	for name, mutate := range bad {
		m := convSnapshot()
		mutate(m)
		if _, err := ParsePostSnapshot(rawJSON(t, m), convPost, convOrigin); !errors.Is(err, ErrConversationInvalid) {
			t.Errorf("%s: got %v, want conversation_invalid", name, err)
		}
	}
}

func TestValidateMembers_Conversation(t *testing.T) {
	both := convMC(ProfileShareLifecycle1, ProfileConversation1)
	if err := ValidateMembers(bootstrapShare(t, convSnapshot()), both); err != nil {
		t.Fatalf("bootstrap refused under the profile: %v", err)
	}
	if err := ValidateMembers(bootstrapShare(t, convSnapshot()), convMC(ProfileShareLifecycle1)); !errors.Is(err, ErrProfileNotNegotiated) {
		t.Fatalf("bootstrap without conversation-1: %v", err)
	}
	withAudience := bootstrapShare(t, convSnapshot())
	withAudience.Extra[MemberAudience] = rawJSON(t, convShare)
	if err := ValidateMembers(withAudience, both); !errors.Is(err, ErrConversationInvalid) {
		t.Fatalf("a bootstrap carrying aa:audience: %v", err)
	}
	if err := ValidateMembers(conversationCreate(t, convShare), both); err != nil {
		t.Fatalf("comment refused under the profile: %v", err)
	}
	if err := ValidateMembers(conversationCreate(t, convShare), convMC(ProfileShareLifecycle1)); !errors.Is(err, ErrProfileNotNegotiated) {
		t.Fatalf("comment without conversation-1: %v", err)
	}
	if err := ValidateMembers(conversationCreate(t, "https://studio-c.example/activities/1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"), both); !errors.Is(err, ErrConversationInvalid) {
		t.Fatalf("aa:audience off the sender origin: %v", err)
	}
	reply := conversationCreate(t, convShare)
	reply.ID = convOrigin + "/activities/4e5f6a7b-8c9d-4e0f-9a1b-2c3d4e5f6a7b"
	reply.Extra[MemberInReplyTo] = rawJSON(t, convOrigin+"/comments/abc")
	if err := ValidateMembers(reply, both); !errors.Is(err, ErrConversationInvalid) {
		t.Fatalf("inReplyTo that is not a Create id: %v", err)
	}
}

func TestWireMembers_ConversationNeverStripped(t *testing.T) {
	payload := rawJSON(t, map[string]any{"object_type": "Note", "content": "Nice lighting.", "target_uri": convPost,
		MemberAudience: convShare})
	has := func(tokens ...string) func(string) bool {
		return func(tok string) bool {
			for _, x := range tokens {
				if x == tok {
					return true
				}
			}
			return false
		}
	}
	out, err := WireMembers(ActivityCreate, "comment", payload, has(ProfileShareLifecycle1, ProfileConversation1))
	if err != nil || string(out[MemberAudience]) != `"`+convShare+`"` {
		t.Fatalf("aa:audience not projected under the profile: %v %v", out, err)
	}
	if _, err := WireMembers(ActivityCreate, "comment", payload, has(ProfileShareLifecycle1)); !errors.Is(err, ErrNotFederated) {
		t.Fatalf("aa:audience without the profile must be refused, never stripped: %v", err)
	}
	plain := rawJSON(t, map[string]any{"object_type": "Note", "content": "Nice lighting.", "target_uri": convPost})
	if out, err := WireMembers(ActivityCreate, "comment", plain, has(ProfileShareLifecycle1)); err != nil || out[MemberAudience] != nil {
		t.Fatalf("a v1 comment changed: %v %v", out, err)
	}
}

func TestConversationLogicalDigest(t *testing.T) {
	base := conversationCreate(t, convShare)
	d0, err := ConversationLogicalDigest(base)
	if err != nil {
		t.Fatal(err)
	}
	other := conversationCreate(t, convOrigin+"/activities/2c8e7a1f-4d3b-4e6a-9f0c-1a2b3c4d5e6f")
	other.Signature = &Signature{Type: SignatureAlgEd25519, PublicKey: convAlice + "#main-key", Value: "AAAA"}
	if d, _ := ConversationLogicalDigest(other); d != d0 {
		t.Fatal("aa:audience or the signature changed the logical digest")
	}
	changed := conversationCreate(t, convShare)
	changed.Extra[MemberContent] = rawJSON(t, "Altered.")
	if d, _ := ConversationLogicalDigest(changed); d == d0 {
		t.Fatal("other content kept the logical digest")
	}
	addressed := conversationCreate(t, convShare)
	addressed.To = []string{"https://studio-b.example/users/bob"}
	if d, _ := ConversationLogicalDigest(addressed); d == d0 {
		t.Fatal("other addressing kept the logical digest")
	}
}

// commentFollowUp is an edit (content set) or a retraction of the comment
// convCreate delivered, under aa:audience.
func commentFollowUp(t *testing.T, typ ActivityType, audience string) *Envelope {
	env := &Envelope{Context: ContextV1, Type: typ, ID: convOrigin + "/activities/5f6a7b8c-9d0e-4f1a-8b2c-3d4e5f6a7b8c",
		Actor: convAlice, Published: time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC), Object: convCreate,
		Extra: map[string]json.RawMessage{MemberObjectType: rawJSON(t, "Note"), MemberAudience: rawJSON(t, audience)}}
	if typ == ActivityUpdate {
		env.Extra[MemberContent] = rawJSON(t, "Nice lighting, and the shadows.")
	}
	return env
}

func TestValidateMembers_ConversationCommentFollowUp(t *testing.T) {
	both := convMC(ProfileShareLifecycle1, ProfileConversation1)
	for _, typ := range []ActivityType{ActivityUpdate, ActivityDelete} {
		env := commentFollowUp(t, typ, convShare)
		if !IsConversationCommentFollowUp(env) || !IsConversationActivity(env) {
			t.Fatalf("%s with aa:audience is not classified as a conversation follow-up", typ)
		}
		if err := ValidateMembers(env, both); err != nil {
			t.Fatalf("%s refused under the profile: %v", typ, err)
		}
		if err := ValidateMembers(commentFollowUp(t, typ, convShare), convMC(ProfileShareLifecycle1)); !errors.Is(err, ErrProfileNotNegotiated) {
			t.Fatalf("%s without conversation-1: %v", typ, err)
		}
		if err := ValidateMembers(commentFollowUp(t, typ, "https://studio-c.example/activities/1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"), both); !errors.Is(err, ErrConversationInvalid) {
			t.Fatalf("%s with aa:audience off the sender origin: %v", typ, err)
		}
		if err := ValidateMembers(commentFollowUp(t, typ, convCreate), both); !errors.Is(err, ErrConversationInvalid) {
			t.Fatalf("%s whose aa:audience is its own object: %v", typ, err)
		}
		plain := commentFollowUp(t, typ, convShare)
		delete(plain.Extra, MemberAudience)
		if IsConversationCommentFollowUp(plain) || IsConversationActivity(plain) {
			t.Fatalf("a v1 %s is classified as a conversation follow-up", typ)
		}
		if err := ValidateMembers(plain, convMC(ProfileShareLifecycle1)); err != nil {
			t.Fatalf("a v1 %s of a comment changed: %v", typ, err)
		}
	}
	// An edit still needs its content, under the profile too.
	noContent := commentFollowUp(t, ActivityUpdate, convShare)
	delete(noContent.Extra, MemberContent)
	if err := ValidateMembers(noContent, both); err == nil {
		t.Fatal("an edit without content was admitted")
	}
}

func TestWireMembers_ConversationCommentFollowUp(t *testing.T) {
	has := func(tokens ...string) func(string) bool {
		return func(tok string) bool {
			for _, x := range tokens {
				if x == tok {
					return true
				}
			}
			return false
		}
	}
	for _, typ := range []ActivityType{ActivityUpdate, ActivityDelete} {
		local := map[string]any{"object_type": "Note", "target_post_id": "6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d",
			"create_activity_uri": convCreate, MemberAudience: convShare}
		if typ == ActivityUpdate {
			local["content"] = "Nice lighting, and the shadows."
		}
		out, err := WireMembers(typ, "comment", rawJSON(t, local), has(ProfileShareLifecycle1, ProfileConversation1))
		if err != nil || string(out[MemberAudience]) != `"`+convShare+`"` || string(out[MemberObjectType]) != `"Note"` {
			t.Fatalf("%s: aa:audience not projected under the profile: %v %v", typ, out, err)
		}
		if _, leaked := out["target_post_id"]; leaked {
			t.Fatalf("%s: a local payload key went on the wire: %v", typ, out)
		}
		if _, err := WireMembers(typ, "comment", rawJSON(t, local), has(ProfileShareLifecycle1)); !errors.Is(err, ErrNotFederated) {
			t.Fatalf("%s: aa:audience without the profile must be refused, never stripped: %v", typ, err)
		}
		delete(local, MemberAudience)
		if out, err := WireMembers(typ, "comment", rawJSON(t, local), has(ProfileShareLifecycle1)); err != nil || out[MemberAudience] != nil {
			t.Fatalf("a v1 %s changed: %v %v", typ, out, err)
		}
	}
}

// postRevision is a revision of convPost (an Update carrying aa:post and
// aa:audience, §16.8), signed by its author.
func postRevision(t *testing.T, audience string, snap map[string]any) *Envelope {
	return &Envelope{Context: ContextV1, Type: ActivityUpdate, ID: convOrigin + "/activities/6a7b8c9d-0e1f-4a2b-9c3d-4e5f6a7b8c9d",
		Actor: convAlice, Published: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), Object: convPost,
		Extra: map[string]json.RawMessage{MemberPost: rawJSON(t, snap), MemberAudience: rawJSON(t, audience)}}
}

func TestValidateMembers_ConversationPostRevision(t *testing.T) {
	both := convMC(ProfileShareLifecycle1, ProfileConversation1)
	revised := func() map[string]any {
		s := convSnapshot()
		s["updated"], s["title"] = "2026-12-08T11:59:00Z", "Harbour, revised"
		return s
	}
	env := postRevision(t, convShare, revised())
	if !IsConversationPostRevision(env) || !IsConversationActivity(env) || IsConversationCommentFollowUp(env) {
		t.Fatal("an Update carrying aa:post is not classified as a revision of the post")
	}
	if err := ValidateMembers(env, both); err != nil {
		t.Fatalf("a revision refused under the profile: %v", err)
	}
	if err := ValidateMembers(postRevision(t, convShare, revised()), convMC(ProfileShareLifecycle1)); !errors.Is(err, ErrProfileNotNegotiated) {
		t.Fatalf("a revision without conversation-1: %v", err)
	}
	if err := ValidateMembers(postRevision(t, convShare, revised()), convMC(ProfileConversation1)); !errors.Is(err, ErrProfileNotNegotiated) {
		t.Fatalf("a revision without share-lifecycle-1: %v", err)
	}
	invalid := map[string]func(e *Envelope){
		"object_type":              func(e *Envelope) { e.Extra[MemberObjectType] = rawJSON(t, "Note") },
		"no aa:audience":           func(e *Envelope) { delete(e.Extra, MemberAudience) },
		"aa:audience not a string": func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, 7) },
		"aa:audience its own id":   func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, e.ID) },
		"aa:audience off the origin": func(e *Envelope) {
			e.Extra[MemberAudience] = rawJSON(t, "https://studio-c.example/activities/1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed")
		},
		"aa:audience not an activity": func(e *Envelope) {
			e.Extra[MemberAudience] = rawJSON(t, convPost)
		},
		"object not a post": func(e *Envelope) { e.Object = convOrigin + "/assets/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" },
		"object off the origin": func(e *Envelope) {
			e.Object = "https://studio-c.example/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
		},
		"snapshot of another post": func(e *Envelope) {
			s := revised()
			s["id"] = convOrigin + "/posts/7a2c3d4e-5f6a-4b7c-8d9e-0f1a2b3c4d5e"
			e.Extra[MemberPost] = rawJSON(t, s)
		},
		"snapshot with an extra key": func(e *Envelope) {
			s := revised()
			s["mature"] = false
			e.Extra[MemberPost] = rawJSON(t, s)
		},
		"snapshot without a key": func(e *Envelope) {
			s := revised()
			delete(s, "commentsEnabled")
			e.Extra[MemberPost] = rawJSON(t, s)
		},
		"snapshot updated before published": func(e *Envelope) {
			s := revised()
			s["updated"] = "2026-12-08T08:59:59Z"
			e.Extra[MemberPost] = rawJSON(t, s)
		},
		"signed by another actor than the author": func(e *Envelope) { e.Actor = convOrigin + "/users/bob" },
		"id off the origin": func(e *Envelope) {
			e.ID = "https://studio-c.example/activities/6a7b8c9d-0e1f-4a2b-9c3d-4e5f6a7b8c9d"
		},
	}
	for name, mutate := range invalid {
		e := postRevision(t, convShare, revised())
		mutate(e)
		if err := ValidateMembers(e, both); !errors.Is(err, ErrConversationInvalid) {
			t.Errorf("%s: %v; want conversation_invalid", name, err)
		}
	}
	// Archival and v1 comment Updates are unchanged.
	plain := commentFollowUp(t, ActivityUpdate, convShare)
	delete(plain.Extra, MemberAudience)
	if IsConversationPostRevision(plain) {
		t.Fatal("a v1 comment edit is classified as a revision of a post")
	}
	if err := ValidateMembers(plain, convMC(ProfileShareLifecycle1)); err != nil {
		t.Fatalf("a v1 comment edit changed: %v", err)
	}
	// aa:post on another type is still undefined there.
	create := conversationCreate(t, convShare)
	create.Extra[MemberPost] = rawJSON(t, revised())
	if IsConversationPostRevision(create) {
		t.Fatal("a Create carrying aa:post is classified as a revision")
	}
	if err := ValidateMembers(create, both); !errors.Is(err, ErrUnknownField) {
		t.Fatalf("aa:post on a Create: %v", err)
	}
}

func TestConversationLogicalDigest_PostRevision(t *testing.T) {
	d0, err := ConversationLogicalDigest(postRevision(t, convShare, convSnapshot()))
	if err != nil {
		t.Fatal(err)
	}
	other := postRevision(t, convOrigin+"/activities/2c8e7a1f-4d3b-4e6a-9f0c-1a2b3c4d5e6f", convSnapshot())
	if d, _ := ConversationLogicalDigest(other); d != d0 {
		t.Fatal("aa:audience changed a revision's logical digest")
	}
	s := convSnapshot()
	s["title"] = "Harbour, altered"
	if d, _ := ConversationLogicalDigest(postRevision(t, convShare, s)); d == d0 {
		t.Fatal("another snapshot kept a revision's logical digest")
	}
}

// postRevisionRecord is a post Update's local record as posts UpdatePost
// stores it: the local members plus the captured snapshot.
func postRevisionRecord(t *testing.T, snap map[string]any) []byte {
	t.Helper()
	return rawJSON(t, map[string]any{"object_type": "aa:Post", "title": "Harbour", "visibility": "public",
		PostRevisionCaptureKey: snap})
}

// withBuilt is record as the delivery worker hands it to WireMembers: the
// capture copied into aa:post, and the route's aa:audience.
func withBuilt(t *testing.T, record []byte, audience string) []byte {
	t.Helper()
	var local map[string]json.RawMessage
	if err := json.Unmarshal(record, &local); err != nil {
		t.Fatal(err)
	}
	local[MemberPost] = local[PostRevisionCaptureKey]
	local[MemberAudience] = rawJSON(t, audience)
	return rawJSON(t, local)
}

// TestFederated_PostRevisionCapture: an Update of a post federates only
// with a valid public capture; every other post Update stays local, and
// the other Updates are decided as before.
func TestFederated_PostRevisionCapture(t *testing.T) {
	if !Federated(ActivityUpdate, "post", postRevisionRecord(t, convSnapshot())) {
		t.Fatal("a captured public revision is not federated")
	}
	if _, snap, ok := PostRevisionCapture(postRevisionRecord(t, convSnapshot())); !ok || snap.ID != convPost || snap.AttributedTo != convAlice {
		t.Fatalf("capture %+v (%v)", snap, ok)
	}
	local := []map[string]any{
		{"object_type": "aa:Post", "title": "Harbour", "visibility": "public"},
		nil,
	}
	for _, p := range local {
		if Federated(ActivityUpdate, "post", rawJSON(t, p)) {
			t.Fatalf("a post Update without a capture is federated: %v", p)
		}
	}
	bad := map[string]func(s map[string]any){
		"team":               func(s map[string]any) { s["sensitivity"] = "team" },
		"restricted":         func(s map[string]any) { s["sensitivity"] = "restricted" },
		"an extra key":       func(s map[string]any) { s["visibility"] = "public" },
		"a missing key":      func(s map[string]any) { delete(s, "commentsEnabled") },
		"author off origin":  func(s map[string]any) { s["attributedTo"] = "https://studio-c.example/users/alice" },
		"not a post":         func(s map[string]any) { s["id"] = convOrigin + "/assets/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" },
		"not UTC":            func(s map[string]any) { s["updated"] = "2026-12-08T09:00:00+01:00" },
		"title out of bound": func(s map[string]any) { s["title"] = strings.Repeat("x", PostSnapshotTitleMaxRunes+1) },
	}
	for name, mutate := range bad {
		s := convSnapshot()
		mutate(s)
		if Federated(ActivityUpdate, "post", postRevisionRecord(t, s)) {
			t.Errorf("%s: an invalid capture is federated", name)
		}
	}
	if Federated(ActivityUpdate, "post", rawJSON(t, map[string]any{PostRevisionCaptureKey: "not an object"})) {
		t.Error("a capture that is not an object is federated")
	}
	// Separation: a capture never makes another type or kind federate.
	if Federated(ActivityCreate, "post", postRevisionRecord(t, convSnapshot())) ||
		Federated(ActivityDelete, "post", postRevisionRecord(t, convSnapshot())) ||
		Federated(ActivityUpdate, "collection", postRevisionRecord(t, convSnapshot())) {
		t.Fatal("a capture federates another activity")
	}
}

// TestWireMembers_PostRevision: a revision projects to exactly aa:post
// (byte for byte the capture) and aa:audience, under conversation-1 only,
// with no object_type and none of the local record; the stored record
// alone, a built aa:post other than the capture, or a capture on another
// type is refused. The projected envelope passes the receiver's checks.
func TestWireMembers_PostRevision(t *testing.T) {
	both := func(tok string) bool { return tok == ProfileConversation1 || tok == ProfileShareLifecycle1 }
	record := postRevisionRecord(t, convSnapshot())
	payload := withBuilt(t, record, convShare)
	wire, err := WireMembers(ActivityUpdate, "post", payload, both)
	if err != nil {
		t.Fatalf("WireMembers: %v", err)
	}
	if len(wire) != 2 {
		t.Fatalf("members %v, want exactly aa:post and aa:audience", wire)
	}
	capture, _, _ := PostRevisionCapture(payload)
	if string(wire[MemberPost]) != string(capture) {
		t.Fatalf("aa:post %s is not the capture %s", wire[MemberPost], capture)
	}
	var audience string
	if json.Unmarshal(wire[MemberAudience], &audience) != nil || audience != convShare {
		t.Fatalf("aa:audience %s", wire[MemberAudience])
	}
	env := &Envelope{Context: ContextV1, Type: ActivityUpdate, ID: convOrigin + "/activities/7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4e",
		Actor: convAlice, Object: convPost, Published: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), Extra: wire}
	if err := ValidateMembers(env, convMC(ProfileShareLifecycle1, ProfileConversation1)); err != nil {
		t.Fatalf("the projected revision fails the receiver's checks: %v", err)
	}

	for name, tc := range map[string]struct {
		payload []byte
		neg     func(string) bool
		profile bool
	}{
		"the stored record alone": {record, both, false},
		"no conversation-1":       {payload, func(tok string) bool { return tok == ProfileShareLifecycle1 }, true},
		"no share-lifecycle-1":    {payload, func(tok string) bool { return tok == ProfileConversation1 }, true},
		"no aa:audience": {func() []byte {
			var m map[string]json.RawMessage
			_ = json.Unmarshal(payload, &m)
			delete(m, MemberAudience)
			return rawJSON(t, m)
		}(), both, false},
		"aa:post rebuilt with other text": {func() []byte {
			var m map[string]json.RawMessage
			_ = json.Unmarshal(payload, &m)
			s := convSnapshot()
			s["title"] = "Later"
			m[MemberPost] = rawJSON(t, s)
			return rawJSON(t, m)
		}(), both, false},
	} {
		_, err := WireMembers(ActivityUpdate, "post", tc.payload, tc.neg)
		if !errors.Is(err, ErrNotFederated) || errors.Is(err, ErrProfileNotNegotiated) != tc.profile {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A capture on any other activity is refused, never projected.
	comment := rawJSON(t, map[string]any{"create_activity_uri": convCreate, "content": "Edited.",
		PostRevisionCaptureKey: convSnapshot()})
	if _, err := WireMembers(ActivityUpdate, "comment", comment, both); !errors.Is(err, ErrNotFederated) {
		t.Fatalf("a comment edit carrying a capture: %v", err)
	}
}

// postRetraction is a retraction of convPost (a Delete carrying
// aa:audience and no object_type, §16.8), signed by its author.
func postRetraction(t *testing.T, audience string) *Envelope {
	return &Envelope{Context: ContextV1, Type: ActivityDelete, ID: convOrigin + "/activities/7b8c9d0e-1f2a-4b3c-8d4e-5f6a7b8c9d0e",
		Actor: convAlice, Published: time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC), Object: convPost,
		Extra: map[string]json.RawMessage{MemberAudience: rawJSON(t, audience)}}
}

// TestValidateMembers_ConversationPostRetraction: a Delete of a post
// carrying aa:audience and nothing else is a retraction of the post under
// both profiles only; every identity rule is conversation_invalid; a
// comment's Delete, an asset's withdrawal and a v1 Delete are unchanged.
func TestValidateMembers_ConversationPostRetraction(t *testing.T) {
	both := convMC(ProfileShareLifecycle1, ProfileConversation1)
	env := postRetraction(t, convShare)
	if !IsConversationPostRetraction(env) || !IsConversationActivity(env) || IsConversationCommentFollowUp(env) ||
		IsConversationPostRevision(env) || IsConversationCreate(env) {
		t.Fatal("a Delete carrying aa:audience and no object_type is not classified as a retraction of the post")
	}
	if err := ValidateMembers(env, both); err != nil {
		t.Fatalf("a retraction refused under the profile: %v", err)
	}
	for _, only := range []string{ProfileShareLifecycle1, ProfileConversation1} {
		if err := ValidateMembers(postRetraction(t, convShare), convMC(only)); !errors.Is(err, ErrProfileNotNegotiated) {
			t.Fatalf("a retraction with only %s: %v", only, err)
		}
	}
	invalid := map[string]func(e *Envelope){
		"content":                  func(e *Envelope) { e.Extra[MemberContent] = rawJSON(t, "Gone.") },
		"aa:post":                  func(e *Envelope) { e.Extra[MemberPost] = rawJSON(t, convSnapshot()) },
		"inReplyTo":                func(e *Envelope) { e.Extra[MemberInReplyTo] = rawJSON(t, convCreate) },
		"aa:audience not a string": func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, 7) },
		"aa:audience its own id":   func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, e.ID) },
		"aa:audience off the origin": func(e *Envelope) {
			e.Extra[MemberAudience] = rawJSON(t, "https://studio-c.example/activities/1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed")
		},
		"aa:audience not an activity": func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, convPost) },
		"object not a post":           func(e *Envelope) { e.Object = convOrigin + "/assets/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" },
		"object an activity":          func(e *Envelope) { e.Object = convCreate },
		"object off the origin": func(e *Envelope) {
			e.Object = "https://studio-c.example/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
		},
		"actor not an actor": func(e *Envelope) { e.Actor = convOrigin + "/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" },
		"id off the origin": func(e *Envelope) {
			e.ID = "https://studio-c.example/activities/7b8c9d0e-1f2a-4b3c-8d4e-5f6a7b8c9d0e"
		},
		"id not an activity": func(e *Envelope) { e.ID = convOrigin + "/posts/7b8c9d0e-1f2a-4b3c-8d4e-5f6a7b8c9d0e" },
	}
	for name, mutate := range invalid {
		e := postRetraction(t, convShare)
		mutate(e)
		if err := ValidateMembers(e, both); !errors.Is(err, ErrConversationInvalid) {
			t.Errorf("%s: %v; want conversation_invalid", name, err)
		}
	}
	// Any other member is undefined on it.
	extra := postRetraction(t, convShare)
	extra.Extra[MemberScope] = rawJSON(t, "view")
	if err := ValidateMembers(extra, both); !errors.Is(err, ErrUnknownField) {
		t.Fatalf("a retraction with scope: %v", err)
	}
	// A comment's Delete (object_type "Note") is still a comment follow-up.
	comment := commentFollowUp(t, ActivityDelete, convShare)
	if IsConversationPostRetraction(comment) || !IsConversationCommentFollowUp(comment) {
		t.Fatal("a comment's Delete is classified as a retraction of the post")
	}
	if err := ValidateMembers(comment, both); err != nil {
		t.Fatalf("a comment's Delete changed: %v", err)
	}
	// An asset's withdrawal is never a retraction of the post.
	withdrawal := postRetraction(t, convShare)
	withdrawal.Extra[MemberArchivalTombstone] = rawJSON(t, map[string]any{"id": convPost})
	if IsConversationPostRetraction(withdrawal) {
		t.Fatal("a Delete carrying aa:tombstone is classified as a retraction of the post")
	}
	// A v1 Delete without aa:audience still needs its object_type.
	plain := postRetraction(t, convShare)
	delete(plain.Extra, MemberAudience)
	if IsConversationPostRetraction(plain) || IsConversationActivity(plain) {
		t.Fatal("a Delete without aa:audience is classified as a conversation activity")
	}
	if err := ValidateMembers(plain, both); !errors.Is(err, ErrInvalidMember) {
		t.Fatalf("a v1 Delete without object_type: %v", err)
	}
}

// TestConversationLogicalDigest_PostRetraction: the digest of a retraction
// does not depend on aa:audience, and does on the post it names.
func TestConversationLogicalDigest_PostRetraction(t *testing.T) {
	d0, err := ConversationLogicalDigest(postRetraction(t, convShare))
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := ConversationLogicalDigest(postRetraction(t, convOrigin+"/activities/2c8e7a1f-4d3b-4e6a-9f0c-1a2b3c4d5e6f")); d != d0 {
		t.Fatal("aa:audience changed a retraction's logical digest")
	}
	other := postRetraction(t, convShare)
	other.Object = convOrigin + "/posts/7a2c3d4e-5f6a-4b7c-8d9e-0f1a2b3c4d5e"
	if d, _ := ConversationLogicalDigest(other); d == d0 {
		t.Fatal("another post kept a retraction's logical digest")
	}
}

// TestBootstrapSnapshotAuthor: the author of a stored bootstrap aa:Share
// is its validated aa:post's attributedTo, never its grantor, and only for
// exactly that aa:Share and post; anything else names no author.
func TestBootstrapSnapshotAuthor(t *testing.T) {
	marshal := func(e *Envelope) []byte {
		t.Helper()
		b, err := e.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	share := bootstrapShare(t, convSnapshot())
	share.Actor = convOrigin + "/users/bob" // the grantor
	raw := marshal(share)
	if got := BootstrapSnapshotAuthor(raw, convShare, convPost); got != convAlice {
		t.Fatalf("author %q; want the snapshot's %s, not the grantor", got, convAlice)
	}
	legacy := bootstrapShare(t, convSnapshot())
	delete(legacy.Extra, MemberPost)
	bad := convSnapshot()
	bad["mature"] = false
	other := convOrigin + "/posts/7a2c3d4e-5f6a-4b7c-8d9e-0f1a2b3c4d5e"
	for name, got := range map[string]string{
		"another aa:Share id":        BootstrapSnapshotAuthor(raw, convCreate, convPost),
		"another post":               BootstrapSnapshotAuthor(raw, convShare, other),
		"no aa:post":                 BootstrapSnapshotAuthor(marshal(legacy), convShare, convPost),
		"a snapshot that is invalid": BootstrapSnapshotAuthor(marshal(bootstrapShare(t, bad)), convShare, convPost),
		"not an aa:Share":            BootstrapSnapshotAuthor(marshal(postRevision(t, convShare, convSnapshot())), convShare, convPost),
		"not an envelope":            BootstrapSnapshotAuthor([]byte("{"), convShare, convPost),
	} {
		if got != "" {
			t.Errorf("%s: author %q; want none", name, got)
		}
	}
}

// TestPostRetraction_FederatedAndWireMembers (#1608, sender): a Delete of a
// post is federated only with a valid retraction route in its local
// record, and projects to exactly aa:audience (the built one), under
// conversation-1 only: no object_type, no route, no title. The v1 Delete
// of a post stays local, and a route on any other activity is refused.
func TestPostRetraction_FederatedAndWireMembers(t *testing.T) {
	both := func(tok string) bool { return tok == ProfileConversation1 || tok == ProfileShareLifecycle1 }
	route := map[string]any{"peer_id": "1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed", "share_id": "3d4e5f6a-7b8c-4d9e-8f0a-1b2c3d4e5f6a", "audience": convShare}
	record := rawJSON(t, map[string]any{PostRetractionKey: route})
	if !Federated(ActivityDelete, "post", record) {
		t.Fatal("a routed retraction of a post is not federated")
	}
	for name, payload := range map[string]map[string]any{
		"the v1 Delete of a post":   {"object_type": "aa:Post", "title": "Harbour"},
		"a route with object_type":  {PostRetractionKey: route, "object_type": "aa:Post"},
		"a route with a bad peer":   {PostRetractionKey: map[string]any{"peer_id": "x", "share_id": route["share_id"], "audience": convShare}},
		"a route with http":         {PostRetractionKey: map[string]any{"peer_id": route["peer_id"], "share_id": route["share_id"], "audience": "http://studio-a.example/activities/1"}},
		"a route without its share": {PostRetractionKey: map[string]any{"peer_id": route["peer_id"], "audience": convShare}},
	} {
		if Federated(ActivityDelete, "post", rawJSON(t, payload)) {
			t.Errorf("%s is federated", name)
		}
	}
	built := rawJSON(t, map[string]any{PostRetractionKey: route, MemberAudience: convShare})
	wire, err := WireMembers(ActivityDelete, "post", built, both)
	if err != nil || len(wire) != 1 || string(wire[MemberAudience]) != string(rawJSON(t, convShare)) {
		t.Fatalf("WireMembers %v (%v); want exactly aa:audience", wire, err)
	}
	env := &Envelope{Context: ContextV1, Type: ActivityDelete, ID: convOrigin + "/activities/7b8c9d0e-1f2a-4b3c-8d4e-5f6a7b8c9d0e",
		Actor: convAlice, Object: convPost, Published: time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC), Extra: wire}
	if !IsConversationPostRetraction(env) {
		t.Fatal("the projection is not classified as a retraction of the post")
	}
	if err := ValidateMembers(env, convMC(ProfileShareLifecycle1, ProfileConversation1)); err != nil {
		t.Fatalf("the projection fails the receiver's member checks: %v", err)
	}
	if _, err := WireMembers(ActivityDelete, "post", built, func(tok string) bool { return tok == ProfileShareLifecycle1 }); !errors.Is(err, ErrNotFederated) {
		t.Fatalf("without conversation-1: %v", err)
	}
	if _, err := WireMembers(ActivityDelete, "post", record, both); !errors.Is(err, ErrNotFederated) {
		t.Fatalf("the stored record projected by itself: %v", err)
	}
	if _, err := WireMembers(ActivityUpdate, "comment", rawJSON(t, map[string]any{PostRetractionKey: route,
		"create_activity_uri": convCreate, "content": "x"}), both); !errors.Is(err, ErrNotFederated) {
		t.Fatalf("a route on a comment edit: %v", err)
	}
}

// convLike is the id of a conversation Like of convPost.
const convLike = convOrigin + "/activities/9a8b7c6d-5e4f-4a3b-9c2d-1e0f9a8b7c6d"

// conversationLike is a Like of convPost carrying aa:audience (§16.8),
// signed by alice.
func conversationLike(t *testing.T, audience string) *Envelope {
	return &Envelope{Context: ContextV1, Type: ActivityLike, ID: convLike, Actor: convAlice,
		Published: time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC), Object: convPost,
		Extra: map[string]json.RawMessage{MemberAudience: rawJSON(t, audience)}}
}

// likeUndo is an Undo of convLike carrying aa:audience (§16.8), signed by
// alice.
func likeUndo(t *testing.T, audience string) *Envelope {
	return &Envelope{Context: ContextV1, Type: ActivityUndo, ID: convOrigin + "/activities/2c3d4e5f-6a7b-4c8d-9e0f-1a2b3c4d5e6f",
		Actor: convAlice, Published: time.Date(2026, 12, 8, 14, 5, 0, 0, time.UTC), Object: convLike,
		Extra: map[string]json.RawMessage{MemberObjectType: rawJSON(t, UndoObjectTypeLike), MemberAudience: rawJSON(t, audience)}}
}

// TestValidateMembers_ConversationLike: a Like of the sender's own post
// carrying aa:audience is a conversation Like under both profiles only;
// every identity rule is conversation_invalid, no other member is defined
// on it, and the base Like of a local object (no aa:audience) is
// unchanged.
func TestValidateMembers_ConversationLike(t *testing.T) {
	both := convMC(ProfileShareLifecycle1, ProfileConversation1)
	env := conversationLike(t, convShare)
	if !IsConversationLike(env) || !IsConversationActivity(env) || IsConversationLikeUndo(env) || IsConversationCreate(env) ||
		IsConversationCommentFollowUp(env) || IsConversationPostRevision(env) || IsConversationPostRetraction(env) {
		t.Fatal("a Like carrying aa:audience is not classified as a conversation Like")
	}
	if err := ValidateMembers(env, both); err != nil {
		t.Fatalf("a conversation Like refused under the profile: %v", err)
	}
	for _, only := range []string{ProfileShareLifecycle1, ProfileConversation1} {
		if err := ValidateMembers(conversationLike(t, convShare), convMC(only)); !errors.Is(err, ErrProfileNotNegotiated) {
			t.Fatalf("a conversation Like with only %s: %v", only, err)
		}
	}
	invalid := map[string]func(e *Envelope){
		"aa:audience not a string": func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, 7) },
		"aa:audience its own id":   func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, e.ID) },
		"aa:audience off the origin": func(e *Envelope) {
			e.Extra[MemberAudience] = rawJSON(t, "https://studio-c.example/activities/1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed")
		},
		"aa:audience not an activity": func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, convPost) },
		"object not a post":           func(e *Envelope) { e.Object = convOrigin + "/assets/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" },
		"object an activity":          func(e *Envelope) { e.Object = convCreate },
		"object a post of another origin": func(e *Envelope) {
			e.Object = "https://receiver.example/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
		},
		"actor not an actor": func(e *Envelope) { e.Actor = convOrigin + "/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" },
		"id off the origin": func(e *Envelope) {
			e.ID = "https://studio-c.example/activities/9a8b7c6d-5e4f-4a3b-9c2d-1e0f9a8b7c6d"
		},
		"id not an activity": func(e *Envelope) { e.ID = convOrigin + "/posts/9a8b7c6d-5e4f-4a3b-9c2d-1e0f9a8b7c6d" },
	}
	for name, mutate := range invalid {
		e := conversationLike(t, convShare)
		mutate(e)
		if err := ValidateMembers(e, both); !errors.Is(err, ErrConversationInvalid) {
			t.Errorf("%s: %v; want conversation_invalid", name, err)
		}
	}
	for _, member := range []string{MemberContent, MemberObjectType, MemberPost, MemberInReplyTo} {
		e := conversationLike(t, convShare)
		e.Extra[member] = rawJSON(t, "x")
		if err := ValidateMembers(e, both); err == nil || errors.Is(err, ErrProfileNotNegotiated) {
			t.Errorf("a conversation Like with %s: %v; want a refusal", member, err)
		}
	}
	// The base Like of a local object: no aa:audience, not of this profile,
	// valid for any peer.
	base := conversationLike(t, convShare)
	delete(base.Extra, MemberAudience)
	base.Object = "https://receiver.example/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	if IsConversationLike(base) || IsConversationActivity(base) {
		t.Fatal("a Like without aa:audience is classified as a conversation activity")
	}
	for _, mc := range []MemberContext{both, convMC()} {
		if err := ValidateMembers(base, mc); err != nil {
			t.Fatalf("the base Like changed: %v", err)
		}
	}
}

// TestValidateMembers_ConversationLikeUndo: an Undo of a Like carrying
// aa:audience is a conversation Undo under both profiles only; its object
// is the Like's id on the sender's origin, aa:audience is neither its own
// id nor that Like's; the base Undo of a Like (no aa:audience) is
// unchanged.
func TestValidateMembers_ConversationLikeUndo(t *testing.T) {
	both := convMC(ProfileShareLifecycle1, ProfileConversation1)
	env := likeUndo(t, convShare)
	if !IsConversationLikeUndo(env) || !IsConversationActivity(env) || IsConversationLike(env) ||
		IsConversationCommentFollowUp(env) || IsConversationPostRetraction(env) {
		t.Fatal("an Undo carrying aa:audience is not classified as a conversation Undo")
	}
	if err := ValidateMembers(env, both); err != nil {
		t.Fatalf("a conversation Undo refused under the profile: %v", err)
	}
	for _, only := range []string{ProfileShareLifecycle1, ProfileConversation1} {
		if err := ValidateMembers(likeUndo(t, convShare), convMC(only)); !errors.Is(err, ErrProfileNotNegotiated) {
			t.Fatalf("a conversation Undo with only %s: %v", only, err)
		}
	}
	invalid := map[string]func(e *Envelope){
		"aa:audience its own id":   func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, e.ID) },
		"aa:audience the Like":     func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, convLike) },
		"aa:audience not a string": func(e *Envelope) { e.Extra[MemberAudience] = rawJSON(t, 7) },
		"aa:audience off the origin": func(e *Envelope) {
			e.Extra[MemberAudience] = rawJSON(t, "https://studio-c.example/activities/1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed")
		},
		"object the post, not a Like": func(e *Envelope) { e.Object = convPost },
		"actor not an actor":          func(e *Envelope) { e.Actor = convOrigin + "/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" },
	}
	for name, mutate := range invalid {
		e := likeUndo(t, convShare)
		mutate(e)
		if err := ValidateMembers(e, both); !errors.Is(err, ErrConversationInvalid) {
			t.Errorf("%s: %v; want conversation_invalid", name, err)
		}
	}
	// The base rules still apply first: the object on the actor's origin,
	// object_type exactly "Like".
	off := likeUndo(t, convShare)
	off.Object = "https://studio-c.example/activities/9a8b7c6d-5e4f-4a3b-9c2d-1e0f9a8b7c6d"
	if err := ValidateMembers(off, both); !errors.Is(err, ErrInvalidMember) {
		t.Fatalf("an Undo naming an activity of another origin: %v", err)
	}
	note := likeUndo(t, convShare)
	note.Extra[MemberObjectType] = rawJSON(t, CommentObjectType)
	if err := ValidateMembers(note, both); !errors.Is(err, ErrUnsupportedActivity) {
		t.Fatalf("an Undo of a Note: %v", err)
	}
	// The base Undo of a Like: no aa:audience, not of this profile.
	base := likeUndo(t, convShare)
	delete(base.Extra, MemberAudience)
	if IsConversationLikeUndo(base) || IsConversationActivity(base) {
		t.Fatal("an Undo without aa:audience is classified as a conversation activity")
	}
	for _, mc := range []MemberContext{both, convMC()} {
		if err := ValidateMembers(base, mc); err != nil {
			t.Fatalf("the base Undo changed: %v", err)
		}
	}
}

// TestConversationLogicalDigest_Like: the digest of a conversation Like and
// of its Undo does not depend on aa:audience, and does on what they name.
func TestConversationLogicalDigest_Like(t *testing.T) {
	for _, build := range []func(string) *Envelope{
		func(a string) *Envelope { return conversationLike(t, a) },
		func(a string) *Envelope { return likeUndo(t, a) },
	} {
		a, err1 := ConversationLogicalDigest(build(convShare))
		b, err2 := ConversationLogicalDigest(build(convCreate))
		if err1 != nil || err2 != nil || a != b {
			t.Fatalf("the digest depends on aa:audience: %v %v %s %s", err1, err2, a, b)
		}
		other := build(convShare)
		other.Object = convOrigin + "/posts/7c8d9e0f-1a2b-4c3d-8e4f-5a6b7c8d9e0f"
		if c, _ := ConversationLogicalDigest(other); c == a {
			t.Fatal("the digest does not depend on the object")
		}
	}
}

// TestWireObject_ConversationLikeOfALocalPost: a Like of a post of this
// instance bound to its local like (LocalLikeIDKey) names the post itself;
// without that binding it is never sent; an owner-directed Like keeps its
// target_uri.
func TestWireObject_ConversationLikeOfALocalPost(t *testing.T) {
	local := []byte(`{"post_title":"Harbour","like_id":"0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"}`)
	if obj, err := WireObject(ActivityLike, "post", convPost, local); err != nil || obj != convPost {
		t.Fatalf("a bound local Like: %q %v; want the post", obj, err)
	}
	for name, payload := range map[string]string{
		"no like_id":            `{"post_title":"Harbour"}`,
		"a bad like_id":         `{"post_title":"Harbour","like_id":"not-a-uuid"}`,
		"a like_id of an asset": `{"like_id":"0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"}`,
	} {
		kind := "post"
		if name == "a like_id of an asset" {
			kind = "asset"
		}
		if _, err := WireObject(ActivityLike, kind, convPost, []byte(payload)); !errors.Is(err, ErrNotFederated) {
			t.Fatalf("%s: %v; want not federated", name, err)
		}
	}
	owner := []byte(`{"post_title":"Harbour","target_uri":"https://studio-c.example/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"}`)
	if obj, err := WireObject(ActivityLike, "post", convPost, owner); err != nil || obj != "https://studio-c.example/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" {
		t.Fatalf("the owner-directed Like: %q %v", obj, err)
	}
}

// TestWireMembers_ConversationLike: a Like and its Undo carry the built
// aa:audience under both profiles only (refused without them), the Undo
// still names object_type Like, and no local record member is projected;
// the owner-directed v1 Like (target_uri) and the v1 Undo, without
// aa:audience, keep their v1 shape.
func TestWireMembers_ConversationLike(t *testing.T) {
	both := func(tok string) bool { return tok == ProfileConversation1 || tok == ProfileShareLifecycle1 }
	like := []byte(`{"post_title":"Harbour","like_id":"0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e","aa:audience":"` + convShare + `"}`)
	out, err := WireMembers(ActivityLike, "post", like, both)
	if err != nil || len(out) != 1 || string(out[MemberAudience]) != `"`+convShare+`"` {
		t.Fatalf("a conversation Like projects %v (%v); want only aa:audience", out, err)
	}
	undo := []byte(`{"target_type":"Like","target_post_id":"6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d","aa:audience":"` + convShare + `"}`)
	out, err = WireMembers(ActivityUndo, "activity", undo, both)
	if err != nil || len(out) != 2 || string(out[MemberAudience]) != `"`+convShare+`"` || string(out[MemberObjectType]) != `"Like"` {
		t.Fatalf("a conversation Undo projects %v (%v); want object_type and aa:audience", out, err)
	}
	only := func(tok string) bool { return tok == ProfileShareLifecycle1 }
	for typ, payload := range map[ActivityType][]byte{ActivityLike: like, ActivityUndo: undo} {
		kind := "post"
		if typ == ActivityUndo {
			kind = "activity"
		}
		if _, err := WireMembers(typ, kind, payload, only); !errors.Is(err, ErrProfileNotNegotiated) {
			t.Fatalf("%s with aa:audience and one profile: %v", typ, err)
		}
	}
	out, err = WireMembers(ActivityLike, "post", []byte(`{"post_title":"Harbour","target_uri":"https://studio-c.example/posts/x"}`), only)
	if err != nil || len(out) != 0 {
		t.Fatalf("the v1 Like projects %v (%v); want nothing", out, err)
	}
	out, err = WireMembers(ActivityUndo, "activity", []byte(`{"target_type":"Like"}`), only)
	if err != nil || len(out) != 1 || string(out[MemberObjectType]) != `"Like"` {
		t.Fatalf("the v1 Undo projects %v (%v); want object_type only", out, err)
	}
}

// TestWireMembers_LocalPostLikeFailsClosed: a Like bound to a local like
// with no target_uri (a Like of a post of this instance) is never
// projected without a built absolute https aa:audience, or without both
// profiles; a Like with neither has no object (WireObject refuses it); an
// owner-directed v1 Like, bound to a local like or not, keeps its v1
// shape, and no local record member is projected.
func TestWireMembers_LocalPostLikeFailsClosed(t *testing.T) {
	both := func(tok string) bool { return tok == ProfileConversation1 || tok == ProfileShareLifecycle1 }
	none := func(string) bool { return false }
	bound := `"post_title":"Harbour","like_id":"0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"`
	for name, payload := range map[string]string{
		"no aa:audience":         `{` + bound + `}`,
		"an empty aa:audience":   `{` + bound + `,"aa:audience":""}`,
		"a relative aa:audience": `{` + bound + `,"aa:audience":"/activities/x"}`,
		"an http aa:audience":    `{` + bound + `,"aa:audience":"http://studio-a.example/activities/x"}`,
		"a non-string audience":  `{` + bound + `,"aa:audience":7}`,
		"a like_id only":         `{"like_id":"0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"}`,
	} {
		if out, err := WireMembers(ActivityLike, "post", []byte(payload), both); !errors.Is(err, ErrNotFederated) {
			t.Fatalf("%s: projected %v (%v); want not federated", name, out, err)
		}
	}
	if _, err := WireObject(ActivityLike, "post", convPost, []byte(`{"post_title":"Harbour"}`)); !errors.Is(err, ErrNotFederated) {
		t.Fatalf("a Like with neither target_uri nor like_id: %v; want no object", err)
	}
	withAudience := []byte(`{` + bound + `,"aa:audience":"` + convShare + `"}`)
	if _, err := WireMembers(ActivityLike, "post", withAudience, none); !errors.Is(err, ErrProfileNotNegotiated) {
		t.Fatalf("a built aa:audience without the profiles: %v; want profile not negotiated", err)
	}
	owner := []byte(`{` + bound + `,"target_uri":"https://studio-c.example/posts/6f1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"}`)
	for name, has := range map[string]func(string) bool{"no profiles": none, "both profiles": both} {
		if out, err := WireMembers(ActivityLike, "post", owner, has); err != nil || len(out) != 0 {
			t.Fatalf("the owner-directed v1 Like bound to a local like, %s: %v (%v); want nothing", name, out, err)
		}
	}
}
