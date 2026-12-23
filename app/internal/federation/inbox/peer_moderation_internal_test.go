// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: the inbound policy decision (peer_moderation.go) on validated
// envelopes, without a database: what each activity counts as, what the
// mute and each filter refuse, and what is never refused (withdrawals,
// grants, flag updates, provenance, and anything still sealed).

package inbox

import (
	"encoding/json"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

func envOf(typ federation.ActivityType, extra map[string]string) *federation.Envelope {
	env := &federation.Envelope{Type: typ, ID: "https://peer.example/activities/1", Actor: "https://peer.example/users/a",
		Object: "https://peer.example/posts/1", Extra: map[string]json.RawMessage{}}
	for k, v := range extra {
		env.Extra[k] = json.RawMessage(v)
	}
	return env
}

func TestInboundPolicy_DecisionTable(t *testing.T) {
	note := map[string]string{federation.MemberObjectType: `"Note"`}
	post := map[string]string{federation.MemberPost: `{}`}
	sealed := envOf(federation.ActivityCreate, nil)
	sealed.Encryption = &federation.EncryptionBlock{}
	withdraw := map[string]string{federation.MemberArchivalAnnotationChange: `{"create":"https://peer.example/activities/0","revision":2,"operation":"withdraw"}`}
	revise := map[string]string{federation.MemberArchivalAnnotationChange: `{"create":"https://peer.example/activities/0","revision":2,"operation":"revise"}`}
	cases := []struct {
		name string
		env  *federation.Envelope
		kind inboundKind
	}{
		{"bootstrap share with a snapshot", envOf(federation.ActivityAAShare, post), kindPostSnapshot},
		{"post revision", envOf(federation.ActivityUpdate, post), kindPostSnapshot},
		{"pure grant", envOf(federation.ActivityAAShare, nil), kindLifecycle},
		{"comment", envOf(federation.ActivityCreate, nil), kindComment},
		{"comment edit", envOf(federation.ActivityUpdate, note), kindComment},
		{"comment delete", envOf(federation.ActivityDelete, note), kindLifecycle},
		{"like", envOf(federation.ActivityLike, nil), kindReaction},
		{"undo of a like", envOf(federation.ActivityUndo, map[string]string{federation.MemberObjectType: `"Like"`}), kindLifecycle},
		{"new annotation", envOf(federation.ActivityAAAnnotation, nil), kindAnnotation},
		{"revised annotation", envOf(federation.ActivityAAAnnotation, revise), kindAnnotation},
		{"withdrawn annotation", envOf(federation.ActivityAAAnnotation, withdraw), kindLifecycle},
		{"asset version", envOf(federation.ActivityAAAssetVersion, nil), kindAssetVersion},
		{"asset create", envOf(federation.ActivityCreate, map[string]string{federation.MemberArchivalAsset: `{}`}), kindAssetVersion},
		{"asset flag update", envOf(federation.ActivityUpdate, map[string]string{federation.MemberArchivalAsset: `{}`}), kindLifecycle},
		{"asset withdrawal", envOf(federation.ActivityDelete, map[string]string{federation.MemberArchivalTombstone: `{}`}), kindLifecycle},
		{"unshare", envOf(federation.ActivityAAUnshare, nil), kindLifecycle},
		{"provenance", envOf(federation.ActivityAAProvenance, nil), kindLifecycle},
		{"still sealed", sealed, kindLifecycle},
	}
	muted := PeerInfo{InboundMuted: true}
	all := PeerInfo{InboundFilters: []string{"post_snapshots", "comments", "reactions", "annotations", "asset_versions"}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if k, _ := classifyInbound(c.env); k != c.kind {
				t.Fatalf("kind %d, want %d", k, c.kind)
			}
			if got := inboundPolicyRefusal(PeerInfo{}, c.env); got != "" {
				t.Errorf("no policy refused it: %s", got)
			}
			wantMute := federation.InboxStatus("")
			if c.kind != kindLifecycle && c.kind != kindAssetVersion {
				wantMute = federation.InboxStatusPeerMuted
			}
			if got := inboundPolicyRefusal(muted, c.env); got != wantMute {
				t.Errorf("muted: %q, want %q", got, wantMute)
			}
			wantFilter := federation.InboxStatus("")
			if c.kind != kindLifecycle {
				wantFilter = federation.InboxStatusContentFiltered
			}
			if got := inboundPolicyRefusal(all, c.env); got != wantFilter {
				t.Errorf("every filter: %q, want %q", got, wantFilter)
			}
		})
	}
}

func TestInboundPolicy_EachFilterIsItsOwnKind(t *testing.T) {
	kinds := map[string]*federation.Envelope{
		"post_snapshots": envOf(federation.ActivityAAShare, map[string]string{federation.MemberPost: `{}`}),
		"comments":       envOf(federation.ActivityCreate, nil),
		"reactions":      envOf(federation.ActivityLike, nil),
		"annotations":    envOf(federation.ActivityAAAnnotation, nil),
		"asset_versions": envOf(federation.ActivityAAAssetVersion, nil),
	}
	for filter := range kinds {
		p := PeerInfo{InboundFilters: []string{filter}}
		for k, env := range kinds {
			want := federation.InboxStatus("")
			if k == filter {
				want = federation.InboxStatusContentFiltered
			}
			if got := inboundPolicyRefusal(p, env); got != want {
				t.Errorf("filter %s on %s: %q, want %q", filter, k, got, want)
			}
		}
	}
}

func TestInboundPolicy_MatureFilterReadsOnlyTheVerifiedMember(t *testing.T) {
	p := PeerInfo{InboundFilters: []string{"mature_asset_versions"}}
	// An unverifiable aa:asset is never read as mature, whatever it says.
	unverified := envOf(federation.ActivityAAAssetVersion, map[string]string{federation.MemberArchivalAsset: `{"mature":true}`})
	if got := inboundPolicyRefusal(p, unverified); got != "" {
		t.Fatalf("an unverified asset member was read as mature: %s", got)
	}
	if got := inboundPolicyRefusal(p, envOf(federation.ActivityAAAssetVersion, nil)); got != "" {
		t.Fatalf("an asset version without a member was refused: %s", got)
	}
	// The mute never covers asset versions.
	if got := inboundPolicyRefusal(PeerInfo{InboundMuted: true}, unverified); got != "" {
		t.Fatalf("the mute refused an asset version: %s", got)
	}
}

func TestReceiptPolicyRejection_SealedIsLeftToDispatch(t *testing.T) {
	sealed := envOf(federation.ActivityLike, nil)
	sealed.Encryption = &federation.EncryptionBlock{}
	if rej := receiptPolicyRejection(PeerInfo{InboundMuted: true}, sealed, nil); rej != nil {
		t.Fatalf("a still-sealed envelope was decided at receipt: %+v", rej)
	}
	// A sealed post record opened at receipt is decided on its logical form.
	opened := envOf(federation.ActivityAAShare, map[string]string{federation.MemberPost: `{}`})
	rej := receiptPolicyRejection(PeerInfo{InboundMuted: true}, sealed, &sealedPostReceipt{logical: opened})
	if rej == nil || rej.status != federation.InboxStatusPeerMuted || rej.httpStatus != 403 || rej.message != policyMutedMessage {
		t.Fatalf("opened sealed post record: %+v, want 403 peer_muted", rej)
	}
}
