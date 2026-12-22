// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 gate: local abuse reports of received material, on two production
// servers with their production workers.
//
// A shares a public, published post (conversation-1 carries its snapshot)
// and a real PNG asset (archival-1, with the original, imported and verified
// by B's worker) with B, at view scope. On B, an ordinary user with no capability beyond being
// signed in (a view-only reader) reports both through B's real API. What
// the product does, and what this asserts:
//
//   - Each report is 200 with a local id; a repeat, and two identical
//     reports sent at once, are the same report: one row, the reader's, of
//     B's local record, naming A's peer row, with the trimmed note. Nothing
//     is sent anywhere: B queues no outbox row and A's inbox receives no
//     request from B while the reports are made and decided.
//   - An anonymous request is 401. After A revokes the asset share (and B
//     applies it), a report of the asset, also the reader's repeat, is the
//     read's opaque 404, and nothing is recorded.
//   - The reader and an Auditor (system.audit.read, the read-capability-only
//     staff role) cannot list or decide reports, even by calling B's REST
//     API directly; B's administrator lists both, with the note, and decides
//     them; of two concurrent opposite decisions exactly one wins (200) and
//     the other is refused (409).
//   - Exactly one submitted and one decided audit record per report, with
//     the acting user; the note is in none of them and in no reporter answer.
//
// Fixture: the archival gate's test-only advertisement (archivalGate) and
// the post and asset fixtures of the conversation and archival gates.

package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTwoStack_ModerationLocalReports(t *testing.T) {
	g := archivalGate(t)
	c := g.cluster
	conversationNegotiated(t, c)
	ctx := context.Background()
	g.runWorkers(g.a)
	g.runWorkers(g.b)

	// Received material on B: a post snapshot and a verified asset.
	post := publicPostOnA(t, c)
	postURI := c.a.url + "/posts/" + post.String()
	shareOnA(t, c, post, g.peerBonA, "view")
	var postOnB uuid.UUID
	eventually(t, "B holds the received post", func() bool {
		return c.b.pool.QueryRow(ctx, `SELECT id FROM federation_received_posts WHERE peer_id = $1 AND object_uri = $2`,
			g.peerAonB, postURI).Scan(&postOnB) == nil
	})
	o := g.uploadAsset(pngBytes(t))
	g.sealedOnA(o)
	assetShare := g.grantWith(o, map[string]any{"allow_original": true})
	anns := g.announcementsOnA(o)
	if len(anns) != 1 {
		t.Fatalf("A recorded %d announcements, want 1", len(anns))
	}
	g.recordStateOnB(anns[0], "complete")
	assetOnB := g.receivedOnB(anns[0])

	reader, _, readerTok := userOnB(t, c, "rdr", false)
	_, _, otherTok := userOnB(t, c, "oth", false)
	auditorRef, _, auditorTok := userOnB(t, c, "aud", false)
	if tag, err := c.b.pool.Exec(ctx, `INSERT INTO user_roles (user_ref, role_id) SELECT $1, id FROM roles WHERE name = 'Auditor'`, auditorRef); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("grant the Auditor role: %v", err)
	}

	// Count every request B makes to A's inbox from here on.
	var toA atomic.Int32
	c.a.setInboxFront(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodPost {
			toA.Add(1)
		}
		next.ServeHTTP(w, r)
	})
	t.Cleanup(func() { c.a.setInboxFront(nil) })
	start := time.Now()
	outboxBefore := g.countRows(c.b, `SELECT count(*) FROM federation_outbox`)

	const secret = "  the second image is a stolen commission  "
	report := func(tok, path string) (int, string, string) {
		t.Helper()
		st, body, cache := onBAs(t, c, tok, http.MethodPost, path, map[string]any{"category": "rights_violation", "note": secret})
		if tok != "" && cache != "no-store" {
			t.Errorf("%s: Cache-Control %q", path, cache)
		}
		return st, string(body), cache
	}
	postPath := "/federation/received-posts/" + postOnB.String() + "/report"
	assetPath := "/federation/received-assets/" + assetOnB + "/report"

	st, first, _ := report(readerTok, postPath)
	var receipt struct {
		ID    uuid.UUID `json:"id"`
		State string    `json:"state"`
	}
	if st != 200 || json.Unmarshal([]byte(first), &receipt) != nil || receipt.State != "open" || strings.Contains(first, "stolen") {
		t.Fatalf("the reader's post report: %d %s", st, first)
	}
	if st, again, _ := report(readerTok, postPath); st != 200 || again != first {
		t.Fatalf("a repeat: %d %s, want the same confirmation %s", st, again, first)
	}
	// Two identical asset reports at once: one report.
	var wg sync.WaitGroup
	answers := make([]string, 2)
	codes := make([]int, 2)
	for i := range answers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], answers[i], _ = report(readerTok, assetPath)
		}(i)
	}
	wg.Wait()
	if codes[0] != 200 || codes[1] != 200 || answers[0] != answers[1] {
		t.Fatalf("concurrent identical asset reports: %v %v", codes, answers)
	}
	var assetReport struct {
		ID uuid.UUID `json:"id"`
	}
	_ = json.Unmarshal([]byte(answers[0]), &assetReport)
	if st, _, _ := report("", postPath); st != 401 {
		t.Fatalf("an anonymous report: %d, want 401", st)
	}

	// Persisted: the reader's two reports, B's local records, A's peer row,
	// the trimmed note.
	type row struct {
		reporter     int64
		kind, note   string
		target, peer uuid.UUID
	}
	stored := func(id uuid.UUID) row {
		t.Helper()
		var r row
		if err := c.b.pool.QueryRow(ctx, `SELECT reporter_user_ref, target_kind, note, target_id, peer_id FROM federation_abuse_reports WHERE id = $1`,
			id).Scan(&r.reporter, &r.kind, &r.note, &r.target, &r.peer); err != nil {
			t.Fatalf("report %s: %v", id, err)
		}
		return r
	}
	want := strings.TrimSpace(secret)
	if r := stored(receipt.ID); r.reporter != reader || r.kind != "received_post" || r.target != postOnB || r.peer != g.peerAonB || r.note != want {
		t.Fatalf("post report row %+v", r)
	}
	if r := stored(assetReport.ID); r.reporter != reader || r.kind != "received_asset" || r.target.String() != assetOnB || r.peer != g.peerAonB {
		t.Fatalf("asset report row %+v", r)
	}
	if n := g.countRows(c.b, `SELECT count(*) FROM federation_abuse_reports WHERE reporter_user_ref = $1`, reader); n != 2 {
		t.Fatalf("the reader's reports: %d, want 2", n)
	}

	// The queue: system.admin only, also on direct calls.
	list := "/admin/federation/reports?state=open"
	for _, who := range []struct{ name, tok string }{{"the reader", readerTok}, {"another member", otherTok}, {"an Auditor", auditorTok}} {
		if st, body, _ := onBAs(t, c, who.tok, http.MethodGet, list, nil); st != 403 || strings.Contains(string(body), "stolen") {
			t.Errorf("%s listing reports: %d", who.name, st)
		}
		if st, _, _ := onBAs(t, c, who.tok, http.MethodPost, "/admin/federation/reports/"+receipt.ID.String()+"/decision",
			map[string]any{"decision": "dismissed"}); st != 403 {
			t.Errorf("%s deciding a report: %d", who.name, st)
		}
	}
	st, raw, _ := onBAs(t, c, c.b.token, http.MethodGet, list, nil)
	var page struct {
		Items []struct {
			ID         uuid.UUID `json:"id"`
			TargetKind string    `json:"target_kind"`
			Note       *string   `json:"note"`
			PeerID     uuid.UUID `json:"peer_id"`
		} `json:"items"`
	}
	if st != 200 || json.Unmarshal(raw, &page) != nil || strings.Contains(string(raw), "Harbour") {
		t.Fatalf("B's admin queue: %d %s", st, raw)
	}
	seen := 0
	for _, it := range page.Items {
		if (it.ID == receipt.ID || it.ID == assetReport.ID) && it.Note != nil && *it.Note == want && it.PeerID == g.peerAonB {
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("B's admin queue shows %d of the two reports with their note: %s", seen, raw)
	}
	if st, body, _ := onBAs(t, c, c.b.token, http.MethodPost, "/admin/federation/reports/"+receipt.ID.String()+"/decision",
		map[string]any{"decision": "resolved"}); st != 200 || !strings.Contains(string(body), `"state":"resolved"`) {
		t.Fatalf("resolve: %d %s", st, body)
	}
	decided := make([]int, 2)
	for i, d := range []string{"resolved", "dismissed"} {
		wg.Add(1)
		go func(i int, d string) {
			defer wg.Done()
			decided[i], _, _ = onBAs(t, c, c.b.token, http.MethodPost, "/admin/federation/reports/"+assetReport.ID.String()+"/decision", map[string]any{"decision": d})
		}(i, d)
	}
	wg.Wait()
	if !((decided[0] == 200 && decided[1] == 409) || (decided[0] == 409 && decided[1] == 200)) {
		t.Fatalf("concurrent opposite decisions: %v, want one 200 and one 409", decided)
	}

	// A ends the asset share: B applies it, and the asset can no longer be
	// reported, the reader's repeat included.
	g.revoke(assetShare)
	eventually(t, "B ends the asset grant", func() bool {
		return g.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_kind = 'asset' AND state = 'live'
			AND object_uri = $2`, g.peerAonB, c.a.url+"/assets/"+o.asset.String()) == 0
	})
	before := g.countRows(c.b, `SELECT count(*) FROM federation_abuse_reports`)
	for _, tok := range []string{readerTok, otherTok} {
		if st, body, _ := report(tok, assetPath); st != 404 || body != "{\"error\":\"received asset not found\"}\n" {
			t.Fatalf("a report after the share ended: %d %s, want the read's 404", st, body)
		}
	}
	if after := g.countRows(c.b, `SELECT count(*) FROM federation_abuse_reports`); after != before {
		t.Fatalf("refused reports wrote %d row(s)", after-before)
	}

	// Audit: one of each per report, the acting users, never the note.
	for _, id := range []uuid.UUID{receipt.ID, assetReport.ID} {
		for _, ev := range []struct {
			typ   string
			actor int64
		}{{"federation.report.submitted", reader}, {"federation.report.decided", c.b.admin}} {
			if n := g.countRows(c.b, `SELECT count(*) FROM audit_events WHERE event_type = $1 AND metadata->>'report_id' = $2 AND actor_user_ref = $3`,
				ev.typ, id.String(), ev.actor); n != 1 {
				t.Errorf("%s for %s by the acting user: %d, want 1", ev.typ, id, n)
			}
		}
	}
	if n := g.countRows(c.b, `SELECT count(*) FROM audit_events WHERE occurred_at >= $1 AND metadata::text LIKE '%stolen%'`, start); n != 0 {
		t.Fatalf("%d audit record(s) carry the note", n)
	}

	// Nothing left B: no outbox row, no request to A.
	if n := g.countRows(c.b, `SELECT count(*) FROM federation_outbox`); n != outboxBefore {
		t.Fatalf("B queued %d outbox row(s) while reports were made and decided", n-outboxBefore)
	}
	if n := toA.Load(); n != 0 {
		t.Fatalf("B sent %d request(s) to A's inbox while reports were made and decided", n)
	}
}
