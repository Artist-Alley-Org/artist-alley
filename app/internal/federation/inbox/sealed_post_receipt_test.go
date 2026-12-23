// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 prerequisite, spec v1 §16.8: a sealed (per-recipient encrypted)
// aa:Share of a post, revision of a post and retraction of a post, end to
// end on the real test database: signed receipt through the production
// PostInbox and PostInboxBatch with the receipt opener wired, the receipt
// evidence (federation_inbox_sealed_post_evidence), and the production
// dispatcher with the production conversation receiver. Skips without
// AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// sealedRecipient is a local account with a current v1 encryption key:
// its ref and its canonical actor URI under shareLocal.
type sealedRecipient struct {
	ref int64
	uri string
}

// sealedFx is the revision fixture with the receipt opener wired on the
// handler and the decrypt hooks on the dispatcher: a local recipient with a
// key, and a sender encryption key for the peer's actors.
type sealedFx struct {
	*revisionFx
	to         sealedRecipient
	senderPub  []byte
	senderPriv []byte
}

// sealedUserRef is the exact username resolver (production
// recipientUserRefFor), safe to call from concurrent requests.
func sealedUserRef(pool *pgxpool.Pool) inbox.RecipientUserRefFunc {
	return func(ctx context.Context, username string) (int64, error) {
		var ref int64
		err := pool.QueryRow(ctx, `SELECT ref FROM "user" WHERE username = $1`, username).Scan(&ref)
		return ref, err
	}
}

func newSealedFx(t *testing.T) *sealedFx {
	t.Helper()
	fx := &sealedFx{revisionFx: newRevisionFx(t)}
	fx.to = fx.recipient()
	fx.senderPub, fx.senderPriv = mintSenderKeypair(t)
	fx.wire(sealedUserRef(fx.pool), fx.senderKey, nil, fx.pool)
	fx.d.SetRawPool(fx.pool)
	fx.d.SetSenderEncKey(fx.senderKey)
	fx.d.SetRecipientUserRef(sealedUserRef(fx.pool))
	return fx
}

// wire sets the handler's receipt opener.
func (fx *sealedFx) wire(user inbox.RecipientUserRefFunc, sender inbox.SenderEncKeyFunc, temporary func(error) bool, raw *pgxpool.Pool) {
	fx.handler.SetSealedPostOpener(user, sender, temporary, raw, func(context.Context) string { return shareLocal })
}

func (fx *sealedFx) senderKey(_ context.Context, actor string) ([]byte, int32, error) {
	if actor != fx.alice() && actor != fx.bob() {
		return nil, 0, errors.New("synthetic: unknown sender")
	}
	return fx.senderPub, 1, nil
}

// recipient creates a local account with a current v1 key.
func (fx *sealedFx) recipient() sealedRecipient {
	fx.t.Helper()
	ctx := context.Background()
	ref := fixtureUser(fx.t, ctx, fx.pool)
	seedUserKey(fx.t, ctx, fx.pool, ref, 1, true, time.Time{})
	var username string
	if err := fx.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, ref).Scan(&username); err != nil {
		fx.t.Fatal(err)
	}
	return sealedRecipient{ref: ref, uri: shareLocal + "/users/" + username}
}

// seal is a signed envelope of typ by actor about object, published at,
// whose members are sealed to to's v1 key under its canonical key id.
func (fx *sealedFx) seal(typ federation.ActivityType, id, actor, object string, at time.Time, members map[string]any, to sealedRecipient) []byte {
	fx.t.Helper()
	plaintext, err := json.Marshal(members)
	if err != nil {
		fx.t.Fatal(err)
	}
	nonce, ct, err := federation.EncryptActivityPayload(plaintext, fx.senderPriv, fetchUserPubByVersion(fx.t, fx.pool, to.ref, 1))
	if err != nil {
		fx.t.Fatal(err)
	}
	env := &federation.Envelope{
		Context: federation.ContextV1, Type: typ, ID: id, Actor: actor, Object: object, Published: at.UTC(),
		Signature: &federation.Signature{Type: federation.SignatureAlgEd25519, PublicKey: actor + "#main-key", Value: "AAAAAAAAAAAA"},
		Encryption: &federation.EncryptionBlock{
			Algorithm: federation.EncryptionAlgNaClBoxV1, SenderKeyID: actor + "#encryption-key", SenderKeyVersion: 1,
			RecipientKeyID: to.uri + "#encryption-key", RecipientKeyVersion: 1,
			Nonce: federation.Base64Bytes(nonce), Ciphertext: federation.Base64Bytes(ct),
		},
	}
	b, err := env.Marshal()
	if err != nil {
		fx.t.Fatal(err)
	}
	return fx.signEnvelope(b)
}

// sealedShare is a sealed aa:Share of post at scope, carrying snap when it
// is not nil, naming targetUser when it is not "".
func (fx *sealedFx) sealedShare(id, post, scope string, snap map[string]any, targetUser string, to sealedRecipient) []byte {
	m := map[string]any{"object_kind": "post", "target_peer": shareLocal, "scope": scope}
	if snap != nil {
		m[federation.MemberPost] = snap
	}
	if targetUser != "" {
		m[federation.MemberTargetUser] = targetUser
	}
	return fx.seal(federation.ActivityAAShare, id, fx.alice(), post, time.Now(), m, to)
}

func (fx *sealedFx) sealedRevision(id, audience, post string, at time.Time, snap map[string]any, to sealedRecipient) []byte {
	return fx.seal(federation.ActivityUpdate, id, fx.alice(), post, at,
		map[string]any{federation.MemberPost: snap, federation.MemberAudience: audience}, to)
}

func (fx *sealedFx) sealedRetraction(id, audience, post, actor string, at time.Time, to sealedRecipient) []byte {
	return fx.seal(federation.ActivityDelete, id, actor, post, at, map[string]any{federation.MemberAudience: audience}, to)
}

// evidenceRow is the receipt evidence of one inbox row.
type evidenceRow struct {
	kind, digest              string
	audience                  *string
	recipient                 int64
	hasSnapshot               *bool
	author, scope, targetUser *string
}

// evidence is activity's receipt evidence, ok false when there is none.
func (fx *sealedFx) evidence(activity string) (evidenceRow, bool) {
	fx.t.Helper()
	var e evidenceRow
	err := fx.pool.QueryRow(context.Background(), `SELECT e.kind, e.logical_digest, e.audience_activity_uri, e.recipient_user_ref,
		        e.share_has_snapshot, e.snapshot_author_uri, e.share_scope, e.share_target_user_uri
		 FROM federation_inbox_sealed_post_evidence e JOIN federation_inbox i ON i.id = e.inbox_id
		 WHERE i.activity_uri = $1`, activity).Scan(&e.kind, &e.digest, &e.audience, &e.recipient,
		&e.hasSnapshot, &e.author, &e.scope, &e.targetUser)
	return e, err == nil
}

// storedAsSent wants activity's stored envelope to be exactly the sealed
// envelope sent: still sealed, no member copied out of the ciphertext.
func (fx *sealedFx) storedAsSent(activity string, sent []byte) {
	fx.t.Helper()
	row, ok := fx.storedRow(activity)
	if !ok {
		fx.t.Fatalf("no inbox row for %s", activity)
	}
	var got, want map[string]any
	if err := json.Unmarshal(row.EnvelopeJson, &got); err != nil {
		fx.t.Fatal(err)
	}
	if err := json.Unmarshal(sent, &want); err != nil {
		fx.t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		fx.t.Fatalf("%s: the stored envelope differs from the sealed envelope sent", activity)
	}
	for _, k := range []string{federation.MemberPost, federation.MemberAudience, federation.MemberScope} {
		if _, ok := got[k]; ok {
			fx.t.Fatalf("%s: the stored envelope carries %s in clear", activity, k)
		}
	}
}

// insertStored stores env as a pending inbox row without any receipt
// evidence: a sealed row stored before this receipt stage, or by a
// receiver without the opener.
func (fx *sealedFx) insertStored(activity string, typ federation.ActivityType, env []byte) {
	fx.t.Helper()
	if _, err := fx.q.InsertInbox(context.Background(), inbox.InsertInboxParams{
		ActivityUri: activity, PeerID: pgtype.UUID{Bytes: fx.peerID, Valid: true}, ActorUri: fx.alice(),
		ActivityType: string(typ), EnvelopeJson: env, HttpSigKey: fx.peerKeyID,
	}); err != nil {
		fx.t.Fatal(err)
	}
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// A sealed bootstrap, revisions and a retraction are opened and admitted
// at receipt by both ingresses, stored still sealed with their typed
// evidence, and applied by the dispatcher; an identical sealed repeat is a
// replay with its evidence unchanged, and a repeat with other content,
// sealed to another account, or sent in clear is refused.
func TestSealedPostReceipt_BootstrapRevisionRetraction_BothIngresses(t *testing.T) {
	fx := newSealedFx(t)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	share := fx.sealedShare(grant, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to)
	fx.receive(share, http.StatusAccepted)
	fx.storedAsSent(grant, share)
	ev, ok := fx.evidence(grant)
	if !ok || ev.kind != "share" || !hex64.MatchString(ev.digest) || ev.audience != nil || ev.recipient != fx.to.ref ||
		ev.hasSnapshot == nil || !*ev.hasSnapshot || ev.author == nil || *ev.author != fx.alice() ||
		ev.scope == nil || *ev.scope != "view" || ev.targetUser != nil {
		t.Fatalf("share evidence %+v (%v)", ev, ok)
	}
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	id, _, ok := fx.record(grant)
	if !ok {
		t.Fatal("the sealed bootstrap stored no record")
	}
	fx.shows("sealed bootstrap", grant, id, "Harbour")
	if row, _ := fx.storedRow(grant); !row.WasEncrypted {
		t.Fatal("the processed sealed bootstrap is not marked was_encrypted")
	}

	r1ID := fx.newID()
	r1 := fx.sealedRevision(r1ID, grant, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "r1"), fx.to)
	if res := fx.postBatch(r1); res[0].ActivityURI != r1ID || res[0].Status != "accepted" {
		t.Fatalf("batch sealed revision: %+v", res[0])
	}
	fx.storedAsSent(r1ID, r1)
	if ev, ok := fx.evidence(r1ID); !ok || ev.kind != "revision" || ev.audience == nil || *ev.audience != grant ||
		ev.recipient != fx.to.ref || ev.hasSnapshot != nil || ev.author != nil || ev.scope != nil {
		t.Fatalf("revision evidence %+v (%v)", ev, ok)
	}
	fx.mustDispatch(r1ID, inbox.OutcomeProcessed)
	fx.shows("batch sealed revision", grant, id, "r1")

	r2ID := fx.newID()
	r2At := base.Add(2 * time.Second)
	r2 := fx.sealedRevision(r2ID, grant, post, r2At, fx.snap(post, fx.alice(), r2At, "r2"), fx.to)
	fx.receive(r2, http.StatusAccepted)
	fx.mustDispatch(r2ID, inbox.OutcomeProcessed)
	fx.shows("singleton sealed revision", grant, id, "r2")
	first, _ := fx.evidence(r2ID)

	// The same delivery sealed again (a fresh nonce, the same logical
	// content and recipient): a replay by either ingress, stored once, its
	// evidence unchanged.
	fx.receive(fx.sealedRevision(r2ID, grant, post, r2At, fx.snap(post, fx.alice(), r2At, "r2"), fx.to), http.StatusOK)
	if res := fx.postBatch(r2); res[0].Status != "replayed" {
		t.Fatalf("batch sealed replay: %+v", res[0])
	}
	if n := fx.countRows(r2ID); n != 1 {
		t.Fatalf("%d inbox rows for one sealed revision", n)
	}
	if again, _ := fx.evidence(r2ID); !reflect.DeepEqual(again, first) {
		t.Fatalf("a replay changed the evidence: %+v -> %+v", first, again)
	}
	fx.storedAsSent(r2ID, r2)

	refused := func(what string, env []byte, reason federation.InboxStatus, code int) {
		t.Helper()
		rr := fx.postSingle(env)
		if rr.Code != code {
			t.Fatalf("%s: %d %s; want %d", what, rr.Code, rr.Body.String(), code)
		}
		assertReasonInBody(t, rr.Body.Bytes(), reason)
		if res := fx.postBatch(env); res[0].Status != "rejected" || res[0].Reason != string(reason) {
			t.Fatalf("batch %s: %+v", what, res[0])
		}
		if again, _ := fx.evidence(r2ID); !reflect.DeepEqual(again, first) {
			t.Fatalf("%s changed the evidence", what)
		}
	}
	refused("a sealed repeat with other content",
		fx.sealedRevision(r2ID, grant, post, r2At, fx.snap(post, fx.alice(), r2At, "altered"), fx.to),
		federation.InboxStatusConversationInvalid, http.StatusBadRequest)
	other := fx.recipient()
	refused("the same delivery sealed to another account",
		fx.sealedRevision(r2ID, grant, post, r2At, fx.snap(post, fx.alice(), r2At, "r2"), other),
		federation.InboxStatusConversationInvalid, http.StatusBadRequest)
	refused("the same delivery in clear",
		fx.revision(r2ID, grant, post, r2At, fx.snap(post, fx.alice(), r2At, "r2"), nil),
		federation.InboxStatusConversationInvalid, http.StatusBadRequest)
	fx.shows("after refused repeats", grant, id, "r2")

	del := fx.newID()
	retraction := fx.sealedRetraction(del, grant, post, fx.alice(), base.Add(3*time.Second), fx.to)
	fx.receive(retraction, http.StatusAccepted)
	fx.storedAsSent(del, retraction)
	if ev, ok := fx.evidence(del); !ok || ev.kind != "retraction" || ev.audience == nil || *ev.audience != grant || ev.recipient != fx.to.ref {
		t.Fatalf("retraction evidence %+v (%v)", ev, ok)
	}
	fx.mustDispatch(del, inbox.OutcomeProcessed)
	if by, ok := fx.retractedBy(grant); !ok || by != del {
		t.Fatalf("retracted by %q (%v); want %s", by, ok, del)
	}
}

// Concurrent first deliveries of one sealed revision: exactly one row and
// one evidence row, every answer a receipt or a replay.
func TestSealedPostReceipt_ConcurrentRepeatsStoreOnce(t *testing.T) {
	fx := newSealedFx(t)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.sealedShare(grant, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	rID := fx.newID()
	envs := make([][]byte, 6)
	for i := range envs {
		envs[i] = fx.sealedRevision(rID, grant, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "r"), fx.to)
	}
	var wg sync.WaitGroup
	codes := make([]int, len(envs))
	for i := range envs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rr := httptest.NewRecorder()
			fx.handler.PostInbox(rr, fx.newSignedRequest(envs[i]))
			codes[i] = rr.Code
		}(i)
	}
	wg.Wait()
	accepted := 0
	for _, c := range codes {
		switch c {
		case http.StatusAccepted:
			accepted++
		case http.StatusOK:
		default:
			t.Fatalf("concurrent sealed deliveries answered %v", codes)
		}
	}
	if accepted != 1 {
		t.Fatalf("concurrent sealed deliveries answered %v; want exactly one 202", codes)
	}
	var rows, evidence int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*), count(e.inbox_id) FROM federation_inbox i
		 LEFT JOIN federation_inbox_sealed_post_evidence e ON e.inbox_id = i.id WHERE i.activity_uri = $1`, rID).Scan(&rows, &evidence); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || evidence != 1 {
		t.Fatalf("%d rows, %d evidence rows; want 1 and 1", rows, evidence)
	}
}

// The recipient binding: a sealed share naming another account than the
// one it is sealed to is refused; a sealed revision under a pending named
// share is admitted only when sealed to that share's account; and at
// dispatch a sealed revision whose grant became bound to another account
// than the one it was opened for is refused, nothing applied.
func TestSealedPostReceipt_RecipientAndGrantBinding(t *testing.T) {
	fx := newSealedFx(t)
	other := fx.recipient()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	post, mismatched := fx.newPost(), fx.newID()
	env := fx.sealedShare(mismatched, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), other.uri, fx.to)
	rr := fx.postSingle(env)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("share naming another account: %d %s", rr.Code, rr.Body.String())
	}
	assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusAudienceRefused)
	if res := fx.postBatch(env); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusAudienceRefused) {
		t.Fatalf("batch share naming another account: %+v", res[0])
	}
	if n := fx.countRows(mismatched); n != 0 {
		t.Fatalf("a refused sealed share stored %d rows", n)
	}

	// A pending share named to other, sealed to other: admitted, not
	// dispatched. A revision under it is admitted sealed to other only.
	named := fx.newID()
	fx.receive(fx.sealedShare(named, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), other.uri, other), http.StatusAccepted)
	if ev, ok := fx.evidence(named); !ok || ev.targetUser == nil || *ev.targetUser != other.uri || ev.recipient != other.ref {
		t.Fatalf("named share evidence %+v (%v)", ev, ok)
	}
	wrong := fx.newID()
	env = fx.sealedRevision(wrong, named, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "r"), fx.to)
	rr = fx.postSingle(env)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("revision under a pending share named to another account: %d %s", rr.Code, rr.Body.String())
	}
	assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusAudienceRefused)
	if res := fx.postBatch(env); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusAudienceRefused) {
		t.Fatalf("batch revision under a pending share named to another account: %+v", res[0])
	}
	right := fx.newID()
	fx.receive(fx.sealedRevision(right, named, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "r"), other), http.StatusAccepted)

	// A peer-wide grant, applied; a revision admitted and stored for fx.to;
	// then the grant is found bound to another account at dispatch.
	post2, grant := fx.newPost(), fx.newID()
	fx.receive(fx.sealedShare(grant, post2, "view", fx.snap(post2, fx.alice(), base, "Bay"), "", fx.to), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	id, _, _ := fx.record(grant)
	rev := fx.newID()
	fx.receive(fx.sealedRevision(rev, grant, post2, base.Add(time.Second), fx.snap(post2, fx.alice(), base.Add(time.Second), "rebound"), fx.to), http.StatusAccepted)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbound_grants SET target_user_uri = $3, recipient_user_ref = $4
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant, other.uri, other.ref); err != nil {
		t.Fatal(err)
	}
	fx.rejectedWith(rev, federation.InboxStatusConversationInvalid)
	if row, _ := fx.storedRow(rev); !strings.Contains(row.LastError, "matching evidence") {
		t.Fatalf("refused with %v", row.LastError)
	}
	if _, title, _ := fx.record(grant); title != "Bay" {
		t.Fatalf("a refused sealed revision changed the record to %q (%s)", title, id)
	}
}

// Sealed rows stored without receipt evidence (before this stage, or by a
// receiver without the opener) keep the existing refusals: a sealed
// revision or retraction is refused at dispatch; a sealed bootstrap applies
// its grant and stores no snapshot; a sealed conversation Like is refused.
func TestSealedPostReceipt_RowsWithoutEvidenceAndOtherSealedKinds(t *testing.T) {
	fx := newSealedFx(t)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.sealedShare(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	id, _, _ := fx.record(grant)

	old := fx.newID()
	fx.insertStored(old, federation.ActivityUpdate,
		fx.sealedRevision(old, grant, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "old"), fx.to))
	fx.rejectedWith(old, federation.InboxStatusConversationInvalid)
	oldDel := fx.newID()
	fx.insertStored(oldDel, federation.ActivityDelete, fx.sealedRetraction(oldDel, grant, post, fx.alice(), base.Add(2*time.Second), fx.to))
	fx.rejectedWith(oldDel, federation.InboxStatusConversationInvalid)
	fx.shows("after sealed rows without evidence", grant, id, "Harbour")

	like := fx.newID()
	fx.insertStored(like, federation.ActivityLike, fx.seal(federation.ActivityLike, like, fx.alice(), post, base,
		map[string]any{federation.MemberAudience: grant}, fx.to))
	fx.rejectedWith(like, federation.InboxStatusConversationInvalid)
	// #1608 (00131): a sealed Like stored without its logical identity is
	// never read as a named Like.
	if row, _ := fx.storedRow(like); !strings.Contains(row.LastError, "a named sealed delivery is applied only with the matching identity") {
		t.Fatalf("sealed Like refused with %v", row.LastError)
	}

	post2, bootstrap := fx.newPost(), fx.newID()
	fx.insertStored(bootstrap, federation.ActivityAAShare, fx.sealedShare(bootstrap, post2, "view", fx.snap(post2, fx.alice(), base, "Unproven"), "", fx.to))
	fx.mustDispatch(bootstrap, inbox.OutcomeProcessed)
	var state string
	if err := fx.pool.QueryRow(context.Background(), `SELECT state FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`,
		fx.peerID, bootstrap).Scan(&state); err != nil || state != "live" {
		t.Fatalf("the grant of a sealed bootstrap without evidence: %q %v", state, err)
	}
	if _, _, ok := fx.record(bootstrap); ok {
		t.Fatal("a sealed bootstrap without evidence stored a snapshot")
	}
}

// Sealed envelopes that are not post records keep their path: a sealed
// Delete of a post without aa:audience and a sealed Update of an asset are
// stored with no evidence.
func TestSealedPostReceipt_OtherSealedEnvelopesUnchanged(t *testing.T) {
	fx := newSealedFx(t)
	del := fx.newID()
	fx.receive(fx.seal(federation.ActivityDelete, del, fx.alice(), fx.newPost(), time.Now(), map[string]any{}, fx.to), http.StatusAccepted)
	upd := fx.newID()
	asset := fx.peerURL + "/assets/" + uuid.NewString()
	if res := fx.postBatch(fx.seal(federation.ActivityUpdate, upd, fx.alice(), asset, time.Now(), map[string]any{"object_type": "asset"}, fx.to)); res[0].Status != "accepted" {
		t.Fatalf("batch sealed asset Update: %+v", res[0])
	}
	for _, a := range []string{del, upd} {
		if _, ok := fx.evidence(a); ok {
			t.Fatalf("%s stored receipt evidence", a)
		}
		if n := fx.countRows(a); n != 1 {
			t.Fatalf("%s stored %d rows", a, n)
		}
	}
}

// A sealed retraction under a pending sealed share is admitted against the
// share's evidence (its known author and route) and recorded as a
// tombstone; one signed by another actor than the snapshot's author is
// refused at receipt.
func TestSealedPostReceipt_PendingSealedShareRetraction(t *testing.T) {
	fx := newSealedFx(t)
	fx.trustBob()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.sealedShare(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to), http.StatusAccepted)

	byBob := fx.newID()
	env := fx.sealedRetraction(byBob, grant, post, fx.bob(), base.Add(time.Minute), fx.to)
	rr := fx.postSingle(env)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("retraction by another actor: %d %s", rr.Code, rr.Body.String())
	}
	assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusConversationInvalid)

	del := fx.newID()
	fx.receive(fx.sealedRetraction(del, grant, post, fx.alice(), base.Add(2*time.Minute), fx.to), http.StatusAccepted)
	fx.mustDispatch(del, inbox.OutcomeProcessed)
	if n := fx.postTombstones(grant); n != 1 {
		t.Fatalf("%d tombstones; want 1", n)
	}
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	if by, ok := fx.retractedBy(grant); !ok || by != del {
		t.Fatalf("the bootstrap after the retraction: retracted by %q (%v)", by, ok)
	}
}

// A temporary failure to open a sealed post record stores nothing: the
// recipient key read, the account lookup failing other than with no such
// account, or a sender key lookup the wiring calls temporary. The
// singleton answers 503 with Retry-After and the batch is a whole-batch
// 503, so the sender retries; once the keys are readable it is admitted.
// A definite sender key miss keeps the existing path (stored, no
// evidence). A batch mixes sealed results per envelope.
func TestSealedPostReceipt_TransientOpenAndBatchResults(t *testing.T) {
	fx := newSealedFx(t)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	closed, err := pgxpool.NewWithConfig(context.Background(), fx.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	errLookup := errors.New("synthetic: lookup unavailable")
	failingUser := func(context.Context, string) (int64, error) { return 0, errLookup }
	failingSender := func(context.Context, string) ([]byte, int32, error) { return nil, 0, errLookup }
	isLookup := func(err error) bool { return errors.Is(err, errLookup) }

	post, grant := fx.newPost(), fx.newID()
	share := fx.sealedShare(grant, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to)
	for _, c := range []struct {
		what string
		wire func()
	}{
		{"recipient key read", func() { fx.wire(sealedUserRef(fx.pool), fx.senderKey, nil, closed) }},
		{"account lookup", func() { fx.wire(failingUser, fx.senderKey, nil, fx.pool) }},
		{"temporary sender key lookup", func() { fx.wire(sealedUserRef(fx.pool), failingSender, isLookup, fx.pool) }},
	} {
		c.wire()
		rr := fx.postSingle(share)
		if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
			t.Fatalf("%s: %d %q %s", c.what, rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
		}
		brr := httptest.NewRecorder()
		fx.handler.PostInboxBatch(brr, fx.newSignedBatchRequest(fx.envelopeOf(federation.ActivityLike, ""), share))
		if brr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s in a batch: %d %s", c.what, brr.Code, brr.Body.String())
		}
		if n := fx.countRows(grant); n != 0 {
			t.Fatalf("%s: a temporary failure stored %d rows", c.what, n)
		}
	}

	// A definite sender key miss: stored as before, with no evidence.
	fx.wire(sealedUserRef(fx.pool), failingSender, func(error) bool { return false }, fx.pool)
	missGrant := fx.newID()
	fx.receive(fx.sealedShare(missGrant, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to), http.StatusAccepted)
	if _, ok := fx.evidence(missGrant); ok {
		t.Fatal("a share whose sender key is definitely missing stored evidence")
	}

	fx.wire(sealedUserRef(fx.pool), fx.senderKey, nil, fx.pool)
	stray := fx.newID()
	res := fx.postBatch(share,
		fx.sealedRevision(stray, fx.newID(), post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "r"), fx.to))
	if res[0].Status != "accepted" || res[1].Status != "rejected" || res[1].Reason != string(federation.InboxStatusAudienceRefused) {
		t.Fatalf("mixed sealed batch: %+v", res)
	}
	if _, ok := fx.evidence(grant); !ok {
		t.Fatal("the retried share stored no evidence")
	}
	if n := fx.countRows(stray); n != 0 {
		t.Fatalf("a refused sealed revision stored %d rows", n)
	}
}

// grantState is the stored grant of grant: "state|end_reason", "" when
// there is none.
func (fx *sealedFx) grantState(grant string) string {
	fx.t.Helper()
	var state string
	var reason *string
	if err := fx.pool.QueryRow(context.Background(), `SELECT state, end_reason FROM federation_inbound_grants
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant).Scan(&state, &reason); err != nil {
		return ""
	}
	if reason == nil {
		return state + "|"
	}
	return state + "|" + *reason
}

// An identical repeat of an admitted sealed revision is a replay by both
// ingresses after its grant ended through the ordinary lifecycle (an
// aa:Unshare revoking it; a successor aa:Share at another scope superseding
// it), although a first delivery under that grant is now refused; a
// conflicting repeat, or the same one sealed to another account, is still
// refused, and the stored row and its evidence never change.
func TestSealedPostReceipt_AdmittedRepeatAfterGrantLifecycle(t *testing.T) {
	fx := newSealedFx(t)
	other := fx.recipient()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	admitted := func(scope string) (post, grant, rev string, at time.Time) {
		t.Helper()
		post, grant = fx.newPost(), fx.newID()
		fx.receive(fx.sealedShare(grant, post, scope, fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to), http.StatusAccepted)
		fx.mustDispatch(grant, inbox.OutcomeProcessed)
		rev, at = fx.newID(), base.Add(time.Second)
		fx.receive(fx.sealedRevision(rev, grant, post, at, fx.snap(post, fx.alice(), at, "r"), fx.to), http.StatusAccepted)
		fx.mustDispatch(rev, inbox.OutcomeProcessed)
		return post, grant, rev, at
	}
	repeats := func(what, post, grant, rev string, at time.Time) {
		t.Helper()
		first, ok := fx.evidence(rev)
		if !ok {
			t.Fatalf("%s: no evidence for %s", what, rev)
		}
		// A first delivery under the ended grant is refused.
		fresh := fx.sealedRevision(fx.newID(), grant, post, at.Add(time.Second), fx.snap(post, fx.alice(), at.Add(time.Second), "late"), fx.to)
		if rr := fx.postSingle(fresh); rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: a first revision under the ended grant: %d %s", what, rr.Code, rr.Body.String())
		}
		fx.receive(fx.sealedRevision(rev, grant, post, at, fx.snap(post, fx.alice(), at, "r"), fx.to), http.StatusOK)
		if res := fx.postBatch(fx.sealedRevision(rev, grant, post, at, fx.snap(post, fx.alice(), at, "r"), fx.to)); res[0].Status != "replayed" {
			t.Fatalf("%s: batch identical repeat: %+v", what, res[0])
		}
		for _, c := range []struct {
			name string
			env  []byte
		}{
			{"other content", fx.sealedRevision(rev, grant, post, at, fx.snap(post, fx.alice(), at, "altered"), fx.to)},
			{"another account", fx.sealedRevision(rev, grant, post, at, fx.snap(post, fx.alice(), at, "r"), other)},
		} {
			rr := fx.postSingle(c.env)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("%s: repeat with %s: %d %s", what, c.name, rr.Code, rr.Body.String())
			}
			assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusConversationInvalid)
			if res := fx.postBatch(c.env); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusConversationInvalid) {
				t.Fatalf("%s: batch repeat with %s: %+v", what, c.name, res[0])
			}
		}
		if n := fx.countRows(rev); n != 1 {
			t.Fatalf("%s: %d rows", what, n)
		}
		if again, _ := fx.evidence(rev); !reflect.DeepEqual(again, first) {
			t.Fatalf("%s: the evidence changed: %+v -> %+v", what, first, again)
		}
	}

	// Revoked by an aa:Unshare.
	post, grant, rev, at := admitted("view")
	unshare := fx.newID()
	fx.receive(fx.shareEnvelope(federation.ActivityAAUnshare, unshare, post,
		map[string]any{"object_kind": "post", "target_peer": shareLocal, federation.MemberRevokes: grant}), http.StatusAccepted)
	fx.mustDispatch(unshare, inbox.OutcomeProcessed)
	if s := fx.grantState(grant); s != "ended|revoked" {
		t.Fatalf("after the aa:Unshare the grant is %q", s)
	}
	repeats("revoked", post, grant, rev, at)

	// Superseded by a successor at another scope.
	post2, grant2, rev2, at2 := admitted("comment")
	successor := fx.newID()
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, successor, post2,
		map[string]any{"object_kind": "post", "target_peer": shareLocal, "scope": "view", federation.MemberSupersedes: grant2}), http.StatusAccepted)
	fx.mustDispatch(successor, inbox.OutcomeProcessed)
	if s := fx.grantState(grant2); s != "ended|superseded" {
		t.Fatalf("after the successor the grant is %q", s)
	}
	repeats("superseded", post2, grant2, rev2, at2)
}

// A sealed post record under a pending aa:Share is admitted only when that
// share's recipient is established: a peer-wide sealed aa:Share with its
// receipt evidence, or a peer-wide aa:Share in clear. Under a pending
// sealed aa:Share without receipt evidence a sealed revision or retraction
// is refused with the generic audience refusal by both ingresses, and
// nothing is stored.
func TestSealedPostReceipt_PendingShareRecipientEvidence(t *testing.T) {
	fx := newSealedFx(t)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	post, unproven := fx.newPost(), fx.newID()
	fx.insertStored(unproven, federation.ActivityAAShare, fx.sealedShare(unproven, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to))
	for _, c := range []struct {
		name string
		id   string
		env  func(id string) []byte
	}{
		{"revision", fx.newID(), func(id string) []byte {
			return fx.sealedRevision(id, unproven, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "r"), fx.to)
		}},
		{"retraction", fx.newID(), func(id string) []byte { return fx.sealedRetraction(id, unproven, post, fx.alice(), base, fx.to) }},
	} {
		env := c.env(c.id)
		rr := fx.postSingle(env)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s under a pending sealed share without evidence: %d %s", c.name, rr.Code, rr.Body.String())
		}
		assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusAudienceRefused)
		if !strings.Contains(rr.Body.String(), "names no admitted aa:Share") {
			t.Fatalf("%s: not the generic audience refusal: %s", c.name, rr.Body.String())
		}
		if res := fx.postBatch(env); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusAudienceRefused) {
			t.Fatalf("batch %s under a pending sealed share without evidence: %+v", c.name, res[0])
		}
		if n := fx.countRows(c.id); n != 0 {
			t.Fatalf("%s stored %d rows", c.name, n)
		}
		if _, ok := fx.evidence(c.id); ok {
			t.Fatalf("%s stored evidence", c.name)
		}
	}

	// Established peer-wide pending grants admit the same records.
	post2, proven := fx.newPost(), fx.newID()
	fx.receive(fx.sealedShare(proven, post2, "view", fx.snap(post2, fx.alice(), base, "Bay"), "", fx.to), http.StatusAccepted)
	r2 := fx.newID()
	fx.receive(fx.sealedRevision(r2, proven, post2, base.Add(time.Second), fx.snap(post2, fx.alice(), base.Add(time.Second), "r"), fx.to), http.StatusAccepted)
	post3, clear := fx.newPost(), fx.newID()
	fx.receive(fx.share(clear, post3, "view", fx.snap(post3, fx.alice(), base, "Cove")), http.StatusAccepted)
	r3 := fx.newID()
	if res := fx.postBatch(fx.sealedRevision(r3, clear, post3, base.Add(time.Second), fx.snap(post3, fx.alice(), base.Add(time.Second), "r"), fx.to)); res[0].Status != "accepted" {
		t.Fatalf("batch sealed revision under a pending peer-wide share in clear: %+v", res[0])
	}
	for _, id := range []string{r2, r3} {
		if _, ok := fx.evidence(id); !ok {
			t.Fatalf("%s stored no evidence", id)
		}
	}
}

// The named-view lifecycle on the receiver (#1608): a bootstrap aa:Share
// naming the local account it is sealed to stores the snapshot under that
// user's grant, which another local user cannot read; the same share in
// clear applies its grant and stores no snapshot. A revision and a
// retraction sealed to that user apply to that grant's record; a revision
// sealed to another account, or sent in clear, is refused at receipt by
// both ingresses and changes nothing.
func TestSealedPostReceipt_NamedViewLifecycle(t *testing.T) {
	fx := newSealedFx(t)
	other := fx.recipient()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.sealedShare(grant, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), fx.to.uri, fx.to), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	var target string
	var recipient int64
	if err := fx.pool.QueryRow(context.Background(), `SELECT target_user_uri, recipient_user_ref FROM federation_inbound_grants
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant).Scan(&target, &recipient); err != nil ||
		target != fx.to.uri || recipient != fx.to.ref {
		t.Fatalf("named grant %q %d (%v)", target, recipient, err)
	}
	id, title, ok := fx.record(grant)
	if !ok || title != "Harbour" {
		t.Fatalf("the sealed named bootstrap stored %q (%v)", title, ok)
	}
	if code, _ := fx.read(id); code != http.StatusNotFound {
		t.Fatalf("another local user reads the named record: %d", code)
	}

	clearPost, clearGrant := fx.newPost(), fx.newID()
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, clearGrant, clearPost, map[string]any{
		"object_kind": "post", "target_peer": shareLocal, "scope": "view", "target_user": fx.to.uri,
		federation.MemberPost: fx.snap(clearPost, fx.alice(), base, "Clear"),
	}), http.StatusAccepted)
	fx.mustDispatch(clearGrant, inbox.OutcomeProcessed)
	if _, _, ok := fx.record(clearGrant); ok {
		t.Fatal("a named bootstrap in clear stored a snapshot")
	}

	r1 := fx.newID()
	fx.receive(fx.sealedRevision(r1, grant, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "Revised"), fx.to), http.StatusAccepted)
	fx.mustDispatch(r1, inbox.OutcomeProcessed)
	if _, title, _ := fx.record(grant); title != "Revised" {
		t.Fatalf("the sealed named revision left %q", title)
	}
	for _, c := range []struct {
		name string
		env  []byte
	}{
		{"sealed to another account", fx.sealedRevision(fx.newID(), grant, post, base.Add(2*time.Second), fx.snap(post, fx.alice(), base.Add(2*time.Second), "Other"), other)},
		{"in clear", fx.revision(fx.newID(), grant, post, base.Add(2*time.Second), fx.snap(post, fx.alice(), base.Add(2*time.Second), "Clear"), nil)},
	} {
		rr := fx.postSingle(c.env)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("revision of the named grant %s: %d %s", c.name, rr.Code, rr.Body.String())
		}
		assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusAudienceRefused)
		if res := fx.postBatch(c.env); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusAudienceRefused) {
			t.Fatalf("batch revision of the named grant %s: %+v", c.name, res[0])
		}
	}
	if _, title, _ := fx.record(grant); title != "Revised" {
		t.Fatalf("a refused revision changed the named record to %q", title)
	}

	del := fx.newID()
	fx.receive(fx.sealedRetraction(del, grant, post, fx.alice(), base.Add(3*time.Second), fx.to), http.StatusAccepted)
	fx.mustDispatch(del, inbox.OutcomeProcessed)
	if by, ok := fx.retractedBy(grant); !ok || by != del {
		t.Fatalf("the named record is retracted by %q (%v)", by, ok)
	}
}

// #1608 rev1454: a sealed revision of the post is dependent work under the
// peer's pending bound, by both ingresses. With one pending sealed
// revision at a bound of one, a second is 429 (singleton) and a whole-batch
// 429 (batch), with no row and no evidence; a sealed bootstrap aa:Share of
// another post is still accepted, and the pending revision's sealed repeat
// is still a replay. Once the pending revision is dispatched, the second
// is stored.
func TestSealedPostReceipt_PendingBound(t *testing.T) {
	fx := newSealedFx(t)
	fx.handler.SetConversationPendingBound(1)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.sealedShare(grant, post, "view", fx.snap(post, fx.alice(), base, "Harbour"), "", fx.to), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)

	r1ID, r2ID := fx.newID(), fx.newID()
	r1At, r2At := base.Add(time.Second), base.Add(2*time.Second)
	fx.receive(fx.sealedRevision(r1ID, grant, post, r1At, fx.snap(post, fx.alice(), r1At, "r1"), fx.to), http.StatusAccepted)
	r2 := fx.sealedRevision(r2ID, grant, post, r2At, fx.snap(post, fx.alice(), r2At, "r2"), fx.to)
	if rr := fx.postSingle(r2); rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("a sealed revision at the bound: %d (Retry-After %q) %s", rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
	}
	if rr := fx.postBatchTo(fx.handler, r2); rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("a batch with a sealed revision at the bound: %d %s", rr.Code, rr.Body.String())
	}
	if n := fx.countRows(r2ID); n != 0 {
		t.Fatalf("the refused sealed revision stored %d rows", n)
	}
	if _, ok := fx.evidence(r2ID); ok {
		t.Fatal("the refused sealed revision left evidence")
	}
	otherPost, otherGrant := fx.newPost(), fx.newID()
	if res := fx.postBatch(fx.sealedShare(otherGrant, otherPost, "view", fx.snap(otherPost, fx.alice(), base, "Quay"), "", fx.to)); res[0].Status != "accepted" {
		t.Fatalf("a sealed bootstrap at the bound: %+v", res[0])
	}
	fx.receive(fx.sealedRevision(r1ID, grant, post, r1At, fx.snap(post, fx.alice(), r1At, "r1"), fx.to), http.StatusOK)

	fx.mustDispatch(r1ID, inbox.OutcomeProcessed)
	fx.receive(r2, http.StatusAccepted)
	if ev, ok := fx.evidence(r2ID); !ok || ev.kind != "revision" {
		t.Fatalf("the sealed revision after the slot freed: %+v (%v)", ev, ok)
	}
}
