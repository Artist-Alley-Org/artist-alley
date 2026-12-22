// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (migration 00130): an edit (Update) and a
// retraction (Delete) of a comment delivered sealed to the account of its
// named grant, end to end on the real test database: signed receipt
// through the production PostInbox and PostInboxBatch with the receipt
// opener wired, the receipt rows (the follow-up's own logical identity of
// its own kind, its evidence, its receipt under each grant with the account
// it was opened for, another named grant's claim kept sealed as received),
// the production dispatcher and claim step with the production conversation
// receiver, and the read through the received-post API. Skips without
// AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// sealedEdit is an edit of the comment create under audience, sealed to to.
func (fx *namedFx) sealedEdit(id, create, audience, content string, to sealedRecipient) []byte {
	return fx.seal(federation.ActivityUpdate, id, fx.alice(), create, fx.at.Add(time.Minute),
		map[string]any{"object_type": "Note", "content": content, federation.MemberAudience: audience}, to)
}

// sealedDelete is a retraction of the comment create under audience,
// sealed to to.
func (fx *namedFx) sealedDelete(id, create, audience string, to sealedRecipient) []byte {
	return fx.seal(federation.ActivityDelete, id, fx.alice(), create, fx.at.Add(2*time.Minute),
		map[string]any{"object_type": "Note", federation.MemberAudience: audience}, to)
}

// plainFollowUp is, in clear under audience, a comment Create (typ Create,
// object the post), or an edit (content set) or a retraction of the Create
// object, each published at the same instant as its sealed counterpart
// (sealedComment, sealedEdit, sealedDelete), so the same logical activity
// can be delivered in clear under one grant and sealed under another.
func (fx *namedFx) plainFollowUp(typ federation.ActivityType, id, object, audience, content string) []byte {
	fx.t.Helper()
	at := fx.at
	switch typ {
	case federation.ActivityUpdate:
		at = fx.at.Add(time.Minute)
	case federation.ActivityDelete:
		at = fx.at.Add(2 * time.Minute)
	}
	m := map[string]any{
		"@context": federation.ContextV1, "type": string(typ), "id": id, "actor": fx.alice(),
		"published": at.Format(time.RFC3339Nano), "object": object, "object_type": "Note",
		federation.MemberAudience: audience,
		"signature":               map[string]string{"type": "Ed25519", "publicKey": fx.alice() + "#main-key", "value": "AAAAAAAAAAAA"},
	}
	if content != "" {
		m["content"] = content
	}
	b, err := json.Marshal(m)
	if err != nil {
		fx.t.Fatal(err)
	}
	return fx.signEnvelope(b)
}

// identityKind is activity's logical identity kind, "" without one.
func (fx *namedFx) identityKind(activity string) string {
	fx.t.Helper()
	var kind string
	_ = fx.pool.QueryRow(context.Background(), `SELECT d.kind FROM federation_inbox_conversation_identities d
		 JOIN federation_inbox i ON i.id = d.inbox_id WHERE i.activity_uri = $1`, activity).Scan(&kind)
	return kind
}

// association is grant's association of the comment create: its content
// and whether it is deleted; ok false when there is none.
func (fx *namedFx) association(create, grant string) (content string, deleted, ok bool) {
	fx.t.Helper()
	err := fx.pool.QueryRow(context.Background(), `SELECT a.content, a.deleted_at IS NOT NULL FROM federation_received_comment_associations a
		 JOIN federation_received_post_comments c ON c.id = a.comment_id
		 WHERE c.peer_id = $1 AND c.activity_uri = $2 AND a.grant_activity_uri = $3`, fx.peerID, create, grant).Scan(&content, &deleted)
	return content, deleted, err == nil
}

// tombstones is how many early retractions are recorded for create.
func (fx *namedFx) tombstones(create string) int {
	fx.t.Helper()
	var n int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_comment_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2`, fx.peerID, create).Scan(&n); err != nil {
		fx.t.Fatal(err)
	}
	return n
}

// readsContents wants ref to read exactly contents on record id, in order.
func (fx *namedFx) readsContents(what string, ref int64, grant string, contents ...string) {
	fx.t.Helper()
	r := fx.readAs(ref, fx.recordOf(grant))
	if r.code != http.StatusOK || !slices.Equal(r.contents, contents) {
		fx.t.Fatalf("%s: %d %v; want %v", what, r.code, r.contents, contents)
	}
}

// twoGrantComment is one comment applied under a's and b's named grants
// (a's delivery the first, b's its claim).
func (fx *namedFx) twoGrantComment(text string) string {
	fx.t.Helper()
	c := fx.newID()
	fx.receive(fx.sealedComment(c, fx.ga, text, fx.a, nil), http.StatusAccepted)
	fx.receive(fx.sealedComment(c, fx.gb, text, fx.b, nil), http.StatusOK)
	fx.mustDispatch(c, inbox.OutcomeProcessed)
	fx.runClaims()
	if st, _, _ := fx.claim(c, fx.gb); st != "processed" {
		fx.t.Fatalf("b's claim of the comment: %q", st)
	}
	return c
}

// One edit and one retraction of a comment applied under a's and b's named
// grants, each sealed to its own account under its own grant, by both
// ingresses: each is stored with its own logical identity of its own kind,
// a receipt under each grant naming its account with one digest, b's
// delivery kept sealed as its claim and no content in clear; exact repeats
// change nothing; each applies only to its own grant's association, read by
// its own user only.
func TestSealedNamedFollowUp_EachGrantItsOwnEditAndRetraction(t *testing.T) {
	fx := newNamedFx(t)
	c := fx.twoGrantComment("First words.")

	e := fx.newID()
	envA := fx.sealedEdit(e, c, fx.ga, "Second words.", fx.a)
	envB := fx.sealedEdit(e, c, fx.gb, "Second words.", fx.b)
	fx.receive(envA, http.StatusAccepted)
	if res := fx.postBatch(envB); res[0].Status != "replayed" {
		t.Fatalf("b's edit by batch: %+v", res[0])
	}
	if fx.identityKind(e) != "comment_edit" {
		t.Fatalf("the edit's identity kind: %q", fx.identityKind(e))
	}
	rs := fx.receipts(e)
	if len(rs) != 2 || *rs[fx.ga].recipient != fx.a.ref || *rs[fx.gb].recipient != fx.b.ref || rs[fx.ga].digest != rs[fx.gb].digest {
		t.Fatalf("the edit's receipts: %+v", rs)
	}
	if st, env, ok := fx.claim(e, fx.gb); !ok || st != "pending" || !json.Valid(env) || !hasMember(env, "encryption") || hasMember(env, federation.MemberAudience) {
		t.Fatalf("b's claim of the edit: %q %v", st, ok)
	}
	fx.noClearContent(e, "Second words.")
	before := fx.stored(e)
	fx.receive(envA, http.StatusOK)
	if res := fx.postBatch(envB); res[0].Status != "replayed" {
		t.Fatalf("b's repeat: %+v", res[0])
	}
	if fx.stored(e) != before {
		t.Fatal("an exact repeat changed what is stored")
	}
	fx.mustDispatch(e, inbox.OutcomeProcessed)
	fx.readsContents("a after a's edit", fx.a.ref, fx.ga, "Second words.")
	fx.readsContents("b before b's edit applies", fx.b.ref, fx.gb, "First words.")
	fx.runClaims()
	fx.readsContents("b after b's edit", fx.b.ref, fx.gb, "Second words.")

	d := fx.newID()
	fx.receive(fx.sealedDelete(d, c, fx.ga, fx.a), http.StatusAccepted)
	if fx.identityKind(d) != "comment_retraction" {
		t.Fatalf("the retraction's identity kind: %q", fx.identityKind(d))
	}
	fx.mustDispatch(d, inbox.OutcomeProcessed)
	fx.readsContents("a after a's retraction", fx.a.ref, fx.ga)
	fx.readsContents("b keeps the comment", fx.b.ref, fx.gb, "Second words.")
	fx.receive(fx.sealedDelete(d, c, fx.gb, fx.b), http.StatusOK)
	fx.runClaims()
	fx.readsContents("b after b's retraction", fx.b.ref, fx.gb)
	if fx.tombstones(c) != 0 {
		t.Fatal("a retraction of an applied comment recorded a tombstone")
	}
}

// hasMember reports whether the JSON object raw has member k.
func hasMember(raw []byte, k string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m[k]
	return ok
}

// A follow-up of a named comment is taken only sealed to the account of
// the named grant it names: in clear, sealed to another account, or sealed
// under a peer-wide grant it is refused at receipt (audience_refused) by
// both ingresses with nothing stored; a stored follow-up whose receipt was
// altered to another account is refused at dispatch and applies nothing.
func TestSealedNamedFollowUp_RepresentationAndBinding(t *testing.T) {
	fx := newNamedFx(t)
	gp := fx.peerWideGrant(fx.post, "comment")
	c := fx.twoGrantComment("Bound.")
	for _, k := range []struct {
		name string
		env  func(id string) []byte
	}{
		{"an edit in clear under a named grant", func(id string) []byte { return fx.plainFollowUp(federation.ActivityUpdate, id, c, fx.ga, "x") }},
		{"a retraction in clear under a named grant", func(id string) []byte { return fx.plainFollowUp(federation.ActivityDelete, id, c, fx.ga, "") }},
		{"an edit sealed to another account than the grant's", func(id string) []byte { return fx.sealedEdit(id, c, fx.ga, "x", fx.b) }},
		{"a retraction sealed to another account than the grant's", func(id string) []byte { return fx.sealedDelete(id, c, fx.ga, fx.b) }},
		{"an edit sealed under a peer-wide grant", func(id string) []byte { return fx.sealedEdit(id, c, gp, "x", fx.a) }},
	} {
		id := fx.newID()
		fx.refusedBoth(k.name, id, k.env(id), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
		if fx.countRows(id) != 0 {
			t.Fatalf("%s: stored", k.name)
		}
	}
	// Admitted, then its receipt under a's grant made to name b: refused at
	// dispatch (opened for a), nothing applied.
	e := fx.newID()
	fx.receive(fx.sealedEdit(e, c, fx.ga, "Altered.", fx.a), http.StatusAccepted)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbox_conversation_receipts r SET recipient_user_ref = $2
		 FROM federation_inbox i WHERE i.id = r.inbox_id AND i.activity_uri = $1`, e, fx.b.ref); err != nil {
		t.Fatal(err)
	}
	fx.mustDispatch(e, inbox.OutcomeRejected)
	if content, _, _ := fx.association(c, fx.ga); content != "Bound." {
		t.Fatalf("a's association after the altered edit: %q", content)
	}
	// Admitted, then its identity made to say it is the comment Create
	// itself: an identity is never read as another activity of the comment.
	k := fx.newID()
	fx.receive(fx.sealedEdit(k, c, fx.ga, "Wrong kind.", fx.a), http.StatusAccepted)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbox_conversation_identities d SET kind = 'comment'
		 FROM federation_inbox i WHERE i.id = d.inbox_id AND i.activity_uri = $1`, k); err != nil {
		t.Fatal(err)
	}
	fx.mustDispatch(k, inbox.OutcomeRejected)
	if content, _, _ := fx.association(c, fx.ga); content != "Bound." {
		t.Fatalf("a's association after the mislabelled edit: %q", content)
	}
}

// The receiver decides a follow-up under the grant's lock from its own
// receipt under exactly that grant: a retraction or an edit in clear, with
// no receipt naming the named grant's account, applies nothing under it,
// also when it reaches the receiver without the receipt stage.
func TestSealedNamedFollowUp_ApplyBindsTheExactReceipt(t *testing.T) {
	fx := newNamedFx(t)
	c := fx.twoGrantComment("Kept.")
	for _, typ := range []federation.ActivityType{federation.ActivityDelete, federation.ActivityUpdate} {
		raw := fx.plainFollowUp(typ, fx.newID(), c, fx.ga, map[federation.ActivityType]string{federation.ActivityUpdate: "Replaced."}[typ])
		env, err := federation.Unmarshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := fx.svc.ApplyCommentFollowUp(context.Background(), fx.peerID, env)
		if err != nil {
			t.Fatal(err)
		}
		if dec.Refused != federation.InboxStatusAudienceRefused {
			t.Fatalf("a %s in clear under a named grant: %+v", typ, dec)
		}
	}
	if content, deleted, _ := fx.association(c, fx.ga); deleted || content != "Kept." {
		t.Fatalf("a's association: %q deleted=%v", content, deleted)
	}
}

// Dependencies under exactly the follow-up's grant:
//   - a retraction before its comment, under a's live grant: recorded as
//     that grant's tombstone, and the comment, when it arrives, is stored
//     already retracted for a;
//   - an edit before its comment waits for it (awaiting_original) and
//     applies once the comment does;
//   - an edit under b's grant of a comment applied under a's only, while
//     b's own claim of it is pending, waits for that claim, and applies
//     once the claim step applies it; a's edit never stands in for it.
func TestSealedNamedFollowUp_EarlyAndLate(t *testing.T) {
	fx := newNamedFx(t)

	early := fx.newID()
	dEarly := fx.newID()
	fx.receive(fx.sealedDelete(dEarly, early, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(dEarly, inbox.OutcomeProcessed)
	if fx.tombstones(early) != 1 {
		t.Fatal("the early retraction recorded no tombstone")
	}
	fx.receive(fx.sealedComment(early, fx.ga, "Never shown.", fx.a, nil), http.StatusAccepted)
	fx.mustDispatch(early, inbox.OutcomeProcessed)
	fx.readsContents("a after the early retraction and the comment", fx.a.ref, fx.ga)

	late := fx.newID()
	e := fx.newID()
	fx.receive(fx.sealedEdit(e, late, fx.ga, "Edited later.", fx.a), http.StatusAccepted)
	fx.mustDispatch(e, inbox.OutcomeDeferred)
	if reason, on, _, _ := fx.wait(e); reason != "awaiting_original" || on != late {
		t.Fatalf("the edit before its comment: %q %q", reason, on)
	}
	fx.receive(fx.sealedComment(late, fx.ga, "Written first.", fx.a, nil), http.StatusAccepted)
	fx.mustDispatch(late, inbox.OutcomeProcessed)
	fx.mustDispatch(e, inbox.OutcomeProcessed)
	fx.readsContents("a after the comment and its edit", fx.a.ref, fx.ga, "Edited later.")

	c := fx.newID()
	fx.receive(fx.sealedComment(c, fx.ga, "Only a so far.", fx.a, nil), http.StatusAccepted)
	fx.mustDispatch(c, inbox.OutcomeProcessed)
	fx.receive(fx.sealedComment(c, fx.gb, "Only a so far.", fx.b, nil), http.StatusOK)
	eb := fx.newID()
	fx.receive(fx.sealedEdit(eb, c, fx.gb, "For b.", fx.b), http.StatusAccepted)
	fx.mustDispatch(eb, inbox.OutcomeDeferred)
	if reason, on, _, _ := fx.wait(eb); reason != "awaiting_original" || on != c {
		t.Fatalf("b's edit while b's claim of the comment is pending: %q %q", reason, on)
	}
	if content, _, _ := fx.association(c, fx.ga); content != "Only a so far." {
		t.Fatalf("a's association after b's waiting edit: %q", content)
	}
	fx.runClaims()
	fx.mustDispatch(eb, inbox.OutcomeProcessed)
	fx.readsContents("b after its claim and its edit", fx.b.ref, fx.gb, "For b.")
	if content, _, _ := fx.association(c, fx.ga); content != "Only a so far." {
		t.Fatalf("a's association after b's edit: %q", content)
	}
	if content, _, _ := fx.association(late, fx.ga); content != "Edited later." {
		t.Fatalf("a's edited comment: %q", content)
	}
}

// After a's named grant ends, a's retraction of a comment a's grant
// accepted is still taken and withdraws that association; a's edit is
// refused (an edit needs live access), as is an edit after b's grant
// expired. A retraction under an ended grant of a comment that grant never
// accepted records no tombstone: refused at receipt.
func TestSealedNamedFollowUp_EndedAndExpiredGrants(t *testing.T) {
	fx := newNamedFx(t)
	ctx := context.Background()
	c := fx.twoGrantComment("Before the end.")
	if _, err := fx.pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, fx.ga); err != nil {
		t.Fatal(err)
	}
	e := fx.newID()
	fx.refusedBoth("an edit under an ended grant", e, fx.sealedEdit(e, c, fx.ga, "Too late.", fx.a),
		http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
	d := fx.newID()
	fx.receive(fx.sealedDelete(d, c, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(d, inbox.OutcomeProcessed)
	if _, deleted, ok := fx.association(c, fx.ga); !ok || !deleted {
		t.Fatalf("a's association after a's retraction under the ended grant: deleted=%v (%v)", deleted, ok)
	}
	if content, deleted, _ := fx.association(c, fx.gb); deleted || content != "Before the end." {
		t.Fatalf("b's association: %q deleted=%v", content, deleted)
	}

	unknown, dUnknown := fx.newID(), fx.newID()
	fx.refusedBoth("an early retraction under an ended grant", dUnknown, fx.sealedDelete(dUnknown, unknown, fx.ga, fx.a),
		http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
	if fx.tombstones(unknown) != 0 {
		t.Fatal("an ended grant recorded a tombstone")
	}

	if _, err := fx.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = now() - interval '1 minute'
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, fx.gb); err != nil {
		t.Fatal(err)
	}
	eb := fx.newID()
	fx.refusedBoth("an edit under an expired grant", eb, fx.sealedEdit(eb, c, fx.gb, "Expired.", fx.b),
		http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
}

// Removing a's account removes a's grant, its receipt and the edit's
// first evidence, never the edit's logical identity: b's pending claim of
// the edit then applies through b's own receipt, and b's repeat stays a
// replay. The edit's first delivery can no longer be opened: the
// dispatcher's pass refuses it (decrypt_failed) without touching b's claim.
func TestSealedNamedFollowUp_FirstAccountRemoved(t *testing.T) {
	fx := newNamedFx(t)
	c := fx.twoGrantComment("Two readers.")
	e := fx.newID()
	fx.receive(fx.sealedEdit(e, c, fx.ga, "Still for b.", fx.a), http.StatusAccepted)
	envB := fx.sealedEdit(e, c, fx.gb, "Still for b.", fx.b)
	fx.receive(envB, http.StatusOK)
	digest, _, _ := fx.identity(e)
	if _, err := fx.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, fx.a.ref); err != nil {
		t.Fatal(err)
	}
	if got, first, ok := fx.identity(e); !ok || got != digest || first != fx.ga || fx.identityKind(e) != "comment_edit" {
		t.Fatalf("the edit's identity after a's account is removed: %q %q (%v)", got, first, ok)
	}
	if _, ok := fx.evidence(e); ok {
		t.Fatal("the edit's first evidence outlives its account")
	}
	fx.runClaims()
	if st, _, _ := fx.claim(e, fx.gb); st != "processed" {
		t.Fatalf("b's claim of the edit: %q", st)
	}
	fx.readsContents("b after the edit", fx.b.ref, fx.gb, "Still for b.")
	before := fx.stored(e)
	if res := fx.postBatch(envB); res[0].Status != "replayed" {
		t.Fatalf("b's repeat: %+v", res[0])
	}
	if fx.stored(e) != before {
		t.Fatal("b's repeat changed what is stored")
	}
	if row, _ := fx.storedRow(e); row.Status != "rejected" || row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusDecryptFailed) {
		t.Fatalf("the edit's first delivery after a's account is removed: %s %v", row.Status, row.RejectReason)
	}
	if st, _, _ := fx.claim(e, fx.gb); st != "processed" {
		t.Fatalf("b's claim after the first delivery is refused: %q", st)
	}
}

// A sealed edit stored without the authenticated receipt rows (stored
// before 00130, or by a receiver without the opener) is never read as a
// named follow-up: refused at dispatch, given no identity. A comment stored
// here in clear under a peer-wide grant is a conversation original (its
// receipt), so a sealed edit of it under a's named grant is a's named
// follow-up (C3): stored with its own identity and receipt, and refused at
// dispatch because a's grant never accepted that comment; neither a's grant
// nor the peer-wide association changes. (An owner-directed comment keeps
// its follow-ups' path: OwnerDirectedUnderTransientLookup.)
func TestSealedNamedFollowUp_OldRowsAndOtherComments(t *testing.T) {
	fx := newNamedFx(t)
	c := fx.twoGrantComment("Named.")
	old := fx.newID()
	fx.insertStored(old, federation.ActivityUpdate, fx.sealedEdit(old, c, fx.ga, "Old.", fx.a))
	fx.mustDispatch(old, inbox.OutcomeRejected)
	if fx.identityKind(old) != "" {
		t.Fatal("an old sealed edit was given an identity")
	}
	if content, _, _ := fx.association(c, fx.ga); content != "Named." {
		t.Fatalf("a's association after the old edit: %q", content)
	}

	gp := fx.peerWideGrant(fx.post, "comment")
	p := fx.newID()
	fx.receive(fx.comment(p, gp, fx.post), http.StatusAccepted)
	fx.mustDispatch(p, inbox.OutcomeProcessed)
	sealedOfPlain := fx.newID()
	rr := fx.postSingle(fx.sealedEdit(sealedOfPlain, p, fx.ga, "Not this path.", fx.a))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("a sealed edit of a comment in clear: %d %s", rr.Code, rr.Body.String())
	}
	if fx.identityKind(sealedOfPlain) != "comment_edit" || len(fx.receipts(sealedOfPlain)) != 1 {
		t.Fatalf("a sealed edit of a comment in clear: identity %q, %d receipts", fx.identityKind(sealedOfPlain), len(fx.receipts(sealedOfPlain)))
	}
	fx.mustDispatch(sealedOfPlain, inbox.OutcomeRejected)
	if _, _, ok := fx.association(p, fx.ga); ok {
		t.Fatal("a sealed edit gave a's grant an association of a comment it never accepted")
	}
	if content, deleted, ok := fx.association(p, gp); !ok || deleted || content != "Nice lighting." {
		t.Fatalf("the peer-wide association after the sealed edit: %q deleted=%v (%v)", content, deleted, ok)
	}
}

// An owner-directed (v1) edit or retraction of a comment, sealed to one
// account, carries no aa:audience; its clear shape (an Update or a Delete
// whose object is the comment's Create id on the actor's origin) is the
// same as a named follow-up's. With its Create stored here (not a named
// sealed comment), it is no candidate: no open runs at receipt, and under
// every temporary lookup failure it is stored sealed as received, with no
// receipt rows of this slice, exactly as before. With its Create not stored
// here, nothing in clear tells it from a named follow-up, so it is opened
// at receipt like one: a temporary key or account lookup failure stores
// nothing and answers 503 (both ingresses), the same answer as a named
// follow-up's, so the sender retries; once the open succeeds, the opened
// members (no aa:audience) send it on its existing path, stored sealed as
// received with no receipt rows of this slice.
func TestSealedNamedFollowUp_OwnerDirectedUnderTransientLookup(t *testing.T) {
	fx := newNamedFx(t)
	closed, err := pgxpool.NewWithConfig(context.Background(), fx.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	errLookup := errors.New("synthetic: lookup unavailable")
	failingUser := func(context.Context, string) (int64, error) { return 0, errLookup }
	failingSender := func(context.Context, string) ([]byte, int32, error) { return nil, 0, errLookup }
	isLookup := func(err error) bool { return errors.Is(err, errLookup) }
	failures := []struct {
		what string
		wire func()
	}{
		{"recipient key read", func() { fx.wire(sealedUserRef(fx.pool), fx.senderKey, nil, closed) }},
		{"account lookup", func() { fx.wire(failingUser, fx.senderKey, nil, fx.pool) }},
		{"temporary sender key lookup", func() { fx.wire(sealedUserRef(fx.pool), failingSender, isLookup, fx.pool) }},
	}
	healthy := func() { fx.wire(sealedUserRef(fx.pool), fx.senderKey, nil, fx.pool) }
	ownerEdit := func(id, create string) []byte {
		return fx.seal(federation.ActivityUpdate, id, fx.alice(), create, fx.at.Add(time.Minute),
			map[string]any{"object_type": "Note", "content": "Owner-directed edit."}, fx.a)
	}
	ownerDelete := func(id, create string) []byte {
		return fx.seal(federation.ActivityDelete, id, fx.alice(), create, fx.at.Add(2*time.Minute),
			map[string]any{"object_type": "Note"}, fx.a)
	}
	existingPath := func(what, id string, sent []byte) {
		t.Helper()
		fx.storedAsSent(id, sent)
		if _, ok := fx.evidence(id); ok || fx.identityKind(id) != "" || len(fx.receipts(id)) != 0 {
			t.Fatalf("%s: stored with receipt rows of this slice", what)
		}
	}

	// The known prior legacy Create: an owner-directed comment on a local
	// post, sealed to a, received under a failing opener (it is no
	// candidate either).
	known := fx.newID()
	for _, f := range failures {
		f.wire()
		if f.what == failures[0].what {
			fx.receive(fx.seal(federation.ActivityCreate, known, fx.alice(), shareLocal+"/posts/"+uuid.NewString(), fx.at,
				map[string]any{"object_type": "Note", "content": "Owner-directed."}, fx.a), http.StatusAccepted)
			if fx.identityKind(known) != "" || len(fx.receipts(known)) != 0 {
				t.Fatal("an owner-directed comment Create was given receipt rows of this slice")
			}
		}
		e, d := fx.newID(), fx.newID()
		edit := ownerEdit(e, known)
		if rr := fx.postSingle(edit); rr.Code != http.StatusAccepted {
			t.Fatalf("%s, known Create: an owner-directed edit: %d %s", f.what, rr.Code, rr.Body.String())
		}
		existingPath(f.what+", known Create, edit", e, edit)
		del := ownerDelete(d, known)
		if res := fx.postBatch(del); res[0].Status != "accepted" {
			t.Fatalf("%s, known Create: an owner-directed retraction in a batch: %+v", f.what, res)
		}
		existingPath(f.what+", known Create, retraction", d, del)
	}

	// The prior original absent here: opened at receipt like a named
	// follow-up, so a temporary failure stores nothing and answers 503.
	absent := fx.newID()
	e, d := fx.newID(), fx.newID()
	edit, del := ownerEdit(e, absent), ownerDelete(d, absent)
	named := fx.newID()
	namedEdit := fx.sealedEdit(named, absent, fx.ga, "Named, early.", fx.a)
	for _, f := range failures {
		f.wire()
		for _, c := range []struct {
			what string
			id   string
			env  []byte
		}{{"owner-directed edit", e, edit}, {"owner-directed retraction", d, del}, {"named edit", named, namedEdit}} {
			rr := fx.postSingle(c.env)
			if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
				t.Fatalf("%s, absent Create, %s: %d %q %s", f.what, c.what, rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
			}
			brr := httptest.NewRecorder()
			fx.handler.PostInboxBatch(brr, fx.newSignedBatchRequest(fx.envelopeOf(federation.ActivityLike, ""), c.env))
			if brr.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s, absent Create, %s in a batch: %d %s", f.what, c.what, brr.Code, brr.Body.String())
			}
			if n := fx.countRows(c.id); n != 0 {
				t.Fatalf("%s, absent Create, %s: a temporary failure stored %d rows", f.what, c.what, n)
			}
		}
	}

	// The retry once the lookups answer: the owner-directed follow-ups keep
	// their existing path; the named edit is admitted as one.
	healthy()
	fx.receive(edit, http.StatusAccepted)
	existingPath("absent Create, retried edit", e, edit)
	if res := fx.postBatch(del); res[0].Status != "accepted" {
		t.Fatalf("absent Create, retried retraction in a batch: %+v", res)
	}
	existingPath("absent Create, retried retraction", d, del)
	fx.receive(namedEdit, http.StatusAccepted)
	if fx.identityKind(named) != "comment_edit" || len(fx.receipts(named)) != 1 {
		t.Fatalf("absent Create, retried named edit: identity %q, %d receipts", fx.identityKind(named), len(fx.receipts(named)))
	}
}

// The mixed route: one comment first received in clear under a peer-wide
// grant of the post, then sealed to a under a's named grant (a's own
// authenticated claim). a's sealed edit and then retraction of it are a's
// named follow-ups although the stored Create has no sealed identity (its
// conversation receipt makes it a conversation original): each is stored
// with its own identity and receipt under a's grant and applies to a's
// association only, while the peer-wide record keeps its own view until
// that grant's own delivery of the same follow-up arrives in clear (a
// claim of the stored sealed follow-up through its identity).
func TestSealedNamedFollowUp_MixedPeerWideFirst(t *testing.T) {
	fx := newNamedFx(t)
	gp := fx.peerWideGrant(fx.post, "comment")
	viewer := fx.recipient()
	c, text := fx.newID(), "Said in clear first."
	fx.receive(fx.plainFollowUp(federation.ActivityCreate, c, fx.post, gp, text), http.StatusAccepted)
	fx.mustDispatch(c, inbox.OutcomeProcessed)
	fx.receive(fx.sealedComment(c, fx.ga, text, fx.a, nil), http.StatusOK)
	fx.runClaims()
	if st, _, ok := fx.claim(c, fx.ga); !ok || st != "processed" {
		t.Fatalf("a's claim of the comment: %q (%v)", st, ok)
	}
	if rs := fx.receipts(c); len(rs) != 2 || rs[gp].recipient != nil || rs[fx.ga].recipient == nil || *rs[fx.ga].recipient != fx.a.ref {
		t.Fatalf("the comment's receipts: %+v", rs)
	}
	if fx.identityKind(c) != "" {
		t.Fatal("the comment received in clear first was given a sealed identity")
	}
	fx.readsContents("a after the comment", fx.a.ref, fx.ga, text)
	fx.readsContents("the peer-wide record after the comment", viewer.ref, gp, text)

	e := fx.newID()
	fx.receive(fx.sealedEdit(e, c, fx.ga, "Edited.", fx.a), http.StatusAccepted)
	if k := fx.identityKind(e); k != "comment_edit" {
		t.Fatalf("a's edit's identity kind: %q", k)
	}
	if rs := fx.receipts(e); len(rs) != 1 || rs[fx.ga].recipient == nil || *rs[fx.ga].recipient != fx.a.ref {
		t.Fatalf("a's edit's receipts: %+v", rs)
	}
	fx.mustDispatch(e, inbox.OutcomeProcessed)
	fx.readsContents("a after a's edit", fx.a.ref, fx.ga, "Edited.")
	fx.readsContents("the peer-wide record before its own edit", viewer.ref, gp, text)
	fx.receive(fx.plainFollowUp(federation.ActivityUpdate, e, c, gp, "Edited."), http.StatusOK)
	fx.runClaims()
	if st, _, ok := fx.claim(e, gp); !ok || st != "processed" {
		t.Fatalf("the peer-wide claim of the edit: %q (%v)", st, ok)
	}
	fx.readsContents("the peer-wide record after its own edit", viewer.ref, gp, "Edited.")

	d := fx.newID()
	fx.receive(fx.sealedDelete(d, c, fx.ga, fx.a), http.StatusAccepted)
	if k := fx.identityKind(d); k != "comment_retraction" {
		t.Fatalf("a's retraction's identity kind: %q", k)
	}
	fx.mustDispatch(d, inbox.OutcomeProcessed)
	if _, deleted, ok := fx.association(c, fx.ga); !ok || !deleted {
		t.Fatalf("a's association after a's retraction: deleted=%v (%v)", deleted, ok)
	}
	fx.readsContents("a after a's retraction", fx.a.ref, fx.ga)
	fx.readsContents("the peer-wide record before its own retraction", viewer.ref, gp, "Edited.")
	fx.receive(fx.plainFollowUp(federation.ActivityDelete, d, c, gp, ""), http.StatusOK)
	fx.runClaims()
	if st, _, ok := fx.claim(d, gp); !ok || st != "processed" {
		t.Fatalf("the peer-wide claim of the retraction: %q (%v)", st, ok)
	}
	fx.readsContents("the peer-wide record after its own retraction", viewer.ref, gp)
}
