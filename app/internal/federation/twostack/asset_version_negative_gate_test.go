// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package twostack_test

// #1575 (spec v1 §17.2.1): a successor version's failures and recovery,
// on two production servers. Each case imports version 1 of its own
// asset on B under a live share, then has A upload and seal version 2
// through its real API, which A's version reconciler announces to B
// under that share. Only A's front (the test seam every gate uses to
// hold, refuse or alter a transfer) differs between the cases:
//
//   - the bytes B reads for version 2 are not the announced ones: B
//     rejects version 2 (fixity_mismatch); version 1 stays current and
//     served, and nothing of version 2 is published or pinned;
//   - A revokes the share while B's read of version 2 is held after A
//     authorised it: B re-authorises before recording and rejects
//     version 2 (revoked_during_fetch). Version 1 is not superseded and
//     keeps its record and pin (retention), but the revoked grant ends
//     every read: B's member is served neither version;
//   - A delivers version 2's announcement again, as after a lost
//     answer: B keeps one record, one inbox row and one set of pins;
//   - A answers version 2's read with 503 for a while: B keeps version
//     2 pending and version 1 served, then its own retry (the worker's
//     backoff, not a test call) completes version 2 once.
//
// The archival profile is advertised for this gate only (archivalGate);
// production capabilities are unchanged.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTwoStack_AssetVersionSuccessorFailures(t *testing.T) {
	g := archivalGate(t)
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	member := g.memberOnB()
	ctx := context.Background()

	assetURI := func(o original) string { return g.a.url + "/assets/" + o.asset.String() }
	hashOf := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	recordPins := func(id string) int {
		return g.countOnB(`SELECT count(*) FROM storage_pins WHERE pin_subject_type = 'federation_received_asset' AND pin_subject_id = $1`, id)
	}
	objectPins := func(hash string) int {
		return g.countOnB(`SELECT count(*) FROM storage_pins WHERE object_hash = $1`, hash)
	}
	stateOf := func(id string) string {
		var s string
		if err := g.b.pool.QueryRow(ctx, `SELECT state FROM federation_received_assets WHERE id = $1::uuid`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	versionOf := func(raw []byte) int {
		var d struct {
			Asset struct {
				VersionNumber int `json:"version_number"`
			} `json:"asset"`
		}
		_ = json.Unmarshal(raw, &d)
		return d.Asset.VersionNumber
	}
	listed := func() []string {
		st, raw := g.getOnB(member, "/federation/received-assets?limit=200")
		var l struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if st != http.StatusOK || json.Unmarshal(raw, &l) != nil {
			t.Fatalf("list: %d %s", st, raw)
		}
		var ids []string
		for _, it := range l.Items {
			ids = append(ids, it.ID)
		}
		return ids
	}
	isListed := func(id string) bool {
		for _, x := range listed() {
			if x == id {
				return true
			}
		}
		return false
	}
	// servedVersion1 checks that B's member is served version 1 of o
	// (record id1) as the asset's current version, and not record id2.
	servedVersion1 := func(o original, id1, id2 string) {
		t.Helper()
		if st, raw := g.getOnB(member, "/federation/received-assets/"+id1); st != http.StatusOK || versionOf(raw) != 1 {
			t.Fatalf("version 1's detail: %d %s", st, raw)
		}
		if st, got := g.getOnB(member, "/federation/received-assets/"+id1+"/original"); st != http.StatusOK || string(got) != string(o.body) {
			t.Fatalf("version 1's original: %d", st)
		}
		if !isListed(id1) {
			t.Fatal("version 1 is not listed")
		}
		if id2 == "" {
			return
		}
		for _, p := range []string{"/federation/received-assets/" + id2, "/federation/received-assets/" + id2 + "/original"} {
			if st, _ := g.getOnB(member, p); st != http.StatusNotFound {
				t.Fatalf("%s: %d, want 404 (version 2 is not published)", p, st)
			}
		}
		if isListed(id2) {
			t.Fatal("version 2 is listed")
		}
	}
	// announceVersion2 uploads body as o's version 2 through A's real
	// API and waits for A's reconciler to seal and announce it under the
	// existing share; it returns the announcement's activity URI.
	announceVersion2 := func(o original, body []byte) string {
		t.Helper()
		hash, receipt := g.uploadOnANamed(body, "harbour-v2.png")
		if st := g.api(g.a, http.MethodPost, "/assets/"+o.asset.String()+"/versions", map[string]any{
			"file_hash": hash, "upload_receipt": receipt, "expected_version": 1, "file_extension": "png"}, nil); st != http.StatusCreated {
			t.Fatalf("version 2 on A: %d", st)
		}
		g.sealedOnA(o)
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if ann := g.announcementsOnA(o); len(ann) == 2 {
				return ann[1]
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("A announced %d versions, want version 2 announced under the existing share", len(g.announcementsOnA(o)))
		return ""
	}
	// readOfVersion2 is true for A's answer to B's read of hash's bytes
	// (the §8.5 GET; the signed HEAD before it is not matched).
	readOf := func(r *http.Request, hash string) bool {
		return r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery+r.URL.Path, hash)
	}
	// answer writes A's recorded answer, with body in place of its own.
	answer := func(w http.ResponseWriter, rec *httptest.ResponseRecorder, body []byte) {
		for k, vs := range rec.Header() {
			w.Header()[k] = vs
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	}
	countWith := func(xs []string, suffix string) int {
		n := 0
		for _, x := range xs {
			if strings.HasSuffix(x, suffix) {
				n++
			}
		}
		return n
	}

	t.Run("a successor that fails its integrity check never becomes current", func(t *testing.T) {
		o, _, ann1, id1 := g.importedOnB()
		body2 := pngBytes(t)
		hash2 := hashOf(body2)
		var altered atomic.Int32
		// A authorises and serves the read as usual; one byte of the
		// answer is changed on its way, so its length is right and its
		// digest is not.
		g.a.setFront(func(w http.ResponseWriter, r *http.Request, h http.Handler) {
			if !readOf(r, hash2) {
				h.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			out := append([]byte(nil), rec.Body.Bytes()...)
			if rec.Code == http.StatusOK && len(out) > 0 {
				out[len(out)/2] ^= 0xff
				altered.Add(1)
			}
			answer(w, rec, out)
		})
		defer g.a.setFront(nil)

		ann2 := announceVersion2(o, body2)
		g.recordStateOnB(ann2, "rejected/fixity_mismatch")
		id2 := g.receivedOnB(ann2)
		if altered.Load() == 0 {
			t.Fatal("B's read of version 2 was never answered by A")
		}
		// Version 1 is still the asset's current version, served whole;
		// nothing of version 2 is published, pinned or kept.
		g.recordStateOnB(ann1, "complete")
		servedVersion1(o, id1, id2)
		if n := recordPins(id1); n != 1 {
			t.Fatalf("version 1 holds %d pins, want 1", n)
		}
		if n, m := recordPins(id2), objectPins(hash2); n != 0 || m != 0 {
			t.Fatalf("version 2: %d record pins, %d pins on its bytes, want none", n, m)
		}
		if n := g.countOnB(`SELECT count(*) FROM federation_received_assets WHERE origin_asset_uri = $1 AND state = 'superseded'`, assetURI(o)); n != 0 {
			t.Fatalf("%d superseded records, want none", n)
		}
		if led := g.ledgerOnB(id2); countWith(led, "/fixity_mismatch") == 0 || countWith(led, "ingestion/success/") != 0 {
			t.Fatalf("version 2's ledger: %v", led)
		}
	})

	t.Run("a revoke while a successor's read is held keeps it from completing", func(t *testing.T) {
		o, share, ann1, id1 := g.importedOnB()
		body2 := pngBytes(t)
		hash2 := hashOf(body2)
		var held atomic.Int32
		release := make(chan struct{})
		released := false
		releaseOnce := func() {
			if !released {
				released = true
				close(release)
			}
		}
		defer releaseOnce()
		// A authorises the read and produces its answer while the share
		// is live; the answer reaches B only after the revoke.
		g.a.setFront(func(w http.ResponseWriter, r *http.Request, h http.Handler) {
			if !readOf(r, hash2) {
				h.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			held.Add(1)
			<-release
			answer(w, rec, rec.Body.Bytes())
		})
		defer g.a.setFront(nil)

		ann2 := announceVersion2(o, body2)
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) && held.Load() == 0 {
			time.Sleep(50 * time.Millisecond)
		}
		if held.Load() == 0 {
			t.Fatal("B never read version 2")
		}
		g.recordStateOnB(ann2, "pending")
		// A legitimate revoke through A's admin API, recorded on B.
		g.revoke(share)
		g.waitOnB(assetURI(o), "ended/revoked")
		releaseOnce()

		g.recordStateOnB(ann2, "rejected/revoked_during_fetch")
		id2 := g.receivedOnB(ann2)
		// Retention: version 1 is not superseded by the rejected
		// successor and keeps its record and pin.
		g.recordStateOnB(ann1, "complete")
		if n := recordPins(id1); n != 1 {
			t.Fatalf("version 1 holds %d pins, want 1", n)
		}
		if n := g.countOnB(`SELECT count(*) FROM federation_received_assets WHERE origin_asset_uri = $1 AND state = 'superseded'`, assetURI(o)); n != 0 {
			t.Fatalf("%d superseded records, want none", n)
		}
		// The successor holds nothing durable.
		if n, m := recordPins(id2), objectPins(hash2); n != 0 || m != 0 {
			t.Fatalf("version 2: %d record pins, %d pins on its bytes, want none", n, m)
		}
		if led := g.ledgerOnB(id2); countWith(led, "ingestion/success/") != 0 {
			t.Fatalf("version 2's ledger: %v", led)
		}
		// Read authorisation: no live grant, so B's member is served
		// neither version, and neither is listed.
		for _, id := range []string{id1, id2} {
			for _, p := range []string{"/federation/received-assets/" + id, "/federation/received-assets/" + id + "/original"} {
				if st, _ := g.getOnB(member, p); st != http.StatusNotFound {
					t.Fatalf("%s after the revoke: %d, want 404", p, st)
				}
			}
			if isListed(id) {
				t.Fatalf("%s is listed after the revoke", id)
			}
		}
	})

	t.Run("a redelivered successor is applied once", func(t *testing.T) {
		o, _, ann1, id1 := g.importedOnB()
		body2 := pngBytes(t)
		ann2 := announceVersion2(o, body2)
		g.recordStateOnB(ann2, "complete")
		g.recordStateOnB(ann1, "superseded")
		id2 := g.receivedOnB(ann2)

		var row string
		if err := g.a.pool.QueryRow(ctx, `SELECT o.id::text FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			WHERE a.activity_uri = $1 AND o.peer_id = $2`, ann2, g.peerBonA).Scan(&row); err != nil {
			t.Fatal(err)
		}
		g.outboxStatusOnA(row, "sent")
		sentAt := func() time.Time {
			var at time.Time
			if err := g.a.pool.QueryRow(ctx, `SELECT sent_at FROM federation_outbox WHERE id = $1::uuid`, row).Scan(&at); err != nil {
				t.Fatal(err)
			}
			return at
		}
		first := sentAt()
		ledger := g.ledgerOnB(id2)

		// A delivers the same announcement again, as after a lost answer.
		if _, err := g.a.pool.Exec(ctx, `UPDATE federation_outbox SET status = 'queued', next_attempt_at = now() WHERE id = $1::uuid`, row); err != nil {
			t.Fatal(err)
		}
		g.outboxStatusOnA(row, "sent")
		if again := sentAt(); !again.After(first) {
			t.Fatalf("A's outbox row was not delivered again: sent at %s, then %s", first, again)
		}

		// B: one inbox row and one record for it, the same states, one
		// set of pins and no new ledger event.
		if n := g.countOnB(`SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, ann2); n != 1 {
			t.Fatalf("B stored %d inbox rows for version 2's announcement, want 1", n)
		}
		if n := g.countOnB(`SELECT count(*) FROM federation_received_assets WHERE activity_uri = $1`, ann2); n != 1 {
			t.Fatalf("B holds %d records of version 2's announcement, want 1", n)
		}
		if n := g.countOnB(`SELECT count(*) FROM federation_received_assets WHERE origin_asset_uri = $1 AND state = 'complete'`, assetURI(o)); n != 1 {
			t.Fatalf("%d complete records of the asset, want 1", n)
		}
		if stateOf(id2) != "complete" || stateOf(id1) != "superseded" {
			t.Fatalf("after the redelivery: version 1 %s, version 2 %s", stateOf(id1), stateOf(id2))
		}
		if recordPins(id1) != 1 || recordPins(id2) != 1 {
			t.Fatalf("pins: version 1 %d, version 2 %d, want 1 each", recordPins(id1), recordPins(id2))
		}
		if got := g.ledgerOnB(id2); !equalStrings(got, ledger) {
			t.Fatalf("version 2's ledger changed: %v, was %v", got, ledger)
		}
		if st, got := g.getOnB(member, "/federation/received-assets/"+id2+"/original"); st != http.StatusOK || string(got) != string(body2) {
			t.Fatalf("version 2's original: %d", st)
		}
		if ids := listed(); !contains(ids, id2) || contains(ids, id1) {
			t.Fatalf("listed: %v, want version 2 and not version 1", ids)
		}
	})

	t.Run("an outage during a successor's read is retried to one completion", func(t *testing.T) {
		o, _, ann1, id1 := g.importedOnB()
		body2 := pngBytes(t)
		hash2 := hashOf(body2)
		var down atomic.Bool
		down.Store(true)
		var refused, served atomic.Int32
		g.a.setFront(func(w http.ResponseWriter, r *http.Request, h http.Handler) {
			if readOf(r, hash2) {
				if down.Load() {
					refused.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				served.Add(1)
			}
			h.ServeHTTP(w, r)
		})
		defer g.a.setFront(nil)

		ann2 := announceVersion2(o, body2)
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) && refused.Load() == 0 {
			time.Sleep(50 * time.Millisecond)
		}
		if refused.Load() == 0 {
			t.Fatal("B never read version 2")
		}
		// A transient failure leaves the record pending with its last
		// reason, due again after the worker's backoff.
		g.recordStateOnB(ann2, "pending/http_status")
		id2 := g.receivedOnB(ann2)
		deadline = time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) && countWith(g.ledgerOnB(id2), "transfer/warning/http_status") == 0 {
			time.Sleep(100 * time.Millisecond)
		}
		if led := g.ledgerOnB(id2); countWith(led, "transfer/warning/http_status") == 0 {
			t.Fatalf("version 2's ledger during the outage: %v", led)
		}
		// During the outage version 2 stays pending and version 1 is
		// still the current, served version.
		if st := stateOf(id2); st != "pending" {
			t.Fatalf("version 2 during the outage: %s", st)
		}
		servedVersion1(o, id1, id2)

		// A answers again; B's worker retries on its own schedule.
		down.Store(false)
		g.recordStateOnB(ann2, "complete")
		g.recordStateOnB(ann1, "superseded")
		if served.Load() == 0 {
			t.Fatal("version 2 completed without A serving its bytes")
		}
		if n := g.countOnB(`SELECT count(*) FROM federation_received_assets WHERE origin_asset_uri = $1 AND state = 'complete'`, assetURI(o)); n != 1 {
			t.Fatalf("%d complete records of the asset, want 1", n)
		}
		if recordPins(id1) != 1 || recordPins(id2) != 1 {
			t.Fatalf("pins: version 1 %d, version 2 %d, want 1 each", recordPins(id1), recordPins(id2))
		}
		if led := g.ledgerOnB(id2); countWith(led, "ingestion/success/") != 1 {
			t.Fatalf("version 2's ledger: %v, want one ingestion", led)
		}
		if st, raw := g.getOnB(member, "/federation/received-assets/"+id2); st != http.StatusOK || versionOf(raw) != 2 {
			t.Fatalf("version 2's detail: %d %s", st, raw)
		}
		if st, got := g.getOnB(member, "/federation/received-assets/"+id2+"/original"); st != http.StatusOK || string(got) != string(body2) {
			t.Fatalf("version 2's original: %d", st)
		}
		if st, _ := g.getOnB(member, "/federation/received-assets/"+id1); st != http.StatusNotFound {
			t.Fatalf("version 1 after it was replaced: %d, want 404", st)
		}
	})
}
