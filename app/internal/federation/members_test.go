// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1580: the v1 member contract (members.go). The conformance vectors
// under testdata/conformance/members are implementation-agnostic; the
// rest pins this implementation's sender projection and its meeting
// with v0.11.1 (testdata/compat/v0.11.1).

package federation_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// memberReason maps a parse or member refusal to its §12.1 reason, so
// the vectors name reasons rather than Go sentinels.
func memberReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, federation.ErrInvalidContext):
		return string(federation.InboxStatusInvalidContext)
	case errors.Is(err, federation.ErrProfileNotNegotiated):
		return string(federation.InboxStatusProfileNotNegotiated)
	case errors.Is(err, federation.ErrArchivalInvalid):
		return string(federation.InboxStatusArchivalInvalid)
	case errors.Is(err, federation.ErrUnsupportedActivity):
		return string(federation.InboxStatusUnsupportedActivity)
	case errors.Is(err, federation.ErrUnknownField):
		return string(federation.InboxStatusUnknownField)
	case errors.Is(err, federation.ErrInvalidMember):
		return string(federation.InboxStatusInvalidMember)
	}
	return "unexpected: " + err.Error()
}

func memberCtx(negotiated, applied []string) federation.MemberContext {
	return federation.MemberContext{
		Negotiated: func(tok string) bool { return slices.Contains(negotiated, tok) },
		Applied:    func(t federation.ActivityType) bool { return slices.Contains(applied, string(t)) },
	}
}

// checkMembers is the receiver's member path: structural parse, then
// ValidateMembers.
func checkMembers(raw []byte, mc federation.MemberContext) error {
	env, err := federation.Unmarshal(raw)
	if err != nil {
		return err
	}
	return federation.ValidateMembers(env, mc)
}

func TestConformance_Members(t *testing.T) {
	dir := filepath.Join(conformanceDir, "members")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		n++
		t.Run(strings.TrimSuffix(e.Name(), ".json"), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			var v struct {
				Negotiated     []string        `json:"negotiated"`
				Applied        []string        `json:"applied"`
				Envelope       json.RawMessage `json:"envelope"`
				ExpectedReason string          `json:"expected_reason"`
			}
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatal(err)
			}
			got := memberReason(checkMembers(v.Envelope, memberCtx(v.Negotiated, v.Applied)))
			if got != v.ExpectedReason {
				t.Errorf("reason %q, want %q", got, v.ExpectedReason)
			}
		})
	}
	if n < 20 {
		t.Fatalf("only %d member vectors", n)
	}
}

func TestValidateMembers_Negotiated(t *testing.T) {
	like := []byte(`{"@context":"https://artist-alley.org/protocol/v1","type":"Like","id":"https://a.example/activities/1",
		"actor":"https://a.example/users/alice","published":"2026-11-17T10:00:00Z","object":"https://b.example/posts/1",
		"aa:asset":{}}`)
	applied := []string{"Like", "Create"}
	if got := memberReason(checkMembers(like, memberCtx(nil, applied))); got != "profile_not_negotiated" {
		t.Errorf("unnegotiated: %q", got)
	}
	// Negotiated, the member is held to the profile: an asset record
	// on a Like is archival_invalid, never accepted silently.
	if got := memberReason(checkMembers(like, memberCtx([]string{federation.ProfileArchival1}, applied))); got != "archival_invalid" {
		t.Errorf("negotiated: %q", got)
	}
}

func TestCheckDuplicateMembers(t *testing.T) {
	for doc, wantErr := range map[string]bool{
		`{"a":1,"b":{"c":[{"d":1},{"d":2}]}}`: false,
		`{"a":1,"a":1}`:                       true,
		`{"a":{"b":1,"b":2}}`:                 true,
		`{"a":[{"x":1,"x":1}]}`:               true,
		`{"a":1} {"b":2}`:                     true,
		`{"a":`:                               true,
	} {
		err := federation.CheckDuplicateMembers([]byte(doc))
		if (err != nil) != wantErr || (err != nil && !errors.Is(err, federation.ErrInvalidMember)) {
			t.Errorf("%s: err %v, want error %v", doc, err, wantErr)
		}
	}
}

// lifecycleOnly: the recipient negotiated share-lifecycle-1 and nothing
// else.
func lifecycleOnly(token string) bool { return token == federation.ProfileShareLifecycle1 }

func wireNames(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Every type the emitters produce is either projected onto its v1
// members or refused as not federated; nothing passes through as is.
func TestWireMembers(t *testing.T) {
	share := `{"share_id":"s","object_kind":"post","object_id":"o","object_uri":"u","scope":"view","peer_url":"https://b.example",` +
		`"target_user_url":"https://b.example/users/bob","expires_at":"2026-12-31T00:00:00Z","notes":"private","notes_private":true,` +
		`"previous_activity_uri":"https://a.example/activities/g1"}`
	cases := []struct {
		typ     federation.ActivityType
		kind    string
		payload string
		want    []string // nil with wantErr
		wantErr bool
	}{
		{federation.ActivityLike, "post", `{"post_title":"t"}`, []string{}, false},
		{federation.ActivityCreate, "comment", `{"object_type":"Note","inReplyTo":"https://a.example/comments/1","in_reply_to_uri":"https://a.example/comments/1","content":"c","comment_depth":2,"target_post_id":"p","target_post_title":"t"}`,
			[]string{"content", "inReplyTo", "object_type"}, false},
		// A top-level comment: the local record's inReplyTo (the post)
		// stays local (#1604).
		{federation.ActivityCreate, "comment", `{"object_type":"Note","inReplyTo":"https://a.example/posts/1","content":"c","comment_depth":1,"target_uri":"https://a.example/posts/1"}`,
			[]string{"content", "object_type"}, false},
		{federation.ActivityCreate, "comment", `{"object_type":"Note","content":"top-level"}`, []string{"content", "object_type"}, false},
		{federation.ActivityAAShare, "post", share, []string{"expires_at", "object_kind", "scope", "target_peer", "target_user"}, false},
		{federation.ActivityAAUnshare, "post", share, []string{"aa:revokes", "object_kind", "target_peer", "target_user"}, false},
		// Required member missing from the local payload.
		{federation.ActivityCreate, "comment", `{"object_type":"Note"}`, nil, true},
		{federation.ActivityAAShare, "post", `{"object_kind":"post","scope":"view"}`, nil, true},
		// Not federated in v1.
		{federation.ActivityCreate, "post", `{"object_type":"aa:Post","title":"t","visibility":"public"}`, nil, true},
		{federation.ActivityCreate, "message", `{"object_type":"Note","content":"dm","directMessage":true}`, nil, true},
		{federation.ActivityCreate, "collection", `{"object_type":"Collection","name":"n"}`, nil, true},
		{federation.ActivityUpdate, "post", `{"title":"t"}`, nil, true},
		{federation.ActivityUpdate, "user", `{"display_name":"d"}`, nil, true},
		{federation.ActivityDelete, "comment", `{"target_post_id":"p"}`, nil, true},
		// #1572: an author's Delete of a comment (it names the Create)
		// federates with object_type only; a moderator's (no Create), a
		// non-https Create id or a Delete of anything else stays local.
		{federation.ActivityDelete, "comment", `{"target_post_id":"p","object_type":"Note","create_activity_uri":"https://a.example/activities/c1"}`,
			[]string{"object_type"}, false},
		{federation.ActivityDelete, "comment", `{"create_activity_uri":"/activities/c1"}`, nil, true},
		// #1572: an author's edit of a comment federates object_type and
		// content; one naming no Create (local only) stays local.
		{federation.ActivityUpdate, "comment", `{"object_type":"Note","content":"new text","target_post_id":"p","create_activity_uri":"https://a.example/activities/c1"}`,
			[]string{"content", "object_type"}, false},
		{federation.ActivityUpdate, "comment", `{"object_type":"Note","content":"new text"}`, nil, true},
		{federation.ActivityDelete, "post", `{"create_activity_uri":"https://a.example/activities/c1"}`, nil, true},
		{federation.ActivityUndo, "activity", `{"target_post_id":"p"}`, nil, true},
		// #1572: an Undo of a Like federates with object_type only; an
		// Undo of anything else stays local.
		{federation.ActivityUndo, "activity", `{"target_post_id":"p","target_type":"Like"}`, []string{"object_type"}, false},
		{federation.ActivityUndo, "activity", `{"target_user_ref":1,"target_type":"Follow"}`, nil, true},
		{federation.ActivityUndo, "activity", `{"target_user_ref":1,"target_type":"Block"}`, nil, true},
		{federation.ActivityUndo, "post", `{"target_type":"Like"}`, nil, true},
		{federation.ActivityAdd, "collection", `{"target_name":"n"}`, nil, true},
		{federation.ActivityRemove, "collection", `{"target_name":"n"}`, nil, true},
		{federation.ActivityFollow, "user", ``, nil, true},
		{federation.ActivityAccept, "activity", ``, nil, true},
		{federation.ActivityBlock, "user", `{"target_user_ref":1}`, nil, true},
		{federation.ActivityAAAnnotation, "comment", `{"annotation_kind":"k"}`, nil, true},
	}
	// Malformed local payloads (#1580 C1): the projection is checked
	// against §7.5 before anything is signed or sealed; a bad value is
	// refused, never sent.
	base := map[string]any{"share_id": "s", "object_kind": "post", "object_id": "o", "object_uri": "u",
		"scope": "view", "peer_url": "https://b.example", "target_user_url": "https://b.example/users/bob",
		"expires_at": "2026-12-31T00:00:00Z", "notes": "private", "notes_private": true,
		"previous_activity_uri": "https://a.example/activities/g1"}
	shareWith := func(k string, v any) string {
		m := map[string]any{}
		for kk, vv := range base {
			m[kk] = vv
		}
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	for _, bad := range []struct {
		typ     federation.ActivityType
		payload string
	}{
		{federation.ActivityCreate, `{"object_type":"Note","content":""}`},
		{federation.ActivityCreate, `{"object_type":"Note","content":"   "}`},
		{federation.ActivityCreate, `{"object_type":"Note","content":7}`},
		{federation.ActivityCreate, `{"object_type":"Note","content":"` + strings.Repeat("é", 10001) + `"}`},
		{federation.ActivityCreate, `{"object_type":"Note","content":"ok","in_reply_to_uri":"/comments/1"}`},
		{federation.ActivityCreate, `{"object_type":"Note","content":"ok","in_reply_to_uri":42}`},
		{federation.ActivityAAShare, shareWith("object_kind", "spaceship")},
		{federation.ActivityAAShare, shareWith("object_kind", 3)},
		{federation.ActivityAAShare, shareWith("peer_url", "")},
		{federation.ActivityAAShare, shareWith("peer_url", "http://b.example")},
		{federation.ActivityAAShare, shareWith("peer_url", "https://b.example/inbox")},
		{federation.ActivityAAShare, shareWith("target_user_url", "bob")},
		{federation.ActivityAAShare, shareWith("scope", true)},
		{federation.ActivityAAShare, shareWith("scope", "edit")},
		{federation.ActivityAAShare, shareWith("expires_at", "tomorrow")},
		{federation.ActivityAAShare, shareWith("expires_at", 1767225600)},
		{federation.ActivityAAUnshare, shareWith("object_kind", "")},
		{federation.ActivityAAUnshare, shareWith("peer_url", "https://user@b.example")},
	} {
		if got, err := federation.WireMembers(bad.typ, map[federation.ActivityType]string{
			federation.ActivityCreate: "comment", federation.ActivityAAShare: "post", federation.ActivityAAUnshare: "post",
		}[bad.typ], []byte(bad.payload), lifecycleOnly); !errors.Is(err, federation.ErrNotFederated) || !errors.Is(err, federation.ErrInvalidMember) {
			t.Errorf("%s %.80s: members %v, err %v; want ErrNotFederated wrapping ErrInvalidMember", bad.typ, bad.payload, wireNames(got), err)
		}
	}

	for _, c := range cases {
		got, err := federation.WireMembers(c.typ, c.kind, []byte(c.payload), lifecycleOnly)
		if c.wantErr {
			if !errors.Is(err, federation.ErrNotFederated) {
				t.Errorf("%s/%s: err %v, want ErrNotFederated", c.typ, c.kind, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s/%s: %v", c.typ, c.kind, err)
			continue
		}
		if names := wireNames(got); !reflect.DeepEqual(names, c.want) {
			t.Errorf("%s/%s: members %v, want %v", c.typ, c.kind, names, c.want)
		}
		if b, _ := json.Marshal(got); strings.Contains(string(b), "private") {
			t.Errorf("%s/%s: private value on the wire: %s", c.typ, c.kind, b)
		}
	}
}

// --- v0.11.1 (testdata/compat/v0.11.1) ------------------------------------

const compatDir = "testdata/compat/v0.11.1"

func readCompat(t *testing.T, pattern string) map[string][]byte {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(compatDir, pattern))
	if err != nil || len(files) == 0 {
		t.Fatalf("no %s goldens (%v)", pattern, err)
	}
	out := map[string][]byte{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(f)] = b
	}
	return out
}

// Old sender to this receiver: what v0.11.1 put on the wire is
// refused. Its placeholder signature is malformed (#1526 refuses it at
// stage 10b), and even signed, its members would not pass (#1580).
func TestCompatV0111_SenderBytesRefused(t *testing.T) {
	for name, raw := range readCompat(t, "sender_*.json") {
		t.Run(name, func(t *testing.T) {
			var g struct {
				Envelope        json.RawMessage `json:"envelope"`
				CurrentReceiver struct {
					Signature string `json:"signature"`
					Members   string `json:"members"`
				} `json:"current_receiver"`
			}
			if err := json.Unmarshal(raw, &g); err != nil {
				t.Fatal(err)
			}
			env, err := federation.Unmarshal(g.Envelope)
			if err != nil {
				t.Fatalf("structural parse: %v", err)
			}
			_, pubPEM, _ := freshKeypair(t)
			if err := env.Verify(pubPEM); !errors.Is(err, federation.ErrSigMalformed) {
				t.Errorf("placeholder signature: %v, want ErrSigMalformed (%s)", err, g.CurrentReceiver.Signature)
			}
			got := memberReason(federation.ValidateMembers(env, memberCtx(nil, []string{"Like", "Create"})))
			if got != g.CurrentReceiver.Members {
				t.Errorf("members: %q, want %q", got, g.CurrentReceiver.Members)
			}
		})
	}
}

// This sender to an old receiver: the members sent for each local
// payload are exactly the golden ones, and they include what the
// v0.11.1 receiver reads. A v0.11.1 receiver keeps unknown members and
// checks the signature for shape only (its envelope.go Unmarshal and
// the #1526 changelog), so a Like and a comment are accepted there; its
// comment handler needs a non-blank content (handler_social.go
// extractCommentPayload at c3f6ef2e). Modelled from that source, not
// run against the old binary (#1582 runs both releases).
func TestCompatV0111_CurrentSenderMeetsOldReceiver(t *testing.T) {
	for name, raw := range readCompat(t, "current_sender_*.json") {
		t.Run(name, func(t *testing.T) {
			var g struct {
				ActivityType string                     `json:"activity_type"`
				ObjectKind   string                     `json:"object_kind"`
				LocalPayload json.RawMessage            `json:"local_payload"`
				WireMembers  map[string]json.RawMessage `json:"wire_members"`
				Sent         *bool                      `json:"sent"`
				Receiver     struct {
					Reads   []string `json:"reads"`
					Applies bool     `json:"applies"`
				} `json:"v0_11_1_receiver"`
			}
			if err := json.Unmarshal(raw, &g); err != nil {
				t.Fatal(err)
			}
			// A v0.11.1 peer never negotiated any profile.
			got, err := federation.WireMembers(federation.ActivityType(g.ActivityType), g.ObjectKind, g.LocalPayload, nil)
			if g.Sent != nil && !*g.Sent {
				// #1571: a profile-gated activity is not sent at all.
				if !errors.Is(err, federation.ErrNotFederated) || !errors.Is(err, federation.ErrProfileNotNegotiated) {
					t.Fatalf("%s to a v0.11.1 peer: members %v, err %v; want refused, profile_not_negotiated", g.ActivityType, wireNames(got), err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !jsonEqual(t, got, g.WireMembers) {
				gb, _ := json.Marshal(got)
				t.Errorf("wire members %s, want the golden %s", gb, mustMarshal(g.WireMembers))
			}
			// v0.11.1 (c3f6ef2e) inbox/handler_stub.go BuildRegistry:
			// real handlers for Like and Create (CommentHandler, which
			// needs a non-blank content); every other verb is a stub
			// that marks the row processed without applying it.
			v0111Applied := map[string]bool{"Like": true, "Create": true}
			applies := v0111Applied[g.ActivityType]
			for _, k := range g.Receiver.Reads {
				var s string
				if err := json.Unmarshal(got[k], &s); err != nil || strings.TrimSpace(s) == "" {
					if k == federation.MemberContent {
						applies = false
						t.Errorf("the v0.11.1 receiver needs a non-blank %s", k)
					}
				}
			}
			if applies != g.Receiver.Applies {
				t.Errorf("v0.11.1 applies %s: model says %v, golden says %v", g.ActivityType, applies, g.Receiver.Applies)
			}
		})
	}
}

func jsonEqual(t *testing.T, a, b map[string]json.RawMessage) bool {
	t.Helper()
	var x, y any
	_ = json.Unmarshal(mustMarshal(a), &x)
	_ = json.Unmarshal(mustMarshal(b), &y)
	return reflect.DeepEqual(x, y)
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// inlineKeyLike is a Like whose inline aa:encryptionPublicKey member is
// the given raw JSON (#1581 S1).
func inlineKeyLike(member string) []byte {
	return []byte(`{"@context":"https://artist-alley.org/protocol/v1","type":"Like",` +
		`"id":"https://a.example/activities/1","actor":"https://a.example/users/alice",` +
		`"published":"2026-11-17T10:00:00Z","object":"https://b.example/posts/1",` +
		`"signature":{"type":"Ed25519","publicKey":"https://a.example/users/alice#main-key","value":"AAAAAAAAAAAA"},` +
		`"aa:encryptionPublicKey":` + member + `}`)
}

// The strict envelope member keeps its accepted values, sentinel,
// validation order and exact error text now that its entry check is
// shared with ParseEncryptionPublicKeys (#1581 S1). The expected
// strings are the pre-refactor messages.
func TestValidateMembers_InlineEncryptionKeyUnchanged(t *testing.T) {
	const k32 = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	const k31 = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="
	const p = "federation: invalid envelope member: aa:encryptionPublicKey"
	mc := memberCtx(nil, []string{"Like", "Create"})
	for _, c := range []struct{ name, member, want string }{
		{"valid", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":1}`, ""},
		{"valid max int32", `{"version":2147483647,"publicKeyBase64":"` + k32 + `","type":"aa:X25519PublicKey"}`, ""},
		{"null", `null`, p + " is not an object"},
		{"array", `[]`, p + " is not an object"},
		{"string", `"x"`, p + " is not an object"},
		{"unknown member", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":1,"extra":1}`, p + ` has the unknown member "extra"`},
		{"unknown member before bad type", `{"type":"aa:Other","zz":1}`, p + ` has the unknown member "zz"`},
		{"missing type", `{"publicKeyBase64":"` + k32 + `","version":1}`, p + ".type must be a string"},
		{"null type", `{"type":null,"publicKeyBase64":"` + k32 + `","version":1}`, p + ".type must be a string"},
		{"wrong type", `{"type":"aa:Other","publicKeyBase64":"` + k32 + `","version":1}`, p + ".type is not aa:X25519PublicKey"},
		{"bad type before bad key", `{"type":"aa:Other","publicKeyBase64":"!","version":0}`, p + ".type is not aa:X25519PublicKey"},
		{"missing key", `{"type":"aa:X25519PublicKey","version":1}`, p + ".publicKeyBase64 must be a string"},
		{"numeric key", `{"type":"aa:X25519PublicKey","publicKeyBase64":32,"version":1}`, p + ".publicKeyBase64 must be a string"},
		{"bad base64", `{"type":"aa:X25519PublicKey","publicKeyBase64":"!!!!","version":1}`, p + ".publicKeyBase64 is not a 32-byte key"},
		{"base64url", `{"type":"aa:X25519PublicKey","publicKeyBase64":"____________________________________________","version":1}`, p + ".publicKeyBase64 is not a 32-byte key"},
		{"31 bytes", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k31 + `","version":1}`, p + ".publicKeyBase64 is not a 32-byte key"},
		{"bad key before bad version", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k31 + `","version":0}`, p + ".publicKeyBase64 is not a 32-byte key"},
		{"missing version", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `"}`, p + ".version must be an integer from 1"},
		{"null version", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":null}`, p + ".version must be an integer from 1"},
		{"zero version", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":0}`, p + ".version must be an integer from 1"},
		{"negative version", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":-1}`, p + ".version must be an integer from 1"},
		{"fractional version", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":1.5}`, p + ".version must be an integer from 1"},
		{"string version", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":"1"}`, p + ".version must be an integer from 1"},
		{"int32 overflow", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":2147483648}`, p + ".version must be an integer from 1"},
		// Duplicate names stay refused by the structural parse, before
		// the member check runs.
		{"duplicate member", `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + k32 + `","version":1,"version":2}`, `federation: invalid envelope member: duplicate member "version"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := checkMembers(inlineKeyLike(c.member), mc)
			got := ""
			if err != nil {
				got = err.Error()
				if !errors.Is(err, federation.ErrInvalidMember) {
					t.Errorf("error %v does not wrap ErrInvalidMember", err)
				}
			}
			if got != c.want {
				t.Errorf("error %q, want %q", got, c.want)
			}
		})
	}
}

// testKeyB64 is a synthetic 32-byte public key of one repeated byte, in
// standard base64 (#1581 S1).
func testKeyB64(b byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, federation.NaClBoxKeyLen))
}

// keyEntry is one aa:encryptionPublicKeys entry with a synthetic key.
func keyEntry(b byte, version int) string {
	return fmt.Sprintf(`{"type":"aa:X25519PublicKey","publicKeyBase64":%q,"version":%d}`, testKeyB64(b), version)
}

// keyList joins entries into a JSON array.
func keyList(entries ...string) string { return "[" + strings.Join(entries, ",") + "]" }

// descendingList is a list of n entries, versions n down to 1, entry i
// keyed by byte i+1.
func descendingList(n int) string {
	es := make([]string, n)
	for i := range es {
		es[i] = keyEntry(byte(i+1), n-i)
	}
	return keyList(es...)
}

func TestParseEncryptionPublicKeys_Valid(t *testing.T) {
	for _, c := range []struct {
		name     string
		raw      string
		versions []int32
	}{
		{"single current key", keyList(keyEntry(7, 1)), []int32{1}},
		{"single high version", keyList(keyEntry(7, 2147483647)), []int32{2147483647}},
		{"gaps between versions", keyList(keyEntry(1, 9), keyEntry(2, 4), keyEntry(3, 2)), []int32{9, 4, 2}},
		{"maximum size", descendingList(federation.MaxEncryptionPublicKeys), nil},
		{"members in any order and whitespace", "[ {\"version\":3,\"publicKeyBase64\":\"" + testKeyB64(1) + "\",\"type\":\"aa:X25519PublicKey\"} ,\n" + keyEntry(2, 1) + " ]", []int32{3, 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := federation.ParseEncryptionPublicKeys(json.RawMessage(c.raw))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := c.versions
			if want == nil {
				for v := federation.MaxEncryptionPublicKeys; v >= 1; v-- {
					want = append(want, int32(v))
				}
			}
			if len(got) != len(want) {
				t.Fatalf("%d entries, want %d", len(got), len(want))
			}
			var items []map[string]any
			if err := json.Unmarshal([]byte(c.raw), &items); err != nil {
				t.Fatal(err)
			}
			for i, e := range got {
				if e.Version != want[i] {
					t.Errorf("entry %d: version %d, want %d", i, e.Version, want[i])
				}
				wantKey, _ := base64.StdEncoding.DecodeString(items[i]["publicKeyBase64"].(string))
				if len(e.PublicKey) != federation.NaClBoxKeyLen || !bytes.Equal(e.PublicKey, wantKey) {
					t.Errorf("entry %d: decoded key differs from the listed key", i)
				}
			}
		})
	}
}

func TestParseEncryptionPublicKeys_Rejects(t *testing.T) {
	k := testKeyB64(9)
	k31 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, federation.NaClBoxKeyLen-1))
	k33 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, federation.NaClBoxKeyLen+1))
	entry := func(fields string) string { return "[{" + fields + "}]" }
	const L = "federation: invalid envelope member: aa:encryptionPublicKeys"
	const (
		notObject = "[0] is not an object"
		typeStr   = "[0].type is missing or not a string"
		keyStr    = "[0].publicKeyBase64 is missing or not a string"
		keyBad    = "[0].publicKeyBase64 is not a 32-byte key in standard base64"
		verBad    = "[0].version is not an integer from 1 to 2147483647"
	)
	for _, c := range []struct{ name, raw, want string }{
		{"omitted", "", L + " is absent"},
		{"whitespace only", " \n\t", L + " is absent"},
		{"null", "null", L + " is not an array"},
		{"object", `{"type":"aa:X25519PublicKey"}`, L + " is not an array"},
		{"string", `"list"`, L + " is not an array"},
		{"number", `1`, L + " is not an array"},
		{"boolean", `true`, L + " is not an array"},
		{"empty", `[]`, L + " is empty"},
		{"oversized", descendingList(federation.MaxEncryptionPublicKeys + 1), L + " has 33 entries, more than 32"},
		{"malformed JSON", `[` + keyEntry(1, 1), L + " is not valid JSON"},
		{"trailing data", keyList(keyEntry(1, 1)) + ` []`, L + " is not valid JSON"},
		{"null entry", `[null]`, L + notObject},
		{"string entry", `["x"]`, L + notObject},
		{"array entry", `[[]]`, L + notObject},
		{"number entry", `[1]`, L + notObject},
		{"bad later entry", keyList(keyEntry(1, 2), `{}`), L + "[1].type is missing or not a string"},
		{"duplicate member", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `","version":1,"version":1`), L + " repeats a member name in an object"},
		{"unknown member", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `","version":1,"id":"x"`), L + "[0] has a member other than type, publicKeyBase64 and version"},
		{"missing type", entry(`"publicKeyBase64":"` + k + `","version":1`), L + typeStr},
		{"null type", entry(`"type":null,"publicKeyBase64":"` + k + `","version":1`), L + typeStr},
		{"unsupported type", entry(`"type":"aa:Ed25519PublicKey","publicKeyBase64":"` + k + `","version":1`), L + "[0].type is not aa:X25519PublicKey"},
		{"missing key", entry(`"type":"aa:X25519PublicKey","version":1`), L + keyStr},
		{"numeric key", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":1,"version":1`), L + keyStr},
		{"invalid base64", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"not base64!","version":1`), L + keyBad},
		{"base64url alphabet", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + strings.NewReplacer("+", "-", "/", "_").Replace(testKeyB64(0xfb)) + `","version":1`), L + keyBad},
		{"unpadded", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + strings.TrimRight(k, "=") + `","version":1`), L + keyBad},
		{"31-byte key", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k31 + `","version":1`), L + keyBad},
		{"33-byte key", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k33 + `","version":1`), L + keyBad},
		{"missing version", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `"`), L + verBad},
		{"null version", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `","version":null`), L + verBad},
		{"zero version", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `","version":0`), L + verBad},
		{"negative version", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `","version":-3`), L + verBad},
		{"fractional version", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `","version":2.5`), L + verBad},
		{"string version", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `","version":"2"`), L + verBad},
		{"int32 overflow", entry(`"type":"aa:X25519PublicKey","publicKeyBase64":"` + k + `","version":2147483648`), L + verBad},
		{"repeated version", keyList(keyEntry(1, 3), keyEntry(2, 3)), L + "[1] repeats version 3"},
		{"repeated version, same key", keyList(keyEntry(1, 3), keyEntry(1, 3)), L + "[1] repeats version 3"},
		{"repeated version, not adjacent", keyList(keyEntry(1, 5), keyEntry(2, 3), keyEntry(3, 5)), L + "[2] repeats version 5"},
		{"ascending", keyList(keyEntry(1, 1), keyEntry(2, 2)), L + "[1] has version 2 after version 1; versions must decrease, current first"},
		{"current not first", keyList(keyEntry(1, 3), keyEntry(2, 1), keyEntry(3, 2)), L + "[2] has version 2 after version 1; versions must decrease, current first"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := federation.ParseEncryptionPublicKeys(json.RawMessage(c.raw))
			if err == nil {
				t.Fatalf("accepted, want %q", c.want)
			}
			if got != nil {
				t.Errorf("returned %d entries with the error, want none", len(got))
			}
			if !errors.Is(err, federation.ErrInvalidMember) {
				t.Errorf("error %v does not wrap ErrInvalidMember", err)
			}
			if err.Error() != c.want {
				t.Errorf("error %q, want %q", err.Error(), c.want)
			}
			for _, secret := range []string{k, k31, k33, testKeyB64(1), testKeyB64(2), testKeyB64(3), strings.TrimRight(k, "=")} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q carries key material", err.Error())
				}
			}
		})
	}
}

// maxListErrorLen bounds every ParseEncryptionPublicKeys message: the
// longest is the order message with two ten-digit versions.
const maxListErrorLen = 160

// List diagnostics never reflect the document: an unknown or repeated
// member name, a key-like label, a name whose escaped form is longer
// than the name, or malformed input with key-like text in it gives a
// fixed message of bounded length (#1581 S1 C1).
func TestParseEncryptionPublicKeys_DiagnosticsDoNotReflect(t *testing.T) {
	label := testKeyB64(0xa5)                   // looks like a 32-byte key
	longLabel := strings.Repeat(label, 20)      // far past quoteMember's cap
	escapes := strings.Repeat("\u0001\"\\", 40) // each byte escapes to 2 to 6 characters
	jl, _ := json.Marshal(label)
	jll, _ := json.Marshal(longLabel)
	je, _ := json.Marshal(escapes)
	ok := `"type":"aa:X25519PublicKey","publicKeyBase64":"` + testKeyB64(3) + `","version":1`
	const L = "federation: invalid envelope member: aa:encryptionPublicKeys"
	const unknown = L + "[0] has a member other than type, publicKeyBase64 and version"
	const dup = L + " repeats a member name in an object"
	const invalid = L + " is not valid JSON"
	for _, c := range []struct{ name, raw, want string }{
		{"unknown key-like name", `[{` + ok + `,` + string(jl) + `:1}]`, unknown},
		{"unknown long name", `[{` + ok + `,` + string(jll) + `:1}]`, unknown},
		{"unknown escaping name", `[{` + ok + `,` + string(je) + `:1}]`, unknown},
		{"unknown name with key-like value", `[{` + ok + `,"note":"` + label + `"}]`, unknown},
		{"duplicate key-like name", `[{` + ok + `,` + string(jl) + `:1,` + string(jl) + `:2}]`, dup},
		{"duplicate long name", `[{` + ok + `,` + string(jll) + `:1,` + string(jll) + `:2}]`, dup},
		{"duplicate escaping name", `[{` + ok + `,` + string(je) + `:1,` + string(je) + `:2}]`, dup},
		{"duplicate nested deeper", `[{` + ok + `,"x":{` + string(jl) + `:1,` + string(jl) + `:1}}]`, dup},
		{"malformed after a key-like name", `[{` + string(jl) + `:` + label + `}]`, invalid},
		{"malformed escaping text", `[{` + string(je) + ` ` + string(je) + `}]`, invalid},
		{"truncated after a key", `[{"publicKeyBase64":"` + label, invalid},
		{"key-like trailing data", keyList(keyEntry(1, 1)) + ` "` + label + `"`, invalid},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := federation.ParseEncryptionPublicKeys(json.RawMessage(c.raw))
			if err == nil || got != nil {
				t.Fatalf("got %d entries, err %v; want no entries and an error", len(got), err)
			}
			if !errors.Is(err, federation.ErrInvalidMember) {
				t.Errorf("error %v does not wrap ErrInvalidMember", err)
			}
			msg := err.Error()
			if msg != c.want {
				t.Errorf("error %q, want %q", msg, c.want)
			}
			if len(msg) > maxListErrorLen {
				t.Errorf("error is %d bytes, more than %d", len(msg), maxListErrorLen)
			}
			for _, s := range []string{label, label[:12], string(jl), escapes[:3], `\u0001`, `\x01`, `\"`, "note"} {
				if strings.Contains(msg, s) {
					t.Errorf("error %q reflects %q from the document", msg, s)
				}
			}
		})
	}
	// The bound holds for the longest fixed message too.
	_, err := federation.ParseEncryptionPublicKeys(json.RawMessage(keyList(keyEntry(1, 1), keyEntry(2, 2147483647))))
	if err == nil || len(err.Error()) > maxListErrorLen {
		t.Errorf("order error %v exceeds %d bytes", err, maxListErrorLen)
	}
}

// One entry check serves both members: the envelope member and a list
// entry accept and refuse the same objects. The envelope keeps its own
// message; the list reports the same check in fixed words (#1581 S1).
func TestParseEncryptionPublicKeys_SharesEnvelopeEntryCheck(t *testing.T) {
	mc := memberCtx(nil, []string{"Like", "Create"})
	const E = "federation: invalid envelope member: aa:encryptionPublicKey"
	const L = "federation: invalid envelope member: aa:encryptionPublicKeys[0]"
	for _, c := range []struct{ member, envWant, listWant string }{
		{keyEntry(4, 1), "", ""},
		{`{"type":"aa:X25519PublicKey","publicKeyBase64":"` + testKeyB64(4) + `","version":0}`, E + ".version must be an integer from 1", L + ".version is not an integer from 1 to 2147483647"},
		{`{"type":"aa:Other","publicKeyBase64":"` + testKeyB64(4) + `","version":1}`, E + ".type is not aa:X25519PublicKey", L + ".type is not aa:X25519PublicKey"},
		{`{"type":"aa:X25519PublicKey","publicKeyBase64":"AAAA","version":1}`, E + ".publicKeyBase64 is not a 32-byte key", L + ".publicKeyBase64 is not a 32-byte key in standard base64"},
		{`{"type":"aa:X25519PublicKey","publicKeyBase64":"` + testKeyB64(4) + `","version":1,"x":1}`, E + ` has the unknown member "x"`, L + " has a member other than type, publicKeyBase64 and version"},
		{`{"publicKeyBase64":"` + testKeyB64(4) + `","version":1}`, E + ".type must be a string", L + ".type is missing or not a string"},
		{`{"type":"aa:X25519PublicKey","version":1}`, E + ".publicKeyBase64 must be a string", L + ".publicKeyBase64 is missing or not a string"},
		{`"x"`, E + " is not an object", L + " is not an object"},
	} {
		envErr := checkMembers(inlineKeyLike(c.member), mc)
		_, listErr := federation.ParseEncryptionPublicKeys(json.RawMessage("[" + c.member + "]"))
		envGot, listGot := "", ""
		if envErr != nil {
			envGot = envErr.Error()
		}
		if listErr != nil {
			listGot = listErr.Error()
		}
		if envGot != c.envWant || listGot != c.listWant {
			t.Errorf("%s:\n envelope %q, want %q\n list     %q, want %q", c.member, envGot, c.envWant, listGot, c.listWant)
		}
	}
}

// provenanceEnvelope is the conformance vector's aa:Provenance (§17.4),
// with mutate applied to its decoded members.
func provenanceEnvelope(t *testing.T, mutate func(*federation.Envelope)) *federation.Envelope {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(conformanceDir, "archival-1", "provenance_fixity_event_roundtrip.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Envelope json.RawMessage `json:"envelope"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	env, err := federation.Unmarshal(v.Envelope)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(env)
	}
	return env
}

// TestValidateMembers_Provenance (#1577, §17.4): under archival-1 and
// original-transfer-1, with aa:Provenance applied, the plaintext carries
// exactly aa:event about an asset of the actor's origin. A sealed
// aa:Provenance has its member inside the ciphertext: at admission only the
// profile, the applied type and the outer identity are decided, and the
// verified plaintext is validated whole afterwards.
func TestValidateMembers_Provenance(t *testing.T) {
	both := []string{federation.ProfileArchival1, federation.ProfileOriginalTransfer1}
	applied := []string{string(federation.ActivityAAProvenance)}
	sealed := func(env *federation.Envelope) {
		env.Extra = map[string]json.RawMessage{}
		env.Encryption = &federation.EncryptionBlock{}
	}
	cases := []struct {
		name       string
		mutate     func(*federation.Envelope)
		negotiated []string
		applied    []string
		want       federation.InboxStatus
	}{
		{"valid event", nil, both, applied, ""},
		{"another member beside aa:event", func(e *federation.Envelope) { e.Extra["aa:note"] = json.RawMessage(`"x"`) }, both, applied, federation.InboxStatusUnknownField},
		{"object on another origin", func(e *federation.Envelope) { e.Actor = "https://studio-b.example/users/bob" }, both, applied, federation.InboxStatusInvalidMember},
		{"event about another asset", func(e *federation.Envelope) {
			e.Object = "https://studio-a.example/assets/00000000-0000-4000-8000-000000000001"
		}, both, applied, federation.InboxStatusArchivalInvalid},
		{"not applied", nil, both, nil, federation.InboxStatusUnsupportedActivity},
		{"not negotiated", nil, nil, applied, federation.InboxStatusProfileNotNegotiated},
		{"bare, no aa:event", func(e *federation.Envelope) { e.Extra = map[string]json.RawMessage{} }, both, applied, federation.InboxStatusArchivalInvalid},
		{"sealed: header only", sealed, both, applied, ""},
		{"sealed: not negotiated", sealed, nil, applied, federation.InboxStatusProfileNotNegotiated},
		{"sealed: not applied", sealed, both, nil, federation.InboxStatusUnsupportedActivity},
		{"sealed: object on another origin", func(e *federation.Envelope) {
			sealed(e)
			e.Actor = "https://studio-b.example/users/bob"
		}, both, applied, federation.InboxStatusInvalidMember},
		{"sealed: no object", func(e *federation.Envelope) {
			sealed(e)
			e.Object = ""
		}, both, applied, federation.InboxStatusInvalidMember},
		{"sealed: aa:event in clear beside the encryption block", func(e *federation.Envelope) {
			e.Encryption = &federation.EncryptionBlock{}
		}, both, applied, federation.InboxStatusInvalidMember},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := provenanceEnvelope(t, c.mutate)
			if got := memberReason(federation.ValidateMembers(env, memberCtx(c.negotiated, c.applied))); got != string(c.want) {
				t.Errorf("reason %q, want %q", got, c.want)
			}
		})
	}
	// The verified plaintext of a sealed aa:Provenance (the dispatcher
	// clears the encryption block after opening it) is validated whole: a
	// member that the header could not show is refused there.
	opened := provenanceEnvelope(t, func(e *federation.Envelope) { e.Extra["aa:note"] = json.RawMessage(`"x"`) })
	if got := memberReason(federation.ValidateMembers(opened, memberCtx(both, applied))); got != string(federation.InboxStatusUnknownField) {
		t.Errorf("opened plaintext with an extra member: %q, want unknown_field", got)
	}
	// Unrelated verbs keep their sealed admission: a sealed aa:AssetVersion
	// is still refused for its missing member (no change here).
	av := &federation.Envelope{Type: federation.ActivityAAAssetVersion, Actor: "https://studio-a.example/users/alice",
		Object: "https://studio-a.example/assets/x", Extra: map[string]json.RawMessage{}, Encryption: &federation.EncryptionBlock{}}
	if got := memberReason(federation.ValidateMembers(av, memberCtx(both, []string{string(federation.ActivityAAAssetVersion)}))); got != string(federation.InboxStatusArchivalInvalid) {
		t.Errorf("sealed aa:AssetVersion: %q, want archival_invalid (unchanged)", got)
	}
}

// #1577: an aa:Provenance of an asset is federated, sent only with
// archival-1 and original-transfer-1, and projects only the aa:event the
// delivery worker built: none of its local record's keys.
func TestWireMembers_AssetProvenance(t *testing.T) {
	event := json.RawMessage(`{"id":"https://studio-a.example/assets/a/events/e","eventType":"transfer","dateTime":"2026-12-16T00:00:00.123456Z",` +
		`"outcome":"success","object":{"asset":"https://studio-a.example/assets/a","contentUri":"cas://` + strings.Repeat("ab", 32) + `"},` +
		`"agents":[{"role":"executing-program","actor":"https://studio-a.example/federation/instance"}]}`)
	local := map[string]any{"transfer_event_id": "e", "share_id": "s", "target_peer_id": "p", "announcement_activity_id": "x",
		"object_hash": strings.Repeat("ab", 32), "sensitivity": "public", "event_uri": "https://studio-a.example/assets/a/events/e"}
	payload, _ := json.Marshal(local)
	both := func(token string) bool {
		return token == federation.ProfileArchival1 || token == federation.ProfileOriginalTransfer1
	}
	if !federation.Federated(federation.ActivityAAProvenance, "asset", payload) || federation.Federated(federation.ActivityAAProvenance, "post", payload) {
		t.Fatal("aa:Provenance is federated about an asset only")
	}
	if _, err := federation.WireMembers(federation.ActivityAAProvenance, "asset", payload, both); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("no built aa:event: %v", err)
	}
	local[federation.ProvenanceEventMemberKey] = event
	payload, _ = json.Marshal(local)
	out, err := federation.WireMembers(federation.ActivityAAProvenance, "asset", payload, both)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if len(out) != 1 || !bytes.Equal(out[federation.MemberArchivalEvent], event) {
		t.Fatalf("projected %v", out)
	}
	only := func(token string) bool { return token == federation.ProfileArchival1 }
	if _, err := federation.WireMembers(federation.ActivityAAProvenance, "asset", payload, only); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Fatalf("without original-transfer-1: %v", err)
	}
	local[federation.ProvenanceEventMemberKey] = json.RawMessage(`{"id":"x"}`)
	payload, _ = json.Marshal(local)
	if _, err := federation.WireMembers(federation.ActivityAAProvenance, "asset", payload, both); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("a malformed aa:event: %v", err)
	}
}

// #1578: aa:Annotation, plain and sealed: archival-1 required, the canvas on
// the object's origin, the object an asset of the receiver, never of the
// actor's own origin, and only aa:annotation beside the base members.
func TestValidateMembers_AssetAnnotation(t *testing.T) {
	archival := func(token string) bool { return token == federation.ProfileArchival1 }
	applied := func(t federation.ActivityType) bool { return t == federation.ActivityAAAnnotation }
	mc := federation.MemberContext{Negotiated: archival, Applied: applied, LocalOrigin: "https://studio-a.example"}
	asset := "https://studio-a.example/assets/0b8f3e2a-1c4d-4e5f-8a9b-0c1d2e3f4a5b"
	member := func(source string) json.RawMessage {
		return json.RawMessage(`{"type":"Annotation","motivation":"highlighting","body":{"type":"TextualBody","value":"look","format":"text/plain"},` +
			`"target":{"source":"` + source + `","selector":{"type":"FragmentSelector","conformsTo":"http://www.w3.org/TR/media-frags/","value":"xywh=1,2,3,4"}}}`)
	}
	canvas := "https://studio-a.example/iiif/3/asset/0b8f3e2a-1c4d-4e5f-8a9b-0c1d2e3f4a5b/manifest.json/canvas/1"
	// plain adds the required aa:annotationMedia (#1578) beside an
	// aa:annotation: version 1 of the object and some original.
	plain := func(actor, object string, extra map[string]json.RawMessage) *federation.Envelope {
		if _, ok := extra[federation.MemberArchivalAnnotation]; ok {
			extra[federation.MemberArchivalAnnotationMedia] = json.RawMessage(`{"version":"` + object + `/versions/1","contentUri":"cas://` +
				strings.Repeat("ab", 32) + `"}`)
		}
		return &federation.Envelope{Type: federation.ActivityAAAnnotation, Actor: actor, Object: object, Extra: extra}
	}
	bob := "https://studio-b.example/users/bob"
	cases := []struct {
		name string
		env  *federation.Envelope
		mc   federation.MemberContext
		want error
	}{
		{"conforming", plain(bob, asset, map[string]json.RawMessage{federation.MemberArchivalAnnotation: member(canvas)}), mc, nil},
		{"canvas on another origin", plain(bob, asset, map[string]json.RawMessage{federation.MemberArchivalAnnotation: member("https://elsewhere.example/c/1")}), mc, federation.ErrArchivalInvalid},
		{"object on the actor's own origin", plain("https://studio-a.example/users/eve", asset, map[string]json.RawMessage{federation.MemberArchivalAnnotation: member(canvas)}), mc, federation.ErrInvalidMember},
		{"object not on this instance", plain(bob, "https://studio-c.example/assets/x", map[string]json.RawMessage{federation.MemberArchivalAnnotation: member("https://studio-c.example/c/1")}), mc, federation.ErrInvalidMember},
		{"a member beside it", plain(bob, asset, map[string]json.RawMessage{federation.MemberArchivalAnnotation: member(canvas), "content": json.RawMessage(`"x"`)}), mc, federation.ErrUnknownField},
		{"no member", plain(bob, asset, nil), mc, federation.ErrArchivalInvalid},
		{"without archival-1", plain(bob, asset, map[string]json.RawMessage{federation.MemberArchivalAnnotation: member(canvas)}),
			federation.MemberContext{Applied: applied, LocalOrigin: mc.LocalOrigin}, federation.ErrProfileNotNegotiated},
		{"without its media", &federation.Envelope{Type: federation.ActivityAAAnnotation, Actor: bob, Object: asset,
			Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotation: member(canvas)}}, mc, federation.ErrArchivalInvalid},
		{"sealed", &federation.Envelope{Type: federation.ActivityAAAnnotation, Actor: bob, Object: asset, Encryption: &federation.EncryptionBlock{}}, mc, nil},
		{"sealed without archival-1", &federation.Envelope{Type: federation.ActivityAAAnnotation, Actor: bob, Object: asset, Encryption: &federation.EncryptionBlock{}},
			federation.MemberContext{Applied: applied, LocalOrigin: mc.LocalOrigin}, federation.ErrProfileNotNegotiated},
		{"sealed about the actor's own asset", &federation.Envelope{Type: federation.ActivityAAAnnotation, Actor: "https://studio-a.example/users/eve", Object: asset,
			Encryption: &federation.EncryptionBlock{}}, mc, federation.ErrInvalidMember},
	}
	for _, c := range cases {
		err := federation.ValidateMembers(c.env, c.mc)
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if x, y, w, h, ok := federation.ArchivalXYWH("xywh=1,2,3,4"); !ok || x != 1 || y != 2 || w != 3 || h != 4 {
		t.Errorf("xywh: %d %d %d %d %v", x, y, w, h, ok)
	}
	if _, _, _, _, ok := federation.ArchivalXYWH("t=1,2"); ok {
		t.Error("a time selector parsed as a region")
	}
}

// #1578: a holder's canvas annotation of a received asset is federated, and
// projected to exactly its two recorded members under archival-1; a
// whiteboard annotation of a local post (a comment-kind activity) stays
// local, and nothing local reaches the wire.
func TestWireMembers_CanvasAnnotation(t *testing.T) {
	object := "https://studio-a.example/assets/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c"
	annotation := json.RawMessage(`{"type":"Annotation","motivation":"commenting","body":{"type":"TextualBody","value":"x","format":"text/plain"},` +
		`"target":{"source":"https://studio-a.example/iiif/3/asset/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c/manifest.json/canvas/1"}}`)
	media := json.RawMessage(`{"version":"` + object + `/versions/3","contentUri":"cas://` + strings.Repeat("ab", 32) + `"}`)
	local := map[string]any{"target_uri": object, "target_peer_id": "p", "target_received_asset_id": "r", "target_mature": false,
		federation.CanvasAnnotationMemberKey: annotation, federation.CanvasAnnotationMediaKey: media}
	payload, _ := json.Marshal(local)
	archival := func(token string) bool { return token == federation.ProfileArchival1 }

	if !federation.Federated(federation.ActivityAAAnnotation, "asset", payload) {
		t.Fatal("a canvas annotation of an asset is federated")
	}
	whiteboard, _ := json.Marshal(map[string]any{"annotation_kind": "whiteboard", "target_post_id": "p", "target_post_uri": "https://studio-b.example/posts/p"})
	for name, c := range map[string]struct {
		kind    string
		payload []byte
	}{
		"a whiteboard annotation of a local post": {"comment", whiteboard},
		"a whiteboard kind with the members":      {"comment", payload},
		"an asset without the members":            {"asset", whiteboard},
		"a post":                                  {"post", payload},
		"no payload":                              {"asset", nil},
	} {
		if federation.Federated(federation.ActivityAAAnnotation, c.kind, c.payload) {
			t.Errorf("%s is federated", name)
		}
		if _, err := federation.WireMembers(federation.ActivityAAAnnotation, c.kind, c.payload, archival); !errors.Is(err, federation.ErrNotFederated) {
			t.Errorf("%s projected: %v", name, err)
		}
	}
	for _, missing := range []string{federation.CanvasAnnotationMemberKey, federation.CanvasAnnotationMediaKey} {
		partial := map[string]any{}
		for k, v := range local {
			if k != missing {
				partial[k] = v
			}
		}
		p, _ := json.Marshal(partial)
		if federation.Federated(federation.ActivityAAAnnotation, "asset", p) {
			t.Errorf("without %s it is federated", missing)
		}
	}
	if _, err := federation.WireMembers(federation.ActivityAAAnnotation, "asset", payload, func(string) bool { return false }); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Fatalf("without archival-1: %v", err)
	}
	out, err := federation.WireMembers(federation.ActivityAAAnnotation, "asset", payload, archival)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || !bytes.Equal(out[federation.MemberArchivalAnnotation], annotation) || !bytes.Equal(out[federation.MemberArchivalAnnotationMedia], media) {
		t.Fatalf("projected %v", out)
	}
	if err := federation.ValidateArchivalMembers(&federation.Envelope{Type: federation.ActivityAAAnnotation, Object: object, Extra: out}, true); err != nil {
		t.Fatalf("the projection fails the receiver's check: %v", err)
	}
	if obj, err := federation.WireObject(federation.ActivityAAAnnotation, "asset", object, payload); err != nil || obj != object {
		t.Fatalf("wire object %q %v", obj, err)
	}
}

// #1578: the canvas annotation lifecycle keys are scoped to a holder's
// aa:Annotation of an asset. A create, a revision (body, media, change
// revise) and a withdrawal (media, change withdraw, no body) are federated;
// a withdrawal with a body, a revision without one or another operation is
// not, and a whiteboard annotation (object kind comment), a Like or a
// comment Create carrying the same keys is decided and projected as before.
// federation.LocalAnnotationChange reads and checks the recorded change.
func TestCanvasAnnotationLifecycleKeys(t *testing.T) {
	object := "https://studio-a.example/assets/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c"
	media := json.RawMessage(`{"version":"` + object + `/versions/1","contentUri":"cas://` + strings.Repeat("ab", 32) + `"}`)
	body := json.RawMessage(`{"type":"Annotation","motivation":"commenting","body":{"type":"TextualBody","value":"x","format":"text/plain"},` +
		`"target":{"source":"https://studio-a.example/iiif/3/asset/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c/manifest.json/canvas/1"}}`)
	actor, id := "https://studio-b.example/users/ann", "https://studio-b.example/activities/change-1"
	change := func(op string) json.RawMessage {
		return json.RawMessage(`{"create":"https://studio-b.example/activities/create-1","revision":2,"operation":"` + op + `"}`)
	}
	payload := func(kv ...any) []byte {
		m := map[string]any{"target_uri": object}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		raw, _ := json.Marshal(m)
		return raw
	}
	for name, c := range map[string]struct {
		payload []byte
		want    bool
	}{
		"a create":                  {payload(federation.CanvasAnnotationMemberKey, body, federation.CanvasAnnotationMediaKey, media), true},
		"a revision":                {payload(federation.CanvasAnnotationMemberKey, body, federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, change("revise")), true},
		"a withdrawal":              {payload(federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, change("withdraw")), true},
		"a withdrawal with a body":  {payload(federation.CanvasAnnotationMemberKey, body, federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, change("withdraw")), false},
		"a revision without a body": {payload(federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, change("revise")), false},
		"another operation":         {payload(federation.CanvasAnnotationMemberKey, body, federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, change("delete")), false},
		"a change without media":    {payload(federation.CanvasAnnotationChangeKey, change("withdraw")), false},
		"a null change":             {payload(federation.CanvasAnnotationMemberKey, body, federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, nil), false},
	} {
		if got := federation.Federated(federation.ActivityAAAnnotation, "asset", c.payload); got != c.want {
			t.Fatalf("%s: federated %v, want %v", name, got, c.want)
		}
		if federation.Federated(federation.ActivityAAAnnotation, "comment", c.payload) {
			t.Fatalf("%s: a whiteboard (comment kind) carrying it is federated", name)
		}
	}
	// A Like and a comment Create are decided and projected as before: the
	// lifecycle keys are never theirs to send.
	withKeys := payload("content", "a comment", federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, change("withdraw"))
	for _, tc := range []struct {
		t    federation.ActivityType
		kind string
	}{{federation.ActivityLike, "post"}, {federation.ActivityCreate, "comment"}} {
		if !federation.Federated(tc.t, tc.kind, withKeys) {
			t.Fatalf("%s of %s: no longer federated", tc.t, tc.kind)
		}
		out, err := federation.WireMembers(tc.t, tc.kind, withKeys, func(string) bool { return true })
		if err != nil {
			t.Fatalf("%s: %v", tc.t, err)
		}
		if _, ok := out[federation.MemberArchivalAnnotationChange]; ok {
			t.Fatalf("%s projected %s", tc.t, federation.MemberArchivalAnnotationChange)
		}
		if _, ok := out[federation.MemberArchivalAnnotationMedia]; ok {
			t.Fatalf("%s projected %s", tc.t, federation.MemberArchivalAnnotationMedia)
		}
	}

	c, present, err := federation.LocalAnnotationChange(payload(federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, change("withdraw")), actor, id)
	if err != nil || !present || c.Create != "https://studio-b.example/activities/create-1" || c.Revision != 2 || c.Operation != federation.AnnotationChangeWithdraw {
		t.Fatalf("a withdrawal's change: %+v %v %v", c, present, err)
	}
	if _, present, err := federation.LocalAnnotationChange(payload(federation.CanvasAnnotationMemberKey, body, federation.CanvasAnnotationMediaKey, media), actor, id); present || err != nil {
		t.Fatalf("a create has a change: %v %v", present, err)
	}
	for name, raw := range map[string]json.RawMessage{
		"another origin's create": json.RawMessage(`{"create":"https://studio-c.example/activities/x","revision":2,"operation":"withdraw"}`),
		"itself":                  json.RawMessage(`{"create":"` + id + `","revision":2,"operation":"withdraw"}`),
		"revision 1":              json.RawMessage(`{"create":"https://studio-b.example/activities/create-1","revision":1,"operation":"withdraw"}`),
	} {
		if _, present, err := federation.LocalAnnotationChange(payload(federation.CanvasAnnotationMediaKey, media, federation.CanvasAnnotationChangeKey, raw), actor, id); !present || !errors.Is(err, federation.ErrNotFederated) {
			t.Fatalf("%s: %v %v, want a refusal", name, present, err)
		}
	}
}
