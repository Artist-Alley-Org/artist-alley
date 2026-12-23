// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (Admission at receipt): the conversation-1
// conformance vector reject_unadmitted_share.json, run end to end
// through the production PostInbox and PostInboxBatch handlers on the
// real test database. The vector file is read as written: its hosts,
// envelopes, admitted state and expected receipts drive the test, and a
// delivery is only signed at send time (the vector omits signatures,
// conversation-1/README.md). Skips without AA_DB_PASSWORD, like every
// handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// conversation1Receiver is the receiver origin every conversation-1
// vector is written for (conversation-1/README.md).
const conversation1Receiver = "https://studio-b.example"

// receiptVector is the part of a conversation-1 vector this test reads.
// TestConformance_Conversation1 (package federation_test) loads the same
// file strictly.
type receiptVector struct {
	Stage      string   `json:"stage"`
	Negotiated []string `json:"negotiated"`
	State      struct {
		AdmittedShares []struct {
			ID         string  `json:"id"`
			Object     string  `json:"object"`
			TargetUser *string `json:"target_user"`
			Scope      string  `json:"scope"`
			Applied    bool    `json:"applied"`
			Live       bool    `json:"live"`
		} `json:"admitted_shares"`
		StoredActivities []json.RawMessage `json:"stored_activities"`
	} `json:"state"`
	Deliveries []struct {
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
		Dispatch json.RawMessage `json:"dispatch"`
	} `json:"expected"`
}

func TestConformance_Conversation1Receipt_RejectUnadmittedShare(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "conformance", "conversation-1", "reject_unadmitted_share.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v receiptVector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("vector: %v", err)
	}
	if v.Stage != "receipt" || len(v.State.AdmittedShares) != 1 || len(v.State.StoredActivities) != 0 ||
		len(v.Deliveries) != 2 || len(v.Expected.Receipt) != len(v.Deliveries) || string(v.Expected.Dispatch) != "null" {
		t.Fatalf("vector shape changed: stage=%q admitted=%d stored=%d deliveries=%d receipts=%d dispatch=%s",
			v.Stage, len(v.State.AdmittedShares), len(v.State.StoredActivities), len(v.Deliveries),
			len(v.Expected.Receipt), v.Expected.Dispatch)
	}
	admitted := v.State.AdmittedShares[0]
	if !admitted.Applied || !admitted.Live || admitted.TargetUser != nil {
		t.Fatalf("vector state: want one applied, live, peer-wide admitted share, got %+v", admitted)
	}

	// The logical envelopes, exactly as the vector writes them.
	logical := make([]*federation.Envelope, len(v.Deliveries))
	for i, d := range v.Deliveries {
		env, err := federation.Unmarshal(d.Envelope)
		if err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
		if env.Signature != nil {
			t.Fatalf("delivery %d carries a signature; the vector's envelopes are unsigned", i)
		}
		logical[i] = env
	}
	activityID := logical[0].ID
	audience := federation.ConversationAudience(logical[0])
	for i, env := range logical {
		if env.ID != activityID || federation.ConversationAudience(env) != audience {
			t.Fatalf("delivery %d: id %q audience %q; every delivery must be the same activity", i, env.ID, federation.ConversationAudience(env))
		}
	}
	if audience == "" || audience == admitted.ID || logical[0].Object != admitted.Object {
		t.Fatalf("vector: aa:audience %q must name a share other than the admitted %q, for its post %q (object %q)",
			audience, admitted.ID, admitted.Object, logical[0].Object)
	}
	sender := federation.OriginOf(logical[0].Actor)

	fx := newFixture(t)
	t.Cleanup(func() {
		_, _ = fx.pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE peer_id = $1`, fx.peerID)
	})
	// Nothing of this vector may be stored yet: a leftover row would be
	// answered from its stored row instead of being decided again.
	for _, id := range []string{admitted.ID, audience, activityID} {
		if n := fx.countRows(id); n != 0 {
			t.Fatalf("%d inbox rows already stored for %s", n, id)
		}
	}

	// The peer is the vector's sender and the receiver its studio-b
	// origin. Both come from the peer lookup and the handler, as in
	// production; the fixture's federation_peers row keeps its own
	// unique URL, which nothing on the receipt path reads.
	oldActor := fx.peerURL + "/users/alice"
	fx.peerURL = sender
	fx.actorKeys.mu.Lock()
	fx.actorKeys.keys[logical[0].Actor] = fx.actorKeys.keys[oldActor]
	fx.actorKeys.mu.Unlock()
	fx.handler = inbox.NewHandler(inbox.HandlerDeps{
		Pool: fx.q,
		Lookup: &staticPeerLookup{peerID: fx.peerID, peerURL: sender, keyID: fx.peerKeyID, pubKey: fx.peerPub,
			enabled: true, connected: true, capabilities: v.Negotiated},
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		RejectAudit:  fx.rejects.audit,
		LocalBaseURL: func(context.Context) string { return conversation1Receiver },
	})
	fx.handler.SetActorKeyResolver(fx.actorKeys)

	// The admitted share of the vector's state, received and applied
	// through the production inbox and dispatcher.
	ctx := context.Background()
	share := fx.shareEnvelope(federation.ActivityAAShare, admitted.ID, admitted.Object,
		map[string]any{"object_kind": "post", "target_peer": conversation1Receiver, "scope": admitted.Scope})
	if rr := fx.postSingle(share); rr.Code != http.StatusAccepted {
		t.Fatalf("admitted share: %d %s", rr.Code, rr.Body.String())
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
		func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
			return inbox.PeerInfo{ID: id, InstanceURL: sender, Enabled: true, Connected: true, Capabilities: v.Negotiated}, nil
		}, nil, logger)
	d.SetRegistry(inbox.BuildRegistry(d, logger))
	d.SetInboundGrants(inboundgrants.New(fx.pool, func(context.Context) string { return conversation1Receiver }, nil, nil))
	d.SetLocalBaseURL(func(context.Context) string { return conversation1Receiver })
	row, _ := fx.storedRow(admitted.ID)
	if out := d.DispatchRow(ctx, row); out != inbox.OutcomeProcessed {
		row, _ = fx.storedRow(admitted.ID)
		t.Fatalf("dispatch admitted share: %v (%v)", out, row.LastError)
	}
	var state, scope string
	var target *string
	if err := fx.pool.QueryRow(ctx, `SELECT state, scope, target_user_uri FROM federation_inbound_grants
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3`,
		fx.peerID, admitted.ID, admitted.Object).Scan(&state, &scope, &target); err != nil {
		t.Fatalf("admitted grant: %v", err)
	}
	if state != "live" || scope != admitted.Scope || target != nil {
		t.Fatalf("admitted grant: state %q scope %q target %v; want live, %s, peer-wide", state, scope, target, admitted.Scope)
	}
	before := fx.peerSnapshot(t)
	var stored struct {
		Inbox []struct {
			ActivityURI string `json:"activity_uri"`
		}
		Grants []struct {
			GrantActivityURI string `json:"grant_activity_uri"`
		}
		Posts, Comments, Waits int
	}
	if err := json.Unmarshal([]byte(before), &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Inbox) != 1 || stored.Inbox[0].ActivityURI != admitted.ID || len(stored.Grants) != 1 ||
		stored.Grants[0].GrantActivityURI != admitted.ID || stored.Posts+stored.Comments+stored.Waits != 0 {
		t.Fatalf("before the deliveries the peer must hold only the admitted share and its grant: %s", before)
	}

	for i, delivery := range v.Deliveries {
		want := v.Expected.Receipt[i]
		if want.Ingress != delivery.Ingress || want.Outcome != "rejected" {
			t.Fatalf("receipt %d: %+v does not pair a rejection with delivery ingress %q", i, want, delivery.Ingress)
		}
		// Signed only now, as a sender signs each delivery; the logical
		// content and aa:audience are exactly the vector's.
		signed := fx.signEnvelope(delivery.Envelope)
		sent, err := federation.Unmarshal(signed)
		if err != nil || sent.Signature == nil {
			t.Fatalf("%s: signed delivery: %v", delivery.Ingress, err)
		}
		wantDigest, err1 := federation.ConversationLogicalDigest(logical[i])
		gotDigest, err2 := federation.ConversationLogicalDigest(sent)
		if err1 != nil || err2 != nil || gotDigest != wantDigest || federation.ConversationAudience(sent) != audience {
			t.Fatalf("%s: the signed delivery changed the logical content (%v %v)", delivery.Ingress, err1, err2)
		}

		audits := len(fx.rejects.entries)
		switch delivery.Ingress {
		case "singleton":
			var code int
			if err := json.Unmarshal(want.Status, &code); err != nil {
				t.Fatalf("singleton status %s: %v", want.Status, err)
			}
			rr := fx.postSingle(signed)
			if rr.Code != code {
				t.Fatalf("singleton: %d %s; want %d", rr.Code, rr.Body.String(), code)
			}
			assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatus(want.Reason))
		case "batch":
			var status string
			if err := json.Unmarshal(want.Status, &status); err != nil {
				t.Fatalf("batch status %s: %v", want.Status, err)
			}
			res := fx.postBatch(signed) // requires HTTP 200 and one result
			if res[0].ActivityURI != activityID || res[0].Status != status || res[0].Reason != want.Reason {
				t.Fatalf("batch entry %+v; want %s %s for %s", res[0], status, want.Reason, activityID)
			}
		default:
			t.Fatalf("unknown ingress %q", delivery.Ingress)
		}

		// One audit entry, for this peer and this activity, naming the
		// refusal for an aa:audience that is no admitted aa:Share.
		if n := len(fx.rejects.entries) - audits; n != 1 {
			t.Fatalf("%s: %d audit entries; want 1", delivery.Ingress, n)
		}
		last := fx.rejects.last()
		if last.peerID != fx.peerID || last.reason != federation.InboxStatus(want.Reason) || last.activityURI != activityID ||
			!strings.Contains(last.msg, "names no admitted aa:Share") {
			t.Fatalf("%s: audited %+v", delivery.Ingress, *last)
		}
		// Nothing stored, applied or waiting, and the admitted grant and
		// its share row are exactly as before.
		if n := fx.countRows(activityID); n != 0 {
			t.Fatalf("%s: %d inbox rows stored for the refused delivery", delivery.Ingress, n)
		}
		if after := fx.peerSnapshot(t); after != before {
			t.Fatalf("%s: peer state changed\nbefore %s\nafter  %s", delivery.Ingress, before, after)
		}
	}
}

// peerSnapshot is everything this peer has stored: its inbox rows and
// inbound grants, and its received posts, comments and conversation
// waits, as one comparable JSON text.
func (fx *fixture) peerSnapshot(t *testing.T) string {
	t.Helper()
	var s string
	if err := fx.pool.QueryRow(context.Background(), `SELECT jsonb_build_object(
		  'inbox', (SELECT COALESCE(jsonb_agg(to_jsonb(i) ORDER BY i.activity_uri), '[]') FROM federation_inbox i WHERE i.peer_id = $1),
		  'grants', (SELECT COALESCE(jsonb_agg(to_jsonb(g) ORDER BY g.grant_activity_uri), '[]') FROM federation_inbound_grants g WHERE g.peer_id = $1),
		  'posts', (SELECT COUNT(*) FROM federation_received_posts WHERE peer_id = $1),
		  'comments', (SELECT COUNT(*) FROM federation_received_post_comments WHERE peer_id = $1),
		  'waits', (SELECT COUNT(*) FROM federation_conversation_waits WHERE peer_id = $1))::text`, fx.peerID).Scan(&s); err != nil {
		t.Fatalf("peer snapshot: %v", err)
	}
	return s
}
