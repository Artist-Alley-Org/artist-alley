// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Conformance vectors for the proposed profile conversation-1 (spec v1
// §16.8, Implementation status S5, #1608). The profile is a draft: not
// advertised and not frozen.
//
// What this harness runs, and only this:
//
//   - The member stage of every delivery: federation.Unmarshal, then the
//     production federation.ValidateMembers with the inbox's own member
//     context (inbox.MemberContext, applying exactly what inbox.Applies
//     applies for the vector's negotiated profiles) and the synthetic
//     receiver origin https://studio-b.example, and inbox.MemberReason for
//     a refusal's §12.1 reason and HTTP status. That is stage 10a of
//     PostInbox and PostInboxBatch, before admission.
//   - A vector whose enforcement.now is "federation.ValidateMembers" is
//     refused at that stage: its expected reason and status are asserted
//     exactly.
//   - Every other vector's deliveries pass that stage, and nothing more is
//     claimed for them here: their 202, refusal at admission, repeated-id
//     answer and dispatch state need the database (#1608) and no harness
//     runs them yet.
//   - The repeated-id vector's delivery_logical_digest, through the
//     production federation.ConversationLogicalDigest. The stored digest it
//     is compared with is not recomputed: the vector carries no stored
//     envelope.

package federation_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// conversation1Vector is the on-disk shape of a conversation-1 vector
// (testdata/conformance/conversation-1/README.md). state and the dispatch
// expectations are kept raw: they are not run here.
type conversation1Vector struct {
	Description string          `json:"description"`
	Spec        string          `json:"spec"`
	Stage       string          `json:"stage"`
	Negotiated  []string        `json:"negotiated"`
	State       json.RawMessage `json:"state"`
	Deliveries  []struct {
		Ingress  string          `json:"ingress"`
		Envelope json.RawMessage `json:"envelope"`
	} `json:"deliveries"`
	Expected struct {
		Receipt []struct {
			Ingress string          `json:"ingress"`
			Outcome string          `json:"outcome"`
			Status  json.RawMessage `json:"status"`
			Reason  string          `json:"reason"`
		} `json:"receipt"`
		Dispatch              json.RawMessage `json:"dispatch"`
		DeliveryLogicalDigest string          `json:"delivery_logical_digest,omitempty"`
		StoredAfter           json.RawMessage `json:"stored_after,omitempty"`
	} `json:"expected"`
	Enforcement struct {
		Now     *string `json:"now"`
		Pending string  `json:"pending"`
		Note    string  `json:"note"`
	} `json:"enforcement"`
}

// conversation1Reasons are the §12.1 reasons a conversation-1 receipt
// gives (§16.8 answer table).
var conversation1Reasons = []string{
	string(federation.InboxStatusConversationInvalid),
	string(federation.InboxStatusAudienceRefused),
	string(federation.InboxStatusProfileNotNegotiated),
}

// conversation1Receiver is the synthetic receiver origin the vectors name
// as target_peer.
const conversation1Receiver = "https://studio-b.example"

func TestConformance_Conversation1(t *testing.T) {
	dir := filepath.Join(conformanceDir, "conversation-1")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var enforced, admitted, digests, vectors int
	for _, e := range entries {
		if e.IsDir() || e.Name() == "README.md" {
			continue
		}
		if !strings.HasSuffix(e.Name(), ".json") {
			t.Fatalf("%s: only .json vectors and the README belong here", e.Name())
		}
		vectors++
		name := strings.TrimSuffix(e.Name(), ".json")
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var v conversation1Vector
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("%s: fixture shape: %v", name, err)
		}
		t.Run(name, func(t *testing.T) {
			if v.Description == "" || !strings.Contains(v.Spec, "§16.8") {
				t.Fatal("description and a §16.8 spec reference are required")
			}
			if v.Enforcement.Pending != "#1608" {
				t.Fatalf("enforcement.pending %q must name #1608", v.Enforcement.Pending)
			}
			if !slices.Contains([]string{"receipt", "receipt+dispatch", "duplicate"}, v.Stage) {
				t.Fatalf("stage %q", v.Stage)
			}
			if len(v.Deliveries) == 0 || len(v.Expected.Receipt) != len(v.Deliveries) {
				t.Fatalf("%d deliveries, %d receipt expectations", len(v.Deliveries), len(v.Expected.Receipt))
			}
			memberStage := v.Enforcement.Now != nil
			if memberStage && *v.Enforcement.Now != "federation.ValidateMembers" {
				t.Fatalf("enforcement.now %q: this harness runs federation.ValidateMembers only", *v.Enforcement.Now)
			}
			mc := inbox.MemberContext(v.Negotiated, func(at federation.ActivityType) bool { return inbox.Applies(at, v.Negotiated) },
				conversation1Receiver)
			for i, d := range v.Deliveries {
				want := v.Expected.Receipt[i]
				if d.Ingress != want.Ingress || !slices.Contains([]string{"singleton", "batch"}, d.Ingress) {
					t.Fatalf("delivery %d: ingress %q, expected entry %q", i, d.Ingress, want.Ingress)
				}
				switch want.Outcome {
				case "accepted":
					if want.Reason != "" {
						t.Fatalf("delivery %d: an accepted receipt has no reason", i)
					}
				case "rejected":
					if !slices.Contains(conversation1Reasons, want.Reason) {
						t.Fatalf("delivery %d: reason %q is not a conversation-1 receipt reason", i, want.Reason)
					}
				default:
					t.Fatalf("delivery %d: outcome %q", i, want.Outcome)
				}
				env, err := federation.Unmarshal(d.Envelope)
				if err != nil {
					t.Fatalf("delivery %d: not a v1 envelope: %v", i, err)
				}
				merr := federation.ValidateMembers(env, mc)
				if !memberStage {
					// Only the member stage is claimed: whatever this
					// delivery's receipt is, it is decided after stage 10a.
					if merr != nil {
						status, code := inbox.MemberReason(merr)
						t.Fatalf("delivery %d: refused at the member stage (%s, %d: %v), but the vector is not a member-stage vector",
							i, status, code, merr)
					}
					continue
				}
				// A member-stage vector: refused at stage 10a, with exactly
				// the expected reason and answer.
				if want.Outcome != "rejected" || want.Reason == string(federation.InboxStatusAudienceRefused) || v.Stage == "duplicate" {
					t.Fatalf("delivery %d: an %s %q receipt (stage %s) is not decided at the member stage", i, want.Outcome, want.Reason, v.Stage)
				}
				if merr == nil {
					t.Fatalf("delivery %d: admitted at the member stage, want %s", i, want.Reason)
				}
				status, code := inbox.MemberReason(merr)
				if string(status) != want.Reason {
					t.Fatalf("delivery %d: reason %q (%v), want %q", i, status, merr, want.Reason)
				}
				switch d.Ingress {
				case "singleton":
					var got int
					if err := json.Unmarshal(want.Status, &got); err != nil || got != code {
						t.Fatalf("delivery %d: HTTP %d, vector status %s", i, code, want.Status)
					}
				case "batch":
					var got string
					if err := json.Unmarshal(want.Status, &got); err != nil || got != "rejected" {
						t.Fatalf("delivery %d: a refused batch entry is \"rejected\", vector status %s", i, want.Status)
					}
				}
			}
			if memberStage {
				enforced++
			} else {
				admitted++
			}
			if v.Expected.DeliveryLogicalDigest != "" {
				if v.Stage != "duplicate" || len(v.Deliveries) != 1 {
					t.Fatal("a delivery_logical_digest belongs to a single-delivery duplicate vector")
				}
				env, err := federation.Unmarshal(v.Deliveries[0].Envelope)
				if err != nil {
					t.Fatal(err)
				}
				got, err := federation.ConversationLogicalDigest(env)
				if err != nil || got != v.Expected.DeliveryLogicalDigest {
					t.Fatalf("delivery logical digest %s (%v), vector %s", got, err, v.Expected.DeliveryLogicalDigest)
				}
				digests++
			}
		})
	}
	// Deleting or retagging vectors must not make this pass.
	if vectors != 10 || enforced != 2 || admitted != 8 || digests != 1 {
		t.Errorf("%d vectors: %d member-stage refusals enforced, %d admitted at the member stage, %d digests; want 10, 2, 8, 1",
			vectors, enforced, admitted, digests)
	}
}
