// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The field value sharing opt-in API (#1776, ADR 0110 §5), through the
// production router and a real database: authorization before any input is
// read, the body cap, default off for every stored definition and for a new
// one, opt-in and opt-out with their audit events, refusal of structurally
// unsupported definitions without any change, opt-out whatever the
// definition, paging, the setting staying out of the portable export, and
// the sender's capture declaring exactly the digest a real import receipt
// recorded for the same definition. The strict body and the cursor are
// unit-tested in app/internal/metadata; the capture and re-check in
// app/internal/federation/assetsend.

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetsend"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/metadata"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

type sharingEnv struct {
	*mappingEnv
	sharing string
}

func newSharingEnv(t *testing.T) *sharingEnv {
	t.Helper()
	e := newMappingEnv(t)
	t.Cleanup(func() {
		_, _ = e.pool.Exec(e.ctx, `DELETE FROM audit_events WHERE event_type LIKE 'metadata.field_sharing.%' AND metadata->>'code' LIKE $1`, e.prefix+"%")
	})
	return &sharingEnv{mappingEnv: e, sharing: strings.Replace(e.base, "/fields/federation-mappings", "/fields/federation-sharing", 1)}
}

func (e *sharingEnv) put(token, id, body string) exportResp {
	e.t.Helper()
	return e.do(http.MethodPut, e.sharing+"/"+id, token, []byte(body))
}

func (e *sharingEnv) get(token, id string) exportResp {
	e.t.Helper()
	return e.do(http.MethodGet, e.sharing+"/"+id, token, nil)
}

func decodeSharing(t *testing.T, r exportResp, status int) openapi.FieldValueSharing {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d: %.600s", r.status, status, r.body)
	}
	var s openapi.FieldValueSharing
	if err := json.Unmarshal(r.body, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func decodeSharingResult(t *testing.T, r exportResp) openapi.FieldValueSharingResult {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("status %d: %.600s", r.status, r.body)
	}
	var s openapi.FieldValueSharingResult
	if err := json.Unmarshal(r.body, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func sharingRefusalOf(t *testing.T, r exportResp, status int, reason string) *string {
	t.Helper()
	var ref openapi.FieldValueSharingRefusal
	if r.status != status || json.Unmarshal(r.body, &ref) != nil || ref.Reason != reason {
		t.Fatalf("status %d %s, want %d %s", r.status, r.body, status, reason)
	}
	return ref.UnsupportedReason
}

func (e *sharingEnv) optIns() int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM federation_field_value_sharing`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *sharingEnv) audits(event, code string) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_events WHERE event_type = $1 AND metadata->>'code' = $2`, event, code).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// adminRef is the fields.admin principal's user ref.
func (e *sharingEnv) adminRef() int64 {
	e.t.Helper()
	var ref int64
	if err := e.pool.QueryRow(e.ctx, `SELECT ref FROM "user" WHERE username = $1`, e.prefix+"-fields-admin").Scan(&ref); err != nil {
		e.t.Fatal(err)
	}
	return ref
}

func TestFieldSharing_AuthorizationBeforeInput(t *testing.T) {
	e := newSharingEnv(t)
	id := uuid.NewString()
	serve := func(method, path, token string, body []byte) (int, int64) {
		rr := &readRecorder{r: bytes.NewReader(body)}
		req := httptest.NewRequest(method, path, nil)
		req.Body, req.ContentLength = rr, -1
		if token != "" {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
		}
		w := httptest.NewRecorder()
		e.srv.srv.Handler.ServeHTTP(w, req)
		return w.Code, rr.reads.Load()
	}
	routes := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/fields/federation-sharing?limit=0&cursor=x"},
		{http.MethodGet, "/api/v1/fields/federation-sharing/NOT-A-UUID?x=1"},
		{http.MethodPut, "/api/v1/fields/federation-sharing/" + id},
		{http.MethodPut, "/api/v1/fields/federation-sharing/NOT-A-UUID?x=1"},
	}
	for _, rt := range routes {
		for _, b := range [][]byte{[]byte(`{`), []byte(`{"shared":true}`), bytes.Repeat([]byte("x"), metadata.FieldValueSharingMaxBodyBytes+5)} {
			if code, reads := serve(rt.method, rt.path, "", b); code != 401 || reads != 0 {
				t.Fatalf("%s %s anonymous: %d reads %d", rt.method, rt.path, code, reads)
			}
			if code, reads := serve(rt.method, rt.path, e.member, b); code != 403 || reads != 0 {
				t.Fatalf("%s %s member: %d reads %d", rt.method, rt.path, code, reads)
			}
		}
	}
	// The raw route answers, with its cap (the generated method would 500).
	if code, _ := serve(http.MethodPut, "/api/v1/fields/federation-sharing/"+id, e.admin,
		bytes.Repeat([]byte(" "), metadata.FieldValueSharingMaxBodyBytes+1)); code != 413 {
		t.Fatalf("oversize: %d", code)
	}
	// system.admin is the fields.admin equivalent.
	sharingRefusalOf(t, e.put(e.sysAdmin, id, `{"shared":true}`), 404, "field_not_found")
	if r := e.get(e.sysAdmin, id); r.status != 404 {
		t.Fatalf("system.admin read: %d %s", r.status, r.body)
	}
	if e.optIns() != 0 {
		t.Fatal("a refused request changed the opt-ins")
	}
}

// Every definition stored before this API existed, and one created now, is
// not shared until an operator opts it in.
func TestFieldSharing_DefaultOffForStoredFields(t *testing.T) {
	e := newSharingEnv(t)
	newID := e.field(e.code("fresh"), "text", nil)
	rows, err := e.pool.Query(e.ctx, `SELECT id::text FROM field_definition ORDER BY code`)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) < 2 {
		t.Fatalf("stored definitions: %d %v", len(ids), err)
	}
	for _, id := range ids {
		s := decodeSharing(t, e.get(e.admin, id), 200)
		if s.Shared || s.SharedAt != nil || s.SharedBy != nil {
			t.Fatalf("%s is shared by default: %+v", s.Code, s)
		}
	}
	if s := decodeSharing(t, e.get(e.admin, newID), 200); s.Shared || !s.Supported {
		t.Fatalf("a new field: %+v", s)
	}
	var page openapi.FieldValueSharingPage
	r := e.do(http.MethodGet, e.sharing, e.admin, nil)
	if r.status != 200 || json.Unmarshal(r.body, &page) != nil || len(page.Items) != 0 || page.NextCursor != nil {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
}

func TestFieldSharing_OptInOutAndRefusals(t *testing.T) {
	e := newSharingEnv(t)
	code := e.code("share")
	id := e.field(code, "text", nil)
	admin := e.adminRef()

	in := decodeSharingResult(t, e.put(e.admin, id, `{"shared":true}`))
	if !in.Changed || !in.Sharing.Shared || in.Sharing.SharedAt == nil || in.Sharing.SharedBy == nil || *in.Sharing.SharedBy != admin ||
		in.Sharing.Code != code || in.Sharing.FieldId.String() != id {
		t.Fatalf("opt in: %+v", in)
	}
	again := decodeSharingResult(t, e.put(e.admin, id, ` { "shared" : true } `))
	if again.Changed || !again.Sharing.SharedAt.Equal(*in.Sharing.SharedAt) {
		t.Fatalf("repeated opt in: %+v", again)
	}
	if got := decodeSharing(t, e.get(e.admin, id), 200); !got.Shared || !got.SharedAt.Equal(*in.Sharing.SharedAt) {
		t.Fatalf("read back: %+v", got)
	}
	if n := e.audits(metadata.EventFieldSharingEnabled, code); n != 1 {
		t.Fatalf("enabled audit events %d", n)
	}

	for name, body := range map[string]string{
		"not json": `{`, "an array": `[]`, "empty": ``, "no member": `{}`, "a string": `{"shared":"true"}`,
		"a number": `{"shared":1}`, "null": `{"shared":null}`, "case variant": `{"Shared":true}`,
		"extra member": `{"shared":true,"x":1}`, "repeated": `{"shared":false,"shared":true}`, "trailing": `{"shared":false} {}`,
	} {
		sharingRefusalOf(t, e.put(e.admin, id, body), 400, "request_invalid")
		if got := decodeSharing(t, e.get(e.admin, id), 200); !got.Shared {
			t.Fatalf("%s: a refused request opted the field out", name)
		}
	}
	sharingRefusalOf(t, e.put(e.admin, strings.ToUpper(id), `{"shared":false}`), 400, "request_invalid")
	sharingRefusalOf(t, e.do(http.MethodPut, e.sharing+"/"+id+"?x=1", e.admin, []byte(`{"shared":false}`)), 400, "request_invalid")
	sharingRefusalOf(t, e.put(e.admin, uuid.NewString(), `{"shared":false}`), 404, "field_not_found")

	out := decodeSharingResult(t, e.put(e.admin, id, `{"shared":false}`))
	if !out.Changed || out.Sharing.Shared || out.Sharing.SharedAt != nil || out.Sharing.SharedBy != nil {
		t.Fatalf("opt out: %+v", out)
	}
	if again := decodeSharingResult(t, e.put(e.admin, id, `{"shared":false}`)); again.Changed {
		t.Fatalf("repeated opt out: %+v", again)
	}
	if e.audits(metadata.EventFieldSharingDisabled, code) != 1 || e.audits(metadata.EventFieldSharingEnabled, code) != 1 {
		t.Fatal("audit events after opt out")
	}

	// Definitions whose values can never travel: refused, nothing changes.
	unsupported := map[string]struct {
		typ    string
		cols   map[string]any
		reason string
	}{
		"ref":    {"reference", nil, metadata.SharingUnsupportedType},
		"rich":   {"rich_text", nil, metadata.SharingUnsupportedType},
		"coll":   {"text", map[string]any{"subject_kind": "collection"}, metadata.SharingUnsupportedSubject},
		"mirror": {"text", map[string]any{"mirrors_column": "description", "read_only": false}, metadata.SharingUnsupportedMirrored},
		"broken": {"select", map[string]any{"options": `{"values":[{"value":"a","status":"hidden"}]}`}, metadata.SharingUnsupportedUnreadable},
	}
	before := e.optIns()
	for name, c := range unsupported {
		fid := e.field(e.code(name), c.typ, c.cols)
		if got := sharingRefusalOf(t, e.put(e.admin, fid, `{"shared":true}`), 422, "unsupported"); got == nil || *got != c.reason {
			t.Fatalf("%s: reason %v, want %s", name, got, c.reason)
		}
		s := decodeSharing(t, e.get(e.admin, fid), 200)
		if s.Shared || s.Supported || s.UnsupportedReason == nil || *s.UnsupportedReason != c.reason {
			t.Fatalf("%s read: %+v", name, s)
		}
		if e.audits(metadata.EventFieldSharingEnabled, e.code(name)) != 0 {
			t.Fatalf("%s: a refusal was audited", name)
		}
	}
	if e.optIns() != before {
		t.Fatal("a refused opt-in changed the opt-ins")
	}
	// Opting out is always accepted: an opt-in recorded before the
	// definition became unsupported can be removed.
	refID := e.field(e.code("ref2"), "reference", nil)
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO federation_field_value_sharing (field_id) VALUES ($1)`, refID); err != nil {
		t.Fatal(err)
	}
	if r := decodeSharingResult(t, e.put(e.admin, refID, `{"shared":false}`)); !r.Changed || r.Sharing.Shared {
		t.Fatalf("opt out of an unsupported field: %+v", r)
	}
	// Retired and gated definitions are supported: they may be opted in, and
	// stay withheld while they are retired or gated.
	for _, c := range []struct {
		name string
		cols map[string]any
	}{{"retired", map[string]any{"status": "deprecated"}}, {"gated", map[string]any{"read_capability": "metadata.secret.read"}}} {
		fid := e.field(e.code(c.name), "text", c.cols)
		if r := decodeSharingResult(t, e.put(e.admin, fid, `{"shared":true}`)); !r.Changed || !r.Sharing.Supported {
			t.Fatalf("%s: %+v", c.name, r)
		}
	}
	// A definition deleted and created again under its code starts off.
	if _, err := e.pool.Exec(e.ctx, `DELETE FROM field_definition WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	newID := e.field(code, "text", nil)
	if s := decodeSharing(t, e.get(e.admin, newID), 200); s.Shared {
		t.Fatalf("re-created: %+v", s)
	}
}

func TestFieldSharing_ListPages(t *testing.T) {
	e := newSharingEnv(t)
	var codes []string
	for _, n := range []string{"c", "a", "b"} {
		id := e.field(e.code(n), "text", nil)
		decodeSharingResult(t, e.put(e.admin, id, `{"shared":true}`))
		codes = append(codes, e.code(n))
	}
	e.field(e.code("unshared"), "text", nil)
	list := func(q string) openapi.FieldValueSharingPage {
		t.Helper()
		var p openapi.FieldValueSharingPage
		r := e.do(http.MethodGet, e.sharing+q, e.admin, nil)
		if r.status != 200 || json.Unmarshal(r.body, &p) != nil {
			t.Fatalf("list %s: %d %s", q, r.status, r.body)
		}
		return p
	}
	p1 := list("?limit=2")
	if len(p1.Items) != 2 || p1.Items[0].Code != e.code("a") || p1.Items[1].Code != e.code("b") || p1.NextCursor == nil {
		t.Fatalf("page 1: %+v", p1)
	}
	p2 := list("?limit=2&cursor=" + *p1.NextCursor)
	if len(p2.Items) != 1 || p2.Items[0].Code != e.code("c") || p2.NextCursor != nil || !p2.Items[0].Shared {
		t.Fatalf("page 2: %+v", p2)
	}
	if all := list(""); len(all.Items) != 3 {
		t.Fatalf("default page: %+v (%v)", all, codes)
	}
	for _, q := range []string{"?limit=0", "?limit=101", "?limit=01", "?cursor=v1.x", "?cursor=" + *p1.NextCursor + "&cursor=" + *p1.NextCursor, "?peer_id=x"} {
		if r := e.do(http.MethodGet, e.sharing+q, e.admin, nil); r.status != 400 {
			t.Fatalf("%s: %d", q, r.status)
		}
	}
}

// The setting is local: opting in changes nothing in the field's portable
// export, and the sender declares exactly the digest a real import receipt
// recorded for the definition. A portable display difference changes it.
func TestFieldSharing_LocalOnlyAndTheReceiptDigest(t *testing.T) {
	e := newSharingEnv(t)
	code := e.code("imported")
	rid := e.importAs(portable(code, "select", "Stage", mappingOpts, ""), "create")
	var fieldID, receiptDigest string
	if err := e.pool.QueryRow(e.ctx, `SELECT field_id::text, incoming_field_digest FROM field_schema_import_receipt_item
		WHERE receipt_id = $1 AND code = $2`, rid, code).Scan(&fieldID, &receiptDigest); err != nil {
		t.Fatal(err)
	}
	export := func() []byte {
		t.Helper()
		r := e.post(e.admin, []byte(`{"codes":["`+code+`"]}`))
		if r.status != 200 {
			t.Fatalf("export %d %s", r.status, r.body)
		}
		return r.body
	}
	before := export()
	decodeSharingResult(t, e.put(e.admin, fieldID, `{"shared":true}`))
	after := export()
	if !bytes.Equal(before, after) || bytes.Contains(after, []byte("shar")) {
		t.Fatalf("the opt-in reached the export:\n%s\n%s", before, after)
	}
	var doc openapi.FieldSchemaExport
	if err := json.Unmarshal(after, &doc); err != nil || len(doc.Fields) != 1 {
		t.Fatal(err)
	}
	exported, _ := metadata.PortableFieldDigest(doc.Fields[0])
	if exported != receiptDigest {
		t.Fatalf("export digest %s, receipt %s", exported, receiptDigest)
	}

	// The sender's capture of an asset holding a value of the field.
	owner := e.adminRef()
	asset := uuid.New()
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity) VALUES ($1, 'shared', 1, $2, 'public')`,
		asset, owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, asset) })
	peer := e.peer("capture")
	if _, err := e.pool.Exec(e.ctx, `UPDATE federation_peers SET capabilities = '["archival-1","original-transfer-1","asset-metadata-1","asset-fields-1"]'::jsonb
		WHERE id = $1`, peer); err != nil {
		t.Fatal(err)
	}
	var act uuid.UUID
	if err := e.pool.QueryRow(e.ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
		VALUES ($1, 'aa:Share', 'https://sender.example/users/o', $2, '{}'::jsonb) RETURNING id`,
		"https://sender.example/activities/"+uuid.NewString(), owner).Scan(&act); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DELETE FROM activities WHERE id = $1`, act) })
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO federation_shares (grantor_user_ref, object_kind, object_id, peer_id, scope, granted_activity_id, allow_original)
		VALUES ($1, 'asset', $2, $3, 'view', $4, TRUE)`, owner, asset, peer, act); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, 'anim_block')`, asset, fieldID); err != nil {
		t.Fatal(err)
	}
	capture := func() *assetsend.AssetFieldsCapture {
		t.Helper()
		var c *assetsend.AssetFieldsCapture
		if err := pgx.BeginTxFunc(e.ctx, e.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
			var err error
			c, err = assetsend.CaptureAssetFields(e.ctx, tx, asset, uuid.MustParse(peer))
			return err
		}); err != nil {
			t.Fatalf("capture: %v", err)
		}
		return c
	}
	c := capture()
	want := `{"fields":[{"code":"` + code + `","schema":"` + receiptDigest + `","type":"select","value":"anim_block"}]}`
	if c.Member != want {
		t.Fatalf("member %s\nwant %s", c.Member, want)
	}
	// A local portable display change: a new digest, no longer the reviewed one.
	if _, err := e.pool.Exec(e.ctx, `UPDATE field_definition SET label = 'Stage, renamed' WHERE id = $1`, fieldID); err != nil {
		t.Fatal(err)
	}
	if c2 := capture(); strings.Contains(c2.Member, receiptDigest) || len(c2.Sources) != 1 {
		t.Fatalf("after a label change: %s", c2.Member)
	}
	// Opted out through the API: the field leaves the next snapshot.
	decodeSharingResult(t, e.put(e.admin, fieldID, `{"shared":false}`))
	if c3 := capture(); c3.Member != `{"fields":[]}` {
		t.Fatalf("after opt out: %s", c3.Member)
	}
}

// Writes of one definition's opt-in are serialized (review correction 2).
// An in-flight change runs the setter's own generated statements in a test
// transaction (the definition lock, then the write) and stays uncommitted;
// the opposite request goes through the normal route. The test commits the
// in-flight change only once the database reports the route's backend
// blocked behind it, so the order is deterministic without a sleep. The
// route then decides on the committed state and reports, and leaves, exactly
// the state it was asked for. Before the correction its shared lock let the
// opt-out see no row, delete nothing and finish while the opt-in was still
// in flight, which then left sharing on.
func TestFieldSharing_SerializedAgainstAnInFlightChange(t *testing.T) {
	e := newSharingEnv(t)
	admin := e.adminRef()
	for _, c := range []struct {
		name     string
		inFlight bool // the in-flight transaction opts in (true) or out
	}{{"opt-in in flight, opt-out requested", true}, {"opt-out in flight, opt-in requested", false}} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			fid := e.field(e.code(fmt.Sprintf("race_%t", c.inFlight)), "text", nil)
			if !c.inFlight {
				decodeSharingResult(t, e.put(e.admin, fid, `{"shared":true}`))
			}
			pid := pgtype.UUID{Bytes: uuid.MustParse(fid), Valid: true}
			tx, err := e.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			q := metadata.New(tx)
			if _, err := q.LockFieldDefinitionForSharing(ctx, pid); err != nil {
				t.Fatal(err)
			}
			if c.inFlight {
				_, err = q.InsertFieldValueSharing(ctx, metadata.InsertFieldValueSharingParams{FieldID: pid, SharedByUserRef: &admin})
			} else {
				_, err = q.DeleteFieldValueSharing(ctx, pid)
			}
			if err != nil {
				t.Fatal(err)
			}
			var backend int32
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&backend); err != nil {
				t.Fatal(err)
			}

			type result struct {
				status int
				body   []byte
				err    error
			}
			done := make(chan result, 1)
			want := !c.inFlight
			go func() {
				req, _ := http.NewRequest(http.MethodPut, e.sharing+"/"+fid, strings.NewReader(fmt.Sprintf(`{"shared":%t}`, want)))
				req.Header.Set("Content-Type", "application/json")
				req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: e.admin})
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					done <- result{err: err}
					return
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				done <- result{status: resp.StatusCode, body: b, err: err}
			}()
			// Wait until the database itself reports a backend blocked by the
			// in-flight transaction. Each probe is one query; no sleep.
			deadline := time.Now().Add(30 * time.Second)
			for blocked := false; !blocked; {
				select {
				case r := <-done:
					t.Fatalf("the request finished while the other change was in flight: %d %s %v", r.status, r.body, r.err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the request never waited for the in-flight change")
				}
				if err := e.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid)))`,
					backend).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			r := <-done
			if r.err != nil {
				t.Fatal(r.err)
			}
			res := decodeSharingResult(t, exportResp{r.status, r.body})
			if res.Sharing.Shared != want || !res.Changed {
				t.Fatalf("the request reported %+v, want shared %v and changed", res, want)
			}
			if got := decodeSharing(t, e.get(e.admin, fid), 200); got.Shared != want {
				t.Fatalf("the request finished with shared %v, want %v", got.Shared, want)
			}
		})
	}
}
