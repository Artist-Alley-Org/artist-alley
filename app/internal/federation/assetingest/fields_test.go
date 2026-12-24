// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776 against a live database: an asset Update carrying aa:fields
// (asset-fields-1, spec v1 §19.6) admitted by ApplyFlagUpdate, its
// snapshot kept with its revision (fields.go), and the current snapshot
// derived from what is kept. The peer holds the four tokens because the
// test writes them into its stored intersection (a unit fixture; the
// handshake that stores them is the two-instance gate's). Skips without
// AA_DB_PASSWORD.

package assetingest_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetingest"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/casfetch"
)

const fieldsProfiles = `["share-lifecycle-1", "archival-1", "original-transfer-1", "asset-metadata-1", "asset-fields-1"]`

const flSchema = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// fieldsFx is fx whose peer holds the four asset-fields-1 tokens.
func fieldsFx(t *testing.T) *fx {
	t.Helper()
	f := newFx(t)
	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, f.peerID, fieldsProfiles)
	return f
}

// flEntry is one aa:fields entry (value is raw JSON), written with its
// keys in a non-canonical order.
func flEntry(code, typ, value string) string {
	return `{"value":` + value + `, "type":"` + typ + `", "schema":"` + flSchema + `", "code":"` + code + `"}`
}

func flMember(entries ...string) []byte {
	return []byte(`{ "fields": [` + strings.Join(entries, ", ") + `] }`)
}

// fieldsUpdate is the origin's signed Update of a naming version n with
// files, carrying member as aa:fields, published at p.
func (f *fx) fieldsUpdate(a *asset, n int, files []map[string]any, member []byte, p time.Time) *federation.Envelope {
	f.t.Helper()
	e := f.flagUpdate(a, n, files, false, "", p)
	e.Extra[federation.MemberAssetFields] = member
	mdSign(e)
	return e
}

func (f *fx) fieldsSnapshots(a *asset) int {
	return f.count(`SELECT count(*) FROM federation_received_asset_fields m
		JOIN federation_received_asset_revisions r ON r.id = m.revision_id
		WHERE r.peer_id = $1 AND r.origin_asset_uri = $2`, f.peerID, a.uri)
}

func (f *fx) currentFields(a *asset) *assetingest.FieldsRevision {
	f.t.Helper()
	m, err := f.ingest.CurrentFields(context.Background(), f.peerID, a.uri)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// currentFieldsText renders the current snapshot as "code=value;..." with
// text values, "<empty>" for a clear, and "<none>" for none.
func (f *fx) currentFieldsText(a *asset) string {
	f.t.Helper()
	m := f.currentFields(a)
	if m == nil {
		return "<none>"
	}
	if len(m.Snapshot.Fields) == 0 {
		return "<empty>"
	}
	var parts []string
	for _, e := range m.Snapshot.Fields {
		v := "?"
		if e.Value.Text != nil {
			v = *e.Value.Text
		}
		parts = append(parts, e.Code+"="+v)
	}
	return strings.Join(parts, ";")
}

func TestFieldsUpdate_KeptWithItsRevision(t *testing.T) {
	f := fieldsFx(t)
	ctx := context.Background()
	a := f.completeV1()
	before := f.localState()
	metaRows := f.snapshots(a)
	p := time.Date(2026, 12, 23, 10, 0, 0, 123456789, time.UTC)
	u := f.fieldsUpdate(a, 1, a.files, flMember(flEntry("caption", "text", `"Harbour <at> dusk"`), flEntry("shot", "text", `"SQ010"`)), p)
	got, err := f.applyUpdate(u)
	if err != nil || got.RevisionID == uuid.Nil || got.Duplicate {
		t.Fatalf("a fields Update: %+v %v", got, err)
	}
	var member, text, origin, recipient string
	var secs int64
	var nanos int32
	if err := f.pool.QueryRow(ctx, `SELECT member, published_seconds, published_nanos, published_text, origin_signer_key_id, recipient_signer_key_id
		  FROM federation_received_asset_fields WHERE revision_id = $1`, got.RevisionID).
		Scan(&member, &secs, &nanos, &text, &origin, &recipient); err != nil {
		t.Fatal(err)
	}
	// Kept in its RFC 8785 form: sorted keys, no whitespace, < kept as is.
	want := `{"fields":[{"code":"caption","schema":"` + flSchema + `","type":"text","value":"Harbour <at> dusk"},` +
		`{"code":"shot","schema":"` + flSchema + `","type":"text","value":"SQ010"}]}`
	if member != want {
		t.Fatalf("member kept as %s", member)
	}
	if secs != p.Unix() || nanos != 123456789 || text != "2026-12-23T10:00:00.123456789Z" {
		t.Fatalf("published kept as %d.%09d %q", secs, nanos, text)
	}
	if origin != u.Actor+"#main-key" || recipient != f.signer.KeyID || recipient == origin {
		t.Fatalf("signers kept as %q %q", origin, recipient)
	}
	if got := f.currentFieldsText(a); got != "caption=Harbour <at> dusk;shot=SQ010" {
		t.Fatalf("current: %s", got)
	}
	m := f.currentFields(a)
	if m.RevisionID != got.RevisionID || m.ActivityURI != u.ID || !m.Published.Equal(p) || m.VersionURI != f.versionURI(a, 1) || m.Member != want {
		t.Fatalf("current provenance: %+v", m)
	}
	// The fields Update adds no descriptive snapshot.
	if f.snapshots(a) != metaRows {
		t.Fatalf("a fields Update kept a descriptive snapshot (%d, was %d)", f.snapshots(a), metaRows)
	}
	// A newer flags-only Update and a newer metadata Update change nothing
	// here; a newer empty snapshot clears every claim.
	if _, err := f.applyUpdate(f.flagUpdate(a, 1, a.files, true, "", p.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.applyUpdate(f.metaUpdate(a, 1, a.files, mdMember(mdQ("t"), `null`, `null`, `null`), p.Add(2*time.Second))); err != nil {
		t.Fatal(err)
	}
	if got := f.currentFieldsText(a); got != "caption=Harbour <at> dusk;shot=SQ010" {
		t.Fatalf("after other Updates: %s", got)
	}
	if _, err := f.applyUpdate(f.fieldsUpdate(a, 1, a.files, flMember(), p.Add(3*time.Second))); err != nil {
		t.Fatal(err)
	}
	if got := f.currentFieldsText(a); got != "<empty>" {
		t.Fatalf("after a clear: %s", got)
	}
	if f.fieldsSnapshots(a) != 2 {
		t.Fatalf("%d fields snapshots", f.fieldsSnapshots(a))
	}
	// Nothing local changed: no record, file, pin, field, value or asset.
	if after := f.localState(); after != before {
		t.Fatalf("local state changed:\n%s\n%s", before, after)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE federation_received_asset_fields SET member = '{"fields":[]}', snapshot = '{"fields":[]}' WHERE revision_id = $1`,
		got.RevisionID); err == nil {
		t.Fatal("a kept snapshot was rewritten")
	}
}

func TestFieldsUpdate_RefusalsKeepNothing(t *testing.T) {
	f := fieldsFx(t)
	a := f.completeV1()
	p := time.Now().UTC().Add(time.Second)
	good := flEntry("caption", "text", `"x"`)
	cases := []struct {
		name   string
		build  func() *federation.Envelope
		setup  func()
		undo   func()
		reason string
	}{
		{name: "a null value", build: func() *federation.Envelope {
			return f.fieldsUpdate(a, 1, a.files, flMember(flEntry("caption", "text", `null`)), p)
		}, reason: assetingest.ReasonFieldsInvalid},
		{name: "codes out of order", build: func() *federation.Envelope {
			return f.fieldsUpdate(a, 1, a.files, flMember(flEntry("b", "text", `"x"`), flEntry("a", "text", `"y"`)), p)
		}, reason: assetingest.ReasonFieldsInvalid},
		{name: "a repeated code", build: func() *federation.Envelope {
			return f.fieldsUpdate(a, 1, a.files, flMember(good, good), p)
		}, reason: assetingest.ReasonFieldsInvalid},
		{name: "a nested value", build: func() *federation.Envelope {
			return f.fieldsUpdate(a, 1, a.files, flMember(flEntry("caption", "text", `{"x":1}`)), p)
		}, reason: assetingest.ReasonFieldsInvalid},
		{name: "an unknown key", build: func() *federation.Envelope {
			return f.fieldsUpdate(a, 1, a.files, []byte(`{"fields":[],"extra":1}`), p)
		}, reason: assetingest.ReasonFieldsInvalid},
		{name: "a descriptive companion", build: func() *federation.Envelope {
			e := f.flagUpdate(a, 1, a.files, false, "", p)
			var m map[string]any
			_ = json.Unmarshal(e.Extra[federation.MemberArchivalAsset], &m)
			m["description"] = nil
			b, _ := json.Marshal(m)
			e.Extra[federation.MemberArchivalAsset] = b
			e.Extra[federation.MemberAssetFields] = flMember(good)
			mdSign(e)
			return e
		}, reason: assetingest.ReasonFieldsInvalid},
		{name: "beside aa:metadata", build: func() *federation.Envelope {
			e := f.fieldsUpdate(a, 1, a.files, flMember(good), p)
			e.Extra[federation.MemberAssetMetadata] = mdMember(`null`, `null`, `null`, `null`)
			return e
		}, reason: casfetch.ReasonInvalidRequest},
		{name: "asset-fields-1 not stored", build: func() *federation.Envelope { return f.fieldsUpdate(a, 1, a.files, flMember(good), p) },
			setup: func() {
				f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, f.peerID, allProfiles)
			},
			undo: func() {
				f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, f.peerID, fieldsProfiles)
			},
			reason: casfetch.ReasonProfile},
		{name: "no signature", build: func() *federation.Envelope {
			e := f.fieldsUpdate(a, 1, a.files, flMember(good), p)
			e.Signature = nil
			return e
		}, reason: casfetch.ReasonInvalidRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.setup != nil {
				c.setup()
				defer c.undo()
			}
			revs, kept := f.revisions(a), f.fieldsSnapshots(a)
			_, err := f.applyUpdate(c.build())
			wantReason(t, err, c.reason)
			if f.revisions(a) != revs || f.fieldsSnapshots(a) != kept {
				t.Fatalf("kept after a refusal: %d revisions (was %d), %d snapshots (was %d)", f.revisions(a), revs, f.fieldsSnapshots(a), kept)
			}
		})
	}
	t.Run("no live grant", func(t *testing.T) {
		b := f.newAsset(1)
		_, err := f.applyUpdate(f.fieldsUpdate(b, 1, b.files, flMember(good), p))
		wantReason(t, err, casfetch.ReasonNoInboundGrant)
		if f.fieldsSnapshots(b) != 0 || f.revisions(b) != 0 {
			t.Fatal("kept without a grant")
		}
	})
}

func TestFieldsUpdate_ReplayAndConflicts(t *testing.T) {
	f := fieldsFx(t)
	a := f.completeV1()
	p := time.Date(2026, 12, 23, 11, 0, 0, 500, time.UTC)
	u := f.fieldsUpdate(a, 1, a.files, flMember(flEntry("caption", "text", `"one"`)), p)
	first, err := f.applyUpdate(u)
	if err != nil {
		t.Fatal(err)
	}
	// The same activity, its member written with other whitespace and the
	// same keys: a duplicate, its first record kept.
	same := *u
	same.Extra = map[string]json.RawMessage{}
	for k, v := range u.Extra {
		same.Extra[k] = v
	}
	same.Extra[federation.MemberAssetFields] = []byte(`{"fields":[{"code":"caption","type":"text","schema":"` + flSchema + `","value":"one"}]}`)
	mdSign(&same)
	dup, err := f.applyUpdate(&same)
	if err != nil || !dup.Duplicate || dup.RevisionID != first.RevisionID {
		t.Fatalf("a redelivery: %+v %v", dup, err)
	}
	for name, change := range map[string]func(e *federation.Envelope){
		"another value": func(e *federation.Envelope) {
			e.Extra[federation.MemberAssetFields] = flMember(flEntry("caption", "text", `"two"`))
		},
		"no aa:fields":         func(e *federation.Envelope) { delete(e.Extra, federation.MemberAssetFields) },
		"another nanosecond":   func(e *federation.Envelope) { e.Published = e.Published.Add(time.Nanosecond) },
		"an empty set instead": func(e *federation.Envelope) { e.Extra[federation.MemberAssetFields] = flMember() },
	} {
		t.Run(name, func(t *testing.T) {
			e := *u
			e.Extra = map[string]json.RawMessage{}
			for k, v := range u.Extra {
				e.Extra[k] = v
			}
			change(&e)
			mdSign(&e)
			_, err := f.applyUpdate(&e)
			wantReason(t, err, assetingest.ReasonActivityConflict)
		})
	}
	if got := f.currentFieldsText(a); got != "caption=one" || f.fieldsSnapshots(a) != 1 {
		t.Fatalf("after the conflicts: %s, %d snapshots", got, f.fieldsSnapshots(a))
	}
}

// The current snapshot is the greatest by signed published to the
// nanosecond, then activity URI byte by byte, whatever the delivery order.
func TestFieldsUpdate_OrderIsFullPrecisionAndStable(t *testing.T) {
	f := fieldsFx(t)
	a := f.completeV1()
	p := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	older := f.fieldsUpdate(a, 1, a.files, flMember(flEntry("c", "text", `"older"`)), p.Add(10))
	newer := f.fieldsUpdate(a, 1, a.files, flMember(flEntry("c", "text", `"newer"`)), p.Add(11))
	// Newer first: the older one, delivered after, never wins.
	for _, e := range []*federation.Envelope{newer, older} {
		if _, err := f.applyUpdate(e); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.currentFieldsText(a); got != "c=newer" {
		t.Fatalf("one nanosecond apart, reversed: %s", got)
	}
	// A tie on published: the greater activity URI.
	lo := f.fieldsUpdate(a, 1, a.files, flMember(flEntry("c", "text", `"lo"`)), p.Add(time.Second))
	hi := f.fieldsUpdate(a, 1, a.files, flMember(flEntry("c", "text", `"hi"`)), p.Add(time.Second))
	lo.ID = f.origin.srv.URL + "/activities/a-" + uuid.NewString()
	hi.ID = f.origin.srv.URL + "/activities/b-" + uuid.NewString()
	mdSign(lo)
	mdSign(hi)
	for _, e := range []*federation.Envelope{hi, lo} {
		if _, err := f.applyUpdate(e); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.currentFieldsText(a); got != "c=hi" {
		t.Fatalf("a published tie: %s", got)
	}
}

// A snapshot naming a version not held yet is kept and pending; it becomes
// current once that version completes, without being rewritten, and stays
// so on every read.
func TestFieldsUpdate_HeldBeforeItsVersionThenActivated(t *testing.T) {
	f := fieldsFx(t)
	ctx := context.Background()
	a := f.newAsset(1)
	f.grant(f.peerID, a.uri, nil)
	if _, err := f.applyUpdate(f.fieldsUpdate(a, 1, a.files, flMember(flEntry("c", "text", `"early"`)), time.Now().UTC().Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if f.fieldsSnapshots(a) != 1 || f.currentFieldsText(a) != "<none>" {
		t.Fatalf("before the version: %d snapshots, current %s", f.fieldsSnapshots(a), f.currentFieldsText(a))
	}
	var kept string
	_ = f.pool.QueryRow(ctx, `SELECT to_jsonb(m)::text FROM federation_received_asset_fields m
		JOIN federation_received_asset_revisions r ON r.id = m.revision_id WHERE r.origin_asset_uri = $1`, a.uri).Scan(&kept)
	sched, err := f.schedule(f.signedV(a, 1, a.files))
	if err != nil || sched.State != assetingest.StatePending {
		t.Fatalf("version 1 scheduled: %+v %v", sched, err)
	}
	if got := f.currentFieldsText(a); got != "<none>" {
		t.Fatalf("a pending version made %s current", got)
	}
	if v1, err := f.process(sched.RecordID); err != nil || v1.State != assetingest.StateComplete {
		t.Fatalf("version 1: %+v %v", v1, err)
	}
	for i := 0; i < 2; i++ {
		if got := f.currentFieldsText(a); got != "c=early" {
			t.Fatalf("read %d after the version completed: %s", i, got)
		}
	}
	var now string
	_ = f.pool.QueryRow(ctx, `SELECT to_jsonb(m)::text FROM federation_received_asset_fields m
		JOIN federation_received_asset_revisions r ON r.id = m.revision_id WHERE r.origin_asset_uri = $1`, a.uri).Scan(&now)
	if kept != now {
		t.Fatal("activation rewrote the kept snapshot")
	}
	// A version held with another file set is refused, and a tombstone
	// ends the current snapshot.
	other, _ := f.originals(1)
	_, err = f.applyUpdate(f.fieldsUpdate(a, 1, other, flMember(flEntry("c", "text", `"wrong files"`)), time.Now().UTC().Add(2*time.Second)))
	wantReason(t, err, assetingest.ReasonVersionConflict)
	if _, err := f.withdraw(f.deleteOf(a, f.tombstone(a, "withdrawn"))); err != nil {
		t.Fatal(err)
	}
	if got := f.currentFieldsText(a); got != "<none>" {
		t.Fatalf("after the tombstone: %s", got)
	}
	_, err = f.applyUpdate(f.fieldsUpdate(a, 1, a.files, flMember(flEntry("c", "text", `"late"`)), time.Now().UTC().Add(3*time.Second)))
	wantReason(t, err, assetingest.ReasonWithdrawn)
}

// The peer is validated outside the transaction and read again FOR SHARE
// inside it: a fourth token dropped in between refuses the Update.
func TestFieldsUpdate_PeerReadAgainUnderTheLocks(t *testing.T) {
	f := fieldsFx(t)
	a := f.completeV1()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	validated := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	svc := assetingest.New(assetingest.Deps{Pool: f.pool, Storage: f.svc, Grants: f.grants, Fetcher: f.client,
		Audit: audit.NewRecorder(f.pool, logger), Logger: logger,
		Peers: hookedPeers{inner: peers{pool: f.pool}, after: func() {
			once.Do(func() { close(validated); <-proceed })
		}}})
	e := f.fieldsUpdate(a, 1, a.files, flMember(flEntry("c", "text", `"x"`)), time.Now().UTC().Add(time.Second))
	revs := f.revisions(a)
	done := make(chan error, 1)
	go func() {
		_, err := svc.ApplyFlagUpdate(context.Background(), assetingest.Announcement{PeerID: f.peerID, Envelope: e, Signer: f.signer})
		done <- err
	}()
	<-validated
	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, f.peerID, allProfiles)
	defer f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, f.peerID, fieldsProfiles)
	close(proceed)
	wantReason(t, <-done, casfetch.ReasonProfile)
	if f.revisions(a) != revs || f.fieldsSnapshots(a) != 0 {
		t.Fatal("kept after the peer lost asset-fields-1")
	}
}
