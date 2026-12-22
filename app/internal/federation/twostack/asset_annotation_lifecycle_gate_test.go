// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578: the lifecycle of a peer grantee's canvas annotation (spec v1 §17.5
// aa:annotationChange), on two production servers: B's actor signs a create,
// a revision and a withdrawal of one annotation on an asset A shared with B
// at annotate scope; each is delivered to A's inbox over HTTP signatures,
// received and dispatched by A's production inbox, and applied by A's
// receiver; A's own private IIIF manifest shows the latest revision under
// the create's stable item id, and nothing once withdrawn. An out-of-order
// revision is refused (replay), a revision after the withdrawal revives
// nothing (unknown_object), a withdrawal sent before its create suppresses
// that create, and a withdrawal after A ended the share still hides the
// author's annotation.
//
// Test-held: the revisions and withdrawals are signed here with B's actor
// key (the follow-up sender is separate, #1578); the creates are the same
// signed envelopes the existing annotation gate sends.
package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

func TestTwoStack_AssetAnnotationLifecycle(t *testing.T) {
	g := newAnnGate(t)
	ctx := context.Background()
	o := g.uploadAsset(pngBytes(t))
	g.measuredOnA(o)
	g.sealedOnA(o)
	share := g.grantWith(o, map[string]any{"scope": "annotate"})
	object := g.a.url + "/assets/" + o.asset.String()

	// send posts a signed envelope to A and waits for A's outcome.
	send := func(what string, body []byte, id, wantStatus, wantReason string) {
		t.Helper()
		if st := g.post(body); st != http.StatusAccepted {
			t.Fatalf("%s receipt: %d", what, st)
		}
		if st, reason := g.settledOnA(id); st != wantStatus || reason != wantReason {
			t.Fatalf("%s: %s %q, want %s %q", what, st, reason, wantStatus, wantReason)
		}
	}
	// change signs a revision (text set) or a withdrawal of createID.
	change := func(createID string, rev int, op, text string) (*federation.Envelope, []byte) {
		extra := map[string]any{federation.MemberArchivalAnnotationMedia: g.mediaOnA(o),
			federation.MemberArchivalAnnotationChange: map[string]any{"create": createID, "revision": rev, "operation": op}}
		if op == federation.AnnotationChangeRevise {
			extra[federation.MemberArchivalAnnotation] = annotationOf(g.canvas(o), "", text)
		}
		return g.sign(federation.ActivityAAAnnotation, g.actor, object, extra)
	}
	// shown is what A's owner reads on A's private manifest: item ids and
	// bodies of the commentary page, in order.
	shown := func() (ids, values []string, raw []byte) {
		t.Helper()
		status, _, raw := g.manifestOnA(o, true)
		var m struct {
			Items []struct {
				Annotations []struct {
					Items []struct {
						ID   string         `json:"id"`
						Body map[string]any `json:"body"`
					} `json:"items"`
				} `json:"annotations"`
			} `json:"items"`
		}
		if status != http.StatusOK || json.Unmarshal(raw, &m) != nil || len(m.Items) != 1 {
			t.Fatalf("A's manifest: %d %s", status, raw)
		}
		for _, p := range m.Items[0].Annotations {
			for _, it := range p.Items {
				ids = append(ids, it.ID)
				values = append(values, it.Body["value"].(string))
			}
		}
		return ids, values, raw
	}

	// The create, then its revision: the same item, the new text.
	create, body := g.annotate(o, "", "lifecycle text one")
	send("the create", body, create.ID, "processed", "")
	ids, values, _ := shown()
	if len(ids) != 1 || values[0] != "lifecycle text one" {
		t.Fatalf("after the create: %v", values)
	}
	item := ids[0]
	r2, body := change(create.ID, 2, federation.AnnotationChangeRevise, "lifecycle text two")
	send("revision 2", body, r2.ID, "processed", "")
	ids, values, raw := shown()
	if len(ids) != 1 || ids[0] != item || values[0] != "lifecycle text two" || strings.Contains(string(raw), "lifecycle text one") {
		t.Fatalf("after revision 2: %v %v", ids, values)
	}
	// The exact redelivery is a replay at receipt; an older revision under a
	// new id is refused at dispatch and changes nothing.
	if st := g.post(body); st == http.StatusAccepted {
		t.Fatalf("revision 2 redelivered accepted again: %d", st)
	}
	stale, body := change(create.ID, 2, federation.AnnotationChangeRevise, "lifecycle stale")
	send("a second revision 2", body, stale.ID, "rejected", string(federation.InboxStatusReplay))

	// The withdrawal: the annotation is gone from A's manifest, and a later
	// revision does not bring it back.
	w3, body := change(create.ID, 3, federation.AnnotationChangeWithdraw, "")
	send("the withdrawal", body, w3.ID, "processed", "")
	r4, body := change(create.ID, 4, federation.AnnotationChangeRevise, "lifecycle revived")
	send("a revision after the withdrawal", body, r4.ID, "rejected", string(federation.InboxStatusUnknownObject))
	ids, _, raw = shown()
	if len(ids) != 0 || strings.Contains(string(raw), "lifecycle text") || strings.Contains(string(raw), "lifecycle revived") {
		t.Fatalf("after the withdrawal A shows %v", ids)
	}

	// A withdrawal before its create: the create is received and never shown.
	late, lateBody := g.annotate(o, "", "lifecycle withdrawn early")
	early, body := change(late.ID, 2, federation.AnnotationChangeWithdraw, "")
	send("the early withdrawal", body, early.ID, "processed", "")
	send("the late create", lateBody, late.ID, "processed", "")

	// A withdrawal after A ended the share still hides the author's own.
	kept, body := g.annotate(o, "", "lifecycle after the share")
	send("another create", body, kept.ID, "processed", "")
	if _, values, _ := shown(); len(values) != 1 || values[0] != "lifecycle after the share" {
		t.Fatalf("before the revoke: %v", values)
	}
	g.revoke(share)
	wk, body := change(kept.ID, 2, federation.AnnotationChangeWithdraw, "")
	send("a withdrawal after the share ended", body, wk.ID, "processed", "")
	if ids, _, raw := shown(); len(ids) != 0 || strings.Contains(string(raw), "lifecycle") {
		t.Fatalf("at the end A shows %v", ids)
	}

	// A's ledger: one revision and three withdrawals (one early); three
	// creates kept, none changed.
	var revisions, withdrawals, creates int
	if err := g.a.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE operation = 'revise'), count(*) FILTER (WHERE operation = 'withdraw')
		FROM federation_asset_annotation_changes WHERE asset_id = $1`, o.asset).Scan(&revisions, &withdrawals); err != nil {
		t.Fatal(err)
	}
	if err := g.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_asset_annotations WHERE asset_id = $1`, o.asset).Scan(&creates); err != nil {
		t.Fatal(err)
	}
	if revisions != 1 || withdrawals != 3 || creates != 3 {
		t.Fatalf("A kept %d revisions, %d withdrawals and %d creates", revisions, withdrawals, creates)
	}
}
