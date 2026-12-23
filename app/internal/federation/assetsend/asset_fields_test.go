// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776 against a live database: the sender's aa:fields capture and
// re-check (asset_fields.go), through CaptureAssetFields and
// Source.AssetFieldsMember, over real asset, field definition, opt-in,
// value, peer and share rows. Nothing here records an activity or sends
// anything: the primitives have no caller yet. Skips without
// AA_DB_PASSWORD.
//
// The capture reads every opted-in definition in the database. Each test
// creates its own definitions under a random code prefix and removes them
// (their values and opt-ins cascade) in a cleanup; expectations are only
// about this test's asset, whose values only this test writes.

package assetsend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetsend"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/metadata"
)

const allFieldsTokens = `["share-lifecycle-1","archival-1","original-transfer-1","asset-metadata-1","asset-fields-1"]`

type afx struct {
	*fx
	prefix string
	fpeer  uuid.UUID
}

func newAfx(t *testing.T) *afx {
	t.Helper()
	f := newFx(t)
	a := &afx{fx: f, prefix: "af" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM field_definition WHERE code LIKE $1`, a.prefix+"%")
	})
	a.fpeer = a.fieldsPeer(allFieldsTokens)
	return a
}

// fieldsPeer is a connected, enabled peer holding caps.
func (a *afx) fieldsPeer(caps string) uuid.UUID {
	a.t.Helper()
	var id uuid.UUID
	if err := a.pool.QueryRow(context.Background(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status,
		    handshake_by_user_ref, capabilities)
		VALUES ($1, 'fields receiver', 'k', TRUE, 'connected', $2, $3::jsonb) RETURNING id`,
		"https://fields-"+uuid.NewString()[:8]+".example", a.owner, caps).Scan(&id); err != nil {
		a.t.Fatal(err)
	}
	a.t.Cleanup(func() { _, _ = a.pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
	return id
}

// grant is an aa:Share activity and a live, peer-wide original-file share
// of asset to peer, granted by the owner.
func (a *afx) grant(asset, peer uuid.UUID) (share, activity uuid.UUID) {
	a.t.Helper()
	return a.grantBy(asset, peer, a.owner)
}

// grantBy is grant by another grantor: one grantor holds at most one live
// share of an object to a peer.
func (a *afx) grantBy(asset, peer uuid.UUID, grantor int64) (share, activity uuid.UUID) {
	a.t.Helper()
	ctx := context.Background()
	if err := a.pool.QueryRow(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
		VALUES ($1, 'aa:Share', $2, $3, '{}'::jsonb) RETURNING id`, base+"/activities/"+uuid.NewString(), base+"/users/owner", a.owner).
		Scan(&activity); err != nil {
		a.t.Fatal(err)
	}
	if err := a.pool.QueryRow(ctx, `INSERT INTO federation_shares (grantor_user_ref, object_kind, object_id, peer_id, scope,
		    granted_activity_id, allow_original)
		VALUES ($1, 'asset', $2, $3, 'view', $4, TRUE) RETURNING id`, grantor, asset, peer, activity).Scan(&share); err != nil {
		a.t.Fatal(err)
	}
	return share, activity
}

// def inserts one asset field definition named prefix_name; cols override
// the defaults.
func (a *afx) def(name, typ string, cols map[string]any) (uuid.UUID, string) {
	a.t.Helper()
	code := a.prefix + "_" + name
	row := map[string]any{"code": code, "label": "Label " + name, "type": typ}
	for k, v := range cols {
		row[k] = v
	}
	keys := make([]string, 0, len(row))
	for k := range row {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	args, ph := []any{}, []string{}
	for i, k := range keys {
		args = append(args, row[k])
		ph = append(ph, fmt.Sprintf("$%d", i+1))
	}
	var id uuid.UUID
	if err := a.pool.QueryRow(context.Background(), `INSERT INTO field_definition (`+strings.Join(keys, ", ")+`) VALUES (`+
		strings.Join(ph, ", ")+`) RETURNING id`, args...).Scan(&id); err != nil {
		a.t.Fatalf("seed field %s: %v", code, err)
	}
	return id, code
}

func (a *afx) optIn(field uuid.UUID) {
	a.t.Helper()
	a.exec(`INSERT INTO federation_field_value_sharing (field_id, shared_by_user_ref) VALUES ($1, $2)`, field, a.owner)
}

// shared is def then optIn.
func (a *afx) shared(name, typ string, cols map[string]any) (uuid.UUID, string) {
	a.t.Helper()
	id, code := a.def(name, typ, cols)
	a.optIn(id)
	return id, code
}

// set stores one value: col is the value column, expr its SQL (with $3).
// A value already stored is replaced, with every other value column NULL.
func (a *afx) set(asset, field uuid.UUID, col, expr string, v any) {
	a.t.Helper()
	sets := []string{}
	for _, c := range []string{"value_text", "value_num", "value_date", "value_options", "value_ref"} {
		if c == col {
			sets = append(sets, c+" = EXCLUDED."+c)
		} else {
			sets = append(sets, c+" = NULL")
		}
	}
	a.exec(`INSERT INTO asset_field_value (asset_id, field_id, `+col+`) VALUES ($1, $2, `+expr+`)
		ON CONFLICT (asset_id, field_id) DO UPDATE SET `+strings.Join(sets, ", "), asset, field, v)
}

func (a *afx) text(asset, field uuid.UUID, v string) { a.set(asset, field, "value_text", "$3", v) }

func (a *afx) captureErr(asset, peer uuid.UUID) (*assetsend.AssetFieldsCapture, error) {
	var c *assetsend.AssetFieldsCapture
	ctx := context.Background()
	err := pgx.BeginTxFunc(ctx, a.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM assets WHERE id = $1 FOR UPDATE`, asset); err != nil {
			return err
		}
		var err error
		c, err = assetsend.CaptureAssetFields(ctx, tx, asset, peer)
		return err
	})
	return c, err
}

func (a *afx) capture(asset, peer uuid.UUID) *assetsend.AssetFieldsCapture {
	a.t.Helper()
	c, err := a.captureErr(asset, peer)
	if err != nil {
		a.t.Fatalf("capture: %v", err)
	}
	return c
}

func (a *afx) record(c *assetsend.AssetFieldsCapture) json.RawMessage {
	a.t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		a.t.Fatal(err)
	}
	return b
}

func (a *afx) recheck(asset, peer uuid.UUID, rec json.RawMessage) (json.RawMessage, error) {
	return a.src.AssetFieldsMember(context.Background(), asset, peer, rec)
}

// declared is the declaration of a stored definition now.
func (a *afx) declared(field uuid.UUID) metadata.PeerFieldDeclaration {
	a.t.Helper()
	row, err := metadata.New(a.pool).GetFieldValueSharing(context.Background(), pgtype.UUID{Bytes: field, Valid: true})
	if err != nil {
		a.t.Fatal(err)
	}
	d, reason, err := metadata.DeclarePeerSharedField(row.FieldDefinition, 1)
	if err != nil || reason != "" {
		a.t.Fatalf("declare %s: %q %v", field, reason, err)
	}
	return d
}

func wantFieldsRefused(t *testing.T, err error, reason string, entry int) {
	t.Helper()
	var r *assetsend.AssetFieldsRefusal
	if !errors.As(err, &r) || r.Reason != reason || r.Entry != entry || !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("err %v, want refusal %s at %d", err, reason, entry)
	}
}

func canonical(t *testing.T, entries ...federation.AssetFieldEntry) string {
	t.Helper()
	sort.Slice(entries, func(i, j int) bool { return entries[i].Code < entries[j].Code })
	b, err := federation.AssetFieldsSnapshot{Fields: append([]federation.AssetFieldEntry{}, entries...)}.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const fieldsTree = `{"values":[
	{"value":"europe","label":"Europe","children":[
		{"value":"fr","label":"France"},
		{"value":"gaul","label":"Gaul","status":"archived","children":[{"value":"lutetia","label":"Lutetia"}]}]},
	{"value":"asia","label":"Asia","status":"deprecated"}]}`

const fieldsPick = `{"values":[{"value":"b","label":"Bee"},{"value":"a","label":"Ay"},{"value":"c"},{"value":"old","status":"archived"}]}`

// The spec's code bound is the one the opt-in and the declaration use.
func TestAssetFields_CodeBoundIsTheWireBound(t *testing.T) {
	if metadata.SharedFieldMaxCodeBytes != federation.AssetFieldsMaxCodeBytes {
		t.Fatalf("metadata %d, federation %d", metadata.SharedFieldMaxCodeBytes, federation.AssetFieldsMaxCodeBytes)
	}
}

// Every carried type, from its one stored column, exactly: text kept with
// its spaces, tab, line feed and Unicode; numbers as doubles; booleans from
// 0 and 1; a date as its UTC calendar date; a datetime in UTC with its
// microseconds; select and tree as the stored node code; multi_select sorted.
// The member is the shared codec's canonical encoding, each entry naming its
// definition's declared digest, and the re-check returns it byte for byte.
func TestAssetFieldsCapture_EveryCarriedTypeExactly(t *testing.T) {
	a := newAfx(t)
	as := a.newAsset("public", true)
	share, act := a.grant(as.id, a.fpeer)
	txt := "  Café\t東京\nline two "
	long := strings.Repeat("ü", federation.AssetFieldsMaxLongtextBytes/2)

	tText, cText := a.shared("t_text", "text", nil)
	tLong, cLong := a.shared("t_long", "longtext", nil)
	tNum, cNum := a.shared("t_num", "number", nil)
	tBig, cBig := a.shared("t_big", "number", nil)
	tYes, cYes := a.shared("t_yes", "boolean", nil)
	tNo, cNo := a.shared("t_no", "boolean", nil)
	tDate, cDate := a.shared("t_date", "date", nil)
	tTime, cTime := a.shared("t_time", "datetime", nil)
	tTime2, cTime2 := a.shared("t_time2", "datetime", nil)
	tSel, cSel := a.shared("t_sel", "select", map[string]any{"options": fieldsPick})
	tMulti, cMulti := a.shared("t_multi", "multi_select", map[string]any{"options": fieldsPick})
	tTree, cTree := a.shared("t_tree", "tree", map[string]any{"options": fieldsTree, "applies_to": []int64{1, 5}})

	a.text(as.id, tText, txt)
	a.text(as.id, tLong, long)
	a.set(as.id, tNum, "value_num", "$3", -3.25)
	a.set(as.id, tBig, "value_num", "$3", 1e21)
	a.set(as.id, tYes, "value_num", "$3", 1.0)
	a.set(as.id, tNo, "value_num", "$3", 0.0)
	a.set(as.id, tDate, "value_date", "$3::timestamptz", "2026-12-23T23:30:00-05:00")
	a.set(as.id, tTime, "value_date", "$3::timestamptz", "2026-12-23T10:15:30.123456+02:00")
	a.set(as.id, tTime2, "value_date", "$3::timestamptz", "2026-01-02T03:04:05.120000Z")
	a.text(as.id, tSel, "a")
	a.set(as.id, tMulti, "value_options", "$3", []string{"c", "a", "b"})
	a.text(as.id, tTree, "fr")

	c := a.capture(as.id, a.fpeer)
	if c.V != 1 || c.AssetID != as.id || c.PeerID != a.fpeer || c.ShareID != share || c.ShareActivityID != act ||
		c.OwnerUserRef != a.owner || c.Sensitivity != "public" || c.Unrepresentable != nil || c.Withheld != nil {
		t.Fatalf("capture %+v", c)
	}
	e := func(id uuid.UUID, code, typ string, v federation.AssetFieldValue) federation.AssetFieldEntry {
		return federation.AssetFieldEntry{Code: code, Type: typ, Schema: a.declared(id).Schema, Value: v}
	}
	f, n, tr, fa, day := -3.25, 1e21, true, false, "2026-12-24"
	t1 := time.Date(2026, 12, 23, 8, 15, 30, 123456000, time.UTC)
	t2 := time.Date(2026, 1, 2, 3, 4, 5, 120000000, time.UTC)
	sel, tree := "a", "fr"
	want := canonical(t,
		e(tText, cText, "text", federation.AssetFieldValue{Text: &txt}),
		e(tLong, cLong, "longtext", federation.AssetFieldValue{Text: &long}),
		e(tNum, cNum, "number", federation.AssetFieldValue{Number: &f}),
		e(tBig, cBig, "number", federation.AssetFieldValue{Number: &n}),
		e(tYes, cYes, "boolean", federation.AssetFieldValue{Bool: &tr}),
		e(tNo, cNo, "boolean", federation.AssetFieldValue{Bool: &fa}),
		e(tDate, cDate, "date", federation.AssetFieldValue{Date: &day}),
		e(tTime, cTime, "datetime", federation.AssetFieldValue{DateTime: &t1}),
		e(tTime2, cTime2, "datetime", federation.AssetFieldValue{DateTime: &t2}),
		e(tSel, cSel, "select", federation.AssetFieldValue{Option: &sel}),
		e(tMulti, cMulti, "multi_select", federation.AssetFieldValue{Options: []string{"a", "b", "c"}}),
		e(tTree, cTree, "tree", federation.AssetFieldValue{Option: &tree}),
	)
	if c.Member != want {
		t.Fatalf("member\n%s\nwant\n%s", c.Member, want)
	}
	for _, frag := range []string{`"value":"2026-12-24"`, `"value":"2026-12-23T08:15:30.123456Z"`, `"value":"2026-01-02T03:04:05.12Z"`,
		`"value":["a","b","c"]`, `"value":true`, `"value":false`, `"value":"fr"`} {
		if !strings.Contains(c.Member, frag) {
			t.Fatalf("member lacks %s: %s", frag, c.Member)
		}
	}
	snap, err := federation.ParseAssetFields([]byte(c.Member))
	if err != nil || len(snap.Fields) != 12 {
		t.Fatalf("the receiver's parser: %v", err)
	}
	for i, s := range c.Sources {
		if s.Code != snap.Fields[i].Code || s.FieldID != a.declared(s.FieldID).FieldID {
			t.Fatalf("sources[%d] %+v for %s", i, s, snap.Fields[i].Code)
		}
	}
	got, err := a.recheck(as.id, a.fpeer, a.record(c))
	if err != nil || string(got) != c.Member {
		t.Fatalf("re-check %s %v", got, err)
	}
}

// Default off, and an opt-in is never enough: a field with no opt-in is not
// considered at all; an opted-in field that is gated, retired, inapplicable
// or of a type the profile does not carry is withheld and only counted; a
// missing or empty value is absent. Neither a withheld value nor a withheld
// field's code appears anywhere in the capture.
func TestAssetFieldsCapture_DefaultOffAndThePolicy(t *testing.T) {
	a := newAfx(t)
	as := a.newAsset("team", true)
	a.grant(as.id, a.fpeer)
	secret := "withheld-" + uuid.NewString()

	off, offCode := a.def("off", "text", nil) // never opted in
	ok, okCode := a.shared("ok", "text", nil)
	gated, gatedCode := a.shared("gated", "text", map[string]any{"read_capability": "metadata.secret.read"})
	dep, depCode := a.shared("dep", "text", map[string]any{"status": "deprecated"})
	arch, archCode := a.shared("arch", "text", map[string]any{"status": "archived"})
	other, otherCode := a.shared("other", "text", map[string]any{"applies_to": []int64{999}})
	ref, refCode := a.shared("ref", "reference", nil) // opted in directly: the API would refuse it
	rich, richCode := a.shared("rich", "rich_text", nil)
	_, _ = a.shared("missing", "text", nil)
	empty, _ := a.shared("empty", "text", nil)
	emptyMulti, _ := a.shared("emptymulti", "multi_select", map[string]any{"options": fieldsPick})
	mirror, mirrorCode := a.shared("mirror", "text", map[string]any{"mirrors_column": "title"})

	for _, id := range []uuid.UUID{off, gated, dep, arch, other, rich} {
		a.text(as.id, id, secret)
	}
	a.text(as.id, ok, "shared value")
	a.set(as.id, ref, "value_ref", "$3", as.id)
	a.text(as.id, empty, "")
	a.set(as.id, emptyMulti, "value_options", "$3", []string{})
	_ = mirror // a mirrored field holds no value row (its trigger refuses one)

	c := a.capture(as.id, a.fpeer)
	v := "shared value"
	if want := canonical(t, federation.AssetFieldEntry{Code: okCode, Type: "text", Schema: a.declared(ok).Schema,
		Value: federation.AssetFieldValue{Text: &v}}); c.Member != want {
		t.Fatalf("member %s, want %s", c.Member, want)
	}
	wantW := map[string]int{metadata.SharingWithheldGated: 1, metadata.SharingWithheldRetired: 2,
		metadata.SharingWithheldNotApplicable: 1, metadata.SharingWithheldUnsupported: 2}
	if !reflect.DeepEqual(c.Withheld, wantW) || c.Unrepresentable != nil || c.Sensitivity != "team" {
		t.Fatalf("withheld %v unrepresentable %v", c.Withheld, c.Unrepresentable)
	}
	rec := a.record(c)
	for _, leak := range []string{secret, offCode, gatedCode, depCode, archCode, otherCode, refCode, richCode, mirrorCode,
		"metadata.secret.read"} {
		if bytes.Contains(rec, []byte(leak)) {
			t.Fatalf("the capture names %q: %s", leak, rec)
		}
	}
	// No opted-in field with a value: an empty snapshot, a deliberate clear,
	// which the re-check returns while the grant qualifies.
	other2 := a.newAsset("public", true)
	a.grant(other2.id, a.fpeer)
	c2 := a.capture(other2.id, a.fpeer)
	if c2.Member != `{"fields":[]}` || len(c2.Sources) != 0 || c2.Withheld != nil {
		t.Fatalf("empty capture %+v", c2)
	}
	if got, err := a.recheck(other2.id, a.fpeer, a.record(c2)); err != nil || string(got) != `{"fields":[]}` {
		t.Fatalf("empty re-check %s %v", got, err)
	}
}

// A well-formed value the wire cannot carry is left out with a bounded
// reason under its (eligible, ungated) code; nothing is cut or coerced.
func TestAssetFieldsCapture_UnrepresentableValuesAreLeftOut(t *testing.T) {
	a := newAfx(t)
	as := a.newAsset("public", true)
	a.grant(as.id, a.fpeer)
	opts := make([]string, 0, 65)
	terms := make([]string, 0, 65)
	for i := 0; i < 65; i++ {
		opts = append(opts, fmt.Sprintf(`{"value":"o%02d"}`, i))
		terms = append(terms, fmt.Sprintf("o%02d", i))
	}
	many := `{"values":[` + strings.Join(opts, ",") + `]}`
	cases := []struct {
		name, typ string
		cols      map[string]any
		col, expr string
		v         any
		reason    string
	}{
		{"long", "text", nil, "value_text", "$3", strings.Repeat("x", federation.AssetFieldsMaxTextBytes+1), assetsend.FieldsOmitOverLimit},
		{"cr", "text", nil, "value_text", "$3", "one\r\ntwo", assetsend.FieldsOmitInvalid},
		{"nul", "longtext", nil, "value_text", "$3", "a\x01b", assetsend.FieldsOmitInvalid},
		{"retired", "select", map[string]any{"options": fieldsPick}, "value_text", "$3", "old", assetsend.FieldsOmitNotPortable},
		{"unknown", "select", map[string]any{"options": fieldsPick}, "value_text", "$3", "zzz", assetsend.FieldsOmitNotPortable},
		{"label", "select", map[string]any{"options": fieldsPick}, "value_text", "$3", "Bee", assetsend.FieldsOmitNotPortable},
		{"under", "tree", map[string]any{"options": fieldsTree}, "value_text", "$3", "lutetia", assetsend.FieldsOmitNotPortable},
		{"dup", "multi_select", map[string]any{"options": fieldsPick}, "value_options", "$3", []string{"a", "a"}, assetsend.FieldsOmitInvalid},
		{"oldterm", "multi_select", map[string]any{"options": fieldsPick}, "value_options", "$3", []string{"a", "old"}, assetsend.FieldsOmitNotPortable},
		{"toomany", "multi_select", map[string]any{"options": many}, "value_options", "$3", terms, assetsend.FieldsOmitOverLimit},
		{"nan", "number", nil, "value_num", "'NaN'::float8", nil, assetsend.FieldsOmitInvalid},
		{"inf", "number", nil, "value_num", "'-Infinity'::float8", nil, assetsend.FieldsOmitInvalid},
		{"forever", "date", nil, "value_date", "'infinity'::timestamptz", nil, assetsend.FieldsOmitInvalid},
		{"far", "datetime", nil, "value_date", "'10000-01-01T00:00:00Z'::timestamptz", nil, assetsend.FieldsOmitInvalid},
	}
	want := map[string]string{}
	for _, k := range cases {
		id, code := a.shared(k.name, k.typ, k.cols)
		if k.v == nil {
			a.exec(`INSERT INTO asset_field_value (asset_id, field_id, `+k.col+`) VALUES ($1, $2, `+k.expr+`)`, as.id, id)
		} else {
			a.set(as.id, id, k.col, k.expr, k.v)
		}
		want[code] = k.reason
	}
	good, goodCode := a.shared("good", "text", nil)
	a.text(as.id, good, "kept")
	c := a.capture(as.id, a.fpeer)
	if !reflect.DeepEqual(c.Unrepresentable, want) {
		t.Fatalf("unrepresentable %v\nwant %v", c.Unrepresentable, want)
	}
	if len(c.Sources) != 1 || c.Sources[0].Code != goodCode || !strings.Contains(c.Member, `"value":"kept"`) {
		t.Fatalf("capture %+v", c)
	}
	for _, k := range cases {
		if s, ok := k.v.(string); ok && strings.Contains(c.Member, s) {
			t.Fatalf("the member holds %s's value", k.name)
		}
	}
}

// A stored row that contradicts its definition fails the capture: nothing
// is captured, and the error names no value.
func TestAssetFieldsCapture_MalformedReadsFailClosed(t *testing.T) {
	secret := "malformed-" + uuid.NewString()
	for name, setup := range map[string]func(a *afx, as asset){
		"a boolean that is not 0 or 1": func(a *afx, as asset) {
			id, _ := a.shared("b", "boolean", nil)
			a.set(as.id, id, "value_num", "$3", 2.0)
		},
		"a text field holding a number": func(a *afx, as asset) {
			id, _ := a.shared("t", "text", nil)
			a.set(as.id, id, "value_num", "$3", 4.0)
		},
		"a select holding options": func(a *afx, as asset) {
			id, _ := a.shared("s", "select", map[string]any{"options": fieldsPick})
			a.set(as.id, id, "value_options", "$3", []string{secret})
		},
		"two columns set": func(a *afx, as asset) {
			id, _ := a.shared("two", "text", nil)
			a.exec(`INSERT INTO asset_field_value (asset_id, field_id, value_text, value_num) VALUES ($1, $2, $3, 1)`, as.id, id, secret)
		},
		"undecodable options": func(a *afx, as asset) {
			id, _ := a.shared("bad", "select", map[string]any{"options": `{"values":[{"value":"a","status":"hidden"}]}`})
			a.text(as.id, id, "a")
		},
		"capabilities that are not an array": func(a *afx, as asset) {
			a.exec(`UPDATE federation_peers SET capabilities = '{"asset-fields-1":1}'::jsonb WHERE id = $1`, a.fpeer)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAfx(t)
			as := a.newAsset("public", true)
			a.grant(as.id, a.fpeer)
			ok, _ := a.shared("fine", "text", nil)
			a.text(as.id, ok, "fine")
			setup(a, as)
			c, err := a.captureErr(as.id, a.fpeer)
			if c != nil || !errors.Is(err, assetsend.ErrAssetFieldsMalformed) || errors.Is(err, federation.ErrNotFederated) {
				t.Fatalf("capture %+v %v", c, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("the error names a value: %v", err)
			}
		})
	}
}

// The asset, the peer and the grant: each failing condition refuses the
// capture with its reason, and nothing is captured.
func TestAssetFieldsCapture_SourcePeerAndGrantDenials(t *testing.T) {
	type env struct {
		a     *afx
		as    asset
		share uuid.UUID
		peer  uuid.UUID
	}
	for name, c := range map[string]struct {
		mutate func(e *env)
		reason string
	}{
		"restricted":    {func(e *env) { e.a.exec(`UPDATE assets SET sensitivity = 'restricted' WHERE id = $1`, e.as.id) }, assetsend.FieldsRefusedTier},
		"embargoed":     {func(e *env) { e.a.exec(`UPDATE assets SET sensitivity = 'embargo' WHERE id = $1`, e.as.id) }, assetsend.FieldsRefusedTier},
		"deleted":       {func(e *env) { e.a.exec(`UPDATE assets SET deleted_at = now() WHERE id = $1`, e.as.id) }, assetsend.FieldsRefusedAssetNotLive},
		"unowned":       {func(e *env) { e.a.exec(`UPDATE assets SET owner_user_ref = NULL WHERE id = $1`, e.as.id) }, assetsend.FieldsRefusedAssetUnowned},
		"no such asset": {func(e *env) { e.as.id = uuid.New() }, assetsend.FieldsRefusedAssetMissing},
		"no such peer":  {func(e *env) { e.peer = uuid.New() }, assetsend.FieldsRefusedPeerMissing},
		"peer disabled": {func(e *env) { e.a.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, e.peer) }, assetsend.FieldsRefusedPeerUnavailable},
		"peer blocked": {func(e *env) {
			e.a.exec(`UPDATE federation_peers SET enabled = FALSE, blocked = TRUE WHERE id = $1`, e.peer)
		}, assetsend.FieldsRefusedPeerUnavailable},
		"peer pending": {func(e *env) {
			e.a.exec(`UPDATE federation_peers SET status = 'pending_outbound' WHERE id = $1`, e.peer)
		}, assetsend.FieldsRefusedPeerUnavailable},
		"no asset-fields-1":    {func(e *env) { e.peer = e.a.fieldsPeer(`["archival-1","original-transfer-1","asset-metadata-1"]`) }, assetsend.FieldsRefusedProfile},
		"no asset-metadata-1":  {func(e *env) { e.peer = e.a.fieldsPeer(`["archival-1","original-transfer-1","asset-fields-1"]`) }, assetsend.FieldsRefusedProfile},
		"no original-transfer": {func(e *env) { e.peer = e.a.fieldsPeer(`["archival-1","asset-metadata-1","asset-fields-1"]`) }, assetsend.FieldsRefusedProfile},
		"another peer's grant": {func(e *env) { e.peer = e.a.fieldsPeer(allFieldsTokens) }, assetsend.FieldsRefusedNoGrant},
		"grant revoked":        {func(e *env) { e.a.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, e.share) }, assetsend.FieldsRefusedNoGrant},
		"grant expired": {func(e *env) {
			e.a.exec(`UPDATE federation_shares SET expires_at = now() - interval '1 second' WHERE id = $1`, e.share)
		}, assetsend.FieldsRefusedNoGrant},
		"no original file": {func(e *env) { e.a.exec(`UPDATE federation_shares SET allow_original = FALSE WHERE id = $1`, e.share) }, assetsend.FieldsRefusedNoGrant},
		"a user's grant": {func(e *env) {
			e.a.exec(`UPDATE federation_shares SET target_user_url = 'https://x.example/users/u' WHERE id = $1`, e.share)
		}, assetsend.FieldsRefusedNoGrant},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAfx(t)
			e := &env{a: a, as: a.newAsset("public", true), peer: a.fpeer}
			e.share, _ = a.grant(e.as.id, a.fpeer)
			id, _ := a.shared("v", "text", nil)
			a.text(e.as.id, id, "value")
			c.mutate(e)
			got, err := a.captureErr(e.as.id, e.peer)
			if got != nil {
				t.Fatalf("captured %+v", got)
			}
			wantFieldsRefused(t, err, c.reason, -1)
			if c.reason == assetsend.FieldsRefusedProfile && !errors.Is(err, federation.ErrProfileNotNegotiated) {
				t.Fatalf("a missing token is not profile_not_negotiated: %v", err)
			}
		})
	}
	// The calling contract: one snapshot, so READ COMMITTED is refused
	// before anything is read.
	a := newAfx(t)
	as := a.newAsset("public", true)
	a.grant(as.id, a.fpeer)
	err := pgx.BeginTxFunc(context.Background(), a.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		_, err := assetsend.CaptureAssetFields(context.Background(), tx, as.id, a.fpeer)
		return err
	})
	if !errors.Is(err, assetsend.ErrAssetFieldsNeedSnapshot) {
		t.Fatalf("read committed: %v", err)
	}
}

// A snapshot over the member bounds is cleared whole, never shortened.
func TestAssetFieldsCapture_OverTheMemberBoundsClearsWhole(t *testing.T) {
	t.Run("more than 64 entries", func(t *testing.T) {
		a := newAfx(t)
		as := a.newAsset("public", true)
		a.grant(as.id, a.fpeer)
		for i := 0; i < federation.AssetFieldsMaxEntries+1; i++ {
			id, _ := a.shared(fmt.Sprintf("n%02d", i), "text", nil)
			a.text(as.id, id, "v")
		}
		c := a.capture(as.id, a.fpeer)
		if c.Member != `{"fields":[]}` || len(c.Sources) != 0 || len(c.Unrepresentable) != federation.AssetFieldsMaxEntries+1 {
			t.Fatalf("capture %s, %d sources, %d cleared", c.Member, len(c.Sources), len(c.Unrepresentable))
		}
		for code, r := range c.Unrepresentable {
			if r != assetsend.FieldsOmitMemberOverLimit {
				t.Fatalf("%s: %s", code, r)
			}
		}
	})
	t.Run("more than 65536 bytes", func(t *testing.T) {
		a := newAfx(t)
		as := a.newAsset("public", true)
		a.grant(as.id, a.fpeer)
		for i := 0; i < 4; i++ {
			id, _ := a.shared(fmt.Sprintf("l%d", i), "longtext", nil)
			a.text(as.id, id, strings.Repeat("y", federation.AssetFieldsMaxLongtextBytes))
		}
		c := a.capture(as.id, a.fpeer)
		if c.Member != `{"fields":[]}` || len(c.Unrepresentable) != 4 {
			t.Fatalf("capture %.200s %v", c.Member, c.Unrepresentable)
		}
	})
	t.Run("exactly at the bound", func(t *testing.T) {
		a := newAfx(t)
		as := a.newAsset("public", true)
		a.grant(as.id, a.fpeer)
		for i := 0; i < federation.AssetFieldsMaxEntries; i++ {
			id, _ := a.shared(fmt.Sprintf("m%02d", i), "text", nil)
			a.text(as.id, id, "v")
		}
		c := a.capture(as.id, a.fpeer)
		if len(c.Sources) != federation.AssetFieldsMaxEntries || c.Unrepresentable != nil {
			t.Fatalf("%d sources %v", len(c.Sources), c.Unrepresentable)
		}
	})
}

// Revoke and replacement grants: a capture records the grant it was made
// under (the oldest live one); a re-check is bound to exactly that grant,
// so a newer grant never reauthorizes an older capture, while a capture made
// under the newer grant passes.
func TestAssetFieldsGrants_RevokeAndReplacement(t *testing.T) {
	a := newAfx(t)
	as := a.newAsset("public", true)
	first, firstAct := a.grant(as.id, a.fpeer)
	id, _ := a.shared("g", "text", nil)
	a.text(as.id, id, "value")
	c1 := a.capture(as.id, a.fpeer)
	if c1.ShareID != first || c1.ShareActivityID != firstAct {
		t.Fatalf("capture under %s, want %s", c1.ShareID, first)
	}
	// A second live grant to the same peer (by another grantor) does not
	// change the one used.
	var grantor2 int64
	if err := a.pool.QueryRow(context.Background(), `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Grantor', 1) RETURNING ref`,
		"g2-"+uuid.NewString()[:8]).Scan(&grantor2); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = a.pool.Exec(context.Background(), `DELETE FROM federation_shares WHERE grantor_user_ref = $1`, grantor2)
		_, _ = a.pool.Exec(context.Background(), `DELETE FROM activities WHERE actor_user_ref = $1`, a.owner)
		_, _ = a.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, grantor2)
	})
	second, secondAct := a.grantBy(as.id, a.fpeer, grantor2)
	if c := a.capture(as.id, a.fpeer); c.ShareID != first {
		t.Fatalf("with two live grants the capture used %s", c.ShareID)
	}
	a.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, first)
	_, err := a.recheck(as.id, a.fpeer, a.record(c1))
	wantFieldsRefused(t, err, assetsend.FieldsRefusedGrantNotLive, -1)
	c2 := a.capture(as.id, a.fpeer)
	if c2.ShareID != second || c2.ShareActivityID != secondAct || c2.Member != c1.Member {
		t.Fatalf("replacement capture %+v", c2)
	}
	if got, err := a.recheck(as.id, a.fpeer, a.record(c2)); err != nil || string(got) != c2.Member {
		t.Fatalf("replacement re-check %s %v", got, err)
	}
	// The recorded grant id with another granting activity is not that grant.
	tampered := *c2
	tampered.ShareActivityID = firstAct
	_, err = a.recheck(as.id, a.fpeer, a.record(&tampered))
	wantFieldsRefused(t, err, assetsend.FieldsRefusedGrantNotLive, -1)
	a.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, second)
	_, err = a.captureErr(as.id, a.fpeer)
	wantFieldsRefused(t, err, assetsend.FieldsRefusedNoGrant, -1)
	_, err = a.recheck(as.id, a.fpeer, a.record(c2))
	wantFieldsRefused(t, err, assetsend.FieldsRefusedGrantNotLive, -1)
}

// The re-check returns the recorded bytes and nothing else: a later value
// edit, a value removed, or a newly opted-in field changes nothing.
func TestAssetFieldsMember_PreservesTheExactRecordedBytes(t *testing.T) {
	a := newAfx(t)
	as := a.newAsset("public", true)
	a.grant(as.id, a.fpeer)
	x, _ := a.shared("x", "text", nil)
	y, _ := a.shared("y", "number", nil)
	a.text(as.id, x, "first")
	a.set(as.id, y, "value_num", "$3", 2.5)
	c := a.capture(as.id, a.fpeer)
	rec := a.record(c)
	recCopy := bytes.Clone(rec)
	a.text(as.id, x, "edited later")
	a.exec(`DELETE FROM asset_field_value WHERE asset_id = $1 AND field_id = $2`, as.id, y)
	z, _ := a.shared("z", "text", nil)
	a.text(as.id, z, "new field")
	for i := 0; i < 2; i++ {
		got, err := a.recheck(as.id, a.fpeer, rec)
		if err != nil || string(got) != c.Member {
			t.Fatalf("re-check %d: %s %v", i, got, err)
		}
	}
	if !bytes.Equal(rec, recCopy) {
		t.Fatal("the re-check changed the record")
	}
	if fresh := a.capture(as.id, a.fpeer); fresh.Member == c.Member {
		t.Fatalf("a fresh capture should differ: %s", fresh.Member)
	}
}

// Everything the re-check requires, one change at a time from a permitted
// two-entry record: each refuses the member whole, naming the entry for a
// field, and changes nothing; undone, the record is permitted again.
func TestAssetFieldsMember_RefusesWhatNoLongerQualifies(t *testing.T) {
	type env struct {
		a      *afx
		as     asset
		x, y   uuid.UUID
		yCode  string
		share  uuid.UUID
		other  uuid.UUID
		record json.RawMessage
	}
	setup := func(t *testing.T) *env {
		a := newAfx(t)
		e := &env{a: a, as: a.newAsset("public", true)}
		e.share, _ = a.grant(e.as.id, a.fpeer)
		e.x, _ = a.shared("x", "text", nil)
		e.y, e.yCode = a.shared("y", "select", map[string]any{"options": fieldsPick})
		a.text(e.as.id, e.x, "ex")
		a.text(e.as.id, e.y, "b")
		c := a.capture(e.as.id, a.fpeer)
		if len(c.Sources) != 2 || c.Sources[1].FieldID != e.y {
			t.Fatalf("setup capture %+v", c)
		}
		e.record = a.record(c)
		return e
	}
	for name, c := range map[string]struct {
		mutate func(e *env)
		undo   func(e *env)
		reason string
		entry  int
	}{
		"opted out": {func(e *env) { e.a.exec(`DELETE FROM federation_field_value_sharing WHERE field_id = $1`, e.y) },
			func(e *env) { e.a.optIn(e.y) }, assetsend.FieldsRefusedFieldWithheld, 1},
		"now gated": {func(e *env) { e.a.exec(`UPDATE field_definition SET read_capability = 'x.read' WHERE id = $1`, e.y) },
			func(e *env) { e.a.exec(`UPDATE field_definition SET read_capability = NULL WHERE id = $1`, e.y) }, assetsend.FieldsRefusedFieldWithheld, 1},
		"now deprecated": {func(e *env) { e.a.exec(`UPDATE field_definition SET status = 'deprecated' WHERE id = $1`, e.x) },
			func(e *env) { e.a.exec(`UPDATE field_definition SET status = 'active' WHERE id = $1`, e.x) }, assetsend.FieldsRefusedFieldWithheld, 0},
		"no longer applicable": {func(e *env) { e.a.exec(`UPDATE field_definition SET applies_to = '{7}' WHERE id = $1`, e.x) },
			func(e *env) { e.a.exec(`UPDATE field_definition SET applies_to = '{}' WHERE id = $1`, e.x) }, assetsend.FieldsRefusedFieldWithheld, 0},
		"a portable label changed": {func(e *env) { e.a.exec(`UPDATE field_definition SET label = 'Renamed' WHERE id = $1`, e.y) },
			func(e *env) { e.a.exec(`UPDATE field_definition SET label = 'Label y' WHERE id = $1`, e.y) }, assetsend.FieldsRefusedFieldChanged, 1},
		"an option label changed": {func(e *env) {
			e.a.exec(`UPDATE field_definition SET options = $2::jsonb WHERE id = $1`, e.y, strings.Replace(fieldsPick, "Bee", "Bea", 1))
		}, func(e *env) {
			e.a.exec(`UPDATE field_definition SET options = $2::jsonb WHERE id = $1`, e.y, fieldsPick)
		},
			assetsend.FieldsRefusedFieldChanged, 1},
		"deleted and created again": {func(e *env) {
			e.a.exec(`DELETE FROM field_definition WHERE id = $1`, e.y)
			id, _ := e.a.def("y", "select", map[string]any{"options": fieldsPick})
			e.a.optIn(id)
			e.a.text(e.as.id, id, "b")
		}, nil, assetsend.FieldsRefusedFieldWithheld, 1},
		"tier changed": {func(e *env) { e.a.exec(`UPDATE assets SET sensitivity = 'team' WHERE id = $1`, e.as.id) },
			func(e *env) { e.a.exec(`UPDATE assets SET sensitivity = 'public' WHERE id = $1`, e.as.id) }, assetsend.FieldsRefusedTierChanged, -1},
		"restricted": {func(e *env) { e.a.exec(`UPDATE assets SET sensitivity = 'restricted' WHERE id = $1`, e.as.id) },
			func(e *env) { e.a.exec(`UPDATE assets SET sensitivity = 'public' WHERE id = $1`, e.as.id) }, assetsend.FieldsRefusedTier, -1},
		"owner changed": {func(e *env) {
			e.a.exec(`UPDATE assets SET owner_user_ref = (SELECT ref FROM "user" WHERE ref <> $2 ORDER BY ref LIMIT 1) WHERE id = $1`, e.as.id, e.a.owner)
		}, func(e *env) { e.a.exec(`UPDATE assets SET owner_user_ref = $2 WHERE id = $1`, e.as.id, e.a.owner) }, assetsend.FieldsRefusedOwnerChanged, -1},
		"deleted": {func(e *env) { e.a.exec(`UPDATE assets SET deleted_at = now() WHERE id = $1`, e.as.id) },
			func(e *env) { e.a.exec(`UPDATE assets SET deleted_at = NULL WHERE id = $1`, e.as.id) }, assetsend.FieldsRefusedAssetNotLive, -1},
		"peer disabled": {func(e *env) { e.a.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, e.a.fpeer) },
			func(e *env) { e.a.exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, e.a.fpeer) }, assetsend.FieldsRefusedPeerUnavailable, -1},
		"token renegotiated away": {func(e *env) {
			e.a.exec(`UPDATE federation_peers SET capabilities = capabilities - 'asset-fields-1' WHERE id = $1`, e.a.fpeer)
		}, func(e *env) {
			e.a.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, e.a.fpeer, allFieldsTokens)
		}, assetsend.FieldsRefusedProfile, -1},
		"grant expired": {func(e *env) {
			e.a.exec(`UPDATE federation_shares SET expires_at = now() - interval '1 second' WHERE id = $1`, e.share)
		},
			func(e *env) { e.a.exec(`UPDATE federation_shares SET expires_at = NULL WHERE id = $1`, e.share) }, assetsend.FieldsRefusedGrantNotLive, -1},
		"grant narrowed": {func(e *env) { e.a.exec(`UPDATE federation_shares SET allow_original = FALSE WHERE id = $1`, e.share) },
			func(e *env) { e.a.exec(`UPDATE federation_shares SET allow_original = TRUE WHERE id = $1`, e.share) }, assetsend.FieldsRefusedGrantNotLive, -1},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			want, err := e.a.recheck(e.as.id, e.a.fpeer, e.record)
			if err != nil {
				t.Fatalf("before: %v", err)
			}
			c.mutate(e)
			got, err := e.a.recheck(e.as.id, e.a.fpeer, e.record)
			if got != nil {
				t.Fatalf("refused re-check returned %s", got)
			}
			wantFieldsRefused(t, err, c.reason, c.entry)
			if strings.Contains(err.Error(), `"ex"`) || strings.Contains(err.Error(), e.yCode) {
				t.Fatalf("the refusal names a value or a code: %v", err)
			}
			if c.undo != nil {
				c.undo(e)
				if again, err := e.a.recheck(e.as.id, e.a.fpeer, e.record); err != nil || !bytes.Equal(again, want) {
					t.Fatalf("undone: %s %v", again, err)
				}
			}
		})
	}
}

// The record is recognized only exactly: for its own asset and peer, of
// this version, with its member canonical and its sources aligned.
func TestAssetFieldsMember_RecognizesOnlyItsOwnRecord(t *testing.T) {
	a := newAfx(t)
	as := a.newAsset("public", true)
	a.grant(as.id, a.fpeer)
	x, _ := a.shared("x", "text", nil)
	a.text(as.id, x, "ex")
	c := a.capture(as.id, a.fpeer)
	rec := a.record(c)
	other := a.fieldsPeer(allFieldsTokens)
	a.grant(as.id, other)
	_, err := a.recheck(as.id, other, rec)
	wantFieldsRefused(t, err, assetsend.FieldsRefusedWrongTarget, -1)
	_, err = a.recheck(uuid.New(), a.fpeer, rec)
	wantFieldsRefused(t, err, assetsend.FieldsRefusedWrongTarget, -1)

	edit := func(f func(m map[string]any)) json.RawMessage {
		var m map[string]any
		if err := json.Unmarshal(rec, &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		b, _ := json.Marshal(m)
		return b
	}
	for name, bad := range map[string]json.RawMessage{
		"not json":          json.RawMessage(`{`),
		"another version":   edit(func(m map[string]any) { m["v"] = 2 }),
		"an unknown member": edit(func(m map[string]any) { m["extra"] = 1 }),
		"a case variant":    edit(func(m map[string]any) { m["Member"] = m["member"]; delete(m, "member") }),
		"no sources":        edit(func(m map[string]any) { delete(m, "sources") }),
		"non-canonical": edit(func(m map[string]any) {
			m["member"] = strings.Replace(m["member"].(string), `{"fields":`, `{ "fields":`, 1)
		}),
		"sources misaligned": edit(func(m map[string]any) { m["sources"] = []any{map[string]any{"code": "zz", "field_id": x.String()}} }),
		"sources missing":    edit(func(m map[string]any) { m["sources"] = []any{} }),
		"a nil grant":        edit(func(m map[string]any) { m["share_id"] = uuid.Nil.String() }),
		"a repeated member":  json.RawMessage(strings.Replace(string(rec), `"v":1`, `"v":1,"v":1`, 1)),
		"not a member":       edit(func(m map[string]any) { m["member"] = `{"fields":[{"code":"x"}]}` }),
	} {
		if _, err := a.recheck(as.id, a.fpeer, bad); err == nil {
			t.Errorf("%s: accepted", name)
		} else {
			var r *assetsend.AssetFieldsRefusal
			if !errors.As(err, &r) || r.Reason != assetsend.FieldsRefusedRecordInvalid {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
	if got, err := a.recheck(as.id, a.fpeer, rec); err != nil || string(got) != c.Member {
		t.Fatalf("the record itself: %s %v", got, err)
	}
}

// A share authorizes a capture only with a recorded granting activity
// (review correction 1). A share without one, or naming an activity that was
// never recorded, cannot be stored (NOT NULL and a foreign key to
// activities), so no such row can authorize a capture, report a nil
// granting activity, or mask a share that qualifies; the authority statement
// also skips such a row before its order and limit, as the metadata
// authority does. Once a real granting activity is recorded, the share
// qualifies, and the capture records and re-checks that exact activity.
func TestAssetFieldsCapture_AGrantNeedsItsGrantingActivity(t *testing.T) {
	a := newAfx(t)
	as := a.newAsset("public", true)
	id, _ := a.shared("g", "text", nil)
	a.text(as.id, id, "value")
	ctx := context.Background()
	for name, c := range map[string]struct {
		activity any
		code     string
	}{
		"no granting activity":       {nil, "23502"},
		"an activity never recorded": {uuid.New(), "23503"},
	} {
		_, err := a.pool.Exec(ctx, `INSERT INTO federation_shares (grantor_user_ref, object_kind, object_id, peer_id, scope,
			    granted_activity_id, allow_original)
			VALUES ($1, 'asset', $2, $3, 'view', $4, TRUE)`, a.owner, as.id, a.fpeer, c.activity)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != c.code {
			t.Fatalf("%s: a prepared share was stored or refused otherwise: %v", name, err)
		}
	}
	_, err := a.captureErr(as.id, a.fpeer)
	wantFieldsRefused(t, err, assetsend.FieldsRefusedNoGrant, -1)

	share, act := a.grant(as.id, a.fpeer)
	c := a.capture(as.id, a.fpeer)
	if c.ShareID != share || c.ShareActivityID != act || c.ShareActivityID == uuid.Nil {
		t.Fatalf("capture under %s / %s, want %s / %s", c.ShareID, c.ShareActivityID, share, act)
	}
	if got, err := a.recheck(as.id, a.fpeer, a.record(c)); err != nil || string(got) != c.Member {
		t.Fatalf("re-check %s %v", got, err)
	}
}
