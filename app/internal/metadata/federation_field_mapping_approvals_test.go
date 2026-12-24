// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Unit cases for the field mapping approvals API (#1776) that need no
// database: the strict approve envelope, the source definition check, the
// list cursor and the projection of a stored approval. The transactions
// and the routes are tested in app/internal/http through the production
// router.

package metadata

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

const fmPeer = "6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"
const fmReceipt = "0b3a1f9e-7c2d-4e5f-8a6b-1c2d3e4f5a6b"

func fmSource(code string) string {
	return `{"code":"` + code + `","description":"","display_condition":null,"display_group":"general","display_order":1,` +
		`"edit_tab":null,"label":"Stage","open_vocabulary":false,"options":[{"children":[],"label":null,"value":"layout"}],` +
		`"regexp_filter":null,"required":false,"searchable":true,"show_in_advanced_search":true,"show_on_card":false,` +
		`"show_on_upload":true,"subject_kind":"asset","type":"select"}`
}

func fmBody(members ...string) []byte {
	return []byte("{" + strings.Join(members, ",") + "}")
}

func fmValid() []string {
	return []string{`"peer_id":"` + fmPeer + `"`, `"receipt_id":"` + fmReceipt + `"`, `"code":"stage"`, `"source":` + fmSource("stage"), `"expected":{"state":"none","approval_id":null}`}
}

func TestDecodeApproveRequest_Valid(t *testing.T) {
	req, status, ref := decodeApproveRequest(fmBody(fmValid()...))
	if ref != nil || status != 0 {
		t.Fatalf("refused: %d %+v", status, ref)
	}
	if req.peerID.String() != fmPeer || req.receiptID.String() != fmReceipt || req.code != "stage" || req.expectedState != "none" || req.expectedID != nil ||
		req.source.Code != "stage" || req.source.Type != "select" {
		t.Fatalf("decoded %+v", req)
	}
	for _, st := range []string{"active", "revoked"} {
		v := fmValid()
		v[4] = `"expected":{"approval_id":"` + fmReceipt + `","state":"` + st + `"}`
		req, _, ref = decodeApproveRequest(fmBody(v...))
		if ref != nil || req.expectedState != st || req.expectedID == nil || req.expectedID.String() != fmReceipt {
			t.Fatalf("expected %s: %+v %+v", st, req, ref)
		}
	}
	// The digest of the decoded source is the digest of its exact bytes.
	if d, _ := PortableFieldDigest(req.source); d != sha256Hex([]byte(fmSource("stage"))) {
		t.Fatalf("digest %s", d)
	}
}

func TestDecodeApproveRequest_RefusesTheEnvelope(t *testing.T) {
	v := fmValid()
	with := func(i int, m string) []byte {
		c := append([]string{}, v...)
		c[i] = m
		return fmBody(c...)
	}
	for name, body := range map[string][]byte{
		"not JSON":                      []byte(`{`),
		"invalid UTF-8":                 append(fmBody(v...)[:10], 0xff),
		"an array":                      []byte(`[]`),
		"unknown member":                fmBody(append(append([]string{}, v...), `"note":"x"`)...),
		"repeated member":               fmBody(append(append([]string{}, v...), `"code":"stage"`)...),
		"case-variant member":           with(2, `"Code":"stage"`),
		"missing expected":              fmBody(v[:4]...),
		"peer not lower case":           with(0, `"peer_id":"`+strings.ToUpper(fmPeer)+`"`),
		"receipt a number":              with(1, `"receipt_id":1`),
		"code not a code":               with(2, `"code":"Stage"`),
		"expected not an object":        with(4, `"expected":null`),
		"expected none with an id":      with(4, `"expected":{"state":"none","approval_id":"`+fmReceipt+`"}`),
		"expected active without an id": with(4, `"expected":{"state":"active","approval_id":null}`),
		"expected an unknown state":     with(4, `"expected":{"state":"replaced","approval_id":"`+fmReceipt+`"}`),
		"expected a malformed id":       with(4, `"expected":{"state":"revoked","approval_id":"x"}`),
		"expected missing its id":       with(4, `"expected":{"state":"none"}`),
		"expected with another member":  with(4, `"expected":{"state":"none","approval_id":null,"at":1}`),
		"expected case-variant":         with(4, `"expected":{"State":"none","approval_id":null}`),
		"source an array":               with(3, `"source":[]`),
		"source of another code":        with(3, `"source":`+fmSource("other")),
		"trailing value":                append(fmBody(v...), []byte(` {}`)...),
	} {
		_, status, ref := decodeApproveRequest(body)
		if ref == nil || status != http.StatusBadRequest || ref.Reason != "request_invalid" || len(ref.Problems) == 0 {
			t.Errorf("%s: %d %+v", name, status, ref)
		}
	}
}

func TestDecodeApproveRequest_RefusesTheSource(t *testing.T) {
	for name, src := range map[string]string{
		"blank label":           strings.Replace(fmSource("stage"), `"label":"Stage"`, `"label":""`, 1),
		"a sender-local member": strings.Replace(fmSource("stage"), `"code":"stage",`, `"code":"stage","applies_to":[1],`, 1),
		"a missing member":      strings.Replace(fmSource("stage"), `"required":false,`, ``, 1),
		"options on text":       strings.Replace(fmSource("stage"), `"type":"select"`, `"type":"text"`, 1),
		"a repeated term": strings.Replace(fmSource("stage"), `"options":[{"children":[],"label":null,"value":"layout"}]`,
			`"options":[{"children":[],"label":null,"value":"layout"},{"children":[],"label":null,"value":"layout"}]`, 1),
	} {
		v := fmValid()
		v[3] = `"source":` + src
		_, status, ref := decodeApproveRequest(fmBody(v...))
		if ref == nil || status != http.StatusUnprocessableEntity || ref.Reason != "source_invalid" || len(ref.Problems) == 0 ||
			!strings.HasPrefix(ref.Problems[0].Path, "$.source") {
			t.Errorf("%s: %d %+v", name, status, ref)
		}
	}
}

func TestMappingCursor_CanonicalOnly(t *testing.T) {
	at := time.Date(2026, 12, 22, 18, 30, 5, 123456000, time.UTC)
	id := uuid.MustParse(fmReceipt)
	c := encodeMappingCursor("stage", at, id)
	code, gotAt, gotID, err := decodeMappingCursor(c)
	if err != nil || code != "stage" || !gotAt.Equal(at) || gotID != id {
		t.Fatalf("round trip: %v %s %v %v", err, code, gotAt, gotID)
	}
	enc := func(s string) string { return mappingCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for name, bad := range map[string]string{
		"no prefix":         strings.TrimPrefix(c, mappingCursorPrefix),
		"padding":           c + "=",
		"two parts":         enc("stage|" + at.Format(time.RFC3339Nano)),
		"not a code":        enc("Stage|" + at.Format(time.RFC3339Nano) + "|" + fmReceipt),
		"another time form": enc("stage|2026-12-22T19:30:05.123456+01:00|" + fmReceipt),
		"upper-case id":     enc("stage|" + at.Format(time.RFC3339Nano) + "|" + strings.ToUpper(fmReceipt)),
		"too long":          mappingCursorPrefix + strings.Repeat("A", mappingCursorMaxSize),
	} {
		if _, _, _, err := decodeMappingCursor(bad); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestFieldMappingToAPI(t *testing.T) {
	ref := int64(7)
	src := fmSource("stage")
	row := FederationFieldMappingApproval{
		ID: pgUUID(uuid.MustParse(fmPeer)), PeerID: pgUUID(uuid.MustParse(fmPeer)), FieldCode: "stage",
		LocalFieldID: pgUUID(uuid.MustParse(fmReceipt)), SourceDefinition: src, SourceDigest: sha256Hex([]byte(src)),
		ReceiptID: pgUUID(uuid.MustParse(fmReceipt)), ReceiptOrdinal: 3, State: "replaced",
		ApprovedAt:        pgtype.Timestamptz{Time: time.Date(2026, 12, 22, 1, 2, 3, 0, time.FixedZone("x", 3600)), Valid: true},
		ApprovedByUserRef: &ref, EndedAt: pgtype.Timestamptz{Time: time.Date(2026, 12, 23, 1, 2, 3, 0, time.UTC), Valid: true},
		PredecessorID: pgUUID(uuid.MustParse(fmReceipt)),
	}
	out, err := fieldMappingToAPI(row, pgUUID(uuid.MustParse(fmPeer)))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out.Source)
	if string(b) != src || out.ReceiptOrdinal != 3 || out.State != "replaced" || out.PredecessorId == nil || out.SuccessorId == nil || out.SuccessorId.String() != fmPeer || out.EndedAt == nil ||
		out.ApprovedAt.Location() != time.UTC || *out.ApprovedBy != 7 || out.EndedBy != nil {
		t.Fatalf("projection %+v", out)
	}
	row.SourceDefinition = "not json"
	if _, err := fieldMappingToAPI(row, pgtype.UUID{}); err == nil {
		t.Fatal("an undecodable stored source was projected")
	}
}
