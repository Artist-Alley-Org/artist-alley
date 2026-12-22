// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578: a holder on B revises and withdraws their own annotation of an
// asset A shared with B, through B's production service and outbox, and A's
// own private manifest follows, on two production servers.
//
// Every activity here is recorded by B's production operations
// (receivedassets.Handler.AnnotateReceivedAsset, ReviseReceivedAssetAnnotation
// and WithdrawReceivedAssetAnnotation; the author-facing routes are a
// separate stage), queued by B's dispatcher for A alone, checked again and
// sealed by B's delivery worker, and applied by A's production inbox and
// receiver. No follow-up packet is built by hand.
//
//   - create, revision 2 and the withdrawal reach A's manifest under the
//     create's one stable item id: the text changes, then nothing is shown;
//   - a stale expected revision, another user, a repeated withdrawal and a
//     revision after it record nothing new on B;
//   - two revisions held at A and delivered newest first: A applies the
//     newer and refuses the older one (replay); the manifest keeps the newer;
//   - a revision recorded while its create is still queued waits for the
//     create's admission without counting attempts, and is then delivered
//     and applied;
//   - a create, and a revision of it, still queued when their author
//     withdraws the annotation are refused for good at their next attempt
//     and never reach A; the withdrawal itself goes to the same peer and
//     recipient (its create was queued there), and A keeps only its minimal
//     early marker (no body), so the create is never shown;
//   - a create A accepted and applied while its acknowledgment was lost (B
//     recorded a failed attempt, not a send): the author's withdrawal still
//     reaches A and hides it at once, and the create is never sent again;
//   - after the share ends, or the record is superseded on B, a revision is
//     refused on B and the author's withdrawal is still delivered and hides
//     the annotation on A;
//   - every delivery that reaches A is sealed to the owner;
//   - the author's own routes over B's normal HTTP API (#1578): the private
//     list and one annotation, a revision with the expected revision (a
//     stale one answers 409 and records nothing), another user denied, a
//     withdrawal after the share ended (repeat-safe), every answer no-store,
//     A's manifest following under the same item id, and the author's
//     comments and likes lists unchanged.
//
// Test-only, labelled where installed: archival-1 advertised for the gate
// (archivalGate); the TEST-ONLY key bootstrap of the comment gate; A's inbox
// held with 503 while first attempts are made, or passed to A's inbox with
// A's answer replaced by 503 (a lost acknowledgment); TEST-HELD writes on B's
// database (a queued retry or a waiting row pulled forward instead of
// waiting out the backoff or the five-minute recheck; a record superseded as
// a successor would leave it).
package twostack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
)

func TestTwoStack_ReceivedAssetAnnotationLifecycleSender(t *testing.T) {
	g := archivalGate(t)
	c := g.cluster
	ctx := context.Background()
	var ownerName string
	if err := c.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, c.a.admin).Scan(&ownerName); err != nil {
		t.Fatal(err)
	}
	ownerOnA := c.a.url + "/users/" + ownerName
	annRef, annURI, annTok := userOnB(t, c, "lca", true)
	beaRef, beaURI, beaTok := userOnB(t, c, "lcb", true)
	// TEST-ONLY key bootstrap, as the comment gate's.
	cacheRemoteKey(t, c.b, g.peerAonB, ownerOnA, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, g.peerBonA, annURI, encKey(t, c.b, annRef))
	cacheRemoteKey(t, c.a, g.peerBonA, beaURI, encKey(t, c.b, beaRef))

	var (
		mu     sync.Mutex
		posted [][]byte
		hold   atomic.Bool
		lose   atomic.Bool
	)
	c.a.setInboxFront(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if hold.Load() {
			http.Error(w, "held", http.StatusServiceUnavailable)
			return
		}
		if lose.Load() {
			// A's inbox receives and keeps the delivery; its answer never
			// reaches B, which sees a failure.
			next.ServeHTTP(httptest.NewRecorder(), r)
			mu.Lock()
			posted = append(posted, raw)
			mu.Unlock()
			http.Error(w, "acknowledgment lost", http.StatusServiceUnavailable)
			return
		}
		mu.Lock()
		posted = append(posted, raw)
		mu.Unlock()
		next.ServeHTTP(w, r)
	})
	t.Cleanup(func() { c.a.setInboxFront(nil) })
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	svc := c.b.srv.ReceivedAssets()
	if svc == nil {
		t.Fatal("B has no received-asset service")
	}
	as := func(ref int64, uri string) context.Context {
		return auth.WithIdentity(ctx, &auth.Identity{UserRef: ref, Username: uri[strings.LastIndex(uri, "/")+1:], AuthMethod: "session",
			Capabilities: []string{"posts.comment"}})
	}
	ann, bea := as(annRef, annURI), as(beaRef, beaURI)

	receive := func() (original, string, string) {
		t.Helper()
		o := g.uploadAsset(pngBytes(t))
		g.sealedOnA(o)
		share := g.grantWith(o, map[string]any{"scope": "annotate", "allow_original": true})
		anns := g.announcementsOnA(o)
		if len(anns) != 1 {
			t.Fatalf("A recorded %d announcements, want 1", len(anns))
		}
		g.recordStateOnB(anns[0], "complete")
		return o, g.receivedOnB(anns[0]), share
	}
	// rowOnB is B's delivery row of uri to A's owner, "" before B's
	// dispatcher has queued it.
	rowOnB := func(uri string) (status, last string, attempts int) {
		t.Helper()
		var l *string
		err := c.b.pool.QueryRow(ctx, `SELECT x.status, x.last_error, x.attempts FROM federation_outbox x JOIN activities a ON a.id = x.activity_id
			 WHERE a.activity_uri = $1 AND x.peer_id = $2 AND x.target_user_url = $3`, uri, g.peerAonB, ownerOnA).Scan(&status, &l, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", 0
		}
		if err != nil {
			t.Fatalf("B's delivery row of %s: %v", uri, err)
		}
		if l != nil {
			last = *l
		}
		return status, last, attempts
	}
	outboxRows := func(uri string) int {
		return c.countRows(c.b, `SELECT count(*) FROM federation_outbox x JOIN activities a ON a.id = x.activity_id WHERE a.activity_uri = $1`, uri)
	}
	// pull brings B's queued delivery of uri forward (TEST-HELD) and wakes
	// B's delivery worker, which an UPDATE alone would leave to its tick.
	pull := func(uri string) {
		t.Helper()
		if _, err := c.b.pool.Exec(ctx, `UPDATE federation_outbox x SET next_attempt_at = now() FROM activities a
			 WHERE a.id = x.activity_id AND a.activity_uri = $1 AND x.status = 'queued'`, uri); err != nil {
			t.Fatal(err)
		}
		c.b.wakeOutbox(t)
	}
	// delivered waits until B sent uri to A (to the owner, one row) and A
	// settled it with want ("processed" or "rejected/<reason>").
	delivered := func(uri, want string) {
		t.Helper()
		eventually(t, "B sends "+uri, func() bool {
			st, _, _ := rowOnB(uri)
			return st == "sent"
		})
		if n := outboxRows(uri); n != 1 {
			t.Fatalf("%d delivery rows of %s, want one (A, the owner)", n, uri)
		}
		if got := settledOnA(t, c, uri); got != want {
			t.Fatalf("A settled %s as %s, want %s", uri, got, want)
		}
	}
	// failedAttempt waits for a first failed attempt of uri (A held).
	failedAttempt := func(uri string) {
		t.Helper()
		eventually(t, "a first attempt of "+uri+" fails", func() bool {
			st, _, n := rowOnB(uri)
			return st == "queued" && n >= 1
		})
	}
	// waiting waits until B deferred uri for its create, counting nothing.
	waiting := func(uri string) {
		t.Helper()
		eventually(t, uri+" waits for its create", func() bool {
			st, last, n := rowOnB(uri)
			return st == "queued" && n == 0 && strings.Contains(last, "the create is not yet delivered")
		})
	}
	refusedForGood := func(uri, why string) {
		t.Helper()
		eventually(t, "B refuses "+uri+" for good", func() bool {
			st, last, _ := rowOnB(uri)
			return st == "failed" && strings.Contains(last, why)
		})
	}
	neverOnA := func(uris ...string) {
		t.Helper()
		for _, uri := range uris {
			if n := c.countRows(c.a, `SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, uri); n != 0 {
				t.Fatalf("%s reached A's inbox", uri)
			}
		}
	}
	// shown is A's own private manifest of o, as its owner reads it: the
	// commentary items' ids and texts.
	shown := func(o original) (ids, values []string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, c.a.url+"/iiif/3/asset/"+o.asset.String()+"/manifest.json", nil)
		req.Header.Set("Authorization", "Bearer "+c.a.token)
		resp, err := (&http.Client{Transport: c.tr, Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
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
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &m) != nil || len(m.Items) != 1 {
			t.Fatalf("A's manifest: %d %s", resp.StatusCode, raw)
		}
		for _, p := range m.Items[0].Annotations {
			for _, it := range p.Items {
				ids = append(ids, it.ID)
				values = append(values, it.Body["value"].(string))
			}
		}
		return ids, values
	}
	// sealed fails unless every delivery of uri that reached A was sealed
	// and none carried marker in the clear.
	sealed := func(uri, marker string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		seen := 0
		for _, raw := range posted {
			if !bytes.Contains(raw, []byte(uri)) {
				continue
			}
			seen++
			if !bytes.Contains(raw, []byte(`"encryption"`)) || (marker != "" && bytes.Contains(raw, []byte(marker))) ||
				bytes.Contains(raw, []byte(`"aa:annotationChange"`)) {
				t.Fatalf("B sent %s to A without sealing it", uri)
			}
		}
		if seen == 0 {
			t.Fatalf("no delivery of %s reached A", uri)
		}
	}
	revise := func(who context.Context, id, create string, expected int64, text string) (receivedassets.AnnotationChangeRecorded, error) {
		return svc.ReviseReceivedAssetAnnotation(who, uuid.MustParse(id), receivedassets.AnnotationRevision{Create: create, ExpectedRevision: expected,
			Annotation: receivedassets.AnnotationInput{Text: text}})
	}
	annotationsOnB := func() int {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE activity_type = 'aa:Annotation' AND actor_user_ref IN ($1, $2)`, annRef, beaRef)
	}

	t.Run("create, revisions and the withdrawal follow on A's manifest under one item id", func(t *testing.T) {
		o, id, _ := receive()
		create, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(id), receivedassets.AnnotationInput{Text: "lc-one-1578"})
		if err != nil {
			t.Fatal(err)
		}
		delivered(create, "processed")
		ids, values := shown(o)
		if len(ids) != 1 || values[0] != "lc-one-1578" {
			t.Fatalf("after the create A shows %v", values)
		}
		item := ids[0]

		r2, err := revise(ann, id, create, 1, "lc-two-1578")
		if err != nil || r2.Revision != 2 {
			t.Fatalf("revision 2: %+v %v", r2, err)
		}
		delivered(r2.ActivityURI, "processed")
		if ids, values = shown(o); len(ids) != 1 || ids[0] != item || values[0] != "lc-two-1578" {
			t.Fatalf("after revision 2 A shows %v %v, want %s", ids, values, item)
		}

		// Refused on B, nothing recorded.
		before := annotationsOnB()
		if _, err := revise(ann, id, create, 1, "lc-stale"); !errors.Is(err, receivedassets.ErrAnnotationRevisionConflict) {
			t.Fatalf("a stale expected revision: %v", err)
		}
		if _, err := revise(bea, id, create, 0, "lc-not-yours"); !errors.Is(err, receivedassets.ErrAnnotationNotFound) {
			t.Fatalf("another user's revision: %v", err)
		}
		if _, err := svc.WithdrawReceivedAssetAnnotation(bea, uuid.MustParse(id), create); !errors.Is(err, receivedassets.ErrAnnotationNotFound) {
			t.Fatalf("another user's withdrawal: %v", err)
		}
		if n := annotationsOnB(); n != before {
			t.Fatalf("refusals recorded on B: %d -> %d", before, n)
		}

		// Two revisions held at A, then delivered newest first: A keeps the
		// newer one and refuses the older (replay).
		hold.Store(true)
		r3, err := revise(ann, id, create, 2, "lc-three-1578")
		if err != nil {
			hold.Store(false)
			t.Fatal(err)
		}
		failedAttempt(r3.ActivityURI)
		r4, err := revise(ann, id, create, 3, "lc-four-1578")
		if err != nil {
			hold.Store(false)
			t.Fatal(err)
		}
		failedAttempt(r4.ActivityURI)
		hold.Store(false)
		pull(r4.ActivityURI)
		delivered(r4.ActivityURI, "processed")
		pull(r3.ActivityURI)
		delivered(r3.ActivityURI, "rejected/replay")
		if ids, values = shown(o); len(ids) != 1 || ids[0] != item || values[0] != "lc-four-1578" {
			t.Fatalf("after the late older revision A shows %v %v", ids, values)
		}

		w, err := svc.WithdrawReceivedAssetAnnotation(ann, uuid.MustParse(id), create)
		if err != nil || w.Revision != 5 || w.Existing {
			t.Fatalf("the withdrawal: %+v %v", w, err)
		}
		delivered(w.ActivityURI, "processed")
		if ids, _ = shown(o); len(ids) != 0 {
			t.Fatalf("after the withdrawal A shows %v", ids)
		}
		again, err := svc.WithdrawReceivedAssetAnnotation(ann, uuid.MustParse(id), create)
		if err != nil || !again.Existing || again.ActivityURI != w.ActivityURI || outboxRows(w.ActivityURI) != 1 {
			t.Fatalf("withdrawing again: %+v %v (%d rows)", again, err, outboxRows(w.ActivityURI))
		}
		if _, err := revise(ann, id, create, 0, "lc-revived"); !errors.Is(err, receivedassets.ErrAnnotationWithdrawn) {
			t.Fatalf("a revision after the withdrawal: %v", err)
		}
		var ledger []string
		rows, err := c.a.pool.Query(ctx, `SELECT operation || ' ' || revision FROM federation_asset_annotation_changes
			 WHERE create_activity_uri = $1 AND peer_id = $2 ORDER BY received_at`, create, g.peerBonA)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			ledger = append(ledger, s)
		}
		rows.Close()
		if strings.Join(ledger, ",") != "revise 2,revise 4,withdraw 5" {
			t.Fatalf("A's ledger for the annotation: %v", ledger)
		}
		sealed(create, "lc-one-1578")
		sealed(r2.ActivityURI, "lc-two-1578")
		sealed(r3.ActivityURI, "lc-three-1578")
		sealed(r4.ActivityURI, "lc-four-1578")
		sealed(w.ActivityURI, "")
	})

	t.Run("a revision recorded before its create was admitted waits, then is delivered", func(t *testing.T) {
		o, id, _ := receive()
		hold.Store(true)
		create, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(id), receivedassets.AnnotationInput{Text: "lc-late-one-1578"})
		if err != nil {
			hold.Store(false)
			t.Fatal(err)
		}
		failedAttempt(create)
		r2, err := revise(ann, id, create, 1, "lc-late-two-1578")
		if err != nil {
			hold.Store(false)
			t.Fatal(err)
		}
		waiting(r2.ActivityURI)
		hold.Store(false)
		neverOnA(r2.ActivityURI)
		pull(create)
		delivered(create, "processed")
		pull(r2.ActivityURI)
		delivered(r2.ActivityURI, "processed")
		if _, values := shown(o); len(values) != 1 || values[0] != "lc-late-two-1578" {
			t.Fatalf("A shows %v", values)
		}
		sealed(r2.ActivityURI, "lc-late-two-1578")
	})

	t.Run("a withdrawal is terminal to the sender: nothing queued before it is sent after it", func(t *testing.T) {
		o, id, _ := receive()
		hold.Store(true)
		create, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(id), receivedassets.AnnotationInput{Text: "lc-unsent-1578"})
		if err != nil {
			hold.Store(false)
			t.Fatal(err)
		}
		failedAttempt(create)
		r2, err := revise(ann, id, create, 1, "lc-unsent-two-1578")
		if err != nil {
			hold.Store(false)
			t.Fatal(err)
		}
		waiting(r2.ActivityURI)
		w, err := svc.WithdrawReceivedAssetAnnotation(ann, uuid.MustParse(id), create)
		if err != nil {
			hold.Store(false)
			t.Fatal(err)
		}
		// The withdrawal needs only its create's delivery row to this peer
		// and recipient, which exists: it is attempted (and held) at once.
		failedAttempt(w.ActivityURI)
		hold.Store(false)
		pull(create)
		refusedForGood(create, "the annotation is withdrawn by its author")
		pull(r2.ActivityURI)
		refusedForGood(r2.ActivityURI, "the annotation is withdrawn by its author")
		neverOnA(create, r2.ActivityURI)
		pull(w.ActivityURI)
		delivered(w.ActivityURI, "processed")
		// A keeps only the minimal early marker: one withdrawal row, no
		// body, no create; nothing is shown.
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_asset_annotations WHERE activity_uri = $1`, create); n != 0 {
			t.Fatalf("A kept the create of a withdrawn annotation (%d)", n)
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_asset_annotation_changes WHERE create_activity_uri = $1 AND peer_id = $2
			 AND operation = 'withdraw' AND revision = 3 AND body_value IS NULL AND annotation IS NULL`, create, g.peerBonA); n != 1 {
			t.Fatalf("A's marker for the withdrawn create: %d rows, want one withdrawal without a body", n)
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_asset_annotation_changes WHERE create_activity_uri = $1`, create); n != 1 {
			t.Fatalf("A kept %d changes of the withdrawn create, want only the marker", n)
		}
		if ids, _ := shown(o); len(ids) != 0 {
			t.Fatalf("A shows %v", ids)
		}
		sealed(w.ActivityURI, "")
		// The create is never sent after the withdrawal.
		pull(create)
		time.Sleep(2 * time.Second)
		neverOnA(create)
	})

	t.Run("a create applied by A whose acknowledgment was lost is still withdrawn there", func(t *testing.T) {
		o, id, _ := receive()
		lose.Store(true)
		create, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(id), receivedassets.AnnotationInput{Text: "lc-lost-ack-1578"})
		if err != nil {
			lose.Store(false)
			t.Fatal(err)
		}
		if got := settledOnA(t, c, create); got != "processed" {
			lose.Store(false)
			t.Fatalf("A settled the create as %s", got)
		}
		failedAttempt(create)
		lose.Store(false)
		if st, _, _ := rowOnB(create); st == "sent" {
			t.Fatal("B recorded the create as sent although A's answer was lost")
		}
		if ids, values := shown(o); len(ids) != 1 || values[0] != "lc-lost-ack-1578" {
			t.Fatalf("A does not show the create it applied: %v", values)
		}
		w, err := svc.WithdrawReceivedAssetAnnotation(ann, uuid.MustParse(id), create)
		if err != nil || w.Revision != 2 {
			t.Fatalf("the withdrawal: %+v %v", w, err)
		}
		delivered(w.ActivityURI, "processed")
		if ids, _ := shown(o); len(ids) != 0 {
			t.Fatalf("after the withdrawal A shows %v", ids)
		}
		sealed(w.ActivityURI, "")
		// The create is not retried after the withdrawal: its next attempt
		// is refused for good, and A received it exactly once.
		pull(create)
		refusedForGood(create, "the annotation is withdrawn by its author")
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, create); n != 1 {
			t.Fatalf("A received the create %d times, want once", n)
		}
		mu.Lock()
		seen := 0
		for _, raw := range posted {
			if bytes.Contains(raw, []byte(create)) {
				seen++
			}
		}
		mu.Unlock()
		if seen != 1 {
			t.Fatalf("B posted the create %d times, want once", seen)
		}
	})

	t.Run("after the share ends or the record is superseded, only the withdrawal goes", func(t *testing.T) {
		o, id, share := receive()
		create, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(id), receivedassets.AnnotationInput{Text: "lc-ended-1578"})
		if err != nil {
			t.Fatal(err)
		}
		delivered(create, "processed")
		g.revoke(share)
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				g.peerAonB, c.a.url+"/assets/"+o.asset.String()) == 0
		})
		if _, err := revise(ann, id, create, 0, "lc-after-the-share"); !errors.Is(err, receivedassets.ErrAnnotationNotFound) {
			t.Fatalf("a revision after the share ended: %v", err)
		}
		w, err := svc.WithdrawReceivedAssetAnnotation(ann, uuid.MustParse(id), create)
		if err != nil {
			t.Fatal(err)
		}
		delivered(w.ActivityURI, "processed")
		if ids, _ := shown(o); len(ids) != 0 {
			t.Fatalf("after the withdrawal A shows %v", ids)
		}
		sealed(w.ActivityURI, "")

		o2, id2, _ := receive()
		create2, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(id2), receivedassets.AnnotationInput{Text: "lc-superseded-1578"})
		if err != nil {
			t.Fatal(err)
		}
		delivered(create2, "processed")
		// TEST-HELD on B: a complete successor of the same asset and bytes
		// written as the receiver core writes one, and the record
		// superseded, in one transaction.
		next := uuid.New()
		if err := pgx.BeginFunc(ctx, c.b.pool, func(tx pgx.Tx) error {
			for _, q := range []string{
				`INSERT INTO federation_received_assets (id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
			    file_set_sha256, record, sensitivity, signer_key_id, signer_actor_uri, predecessor_version_uri)
			 SELECT $2, peer_id, activity_uri || '#successor', actor_uri, origin_asset_uri, origin_asset_id,
			        origin_asset_uri || '/versions/' || (version_number + 1), version_number + 1,
			        file_set_sha256, record, sensitivity, signer_key_id, signer_actor_uri, version_uri
			   FROM federation_received_assets WHERE id = $1`,
				`INSERT INTO federation_received_asset_files (received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type,
			    declared_original_filename)
			 SELECT $2, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename
			   FROM federation_received_asset_files WHERE received_asset_id = $1 AND role = 'original'`,
				`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id)
			 SELECT DISTINCT object_hash, 'federation_received_asset', received_asset_id::text FROM federation_received_asset_files
			  WHERE received_asset_id = $2 AND $1::uuid IS NOT NULL`,
				`UPDATE federation_received_asset_files s SET state = 'verified', verified_at = now(), detected_media_type = o.detected_media_type,
			    detected_by = o.detected_by
			   FROM federation_received_asset_files o
			  WHERE s.received_asset_id = $2 AND o.received_asset_id = $1 AND o.position = s.position`,
				`UPDATE federation_received_assets SET state = 'superseded', superseded_at = now() WHERE id = $1 AND $2::uuid IS NOT NULL`,
				`UPDATE federation_received_assets SET state = 'complete', completed_at = now(),
			    authorizing_grant_id = (SELECT authorizing_grant_id FROM federation_received_assets WHERE id = $1), predecessor_id = $1
			  WHERE id = $2`,
			} {
				if _, err := tx.Exec(ctx, q, uuid.MustParse(id2), next); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("supersede on B: %v", err)
		}
		if _, err := revise(ann, id2, create2, 0, "lc-on-new-media"); !errors.Is(err, receivedassets.ErrAnnotationNotFound) {
			t.Fatalf("a revision of a superseded record: %v", err)
		}
		if _, err := revise(ann, next.String(), create2, 0, "lc-on-the-successor"); !errors.Is(err, receivedassets.ErrAnnotationNotFound) {
			t.Fatalf("a revision through the successor record: %v", err)
		}
		w2, err := svc.WithdrawReceivedAssetAnnotation(ann, uuid.MustParse(id2), create2)
		if err != nil {
			t.Fatal(err)
		}
		delivered(w2.ActivityURI, "processed")
		if ids, _ := shown(o2); len(ids) != 0 {
			t.Fatalf("after the withdrawal A shows %v", ids)
		}
	})
	t.Run("the author's own annotation routes over B's HTTP API", func(t *testing.T) {
		o, id, share := receive()
		const contributions = "/federation/received-asset-contributions/annotations"
		call := func(what, tok, method, path string, body any, want int) []byte {
			t.Helper()
			st, raw, cc := onBAs(t, c, tok, method, path, body)
			if st != want || cc != "no-store" {
				t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, st, cc, raw, want)
			}
			return raw
		}
		type ownItem struct {
			ID              string  `json:"id"`
			Revision        int64   `json:"revision"`
			Withdrawn       bool    `json:"withdrawn"`
			Body            *string `json:"body"`
			CanRevise       bool    `json:"can_revise"`
			ReceivedAssetID *string `json:"received_asset_id"`
		}
		raw := call("the create", annTok, http.MethodPost, "/federation/received-assets/"+id+"/annotations", map[string]any{"body": "lc-http-one-1578"}, http.StatusAccepted)
		var created struct {
			ActivityURI string `json:"activity_uri"`
		}
		if err := json.Unmarshal(raw, &created); err != nil {
			t.Fatal(err)
		}
		create := created.ActivityURI
		delivered(create, "processed")
		ids, _ := shown(o)
		if len(ids) != 1 {
			t.Fatalf("after the create A shows %v", ids)
		}
		item := ids[0]

		var list struct {
			Items []ownItem `json:"items"`
		}
		if err := json.Unmarshal(call("the list", annTok, http.MethodGet, contributions, nil, http.StatusOK), &list); err != nil {
			t.Fatal(err)
		}
		var mine ownItem
		for _, it := range list.Items {
			if it.Body != nil && *it.Body == "lc-http-one-1578" {
				mine = it
			}
		}
		if mine.ID == "" || mine.Revision != 1 || !mine.CanRevise || mine.ReceivedAssetID == nil || *mine.ReceivedAssetID != id {
			t.Fatalf("the list: %+v", list.Items)
		}
		one := contributions + "/" + mine.ID

		// Another user: denied, and nothing recorded.
		before := annotationsOnB()
		call("another user's read", beaTok, http.MethodGet, one, nil, http.StatusNotFound)
		call("another user's revision", beaTok, http.MethodPatch, one, map[string]any{"expected_revision": 1, "annotation": map[string]any{"body": "not yours"}}, http.StatusNotFound)
		call("another user's withdrawal", beaTok, http.MethodDelete, one, nil, http.StatusNoContent)
		if n := annotationsOnB(); n != before {
			t.Fatalf("another user's requests recorded %d", n-before)
		}

		raw = call("the revision", annTok, http.MethodPatch, one, map[string]any{"expected_revision": 1, "annotation": map[string]any{"body": "lc-http-two-1578"}}, http.StatusAccepted)
		var revised struct {
			Revision    int64  `json:"revision"`
			ActivityURI string `json:"activity_uri"`
		}
		if err := json.Unmarshal(raw, &revised); err != nil || revised.Revision != 2 {
			t.Fatalf("the revision answered %s", raw)
		}
		delivered(revised.ActivityURI, "processed")
		if ids, values := shown(o); len(ids) != 1 || ids[0] != item || values[0] != "lc-http-two-1578" {
			t.Fatalf("after the revision A shows %v %v, want %s", ids, values, item)
		}
		before = annotationsOnB()
		call("a stale revision", annTok, http.MethodPatch, one, map[string]any{"expected_revision": 1, "annotation": map[string]any{"body": "lc-http-stale"}}, http.StatusConflict)
		if n := annotationsOnB(); n != before {
			t.Fatalf("a stale revision recorded %d", n-before)
		}

		// The share ends: no revision; the withdrawal still goes and hides it on A.
		g.revoke(share)
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				g.peerAonB, c.a.url+"/assets/"+o.asset.String()) == 0
		})
		call("a revision after the share ended", annTok, http.MethodPatch, one, map[string]any{"expected_revision": 2, "annotation": map[string]any{"body": "lc-http-late"}}, http.StatusNotFound)
		var after ownItem
		if err := json.Unmarshal(call("the read after the share ended", annTok, http.MethodGet, one, nil, http.StatusOK), &after); err != nil ||
			after.CanRevise || after.ReceivedAssetID != nil || after.Body == nil || *after.Body != "lc-http-two-1578" {
			t.Fatalf("after the share ended: %+v", after)
		}
		call("the withdrawal", annTok, http.MethodDelete, one, nil, http.StatusNoContent)
		var w string
		if err := c.b.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE actor_user_ref = $1
			 AND payload->'canvas_annotation_change'->>'create' = $2 AND payload->'canvas_annotation_change'->>'operation' = 'withdraw'`, annRef, create).Scan(&w); err != nil {
			t.Fatal(err)
		}
		delivered(w, "processed")
		if ids, _ := shown(o); len(ids) != 0 {
			t.Fatalf("after the withdrawal A shows %v", ids)
		}
		before = annotationsOnB()
		call("the withdrawal again", annTok, http.MethodDelete, one, nil, http.StatusNoContent)
		if n := annotationsOnB(); n != before {
			t.Fatalf("withdrawing again recorded %d", n-before)
		}
		raw = call("the withdrawn read", annTok, http.MethodGet, one, nil, http.StatusOK)
		var gone ownItem
		if err := json.Unmarshal(raw, &gone); err != nil || !gone.Withdrawn || gone.Revision != 3 || gone.Body != nil || bytes.Contains(raw, []byte("lc-http")) {
			t.Fatalf("the withdrawn annotation reads back as %s", raw)
		}
		if raw := call("the list after the withdrawal", annTok, http.MethodGet, contributions, nil, http.StatusOK); bytes.Contains(raw, []byte(mine.ID)) {
			t.Fatalf("the withdrawn annotation is still listed: %s", raw)
		}
		// The author's comments and likes lists are unchanged by annotations.
		for _, other := range []string{"/federation/received-asset-contributions/comments", "/federation/received-asset-contributions/likes"} {
			if raw := call(other, annTok, http.MethodGet, other, nil, http.StatusOK); bytes.Contains(raw, []byte(mine.ID)) || !bytes.Contains(raw, []byte(`"items":[]`)) {
				t.Fatalf("%s: %s", other, raw)
			}
		}
		sealed(revised.ActivityURI, "lc-http-two-1578")
		sealed(w, "")
	})
}
