// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, the write boundary of a secondary conversation claim (spec v1
// §16.8 Repeated id; migration 00128): a stored plaintext conversation
// activity, delivered again and verified under another exact grant, is
// stored as that grant's receipt and claim, together or not at all, and
// never changes the stored activity. Skips without AA_DB_PASSWORD, like
// every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// claimFx is one post shared with the receiver under two live peer-wide
// comment grants of two grantors (alice's and bob's: two tuples), each
// received and applied through the production path, and a comment
// received under alice's grant: the stored activity.
type claimFx struct {
	*revisionFx
	post, grant1, grant2 string
	id                   string
	first                []byte
}

func newClaimFx(t *testing.T) *claimFx {
	t.Helper()
	fx := &claimFx{revisionFx: newRevisionFx(t)}
	fx.trustBob()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	fx.post, fx.grant1, fx.grant2 = fx.newPost(), fx.newID(), fx.newID()
	fx.receive(fx.share(fx.grant1, fx.post, "comment", fx.snap(fx.post, fx.alice(), base, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(fx.grant1, inbox.OutcomeProcessed)
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, fx.grant2, fx.post, map[string]any{"actor": fx.bob(),
		"object_kind": "post", "target_peer": shareLocal, "scope": "comment",
		federation.MemberPost: fx.snap(fx.post, fx.alice(), base, "Harbour")}), http.StatusAccepted)
	fx.mustDispatch(fx.grant2, inbox.OutcomeProcessed)
	fx.id = fx.newID()
	fx.first = fx.comment(fx.id, fx.grant1, fx.post)
	fx.receive(fx.first, http.StatusAccepted)
	return fx
}

func (fx *claimFx) exec(sql string, args ...any) {
	fx.t.Helper()
	if _, err := fx.pool.Exec(context.Background(), sql, args...); err != nil {
		fx.t.Fatal(err)
	}
}

// resigned is env with members set, signed again by its (new) actor.
func (fx *claimFx) resigned(env []byte, members map[string]any) []byte {
	fx.t.Helper()
	var m map[string]any
	if err := json.Unmarshal(env, &m); err != nil {
		fx.t.Fatal(err)
	}
	for k, v := range members {
		m[k] = v
	}
	if actor, ok := m["actor"].(string); ok {
		m["signature"] = map[string]string{"type": "Ed25519", "publicKey": actor + "#main-key", "value": "AAAAAAAAAAAA"}
	}
	return fx.signed(m)
}

// under is the stored comment delivered again under grant: the same
// logical activity, verified on its own.
func (fx *claimFx) under(grant string) []byte {
	return fx.resigned(fx.first, map[string]any{federation.MemberAudience: grant})
}

func (fx *claimFx) claim(env []byte) inbox.SecondaryClaim {
	fx.actorKeys.mu.Lock()
	pub := fx.actorKeys.keys[fx.alice()]
	fx.actorKeys.mu.Unlock()
	return inbox.SecondaryClaim{PeerID: fx.peerID, Envelope: env, HTTPSigKey: fx.peerKeyID,
		Key: inbox.VerifiedActorKey{PublicKey: pub, Lifetime: 1}}
}

func (fx *claimFx) store(c inbox.SecondaryClaim) (inbox.SecondaryClaimOutcome, error) {
	return fx.handler.StoreSecondaryClaim(context.Background(), c)
}

// primary is the stored activity's inbox row and its first delivery's
// receipt, each as comparable text (the whole row, every column).
func (fx *claimFx) primary() (row, receipt string) {
	fx.t.Helper()
	if err := fx.pool.QueryRow(context.Background(), `SELECT i::text,
		        COALESCE((SELECT r::text FROM federation_inbox_conversation_receipts r WHERE r.inbox_id = i.id AND r.grant_activity_uri = $2), '')
		 FROM federation_inbox i WHERE i.activity_uri = $1`, fx.id, fx.grant1).Scan(&row, &receipt); err != nil {
		fx.t.Fatal(err)
	}
	return row, receipt
}

// grants is both stored grants' rows (every column), as comparable text.
func (fx *claimFx) grants() string {
	fx.t.Helper()
	var g string
	if err := fx.pool.QueryRow(context.Background(), `SELECT string_agg(g::text, ',' ORDER BY g.grant_activity_uri) FROM federation_inbound_grants g
		 WHERE g.peer_id = $1 AND g.grant_activity_uri IN ($2, $3)`, fx.peerID, fx.grant1, fx.grant2).Scan(&g); err != nil {
		fx.t.Fatal(err)
	}
	return g
}

// otherPeer adds a second paired peer (with the fixture peer's admin as
// its handshake user) and returns its id; it is removed at cleanup.
func (fx *claimFx) otherPeer() uuid.UUID {
	fx.t.Helper()
	var id uuid.UUID
	if err := fx.pool.QueryRow(context.Background(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref, capabilities)
		 SELECT $2, 'second peer', 'k', TRUE, 'connected', handshake_by_user_ref, capabilities FROM federation_peers WHERE id = $1 RETURNING id`,
		fx.peerID, "https://other-"+uuid.NewString()[:8]+".example").Scan(&id); err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(func() { _, _ = fx.pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
	return id
}

type storedClaim struct {
	n                  int
	status             string
	attempts           int
	envelopeEqual      bool
	sigKey             string
	lifetime           int64
	keyEqual, receipt  bool
	receiptDigest      string
	waitReason, reject *string
}

// claimOf is what is stored for this activity under grant.
func (fx *claimFx) claimOf(grant string, env []byte) storedClaim {
	fx.t.Helper()
	var s storedClaim
	fx.actorKeys.mu.Lock()
	pub := fx.actorKeys.keys[fx.alice()]
	fx.actorKeys.mu.Unlock()
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(c.inbox_id), COALESCE(max(c.status), ''), COALESCE(max(c.dispatch_attempts), 0),
		        COALESCE(bool_and(c.envelope_json = $3::jsonb), FALSE), COALESCE(max(c.http_sig_key), ''), COALESCE(max(c.verified_key_lifetime), 0),
		        COALESCE(bool_and(c.verified_signing_key = $4), FALSE), count(r.inbox_id) > 0, COALESCE(max(r.logical_digest), ''),
		        max(c.wait_reason), max(c.reject_reason)
		 FROM federation_inbox i
		 LEFT JOIN federation_inbox_conversation_receipts r ON r.inbox_id = i.id AND r.grant_activity_uri = $2
		 LEFT JOIN federation_inbox_conversation_claims c ON c.inbox_id = i.id AND c.grant_activity_uri = $2
		 WHERE i.activity_uri = $1`, fx.id, grant, string(env), []byte(pub)).
		Scan(&s.n, &s.status, &s.attempts, &s.envelopeEqual, &s.sigKey, &s.lifetime, &s.keyEqual, &s.receipt, &s.receiptDigest,
			&s.waitReason, &s.reject); err != nil {
		fx.t.Fatal(err)
	}
	return s
}

// claims is how many claims and receipts this activity has.
func (fx *claimFx) claims() (claims, receipts int) {
	fx.t.Helper()
	if err := fx.pool.QueryRow(context.Background(), `SELECT
		  (SELECT count(*) FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id WHERE i.activity_uri = $1),
		  (SELECT count(*) FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1)`,
		fx.id).Scan(&claims, &receipts); err != nil {
		fx.t.Fatal(err)
	}
	return claims, receipts
}

func wantClaim(t *testing.T, what string, got inbox.SecondaryClaimOutcome, err error, want inbox.SecondaryClaimOutcome) {
	t.Helper()
	if err != nil || got != want {
		t.Fatalf("%s: outcome %d, err %v; want %d", what, got, err, want)
	}
}

func wantClaimErr(t *testing.T, what string, got inbox.SecondaryClaimOutcome, err, want error) {
	t.Helper()
	if !errors.Is(err, want) || got != 0 {
		t.Fatalf("%s: outcome %d, err %v; want %v", what, got, err, want)
	}
}

// The stored comment delivered again, verified, under bob's grant is one
// secondary claim: its own receipt (that grant, the same logical digest)
// and its own claim row (its own envelope and verification metadata,
// pending, no attempt, no wait). A repeat stores nothing, also after the
// claim was processed, whose outcome stays. The first delivery's own grant
// is never a secondary claim. The stored activity (its inbox row, every
// column, and its first receipt) is unchanged throughout.
func TestSecondaryClaim_StoredOnceUnderItsOwnGrant(t *testing.T) {
	fx := newClaimFx(t)
	row, receipts := fx.primary()
	second := fx.under(fx.grant2)
	got, err := fx.store(fx.claim(second))
	wantClaim(t, "the claim under bob's grant", got, err, inbox.SecondaryClaimStored)
	c := fx.claimOf(fx.grant2, second)
	if c.n != 1 || !c.receipt || c.receiptDigest != digestOf(t, fx.first) || c.receiptDigest != digestOf(t, second) ||
		c.status != "pending" || c.attempts != 0 || c.waitReason != nil || c.reject != nil ||
		!c.envelopeEqual || c.sigKey != fx.peerKeyID || c.lifetime != 1 || !c.keyEqual {
		t.Fatalf("the stored claim: %+v", c)
	}
	if r, _ := fx.primary(); r != row {
		t.Fatalf("the inbox row changed:\nbefore %s\nafter  %s", row, r)
	}

	got, err = fx.store(fx.claim(second))
	wantClaim(t, "the same claim again", got, err, inbox.SecondaryClaimRepeated)
	fx.exec(`UPDATE federation_inbox_conversation_claims c SET status = 'processed', processed_at = now(), dispatch_attempts = 1
		 FROM federation_inbox i WHERE i.id = c.inbox_id AND i.activity_uri = $1 AND c.grant_activity_uri = $2`, fx.id, fx.grant2)
	got, err = fx.store(fx.claim(fx.under(fx.grant2)))
	wantClaim(t, "the same claim after it was processed, signed again", got, err, inbox.SecondaryClaimRepeated)
	if c := fx.claimOf(fx.grant2, second); c.n != 1 || c.status != "processed" || c.attempts != 1 || !c.envelopeEqual {
		t.Fatalf("a repeat changed the processed claim: %+v", c)
	}

	got, err = fx.store(fx.claim(fx.first))
	wantClaimErr(t, "the first delivery's own grant", got, err, inbox.ErrSecondaryClaimFirstGrant)
	if n, m := fx.claims(); n != 1 || m != 2 {
		t.Fatalf("%d claims and %d receipts; want one claim, the first receipt and the claim's", n, m)
	}
	if r, rc := fx.primary(); r != row || rc != receipts || receipts == "" {
		t.Fatalf("the stored activity changed:\nbefore %s %s\nafter  %s %s", row, receipts, r, rc)
	}
}

// A stored activity with no receipt (as every row stored before 00125) is
// resolved from its stored envelope: the claim under bob's grant is
// stored, and the stored activity gains no receipt of its own.
func TestSecondaryClaim_PrimaryStoredBefore00125(t *testing.T) {
	fx := newClaimFx(t)
	fx.exec(`DELETE FROM federation_inbox_conversation_receipts r USING federation_inbox i WHERE r.inbox_id = i.id AND i.activity_uri = $1`, fx.id)
	row, _ := fx.primary()
	second := fx.under(fx.grant2)
	got, err := fx.store(fx.claim(second))
	wantClaim(t, "the claim of a row without a receipt", got, err, inbox.SecondaryClaimStored)
	if c := fx.claimOf(fx.grant2, second); c.n != 1 || c.receiptDigest != digestOf(t, fx.first) {
		t.Fatalf("the stored claim: %+v", c)
	}
	if c := fx.claimOf(fx.grant1, fx.first); c.receipt || c.n != 0 {
		t.Fatalf("the first delivery gained evidence: %+v", c)
	}
	if r, _ := fx.primary(); r != row {
		t.Fatalf("the inbox row changed")
	}
	got, err = fx.store(fx.claim(second))
	wantClaim(t, "the same claim again", got, err, inbox.SecondaryClaimRepeated)
}

// Concurrent writers of the same claim store it once: one stores, every
// other finds it stored.
func TestSecondaryClaim_ConcurrentSameClaimStoredOnce(t *testing.T) {
	fx := newClaimFx(t)
	second := fx.under(fx.grant2)
	const n = 8
	var wg sync.WaitGroup
	outcomes := make([]inbox.SecondaryClaimOutcome, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			outcomes[i], errs[i] = fx.store(fx.claim(second))
		}(i)
	}
	close(start)
	wg.Wait()
	stored, repeated := 0, 0
	for i := range outcomes {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		switch outcomes[i] {
		case inbox.SecondaryClaimStored:
			stored++
		case inbox.SecondaryClaimRepeated:
			repeated++
		}
	}
	if stored != 1 || repeated != n-1 {
		t.Fatalf("%d stored, %d repeated; want 1 and %d", stored, repeated, n-1)
	}
	if c, r := fx.claims(); c != 1 || r != 2 {
		t.Fatalf("%d claims, %d receipts", c, r)
	}
}

// What is not a further delivery of the stored activity is refused and
// writes nothing: another peer, other logical content, no stored activity,
// a stored activity of another kind or a sealed one, a delivery that is
// not a plaintext conversation activity. Inconsistent evidence under the
// grant (a receipt with no claim, a claim whose receipt disagrees) is an
// explicit failure, never a stored or repeated claim.
func TestSecondaryClaim_RefusalsWriteNothing(t *testing.T) {
	fx := newClaimFx(t)
	row, receipts := fx.primary()
	grants := fx.grants()
	t.Cleanup(func() {
		if g := fx.grants(); g != grants {
			t.Errorf("a refusal changed a stored grant:\nbefore %s\nafter  %s", grants, g)
		}
	})
	unchanged := func(what string) {
		t.Helper()
		if r, rc := fx.primary(); r != row || rc != receipts {
			t.Fatalf("%s changed the stored activity", what)
		}
		if c, _ := fx.claims(); c != 0 {
			t.Fatalf("%s stored a claim", what)
		}
	}
	second := fx.under(fx.grant2)

	// Another paired peer naming this activity's id: the row is read by
	// peer and id together, so for that peer nothing is stored under it.
	other := fx.claim(second)
	other.PeerID = fx.otherPeer()
	got, err := fx.store(other)
	wantClaimErr(t, "another peer's claim of this peer's activity", got, err, inbox.ErrSecondaryClaimNoPrimary)
	unchanged("another peer")

	got, err = fx.store(fx.claim(fx.resigned(second, map[string]any{"content": "Other words."})))
	wantClaimErr(t, "other logical content", got, err, inbox.ErrSecondaryClaimMismatch)
	unchanged("other logical content")

	got, err = fx.store(fx.claim(fx.resigned(second, map[string]any{"id": fx.newID()})))
	wantClaimErr(t, "no stored activity", got, err, inbox.ErrSecondaryClaimNoPrimary)
	unchanged("no stored activity")

	// A stored activity of another kind under the same id: the grant's own
	// aa:Share.
	got, err = fx.store(fx.claim(fx.resigned(second, map[string]any{"id": fx.grant1})))
	wantClaimErr(t, "a stored aa:Share", got, err, inbox.ErrSecondaryClaimMismatch)

	// A sealed stored activity (its envelope carries the encryption
	// wrapper; fixture-installed, the defensive case).
	sealedID := fx.newID()
	fx.exec(`INSERT INTO federation_inbox (activity_uri, peer_id, actor_uri, activity_type, envelope_json, http_sig_key)
		 VALUES ($1, $2, $3, 'Create', jsonb_build_object('id', $1::text, 'type', 'Create', 'encryption', jsonb_build_object('v', 1)), 'fixture')`,
		sealedID, fx.peerID, fx.alice())
	got, err = fx.store(fx.claim(fx.resigned(second, map[string]any{"id": sealedID})))
	wantClaimErr(t, "a sealed stored activity", got, err, inbox.ErrSecondaryClaimMismatch)

	// The delivery itself must be a plaintext conversation activity.
	got, err = fx.store(fx.claim(fx.resigned(second, map[string]any{"encryption": map[string]any{"v": 1}})))
	wantClaimErr(t, "a sealed delivery", got, err, inbox.ErrSecondaryClaimMismatch)
	var plain map[string]any
	if err := json.Unmarshal(second, &plain); err != nil {
		t.Fatal(err)
	}
	delete(plain, federation.MemberAudience)
	got, err = fx.store(fx.claim(fx.signed(plain)))
	wantClaimErr(t, "a delivery without aa:audience", got, err, inbox.ErrSecondaryClaimMismatch)
	unchanged("the refused kinds")

	// A receipt under the grant with no claim: inconsistent, and a claim
	// is never added to it.
	fx.exec(`INSERT INTO federation_inbox_conversation_receipts (inbox_id, grant_activity_uri, logical_digest)
		 SELECT id, $2, $3 FROM federation_inbox WHERE activity_uri = $1`, fx.id, fx.grant2, digestOf(t, second))
	got, err = fx.store(fx.claim(second))
	wantClaimErr(t, "a receipt with no claim", got, err, inbox.ErrSecondaryClaimInconsistent)
	if c, _ := fx.claims(); c != 0 {
		t.Fatal("a claim was added to an orphaned receipt")
	}
	// A claim whose receipt disagrees with it: inconsistent.
	fx.exec(`UPDATE federation_inbox_conversation_receipts r SET logical_digest = $3 FROM federation_inbox i
		 WHERE r.inbox_id = i.id AND i.activity_uri = $1 AND r.grant_activity_uri = $2`, fx.id, fx.grant2, digestOf(t, fx.comment(fx.id, fx.grant2, fx.post)))
	fx.exec(`INSERT INTO federation_inbox_conversation_claims (inbox_id, grant_activity_uri, envelope_json, http_sig_key, verified_key_lifetime, verified_signing_key)
		 SELECT id, $2, $3::jsonb, 'fixture', 1, decode(repeat('11', 32), 'hex') FROM federation_inbox WHERE activity_uri = $1`, fx.id, fx.grant2, string(second))
	got, err = fx.store(fx.claim(second))
	wantClaimErr(t, "a claim whose receipt disagrees", got, err, inbox.ErrSecondaryClaimInconsistent)
	if r, rc := fx.primary(); r != row || rc != receipts {
		t.Fatal("an inconsistent claim changed the stored activity")
	}
}

// A claim whose row cannot be stored (here a key lifetime the table
// refuses) stores neither its claim nor its receipt: both writes are one.
func TestSecondaryClaim_FailedClaimWriteRollsBackItsReceipt(t *testing.T) {
	fx := newClaimFx(t)
	row, receipts := fx.primary()
	c := fx.claim(fx.under(fx.grant2))
	c.Key.Lifetime = 0
	got, err := fx.store(c)
	if err == nil || got != 0 {
		t.Fatalf("a refused claim row: outcome %d, err %v", got, err)
	}
	if n, m := fx.claims(); n != 0 || m != 1 {
		t.Fatalf("%d claims, %d receipts after a failed write; want none and the first receipt", n, m)
	}
	if r, rc := fx.primary(); r != row || rc != receipts {
		t.Fatal("a failed write changed the stored activity")
	}
	got, err = fx.store(fx.claim(fx.under(fx.grant2)))
	wantClaim(t, "the claim written correctly afterwards", got, err, inbox.SecondaryClaimStored)
}

// The stored was_encrypted flag is authoritative: a stored activity whose
// row says it was decrypted at dispatch is sealed even when its stored JSON
// looks plaintext and it has no sealed receipt (a legacy or partly retained
// row). Its claim is refused and nothing is written; with the flag clear
// the same claim is stored. Neither stored grant changes.
func TestSecondaryClaim_StoredEncryptedFlagIsAuthoritative(t *testing.T) {
	fx := newClaimFx(t)
	grants := fx.grants()
	fx.exec(`UPDATE federation_inbox SET was_encrypted = TRUE WHERE peer_id = $1 AND activity_uri = $2`, fx.peerID, fx.id)
	row, receipts := fx.primary()
	if row == "" || receipts == "" {
		t.Fatal("no stored activity or first receipt")
	}
	second := fx.under(fx.grant2)
	got, err := fx.store(fx.claim(second))
	wantClaimErr(t, "a claim of a row stored as decrypted", got, err, inbox.ErrSecondaryClaimMismatch)
	if c, r := fx.claims(); c != 0 || r != 1 {
		t.Fatalf("%d claims, %d receipts after the refusal", c, r)
	}
	if r, rc := fx.primary(); r != row || rc != receipts {
		t.Fatal("the refusal changed the stored activity")
	}
	fx.exec(`UPDATE federation_inbox SET was_encrypted = FALSE WHERE peer_id = $1 AND activity_uri = $2`, fx.peerID, fx.id)
	got, err = fx.store(fx.claim(second))
	wantClaim(t, "the same claim once the row is plaintext", got, err, inbox.SecondaryClaimStored)
	if g := fx.grants(); g != grants {
		t.Fatalf("a stored grant changed:\nbefore %s\nafter  %s", grants, g)
	}
}
