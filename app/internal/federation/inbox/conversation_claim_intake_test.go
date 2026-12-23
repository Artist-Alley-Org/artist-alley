// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, intake of a secondary conversation claim (spec v1 §16.8 Repeated
// id; migration 00128): a stored plaintext comment Create or conversation
// Like, delivered again through PostInbox or PostInboxBatch, authenticated
// and admitted under another live peer-wide grant of the same post, is
// stored as that grant's receipt and claim and answered as a replay; the
// dispatcher's ordinary RunOnce then applies the stored activity and the
// claim each under its own grant. Everything else keeps its answer. Skips
// without AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
)

// intakeOf is what is stored for activity: its inbox row, every receipt
// and every claim (each row, every column), as comparable text.
func (fx *claimFx) intakeOf(activity string) (row, receipts, claims string) {
	fx.t.Helper()
	if err := fx.pool.QueryRow(context.Background(), `SELECT i::text,
		        COALESCE((SELECT string_agg(r::text, ';' ORDER BY r.grant_activity_uri) FROM federation_inbox_conversation_receipts r WHERE r.inbox_id = i.id), ''),
		        COALESCE((SELECT string_agg(c::text, ';' ORDER BY c.grant_activity_uri) FROM federation_inbox_conversation_claims c WHERE c.inbox_id = i.id), '')
		 FROM federation_inbox i WHERE i.activity_uri = $1`, activity).Scan(&row, &receipts, &claims); err != nil {
		fx.t.Fatal(err)
	}
	return row, receipts, claims
}

// countsOf is how many receipts and claims activity has.
func (fx *claimFx) countsOf(activity string) (receipts, claims int) {
	fx.t.Helper()
	if err := fx.pool.QueryRow(context.Background(), `SELECT
		  (SELECT count(*) FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1),
		  (SELECT count(*) FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id WHERE i.activity_uri = $1)`,
		activity).Scan(&receipts, &claims); err != nil {
		fx.t.Fatal(err)
	}
	return receipts, claims
}

// storedClaimOf is the claim of activity under grant as stored: its own
// envelope and HTTP signature key, the actor key it verified under, its
// state, and its receipt's digest beside the first delivery's.
func (fx *claimFx) storedClaimOf(activity, grant string, env []byte) (ok bool, status string, attempts int, sameEnvelope, sameKey bool, sigKey, digest, firstDigest string) {
	fx.t.Helper()
	fx.actorKeys.mu.Lock()
	pub := fx.actorKeys.keys[fx.alice()]
	fx.actorKeys.mu.Unlock()
	err := fx.pool.QueryRow(context.Background(), `SELECT c.status, c.dispatch_attempts, c.envelope_json = $3::jsonb, c.verified_signing_key = $4,
		        c.http_sig_key, r.logical_digest,
		        (SELECT f.logical_digest FROM federation_inbox_conversation_receipts f WHERE f.inbox_id = i.id AND f.grant_activity_uri = i.envelope_json->>'aa:audience')
		 FROM federation_inbox i
		 JOIN federation_inbox_conversation_claims c ON c.inbox_id = i.id AND c.grant_activity_uri = $2
		 JOIN federation_inbox_conversation_receipts r ON r.inbox_id = i.id AND r.grant_activity_uri = $2
		 WHERE i.activity_uri = $1`, activity, grant, string(env), []byte(pub)).
		Scan(&status, &attempts, &sameEnvelope, &sameKey, &sigKey, &digest, &firstDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", 0, false, false, "", "", ""
	}
	if err != nil {
		fx.t.Fatal(err)
	}
	return true, status, attempts, sameEnvelope, sameKey, sigKey, digest, firstDigest
}

// claimStatus is the status of activity's claim under grant.
func (fx *claimFx) claimStatus(activity, grant string) (status string, reason *string) {
	fx.t.Helper()
	if err := fx.pool.QueryRow(context.Background(), `SELECT c.status, c.reject_reason FROM federation_inbox_conversation_claims c
		 JOIN federation_inbox i ON i.id = c.inbox_id WHERE i.activity_uri = $1 AND c.grant_activity_uri = $2`, activity, grant).Scan(&status, &reason); err != nil {
		fx.t.Fatal(err)
	}
	return status, reason
}

// likeAssociations is the grants the received conversation Like is
// associated under, sorted.
func (fx *claimFx) likeAssociations(activity string) []string {
	fx.t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT a.grant_activity_uri FROM federation_received_conversation_like_associations a
		 JOIN federation_received_conversation_likes l ON l.id = a.like_id
		 JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.grant_activity_uri = a.grant_activity_uri
		 WHERE l.peer_id = $1 AND l.activity_uri = $2 ORDER BY a.grant_activity_uri`, fx.peerID, activity)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			fx.t.Fatal(err)
		}
		out = append(out, g)
	}
	return out
}

// deliver posts env through entry ("single" or "batch") and returns the
// HTTP status and, for a batch, the one entry's status and reason.
func (fx *claimFx) deliver(entry string, env []byte) (code int, status, reason string) {
	fx.t.Helper()
	if entry == "single" {
		rr := fx.postSingle(env)
		return rr.Code, "", ""
	}
	r := fx.postBatch(env)
	return http.StatusOK, r[0].Status, r[0].Reason
}

// wantReplay wants a replay answer from entry: 200, or the batch entry
// "replayed".
func wantReplay(t *testing.T, what, entry string, code int, status, reason string) {
	t.Helper()
	if entry == "single" && code != http.StatusOK || entry == "batch" && (status != "replayed" || reason != "") {
		t.Fatalf("%s through %s: %d %q %q; want the replay answer", what, entry, code, status, reason)
	}
}

// wantRefused wants entry's refusal with reason and HTTP code.
func wantRefused(t *testing.T, what, entry string, code int, status, reason string, wantCode int, want federation.InboxStatus) {
	t.Helper()
	if entry == "single" && code != wantCode || entry == "batch" && (status != "rejected" || reason != string(want)) {
		t.Fatalf("%s through %s: %d %q %q; want %d / rejected %s", what, entry, code, status, reason, wantCode, want)
	}
}

// listen is a dedicated connection LISTENing on the dispatcher's channel.
func (fx *claimFx) listen() *pgxpool.Conn {
	fx.t.Helper()
	conn, err := fx.pool.Acquire(context.Background())
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(conn.Release)
	if _, err := conn.Exec(context.Background(), "LISTEN federation_inbox_pending"); err != nil {
		fx.t.Fatal(err)
	}
	return conn
}

// woken reports whether a notification naming inboxID arrives within d.
func woken(conn *pgxpool.Conn, inboxID string, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return false
		}
		if n.Payload == inboxID {
			return true
		}
	}
}

// The stored comment, delivered again under bob's grant (live, peer-wide,
// comment scope, of the same post), through each entry point:
//   - is stored as bob's claim (its own envelope, HTTP signature key and
//     verified actor key, pending, no attempt) with bob's receipt and the
//     first delivery's logical digest, and answered as a replay, with the
//     dispatcher woken once for it in the claim's transaction;
//   - leaves the stored activity (its row and first receipt) unchanged;
//   - repeated, under either grant, is a replay that stores nothing and
//     resets nothing, and wakes nothing;
//   - with other logical content under either grant is
//     conversation_invalid, changing nothing.
//
// RunOnce then applies both: one comment, associated under alice's grant
// by the stored activity and under bob's by its claim.
func TestClaimIntake_CommentUnderASecondGrant(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		t.Run(entry, func(t *testing.T) {
			fx := newClaimFx(t)
			row, firstReceipt, _ := fx.intakeOf(fx.id)
			conn := fx.listen()
			second := fx.under(fx.grant2)

			code, status, reason := fx.deliver(entry, second)
			wantReplay(t, "the second grant's delivery", entry, code, status, reason)
			var inboxID string
			if err := fx.pool.QueryRow(context.Background(), `SELECT id::text FROM federation_inbox WHERE activity_uri = $1`, fx.id).Scan(&inboxID); err != nil {
				t.Fatal(err)
			}
			if !woken(conn, inboxID, 5*time.Second) {
				t.Fatal("no dispatcher wake for the stored claim")
			}
			ok, st, attempts, sameEnv, sameKey, sigKey, digest, firstDigest := fx.storedClaimOf(fx.id, fx.grant2, second)
			if !ok || st != "pending" || attempts != 0 || !sameEnv || !sameKey || sigKey != fx.peerKeyID || digest == "" || digest != firstDigest {
				t.Fatalf("bob's claim: ok %v %s attempts %d envelope %v key %v sigKey %q digest %q first %q", ok, st, attempts, sameEnv, sameKey, sigKey, digest, firstDigest)
			}
			if r, c := fx.countsOf(fx.id); r != 2 || c != 1 {
				t.Fatalf("%d receipts, %d claims; want alice's and bob's receipts and bob's claim", r, c)
			}
			r2, receipts, claims := fx.intakeOf(fx.id)
			if r2 != row || !strings.HasPrefix(receipts, firstReceipt) && !strings.HasSuffix(receipts, firstReceipt) {
				t.Fatal("the claim changed the stored activity or its first receipt")
			}

			// Exact repeats, under either grant: replays, nothing written.
			for _, env := range [][]byte{fx.first, second, fx.under(fx.grant2)} {
				code, status, reason := fx.deliver(entry, env)
				wantReplay(t, "an exact repeat", entry, code, status, reason)
			}
			if r3, rc, cl := fx.intakeOf(fx.id); r3 != row || rc != receipts || cl != claims {
				t.Fatal("an exact repeat changed what is stored")
			}
			if woken(conn, inboxID, 500*time.Millisecond) {
				t.Fatal("an exact repeat woke the dispatcher")
			}

			// The same id with other logical content, under either grant.
			for _, grant := range []string{fx.grant1, fx.grant2} {
				other := fx.resigned(fx.first, map[string]any{federation.MemberAudience: grant, "content": "Other words."})
				code, status, reason := fx.deliver(entry, other)
				wantRefused(t, "other logical content", entry, code, status, reason, http.StatusBadRequest, federation.InboxStatusConversationInvalid)
			}
			if r3, rc, cl := fx.intakeOf(fx.id); r3 != row || rc != receipts || cl != claims {
				t.Fatal("a refused delivery changed what is stored")
			}

			if p, r, f := fx.runOnce(); p != 2 || r != 0 || f != 0 {
				t.Fatalf("RunOnce: %d processed, %d rejected, %d failed; want the stored activity and its claim", p, r, f)
			}
			if fx.statusOf(fx.id) != "processed" {
				t.Fatalf("the stored activity: %s", fx.statusOf(fx.id))
			}
			if st, _ := fx.claimStatus(fx.id, fx.grant2); st != "processed" {
				t.Fatalf("bob's claim: %s", st)
			}
			if g := fx.associations(fx.id); len(g) != 2 || !(g[0] == fx.grant1 && g[1] == fx.grant2 || g[0] == fx.grant2 && g[1] == fx.grant1) {
				t.Fatalf("associations %v; want alice's and bob's grants", g)
			}
		})
	}
}

// A conversation Like stored under alice's grant and delivered again under
// bob's, through each entry point, is bob's claim, answered as a replay;
// RunOnce applies the Like once and associates it under each grant.
func TestClaimIntake_LikeUnderASecondGrant(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		t.Run(entry, func(t *testing.T) {
			fx := newClaimFx(t)
			id := fx.newID()
			like := fx.convLike(id, fx.grant1, fx.post, fx.alice(), time.Now())
			fx.receive(like, http.StatusAccepted)
			row, _, _ := fx.intakeOf(id)
			second := fx.resigned(like, map[string]any{federation.MemberAudience: fx.grant2})

			code, status, reason := fx.deliver(entry, second)
			wantReplay(t, "the Like under bob's grant", entry, code, status, reason)
			ok, st, attempts, sameEnv, _, _, digest, firstDigest := fx.storedClaimOf(id, fx.grant2, second)
			if !ok || st != "pending" || attempts != 0 || !sameEnv || digest != firstDigest {
				t.Fatalf("bob's claim of the Like: ok %v %s %d %v %q %q", ok, st, attempts, sameEnv, digest, firstDigest)
			}
			code, status, reason = fx.deliver(entry, second)
			wantReplay(t, "its repeat", entry, code, status, reason)
			if r, c := fx.countsOf(id); r != 2 || c != 1 {
				t.Fatalf("%d receipts, %d claims", r, c)
			}
			if r2, _, _ := fx.intakeOf(id); r2 != row {
				t.Fatal("the claim changed the stored Like")
			}

			fx.runOnce()
			if fx.statusOf(id) != "processed" {
				t.Fatalf("the stored Like: %s", fx.statusOf(id))
			}
			if st, _ := fx.claimStatus(id, fx.grant2); st != "processed" {
				t.Fatalf("bob's claim: %s", st)
			}
			if g := fx.likeAssociations(id); len(g) != 2 {
				t.Fatalf("Like associations %v; want one per grant", g)
			}
			var likes int
			if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $2`,
				fx.peerID, id).Scan(&likes); err != nil || likes != 1 {
				t.Fatalf("%d stored Likes (%v); want one", likes, err)
			}
		})
	}
}

// A claim's own outcome never changes its stored activity's: bob's grant
// ends after his claim was stored, so RunOnce applies the stored activity
// under alice's grant and refuses bob's claim (audience_refused), each on
// its own row.
func TestClaimIntake_ASecondaryOutcomeLeavesThePrimary(t *testing.T) {
	fx := newClaimFx(t)
	code, _, _ := fx.deliver("single", fx.under(fx.grant2))
	wantReplay(t, "the second grant's delivery", "single", code, "", "")
	fx.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, fx.grant2)
	if p, r, f := fx.runOnce(); p != 1 || r != 1 || f != 0 {
		t.Fatalf("RunOnce: %d processed, %d rejected, %d failed", p, r, f)
	}
	if fx.statusOf(fx.id) != "processed" {
		t.Fatalf("the stored activity: %s", fx.statusOf(fx.id))
	}
	if st, reason := fx.claimStatus(fx.id, fx.grant2); st != "rejected" || reason == nil || *reason != string(federation.InboxStatusAudienceRefused) {
		t.Fatalf("bob's claim: %s %v", st, reason)
	}
	if g := fx.associations(fx.id); len(g) != 1 || g[0] != fx.grant1 {
		t.Fatalf("associations %v; want alice's only", g)
	}
}

// What is not a second grant's claim in this slice keeps its answer and
// stores no claim, through each entry point: a grant that names no
// admitted aa:Share, a stored activity of another peer, a stored row that
// is sealed by its stored flag, and a revision of the post (a verb this
// slice does not claim).
func TestClaimIntake_GuardsKeepTheirAnswers(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		t.Run(entry, func(t *testing.T) {
			t.Run("an unknown grant", func(t *testing.T) {
				fx := newClaimFx(t)
				code, status, reason := fx.deliver(entry, fx.under(fx.newID()))
				wantRefused(t, "an unknown grant", entry, code, status, reason, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
				if r, c := fx.countsOf(fx.id); r != 1 || c != 0 {
					t.Fatalf("%d receipts, %d claims", r, c)
				}
			})
			t.Run("another peer's stored activity", func(t *testing.T) {
				fx := newClaimFx(t)
				other := fx.otherPeer()
				fx.exec(`UPDATE federation_inbox SET peer_id = $2 WHERE activity_uri = $1`, fx.id, other)
				t.Cleanup(func() {
					_, _ = fx.pool.Exec(context.Background(), `UPDATE federation_inbox SET peer_id = $2 WHERE activity_uri = $1`, fx.id, fx.peerID)
				})
				code, status, reason := fx.deliver(entry, fx.under(fx.grant2))
				wantRefused(t, "another peer's activity", entry, code, status, reason, http.StatusBadRequest, federation.InboxStatusConversationInvalid)
				if r, c := fx.countsOf(fx.id); r != 1 || c != 0 {
					t.Fatalf("%d receipts, %d claims", r, c)
				}
			})
			t.Run("a stored row sealed by its flag", func(t *testing.T) {
				fx := newClaimFx(t)
				fx.exec(`UPDATE federation_inbox SET was_encrypted = TRUE WHERE activity_uri = $1`, fx.id)
				code, status, reason := fx.deliver(entry, fx.under(fx.grant2))
				wantRefused(t, "a sealed stored row", entry, code, status, reason, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
				if r, c := fx.countsOf(fx.id); r != 1 || c != 0 {
					t.Fatalf("%d receipts, %d claims", r, c)
				}
			})
			t.Run("a revision of the post", func(t *testing.T) {
				// #1608 rev1451: a comment's edit, retraction and a Like's
				// Undo are claimable now; a revision of the post is not.
				fx := newClaimFx(t)
				rev := fx.newID()
				at := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
				first := fx.revision(rev, fx.grant1, fx.post, at, fx.snap(fx.post, fx.alice(), at, "Harbour, revised"), nil)
				fx.receive(first, http.StatusAccepted)
				code, status, reason := fx.deliver(entry, fx.resigned(first, map[string]any{federation.MemberAudience: fx.grant2}))
				wantRefused(t, "a revision under a second grant", entry, code, status, reason, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
				// A revision of the post keeps its own sealed-or-plain path and
				// writes no conversation receipt (conversationReceiptFor).
				if r, c := fx.countsOf(rev); r != 0 || c != 0 {
					t.Fatalf("%d receipts, %d claims", r, c)
				}
			})
		})
	}
}

// errClaimInsert is the injected failure of a claim's insert.
var errClaimInsert = errors.New("injected claim insert failure")

// claimFailDB is the fixture pool whose transactions fail a claim's
// write. By default the claim insert fails (after the claim's receipt was
// inserted in the same transaction), so the whole claim transaction rolls
// back. With vanish, the stored activity is gone when the claim's
// transaction reads it under its lock: a primary that disappeared after
// the matching comparison.
type claimFailDB struct {
	*pgxpool.Pool
	vanish bool
}

func (d claimFailDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return claimFailTx{tx, d.vanish}, nil
}

type claimFailTx struct {
	pgx.Tx
	vanish bool
}

// Begin is a savepoint (a bounded batch's envelope, or a write inside it),
// wrapped the same way.
func (t claimFailTx) Begin(ctx context.Context) (pgx.Tx, error) {
	sp, err := t.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return claimFailTx{sp, t.vanish}, nil
}

func (t claimFailTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if !t.vanish && strings.Contains(sql, "INSERT INTO federation_inbox_conversation_claims") {
		return pgconn.CommandTag{}, errClaimInsert
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func (t claimFailTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if t.vanish && strings.Contains(sql, "FOR NO KEY UPDATE") {
		return errRow{pgx.ErrNoRows}
	}
	return t.Tx.QueryRow(ctx, sql, args...)
}

// claimFailingHandler is the fixture's handler (same peer, profiles, actor
// keys) over claimFailDB.
func (fx *claimFx) claimFailingHandler(vanish bool) *inbox.Handler {
	h := inbox.NewHandler(inbox.HandlerDeps{
		Pool: inbox.New(claimFailDB{fx.pool, vanish}),
		Lookup: &staticPeerLookup{peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID, pubKey: fx.peerPub,
			enabled: true, connected: true, capabilities: bothProfiles},
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		RejectAudit:  fx.rejects.audit,
		LocalBaseURL: func(context.Context) string { return shareLocal },
	})
	h.SetActorKeyResolver(fx.actorKeys)
	return h
}

// A claim that cannot be stored is never acknowledged: PostInbox answers
// 503 with Retry-After and stores neither its receipt nor its claim; the
// batch answers 503 as a whole, with no results, after its earlier entry
// was committed. The sender's retry stores the claim and answers it (and
// the earlier entry) as replays.
func TestClaimIntake_StorageFailureIsRetried(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		fx := newClaimFx(t)
		h := fx.claimFailingHandler(false)
		second := fx.under(fx.grant2)
		rr := httptest.NewRecorder()
		h.PostInbox(rr, fx.newSignedRequest(second))
		if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
			t.Fatalf("a failed claim store: %d (Retry-After %q) %s; want 503 with Retry-After", rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
		}
		if r, c := fx.countsOf(fx.id); r != 1 || c != 0 {
			t.Fatalf("after the failure: %d receipts, %d claims; want the first receipt only", r, c)
		}
		code, _, _ := fx.deliver("single", second)
		wantReplay(t, "the retry", "single", code, "", "")
		if r, c := fx.countsOf(fx.id); r != 2 || c != 1 {
			t.Fatalf("after the retry: %d receipts, %d claims", r, c)
		}
	})
	t.Run("batch", func(t *testing.T) {
		fx := newClaimFx(t)
		h := fx.claimFailingHandler(false)
		sibling := fx.comment(fx.newID(), fx.grant1, fx.post)
		siblingID := activityIDOf(t, sibling)
		second := fx.under(fx.grant2)
		rr := fx.postBatchTo(h, sibling, second)
		if rr.Code != http.StatusServiceUnavailable || strings.Contains(rr.Body.String(), `"results"`) {
			t.Fatalf("a batch with a failed claim store: %d %s; want a whole-batch 503 with no results", rr.Code, rr.Body.String())
		}
		if row, ok := fx.storedRow(siblingID); !ok || row.Status != "pending" {
			t.Fatalf("the earlier entry: stored %v %q; want committed before the failure", ok, row.Status)
		}
		if r, c := fx.countsOf(fx.id); r != 1 || c != 0 {
			t.Fatalf("after the failure: %d receipts, %d claims", r, c)
		}
		res := fx.postBatch(sibling, second)
		if res[0].Status != "replayed" || res[1].Status != "replayed" || res[1].ActivityURI != fx.id {
			t.Fatalf("the retry: %+v; want both replayed", res)
		}
		if r, c := fx.countsOf(fx.id); r != 2 || c != 1 {
			t.Fatalf("after the retry: %d receipts, %d claims", r, c)
		}
	})
}

// Ordinary data-integrity cases after the matching comparison are never
// acknowledged and store nothing: stored evidence that does not resolve
// consistently (a receipt under the claim's grant with no claim) and a
// stored activity gone when the claim's transaction reads it under its
// lock. PostInbox answers 503 with Retry-After; PostInboxBatch answers the
// whole batch 503 with no results, keeping its earlier entry stored. Once
// the evidence is consistent again, the sender's retry stores the claim.
func TestClaimIntake_IntegrityFailuresAreRetried(t *testing.T) {
	cases := []struct {
		name  string
		setup func(fx *claimFx) (*inbox.Handler, func())
	}{
		{"inconsistent evidence", func(fx *claimFx) (*inbox.Handler, func()) {
			// bob's receipt, with the matching digest, but no claim.
			fx.exec(`INSERT INTO federation_inbox_conversation_receipts (inbox_id, grant_activity_uri, logical_digest)
				 SELECT r.inbox_id, $2, r.logical_digest FROM federation_inbox_conversation_receipts r
				 JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1 AND r.grant_activity_uri = $3`, fx.id, fx.grant2, fx.grant1)
			return fx.handler, func() {
				fx.exec(`DELETE FROM federation_inbox_conversation_receipts r USING federation_inbox i
					 WHERE i.id = r.inbox_id AND i.activity_uri = $1 AND r.grant_activity_uri = $2`, fx.id, fx.grant2)
			}
		}},
		{"a primary gone under the lock", func(fx *claimFx) (*inbox.Handler, func()) {
			return fx.claimFailingHandler(true), func() {}
		}},
	}
	for _, c := range cases {
		for _, entry := range []string{"single", "batch"} {
			t.Run(c.name+"/"+entry, func(t *testing.T) {
				fx := newClaimFx(t)
				h, repair := c.setup(fx)
				row, receipts, claims := fx.intakeOf(fx.id)
				second := fx.under(fx.grant2)
				var sibling []byte
				if entry == "single" {
					rr := httptest.NewRecorder()
					h.PostInbox(rr, fx.newSignedRequest(second))
					if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
						t.Fatalf("%d (Retry-After %q) %s; want 503 with Retry-After", rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
					}
				} else {
					sibling = fx.comment(fx.newID(), fx.grant1, fx.post)
					rr := fx.postBatchTo(h, sibling, second)
					if rr.Code != http.StatusServiceUnavailable || strings.Contains(rr.Body.String(), `"results"`) {
						t.Fatalf("%d %s; want a whole-batch 503 with no results", rr.Code, rr.Body.String())
					}
					if r, ok := fx.storedRow(activityIDOf(t, sibling)); !ok || r.Status != "pending" {
						t.Fatalf("the earlier entry: stored %v %q; want it kept", ok, r.Status)
					}
				}
				if r2, rc, cl := fx.intakeOf(fx.id); r2 != row || rc != receipts || cl != claims {
					t.Fatal("a refused claim write changed what is stored")
				}
				if _, n := fx.countsOf(fx.id); n != 0 {
					t.Fatalf("%d claims; want none", n)
				}

				repair()
				if entry == "single" {
					code, _, _ := fx.deliver("single", second)
					wantReplay(t, "the retry", "single", code, "", "")
				} else {
					res := fx.postBatch(sibling, second)
					if res[0].Status != "replayed" || res[1].ActivityURI != fx.id || res[1].Status != "replayed" {
						t.Fatalf("the retry: %+v", res)
					}
				}
				if r, n := fx.countsOf(fx.id); r != 2 || n != 1 {
					t.Fatalf("after the retry: %d receipts, %d claims", r, n)
				}
			})
		}
	}
}

// --- exact withdrawal admission (#1608, rev1448) ---------------------------

// commentDelete is a signed retraction of the comment comment by actor
// under audience.
func (fx *claimFx) commentDelete(id, comment, audience, actor string) []byte {
	fx.t.Helper()
	return fx.signed(map[string]any{
		"@context": federation.ContextV1, "type": "Delete", "id": id, "actor": actor,
		"published": time.Now().UTC().Format(time.RFC3339Nano), "object": comment, "object_type": "Note",
		federation.MemberAudience: audience,
		"signature":               map[string]string{"type": "Ed25519", "publicKey": actor + "#main-key", "value": "AAAAAAAAAAAA"},
	})
}

// endGrant ends grant (revoked); downgradeGrant leaves it live at view.
func (fx *claimFx) endGrant(grant string) {
	fx.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant)
}

func (fx *claimFx) downgradeGrant(grant string) {
	fx.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant)
}

// commentState is each grant's association of the received comment
// activity, as "grant=deleted", sorted, and the comment row's own
// mirrored columns as text.
func (fx *claimFx) commentState(activity string) (assoc []string, root string) {
	fx.t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT a.grant_activity_uri || '=' || (a.deleted_at IS NOT NULL)::text
		 FROM federation_received_comment_associations a JOIN federation_received_post_comments c ON c.id = a.comment_id
		 WHERE c.peer_id = $1 AND c.activity_uri = $2 ORDER BY 1`, fx.peerID, activity)
	if err != nil {
		fx.t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			fx.t.Fatal(err)
		}
		assoc = append(assoc, s)
	}
	rows.Close()
	if err := fx.pool.QueryRow(context.Background(), `SELECT jsonb_build_object('grant', grant_activity_uri, 'content', content,
		 'deleted', deleted_at IS NOT NULL, 'by', deleted_activity_uri)::text FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2`,
		fx.peerID, activity).Scan(&root); err != nil {
		fx.t.Fatal(err)
	}
	return assoc, root
}

// likeState is each grant's association of the received Like, as
// "grant=undone", sorted, and the Like row's own mirrored columns.
func (fx *claimFx) likeState(activity string) (assoc []string, root string) {
	fx.t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT a.grant_activity_uri || '=' || (a.undone_at IS NOT NULL)::text
		 FROM federation_received_conversation_like_associations a JOIN federation_received_conversation_likes l ON l.id = a.like_id
		 WHERE l.peer_id = $1 AND l.activity_uri = $2 ORDER BY 1`, fx.peerID, activity)
	if err != nil {
		fx.t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			fx.t.Fatal(err)
		}
		assoc = append(assoc, s)
	}
	rows.Close()
	if err := fx.pool.QueryRow(context.Background(), `SELECT jsonb_build_object('grant', grant_activity_uri, 'undone', undone_at IS NOT NULL,
		 'by', undo_activity_uri)::text FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $2`,
		fx.peerID, activity).Scan(&root); err != nil {
		fx.t.Fatal(err)
	}
	return assoc, root
}

func wantAccepted(t *testing.T, what, entry string, code int, status, reason string) {
	t.Helper()
	if entry == "single" && code != http.StatusAccepted || entry == "batch" && (status != "accepted" || reason != "") {
		t.Fatalf("%s through %s: %d %q %q; want accepted", what, entry, code, status, reason)
	}
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// commentUnderBoth is the fixture's comment applied under alice's grant
// by its stored activity and under bob's by its claim, through the
// production intake and RunOnce.
func (fx *claimFx) commentUnderBoth(t *testing.T) {
	t.Helper()
	code, _, _ := fx.deliver("single", fx.under(fx.grant2))
	wantReplay(t, "the comment under bob's grant", "single", code, "", "")
	if p, _, _ := fx.runOnce(); p != 2 {
		t.Fatalf("RunOnce processed %d; want the comment and its claim", p)
	}
}

// A retraction of a comment under a peer-wide grant no longer open to
// comments (ended, or live but downgraded to view) is admitted, by each
// entry point, for the comment the same actor's association holds under
// exactly that grant, also when the comment was first stored under the
// other grant; dispatch then retracts that grant's association only, and
// the other grant's association and the comment's own row are untouched.
// Another actor, and a comment known only under the other grant, are
// refused (audience_refused) with nothing stored. Under the comment's
// first grant, ended, its own retraction is still admitted (the legacy
// case); under a live comment grant without the association, the early
// retraction is admitted as before.
func TestWithdrawalAdmission_CommentRetraction(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		for _, change := range []string{"ended", "downgraded"} {
			t.Run(entry+"/"+change, func(t *testing.T) {
				fx := newClaimFx(t)
				fx.commentUnderBoth(t)
				_, root := fx.commentState(fx.id)
				if change == "ended" {
					fx.endGrant(fx.grant2)
				} else {
					fx.downgradeGrant(fx.grant2)
				}

				// Another actor, under that grant: refused, nothing stored.
				wrong := fx.newID()
				code, status, reason := fx.deliver(entry, fx.commentDelete(wrong, fx.id, fx.grant2, fx.bob()))
				wantRefused(t, "another actor's retraction", entry, code, status, reason, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
				if fx.countRows(wrong) != 0 {
					t.Fatal("a refused retraction was stored")
				}

				// The same actor's, under that grant: admitted and applied to
				// that grant's association only.
				del := fx.newID()
				code, status, reason = fx.deliver(entry, fx.commentDelete(del, fx.id, fx.grant2, fx.alice()))
				wantAccepted(t, "the retraction under the "+change+" successor", entry, code, status, reason)
				fx.mustDispatch(del, inbox.OutcomeProcessed)
				assoc, root2 := fx.commentState(fx.id)
				if want := []string{fx.grant1 + "=false", fx.grant2 + "=true"}; !sameStrings(assoc, want) && !sameStrings(assoc, []string{want[1], want[0]}) {
					t.Fatalf("associations %v; want %v", assoc, want)
				}
				if root2 != root {
					t.Fatalf("the comment row changed\nbefore %s\nafter  %s", root, root2)
				}
			})
		}
		t.Run(entry+"/known only under the other grant", func(t *testing.T) {
			fx := newClaimFx(t)
			fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
			fx.endGrant(fx.grant2)
			del := fx.newID()
			code, status, reason := fx.deliver(entry, fx.commentDelete(del, fx.id, fx.grant2, fx.alice()))
			wantRefused(t, "a comment known only under alice's grant", entry, code, status, reason, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
			if fx.countRows(del) != 0 {
				t.Fatal("a refused retraction was stored")
			}
			if assoc, _ := fx.commentState(fx.id); !sameStrings(assoc, []string{fx.grant1 + "=false"}) {
				t.Fatalf("associations %v", assoc)
			}
		})
		t.Run(entry+"/its first grant ended", func(t *testing.T) {
			fx := newClaimFx(t)
			fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
			fx.endGrant(fx.grant1)
			del := fx.newID()
			code, status, reason := fx.deliver(entry, fx.commentDelete(del, fx.id, fx.grant1, fx.alice()))
			wantAccepted(t, "the retraction under the ended first grant", entry, code, status, reason)
			fx.mustDispatch(del, inbox.OutcomeProcessed)
			if assoc, _ := fx.commentState(fx.id); !sameStrings(assoc, []string{fx.grant1 + "=true"}) {
				t.Fatalf("associations %v", assoc)
			}
		})
		t.Run(entry+"/early under a live grant", func(t *testing.T) {
			fx := newClaimFx(t)
			fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
			del := fx.newID()
			code, status, reason := fx.deliver(entry, fx.commentDelete(del, fx.id, fx.grant2, fx.alice()))
			wantAccepted(t, "the early retraction under bob's live grant", entry, code, status, reason)
			fx.mustDispatch(del, inbox.OutcomeProcessed)
			if assoc, _ := fx.commentState(fx.id); !sameStrings(assoc, []string{fx.grant1 + "=false"}) {
				t.Fatalf("associations %v; want alice's untouched", assoc)
			}
		})
	}
}

// likeUnderBoth is a conversation Like by alice stored under alice's grant
// and applied under both grants (its claim under bob's), through the
// production intake and RunOnce.
func (fx *claimFx) likeUnderBoth(t *testing.T) string {
	t.Helper()
	id := fx.newID()
	like := fx.convLike(id, fx.grant1, fx.post, fx.alice(), time.Now())
	fx.receive(like, http.StatusAccepted)
	code, _, _ := fx.deliver("single", fx.resigned(like, map[string]any{federation.MemberAudience: fx.grant2}))
	wantReplay(t, "the Like under bob's grant", "single", code, "", "")
	// The fixture's own comment is pending too: one pass processes it, the
	// Like and the Like's claim.
	fx.runOnce()
	if st, _ := fx.claimStatus(id, fx.grant2); fx.statusOf(id) != "processed" || st != "processed" {
		t.Fatalf("the Like %s, its claim %s; want both processed", fx.statusOf(id), st)
	}
	return id
}

// An Undo of a conversation Like, by each entry point:
//   - under an applied grant downgraded or ended, it is admitted for the
//     Like the same actor's association holds under exactly that grant,
//     although the Like was first stored under the other grant, and undoes
//     that association only;
//   - for the same actor's Like accepted under alice's grant but not
//     applied under bob's, it is bob's early Undo under his live comment
//     grant (the Like proven of the same post), recorded for that grant
//     only; under bob's grant downgraded to view it is audience_refused;
//   - another actor's, and one under a live comment grant of another post,
//     are conversation_invalid; under a still pending aa:Share of the same
//     post, a known Like is conversation_invalid, as before.
//
// Nothing refused is stored, and alice's association is never touched.
func TestWithdrawalAdmission_LikeUndo(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		for _, change := range []string{"ended", "downgraded"} {
			t.Run(entry+"/exact association, "+change, func(t *testing.T) {
				fx := newClaimFx(t)
				like := fx.likeUnderBoth(t)
				_, root := fx.likeState(like)
				if change == "ended" {
					fx.endGrant(fx.grant2)
				} else {
					fx.downgradeGrant(fx.grant2)
				}
				wrong := fx.newID()
				code, status, reason := fx.deliver(entry, fx.convUndo(wrong, like, fx.grant2, fx.bob()))
				wantRefused(t, "another actor's Undo", entry, code, status, reason, http.StatusBadRequest, federation.InboxStatusConversationInvalid)
				if fx.countRows(wrong) != 0 {
					t.Fatal("a refused Undo was stored")
				}
				undo := fx.newID()
				code, status, reason = fx.deliver(entry, fx.convUndo(undo, like, fx.grant2, fx.alice()))
				wantAccepted(t, "the Undo under the "+change+" successor", entry, code, status, reason)
				fx.mustDispatch(undo, inbox.OutcomeProcessed)
				assoc, root2 := fx.likeState(like)
				if !sameStrings(assoc, []string{fx.grant1 + "=false", fx.grant2 + "=true"}) && !sameStrings(assoc, []string{fx.grant2 + "=true", fx.grant1 + "=false"}) {
					t.Fatalf("associations %v; want bob's undone only", assoc)
				}
				if root2 != root {
					t.Fatalf("the Like row changed\nbefore %s\nafter  %s", root, root2)
				}
			})
		}
		t.Run(entry+"/early under the other live grant", func(t *testing.T) {
			fx := newClaimFx(t)
			like := fx.newID()
			fx.receive(fx.convLike(like, fx.grant1, fx.post, fx.alice(), time.Now()), http.StatusAccepted)
			fx.mustDispatch(like, inbox.OutcomeProcessed)
			undo := fx.newID()
			code, status, reason := fx.deliver(entry, fx.convUndo(undo, like, fx.grant2, fx.alice()))
			wantAccepted(t, "bob's early Undo", entry, code, status, reason)
			fx.mustDispatch(undo, inbox.OutcomeProcessed)
			if assoc, _ := fx.likeState(like); !sameStrings(assoc, []string{fx.grant1 + "=false"}) {
				t.Fatalf("associations %v; want alice's untouched", assoc)
			}
			var tombs int
			if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_conversation_like_tombstones
				 WHERE peer_id = $1 AND original_activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4`,
				fx.peerID, like, fx.alice(), fx.grant2).Scan(&tombs); err != nil || tombs != 1 {
				t.Fatalf("%d tombstones for bob's grant (%v); want one", tombs, err)
			}
		})
		t.Run(entry+"/early under the other grant downgraded", func(t *testing.T) {
			fx := newClaimFx(t)
			like := fx.newID()
			fx.receive(fx.convLike(like, fx.grant1, fx.post, fx.alice(), time.Now()), http.StatusAccepted)
			fx.mustDispatch(like, inbox.OutcomeProcessed)
			fx.downgradeGrant(fx.grant2)
			undo := fx.newID()
			code, status, reason := fx.deliver(entry, fx.convUndo(undo, like, fx.grant2, fx.alice()))
			wantRefused(t, "an early Undo under a view grant", entry, code, status, reason, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
			if fx.countRows(undo) != 0 {
				t.Fatal("a refused Undo was stored")
			}
		})
		t.Run(entry+"/another post's grant", func(t *testing.T) {
			fx := newClaimFx(t)
			like := fx.newID()
			fx.receive(fx.convLike(like, fx.grant1, fx.post, fx.alice(), time.Now()), http.StatusAccepted)
			fx.mustDispatch(like, inbox.OutcomeProcessed)
			otherPost, otherGrant := fx.newPost(), fx.newID()
			fx.receive(fx.share(otherGrant, otherPost, "comment", fx.snap(otherPost, fx.alice(), time.Now().UTC().Add(time.Hour).Truncate(time.Second), "Quay")), http.StatusAccepted)
			fx.mustDispatch(otherGrant, inbox.OutcomeProcessed)
			undo := fx.newID()
			code, status, reason := fx.deliver(entry, fx.convUndo(undo, like, otherGrant, fx.alice()))
			wantRefused(t, "an Undo under another post's grant", entry, code, status, reason, http.StatusBadRequest, federation.InboxStatusConversationInvalid)
			if fx.countRows(undo) != 0 {
				t.Fatal("a refused Undo was stored")
			}
		})
		t.Run(entry+"/a pending aa:Share", func(t *testing.T) {
			fx := newClaimFx(t)
			like := fx.newID()
			fx.receive(fx.convLike(like, fx.grant1, fx.post, fx.alice(), time.Now()), http.StatusAccepted)
			fx.mustDispatch(like, inbox.OutcomeProcessed)
			pending := fx.newID()
			fx.receive(fx.shareEnvelope(federation.ActivityAAShare, pending, fx.post, map[string]any{"actor": fx.bob(),
				"object_kind": "post", "target_peer": shareLocal, "scope": "comment"}), http.StatusAccepted)
			undo := fx.newID()
			code, status, reason := fx.deliver(entry, fx.convUndo(undo, like, pending, fx.alice()))
			wantRefused(t, "a known Like under a pending aa:Share", entry, code, status, reason, http.StatusBadRequest, federation.InboxStatusConversationInvalid)
			if fx.countRows(undo) != 0 {
				t.Fatal("a refused Undo was stored")
			}
		})
	}
}

// --- exact claim dependency (#1608, rev1449) -------------------------------

// hold keeps activity's primary row pending behind a wait of its own an
// hour out (neither applied nor refused), so its claim applies first, or a
// received aa:Share stays pending; release lets it be dispatched again.
func (fx *claimFx) hold(activity string) {
	fx.exec(`INSERT INTO federation_conversation_waits (inbox_id, peer_id, reason, waiting_for, grant_activity_uri, not_before, expires_at)
		 SELECT id, peer_id, 'awaiting_parent', $3, COALESCE(envelope_json->>'aa:audience', activity_uri), now() + interval '1 hour', now() + interval '2 hours'
		 FROM federation_inbox WHERE peer_id = $1 AND activity_uri = $2`, fx.peerID, activity, fx.newID())
}

func (fx *claimFx) release(activity string) {
	fx.exec(`DELETE FROM federation_conversation_waits w USING federation_inbox i
		 WHERE w.inbox_id = i.id AND i.peer_id = $1 AND i.activity_uri = $2`, fx.peerID, activity)
}

// edit is a signed edit of the comment comment under audience by actor.
func (fx *claimFx) edit(id, comment, audience, actor, content string) []byte {
	fx.t.Helper()
	return fx.signed(map[string]any{
		"@context": federation.ContextV1, "type": "Update", "id": id, "actor": actor,
		"published": time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano), "object": comment, "object_type": "Note",
		"content": content, federation.MemberAudience: audience,
		"signature": map[string]string{"type": "Ed25519", "publicKey": actor + "#main-key", "value": "AAAAAAAAAAAA"},
	})
}

// shown is what grant's association of the comment activity shows.
func (fx *claimFx) shown(activity, grant string) string {
	fx.t.Helper()
	var content string
	if err := fx.pool.QueryRow(context.Background(), `SELECT a.content FROM federation_received_comment_associations a
		 JOIN federation_received_post_comments c ON c.id = a.comment_id
		 WHERE c.peer_id = $1 AND c.activity_uri = $2 AND a.grant_activity_uri = $3`, fx.peerID, activity, grant).Scan(&content); err != nil {
		fx.t.Fatalf("%s under %s: %v", activity, grant, err)
	}
	return content
}

// The parent's claim (bob's grant) applies before its own first delivery
// (alice's grant, held pending): the logical comment exists, associated
// under bob's grant only. A reply and an edit under alice's grant, delivered
// by each entry point, then wait for the parent's exact pending delivery
// under alice's grant (awaiting_parent, awaiting_original) instead of being
// refused; bob's edit of alice's comment is refused. Once the parent's
// first delivery is released and applies under alice's grant, its wake lets
// the reply apply there (and only there) and the edit change alice's
// association only.
func TestExactDependency_ClaimFirstThenPrimary(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		t.Run(entry, func(t *testing.T) {
			fx := newClaimFx(t)
			fx.hold(fx.id)
			code, _, _ := fx.deliver("single", fx.under(fx.grant2))
			wantReplay(t, "the parent under bob's grant", "single", code, "", "")
			fx.runOnce()
			if g := fx.associations(fx.id); len(g) != 1 || g[0] != fx.grant2 || fx.statusOf(fx.id) != "pending" {
				t.Fatalf("parent: associations %v, first delivery %s; want bob's only, alice's pending", g, fx.statusOf(fx.id))
			}

			reply, ed, wrong := fx.newID(), fx.newID(), fx.newID()
			for _, env := range [][]byte{fx.reply(reply, fx.grant1, fx.id), fx.edit(ed, fx.id, fx.grant1, fx.alice(), "Edited under alice's grant."),
				fx.edit(wrong, fx.id, fx.grant1, fx.bob(), "Not bob's comment.")} {
				code, status, reason := fx.deliver(entry, env)
				wantAccepted(t, "a delivery under alice's grant", entry, code, status, reason)
			}
			fx.mustDispatch(reply, inbox.OutcomeDeferred)
			fx.mustDispatch(ed, inbox.OutcomeDeferred)
			fx.rejectedWith(wrong, federation.InboxStatusConversationInvalid)
			for _, w := range []string{reply, ed} {
				if g, on, nb, ok := fx.primaryWait(w); !ok || g != fx.grant1 || on != fx.id || !nb.After(time.Now()) {
					t.Fatalf("%s waits %v under %q for %q until %v; want alice's grant, the parent", w, ok, g, on, nb)
				}
			}
			if r, _, _, ok := fx.wait(reply); !ok || r != "awaiting_parent" {
				t.Fatalf("the reply's wait: %q", r)
			}
			if r, _, _, ok := fx.wait(ed); !ok || r != "awaiting_original" {
				t.Fatalf("the edit's wait: %q", r)
			}

			fx.release(fx.id)
			fx.runOnce() // the parent applies under alice's grant and wakes its dependents
			if g := fx.associations(fx.id); len(g) != 2 {
				t.Fatalf("parent associations %v; want both grants", g)
			}
			fx.runOnce()
			if fx.statusOf(reply) != "processed" || fx.statusOf(ed) != "processed" {
				t.Fatalf("after the parent applied: reply %s, edit %s", fx.statusOf(reply), fx.statusOf(ed))
			}
			if g := fx.associations(reply); len(g) != 1 || g[0] != fx.grant1 {
				t.Fatalf("reply associations %v; want alice's only", g)
			}
			if a, b := fx.shown(fx.id, fx.grant1), fx.shown(fx.id, fx.grant2); a != "Edited under alice's grant." || b != "Nice lighting." {
				t.Fatalf("alice's association shows %q, bob's %q", a, b)
			}
		})
	}
}

// The parent applied under alice's grant first; its claim under bob's
// grant is stored and pending. A reply under bob's grant waits for that
// exact claim, while a reply under alice's grant applies at once; the
// claim's apply wakes the waiting reply, which then applies under bob's
// grant only.
func TestExactDependency_PrimaryFirstThenClaim(t *testing.T) {
	fx := newClaimFx(t)
	fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
	code, _, _ := fx.deliver("single", fx.under(fx.grant2))
	wantReplay(t, "the parent under bob's grant", "single", code, "", "")
	underBob, underAlice := fx.newID(), fx.newID()
	fx.receive(fx.reply(underBob, fx.grant2, fx.id), http.StatusAccepted)
	fx.receive(fx.reply(underAlice, fx.grant1, fx.id), http.StatusAccepted)
	fx.mustDispatch(underBob, inbox.OutcomeDeferred)
	fx.mustDispatch(underAlice, inbox.OutcomeProcessed)
	if g, on, _, ok := fx.primaryWait(underBob); !ok || g != fx.grant2 || on != fx.id {
		t.Fatalf("bob's reply waits %v under %q for %q", ok, g, on)
	}

	fx.runOnce() // the claim applies under bob's grant and wakes bob's reply
	if s := fx.stateOf(fx.id); s.status != "processed" {
		t.Fatalf("the parent's claim: %+v", s)
	}
	fx.runOnce()
	if fx.statusOf(underBob) != "processed" {
		t.Fatalf("bob's reply: %s", fx.statusOf(underBob))
	}
	if g := fx.associations(underBob); len(g) != 1 || g[0] != fx.grant2 {
		t.Fatalf("bob's reply associations %v", g)
	}
	if g := fx.associations(underAlice); len(g) != 1 || g[0] != fx.grant1 {
		t.Fatalf("alice's reply associations %v", g)
	}
}

// What is not this grant's own pending delivery of the parent is decided
// as before or refused, never waited for on another grant's proof:
//   - the parent applied under alice's grant and never delivered under
//     bob's: a reply under bob's grant is refused;
//   - its claim under bob's grant rejected, or processed without an
//     association: refused (the latter fails closed);
//   - the parent's first delivery (alice's grant) rejected while its claim
//     under bob's grant is pending, with no logical comment yet: a reply
//     under bob's grant waits for that claim, one under alice's grant is
//     refused;
//   - a parent that is a comment on another post: refused.
func TestExactDependency_RefusalsAndIsolation(t *testing.T) {
	ctx := context.Background()
	replyUnder := func(fx *claimFx, grant, parent string) string {
		id := fx.newID()
		fx.receive(fx.reply(id, grant, parent), http.StatusAccepted)
		return id
	}
	t.Run("never delivered under this grant", func(t *testing.T) {
		fx := newClaimFx(t)
		fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
		fx.rejectedWith(replyUnder(fx, fx.grant2, fx.id), federation.InboxStatusConversationInvalid)
	})
	for _, settle := range []inbox.ClaimStatus{inbox.ClaimRejected, inbox.ClaimProcessed} {
		t.Run("its claim "+string(settle), func(t *testing.T) {
			fx := newClaimFx(t)
			fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
			code, _, _ := fx.deliver("single", fx.under(fx.grant2))
			wantReplay(t, "the parent under bob's grant", "single", code, "", "")
			var reason federation.InboxStatus
			if settle == inbox.ClaimRejected {
				reason = federation.InboxStatusAudienceRefused
			}
			if out, err := fx.d.SettleConversationClaim(ctx, fx.claimNow(fx.id), settle, reason, "settled by the test"); err != nil || out != inbox.ClaimWritten {
				t.Fatalf("settle: %v %v", out, err)
			}
			fx.rejectedWith(replyUnder(fx, fx.grant2, fx.id), federation.InboxStatusConversationInvalid)
		})
	}
	t.Run("the first delivery refused, the claim pending", func(t *testing.T) {
		fx := newClaimFx(t)
		code, _, _ := fx.deliver("single", fx.under(fx.grant2))
		wantReplay(t, "the parent under bob's grant", "single", code, "", "")
		fx.parked(fx.id)
		fx.mustDispatch(replyUnder(fx, fx.grant2, fx.id), inbox.OutcomeDeferred)
		fx.rejectedWith(replyUnder(fx, fx.grant1, fx.id), federation.InboxStatusConversationInvalid)
	})
	t.Run("a comment on another post", func(t *testing.T) {
		fx := newClaimFx(t)
		otherPost, otherGrant := fx.newPost(), fx.newID()
		fx.receive(fx.share(otherGrant, otherPost, "comment", fx.snap(otherPost, fx.alice(), time.Now().UTC().Add(time.Hour).Truncate(time.Second), "Quay")), http.StatusAccepted)
		fx.mustDispatch(otherGrant, inbox.OutcomeProcessed)
		other := fx.newID()
		fx.receive(fx.comment(other, otherGrant, otherPost), http.StatusAccepted)
		fx.mustDispatch(other, inbox.OutcomeProcessed)
		fx.rejectedWith(replyUnder(fx, fx.grant1, other), federation.InboxStatusConversationInvalid)
	})
}

// --- the parent read across a concurrent apply (#1608, rev1450) -------------

// parentReadSQL is the one statement the receiver reads a reply's parent
// with (receivedposts parentUnder), as the boundary tracer recognises it.
const parentReadSQL = "FROM (VALUES (1)) AS one (x)"

type boundaryKey struct{}

// boundaryTracer runs at once, on its own pool's connection and before (or
// after) that connection's statement matching match, a callback that
// commits elsewhere: a deterministic concurrent commit at exactly that
// statement boundary.
type boundaryTracer struct {
	match         string
	before, after func()
	fired         atomic.Bool
}

func (b *boundaryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(d.SQL, b.match) || b.fired.Swap(true) {
		return ctx
	}
	if b.before != nil {
		b.before()
	}
	return context.WithValue(ctx, boundaryKey{}, true)
}

func (b *boundaryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(boundaryKey{}) != nil && b.after != nil {
		b.after()
	}
}

// tracedService is the production receiver over its own pool of the
// fixture's database, whose connections run tr.
func (fx *claimFx) tracedService(tr *boundaryTracer) receivedposts.Service {
	fx.t.Helper()
	cfg := fx.pool.Config()
	cfg.ConnConfig.Tracer = tr
	cfg.MaxConns = 2
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(p.Close)
	return receivedposts.Service{Pool: p}
}

// A reply under bob's grant whose parent is applied under alice's grant and
// pending as bob's claim, while that claim's apply commits concurrently at
// the parent read's boundary:
//   - the two separate reads an earlier draft made (the association, then
//     the claim's status) straddle that commit and read "no association"
//     and then "processed", the pair that draft refused for good, although
//     the parent was by then associated (shown on the database directly);
//   - the receiver's one-statement read with the commit just before it
//     reads the parent associated, and the reply is stored and associated
//     under bob's grant (the normal write, not an early return);
//   - with the commit just after it, it reads the claim still pending, and
//     the reply waits for it (awaiting_parent) rather than being refused;
//     the claim's apply then wakes it (TestExactDependency_PrimaryFirstThenClaim).
func TestExactDependency_ParentAppliedAtTheReadBoundary(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*claimFx, string, *federation.Envelope) {
		fx := newClaimFx(t)
		fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
		code, _, _ := fx.deliver("single", fx.under(fx.grant2))
		wantReplay(t, "the parent under bob's grant", "single", code, "", "")
		id := fx.newID()
		env, err := federation.Unmarshal(fx.reply(id, fx.grant2, fx.id))
		if err != nil {
			t.Fatal(err)
		}
		return fx, id, env
	}
	applyClaim := func(fx *claimFx) func() {
		return func() {
			fx.runOnce()
			if s := fx.stateOf(fx.id); s.status != "processed" {
				fx.t.Errorf("the concurrent claim apply: %+v", s)
			}
		}
	}

	t.Run("two separate reads straddle the commit", func(t *testing.T) {
		fx, _, _ := setup(t)
		tx, err := fx.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var associated bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_comment_associations a
			   WHERE a.comment_id = c.id AND a.grant_activity_uri = $3)
			 FROM federation_received_post_comments c WHERE c.peer_id = $1 AND c.activity_uri = $2`,
			fx.peerID, fx.id, fx.grant2).Scan(&associated); err != nil {
			t.Fatal(err)
		}
		applyClaim(fx)()
		var status string
		if err := tx.QueryRow(ctx, `SELECT c.status FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id
			 WHERE i.peer_id = $1 AND i.activity_uri = $2 AND c.grant_activity_uri = $3`, fx.peerID, fx.id, fx.grant2).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if associated || status != "processed" {
			t.Fatalf("the separate reads: associated %v, claim %q; want the inconsistent pair (false, processed)", associated, status)
		}
		if g := fx.associations(fx.id); len(g) != 2 {
			t.Fatalf("the parent after the commit: %v; want both grants", g)
		}
	})
	t.Run("committed just before the read", func(t *testing.T) {
		fx, id, env := setup(t)
		tr := &boundaryTracer{match: parentReadSQL}
		tr.before = applyClaim(fx)
		dec, err := fx.tracedService(tr).ApplyComment(ctx, fx.peerID, env)
		if err != nil || !dec.Applied || !tr.fired.Load() {
			t.Fatalf("the reply: %+v %v (boundary fired %v); want applied", dec, err, tr.fired.Load())
		}
		if g := fx.associations(id); len(g) != 1 || g[0] != fx.grant2 {
			t.Fatalf("the reply's associations %v; want bob's grant", g)
		}
		var parent *string
		if err := fx.pool.QueryRow(ctx, `SELECT parent_activity_uri FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2`,
			fx.peerID, id).Scan(&parent); err != nil || parent == nil || *parent != fx.id {
			t.Fatalf("the stored reply's parent %v (%v)", parent, err)
		}
	})
	t.Run("committed just after the read", func(t *testing.T) {
		fx, id, env := setup(t)
		tr := &boundaryTracer{match: parentReadSQL}
		tr.after = applyClaim(fx)
		dec, err := fx.tracedService(tr).ApplyComment(ctx, fx.peerID, env)
		if err != nil || dec.Applied || dec.Refused != "" || dec.Wait != "awaiting_parent" || dec.WaitingFor != fx.id || !tr.fired.Load() {
			t.Fatalf("the reply: %+v %v (boundary fired %v); want awaiting_parent on the parent", dec, err, tr.fired.Load())
		}
		if g := fx.associations(id); len(g) != 0 {
			t.Fatalf("the waiting reply was stored: %v", g)
		}
		if g := fx.associations(fx.id); len(g) != 2 {
			t.Fatalf("the parent after the commit: %v; want both grants", g)
		}
	})
}

// --- second-grant claims of follow-ups (#1608, rev1451) --------------------

func (fx *claimFx) carol() string { return fx.peerURL + "/users/carol" }

// extraGrant is a grant of the fixture's post by another grantor, received and
// applied through the production path: "view" (peer-wide at view scope),
// "named" (at comment scope, bound to one user) or "asset" (a peer-wide
// comment grant of an asset, not of the post); "pending" is an eligible
// peer-wide comment aa:Share of the post, received and not applied.
func (fx *claimFx) extraGrant(kind string) string {
	fx.t.Helper()
	// Each kind has its own grantor, or its own object, so no two of them
	// are one tuple (a later one would supersede an earlier one).
	grantor := fx.carol()
	if kind == "named" || kind == "pending" {
		grantor = fx.peerURL + "/users/dave"
	}
	fx.actorKeys.mu.Lock()
	fx.actorKeys.keys[grantor] = fx.actorKeys.keys[fx.alice()]
	fx.actorKeys.mu.Unlock()
	id := fx.newID()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post := map[string]any{"actor": grantor, "object_kind": "post", "target_peer": shareLocal, "scope": "comment",
		federation.MemberPost: fx.snap(fx.post, fx.alice(), base, "Harbour")}
	switch kind {
	case "view":
		post["scope"] = "view"
		fx.receive(fx.shareEnvelope(federation.ActivityAAShare, id, fx.post, post), http.StatusAccepted)
	case "named", "pending":
		fx.receive(fx.shareEnvelope(federation.ActivityAAShare, id, fx.post, post), http.StatusAccepted)
	case "asset":
		fx.receive(fx.shareEnvelope(federation.ActivityAAShare, id, fx.peerURL+"/assets/"+uuid.NewString(),
			grantMembers(map[string]any{"actor": fx.carol(), "scope": "comment"})), http.StatusAccepted)
	}
	if kind == "pending" {
		return id
	}
	fx.mustDispatch(id, inbox.OutcomeProcessed)
	if kind == "named" {
		fx.exec(`UPDATE federation_inbound_grants SET target_user_uri = $3 WHERE peer_id = $1 AND grant_activity_uri = $2`,
			fx.peerID, id, shareLocal+"/users/one")
	}
	return id
}

// claimWaitOf is activity's claim under grant: its status and wait reason.
func (fx *claimFx) claimWaitOf(activity, grant string) (status string, wait *string) {
	fx.t.Helper()
	if err := fx.pool.QueryRow(context.Background(), `SELECT c.status, c.wait_reason FROM federation_inbox_conversation_claims c
		 JOIN federation_inbox i ON i.id = c.inbox_id WHERE i.activity_uri = $1 AND c.grant_activity_uri = $2`, activity, grant).Scan(&status, &wait); err != nil {
		fx.t.Fatal(err)
	}
	return status, wait
}

// secondReplay delivers env again under grant by entry and wants the
// replay answer with exactly one claim stored beside its first receipt, and
// its first delivery's row unchanged.
func (fx *claimFx) secondReplay(t *testing.T, entry string, env []byte, grant string) []byte {
	t.Helper()
	id := activityIDOf(t, env)
	row, _, _ := fx.intakeOf(id)
	second := fx.resigned(env, map[string]any{federation.MemberAudience: grant})
	for i := 0; i < 2; i++ { // the claim, then its exact replay
		code, status, reason := fx.deliver(entry, second)
		wantReplay(t, "the follow-up under the second grant", entry, code, status, reason)
	}
	if r, c := fx.countsOf(id); r != 2 || c != 1 {
		t.Fatalf("%s: %d receipts, %d claims; want the first receipt, the second grant's receipt and one claim", id, r, c)
	}
	if r2, _, _ := fx.intakeOf(id); r2 != row {
		t.Fatalf("the second grant's delivery changed the first delivery's row")
	}
	return second
}

// An edit of a comment applied under both grants, delivered under each
// (through each entry point for the second), is stored once per grant and
// applied by RunOnce to each grant's association; the exact replay stores
// nothing more, and the first delivery's row and outcome are untouched.
func TestFollowUpClaim_EditUnderTwoGrants(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		t.Run(entry, func(t *testing.T) {
			fx := newClaimFx(t)
			fx.commentUnderBoth(t)
			ed := fx.newID()
			edit := fx.edit(ed, fx.id, fx.grant1, fx.alice(), "Edited under each grant.")
			fx.receive(edit, http.StatusAccepted)
			fx.mustDispatch(ed, inbox.OutcomeProcessed)
			if a, b := fx.shown(fx.id, fx.grant1), fx.shown(fx.id, fx.grant2); a != "Edited under each grant." || b != "Nice lighting." {
				t.Fatalf("after the first edit: alice's %q, bob's %q", a, b)
			}
			fx.secondReplay(t, entry, edit, fx.grant2)
			fx.runOnce()
			if st, _ := fx.claimStatus(ed, fx.grant2); st != "processed" || fx.statusOf(ed) != "processed" {
				t.Fatalf("the edit's claim %s, its first delivery %s", st, fx.statusOf(ed))
			}
			if b := fx.shown(fx.id, fx.grant2); b != "Edited under each grant." {
				t.Fatalf("bob's association shows %q", b)
			}
		})
	}
}

// A retraction of a comment, applied under alice's grant, delivered again
// under bob's grant (through each entry point): while bob's grant is live,
// after it was downgraded to view and after it ended, it is bob's claim,
// and RunOnce retracts bob's association only (the comment row, which shows
// alice's, is untouched by it). With the comment never applied under bob's
// live grant, it is bob's early retraction, recorded for bob's grant only.
func TestFollowUpClaim_RetractionUnderTwoGrants(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		for _, change := range []string{"live", "downgraded", "ended"} {
			t.Run(entry+"/"+change, func(t *testing.T) {
				fx := newClaimFx(t)
				fx.commentUnderBoth(t)
				del := fx.newID()
				d := fx.commentDelete(del, fx.id, fx.grant1, fx.alice())
				fx.receive(d, http.StatusAccepted)
				fx.mustDispatch(del, inbox.OutcomeProcessed)
				_, root := fx.commentState(fx.id)
				switch change {
				case "downgraded":
					fx.downgradeGrant(fx.grant2)
				case "ended":
					fx.endGrant(fx.grant2)
				}
				fx.secondReplay(t, entry, d, fx.grant2)
				fx.runOnce()
				if st, _ := fx.claimStatus(del, fx.grant2); st != "processed" {
					t.Fatalf("the retraction's claim: %s", st)
				}
				assoc, root2 := fx.commentState(fx.id)
				if !sameStrings(assoc, []string{fx.grant1 + "=true", fx.grant2 + "=true"}) && !sameStrings(assoc, []string{fx.grant2 + "=true", fx.grant1 + "=true"}) {
					t.Fatalf("associations %v; want both retracted", assoc)
				}
				if root2 != root {
					t.Fatalf("bob's retraction changed the comment row\nbefore %s\nafter  %s", root, root2)
				}
			})
		}
		t.Run(entry+"/early", func(t *testing.T) {
			fx := newClaimFx(t)
			fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
			del := fx.newID()
			d := fx.commentDelete(del, fx.id, fx.grant1, fx.alice())
			fx.receive(d, http.StatusAccepted)
			fx.mustDispatch(del, inbox.OutcomeProcessed)
			fx.secondReplay(t, entry, d, fx.grant2)
			fx.runOnce()
			if assoc, _ := fx.commentState(fx.id); !sameStrings(assoc, []string{fx.grant1 + "=true"}) {
				t.Fatalf("associations %v; want alice's only, retracted", assoc)
			}
			var tombs int
			if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_comment_tombstones
				 WHERE peer_id = $1 AND original_activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4`,
				fx.peerID, fx.id, fx.alice(), fx.grant2).Scan(&tombs); err != nil || tombs != 1 {
				t.Fatalf("%d early retractions for bob's grant (%v)", tombs, err)
			}
		})
	}
}

// An Undo of a Like applied under both grants, delivered under each
// (through each entry point for the second): while bob's grant is live,
// downgraded or ended, it is bob's claim and undoes bob's association only.
// Its exact replay under bob's grant, and the first delivery's under
// alice's, are still replays after both grants ended. An Undo under bob's
// grant before the Like's own claim there is bob's early Undo, and the
// Like then arrives under bob's grant undone (receipt and dispatch order).
func TestFollowUpClaim_UndoUnderTwoGrants(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		for _, change := range []string{"live", "downgraded", "ended"} {
			t.Run(entry+"/"+change, func(t *testing.T) {
				fx := newClaimFx(t)
				like := fx.likeUnderBoth(t)
				uid := fx.newID()
				undo := fx.convUndo(uid, like, fx.grant1, fx.alice())
				fx.receive(undo, http.StatusAccepted)
				fx.mustDispatch(uid, inbox.OutcomeProcessed)
				switch change {
				case "downgraded":
					fx.downgradeGrant(fx.grant2)
				case "ended":
					fx.endGrant(fx.grant2)
				}
				second := fx.secondReplay(t, entry, undo, fx.grant2)
				fx.runOnce()
				if st, _ := fx.claimStatus(uid, fx.grant2); st != "processed" {
					t.Fatalf("the Undo's claim: %s", st)
				}
				if assoc, _ := fx.likeState(like); !sameStrings(assoc, []string{fx.grant1 + "=true", fx.grant2 + "=true"}) && !sameStrings(assoc, []string{fx.grant2 + "=true", fx.grant1 + "=true"}) {
					t.Fatalf("Like associations %v; want both undone", assoc)
				}
				// Exact replays decide on their own grant's stored delivery,
				// also after both grants ended.
				fx.endGrant(fx.grant1)
				fx.endGrant(fx.grant2)
				for _, env := range [][]byte{second, undo} {
					code, status, reason := fx.deliver(entry, env)
					wantReplay(t, "an exact Undo replay after the grants ended", entry, code, status, reason)
				}
				if r, c := fx.countsOf(uid); r != 2 || c != 1 {
					t.Fatalf("%d receipts, %d claims after the replays", r, c)
				}
			})
		}
		t.Run(entry+"/before the Like's claim", func(t *testing.T) {
			fx := newClaimFx(t)
			lid := fx.newID()
			like := fx.convLike(lid, fx.grant1, fx.post, fx.alice(), time.Now())
			fx.receive(like, http.StatusAccepted)
			fx.mustDispatch(lid, inbox.OutcomeProcessed)
			uid := fx.newID()
			undo := fx.convUndo(uid, lid, fx.grant1, fx.alice())
			fx.receive(undo, http.StatusAccepted)
			fx.mustDispatch(uid, inbox.OutcomeProcessed)
			fx.secondReplay(t, entry, undo, fx.grant2)
			fx.runOnce() // bob's early Undo
			code, _, _ := fx.deliver("single", fx.resigned(like, map[string]any{federation.MemberAudience: fx.grant2}))
			wantReplay(t, "the Like under bob's grant", "single", code, "", "")
			fx.runOnce() // the Like's claim: stored undone under bob's grant
			if assoc, _ := fx.likeState(lid); !sameStrings(assoc, []string{fx.grant1 + "=true", fx.grant2 + "=true"}) && !sameStrings(assoc, []string{fx.grant2 + "=true", fx.grant1 + "=true"}) {
				t.Fatalf("Like associations %v; want both undone", assoc)
			}
		})
	}
}

// A follow-up under a second grant that cannot be eligible is refused at
// receipt, through each entry point, with no receipt or claim added and its
// first delivery untouched: under a view grant, a grant bound to one user
// and a comment grant of an asset (an edit, a retraction and an Undo each,
// audience_refused), and the same follow-up signed by another actor or
// naming another object (other logical content, conversation_invalid).
func TestFollowUpClaim_IneligibleSecondGrantsAreRefused(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		t.Run(entry, func(t *testing.T) {
			fx := newClaimFx(t)
			fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
			ed, del, uid := fx.newID(), fx.newID(), fx.newID()
			follow := map[string][]byte{
				"edit":       fx.edit(ed, fx.id, fx.grant1, fx.alice(), "Edited."),
				"retraction": fx.commentDelete(del, fx.id, fx.grant1, fx.alice()),
				"Undo":       fx.convUndo(uid, fx.newID(), fx.grant1, fx.alice()),
			}
			rows := map[string]string{}
			for _, env := range follow {
				fx.receive(env, http.StatusAccepted)
				id := activityIDOf(t, env)
				rows[id], _, _ = fx.intakeOf(id)
			}
			unchanged := func(what string) {
				t.Helper()
				for id, row := range rows {
					if r, c := fx.countsOf(id); r != 1 || c != 0 {
						t.Fatalf("%s: %s has %d receipts, %d claims", what, id, r, c)
					}
					if r2, _, _ := fx.intakeOf(id); r2 != row {
						t.Fatalf("%s: the first delivery of %s changed", what, id)
					}
				}
			}
			for _, kind := range []string{"view", "named", "asset"} {
				grant := fx.extraGrant(kind)
				for what, env := range follow {
					code, status, reason := fx.deliver(entry, fx.resigned(env, map[string]any{federation.MemberAudience: grant}))
					wantRefused(t, what+" under a "+kind+" grant", entry, code, status, reason, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
				}
				unchanged(kind)
			}
			code, status, reason := fx.deliver(entry, fx.resigned(follow["edit"], map[string]any{federation.MemberAudience: fx.grant2, "actor": fx.bob()}))
			wantRefused(t, "the edit signed by another actor", entry, code, status, reason, http.StatusBadRequest, federation.InboxStatusConversationInvalid)
			code, status, reason = fx.deliver(entry, fx.resigned(follow["retraction"], map[string]any{federation.MemberAudience: fx.grant2, "object": fx.newID()}))
			wantRefused(t, "the retraction naming another comment", entry, code, status, reason, http.StatusBadRequest, federation.InboxStatusConversationInvalid)
			unchanged("another actor or object")
		})
	}
}

// Under an eligible pending aa:Share of the same post (peer-wide, comment
// scope), through each entry point: an early Undo (its Like not received)
// is that share's claim, recorded for it at dispatch; an edit is its claim
// and waits for the grant (awaiting_grant); a retraction needs an applied
// grant and is refused with nothing stored.
func TestFollowUpClaim_UnderAPendingShare(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		t.Run(entry, func(t *testing.T) {
			fx := newClaimFx(t)
			fx.mustDispatch(fx.id, inbox.OutcomeProcessed)
			pending := fx.extraGrant("pending")
			fx.hold(pending) // the aa:Share stays pending through the passes below
			likeID, uid := fx.newID(), fx.newID()
			undo := fx.convUndo(uid, likeID, fx.grant1, fx.alice())
			fx.receive(undo, http.StatusAccepted)
			fx.secondReplay(t, entry, undo, pending)
			ed := fx.newID()
			edit := fx.edit(ed, fx.id, fx.grant1, fx.alice(), "Edited.")
			fx.receive(edit, http.StatusAccepted)
			fx.secondReplay(t, entry, edit, pending)
			del := fx.newID()
			d := fx.commentDelete(del, fx.id, fx.grant1, fx.alice())
			fx.receive(d, http.StatusAccepted)
			code, status, reason := fx.deliver(entry, fx.resigned(d, map[string]any{federation.MemberAudience: pending}))
			wantRefused(t, "a retraction under a pending share", entry, code, status, reason, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
			if r, c := fx.countsOf(del); r != 1 || c != 0 {
				t.Fatalf("the refused retraction: %d receipts, %d claims", r, c)
			}

			fx.runOnce()
			if st, _ := fx.claimWaitOf(uid, pending); st != "processed" {
				t.Fatalf("the early Undo's claim: %s", st)
			}
			var tombs int
			if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_conversation_like_tombstones
				 WHERE peer_id = $1 AND original_activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4`,
				fx.peerID, likeID, fx.alice(), pending).Scan(&tombs); err != nil || tombs != 1 {
				t.Fatalf("%d early Undos recorded for the pending share (%v)", tombs, err)
			}
			if st, wait := fx.claimWaitOf(ed, pending); st != "pending" || wait == nil || *wait != "awaiting_grant" {
				t.Fatalf("the edit's claim: %s %v; want pending awaiting_grant", st, wait)
			}
		})
	}
}

// --- the known original of a second grant's follow-up (#1608, rev1452) ------

// A comment follow-up delivered under alice's grant (stored: receipt does
// not read its original) and then, the same logical activity, under bob's
// live grant of the same post, through each entry point. When this
// receiver already knows the comment it names, that comment decides at
// receipt, as dispatch would: one of another actor, or on another post,
// applied or only stored, makes the second grant's delivery
// conversation_invalid with no receipt or claim added and the first
// delivery's row and receipt unchanged; under a pending share, its
// authenticated post is the candidate. An otherwise matching follow-up of a
// known comment of the same actor and post, of a stored same-post original
// not applied yet, and an early retraction of a comment not known yet, are
// each the second grant's claim. (Other logical content under the same id
// is the separate repeated-id conflict.)
func TestFollowUpClaim_KnownOriginalMustMatch(t *testing.T) {
	for _, entry := range []string{"single", "batch"} {
		t.Run(entry, func(t *testing.T) {
			fx := newClaimFx(t)
			fx.mustDispatch(fx.id, inbox.OutcomeProcessed) // alice's comment on the post
			// A comment of alice on another post, under her grant of it.
			otherPost, otherGrant := fx.newPost(), fx.newID()
			base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
			fx.receive(fx.share(otherGrant, otherPost, "comment", fx.snap(otherPost, fx.alice(), base, "Quay")), http.StatusAccepted)
			fx.mustDispatch(otherGrant, inbox.OutcomeProcessed)
			elsewhere := fx.newID()
			fx.receive(fx.comment(elsewhere, otherGrant, otherPost), http.StatusAccepted)
			fx.mustDispatch(elsewhere, inbox.OutcomeProcessed)
			// Stored, not applied: alice's comments on the post and on the other post.
			pendingHere, pendingElsewhere := fx.newID(), fx.newID()
			fx.receive(fx.comment(pendingHere, fx.grant1, fx.post), http.StatusAccepted)
			fx.receive(fx.comment(pendingElsewhere, otherGrant, otherPost), http.StatusAccepted)
			pendingShare := fx.extraGrant("pending")

			type followUp struct {
				what, grant string
				env         []byte
			}
			first := func(what, grant string, env []byte) followUp {
				fx.receive(env, http.StatusAccepted)
				return followUp{what, grant, env}
			}
			refused := []followUp{
				first("bob's edit of alice's applied comment", fx.grant2, fx.edit(fx.newID(), fx.id, fx.grant1, fx.bob(), "Not his.")),
				first("bob's retraction of alice's applied comment", fx.grant2, fx.commentDelete(fx.newID(), fx.id, fx.grant1, fx.bob())),
				first("an edit of a comment applied on another post", fx.grant2, fx.edit(fx.newID(), elsewhere, fx.grant1, fx.alice(), "Elsewhere.")),
				first("a retraction of a comment applied on another post", fx.grant2, fx.commentDelete(fx.newID(), elsewhere, fx.grant1, fx.alice())),
				first("bob's edit of alice's stored comment", fx.grant2, fx.edit(fx.newID(), pendingHere, fx.grant1, fx.bob(), "Not his.")),
				first("an edit of a comment stored on another post", fx.grant2, fx.edit(fx.newID(), pendingElsewhere, fx.grant1, fx.alice(), "Elsewhere.")),
				first("an edit under a pending share of a comment on another post", pendingShare, fx.edit(fx.newID(), elsewhere, fx.grant1, fx.alice(), "Elsewhere.")),
			}
			for _, f := range refused {
				id := activityIDOf(t, f.env)
				row, receipts, claims := fx.intakeOf(id)
				code, status, reason := fx.deliver(entry, fx.resigned(f.env, map[string]any{federation.MemberAudience: f.grant}))
				wantRefused(t, f.what, entry, code, status, reason, http.StatusBadRequest, federation.InboxStatusConversationInvalid)
				if r, c := fx.countsOf(id); r != 1 || c != 0 {
					t.Fatalf("%s: %d receipts, %d claims; want the first receipt only", f.what, r, c)
				}
				if r2, rc, cl := fx.intakeOf(id); r2 != row || rc != receipts || cl != claims {
					t.Fatalf("%s changed the first delivery or its receipt", f.what)
				}
			}

			matching := []followUp{
				first("alice's edit of her applied comment", fx.grant2, fx.edit(fx.newID(), fx.id, fx.grant1, fx.alice(), "Edited.")),
				first("alice's retraction of her applied comment", fx.grant2, fx.commentDelete(fx.newID(), fx.id, fx.grant1, fx.alice())),
				first("alice's edit of her stored comment on the post", fx.grant2, fx.edit(fx.newID(), pendingHere, fx.grant1, fx.alice(), "Edited.")),
				first("an early retraction of a comment not known yet", fx.grant2, fx.commentDelete(fx.newID(), fx.newID(), fx.grant1, fx.alice())),
				first("alice's edit under a pending share of the post", pendingShare, fx.edit(fx.newID(), fx.id, fx.grant1, fx.alice(), "Edited again.")),
			}
			for _, f := range matching {
				id := activityIDOf(t, f.env)
				code, status, reason := fx.deliver(entry, fx.resigned(f.env, map[string]any{federation.MemberAudience: f.grant}))
				wantReplay(t, f.what, entry, code, status, reason)
				if r, c := fx.countsOf(id); r != 2 || c != 1 {
					t.Fatalf("%s: %d receipts, %d claims; want the second grant's receipt and claim", f.what, r, c)
				}
			}
		})
	}
}
