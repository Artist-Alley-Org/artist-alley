// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package twostack_test

// #1776: the custom-value sender and receiver end to end, on two real
// instances paired by the real handshake from the normal capability set
// alone, which advertises asset-fields-1 beside its three prerequisites:
// newFlowGate requires both stored intersections to hold all four, and
// nothing is written into a stored set. Everything is the product path:
// the source creates and opts in a field and sets values through its API,
// its fields work and delivery worker send the Update, the destination's
// inbox and dispatcher admit and keep it, its operator imports the
// definition and approves, revokes and approves again through the API, a
// member reads the detail and the IIIF manifest, and the operator reads
// the claims review.
//
// The renegotiation gate uses the real admin renegotiation route with the
// TEST-ONLY shared in-process advertisement of the metadata sender gate
// (metadata_sender_helpers_test.go): both servers share
// peer.KnownCapabilities, so a set without a token models a same-build
// pairing that never negotiated it, not an older release (whose refusal is
// the separate cross-release check). It shows a queued fields Update
// refused at delivery once the token is gone, nothing recorded while the
// token or a prerequisite is missing, the archival profiles still working
// for that otherwise capable peer, and the latest values sent with no
// further edit once all four are negotiated again.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

type fieldsDetail struct {
	CurrentFields *struct {
		ActivityURI string `json:"activity_uri"`
		Fields      []struct {
			Code  string `json:"code"`
			Label string `json:"label"`
			Value any    `json:"value"`
		} `json:"fields"`
	} `json:"current_fields"`
}

// fieldsOnDst is the member's view of the record's current_fields as
// "code=value" (or "" for none), and the raw detail.
func (g *flowGate) fieldsOnDst(id string) (string, string) {
	g.t.Helper()
	st, raw := g.getOnB(g.member, "/federation/received-assets/"+id)
	if st != http.StatusOK {
		g.t.Fatalf("detail: %d %s", st, raw)
	}
	var d fieldsDetail
	if err := json.Unmarshal(raw, &d); err != nil {
		g.t.Fatal(err)
	}
	if d.CurrentFields == nil {
		return "", string(raw)
	}
	var parts []string
	for _, f := range d.CurrentFields.Fields {
		parts = append(parts, fmt.Sprintf("%s=%v", f.Code, f.Value))
	}
	return strings.Join(parts, ";"), string(raw)
}

// manifestFieldsOnDst is the member's IIIF manifest of the record, its
// metadata pairs as "label=value" (or "" for none).
func (g *flowGate) manifestFieldsOnDst(id string) string {
	g.t.Helper()
	st, raw := g.getOnB(g.member, "/federation/received-assets/"+id+"/manifest")
	if st != http.StatusOK {
		g.t.Fatalf("manifest: %d %s", st, raw)
	}
	var m struct {
		Metadata []struct {
			Label map[string][]string `json:"label"`
			Value map[string][]string `json:"value"`
		} `json:"metadata"`
	}
	mustJSON(g.t, raw, &m)
	var parts []string
	for _, p := range m.Metadata {
		parts = append(parts, strings.Join(p.Label["none"], ",")+"="+strings.Join(p.Value["none"], ","))
	}
	return strings.Join(parts, ";")
}

// claimsOnDst is the operator's review as "code:verdict".
func (g *flowGate) claimsOnDst(id string) string {
	g.t.Helper()
	r := g.call(g.dst, g.dst.token, http.MethodGet, "/federation/received-assets/"+id+"/field-claims", nil)
	if r.status != http.StatusOK {
		return fmt.Sprintf("status %d", r.status)
	}
	var body struct {
		Claims []struct{ Code, Verdict string } `json:"claims"`
	}
	mustJSON(g.t, r.body, &body)
	var parts []string
	for _, c := range body.Claims {
		parts = append(parts, c.Code+":"+c.Verdict)
	}
	return strings.Join(parts, ";")
}

// sharedTextField creates a text field on the source, labelled label, and
// opts it in to sharing through the API. It returns its code and id.
func (g *flowGate) sharedTextField(label string) (string, uuid.UUID) {
	g.t.Helper()
	code := "gate_" + strings.ToLower(label) + "_" + strings.ToLower(uuid.NewString()[:6])
	id := g.createField(g.src, fmt.Sprintf(`{"code":%q,"label":%q,"type":"text"}`, code, label), "")
	if r := g.call(g.src, g.src.token, http.MethodPut, "/fields/federation-sharing/"+id, []byte(`{"shared":true}`)); r.status != http.StatusOK {
		g.t.Fatalf("opt in: %d %s", r.status, r.body)
	}
	return code, uuid.MustParse(id)
}

// importOnDst is the destination operator's schema import of the source's
// exported definition of code (preview, then apply with create). It
// returns the receipt id and the exact exported definition.
func (g *flowGate) importOnDst(code string) (string, json.RawMessage) {
	g.t.Helper()
	exp := g.export(g.src, g.src.token, code)
	if exp.status != http.StatusOK {
		g.t.Fatalf("export: %d %s", exp.status, exp.body)
	}
	pr := g.call(g.dst, g.dst.token, http.MethodPost, "/fields/import/preview", previewOf(exp.body, ""))
	if pr.status != http.StatusOK {
		g.t.Fatalf("preview: %d %s", pr.status, pr.body)
	}
	var p previewDoc
	mustJSON(g.t, pr.body, &p)
	ar := g.call(g.dst, g.dst.token, http.MethodPost, "/fields/import/apply", applyBody(p, map[string]string{code: "create"}))
	if ar.status != http.StatusOK {
		g.t.Fatalf("apply: %d %s", ar.status, ar.body)
	}
	var rc receiptDoc
	mustJSON(g.t, ar.body, &rc)
	var doc struct {
		Fields []json.RawMessage `json:"fields"`
	}
	mustJSON(g.t, exp.body, &doc)
	return rc.ReceiptID, doc.Fields[0]
}

// approveOnDst is the destination operator's approval of the source peer's
// values for code from the receipt, naming the decision it expects as
// current (state "none", or "revoked" with its id). It returns the new
// approval's id.
func (g *flowGate) approveOnDst(code, receipt string, source json.RawMessage, state string, after *string) string {
	g.t.Helper()
	body, _ := json.Marshal(map[string]any{"peer_id": g.peerAonB, "receipt_id": receipt, "code": code, "source": source,
		"expected": map[string]any{"state": state, "approval_id": after}})
	r := g.call(g.dst, g.dst.token, http.MethodPost, "/fields/federation-mappings", body)
	if r.status != http.StatusCreated {
		g.t.Fatalf("approve %s after %s: %d %s", code, state, r.status, r.body)
	}
	var out struct {
		Approval struct {
			ID string `json:"approval_id"`
		} `json:"approval"`
	}
	mustJSON(g.t, r.body, &out)
	return out.Approval.ID
}

// fieldsUpdates is the source's recorded fields Updates of o, by URI.
func (g *flowGate) fieldsUpdates(o original) []string {
	g.t.Helper()
	rows, err := g.src.pool.Query(context.Background(), `SELECT activity_uri FROM activities WHERE object_local_id = $1
		AND activity_type = 'Update' AND payload ? $2 ORDER BY activity_uri`, o.asset.String(), federation.FieldsCaptureKey)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			g.t.Fatal(err)
		}
		out = append(out, u)
	}
	return out
}

// settleFields waits until the source has no fields work left for o (its
// asset, a field or a peer) and the asset's work has settled.
func (g *flowGate) settleFields(o original) {
	g.t.Helper()
	g.waitFor("no fields work left", 120*time.Second, func() bool {
		return g.countOnSrc(`SELECT count(*) FROM federation_field_work WHERE asset_id = $1 OR kind IN ('field', 'all')`, o.asset) == 0
	})
	g.settle(o)
}

func TestTwoStack_AssetFields_SenderToReceiver(t *testing.T) {
	g := newFlowGate(t, "A_to_B")
	ctx := context.Background()
	g.srcRun, g.dstRun = g.start(g.src), g.start(g.dst)
	g.localFixture()

	o, _, id := g.importOne("Harbour", "", "", "")
	code, fieldID := g.sharedTextField("Caption")
	g.putField(o, fieldID, "Harbour at dawn")

	// Kept on the destination, but unmapped: shown to nobody, in the API
	// or IIIF, and listed for the operator as not approved.
	g.waitFor("the fields Update kept on the destination", 90*time.Second, func() bool {
		return g.countOnB(`SELECT count(*) FROM federation_received_asset_fields m
			JOIN federation_received_asset_revisions r ON r.id = m.revision_id WHERE r.peer_id = $1`, g.peerAonB) > 0
	})
	if got, raw := g.fieldsOnDst(id); got != "" || strings.Contains(raw, "Harbour at dawn") {
		t.Fatalf("an unmapped claim is shown: %s", raw)
	}
	if got := g.manifestFieldsOnDst(id); got != "" {
		t.Fatalf("an unmapped claim is in the manifest: %s", got)
	}
	if got := g.claimsOnDst(id); got != code+":not_approved" {
		t.Fatalf("review before the approval: %s", got)
	}
	// The wire carried exactly aa:asset and aa:fields, in clear.
	var envelope []byte
	if err := g.dst.pool.QueryRow(ctx, `SELECT envelope_json FROM federation_inbox WHERE peer_id = $1 AND envelope_json ? 'aa:fields'
		ORDER BY received_at DESC LIMIT 1`, g.peerAonB).Scan(&envelope); err != nil {
		t.Fatalf("the received envelope: %v", err)
	}
	env, err := federation.Unmarshal(envelope)
	if err != nil || env.Type != federation.ActivityUpdate || env.Encryption != nil {
		t.Fatalf("envelope %v %v", err, env)
	}
	for k := range env.Extra {
		if k != federation.MemberArchivalAsset && k != federation.MemberAssetFields && k != federation.PropEncryptionPublicKey {
			t.Fatalf("the Update carried %s", k)
		}
	}

	// The operator imports the definition and approves the mapping: the
	// value is shown in the detail and the manifest under the local label.
	receipt, source := g.importOnDst(code)
	first := g.approveOnDst(code, receipt, source, "none", nil)
	if got, _ := g.fieldsOnDst(id); got != code+"=Harbour at dawn" {
		t.Fatalf("after the approval: %q", got)
	}
	if got := g.manifestFieldsOnDst(id); got != "Caption=Harbour at dawn" {
		t.Fatalf("manifest after the approval: %q", got)
	}
	if got := g.claimsOnDst(id); got != code+":compatible" {
		t.Fatalf("review after the approval: %s", got)
	}

	// A later edit replaces it everywhere.
	g.putField(o, fieldID, "Harbour at dusk")
	g.waitFor("the edit", 90*time.Second, func() bool { got, _ := g.fieldsOnDst(id); return got == code+"=Harbour at dusk" })
	if got := g.manifestFieldsOnDst(id); got != "Caption=Harbour at dusk" {
		t.Fatalf("manifest after the edit: %q", got)
	}

	// A revoked mapping shows nothing; approving again after it shows the
	// kept value again with no redelivery.
	if r := g.call(g.dst, g.dst.token, http.MethodPost, "/fields/federation-mappings/"+first+"/revoke", []byte(`{}`)); r.status != http.StatusOK {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	if got, _ := g.fieldsOnDst(id); got != "" {
		t.Fatalf("after the revoke: %q", got)
	}
	if got := g.manifestFieldsOnDst(id); got != "" {
		t.Fatalf("manifest after the revoke: %q", got)
	}
	if got := g.claimsOnDst(id); got != code+":not_approved" {
		t.Fatalf("review after the revoke: %s", got)
	}
	g.approveOnDst(code, receipt, source, "revoked", &first)
	if got, _ := g.fieldsOnDst(id); got != code+"=Harbour at dusk" {
		t.Fatalf("after approving again: %q", got)
	}

	// A local change that alters the value's meaning (a pattern the
	// approved source does not have) is incompatible: nothing is shown,
	// the review says why, and undoing it shows the value again.
	var localID string
	if err := g.dst.pool.QueryRow(ctx, `SELECT id::text FROM field_definition WHERE code = $1`, code).Scan(&localID); err != nil {
		t.Fatal(err)
	}
	if r := g.call(g.dst, g.dst.token, http.MethodPatch, "/fields/"+localID, []byte(`{"regexp_filter":"^Harbour"}`)); r.status != http.StatusOK {
		t.Fatalf("patch the local definition: %d %s", r.status, r.body)
	}
	if got, _ := g.fieldsOnDst(id); got != "" {
		t.Fatalf("an incompatible claim is shown: %q", got)
	}
	if got := g.manifestFieldsOnDst(id); got != "" {
		t.Fatalf("an incompatible claim is in the manifest: %q", got)
	}
	if got := g.claimsOnDst(id); got != code+":pattern_mismatch" {
		t.Fatalf("review of the incompatible claim: %s", got)
	}
	if r := g.call(g.dst, g.dst.token, http.MethodPatch, "/fields/"+localID, []byte(`{"clear_regexp_filter":true}`)); r.status != http.StatusOK {
		t.Fatalf("restore the local definition: %d %s", r.status, r.body)
	}
	if got, _ := g.fieldsOnDst(id); got != code+"=Harbour at dusk" {
		t.Fatalf("after the local definition agreed again: %q", got)
	}

	// A clear empties the whole set.
	g.clearField(o, fieldID)
	g.waitFor("the clear", 90*time.Second, func() bool { got, _ := g.fieldsOnDst(id); return got == "" })
	if got := g.claimsOnDst(id); got != "" {
		t.Fatalf("review after the clear: %q", got)
	}
	// Receiving never wrote the destination's own values or permissions;
	// the only local changes are the operator's own import and edits.
	var values int
	if err := g.dst.pool.QueryRow(ctx, `SELECT count(*) FROM asset_field_value v JOIN field_definition d ON d.id = v.field_id WHERE d.code = $1`, code).
		Scan(&values); err != nil || values != 0 {
		t.Fatalf("%d local values of the imported field (%v)", values, err)
	}
}

func TestTwoStack_AssetFields_Renegotiation(t *testing.T) {
	g := newFlowGate(t, "A_to_B")
	s := newSenderGate(t, g, "Fields renegotiation", "", "", "")
	full := append(peer.CapabilitySet(nil), s.full...)
	// Restored after the workers stop (newSenderGate's late restores).
	s.mu.Lock()
	s.restores = append(s.restores, func() { peer.KnownCapabilities = full })
	s.mu.Unlock()
	o, id := s.o, s.recordID

	code, fieldID := g.sharedTextField("Note")
	receipt, source := g.importOnDst(code)
	g.approveOnDst(code, receipt, source, "none", nil)
	g.putField(o, fieldID, "first")
	g.waitFor("the first value", 90*time.Second, func() bool { got, _ := g.fieldsOnDst(id); return got == code+"=first" })
	g.settleFields(o)

	// A queued fields Update is held at the destination's front, then
	// refused at delivery once a real renegotiation drops asset-fields-1.
	assetURI := g.assetURI(o)
	front := &holdFront{match: func(envs []observed) []string {
		var ids []string
		for _, e := range envs {
			if e.Type == string(federation.ActivityUpdate) && e.Object == assetURI && len(e.Fields) > 0 {
				ids = append(ids, e.ID)
			}
		}
		return ids
	}}
	g.dst.setInboxFront(front.serve)
	t.Cleanup(func() { g.dst.setInboxFront(nil) })
	before := g.fieldsUpdates(o)
	g.putField(o, fieldID, "held")
	var heldID uuid.UUID
	var heldURI string
	g.waitFor("the fields Update held and attempted", 120*time.Second, func() bool {
		h, _, _ := front.snapshot()
		for _, uri := range h {
			if slices.Contains(before, uri) {
				continue
			}
			if st, attempts, _ := g.outboxRow(g.activityID(uri)); st == "queued" && attempts >= 1 {
				heldURI, heldID = uri, g.activityID(uri)
				return true
			}
		}
		return false
	})
	g.schedule(heldID, "now() + interval '1 hour'")
	s.renegotiate(without(full, federation.ProfileAssetFields1))
	s.refuseHeld([]held{{uri: heldURI, id: heldID, row: s.activityRow(heldURI)}},
		"fields Update: the peer does not hold "+federation.ProfileAssetFields1)
	g.dst.setInboxFront(nil)
	if got, _ := g.fieldsOnDst(id); got != code+"=first" {
		t.Fatalf("after the refused Update: %q", got)
	}

	// While the token is missing an edit records nothing, and the peer is
	// still served as an archival peer: a new shared asset is announced,
	// its original transferred and its record completed.
	recorded := g.fieldsUpdates(o)
	g.putField(o, fieldID, "while missing")
	g.settleFields(o)
	if now := g.fieldsUpdates(o); !slices.Equal(now, recorded) {
		t.Fatalf("an edit without %s recorded %v (had %v)", federation.ProfileAssetFields1, now, recorded)
	}
	second, _, secondID := g.importOne("Archival still", "", "", "")
	if got, _ := g.fieldsOnDst(secondID); got != "" {
		t.Fatalf("the second record has values: %q", got)
	}
	if n := g.countOnB(`SELECT count(*) FROM federation_received_asset_files WHERE received_asset_id = $1::uuid AND role = 'original' AND state = 'verified'`,
		secondID); n != 1 {
		t.Fatalf("the second record's original is not verified here (%d)", n)
	}
	_ = second

	// A prerequisite missing is the same: asset-fields-1 alone is not in
	// effect, so nothing is recorded.
	s.renegotiate(without(full, federation.ProfileAssetMetadata1))
	g.putField(o, fieldID, "latest")
	g.settleFields(o)
	if now := g.fieldsUpdates(o); !slices.Equal(now, recorded) {
		t.Fatalf("an edit without %s recorded %v (had %v)", federation.ProfileAssetMetadata1, now, recorded)
	}
	if got, _ := g.fieldsOnDst(id); got != code+"=first" {
		t.Fatalf("while a prerequisite is missing: %q", got)
	}

	// All four negotiated again: the latest values are sent with no
	// further edit, as a new Update.
	s.renegotiate(full)
	g.waitFor("the latest value after negotiating again", 120*time.Second, func() bool {
		got, _ := g.fieldsOnDst(id)
		return got == code+"=latest"
	})
	if now := g.fieldsUpdates(o); len(now) <= len(recorded) {
		t.Fatalf("no new fields Update after negotiating again: %v", now)
	}
	if st, _, _ := g.outboxRow(heldID); st != "failed" {
		t.Fatalf("the refused Update is %q after negotiating again", st)
	}
	if n := g.countOnB(`SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, heldURI); n != 0 {
		t.Fatalf("the refused Update reached the destination")
	}
	g.srcRun.stop()
	g.dstRun.stop()
}
