// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The federated field mapping approvals API (#1776, ADR 0110 §1 to §3),
// through the production router and a real database: authorization before
// any input is read, the body caps, approve from a real import receipt,
// exact retries, cross-peer isolation, every refusal leaving the approval
// in force unchanged, explicit replacement, revocation, stale actions,
// peer removal and the audit trail. The strict envelope rules are
// unit-tested in app/internal/metadata.

package http

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/metadata"
)

type mappingEnv struct {
	*importEnv
	base string
}

func newMappingEnv(t *testing.T) *mappingEnv {
	t.Helper()
	e := newImportEnv(t)
	t.Cleanup(func() { clearReceipts(e) })
	// Registered after clearReceipts, so it runs first: peers (and with
	// them their approvals) go before the receipts the approvals cite.
	t.Cleanup(func() {
		_, _ = e.pool.Exec(e.ctx, `DELETE FROM federation_peers WHERE instance_url LIKE $1`, "https://"+e.prefix+"%")
		_, _ = e.pool.Exec(e.ctx, `DELETE FROM audit_events WHERE event_type LIKE 'metadata.field_mapping.%' AND metadata->>'code' LIKE $1`, e.prefix+"%")
	})
	return &mappingEnv{importEnv: e, base: strings.Replace(e.preview, "/fields/import/preview", "/fields/federation-mappings", 1)}
}

func (e *mappingEnv) peer(tag string) string {
	e.t.Helper()
	var id string
	if err := e.pool.QueryRow(e.ctx,
		`INSERT INTO federation_peers (instance_url, display_name, instance_public_key, trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Mapping Peer', '', 'connected', 'plaintext', TRUE, 'connected', (SELECT ref FROM "user" WHERE username LIKE $2 LIMIT 1))
		 RETURNING id::text`, "https://"+e.prefix+"-"+tag+".example", e.prefix+"%").Scan(&id); err != nil {
		e.t.Fatalf("seed peer: %v", err)
	}
	return id
}

func (e *mappingEnv) do(method, url, token string, body []byte) exportResp {
	e.t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return exportResp{resp.StatusCode, b}
}

// expect is the decision a request names as current: none, or an
// active or revoked approval.
type expect struct{ state, id string }

var none = expect{state: "none"}

func active(id string) expect  { return expect{"active", id} }
func revoked(id string) expect { return expect{"revoked", id} }

func approveBody(peer, receipt, code, source string, ex expect) []byte {
	id := "null"
	if ex.id != "" {
		id = fmt.Sprintf("%q", ex.id)
	}
	return []byte(fmt.Sprintf(`{"peer_id":%q,"receipt_id":%q,"code":%q,"source":%s,"expected":{"state":%q,"approval_id":%s}}`,
		peer, receipt, code, source, ex.state, id))
}

func (e *mappingEnv) approve(token, peer, receipt, code, source string, ex expect) exportResp {
	e.t.Helper()
	return e.do(http.MethodPost, e.base, token, approveBody(peer, receipt, code, source, ex))
}

func (e *mappingEnv) revoke(token, id string) exportResp {
	e.t.Helper()
	return e.do(http.MethodPost, e.base+"/"+id+"/revoke", token, nil)
}

type mappingOut struct {
	ApprovalID    string          `json:"approval_id"`
	PeerID        string          `json:"peer_id"`
	Code          string          `json:"code"`
	State         string          `json:"state"`
	LocalFieldID  string          `json:"local_field_id"`
	SourceDigest  string          `json:"source_digest"`
	Source        json.RawMessage `json:"source"`
	ReceiptID     string          `json:"receipt_id"`
	ApprovedBy    *int64          `json:"approved_by"`
	EndedAt       *string         `json:"ended_at"`
	PredecessorID *string         `json:"predecessor_id"`
	SuccessorID   *string         `json:"successor_id"`
}

type mappingResult struct {
	Approval mappingOut `json:"approval"`
	Replayed bool       `json:"replayed"`
}

func decodeMapping(t *testing.T, r exportResp, status int) mappingResult {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d: %.600s", r.status, status, r.body)
	}
	var m mappingResult
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func refusalOf(t *testing.T, r exportResp, status int, reason string) (classification string) {
	t.Helper()
	var ref struct {
		Reason         string  `json:"reason"`
		Classification *string `json:"classification"`
	}
	_ = json.Unmarshal(r.body, &ref)
	if r.status != status || ref.Reason != reason {
		t.Fatalf("got %d %q, want %d %q: %.600s", r.status, ref.Reason, status, reason, r.body)
	}
	if ref.Classification != nil {
		return *ref.Classification
	}
	return ""
}

// approvalRows is every approval row of a peer, as JSON, for "nothing
// changed" checks.
func (e *mappingEnv) approvalRows(peer string) string {
	var s string
	_ = e.pool.QueryRow(e.ctx, `SELECT coalesce(jsonb_agg(to_jsonb(a) ORDER BY a.approved_at, a.id)::text, '[]')
		FROM federation_field_mapping_approvals a WHERE peer_id = $1`, peer).Scan(&s)
	return s
}

func (e *mappingEnv) auditCount(event string) int {
	var n int
	_ = e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_events WHERE event_type = $1 AND metadata->>'code' LIKE $2`, event, e.prefix+"%").Scan(&n)
	return n
}

// importCreated adopts one portable field through preview and apply and
// returns the receipt id.
func (e *mappingEnv) importAs(field, decision string) string {
	e.t.Helper()
	p := e.previewFields(e.admin, field)
	var code string
	var probe struct{ Code string }
	_ = json.Unmarshal([]byte(field), &probe)
	code = probe.Code
	rc := decodeReceipt(e.t, e.apply(e.admin, p, map[string]string{code: decision}))
	return rc.ReceiptID
}

const mappingOpts = `[{"children":[{"children":[],"label":"Blocking","value":"anim_block"}],"label":"Animation","value":"anim"},{"children":[],"label":null,"value":"layout"}]`

func TestFieldMapping_AuthorizationBeforeInput(t *testing.T) {
	e := newMappingEnv(t)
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
		{http.MethodGet, "/api/v1/fields/federation-mappings?peer_id=not-a-uuid&limit=0"},
		{http.MethodPost, "/api/v1/fields/federation-mappings"},
		{http.MethodGet, "/api/v1/fields/federation-mappings/NOT-A-UUID?x=1"},
		{http.MethodPost, "/api/v1/fields/federation-mappings/" + id + "/revoke"},
	}
	for _, rt := range routes {
		for _, b := range [][]byte{[]byte(`{`), bytes.Repeat([]byte("x"), metadata.FieldMappingApproveMaxBodyBytes+5)} {
			if code, reads := serve(rt.method, rt.path, "", b); code != 401 || reads != 0 {
				t.Fatalf("%s %s anonymous: %d reads %d", rt.method, rt.path, code, reads)
			}
			if code, reads := serve(rt.method, rt.path, e.member, b); code != 403 || reads != 0 {
				t.Fatalf("%s %s member: %d reads %d", rt.method, rt.path, code, reads)
			}
		}
	}
	// The raw routes answer, with their caps (the generated methods would 500).
	if code, _ := serve(http.MethodPost, "/api/v1/fields/federation-mappings", e.admin,
		bytes.Repeat([]byte("x"), metadata.FieldMappingApproveMaxBodyBytes+1)); code != 413 {
		t.Fatalf("approve oversize: %d", code)
	}
	if code, _ := serve(http.MethodPost, "/api/v1/fields/federation-mappings/"+id+"/revoke", e.admin,
		bytes.Repeat([]byte(" "), metadata.FieldMappingRevokeMaxBodyBytes+1)); code != 413 {
		t.Fatalf("revoke oversize: %d", code)
	}
	if r := e.revoke(e.sysAdmin, id); r.status != 404 {
		t.Fatalf("system.admin, unknown approval: %d %s", r.status, r.body)
	}
}

func TestFieldMapping_MalformedRequests(t *testing.T) {
	e := newMappingEnv(t)
	peer := e.peer("p")
	code := e.code("m")
	src := portable(code, "select", "Stage", mappingOpts, "")
	rid := e.importAs(src, "create")
	for name, body := range map[string]string{
		"not json":                      `{`,
		"not an object":                 `[]`,
		"unknown member":                string(approveBody(peer, rid, code, src, none))[:1] + `"extra":1,` + string(approveBody(peer, rid, code, src, none))[1:],
		"repeated member":               `{"peer_id":"` + peer + `","peer_id":"` + peer + `","receipt_id":"` + rid + `","code":"` + code + `","source":` + src + `,"expected":{"state":"none","approval_id":null}}`,
		"case-variant member":           `{"Peer_id":"` + peer + `","receipt_id":"` + rid + `","code":"` + code + `","source":` + src + `,"expected":{"state":"none","approval_id":null}}`,
		"missing expected":              `{"peer_id":"` + peer + `","receipt_id":"` + rid + `","code":"` + code + `","source":` + src + `}`,
		"expected none with an id":      string(approveBody(peer, rid, code, src, expect{"none", peer})),
		"expected active without an id": string(approveBody(peer, rid, code, src, expect{"active", ""})),
		"expected an unknown state":     string(approveBody(peer, rid, code, src, expect{"replaced", peer})),
		"upper-case peer":               string(approveBody(strings.ToUpper(peer), rid, code, src, none)),
		"code mismatch":                 string(approveBody(peer, rid, code+"_x", src, none)),
		"trailing value":                string(approveBody(peer, rid, code, src, none)) + ` {}`,
	} {
		if r := e.do(http.MethodPost, e.base, e.admin, []byte(body)); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	bad := strings.Replace(src, `"label":"Stage"`, `"label":""`, 1)
	refusalOf(t, e.approve(e.admin, peer, rid, code, bad, none), 422, "source_invalid")
	for name, url := range map[string]string{
		"no peer_id":          e.base,
		"bad peer_id":         e.base + "?peer_id=" + strings.ToUpper(peer),
		"repeated peer_id":    e.base + "?peer_id=" + peer + "&peer_id=" + peer,
		"bad state":           e.base + "?peer_id=" + peer + "&state=revoked",
		"bad limit":           e.base + "?peer_id=" + peer + "&limit=101",
		"bad cursor":          e.base + "?peer_id=" + peer + "&cursor=v1.x",
		"unknown parameter":   e.base + "?peer_id=" + peer + "&x=1",
		"bad id":              e.base + "/" + strings.ToUpper(uuid.NewString()),
		"query on a read":     e.base + "/" + uuid.NewString() + "?x=1",
		"semicolon separator": e.base + "?peer_id=" + peer + ";limit=2",
	} {
		if r := e.do(http.MethodGet, url, e.admin, nil); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := e.do(http.MethodGet, e.base+"?peer_id="+uuid.NewString(), e.admin, nil); r.status != 404 {
		t.Errorf("list for an unknown peer: %d", r.status)
	}
	for name, body := range map[string]string{"a member": `{"x":1}`, "not json": `x`, "an array": `[]`} {
		if r := e.do(http.MethodPost, e.base+"/"+uuid.NewString()+"/revoke", e.admin, []byte(body)); r.status != 400 {
			t.Errorf("revoke with %s: %d", name, r.status)
		}
	}
	if r := e.do(http.MethodPost, e.base+"/"+uuid.NewString()+"/revoke", e.admin, []byte(` {} `)); r.status != 404 {
		t.Errorf("revoke with {}: %d", r.status)
	}
	if e.approvalRows(peer) != "[]" {
		t.Fatalf("a refused request wrote: %s", e.approvalRows(peer))
	}
}

func TestFieldMapping_ApproveRetryAndPeerIsolation(t *testing.T) {
	e := newMappingEnv(t)
	peerA, peerB := e.peer("a"), e.peer("b")
	code := e.code("stage")
	src := portable(code, "tree", "Stage", mappingOpts, "")
	rid := e.importAs(src, "create")
	before := e.auditCount(metadata.EventFieldMappingApproved)

	a := decodeMapping(t, e.approve(e.admin, peerA, rid, code, src, none), 201)
	if a.Replayed || a.Approval.PredecessorID != nil || a.Approval.State != "active" || a.Approval.PeerID != peerA ||
		a.Approval.Code != code || a.Approval.ReceiptID != rid || a.Approval.ApprovedBy == nil || a.Approval.EndedAt != nil {
		t.Fatalf("approval = %+v", a)
	}
	var stored, digest, local string
	_ = e.pool.QueryRow(e.ctx, `SELECT source_definition, source_digest, local_field_id::text FROM federation_field_mapping_approvals WHERE id = $1`,
		a.Approval.ApprovalID).Scan(&stored, &digest, &local)
	var item string
	_ = e.pool.QueryRow(e.ctx, `SELECT incoming_field_digest FROM field_schema_import_receipt_item WHERE receipt_id = $1 AND code = $2`, rid, code).Scan(&item)
	if digest != item || a.Approval.SourceDigest != item || stored != compactJSON(t, src) || local != a.Approval.LocalFieldID {
		t.Fatalf("stored source %q digest %q (receipt %q) local %q", stored, digest, item, local)
	}

	rows := e.approvalRows(peerA)
	again := decodeMapping(t, e.approve(e.admin, peerA, rid, code, src, none), 200)
	if !again.Replayed || again.Approval.ApprovalID != a.Approval.ApprovalID || e.approvalRows(peerA) != rows {
		t.Fatalf("retry: %+v", again)
	}
	self := a.Approval.ApprovalID
	if r := decodeMapping(t, e.approve(e.admin, peerA, rid, code, src, active(self)), 200); !r.Replayed {
		t.Fatalf("retry naming the approval itself: %+v", r)
	}

	// Concurrent identical requests for another peer: one records, one replays.
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = e.approve(e.admin, peerB, rid, code, src, none).status
		}(i)
	}
	wg.Wait()
	if !(statuses[0] == 201 && statuses[1] == 200 || statuses[0] == 200 && statuses[1] == 201) {
		t.Fatalf("concurrent approvals: %v", statuses)
	}
	if e.auditCount(metadata.EventFieldMappingApproved) != before+2 {
		t.Fatalf("audit events %d, want %d", e.auditCount(metadata.EventFieldMappingApproved), before+2)
	}

	// Each peer sees only its own approval, and revoking one leaves the other.
	page := func(peer, q string) []mappingOut {
		r := e.do(http.MethodGet, e.base+"?peer_id="+peer+q, e.admin, nil)
		if r.status != 200 {
			t.Fatalf("list: %d %s", r.status, r.body)
		}
		var p struct {
			Items []mappingOut `json:"items"`
		}
		_ = json.Unmarshal(r.body, &p)
		return p.Items
	}
	la, lb := page(peerA, ""), page(peerB, "")
	if len(la) != 1 || len(lb) != 1 || la[0].PeerID != peerA || lb[0].PeerID != peerB || la[0].ApprovalID == lb[0].ApprovalID {
		t.Fatalf("lists: %+v / %+v", la, lb)
	}
	rowsB := e.approvalRows(peerB)
	decodeMapping(t, e.revoke(e.admin, a.Approval.ApprovalID), 200)
	if e.approvalRows(peerB) != rowsB || len(page(peerA, "")) != 0 || len(page(peerA, "&state=all")) != 1 {
		t.Fatal("revoking peer A's approval touched peer B, or the history")
	}
	if r := e.do(http.MethodGet, e.base+"/"+lb[0].ApprovalID, e.sysAdmin, nil); r.status != 200 {
		t.Fatalf("read one: %d", r.status)
	}

	// A removed peer takes its approvals; a peer paired again is a new id.
	if _, err := e.pool.Exec(e.ctx, `DELETE FROM federation_peers WHERE id = $1`, peerB); err != nil {
		t.Fatal(err)
	}
	if e.approvalRows(peerB) != "[]" {
		t.Fatal("approvals outlived their peer")
	}
	if r := e.do(http.MethodGet, e.base+"?peer_id="+peerB, e.admin, nil); r.status != 404 {
		t.Fatalf("list for a removed peer: %d", r.status)
	}
	refusalOf(t, e.approve(e.admin, peerB, rid, code, src, none), 404, "peer_not_found")
}

func TestFieldMapping_RefusalsLeaveTheApprovalInForce(t *testing.T) {
	e := newMappingEnv(t)
	peer := e.peer("r")
	code := e.code("status")
	src := portable(code, "select", "Status", mappingOpts, "")
	rid := e.importAs(src, "create")
	first := decodeMapping(t, e.approve(e.admin, peer, rid, code, src, none), 201)
	rows := e.approvalRows(peer)
	unchanged := func(name string) {
		t.Helper()
		if e.approvalRows(peer) != rows {
			t.Fatalf("%s changed the approval in force", name)
		}
	}

	refusalOf(t, e.approve(e.admin, uuid.NewString(), rid, code, src, none), 404, "peer_not_found")
	refusalOf(t, e.approve(e.admin, peer, uuid.NewString(), code, src, none), 404, "receipt_item_not_found")
	otherCode := e.code("other")
	otherSrc := portable(otherCode, "text", "Other", "", "")
	refusalOf(t, e.approve(e.admin, peer, rid, otherCode, otherSrc, none), 404, "receipt_item_not_found")
	edited := strings.Replace(src, `"label":"Status"`, `"label":"Status edited"`, 1)
	refusalOf(t, e.approve(e.admin, peer, rid, code, edited, none), 422, "digest_mismatch")
	unchanged("wrong receipt, item or digest")

	// The same field again under another receipt: a different decision.
	ridMatched := e.importAs(src, "use_existing")
	refusalOf(t, e.approve(e.admin, peer, ridMatched, code, src, none), 409, "approval_changed")
	stale := uuid.NewString()
	refusalOf(t, e.approve(e.admin, peer, ridMatched, code, src, active(stale)), 409, "approval_changed")
	refusalOf(t, e.approve(e.admin, peer, ridMatched, code, src, revoked(first.Approval.ApprovalID)), 409, "approval_changed")
	unchanged("an approval that does not name the one in force")

	// A receipt that kept the local definition is no approval.
	keptCode := e.code("kept")
	e.field(keptCode, "text", map[string]any{"label": "Kept here"})
	keptSrc := portable(keptCode, "text", "Kept there", "", "")
	ridKept := e.importAs(keptSrc, "keep_local")
	refusalOf(t, e.approve(e.admin, peer, ridKept, keptCode, keptSrc, none), 422, "receipt_not_adopted")

	// A type the profile does not carry.
	richCode := e.code("rich")
	richSrc := portable(richCode, "rich_text", "Notes", "", "")
	ridRich := e.importAs(richSrc, "create")
	if c := refusalOf(t, e.approve(e.admin, peer, ridRich, richCode, richSrc, none), 422, "incompatible"); c != metadata.FieldValueTypeNotInteroperable {
		t.Fatalf("rich_text: %q", c)
	}

	// The local definition changes: a retired term, then a retired field.
	first2 := first.Approval.ApprovalID
	if _, err := e.pool.Exec(e.ctx, `UPDATE field_definition SET options = '{"values":[{"value":"anim","label":"Animation","children":[{"value":"anim_block","label":"Blocking","status":"archived"}]},{"value":"layout"}]}' WHERE code = $1`, code); err != nil {
		t.Fatal(err)
	}
	if c := refusalOf(t, e.approve(e.admin, peer, ridMatched, code, src, active(first2)), 422, "incompatible"); c != metadata.FieldValueOptionMismatch {
		t.Fatalf("retired term: %q", c)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE field_definition SET status = 'archived' WHERE code = $1`, code); err != nil {
		t.Fatal(err)
	}
	if c := refusalOf(t, e.approve(e.admin, peer, rid, code, src, none), 422, "incompatible"); c != metadata.FieldValueLocalRetired {
		t.Fatalf("retired field: %q", c)
	}
	unchanged("an incompatible local definition")
	if e.auditCount(metadata.EventFieldMappingApproved) != 1 {
		t.Fatalf("refusals were audited: %d", e.auditCount(metadata.EventFieldMappingApproved))
	}
}

func TestFieldMapping_ReplaceRevokeAndStaleActions(t *testing.T) {
	e := newMappingEnv(t)
	peer := e.peer("x")
	code := e.code("phase")
	src := portable(code, "select", "Phase", mappingOpts, "")
	rid1 := e.importAs(src, "create")
	rid2 := e.importAs(src, "use_existing")
	first := decodeMapping(t, e.approve(e.admin, peer, rid1, code, src, none), 201).Approval

	// Explicit replacement of the approval in force.
	firstID := first.ApprovalID
	second := decodeMapping(t, e.approve(e.admin, peer, rid2, code, src, active(firstID)), 201)
	if second.Approval.PredecessorID == nil || *second.Approval.PredecessorID != firstID || second.Approval.ReceiptID != rid2 {
		t.Fatalf("replacement: %+v", second)
	}
	old := decodeOne(t, e.do(http.MethodGet, e.base+"/"+firstID, e.admin, nil))
	if old.State != "replaced" || old.SuccessorID == nil || *old.SuccessorID != second.Approval.ApprovalID || old.EndedAt == nil {
		t.Fatalf("replaced approval: %+v", old)
	}
	// The replacement again is a retry; the first request again is not.
	if r := decodeMapping(t, e.approve(e.admin, peer, rid2, code, src, active(firstID)), 200); !r.Replayed ||
		r.Approval.ApprovalID != second.Approval.ApprovalID {
		t.Fatalf("replacement retry: %+v", r)
	}
	rows := e.approvalRows(peer)
	refusalOf(t, e.approve(e.admin, peer, rid1, code, src, none), 409, "approval_changed")
	refusalOf(t, e.approve(e.admin, peer, rid1, code, src, active(firstID)), 409, "approval_changed")
	// A stale revoke of the replaced approval never ends the newer one.
	refusalOf(t, e.revoke(e.admin, firstID), 409, "approval_changed")
	if e.approvalRows(peer) != rows {
		t.Fatal("a stale action changed the approvals")
	}

	// Revoke, and retry the revoke.
	secondID := second.Approval.ApprovalID
	rev := decodeMapping(t, e.revoke(e.admin, secondID), 200)
	if rev.Replayed || rev.Approval.State != "revoked" || rev.Approval.EndedAt == nil {
		t.Fatalf("revoke: %+v", rev)
	}
	if r := decodeMapping(t, e.revoke(e.admin, secondID), 200); !r.Replayed {
		t.Fatalf("revoke retry: %+v", r)
	}
	// After a revoke, only a request naming that revoked decision acts.
	refusalOf(t, e.approve(e.admin, peer, rid2, code, src, active(secondID)), 409, "approval_changed")
	refusalOf(t, e.approve(e.admin, peer, rid1, code, src, none), 409, "approval_changed")
	third := decodeMapping(t, e.approve(e.admin, peer, rid1, code, src, revoked(secondID)), 201)
	if third.Approval.PredecessorID == nil || *third.Approval.PredecessorID != secondID {
		t.Fatalf("reapproval after a revoke: %+v", third)
	}
	// The revoke again, now that a decision follows it, changes nothing.
	refusalOf(t, e.revoke(e.admin, secondID), 409, "approval_changed")

	// History, by code and then newest first, and paged.
	r := e.do(http.MethodGet, e.base+"?peer_id="+peer+"&state=all&limit=2", e.admin, nil)
	var p struct {
		Items      []mappingOut `json:"items"`
		NextCursor *string      `json:"next_cursor"`
	}
	_ = json.Unmarshal(r.body, &p)
	if r.status != 200 || len(p.Items) != 2 || p.NextCursor == nil || p.Items[0].ApprovalID != third.Approval.ApprovalID {
		t.Fatalf("history page 1: %d %s", r.status, r.body)
	}
	r = e.do(http.MethodGet, e.base+"?peer_id="+peer+"&state=all&limit=2&cursor="+*p.NextCursor, e.admin, nil)
	_ = json.Unmarshal(r.body, &p)
	if r.status != 200 || len(p.Items) != 1 || p.NextCursor != nil || p.Items[0].ApprovalID != firstID {
		t.Fatalf("history page 2: %d %s", r.status, r.body)
	}
	if e.auditCount(metadata.EventFieldMappingApproved) != 3 || e.auditCount(metadata.EventFieldMappingRevoked) != 1 {
		t.Fatalf("audit: %d approved, %d revoked", e.auditCount(metadata.EventFieldMappingApproved), e.auditCount(metadata.EventFieldMappingRevoked))
	}

	// The table keeps decisions as history: ended rows never change.
	if _, err := e.pool.Exec(e.ctx, `UPDATE federation_field_mapping_approvals SET state = 'active', ended_at = NULL, ended_by_user_ref = NULL WHERE id = $1`, secondID); err == nil {
		t.Fatal("an ended approval was reopened")
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE federation_field_mapping_approvals SET source_definition = '{}' WHERE id = $1`, third.Approval.ApprovalID); err == nil {
		t.Fatal("an approval's reviewed definition was rewritten")
	}
	// The receipt an approval cites cannot be removed.
	if _, err := e.pool.Exec(e.ctx, `DELETE FROM field_schema_import_receipt WHERE id = $1`, rid1); err == nil {
		t.Fatal("a cited receipt was removed")
	}
}

func decodeOne(t *testing.T, r exportResp) mappingOut {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("read: %d %s", r.status, r.body)
	}
	var m mappingOut
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func compactJSON(t *testing.T, s string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(s)); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func (e *mappingEnv) approvalCount(peer string) int {
	var n int
	_ = e.pool.QueryRow(e.ctx, `SELECT count(*) FROM federation_field_mapping_approvals WHERE peer_id = $1`, peer).Scan(&n)
	return n
}

// A revocation is never lost: a request issued before it cannot act after
// it, only a request naming that revoked decision approves again, its retry
// writes nothing, and competing actions cannot bring a revoked approval
// back.
func TestFieldMapping_RevocationIsNotLost(t *testing.T) {
	e := newMappingEnv(t)
	peer := e.peer("v")
	code := e.code("grade")
	src := portable(code, "select", "Grade", mappingOpts, "")
	rid1 := e.importAs(src, "create")
	rid2 := e.importAs(src, "use_existing")
	a := decodeMapping(t, e.approve(e.admin, peer, rid1, code, src, none), 201).Approval
	decodeMapping(t, e.revoke(e.admin, a.ApprovalID), 200)

	rows, approvals := e.approvalRows(peer), e.auditCount(metadata.EventFieldMappingApproved)
	still := func(name string) {
		t.Helper()
		if e.approvalRows(peer) != rows || e.auditCount(metadata.EventFieldMappingApproved) != approvals {
			t.Fatalf("%s wrote a decision or an audit event", name)
		}
	}
	// The first request, delayed until after the revoke.
	refusalOf(t, e.approve(e.admin, peer, rid1, code, src, none), 409, "approval_changed")
	still("the delayed first request")
	// A replacement issued while the approval was active.
	refusalOf(t, e.approve(e.admin, peer, rid2, code, src, active(a.ApprovalID)), 409, "approval_changed")
	still("the delayed replacement")

	// A deliberate reapproval names the revoked decision, and its retry is a no-op.
	again := decodeMapping(t, e.approve(e.admin, peer, rid2, code, src, revoked(a.ApprovalID)), 201).Approval
	if again.PredecessorID == nil || *again.PredecessorID != a.ApprovalID || again.State != "active" {
		t.Fatalf("reapproval: %+v", again)
	}
	rows, approvals = e.approvalRows(peer), e.auditCount(metadata.EventFieldMappingApproved)
	if r := decodeMapping(t, e.approve(e.admin, peer, rid2, code, src, revoked(a.ApprovalID)), 200); !r.Replayed ||
		r.Approval.ApprovalID != again.ApprovalID {
		t.Fatalf("reapproval retry: %+v", r)
	}
	still("the reapproval retry")
	if old := decodeOne(t, e.do(http.MethodGet, e.base+"/"+a.ApprovalID, e.admin, nil)); old.State != "revoked" ||
		old.SuccessorID == nil || *old.SuccessorID != again.ApprovalID {
		t.Fatalf("the revoked approval: %+v", old)
	}
	// Once the reapproval is revoked too, its delayed retry acts on nothing.
	decodeMapping(t, e.revoke(e.admin, again.ApprovalID), 200)
	refusalOf(t, e.approve(e.admin, peer, rid2, code, src, revoked(a.ApprovalID)), 409, "approval_changed")

	race := func(f, g func() int) (int, int) {
		var wg sync.WaitGroup
		var x, y int
		wg.Add(2)
		go func() { defer wg.Done(); x = f() }()
		go func() { defer wg.Done(); y = g() }()
		wg.Wait()
		return x, y
	}
	// Two different reapprovals after the same revoke: exactly one acts.
	before := e.approvalCount(peer)
	x, y := race(
		func() int { return e.approve(e.admin, peer, rid1, code, src, revoked(again.ApprovalID)).status },
		func() int { return e.approve(e.admin, peer, rid2, code, src, revoked(again.ApprovalID)).status })
	if !(x == 201 && y == 409 || x == 409 && y == 201) || e.approvalCount(peer) != before+1 {
		t.Fatalf("competing reapprovals: %d %d, rows %d -> %d", x, y, before, e.approvalCount(peer))
	}
	if st := decodeOne(t, e.do(http.MethodGet, e.base+"/"+again.ApprovalID, e.admin, nil)).State; st != "revoked" {
		t.Fatalf("a revoked approval came back as %s", st)
	}

	// A revoke racing a replacement of the same approval: never both.
	r := e.do(http.MethodGet, e.base+"?peer_id="+peer, e.admin, nil)
	var page struct {
		Items []mappingOut `json:"items"`
	}
	_ = json.Unmarshal(r.body, &page)
	if len(page.Items) != 1 {
		t.Fatalf("active approvals: %s", r.body)
	}
	cur := page.Items[0]
	other := rid1
	if cur.ReceiptID == rid1 {
		other = rid2
	}
	rv, rp := race(
		func() int { return e.revoke(e.admin, cur.ApprovalID).status },
		func() int { return e.approve(e.admin, peer, other, code, src, active(cur.ApprovalID)).status })
	got := decodeOne(t, e.do(http.MethodGet, e.base+"/"+cur.ApprovalID, e.admin, nil))
	switch {
	case rv == 200 && rp == 409:
		if got.State != "revoked" || got.SuccessorID != nil {
			t.Fatalf("revoke won, but the approval reads %+v", got)
		}
	case rv == 409 && rp == 201:
		if got.State != "replaced" || got.SuccessorID == nil {
			t.Fatalf("replace won, but the approval reads %+v", got)
		}
	default:
		t.Fatalf("revoke %d, replace %d", rv, rp)
	}
	var activeRows int
	_ = e.pool.QueryRow(e.ctx, `SELECT count(*) FROM federation_field_mapping_approvals WHERE peer_id = $1 AND state = 'active'`, peer).Scan(&activeRows)
	if activeRows > 1 || (rv == 200 && activeRows != 0) {
		t.Fatalf("active approvals after the race: %d", activeRows)
	}
}

// A replay needs the whole observed predecessor: its id and the state the
// request saw it in. A decision that follows the same predecessor with the
// same receipt and source, but from the other state, is a different
// decision: the request gets 409 and nothing is written.
func TestFieldMapping_ReplayNeedsTheObservedPredecessorState(t *testing.T) {
	e := newMappingEnv(t)
	code := e.code("cut")
	src := portable(code, "select", "Cut", mappingOpts, "")
	rid1 := e.importAs(src, "create")
	rid2 := e.importAs(src, "use_existing")
	unchanged := func(peer, name string, do func()) {
		t.Helper()
		rows, approved, revokedN := e.approvalRows(peer), e.auditCount(metadata.EventFieldMappingApproved), e.auditCount(metadata.EventFieldMappingRevoked)
		do()
		if e.approvalRows(peer) != rows || e.auditCount(metadata.EventFieldMappingApproved) != approved ||
			e.auditCount(metadata.EventFieldMappingRevoked) != revokedN {
			t.Fatalf("%s wrote a decision or an audit event", name)
		}
	}

	// Revoked, then deliberately approved again with rid2: a replacement of
	// the same approval, issued while it was active, is not that decision.
	p1 := e.peer("s1")
	a := decodeMapping(t, e.approve(e.admin, p1, rid1, code, src, none), 201).Approval
	decodeMapping(t, e.revoke(e.admin, a.ApprovalID), 200)
	n := decodeMapping(t, e.approve(e.admin, p1, rid2, code, src, revoked(a.ApprovalID)), 201).Approval
	unchanged(p1, "a delayed replacement after the reapproval", func() {
		refusalOf(t, e.approve(e.admin, p1, rid2, code, src, active(a.ApprovalID)), 409, "approval_changed")
	})
	unchanged(p1, "the reapproval's exact retry", func() {
		if r := decodeMapping(t, e.approve(e.admin, p1, rid2, code, src, revoked(a.ApprovalID)), 200); !r.Replayed || r.Approval.ApprovalID != n.ApprovalID {
			t.Fatalf("reapproval retry: %+v", r)
		}
	})

	// Replaced while active with rid2: a reapproval after a revocation that
	// never happened is not that decision either.
	p2 := e.peer("s2")
	b := decodeMapping(t, e.approve(e.admin, p2, rid1, code, src, none), 201).Approval
	m := decodeMapping(t, e.approve(e.admin, p2, rid2, code, src, active(b.ApprovalID)), 201).Approval
	unchanged(p2, "a delayed reapproval after the replacement", func() {
		refusalOf(t, e.approve(e.admin, p2, rid2, code, src, revoked(b.ApprovalID)), 409, "approval_changed")
	})
	unchanged(p2, "the replacement's exact retry", func() {
		if r := decodeMapping(t, e.approve(e.admin, p2, rid2, code, src, active(b.ApprovalID)), 200); !r.Replayed || r.Approval.ApprovalID != m.ApprovalID {
			t.Fatalf("replacement retry: %+v", r)
		}
	})
	if st := decodeOne(t, e.do(http.MethodGet, e.base+"/"+b.ApprovalID, e.admin, nil)).State; st != "replaced" {
		t.Fatalf("the replaced approval reads %s", st)
	}

	// A first approval replays only the state with no predecessor.
	p3 := e.peer("s3")
	c := decodeMapping(t, e.approve(e.admin, p3, rid1, code, src, none), 201).Approval
	unchanged(p3, "the first approval's exact retry", func() {
		if r := decodeMapping(t, e.approve(e.admin, p3, rid1, code, src, none), 200); !r.Replayed || r.Approval.ApprovalID != c.ApprovalID {
			t.Fatalf("first approval retry: %+v", r)
		}
	})
	unchanged(p3, "a reapproval after a revocation of a first approval that is active", func() {
		refusalOf(t, e.approve(e.admin, p3, rid1, code, src, revoked(c.ApprovalID)), 409, "approval_changed")
	})
}
