// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1583 (migration 00115): the production Dispatcher records an aa:Share it
// did not queue because the share's own peer had not negotiated
// share-lifecycle-1, in the transaction that acknowledges the activity's
// dispatch work, for exactly that activity, peer and recipient. Real
// Postgres, the production resolver, activities recorded by the production
// activities.Writer. Skips without AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

type unsupportedRow struct {
	peer   uuid.UUID
	target *string
	reason string
	at     time.Time
}

// shareActivity records an aa:Share or aa:Unshare naming shareID, the way
// the grant handler does, and returns the activity id. It does not commit
// a share row.
func (f *workFixture) shareActivity(typ federation.ActivityType, shareID uuid.UUID) *activities.Record {
	f.t.Helper()
	ref := f.ref
	post := uuid.New()
	return f.record(activities.Input{
		Type:         typ,
		ActivityURI:  dispatcherTestBase + "/activities/share-" + uuid.NewString(),
		ActorUserRef: &ref,
		ActorURI:     f.actor,
		Object:       &activities.ObjectRef{URI: dispatcherTestBase + "/posts/" + post.String(), Kind: activities.ObjectKindPost, LocalID: post.String()},
		Payload:      map[string]any{"share_id": shareID.String()},
	})
}

// grantShare commits an aa:Share and its share row in one transaction, as
// the grant handler does: the share's granted_activity_id is the activity,
// and the activity's payload names the share. target "" = the peer as a
// whole.
func (f *workFixture) grantShare(target string) (shareID uuid.UUID, act *activities.Record) {
	f.t.Helper()
	shareID = uuid.New()
	ref := f.ref
	post := uuid.New()
	tx, rec := f.begin(activities.Input{
		Type:         federation.ActivityAAShare,
		ActivityURI:  dispatcherTestBase + "/activities/share-" + uuid.NewString(),
		ActorUserRef: &ref,
		ActorURI:     f.actor,
		Object:       &activities.ObjectRef{URI: dispatcherTestBase + "/posts/" + post.String(), Kind: activities.ObjectKindPost, LocalID: post.String()},
		Payload:      map[string]any{"share_id": shareID.String()},
	})
	var tgt *string
	if target != "" {
		tgt = &target
	}
	if _, err := tx.Exec(f.t.Context(), `
		INSERT INTO federation_shares (id, grantor_user_ref, object_kind, object_id, peer_id,
		    target_user_url, scope, granted_activity_id)
		VALUES ($1, $2, 'post', $3, $4, $5, 'view', $6)`,
		shareID, f.ref, post, f.peer, tgt, rec.ID); err != nil {
		f.t.Fatalf("insert share: %v", err)
	}
	f.commit(tx)
	return shareID, rec
}

func (f *workFixture) cleanShares() {
	f.t.Cleanup(func() {
		if _, err := f.pool.Exec(context.Background(), `DELETE FROM federation_shares WHERE peer_id = $1`, f.peer); err != nil {
			f.t.Errorf("cleanup shares: %v", err)
		}
	})
}

// unsupported reads the recorded rows of one activity (0 or 1).
func (f *workFixture) unsupported(id uuid.UUID) []unsupportedRow {
	f.t.Helper()
	rows, err := f.pool.Query(f.t.Context(), `
		SELECT peer_id, target_user_url, reason, observed_at
		  FROM federation_share_dispatch_unsupported WHERE activity_id = $1`, id)
	if err != nil {
		f.t.Fatalf("read unsupported: %v", err)
	}
	defer rows.Close()
	var out []unsupportedRow
	for rows.Next() {
		var r unsupportedRow
		if err := rows.Scan(&r.peer, &r.target, &r.reason, &r.at); err != nil {
			f.t.Fatalf("scan unsupported: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatalf("read unsupported: %v", err)
	}
	return out
}

func (f *workFixture) wantUnsupported(name string, id uuid.UUID, target string) unsupportedRow {
	f.t.Helper()
	got := f.unsupported(id)
	if len(got) != 1 {
		f.t.Fatalf("%s: %d unsupported rows, want 1", name, len(got))
	}
	r := got[0]
	if r.peer != f.peer || r.reason != string(outbox.SkippedProfileNotNegotiated) ||
		(target == "") != (r.target == nil) || (r.target != nil && *r.target != target) {
		f.t.Fatalf("%s: recorded %+v (target %v), want peer %s target %q reason profile_not_negotiated", name, r, r.target, f.peer, target)
	}
	return r
}

// A grant's aa:Share to a peer without share-lifecycle-1 is acknowledged,
// queues nothing, is still audited, and is recorded once for its own peer
// and recipient. An aa:Unshare and an aa:Share that is not the granted
// activity of the share it names are skipped the same way but not recorded.
func TestShareDispatchUnsupported_RecordedForTheGrantOnly(t *testing.T) {
	f := newWorkFixture(t)
	f.cleanShares()
	d := f.dispatcher(100)
	alice := f.pURL + "/users/alice"

	bcast, bAct := f.grantShare("")
	_, nAct := f.grantShare(alice)
	unshare := f.shareActivity(federation.ActivityAAUnshare, bcast)
	// Names the broadcast share, whose granted activity is bAct: a replaced
	// or foreign activity must never stand for that grant.
	foreign := f.shareActivity(federation.ActivityAAShare, bcast)

	if p, s, e := d.RunOnce(t.Context()); p != 4 || s != 4 || e != 0 {
		t.Fatalf("RunOnce = %d processed, %d skipped, %d enqueued; want 4/4/0", p, s, e)
	}
	for _, id := range []uuid.UUID{bAct.ID, nAct.ID, unshare.ID, foreign.ID} {
		if f.outbox(id) != 0 || f.pending(id) != 0 {
			t.Fatalf("activity %s: outbox %d pending %d, want 0/0", id, f.outbox(id), f.pending(id))
		}
		if a := f.audit.findByActivityID(id.String()); a == nil || a.reason != string(outbox.SkippedProfileNotNegotiated) {
			t.Fatalf("activity %s: audit %+v, want profile_not_negotiated", id, a)
		}
	}
	f.wantUnsupported("peer-wide grant", bAct.ID, "")
	f.wantUnsupported("named grant", nAct.ID, alice)
	if n := len(f.unsupported(unshare.ID)); n != 0 {
		t.Fatalf("aa:Unshare recorded %d rows, want 0", n)
	}
	if n := len(f.unsupported(foreign.ID)); n != 0 {
		t.Fatalf("an aa:Share that is not the share's granted activity recorded %d rows, want 0", n)
	}
}

// With share-lifecycle-1 negotiated the same grant is queued for its peer
// and nothing is recorded; other profiles alone do not count.
func TestShareDispatchUnsupported_NegotiatedPeerQueuesAndRecordsNothing(t *testing.T) {
	f := newWorkFixture(t)
	f.cleanShares()
	d := f.dispatcher(100)
	if _, err := f.pool.Exec(t.Context(), `UPDATE federation_peers SET capabilities = '["archival-1","nacl-box"]'::jsonb WHERE id = $1`, f.peer); err != nil {
		t.Fatal(err)
	}
	_, other := f.grantShare("")
	f.drain(d)
	if f.outbox(other.ID) != 0 {
		t.Fatal("queued without share-lifecycle-1")
	}
	f.wantUnsupported("other profiles only", other.ID, "")

	if _, err := f.pool.Exec(t.Context(), `UPDATE federation_peers SET capabilities = '["share-lifecycle-1"]'::jsonb WHERE id = $1`, f.peer); err != nil {
		t.Fatal(err)
	}
	_, act := f.grantShare("")
	if p, s, e := d.RunOnce(t.Context()); p != 1 || s != 0 || e != 1 {
		t.Fatalf("RunOnce = %d/%d/%d, want 1 processed, 0 skipped, 1 enqueued", p, s, e)
	}
	if f.outbox(act.ID) != 1 || len(f.unsupported(act.ID)) != 0 {
		t.Fatalf("negotiated: outbox %d, unsupported %d; want 1 and 0", f.outbox(act.ID), len(f.unsupported(act.ID)))
	}
	// The earlier grant's record is the outcome of its own routing and is
	// not rewritten by the peer's later negotiation.
	f.wantUnsupported("after renegotiation", other.ID, "")
}

// Routing the same activity again (its work row back, as after a crash
// between claim and commit on another dispatcher) leaves exactly one record,
// with its first observation time.
func TestShareDispatchUnsupported_RetryIsANoOp(t *testing.T) {
	f := newWorkFixture(t)
	f.cleanShares()
	d := f.dispatcher(100)
	_, act := f.grantShare("")
	f.drain(d)
	first := f.wantUnsupported("first", act.ID, "")
	if _, err := f.pool.Exec(t.Context(),
		`INSERT INTO federation_dispatch_work (activity_id, activity_created_at) SELECT id, created_at FROM activities WHERE id = $1`, act.ID); err != nil {
		t.Fatalf("re-pend: %v", err)
	}
	if p, s, _ := d.RunOnce(t.Context()); p != 1 || s != 1 {
		t.Fatalf("retry = %d processed, %d skipped; want 1/1", p, s)
	}
	again := f.wantUnsupported("retry", act.ID, "")
	if !again.at.Equal(first.at) {
		t.Fatalf("observed_at moved from %s to %s on a retry", first.at, again.at)
	}
}

// A batch that fails after the record was written rolls the record back
// with the acknowledgement: the work is pending again and nothing claims
// the activity was unsupported. The retry records it once.
func TestShareDispatchUnsupported_RolledBackWithTheBatch(t *testing.T) {
	f := newWorkFixture(t)
	f.cleanShares()
	d := f.dispatcher(100)
	_, act := f.grantShare("")
	fn := "test_unsupported_fail_" + randHex(4)
	for _, q := range []string{
		`CREATE FUNCTION ` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test: cursor update refused'; END $$`,
		`CREATE TRIGGER ` + fn + ` BEFORE UPDATE ON federation_dispatch_state FOR EACH ROW EXECUTE FUNCTION ` + fn + `()`,
	} {
		if _, err := f.pool.Exec(t.Context(), q); err != nil {
			t.Fatalf("install the failure: %v", err)
		}
	}
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		for _, q := range []string{`DROP TRIGGER IF EXISTS ` + fn + ` ON federation_dispatch_state`, `DROP FUNCTION IF EXISTS ` + fn + `()`} {
			if _, err := f.pool.Exec(context.Background(), q); err != nil {
				t.Errorf("remove the failure: %v", err)
			}
		}
	}
	t.Cleanup(drop)
	if p, s, e := d.RunOnce(t.Context()); p != 0 || s != 0 || e != 0 {
		t.Fatalf("a failing batch reported %d/%d/%d, want 0/0/0", p, s, e)
	}
	if n := len(f.unsupported(act.ID)); n != 0 || f.pending(act.ID) != 1 {
		t.Fatalf("after the failure: %d unsupported rows, pending %d; want 0 and 1", n, f.pending(act.ID))
	}
	drop()
	if p, s, _ := d.RunOnce(t.Context()); p != 1 || s != 1 {
		t.Fatalf("the retry = %d processed, %d skipped; want 1/1", p, s)
	}
	f.wantUnsupported("after the retry", act.ID, "")
	if f.pending(act.ID) != 0 {
		t.Fatal("work still pending after the retry")
	}
}

// The table accepts only the one reason and a NULL or non-empty recipient,
// and its row goes with its activity.
func TestShareDispatchUnsupported_SchemaBounds(t *testing.T) {
	f := newWorkFixture(t)
	f.cleanShares()
	ctx := t.Context()
	_, act := f.grantShare("")
	for _, c := range []struct {
		name, reason string
		target       *string
	}{
		{"another reason", "recipient_set_empty", nil},
		{"empty recipient", "profile_not_negotiated", new(string)},
	} {
		if _, err := f.pool.Exec(ctx, `INSERT INTO federation_share_dispatch_unsupported (activity_id, peer_id, target_user_url, reason) VALUES ($1, $2, $3, $4)`,
			act.ID, f.peer, c.target, c.reason); err == nil {
			t.Fatalf("%s accepted", c.name)
		}
	}
	f.drain(f.dispatcher(100))
	f.wantUnsupported("dispatched", act.ID, "")
	if _, err := f.pool.Exec(ctx, `DELETE FROM federation_shares WHERE granted_activity_id = $1`, act.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM activities WHERE id = $1`, act.ID); err != nil {
		t.Fatal(err)
	}
	if n := len(f.unsupported(act.ID)); n != 0 {
		t.Fatalf("%d rows outlived their activity", n)
	}
}
