// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776: the received-asset custom-value projection through the real
// server: real local definitions created by a schema import, real mapping
// approvals given through POST /fields/federation-mappings, real sessions
// and capabilities, the received-asset detail and the operators' claims
// review over HTTP, and the IIIF manifest from the same handler. The
// received record, its grant and its kept fields snapshot are written as
// the receiver leaves them (the receiver itself is tested in assetingest).
// Skips without AA_DB_PASSWORD.

package http

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

type rfEnv struct {
	*mappingEnv
	peerID  string
	peerURL string
}

func newRFEnv(t *testing.T) *rfEnv {
	t.Helper()
	e := &rfEnv{mappingEnv: newMappingEnv(t)}
	e.peerID = e.peer("rf")
	_ = e.pool.QueryRow(e.ctx, `SELECT instance_url FROM federation_peers WHERE id = $1`, e.peerID).Scan(&e.peerURL)
	return e
}

// refOf is the user ref of a principal created for capability.
func (e *rfEnv) refOf(capability string) int64 {
	e.t.Helper()
	var ref int64
	if err := e.pool.QueryRow(e.ctx, `SELECT ref FROM "user" WHERE username = $1`, e.prefix+"-"+strings.ReplaceAll(capability, ".", "-")).Scan(&ref); err != nil {
		e.t.Fatal(err)
	}
	return ref
}

// digestOf is the digest the receipt recorded for code.
func (e *rfEnv) digestOf(receipt, code string) string {
	e.t.Helper()
	var d string
	if err := e.pool.QueryRow(e.ctx, `SELECT incoming_field_digest FROM field_schema_import_receipt_item WHERE receipt_id = $1 AND code = $2`,
		receipt, code).Scan(&d); err != nil {
		e.t.Fatal(err)
	}
	return d
}

// mapped imports a field, approves it for the peer and returns its digest
// and approval id.
func (e *rfEnv) mapped(code, src string) (digest, approval string) {
	e.t.Helper()
	rid := e.importAs(src, "create")
	a := decodeMapping(e.t, e.approve(e.admin, e.peerID, rid, code, src, none), 201)
	return e.digestOf(rid, code), a.Approval.ApprovalID
}

type rfRecord struct {
	id     uuid.UUID
	object string
	hash   string
}

// record is a complete, public received record from the peer with one
// measured original, granted peer-wide, exactly as the receiver leaves one.
func (e *rfEnv) record() rfRecord {
	e.t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	r := rfRecord{id: uuid.New(), hash: hex.EncodeToString(b)}
	r.object = e.peerURL + "/assets/" + uuid.NewString()
	e.t.Cleanup(func() {
		c := context.Background()
		_, _ = e.pool.Exec(c, `DELETE FROM federation_received_assets WHERE id = $1`, r.id)
		_, _ = e.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, r.hash)
		_, _ = e.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, r.hash)
	})
	member := `{"id":"` + r.object + `","mature":false}`
	if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 3, 'image/png', 'fs')`, []any{r.hash}},
			{`INSERT INTO federation_received_assets
			    (id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
			     file_set_sha256, record, sensitivity, signer_key_id)
			  VALUES ($1, $2, $3, $4, $5, gen_random_uuid(), $6, 1, $7, $8::jsonb, 'public', 'k')`,
				[]any{r.id, e.peerID, e.peerURL + "/activities/" + uuid.NewString(), e.peerURL + "/users/alice", r.object,
					r.object + "/versions/1", strings.Repeat("0", 64), member}},
			{`INSERT INTO federation_received_asset_files
			    (received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename)
			  VALUES ($1, 0, 'original', $2, 3, '[]'::jsonb, 'image/png', 'x.png')`, []any{r.id, r.hash}},
			{`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id) VALUES ($2, 'federation_received_asset', $1::text)`, []any{r.id, r.hash}},
			{`UPDATE federation_received_asset_files SET state = 'verified', verified_at = now(), detected_media_type = 'image/png',
			    detected_by = 'net/http.DetectContentType', pixel_width = 10, pixel_height = 10, geometry_by = 'image.DecodeConfig'
			  WHERE received_asset_id = $1`, []any{r.id}},
			{`UPDATE federation_received_assets SET state = 'complete', completed_at = now(), authorizing_grant_id = gen_random_uuid() WHERE id = $1`, []any{r.id}},
			{`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, allow_original, state)
			  VALUES ($1, $2, $3, 'asset', $4, 'view', FALSE, 'live')`,
				[]any{e.peerID, e.peerURL + "/activities/share-" + uuid.NewString(), e.peerURL + "/users/alice", r.object}},
		} {
			if _, err := tx.Exec(e.ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		e.t.Fatalf("record: %v", err)
	}
	return r
}

// keep stores a fields snapshot of r bound to version (file set fileSet),
// published at, as the receiver keeps one.
func (e *rfEnv) keep(r rfRecord, version, fileSet string, at time.Time, entries ...federation.AssetFieldEntry) string {
	e.t.Helper()
	member, err := federation.AssetFieldsSnapshot{Fields: entries}.MarshalCanonical()
	if err != nil {
		e.t.Fatal(err)
	}
	activity := e.peerURL + "/activities/" + uuid.NewString()
	if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		var rev uuid.UUID
		if err := tx.QueryRow(e.ctx, `INSERT INTO federation_received_asset_revisions
			(peer_id, origin_asset_uri, activity_uri, activity_type, actor_uri, published, version_uri, file_set_sha256, mature, ai_provenance, record)
			VALUES ($1, $2, $3, 'Update', $4, $5, $6, $7, FALSE, NULL, '{}'::jsonb) RETURNING id`,
			e.peerID, r.object, activity, e.peerURL+"/users/alice", at, version, fileSet).Scan(&rev); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `INSERT INTO federation_received_asset_fields
			(revision_id, profile_token, member, snapshot, published_seconds, published_nanos, published_text,
			 origin_signer_key_id, origin_signature_algorithm, origin_signature_value, recipient_signer_key_id)
			VALUES ($1, 'asset-fields-1', $2::text, $2::text::jsonb, $3, $4, $5, $6, 'Ed25519', 'sig', 'https://local.example/actor#main-key')`,
			rev, string(member), at.Unix(), at.Nanosecond(), at.UTC().Format(time.RFC3339Nano), e.peerURL+"/users/alice#main-key")
		return err
	}); err != nil {
		e.t.Fatalf("keep: %v", err)
	}
	return activity
}

func text(code, digest, v string) federation.AssetFieldEntry {
	return federation.AssetFieldEntry{Code: code, Type: "text", Schema: digest, Value: federation.AssetFieldValue{Text: &v}}
}

func option(code, typ, digest, v string) federation.AssetFieldEntry {
	return federation.AssetFieldEntry{Code: code, Type: typ, Schema: digest, Value: federation.AssetFieldValue{Option: &v}}
}

type rfDetail struct {
	status int
	raw    string
	fields map[string]openapi.ReceivedAssetFieldValue
}

func (e *rfEnv) detail(token string, r rfRecord) rfDetail {
	e.t.Helper()
	resp := e.do(http.MethodGet, strings.Replace(e.base, "/fields/federation-mappings", "/federation/received-assets/"+r.id.String(), 1), token, nil)
	d := rfDetail{status: resp.status, raw: string(resp.body), fields: map[string]openapi.ReceivedAssetFieldValue{}}
	if resp.status == http.StatusOK {
		var body openapi.ReceivedAssetDetail
		if err := json.Unmarshal(resp.body, &body); err != nil {
			e.t.Fatal(err)
		}
		if body.CurrentFields != nil {
			for _, f := range body.CurrentFields.Fields {
				d.fields[f.Code] = f
			}
		}
	}
	return d
}

func (e *rfEnv) claims(token string, r rfRecord) (int, map[string]string) {
	e.t.Helper()
	resp := e.do(http.MethodGet, strings.Replace(e.base, "/fields/federation-mappings", "/federation/received-assets/"+r.id.String()+"/field-claims", 1), token, nil)
	out := map[string]string{}
	if resp.status != http.StatusOK {
		return resp.status, out
	}
	var body openapi.ReceivedAssetFieldClaims
	if err := json.Unmarshal(resp.body, &body); err != nil {
		e.t.Fatal(err)
	}
	for _, c := range body.Claims {
		out[c.Code] = c.Verdict
	}
	return resp.status, out
}

// manifest is the record's IIIF metadata labels and values for caller.
func (e *rfEnv) manifest(caller int64, r rfRecord) (int, []string) {
	e.t.Helper()
	h := *e.srv.api.receivedAssets
	h.SiteBaseURL = func(context.Context) string { return "https://local.example" }
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: caller, AuthMethod: "session"})
	resp, err := h.GetReceivedAssetManifest(ctx, openapi.GetReceivedAssetManifestRequestObject{Id: r.id})
	if err != nil {
		e.t.Fatal(err)
	}
	m, ok := resp.(openapi.GetReceivedAssetManifest200JSONResponse)
	if !ok {
		return 404, nil
	}
	var pairs []string
	if m.Body.Metadata != nil {
		for _, p := range *m.Body.Metadata {
			pairs = append(pairs, p.Label["none"][0]+"="+strings.Join(p.Value["none"], ","))
		}
	}
	return 200, pairs
}

func TestReceivedAssetFields_ShownOnlyWhenMappedCompatibleAndReadable(t *testing.T) {
	e := newRFEnv(t)
	caption, credit, stale, stage := e.code("caption"), e.code("credit"), e.code("stale"), e.code("stage")
	capDigest, capApproval := e.mapped(caption, portable(caption, "text", "Caption", "", ""))
	creditRID := e.importAs(portable(credit, "text", "Credit", "", ""), "create") // imported, never approved
	creditDigest := e.digestOf(creditRID, credit)
	e.mapped(stale, portable(stale, "text", "Stale", "", ""))
	stageDigest, _ := e.mapped(stage, portable(stage, "tree", "Stage", mappingOpts, ""))
	other := "sha256:" + strings.Repeat("ab", 32) // a source definition nobody approved

	r := e.record()
	e.keep(r, r.object+"/versions/1", strings.Repeat("0", 64), time.Now().UTC(),
		text(caption, capDigest, "Harbour at dusk"), text(credit, creditDigest, "SECRET-CREDIT"),
		option(stage, "tree", stageDigest, "anim_block"), text(stale, other, "SECRET-STALE"))
	member, sysAdmin := e.member, e.sysAdmin
	memberRef := e.refOf("")

	d := e.detail(member, r)
	if d.status != 200 || len(d.fields) != 2 || d.fields[caption].Value != "Harbour at dusk" || d.fields[caption].Label != "Caption" {
		t.Fatalf("detail %d: %+v %.400s", d.status, d.fields, d.raw)
	}
	if s := d.fields[stage]; s.Value != "anim_block" || s.OptionLabels == nil || !slices.Equal(*s.OptionLabels, []string{"Blocking"}) {
		t.Fatalf("the tree value: %+v", s)
	}
	for _, leak := range []string{"SECRET-CREDIT", "SECRET-STALE", credit, stale} {
		if strings.Contains(d.raw, leak) {
			t.Fatalf("the detail names an unmapped claim (%s)", leak)
		}
	}
	if st, pairs := e.manifest(memberRef, r); st != 200 || !slices.Equal(pairs, []string{"Caption=Harbour at dusk", "Stage=Blocking"}) {
		t.Fatalf("manifest %d: %v", st, pairs)
	}
	// The review: operators only, every claim with its verdict.
	if st, _ := e.claims(member, r); st != 404 {
		t.Fatalf("review as a member: %d", st)
	}
	st, verdicts := e.claims(e.admin, r)
	want := map[string]string{caption: "compatible", credit: "not_approved", stage: "compatible", stale: "approval_stale"}
	if st != 200 || len(verdicts) != 4 {
		t.Fatalf("review %d: %v", st, verdicts)
	}
	for k, v := range want {
		if verdicts[k] != v {
			t.Fatalf("review verdicts %v, want %v", verdicts, want)
		}
	}

	// A local read capability hides the value from who may not read it.
	if _, err := e.pool.Exec(e.ctx, `UPDATE field_definition SET read_capability = 'system.admin' WHERE code = $1`, stage); err != nil {
		t.Fatal(err)
	}
	if d := e.detail(member, r); len(d.fields) != 1 || d.fields[stage].Code != "" {
		t.Fatalf("a gated field shown to a member: %+v", d.fields)
	}
	if d := e.detail(sysAdmin, r); len(d.fields) != 2 {
		t.Fatalf("a gated field hidden from who may read it: %+v", d.fields)
	}
	// A local change of meaning unmaps it at once: a renamed term.
	if _, err := e.pool.Exec(e.ctx, `UPDATE field_definition SET read_capability = NULL,
		options = replace(options::text, '"anim_block"', '"anim_blocking"')::jsonb WHERE code = $1`, stage); err != nil {
		t.Fatal(err)
	}
	if d := e.detail(member, r); len(d.fields) != 1 {
		t.Fatalf("a value of a changed vocabulary shown: %+v", d.fields)
	}
	if _, v := e.claims(e.admin, r); v[stage] != "option_mismatch" {
		t.Fatalf("after the term changed: %v", v)
	}
	// Revoking the approval unmaps the caption; nothing else changes.
	if r := e.revoke(e.admin, capApproval); r.status != 200 {
		t.Fatalf("revoke: %d %.300s", r.status, r.body)
	}
	if d := e.detail(member, r); d.status != 200 || d.fields[caption].Code != "" || strings.Contains(d.raw, "current_fields") {
		t.Fatalf("after the revocation: %+v %.300s", d.fields, d.raw)
	}
	if _, v := e.claims(e.admin, r); v[caption] != "not_approved" {
		t.Fatalf("after the revocation: %v", v)
	}
	// No grant: the record and its review are the same 404.
	if _, err := e.pool.Exec(e.ctx, `UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second' WHERE object_uri = $1`, r.object); err != nil {
		t.Fatal(err)
	}
	if d := e.detail(member, r); d.status != 404 {
		t.Fatalf("without a grant: %d", d.status)
	}
	if st, _ := e.claims(e.admin, r); st != 404 {
		t.Fatalf("review without a grant: %d", st)
	}
	if st, _ := e.manifest(memberRef, r); st != 404 {
		t.Fatalf("manifest without a grant: %d", st)
	}
}

// The newest snapshot replaces the whole set, a clear included; one bound
// to a version that is not held here verified is never current; and a
// record no longer viewable is the same 404 as any refusal.
func TestReceivedAssetFields_TheNewestBoundSnapshotDecides(t *testing.T) {
	e := newRFEnv(t)
	caption := e.code("caption")
	digest, _ := e.mapped(caption, portable(caption, "text", "Caption", "", ""))
	r := e.record()
	v1, fs1 := r.object+"/versions/1", strings.Repeat("0", 64)
	t0 := time.Now().UTC().Truncate(time.Second)
	e.keep(r, v1, fs1, t0, text(caption, digest, "first"))
	e.keep(r, v1, fs1, t0.Add(-time.Second), text(caption, digest, "older"))
	if d := e.detail(e.member, r); d.fields[caption].Value != "first" {
		t.Fatalf("the newest: %+v", d.fields)
	}
	// Bound to a version not held here: kept, not current.
	e.keep(r, r.object+"/versions/2", strings.Repeat("1", 64), t0.Add(time.Second), text(caption, digest, "pending"))
	if d := e.detail(e.member, r); d.fields[caption].Value != "first" {
		t.Fatalf("a snapshot of a version not held: %+v", d.fields)
	}
	// A newer empty snapshot clears every value.
	e.keep(r, v1, fs1, t0.Add(2*time.Second))
	if d := e.detail(e.member, r); d.status != 200 || strings.Contains(d.raw, "current_fields") {
		t.Fatalf("after a clear: %d %.300s", d.status, d.raw)
	}
	if st, v := e.claims(e.admin, r); st != 200 || len(v) != 0 {
		t.Fatalf("review after a clear: %d %v", st, v)
	}
	// A value again after the clear; then, with the peer disabled, the
	// record is the same 404, values included.
	e.keep(r, v1, fs1, t0.Add(3*time.Second), text(caption, digest, "back"))
	if d := e.detail(e.member, r); d.fields[caption].Value != "back" {
		t.Fatalf("after the clear, a value: %+v", d.fields)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, e.peerID); err != nil {
		t.Fatal(err)
	}
	if d := e.detail(e.member, r); d.status != 404 {
		t.Fatalf("a disabled peer's record: %d", d.status)
	}
}

// afterSnapshotRead runs fn once, when the statement that chooses the
// current fields snapshot completes on the traced pool: inside the
// projection's transaction, after its snapshot is taken.
type afterSnapshotRead struct {
	mu sync.Mutex
	fn func()
}

type rfSQLKey struct{}

func (a *afterSnapshotRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, rfSQLKey{}, d.SQL)
}

func (a *afterSnapshotRead) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	sql, _ := ctx.Value(rfSQLKey{}).(string)
	a.mu.Lock()
	fn := a.fn
	if fn == nil || !strings.Contains(sql, "FROM federation_received_asset_fields m") {
		fn = nil
	} else {
		a.fn = nil
	}
	a.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (a *afterSnapshotRead) arm(fn func()) {
	a.mu.Lock()
	a.fn = fn
	a.mu.Unlock()
}

func (a *afterSnapshotRead) fired() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fn == nil
}

// tracedHandler is the server's received-asset handler on a pool of its
// own traced by tr, with a site base URL for the manifest.
func (e *rfEnv) tracedHandler(tr pgx.QueryTracer) *receivedassets.Handler {
	e.t.Helper()
	cfg := e.pool.Config().Copy()
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(pool.Close)
	h := *e.srv.api.receivedAssets
	h.Pool = pool
	h.SiteBaseURL = func(context.Context) string { return "https://local.example" }
	return &h
}

// apiValue is the caller's current_fields as "code=value;..." ("" for
// none, "404" for a refusal).
func apiValue(t *testing.T, h *receivedassets.Handler, caller int64, r rfRecord) string {
	t.Helper()
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: caller, AuthMethod: "session"})
	resp, err := h.GetReceivedAsset(ctx, openapi.GetReceivedAssetRequestObject{Id: r.id})
	if err != nil {
		t.Fatal(err)
	}
	ok, is := resp.(openapi.GetReceivedAsset200JSONResponse)
	if !is {
		return "404"
	}
	if ok.Body.CurrentFields == nil {
		return ""
	}
	var parts []string
	for _, f := range ok.Body.CurrentFields.Fields {
		parts = append(parts, fmt.Sprintf("%s=%v", f.Code, f.Value))
	}
	return strings.Join(parts, ";")
}

// iiifValue is the caller's manifest metadata as "label=value,...;..."
// ("" for none, "404" for a refusal), each value exactly as served.
func iiifValue(t *testing.T, h *receivedassets.Handler, caller int64, r rfRecord) string {
	t.Helper()
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: caller, AuthMethod: "session"})
	resp, err := h.GetReceivedAssetManifest(ctx, openapi.GetReceivedAssetManifestRequestObject{Id: r.id})
	if err != nil {
		t.Fatal(err)
	}
	m, ok := resp.(openapi.GetReceivedAssetManifest200JSONResponse)
	if !ok {
		return "404"
	}
	if m.Body.Metadata == nil {
		return ""
	}
	var parts []string
	for _, p := range *m.Body.Metadata {
		parts = append(parts, p.Label["none"][0]+"="+strings.Join(p.Value["none"], ","))
	}
	return strings.Join(parts, ";")
}

// Every input of one decision comes from one database snapshot: a change
// committed after the projection chose its snapshot (and before it read
// the rest) never mixes into that answer, on the detail and on the
// manifest alike; the next request sees it.
func TestReceivedAssetFields_OneSnapshotDecidesEachAnswer(t *testing.T) {
	e := newRFEnv(t)
	caption := e.code("caption")
	src := portable(caption, "text", "Caption", "", "")
	rid := e.importAs(src, "create")
	digest := e.digestOf(rid, caption)
	approval := decodeMapping(t, e.approve(e.admin, e.peerID, rid, caption, src, none), 201).Approval.ApprovalID
	r := e.record()
	v1, fs1 := r.object+"/versions/1", strings.Repeat("0", 64)
	t0 := time.Now().UTC().Truncate(time.Second)
	e.keep(r, v1, fs1, t0, text(caption, digest, "one"))
	member := e.refOf("")
	tr := &afterSnapshotRead{}
	h := e.tracedHandler(tr)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	revoke := func() {
		t.Helper()
		if r := e.revoke(e.admin, approval); r.status != 200 {
			t.Fatalf("revoke: %d %s", r.status, r.body)
		}
	}
	reapprove := func() {
		t.Helper()
		approval = decodeMapping(t, e.approve(e.admin, e.peerID, rid, caption, src, revoked(approval)), 201).Approval.ApprovalID
	}
	var newer string
	shown, gotAPI, gotIIIF := caption+"=one", caption+"=one", "Caption=one"
	cases := []struct {
		name                string
		setup, change, undo func()
		inFlight, after     [2]string // api, iiif
	}{
		{name: "an approval revoked", change: revoke, undo: reapprove,
			inFlight: [2]string{gotAPI, gotIIIF}, after: [2]string{"", ""}},
		{name: "an approval given", setup: revoke, change: reapprove,
			inFlight: [2]string{"", ""}, after: [2]string{gotAPI, gotIIIF}},
		{name: "a newer snapshot", change: func() {
			newer = e.keep(r, v1, fs1, t0.Add(time.Hour), text(caption, digest, "two"))
		}, undo: func() { exec(`DELETE FROM federation_received_asset_revisions WHERE activity_uri = $1`, newer) },
			inFlight: [2]string{gotAPI, gotIIIF}, after: [2]string{caption + "=two", "Caption=two"}},
		{name: "a local read capability", change: func() {
			exec(`UPDATE field_definition SET read_capability = 'system.admin' WHERE code = $1`, caption)
		}, undo: func() { exec(`UPDATE field_definition SET read_capability = NULL WHERE code = $1`, caption) },
			inFlight: [2]string{gotAPI, gotIIIF}, after: [2]string{"", ""}},
		{name: "the grant expired", change: func() {
			exec(`UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second' WHERE object_uri = $1`, r.object)
		}, undo: func() { exec(`UPDATE federation_inbound_grants SET expires_at = NULL WHERE object_uri = $1`, r.object) },
			inFlight: [2]string{gotAPI, gotIIIF}, after: [2]string{"404", "404"}},
		{name: "a tombstone kept", change: func() {
			exec(`INSERT INTO federation_received_tombstones (peer_id, origin_asset_uri, activity_uri, actor_uri, tombstone, deleted, reason, last_version)
				VALUES ($1, $2, $3, $4, $5::jsonb, now(), NULL, $6)`, e.peerID, r.object, e.peerURL+"/activities/"+uuid.NewString(),
				e.peerURL+"/users/alice", `{"id":"`+r.object+`","formerType":"aa:Asset","deleted":"2026-12-23T00:00:00Z","lastVersion":"`+v1+`","files":[]}`, v1)
		}, undo: func() { exec(`DELETE FROM federation_received_tombstones WHERE origin_asset_uri = $1`, r.object) },
			inFlight: [2]string{gotAPI, gotIIIF}, after: [2]string{"404", "404"}},
	}
	surfaces := []struct {
		name string
		read func() string
	}{{"API", func() string { return apiValue(t, h, member, r) }}, {"IIIF", func() string { return iiifValue(t, h, member, r) }}}
	for _, c := range cases {
		for i, s := range surfaces {
			t.Run(c.name+"/"+s.name, func(t *testing.T) {
				if got := s.read(); got != [2]string{shown, gotIIIF}[i] {
					t.Fatalf("before: %q", got)
				}
				if c.setup != nil {
					c.setup()
				}
				tr.arm(c.change)
				got := s.read()
				if !tr.fired() {
					t.Fatal("the change was not committed inside the projection")
				}
				if got != c.inFlight[i] {
					t.Fatalf("in flight: %q, want %q (the snapshot's)", got, c.inFlight[i])
				}
				if got := s.read(); got != c.after[i] {
					t.Fatalf("next request: %q, want %q", got, c.after[i])
				}
				if c.undo != nil {
					c.undo()
				}
			})
		}
	}
}

// Manifest values stay in IIIF plain-text mode (Presentation 3.0 §4.5): a
// value that starts with "<" and ends with ">" gets one trailing space;
// others, labels and term labels are unchanged and keep their order. The
// kept snapshot and the detail API keep the exact string.
func TestReceivedAssetFields_ManifestValuesStayPlainText(t *testing.T) {
	e := newRFEnv(t)
	caption, note, stage := e.code("caption"), e.code("note"), e.code("stage")
	capDigest, _ := e.mapped(caption, portable(caption, "text", "Caption", "", ""))
	noteDigest, _ := e.mapped(note, portable(note, "text", "Note", "", ""))
	stageDigest, _ := e.mapped(stage, portable(stage, "tree", "Stage", mappingOpts, ""))
	r := e.record()
	e.keep(r, r.object+"/versions/1", strings.Repeat("0", 64), time.Now().UTC(),
		text(caption, capDigest, "<b>benign</b>"), text(note, noteDigest, "plain <i>"), option(stage, "tree", stageDigest, "anim_block"))
	h := e.tracedHandler(&afterSnapshotRead{})
	member := e.refOf("")
	if got := iiifValue(t, h, member, r); got != "Caption=<b>benign</b> ;Note=plain <i>;Stage=Blocking" {
		t.Fatalf("manifest %q", got)
	}
	if got := apiValue(t, h, member, r); got != caption+"=<b>benign</b>;"+note+"=plain <i>;"+stage+"=anim_block" {
		t.Fatalf("detail %q", got)
	}
	var kept string
	if err := e.pool.QueryRow(e.ctx, `SELECT m.member FROM federation_received_asset_fields m
		JOIN federation_received_asset_revisions v ON v.id = m.revision_id WHERE v.origin_asset_uri = $1`, r.object).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(kept, `"value":"<b>benign</b>"`) {
		t.Fatalf("the kept snapshot changed: %s", kept)
	}
}
