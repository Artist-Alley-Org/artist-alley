// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
)

// localActivity is an activity id minted on the receiver (never the peer's
// origin).
func localActivity() string { return "https://receiver.example/activities/" + uuid.NewString() }

func (f *convFx) authorizeLike(caller int64, id uuid.UUID) (receivedposts.LikeTarget, bool, error) {
	var target receivedposts.LikeTarget
	var ok bool
	err := pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error {
		var err error
		target, ok, err = f.svc.AuthorizeLike(context.Background(), tx, caller, id)
		return err
	})
	return target, ok, err
}

// likeIn authorises and records caller's Like of received post id in tx,
// as the handler does: whether it was authorised and recorded, and the
// Like's id.
func (f *convFx) likeIn(tx pgx.Tx, caller int64, id uuid.UUID) (authorized, recorded bool, uri string, err error) {
	ctx := context.Background()
	target, ok, err := f.svc.AuthorizeLike(ctx, tx, caller, id)
	if err != nil || !ok {
		return false, false, "", err
	}
	uri = localActivity()
	recorded, err = receivedposts.RecordLike(ctx, tx, caller, target, uri)
	return true, recorded, uri, err
}

func (f *convFx) like(caller int64, id uuid.UUID) (authorized, recorded bool, uri string) {
	f.t.Helper()
	err := pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error {
		var err error
		authorized, recorded, uri, err = f.likeIn(tx, caller, id)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return authorized, recorded, uri
}

// withdrawIn withdraws caller's Like of the post received record id is a
// copy of in tx, as the handler does: the Like withdrawn, if there was one.
func (f *convFx) withdrawIn(tx pgx.Tx, caller int64, id uuid.UUID) (receivedposts.ActiveLike, bool, error) {
	ctx := context.Background()
	l, ok, err := f.svc.LockActiveLike(ctx, tx, caller, id)
	if err != nil || !ok {
		return l, false, err
	}
	return l, true, receivedposts.WithdrawLike(ctx, tx, l, localActivity())
}

func (f *convFx) withdraw(caller int64, id uuid.UUID) (receivedposts.ActiveLike, bool) {
	f.t.Helper()
	var l receivedposts.ActiveLike
	var ok bool
	err := pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error {
		var err error
		l, ok, err = f.withdrawIn(tx, caller, id)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return l, ok
}

// likeRows is caller's Like rows of the fixture's post: not withdrawn, and
// all.
func (f *convFx) likeRows(caller int64) (active, all int) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE withdrawn_at IS NULL), count(*)
		 FROM federation_received_post_likes WHERE actor_user_ref = $1 AND peer_id = $2 AND object_uri = $3`,
		caller, f.peerID, f.post).Scan(&active, &all); err != nil {
		f.t.Fatal(err)
	}
	return active, all
}

// secondCopy stores a second received snapshot of the fixture's post, under
// another live grant of it from the same peer (by another of the peer's
// users, so its live tuple differs), and returns its id.
func (f *convFx) secondCopy() uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	grant := f.origin + "/activities/" + uuid.NewString()
	f.exec(`INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'post', $4, 'view', 'live')`, f.peerID, grant, f.origin+"/users/second-sharer", f.post)
	var id uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour', 'Lighting pass.', 'public', FALSE, now(), now(), 'fixture') RETURNING id`,
		f.peerID, grant, f.post, f.origin+"/users/alice").Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// waitBlocked waits until a statement matching pattern waits on a lock,
// failing if done delivers first.
func (f *convFx) waitBlocked(what, pattern string, done <-chan error) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`, pattern).Scan(&n); err != nil {
			f.t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%s never waited on a lock", what)
		}
		select {
		case err := <-done:
			f.t.Fatalf("%s returned without waiting: %v", what, err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// A Like of a received post (#1608) needs exactly that the post is
// readable now: view scope is enough, the snapshot's comment setting does
// not apply, and the peer, the caller's grant and the origins decide.
func TestAuthorizeLike_ViewScopeAndTheReadRuleDecide(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, other, id := f.commenter(), f.commenter(), f.receivedID()
	decide := func(what string, who int64, want bool) {
		t.Helper()
		if _, ok, err := f.authorizeLike(who, id); err != nil || ok != want {
			t.Fatalf("%s: authorised %v (%v), want %v", what, ok, err, want)
		}
	}
	target, ok, err := f.authorizeLike(caller, id)
	if err != nil || !ok {
		t.Fatalf("live comment-scope grant: %v (%v)", ok, err)
	}
	if target.ReceivedID != id || target.PeerID != f.peerID || target.ObjectURI != f.post || target.AuthorURI != f.origin+"/users/alice" || target.Title != "Harbour" {
		t.Fatalf("target %+v", target)
	}
	if _, ok, err := f.authorizeLike(caller, uuid.New()); err != nil || ok {
		t.Fatalf("unknown id: %v (%v)", ok, err)
	}
	decide("no caller", 0, false)

	f.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	decide("view scope", caller, true)
	f.exec(`UPDATE federation_received_posts SET comments_enabled = FALSE WHERE id = $1`, id)
	decide("view scope, comments disabled", caller, true)

	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerID)
	decide("peer disabled", caller, false)
	f.exec(`UPDATE federation_peers SET enabled = TRUE, status = 'pending_outbound' WHERE id = $1`, f.peerID)
	decide("peer not connected", caller, false)
	f.exec(`UPDATE federation_peers SET status = 'connected' WHERE id = $1`, f.peerID)

	// The peer, the post and its author must share one origin.
	f.exec(`UPDATE federation_received_posts SET author_actor_uri = 'https://elsewhere.example/users/alice' WHERE id = $1`, id)
	decide("author on another origin", caller, false)
	f.exec(`UPDATE federation_received_posts SET author_actor_uri = $2 WHERE id = $1`, id, f.origin+"/users/alice")
	f.exec(`UPDATE federation_received_posts SET object_uri = 'https://elsewhere.example/posts/1' WHERE id = $1`, id)
	decide("post on another origin than its peer", caller, false)
	f.exec(`UPDATE federation_received_posts SET object_uri = $2 WHERE id = $1`, id, f.post)
	f.exec(`UPDATE federation_peers SET instance_url = $2 WHERE id = $1`, f.peerID, "https://elsewhere-"+uuid.NewString()[:8]+".example")
	decide("peer of another origin", caller, false)
	f.exec(`UPDATE federation_peers SET instance_url = $2 WHERE id = $1`, f.peerID, f.origin)
	decide("restored", caller, true)

	// A grant for one user covers that user only.
	f.exec(`UPDATE federation_inbound_grants SET target_user_uri = 'https://receiver.example/users/other', recipient_user_ref = $3
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant, other)
	decide("a grant for another user", caller, false)
	decide("a grant for this user", other, true)
	f.exec(`UPDATE federation_inbound_grants SET target_user_uri = NULL, recipient_user_ref = NULL WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)

	f.exec(`UPDATE federation_inbound_grants SET expires_at = clock_timestamp() - interval '1 second' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	decide("expired", caller, false)
	f.exec(`UPDATE federation_inbound_grants SET expires_at = NULL, state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	decide("revoked", caller, false)
	if active, all := f.likeRows(caller); active != 0 || all != 0 {
		t.Fatalf("authorising recorded Likes: %d active, %d in all", active, all)
	}
}

// A refused Like records nothing; a repeat, or a Like through another
// received copy of the same post, records nothing while the first is not
// withdrawn; each account has its own Like; a withdrawal touches only the
// caller's own Like, through any copy, and returns it as it was sent; a
// Like after a withdrawal is a new one.
func TestRecordLike_OneActiveLikePerUserAndPost(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, other, id := f.commenter(), f.commenter(), f.receivedID()
	if a, r, _ := f.like(caller, uuid.New()); a || r {
		t.Fatalf("unknown id: authorised %v recorded %v", a, r)
	}
	a, r, first := f.like(caller, id)
	if !a || !r {
		t.Fatalf("first Like: authorised %v recorded %v", a, r)
	}
	if a, r, _ := f.like(caller, id); !a || r {
		t.Fatalf("repeat: authorised %v recorded %v, want authorised and nothing recorded", a, r)
	}
	copy2 := f.secondCopy()
	if a, r, _ := f.like(caller, copy2); !a || r {
		t.Fatalf("through another copy: authorised %v recorded %v, want authorised and nothing recorded", a, r)
	}
	if active, all := f.likeRows(caller); active != 1 || all != 1 {
		t.Fatalf("caller's Likes: %d active, %d in all, want 1 and 1", active, all)
	}
	if a, r, _ := f.like(other, copy2); !a || !r {
		t.Fatalf("another account: authorised %v recorded %v", a, r)
	}

	// Withdrawal: never through an unknown id, never another user's Like.
	if _, ok := f.withdraw(caller, uuid.New()); ok {
		t.Fatal("withdrew through an unknown id")
	}
	stranger := f.commenter()
	if _, ok := f.withdraw(stranger, id); ok {
		t.Fatal("a user with no Like withdrew one")
	}
	l, ok := f.withdraw(caller, copy2)
	if !ok || l.LikeActivityURI != first || l.AuthorURI != f.origin+"/users/alice" {
		t.Fatalf("withdrawal through the other copy: %v %+v, want the Like %s to alice", ok, l, first)
	}
	if _, ok := f.withdraw(caller, id); ok {
		t.Fatal("a second withdrawal found a Like")
	}
	if active, all := f.likeRows(caller); active != 0 || all != 1 {
		t.Fatalf("caller's Likes after the withdrawal: %d active, %d in all, want 0 and 1", active, all)
	}
	if active, _ := f.likeRows(other); active != 1 {
		t.Fatalf("the other account's Like: %d active, want 1 (untouched)", active)
	}
	var undo *string
	if err := f.pool.QueryRow(context.Background(), `SELECT undo_activity_uri FROM federation_received_post_likes WHERE like_activity_uri = $1`,
		first).Scan(&undo); err != nil || undo == nil {
		t.Fatalf("the withdrawn row keeps its Undo: %v (%v)", undo, err)
	}

	a, r, again := f.like(caller, id)
	if !a || !r || again == first {
		t.Fatalf("Like after the withdrawal: authorised %v recorded %v id %s (first %s)", a, r, again, first)
	}
	if active, all := f.likeRows(caller); active != 1 || all != 2 {
		t.Fatalf("caller's Likes after the re-Like: %d active, %d in all, want 1 and 2", active, all)
	}
}

// A withdrawal needs no grant: after the share has ended, or the peer is
// disabled, the caller's own Like is still found and withdrawn with what
// it was sent with.
func TestLockActiveLike_AfterTheGrantEnds(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, id := f.commenter(), f.receivedID()
	_, _, first := f.like(caller, id)
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerID)
	if _, ok, err := f.authorizeLike(caller, id); err != nil || ok {
		t.Fatalf("a Like after the revoke was authorised: %v (%v)", ok, err)
	}
	l, ok := f.withdraw(caller, id)
	if !ok || l.LikeActivityURI != first || l.AuthorURI != f.origin+"/users/alice" {
		t.Fatalf("withdrawal after the grant ended: %v %+v", ok, l)
	}
	if active, all := f.likeRows(caller); active != 0 || all != 1 {
		t.Fatalf("%d active, %d in all, want 0 and 1", active, all)
	}
}

// Two concurrent Likes of the same post by the same user record one: the
// second waits on the first's active-Like key and then records nothing.
func TestRecordLike_ConcurrentLikesRecordOne(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, id := f.commenter(), f.receivedID()
	copy2 := f.secondCopy()
	ctx := context.Background()
	first, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(ctx)
	if a, r, _, err := f.likeIn(first, caller, id); err != nil || !a || !r {
		t.Fatalf("first Like: %v %v (%v)", a, r, err)
	}
	type result struct{ a, r bool }
	got := make(chan result, 1)
	done := make(chan error, 1)
	go func() {
		var res result
		done <- pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			var err error
			res.a, res.r, _, err = f.likeIn(tx, caller, copy2)
			return err
		})
		got <- res
	}()
	f.waitBlocked("the second Like", "%INSERT INTO federation_received_post_likes%", done)
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if res := <-got; !res.a || res.r {
		t.Fatalf("the second Like: authorised %v recorded %v, want authorised and nothing recorded", res.a, res.r)
	}
	if active, all := f.likeRows(caller); active != 1 || all != 1 {
		t.Fatalf("%d active, %d in all, want 1 and 1", active, all)
	}
}

// Two concurrent withdrawals of the same Like withdraw it once: the second
// waits on the Like's row and then finds none.
func TestWithdrawLike_ConcurrentWithdrawalsUndoOnce(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, id := f.commenter(), f.receivedID()
	f.like(caller, id)
	ctx := context.Background()
	first, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(ctx)
	if _, ok, err := f.withdrawIn(first, caller, id); err != nil || !ok {
		t.Fatalf("first withdrawal: %v (%v)", ok, err)
	}
	found := make(chan bool, 1)
	done := make(chan error, 1)
	go func() {
		var ok bool
		done <- pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			var err error
			_, ok, err = f.withdrawIn(tx, caller, id)
			return err
		})
		found <- ok
	}()
	f.waitBlocked("the second withdrawal", "%FROM federation_received_posts rp%JOIN federation_received_post_likes%FOR UPDATE%", done)
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if <-found {
		t.Fatal("the second withdrawal found the Like the first withdrew")
	}
	var undos int
	if err := f.pool.QueryRow(ctx, `SELECT count(undo_activity_uri) FROM federation_received_post_likes WHERE actor_user_ref = $1`, caller).Scan(&undos); err != nil || undos != 1 {
		t.Fatalf("%d Undo ids recorded (%v), want 1", undos, err)
	}
}

// A revoke committed while a Like waits for the grant rows is seen by its
// second read: nothing is authorised or recorded.
func TestAuthorizeLike_RevokeDuringLockWaitIsSeen(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, id := f.commenter(), f.receivedID()
	var authorized, recorded bool
	f.blockedOnGrants("AuthorizeLike", func() error {
		return pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error {
			var err error
			authorized, recorded, _, err = f.likeIn(tx, caller, id)
			return err
		})
	}, func() bool { return true },
		`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`)
	if authorized || recorded {
		t.Fatalf("a grant revoked during the lock wait: authorised %v recorded %v", authorized, recorded)
	}
	if active, all := f.likeRows(caller); active != 0 || all != 0 {
		t.Fatalf("%d active, %d in all, want none", active, all)
	}
}

// A grant that expires while a Like waits for the grant rows is judged by
// the database clock after the wait: nothing is authorised.
func TestAuthorizeLike_GrantExpiringDuringLockWaitIsRefused(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '3 seconds'")
	var expires time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT expires_at FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, f.grant).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	past := func() bool {
		var p bool
		if err := f.pool.QueryRow(context.Background(), `SELECT clock_timestamp() > $1`, expires).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	caller, id := f.commenter(), f.receivedID()
	var authorized bool
	started := f.blockedOnGrants("AuthorizeLike", func() error {
		var err error
		_, authorized, err = f.authorizeLike(caller, id)
		return err
	}, past, "")
	if !started.Before(expires) {
		t.Fatalf("fixture not established: the waiting transaction started at %s, not before the expiry %s", started, expires)
	}
	if authorized {
		t.Fatal("a grant that expired during the lock wait authorised a Like")
	}
}

func (f *convFx) likeState(caller int64, id uuid.UUID) (liked, readable bool) {
	f.t.Helper()
	err := pgx.BeginTxFunc(context.Background(), f.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		liked, readable, err = f.svc.LikeState(context.Background(), tx, caller, id)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return liked, readable
}

// The Like state is the caller's own, read only once the post is readable
// under the read rule: at view scope, through any received copy of the
// post, never another user's Like, and nothing at all for a post the
// caller cannot read now, even with a Like recorded.
func TestLikeState_OwnLikeBehindTheReadRule(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, other, id := f.commenter(), f.commenter(), f.receivedID()
	want := func(what string, who int64, at uuid.UUID, liked, readable bool) {
		t.Helper()
		if l, r := f.likeState(who, at); l != liked || r != readable {
			t.Fatalf("%s: liked %v readable %v, want %v %v", what, l, r, liked, readable)
		}
	}
	f.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	want("no Like yet", caller, id, false, true)
	want("unknown id", caller, uuid.New(), false, false)
	want("no caller", 0, id, false, false)
	f.like(other, id)
	want("another user's Like is not the caller's", caller, id, false, true)
	want("the other user's own state", other, id, true, true)
	f.like(caller, id)
	want("liked", caller, id, true, true)
	copy2 := f.secondCopy()
	want("through another copy of the same post", caller, copy2, true, true)
	f.withdraw(caller, copy2)
	want("withdrawn", caller, id, false, true)
	want("the other user's Like is untouched", other, id, true, true)
	f.like(caller, id)
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	want("revoked: not readable, Like not read", caller, id, false, false)
	if active, _ := f.likeRows(caller); active != 1 {
		t.Fatalf("the caller's Like after the revoke: %d active, want 1 (kept for its own withdrawal)", active)
	}
}
