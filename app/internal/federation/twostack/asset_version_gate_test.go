// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1575 (spec v1 §17.2.1): a later version of a received asset, on two
// production servers. A uploads, seals, grants and announces version 1;
// B imports it. A's owner uploads version 2 through A's real API, A seals
// it and announces it (on a regrant: the sender announces a version when
// a share is granted). While B fetches version 2's original (held at A's
// front), B's user is still served version 1 and version 2 is pending.
// Released, version 2 replaces version 1 on B in one step: version 1 is
// superseded (kept with its pin), version 2 complete and linked to it,
// and B's user is served version 2 only. A then deletes the asset and B
// withdraws both versions; the notice names version 2. B's IIIF manifest
// of a version (#1575) follows the same cutover: version 1's canvas until
// version 2 commits, then version 2's under its own record, and the
// notice after the withdrawal. Version 2 is a JPEG that B validates on
// import, so its canvas is painted and its original served at its
// position (the PNG version 1 is not); version 2's original is 404 while
// it is fetched and 410 after the withdrawal.
//
// As in TestTwoStack_UploadToView, archival-1 and original-transfer-1
// are negotiated from the normal set in peer.KnownCapabilities, with no
// test-only advertisement.

package twostack_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTwoStack_AssetVersionSuccessor(t *testing.T) {
	g := archivalGate(t)
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	member := g.memberOnB()
	ctx := context.Background()

	o, share, ann1, id1 := g.importedOnB()
	assetURI := g.a.url + "/assets/" + o.asset.String()
	recordPins := func(id string) int {
		return g.countOnB(`SELECT count(*) FROM storage_pins WHERE pin_subject_type = 'federation_received_asset' AND pin_subject_id = $1`, id)
	}
	served := func(path string) (int, []byte) { return g.getOnB(member, path) }
	var searched func(q string) []string
	// nameOnB is the declared file name of record id's original on B, as
	// B's list shows it.
	nameOnB := func(id string) string {
		var name string
		if err := g.b.pool.QueryRow(ctx, `SELECT declared_original_filename FROM federation_received_asset_files
			WHERE received_asset_id = $1::uuid AND role = 'original'`, id).Scan(&name); err != nil {
			t.Fatalf("name of %s: %v", id, err)
		}
		return name
	}
	listed := func() []string { return searched("") }
	// searched is B's list for q ("" for none) (#1575 search).
	searched = func(q string) []string {
		path := "/federation/received-assets"
		if q != "" {
			path += "?q=" + url.QueryEscape(q)
		}
		st, raw := served(path)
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
	versionOf := func(raw []byte) int {
		var d struct {
			Asset struct {
				VersionNumber int `json:"version_number"`
			} `json:"asset"`
		}
		_ = json.Unmarshal(raw, &d)
		return d.Asset.VersionNumber
	}
	// geometryOf is the measured size B serves on a detail (#1575).
	geometryOf := func(raw []byte) string {
		var d struct {
			Asset struct {
				Original struct {
					W  *int    `json:"pixel_width"`
					H  *int    `json:"pixel_height"`
					By *string `json:"geometry_by"`
				} `json:"original"`
			} `json:"asset"`
		}
		_ = json.Unmarshal(raw, &d)
		if m := d.Asset.Original; m.W != nil && m.H != nil && m.By != nil {
			return fmt.Sprintf("%dx%d", *m.W, *m.H)
		}
		return "none"
	}
	// originalPos is the position of record id's original on B.
	originalPos := func(id string) int {
		return g.countOnB(`SELECT position FROM federation_received_asset_files WHERE received_asset_id = $1::uuid AND role = 'original'`, id)
	}
	// manifestOf is B's manifest of record id on the real route: its
	// status, on a 200 "WxH" of each canvas after checking its ids are B's
	// own, and the painting body's id ("" when it is not painted) (#1575).
	manifestOf := func(id string) (int, string, string) {
		st, raw := served("/federation/received-assets/" + id + "/manifest")
		if st != http.StatusOK {
			return st, "", ""
		}
		var m struct {
			Context string `json:"@context"`
			ID      string `json:"id"`
			Type    string `json:"type"`
			Items   []struct {
				ID     string `json:"id"`
				Type   string `json:"type"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
				Items  []struct {
					Items []struct {
						Motivation string `json:"motivation"`
						Target     string `json:"target"`
						Body       struct {
							ID     string `json:"id"`
							Format string `json:"format"`
							Width  int    `json:"width"`
							Height int    `json:"height"`
						} `json:"body"`
					} `json:"items"`
				} `json:"items"`
			} `json:"items"`
		}
		record := g.b.url + "/api/v1/federation/received-assets/" + id
		// The canvas is named by the original's position in the
		// announced file set, whatever else the set holds.
		pos := g.countOnB(`SELECT position FROM federation_received_asset_files WHERE received_asset_id = $1::uuid AND role = 'original'`, id)
		if err := json.Unmarshal(raw, &m); err != nil || m.Context != "http://iiif.io/api/presentation/3/context.json" ||
			m.ID != record+"/manifest" || m.Type != "Manifest" || len(m.Items) != 1 ||
			m.Items[0].ID != fmt.Sprintf("%s/canvas/%d", record, pos) || m.Items[0].Type != "Canvas" {
			t.Fatalf("manifest of %s: %s", id, raw)
		}
		c := m.Items[0]
		painted := ""
		if len(c.Items) > 0 {
			a := c.Items[0].Items[0]
			if len(c.Items) != 1 || len(c.Items[0].Items) != 1 || a.Motivation != "painting" || a.Target != c.ID ||
				a.Body.Format != "image/jpeg" || a.Body.Width != c.Width || a.Body.Height != c.Height {
				t.Fatalf("painting of %s: %s", id, raw)
			}
			painted = a.Body.ID
		}
		return st, fmt.Sprintf("%dx%d", c.Width, c.Height), painted
	}
	originalAt := func(id string) string {
		return fmt.Sprintf("/federation/received-assets/%s/originals/%d", id, originalPos(id))
	}
	pendingGeometry := func(id string) int {
		return g.countOnB(`SELECT count(*) FROM federation_received_asset_files WHERE received_asset_id = $1::uuid AND pixel_width IS NOT NULL`, id)
	}
	if st, got := served("/federation/received-assets/" + id1 + "/original"); st != http.StatusOK || !bytes.Equal(got, o.body) {
		t.Fatalf("version 1's original on B: %d", st)
	}
	if st, raw := served("/federation/received-assets/" + id1); st != http.StatusOK || geometryOf(raw) != "96x96" {
		t.Fatalf("version 1's measured size on B: %d %s", st, geometryOf(raw))
	}
	if st, size, painted := manifestOf(id1); st != http.StatusOK || size != "96x96" || painted != "" {
		t.Fatalf("version 1's manifest on B: %d %s painted %q", st, size, painted)
	}
	if st, _ := served(originalAt(id1)); st != http.StatusNotFound {
		t.Fatalf("version 1 (a PNG) served at its position: %d", st)
	}

	// Version 2 on A, through A's real API.
	g.revoke(share)
	g.waitOnB(assetURI, "ended/revoked")
	body2 := jpegSized(t, 120, 80)
	hash2, receipt := g.uploadOnA(body2)
	var v struct {
		Number int `json:"number"`
	}
	if st := g.api(g.a, http.MethodPost, "/assets/"+o.asset.String()+"/versions", map[string]any{
		"file_hash": hash2, "upload_receipt": receipt, "expected_version": 1, "file_extension": "jpg"}, &v); st != http.StatusCreated || v.Number != 2 {
		t.Fatalf("version 2 on A: %d %+v", st, v)
	}
	g.sealedOnA(o)

	// B's fetch of version 2's original waits at A's front.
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
	g.a.setFront(func(w http.ResponseWriter, r *http.Request, h http.Handler) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery+r.URL.Path, hash2) {
			held.Add(1)
			<-release
		}
		h.ServeHTTP(w, r)
	})
	defer g.a.setFront(nil)
	g.grantWith(o, map[string]any{"allow_original": true}) // announces version 2
	var ann2 string
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) && (ann2 == "" || held.Load() == 0) {
		if ann := g.announcementsOnA(o); len(ann) == 2 {
			ann2 = ann[1]
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ann2 == "" || held.Load() == 0 {
		t.Fatalf("B never fetched version 2 (announcement %q, held %d)", ann2, held.Load())
	}

	// While version 2 is being fetched: B's record of it is pending and
	// B's user is still served version 1.
	g.recordStateOnB(ann2, "pending")
	g.recordStateOnB(ann1, "complete")
	if st, raw := served("/federation/received-assets/" + id1); st != http.StatusOK || versionOf(raw) != 1 {
		t.Fatalf("version 1 during version 2's transfer: %d %s", st, raw)
	}
	if st, got := served("/federation/received-assets/" + id1 + "/original"); st != http.StatusOK || !bytes.Equal(got, o.body) {
		t.Fatalf("version 1's original during version 2's transfer: %d", st)
	}
	if ids := listed(); len(ids) != 1 || ids[0] != id1 {
		t.Fatalf("listed during the transfer: %v, want version 1 only", ids)
	}
	// Searching B finds version 1 by its listed name, and nothing of the
	// pending version 2 (#1575).
	name1, name2 := nameOnB(id1), nameOnB(g.receivedOnB(ann2))
	if ids := searched(name1); len(ids) != 1 || ids[0] != id1 {
		t.Fatalf("searching %q during the transfer: %v, want version 1", name1, ids)
	}
	if !strings.Contains(strings.ToLower(name1), strings.ToLower(name2)) {
		if ids := searched(name2); len(ids) != 0 {
			t.Fatalf("searching %q during the transfer: %v, want nothing", name2, ids)
		}
	}
	// Version 1's measured size is still the one served; version 2,
	// pending, has none yet.
	if st, raw := served("/federation/received-assets/" + id1); st != http.StatusOK || geometryOf(raw) != "96x96" {
		t.Fatalf("version 1's measured size during version 2's transfer: %d %s", st, geometryOf(raw))
	}
	if n := pendingGeometry(g.receivedOnB(ann2)); n != 0 {
		t.Fatalf("pending version 2 has %d measured files", n)
	}
	// The manifest is still version 1's; pending version 2 has none.
	if st, size, _ := manifestOf(id1); st != http.StatusOK || size != "96x96" {
		t.Fatalf("version 1's manifest during version 2's transfer: %d %s", st, size)
	}
	if st, _, _ := manifestOf(g.receivedOnB(ann2)); st != http.StatusNotFound {
		t.Fatalf("pending version 2's manifest: %d, want 404", st)
	}
	if st, _ := served(originalAt(g.receivedOnB(ann2))); st != http.StatusNotFound {
		t.Fatalf("pending version 2's original at its position: %d, want 404", st)
	}

	// Released: version 2 replaces version 1.
	releaseOnce()
	g.recordStateOnB(ann2, "complete")
	g.recordStateOnB(ann1, "superseded")
	id2 := g.receivedOnB(ann2)
	var pred, predURI string
	if err := g.b.pool.QueryRow(ctx, `SELECT predecessor_id::text, predecessor_version_uri FROM federation_received_assets WHERE id = $1::uuid`, id2).Scan(&pred, &predURI); err != nil ||
		pred != id1 || predURI != assetURI+"/versions/1" {
		t.Fatalf("version 2 follows %q %q (%v)", pred, predURI, err)
	}
	if recordPins(id1) != 1 || recordPins(id2) != 1 {
		t.Fatalf("pins: version 1 %d, version 2 %d", recordPins(id1), recordPins(id2))
	}
	if st, raw := served("/federation/received-assets/" + id2); st != http.StatusOK || versionOf(raw) != 2 || geometryOf(raw) != "120x80" {
		t.Fatalf("version 2's detail: %d %s", st, raw)
	}
	if st, got := served("/federation/received-assets/" + id2 + "/original"); st != http.StatusOK || !bytes.Equal(got, body2) {
		t.Fatalf("version 2's original: %d", st)
	}
	if st, _ := served("/federation/received-assets/" + id1); st != http.StatusNotFound {
		t.Fatalf("version 1 after it was replaced: %d, want 404", st)
	}
	st, size, painted := manifestOf(id2)
	if st != http.StatusOK || size != "120x80" || painted != g.b.url+"/api/v1"+originalAt(id2) {
		t.Fatalf("version 2's manifest: %d %s painted %q", st, size, painted)
	}
	if st, got := served(originalAt(id2)); st != http.StatusOK || !bytes.Equal(got, body2) {
		t.Fatalf("version 2's painted original: %d", st)
	}
	if st, _, _ := manifestOf(id1); st != http.StatusNotFound {
		t.Fatalf("version 1's manifest after it was replaced: %d, want 404", st)
	}
	if st, _ := served(originalAt(id1)); st != http.StatusNotFound {
		t.Fatalf("version 1's original at its position after it was replaced: %d, want 404", st)
	}
	if ids := listed(); len(ids) != 1 || ids[0] != id2 {
		t.Fatalf("listed after the replacement: %v, want version 2 only", ids)
	}
	// After the cutover, searching finds version 2 by its own name, and
	// version 1's name finds only what version 2 also matches.
	if ids := searched(name2); len(ids) != 1 || ids[0] != id2 {
		t.Fatalf("searching %q after the replacement: %v, want version 2", name2, ids)
	}
	if !strings.Contains(strings.ToLower(name2), strings.ToLower(name1)) {
		if ids := searched(name1); len(ids) != 0 {
			t.Fatalf("searching %q after the replacement: %v, want nothing", name1, ids)
		}
	}
	led := g.ledgerOnB(id2)
	if len(led) == 0 || led[len(led)-1] != "ingestion/success/" {
		t.Fatalf("version 2's ledger: %v", led)
	}

	// A deletes the asset: B withdraws every version.
	g.deleteOnA(o, "")
	g.recordStateOnB(ann1, "withdrawn/withdrawn")
	g.recordStateOnB(ann2, "withdrawn/withdrawn")
	for _, id := range []string{id1, id2} {
		st, raw := served("/federation/received-assets/" + id)
		if st != http.StatusGone || !bytes.Contains(raw, []byte(`"last_version":"`+assetURI+`/versions/2"`)) {
			t.Fatalf("record %s after the withdrawal: %d %s", id, st, raw)
		}
		if recordPins(id) != 0 {
			t.Fatalf("record %s keeps %d pins after the withdrawal", id, recordPins(id))
		}
		if st, raw := served("/federation/received-assets/" + id + "/manifest"); st != http.StatusGone ||
			!bytes.Contains(raw, []byte(`"last_version":"`+assetURI+`/versions/2"`)) {
			t.Fatalf("record %s's manifest after the withdrawal: %d %s", id, st, raw)
		}
		if st, raw := served(originalAt(id)); st != http.StatusGone ||
			!bytes.Contains(raw, []byte(`"last_version":"`+assetURI+`/versions/2"`)) {
			t.Fatalf("record %s's original at its position after the withdrawal: %d %s", id, st, raw)
		}
	}
}

// #1575: a new version uploaded on A reaches B under the share that
// already exists, with no revoke or regrant. A's production version
// reconciler seals version 2 and, in that transaction, announces it to
// B under the live share; B receives it as version 1's successor.
func TestTwoStack_ANewVersionIsAnnouncedWithoutARegrant(t *testing.T) {
	g := archivalGate(t)
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	member := g.memberOnB()
	ctx := context.Background()

	o, share, ann1, id1 := g.importedOnB()
	body2 := pngBytes(t)
	// #1595: version 2's upload request carries its own base name, so the
	// real upload API and its receipt record it as version 2's.
	hash2, receipt := g.uploadOnANamed(body2, "harbour-v2.png")
	if st := g.api(g.a, http.MethodPost, "/assets/"+o.asset.String()+"/versions", map[string]any{
		"file_hash": hash2, "upload_receipt": receipt, "expected_version": 1, "file_extension": "png"}, nil); st != http.StatusCreated {
		t.Fatalf("version 2 on A: %d", st)
	}
	v2 := g.sealedOnA(o)
	for n, want := range map[int]string{1: "harbour.png", 2: "harbour-v2.png"} {
		var name, source string
		if err := g.a.pool.QueryRow(ctx, `SELECT COALESCE(original_basename, ''), original_basename_source FROM asset_versions
			WHERE asset_id = $1 AND number = $2`, o.asset, n).Scan(&name, &source); err != nil || name != want || source != "upload_request" {
			t.Fatalf("A's version %d base name %q (%s, %v), want %q from the upload request", n, name, source, err, want)
		}
	}
	// Version 2's announcement is selected by its identity (the sealed
	// version and the existing share), not as the later of the two by
	// created_at, which need not order as they were recorded (rev812).
	var ann2 string
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if ann := g.announcementsOnA(o); len(ann) == 2 {
			if uri, n := g.announcementOfVersionOnA(o, v2, share); n == 1 {
				ann2 = uri
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ann2 == "" {
		t.Fatalf("A announced %d versions, want version 2 announced under the existing share", len(g.announcementsOnA(o)))
	}
	var shareID, versionNumber string
	if err := g.a.pool.QueryRow(ctx, `SELECT a.payload->>'share_id', v.number::text FROM activities a
		JOIN asset_versions v ON v.id::text = a.payload->>'version_id' WHERE a.activity_uri = $1`, ann2).Scan(&shareID, &versionNumber); err != nil ||
		shareID != share || versionNumber != "2" {
		t.Fatalf("A's second announcement is version %s under share %s (%v), want version 2 under %s", versionNumber, shareID, err, share)
	}
	g.recordStateOnB(ann2, "complete")
	g.recordStateOnB(ann1, "superseded")
	id2 := g.receivedOnB(ann2)
	if st, got := g.getOnB(member, "/federation/received-assets/"+id2+"/original"); st != http.StatusOK || !bytes.Equal(got, body2) {
		t.Fatalf("version 2's original on B: %d", st)
	}
	// #1595: each received version declares its own version's name.
	for id, want := range map[string]string{id1: "harbour.png", id2: "harbour-v2.png"} {
		var declared *string
		if err := g.b.pool.QueryRow(ctx, `SELECT declared_original_filename FROM federation_received_asset_files
			WHERE received_asset_id = $1::uuid AND role = 'original'`, id).Scan(&declared); err != nil || declared == nil || *declared != want {
			t.Fatalf("B's record %s declares %v (%v), want %q", id, declared, err, want)
		}
	}
	if st, _ := g.getOnB(member, "/federation/received-assets/"+id1); st != http.StatusNotFound {
		t.Fatalf("version 1 after it was replaced: %d", st)
	}

	// Selector regression (rev812), after the genuine receipt above.
	// TEST-ONLY PERTURBATION: only version 2's announcement row on A has
	// its created_at moved before version 1's, as a wall clock stepped
	// back would have recorded it, and it is restored exactly. Nothing
	// else (payload, published, version ids, wire, capture, dispatch work,
	// outbox or B's records) is touched. Picking "the second by
	// created_at" then names version 1, while the identity selection still
	// names version 2.
	var created2 time.Time
	if err := g.a.pool.QueryRow(ctx, `SELECT created_at FROM activities WHERE activity_uri = $1`, ann2).Scan(&created2); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		if _, err := g.a.pool.Exec(context.Background(), `UPDATE activities SET created_at = $2 WHERE activity_uri = $1`, ann2, created2); err != nil {
			t.Errorf("restore %s created_at: %v", ann2, err)
		}
	}
	tag, err := g.a.pool.Exec(ctx, `UPDATE activities SET created_at = (SELECT created_at FROM activities WHERE activity_uri = $2) - interval '1 second'
		WHERE activity_uri = $1`, ann2, ann1)
	if err != nil || tag.RowsAffected() != 1 {
		restore()
		t.Fatalf("perturb %s: %v (%d rows)", ann2, err, tag.RowsAffected())
	}
	chrono := g.announcementsOnA(o)
	byIdentity, n := g.announcementOfVersionOnA(o, v2, share)
	restore()
	t.Logf("perturbed order: chronological %v; by identity %s (%d)", chrono, byIdentity, n)
	if len(chrono) != 2 || chrono[1] != ann1 {
		t.Fatalf("the perturbation did not reverse the chronological order: %v", chrono)
	}
	if n != 1 || byIdentity != ann2 {
		t.Fatalf("the identity selection after the perturbation is %s (%d), want version 2's %s", byIdentity, n, ann2)
	}
	var restored time.Time
	if err := g.a.pool.QueryRow(ctx, `SELECT created_at FROM activities WHERE activity_uri = $1`, ann2).Scan(&restored); err != nil || !restored.Equal(created2) {
		t.Fatalf("%s created_at %s after the restore (%v), want %s", ann2, restored, err, created2)
	}

	// Nothing else is announced: A's reconciler running again adds none.
	if n := len(g.announcementsOnA(o)); n != 2 {
		t.Fatalf("A announced %d times, want 2", n)
	}
}

// #1575 (migration 00093): a version replaced before it was sealed is
// never announced, nor are its bytes sent. A's next sealed version names
// version 1 as its predecessor, and B receives it as version 1's
// successor, two numbers up. A rendition successor of it (a re-rendered
// access copy, sealed by A's reconciler) then follows it as usual.
func TestTwoStack_AVersionReplacedBeforeItWasSealedIsPassedOver(t *testing.T) {
	g := archivalGate(t)
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	member := g.memberOnB()
	ctx := context.Background()

	o, share, ann1, id1 := g.importedOnB()
	replace := func(body []byte, expected int, unverified bool) string {
		t.Helper()
		hash, receipt := g.uploadOnA(body)
		if unverified {
			// The original fails its fixity check before A seals it, so
			// version 2 can never be sealed: it stays a draft.
			if _, err := g.a.pool.Exec(ctx, `UPDATE storage_variants SET fixity_status = 'mismatch'
				WHERE object_hash = $1 AND variant_key = 'original'`, hash); err != nil {
				t.Fatal(err)
			}
		}
		if st := g.api(g.a, http.MethodPost, "/assets/"+o.asset.String()+"/versions", map[string]any{
			"file_hash": hash, "upload_receipt": receipt, "expected_version": expected, "file_extension": "png"}, nil); st != http.StatusCreated {
			t.Fatalf("version %d on A: %d", expected+1, st)
		}
		return hash
	}
	hash2 := replace(pngBytes(t), 1, true)
	body3 := pngBytes(t)
	hash3 := replace(body3, 2, false)
	g.sealedOnA(o)
	announcement := func(n int) string {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if ann := g.announcementsOnA(o); len(ann) == n {
				return ann[n-1]
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("A announced %d versions, want %d", len(g.announcementsOnA(o)), n)
		return ""
	}
	numberOnA := func(ann string) string {
		t.Helper()
		var shareID, number string
		if err := g.a.pool.QueryRow(ctx, `SELECT a.payload->>'share_id', v.number::text FROM activities a
			JOIN asset_versions v ON v.id::text = a.payload->>'version_id' WHERE a.activity_uri = $1`, ann).Scan(&shareID, &number); err != nil || shareID != share {
			t.Fatalf("announcement %s: share %s (%v)", ann, shareID, err)
		}
		return number
	}
	ann3 := announcement(2)
	if n := numberOnA(ann3); n != "3" {
		t.Fatalf("A's second announcement is version %s, want version 3 (version 2 stayed a draft)", n)
	}
	g.recordStateOnB(ann3, "complete")
	g.recordStateOnB(ann1, "superseded")
	id3 := g.receivedOnB(ann3)
	if n := g.countOnB(`SELECT count(*) FROM federation_received_assets s JOIN federation_received_assets p ON p.id = s.predecessor_id
		WHERE s.id::text = $1 AND p.id::text = $2 AND s.version_number = 3 AND p.version_number = 1`, id3, id1); n != 1 {
		t.Fatal("B's version 3 is not linked to its version 1")
	}
	if st, got := g.getOnB(member, "/federation/received-assets/"+id3+"/original"); st != http.StatusOK || !bytes.Equal(got, body3) {
		t.Fatalf("version 3's original on B: %d", st)
	}
	if n := g.countOnB(`SELECT count(*) FROM storage_objects WHERE hash = $1`, hash2); n != 0 {
		t.Fatal("the abandoned version's bytes reached B")
	}

	// A re-rendered access copy of version 3: A's reconciler seals a
	// rendition successor, version 4, which follows version 3.
	if _, err := g.storageOf(g.a).PutVariant(ctx, hash3, "hires", bytes.NewReader(pngBytes(t)), "image/webp"); err != nil {
		t.Fatal(err)
	}
	ann4 := announcement(3)
	if n := numberOnA(ann4); n != "4" {
		t.Fatalf("A's third announcement is version %s, want the rendition successor 4", n)
	}
	g.recordStateOnB(ann4, "complete")
	g.recordStateOnB(ann3, "superseded")
	if n := g.countOnB(`SELECT count(*) FROM federation_received_assets WHERE peer_id = $1 AND state <> 'rejected'`, g.peerAonB); n < 3 {
		t.Fatalf("B holds %d versions", n)
	}
	if n := len(g.announcementsOnA(o)); n != 3 {
		t.Fatalf("A announced %d times, want 3", n)
	}
}

// #1575 (spec v1 §17.2.8): an asset's mature and aiProvenance flags, end
// to end. A edits the flags through its real API; B shows them on the
// record it holds, its tier and visibility unchanged. A new file version
// follows; a second edit, made while that version's announcement is still
// on its way, reaches B before the version it names, is kept, and still
// shows once the version is complete. A withdraws the asset; B withdraws
// every version.
func TestTwoStack_AnAssetsFlagsFollowItsOrigin(t *testing.T) {
	g := archivalGate(t)
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	member := g.memberOnB()
	ctx := context.Background()

	o, _, ann1, id1 := g.importedOnB()
	patch := func(body map[string]any) {
		t.Helper()
		if st := g.api(g.a, http.MethodPatch, "/assets/"+o.asset.String(), body, nil); st != http.StatusOK {
			t.Fatalf("PATCH on A: %d", st)
		}
	}
	// revisionsOnB counts B's Updates naming the version that carry the
	// given flags. Matching the flags, not only the type and version, is
	// what makes it the edit's own Update (#1823): the import's
	// descriptive-metadata Update also names the version, is recorded
	// asynchronously and can reach B after the edit is made, but it carries
	// the flags from before the edit, so it never matches.
	revisionsOnB := func(versionSuffix string, mature bool, ai *string) int {
		return g.countOnB(`SELECT count(*) FROM federation_received_asset_revisions
			WHERE activity_type = 'Update' AND version_uri LIKE '%' || $1 AND origin_asset_uri LIKE '%' || $2
			AND mature = $3 AND ai_provenance IS NOT DISTINCT FROM $4`,
			versionSuffix, o.asset.String(), mature, ai)
	}
	waitRevisions := func(versionSuffix string, mature bool, ai *string) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if revisionsOnB(versionSuffix, mature, ai) >= 1 {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		want := "none"
		if ai != nil {
			want = *ai
		}
		t.Fatalf("B kept no Update naming %s with mature=%v aiProvenance=%s", versionSuffix, mature, want)
	}
	generated := "generated"
	declared := func(id string) map[string]any {
		t.Helper()
		st, raw := g.getOnB(member, "/federation/received-assets/"+id)
		if st != http.StatusOK {
			t.Fatalf("B's detail of %s: %d", id, st)
		}
		var d struct {
			Declared map[string]any `json:"declared"`
			Asset    struct {
				Sensitivity string `json:"sensitivity"`
			} `json:"asset"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		if d.Asset.Sensitivity != "public" {
			t.Fatalf("B's record tier changed: %s", d.Asset.Sensitivity)
		}
		return d.Declared
	}

	// 1. The flags change on A.
	if d := declared(id1); d["mature"] != false || d["aiProvenance"] != nil {
		t.Fatalf("B before the edit: %v", d)
	}
	patch(map[string]any{"mature": true, "ai_provenance": "generated"})
	waitRevisions("/versions/1", true, &generated)
	if d := declared(id1); d["mature"] != true || d["aiProvenance"] != "generated" {
		t.Fatalf("B after the edit: %v", d)
	}

	// 2. A new file version, its announcement held at B's door; a second
	// edit meanwhile names it, and reaches B first.
	var held atomic.Int32
	g.b.setInboxFront(func(w http.ResponseWriter, r *http.Request, h http.Handler) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			if bytes.Contains(body, []byte(`"aa:AssetVersion"`)) && bytes.Contains(body, []byte(o.asset.String()+"/versions/2")) {
				held.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		h.ServeHTTP(w, r)
	})
	body2 := pngBytes(t)
	hash2, receipt := g.uploadOnA(body2)
	if st := g.api(g.a, http.MethodPost, "/assets/"+o.asset.String()+"/versions", map[string]any{
		"file_hash": hash2, "upload_receipt": receipt, "expected_version": 1, "file_extension": "png"}, nil); st != http.StatusCreated {
		t.Fatalf("version 2 on A: %d", st)
	}
	g.sealedOnA(o)
	deadline := time.Now().Add(60 * time.Second)
	for held.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if held.Load() == 0 {
		t.Fatal("A never tried to deliver version 2")
	}
	patch(map[string]any{"mature": false, "clear_ai_provenance": true})
	waitRevisions("/versions/2", false, nil)
	if n := g.countOnB(`SELECT count(*) FROM federation_received_assets WHERE origin_asset_uri LIKE '%' || $1 AND version_number = 2`,
		o.asset.String()); n != 0 {
		t.Fatalf("B holds %d records of version 2 before its announcement arrived", n)
	}
	g.b.setInboxFront(nil)
	if _, err := g.a.pool.Exec(ctx, `UPDATE federation_outbox o SET next_attempt_at = now() FROM activities a
		WHERE a.id = o.activity_id AND a.activity_type = 'aa:AssetVersion' AND a.object_local_id = $1 AND o.status = 'queued'`,
		o.asset.String()); err != nil {
		t.Fatal(err)
	}
	g.a.wakeOutbox(t)
	ann := g.announcementsOnA(o)
	ann2 := ann[len(ann)-1]
	g.recordStateOnB(ann2, "complete")
	g.recordStateOnB(ann1, "superseded")
	id2 := g.receivedOnB(ann2)
	if d := declared(id2); d["mature"] != false || d["aiProvenance"] != nil {
		t.Fatalf("B's version 2, after the Update that reached it first: %v", d)
	}
	if st, got := g.getOnB(member, "/federation/received-assets/"+id2+"/original"); st != http.StatusOK || !bytes.Equal(got, body2) {
		t.Fatalf("version 2's original on B: %d", st)
	}

	// 3. A withdraws the asset: every version on B is withdrawn.
	g.deleteOnA(o, "")
	g.recordStateOnB(ann1, "withdrawn/withdrawn")
	g.recordStateOnB(ann2, "withdrawn/withdrawn")
	if st, _ := g.getOnB(member, "/federation/received-assets/"+id2); st != http.StatusGone {
		t.Fatalf("version 2 after the withdrawal: %d", st)
	}
}

// uploadOnANamed is uploadOnA with the upload request's
// X-Original-Filename set to name (#1595): it uploads body through A's
// real upload API as A's admin and returns its hash and upload receipt.
// uploadOnA always sends "harbour.png"; folding the two together belongs
// with a change to its file.
func (g *casGate) uploadOnANamed(body []byte, name string) (hash, receipt string) {
	g.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, g.a.url+"/api/v1/storage/objects", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+g.a.token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Content-Type", "image/png")
	req.Header.Set("X-Original-Filename", name)
	resp, err := (&http.Client{Transport: g.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var up struct {
		Hash    string `json:"hash"`
		Receipt string `json:"upload_receipt"`
	}
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &up) != nil || up.Receipt == "" {
		g.t.Fatalf("upload: %d %s", resp.StatusCode, raw)
	}
	sum := sha256.Sum256(body)
	if up.Hash != hex.EncodeToString(sum[:]) {
		g.t.Fatalf("A stored %s for bytes hashing to %x", up.Hash, sum)
	}
	return up.Hash, up.Receipt
}

// jpegSized is an opaque w x h JPEG of random-looking pixels.
func jpegSized(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if _, err := rand.Read(img.Pix); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// pngSized is a real, decodable PNG of w x h random opaque pixels (as
// pngBytes, at another size).
func pngSized(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	_, _ = rand.Read(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
