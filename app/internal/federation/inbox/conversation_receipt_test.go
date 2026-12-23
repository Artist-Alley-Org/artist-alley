// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, the receiver's per-grant conversation receipt evidence (spec v1
// §16.8, ADR 0108; migration 00125): a plaintext conversation comment and
// Like, signed and received through the production PostInbox and
// PostInboxBatch, store one receipt under the exact grant their delivery
// named, with their logical digest, beside their inbox row; a repeat is
// compared against it, and a row stored without one is compared from its
// stored envelope as before. Skips without AA_DB_PASSWORD, like every
// handler test.

package inbox_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// receiptOf is activity's receipts: how many, and the grant and digest of
// the one there is.
func (fx *revisionFx) receiptOf(activity string) (n int, grant, digest string) {
	fx.t.Helper()
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*), COALESCE(max(r.grant_activity_uri), ''), COALESCE(max(r.logical_digest), '')
		 FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1`,
		activity).Scan(&n, &grant, &digest); err != nil {
		fx.t.Fatal(err)
	}
	return n, grant, digest
}

// digestOf is the logical digest of a signed envelope.
func digestOf(t *testing.T, env []byte) string {
	t.Helper()
	e, err := federation.Unmarshal(env)
	if err != nil {
		t.Fatal(err)
	}
	d, err := federation.ConversationLogicalDigest(e)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A conversation comment received singly and another in a batch, and a
// conversation Like in a batch, each store exactly one receipt under the
// grant their delivery named, with their logical digest. An identical
// repeat by either ingress is a replay that stores nothing; a repeat with
// other content is refused, and the receipt stays as it was. The post's
// own records (the bootstrap aa:Share, a revision) keep their path and
// store no such receipt.
func TestConversationReceipt_FirstEvidenceBothIngresses(t *testing.T) {
	fx := newRevisionFx(t)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)

	single := fx.newID()
	c1 := fx.comment(single, grant, post)
	fx.receive(c1, http.StatusAccepted)
	batched := fx.newID()
	c2 := fx.comment(batched, grant, post)
	like := fx.newID()
	l1 := fx.convLike(like, grant, post, fx.alice(), base)
	if res := fx.postBatch(c2, l1); res[0].Status != "accepted" || res[1].Status != "accepted" {
		t.Fatalf("batch: %+v", res)
	}
	for _, c := range []struct {
		what, id string
		env      []byte
	}{{"singleton comment", single, c1}, {"batched comment", batched, c2}, {"batched Like", like, l1}} {
		if n, g, d := fx.receiptOf(c.id); n != 1 || g != grant || d != digestOf(t, c.env) {
			t.Fatalf("%s: %d receipts, grant %s, digest %s; want one under %s with its logical digest", c.what, n, g, d, grant)
		}
	}

	// An identical repeat: a replay by either ingress, nothing stored.
	fx.receive(c1, http.StatusOK)
	if res := fx.postBatch(c1); res[0].Status != "replayed" {
		t.Fatalf("batch replay: %+v", res[0])
	}
	if n := fx.countRows(single); n != 1 {
		t.Fatalf("%d inbox rows for one comment", n)
	}
	if n, g, d := fx.receiptOf(single); n != 1 || g != grant || d != digestOf(t, c1) {
		t.Fatalf("after a replay: %d receipts, %s %s", n, g, d)
	}
	// Other content under the same id: refused by both ingresses, the
	// receipt unchanged.
	other := fx.comment(single, grant, post)
	rr := fx.postSingle(other)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("conflicting repeat: %d %s", rr.Code, rr.Body.String())
	}
	assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusConversationInvalid)
	if res := fx.postBatch(other); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusConversationInvalid) {
		t.Fatalf("batch conflicting repeat: %+v", res[0])
	}
	if n, _, d := fx.receiptOf(single); n != 1 || d != digestOf(t, c1) {
		t.Fatalf("after a conflicting repeat: %d receipts, digest %s", n, d)
	}

	// The post's own records keep their path: no such receipt.
	rev := fx.newID()
	fx.receive(fx.revision(rev, grant, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "r"), nil), http.StatusAccepted)
	for _, a := range []string{grant, rev} {
		if n, _, _ := fx.receiptOf(a); n != 0 {
			t.Fatalf("%s stored %d conversation receipts", a, n)
		}
	}
}

// A comment row stored without a receipt (as every row stored before
// 00125) keeps the comparison it had, from its stored envelope: an
// identical repeat is a replay by either ingress and stores no receipt,
// and a repeat with other content is refused.
func TestConversationReceipt_HistoricalRowComparedFromItsEnvelope(t *testing.T) {
	fx := newRevisionFx(t)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	id := fx.newID()
	c := fx.comment(id, grant, post)
	fx.receive(c, http.StatusAccepted)
	if _, err := fx.pool.Exec(context.Background(), `DELETE FROM federation_inbox_conversation_receipts r USING federation_inbox i
		 WHERE r.inbox_id = i.id AND i.activity_uri = $1`, id); err != nil {
		t.Fatal(err)
	}
	fx.receive(c, http.StatusOK)
	if res := fx.postBatch(c); res[0].Status != "replayed" {
		t.Fatalf("batch replay of a row without a receipt: %+v", res[0])
	}
	if n, _, _ := fx.receiptOf(id); n != 0 {
		t.Fatalf("a replay wrote %d receipts", n)
	}
	rr := fx.postSingle(fx.comment(id, grant, post))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("conflicting repeat of a row without a receipt: %d %s", rr.Code, rr.Body.String())
	}
	assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusConversationInvalid)
}
