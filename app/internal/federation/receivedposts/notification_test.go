// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 (ADR 0108, Audience binding, "Notifications"): the receiver's in-app
// notice of a received conversation comment applied under a grant bound to
// one local user, against a live database, the real apply transaction, a
// real notifications.Writer and the real in-transaction preference read.
// Each named delivery is stored as receipt and dispatch store it: its inbox
// row and its receipt under its grant naming the account it was opened for.
// Skips without AA_DB_PASSWORD.

package receivedposts_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/notifications"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/userprefs"
)

// countingNotifier is the production notifications.Writer, recording each
// unread-count invalidation the receiver asks for after a commit, and
// failing the in-transaction write when fail is set.
type countingNotifier struct {
	w           *notifications.Writer
	mu          sync.Mutex
	invalidated []int64
	fail        error
}

func (n *countingNotifier) ReceivedPostCommentInTx(ctx context.Context, tx pgx.Tx, recipient int64, id uuid.UUID) (bool, error) {
	if n.fail != nil {
		return false, n.fail
	}
	return n.w.ReceivedPostCommentInTx(ctx, tx, recipient, id)
}

func (n *countingNotifier) InvalidateUnread(ctx context.Context, recipient int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.invalidated = append(n.invalidated, recipient)
	n.w.InvalidateUnread(ctx, recipient)
}

func (n *countingNotifier) invalidations() []int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]int64(nil), n.invalidated...)
}

type noticeFx struct {
	*convFx
	n *countingNotifier
}

func newNoticeFx(t *testing.T) *noticeFx {
	f := newConvFx(t, "NULL")
	w := notifications.NewWriter(f.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil, nil)
	w.SetTxPrefsResolver(userprefs.ChannelsInTx)
	n := &countingNotifier{w: w}
	f.svc = receivedposts.Service{Pool: f.pool, Notifier: n}
	return &noticeFx{convFx: f, n: n}
}

// user is a new local account; its notices go with it at cleanup.
func (f *noticeFx) user() int64 {
	f.t.Helper()
	ref := f.commenter()
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM notifications WHERE recipient_user_ref = $1`, ref)
	})
	return ref
}

// bind binds grant to the local user ref (a named grant).
func (f *noticeFx) bind(grant string, ref int64) {
	f.exec(`UPDATE federation_inbound_grants SET target_user_uri = $3, recipient_user_ref = $4 WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, grant, "https://named.example/users/"+strconv.FormatInt(ref, 10), ref)
}

// namedGrant adds a live comment-scope grant of the fixture's post bound to
// ref (supersedes, when set, the grant it names, in the same tuple), with
// its own snapshot when snapshot is set. It returns the grant and its
// received post (uuid.Nil without a snapshot).
func (f *noticeFx) namedGrant(ref int64, supersedes string, snapshot bool) (string, uuid.UUID) {
	f.t.Helper()
	grant := f.origin + "/activities/" + uuid.NewString()
	var sup any
	if supersedes != "" {
		sup = supersedes
	}
	f.exec(`INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, target_user_uri, recipient_user_ref, supersedes_activity_uri)
		 VALUES ($1, $2, $3, 'post', $4, 'comment', 'live', $5, $6, $7)`,
		f.peerID, grant, f.origin+"/users/alice", f.post, "https://named.example/users/"+strconv.FormatInt(ref, 10), ref, sup)
	if !snapshot {
		return grant, uuid.Nil
	}
	return grant, f.snapshot(grant)
}

// snapshot stores grant's received post (public, comments enabled).
func (f *noticeFx) snapshot(grant string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour', 'Lighting pass.', 'public', TRUE, now(), now(), 'fixture') RETURNING id`,
		f.peerID, grant, f.post, f.origin+"/users/alice").Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// delivered stores env's named delivery under grant as receipt stores it:
// the inbox row of its id (one per id) and its receipt under grant naming
// the account ref it was opened for.
func (f *noticeFx) delivered(env *federation.Envelope, grant string, ref int64) {
	f.t.Helper()
	ctx := context.Background()
	digest, err := federation.ConversationLogicalDigest(env)
	if err != nil {
		f.t.Fatal(err)
	}
	var inbox uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO federation_inbox (activity_uri, peer_id, actor_uri, activity_type, envelope_json, http_sig_key, was_encrypted)
		 VALUES ($1, $2, $3, 'Create', '{}'::jsonb, 'k', TRUE)
		 ON CONFLICT (activity_uri) DO UPDATE SET activity_uri = EXCLUDED.activity_uri RETURNING id`,
		env.ID, f.peerID, env.Actor).Scan(&inbox); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO federation_inbox_conversation_receipts (inbox_id, grant_activity_uri, logical_digest, recipient_user_ref)
		 VALUES ($1, $2, $3, $4)`, inbox, grant, digest, ref)
}

func (f *noticeFx) apply(env *federation.Envelope) (bool, string) {
	f.t.Helper()
	dec, err := f.svc.ApplyComment(context.Background(), f.peerID, env)
	if err != nil {
		f.t.Fatalf("apply %s: %v", env.ID, err)
	}
	if dec.Wait != "" {
		return false, dec.Wait
	}
	return dec.Applied, string(dec.Refused)
}

// notices is ref's received conversation notices.
func (f *noticeFx) notices(ref int64) []struct {
	actor        *int64
	kind, target string
	payload      string
} {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT actor_user_ref, COALESCE(target_kind, ''), COALESCE(target_id, ''), payload::text
		 FROM notifications WHERE recipient_user_ref = $1 AND verb = $2 ORDER BY created_at, id`, ref, notifications.VerbReceivedPostComment)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []struct {
		actor        *int64
		kind, target string
		payload      string
	}
	for rows.Next() {
		var r struct {
			actor        *int64
			kind, target string
			payload      string
		}
		if err := rows.Scan(&r.actor, &r.kind, &r.target, &r.payload); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// noticed fails unless ref holds exactly the notices of records, in order,
// each with no actor and an empty payload.
func (f *noticeFx) noticed(what string, ref int64, records ...uuid.UUID) {
	f.t.Helper()
	got := f.notices(ref)
	if len(got) != len(records) {
		f.t.Fatalf("%s: %d notices, want %d (%+v)", what, len(got), len(records), got)
	}
	for i, r := range got {
		if r.actor != nil || r.kind != "received_post" || r.target != records[i].String() || r.payload != "{}" {
			f.t.Fatalf("%s: notice %d %+v; want the received post %s, no actor, an empty payload", what, i, r, records[i])
		}
	}
}

// markers is the number of notice markers ref holds.
func (f *noticeFx) markers(ref int64) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_conversation_notifications WHERE user_ref = $1`, ref).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// One logical comment delivered to two named users, each under their own
// grant: stored once, associated with both grants, each user notified once
// on their own received post, in the transaction that applied their
// association, with the unread count invalidated once after each commit.
// A repeated delivery under either grant adds nothing, and no other
// account (an unrelated one, the fixture's admin) is notified.
func TestReceivedNotice_TwoNamedRecipientsOnceEach(t *testing.T) {
	f := newNoticeFx(t)
	u1, u2, other := f.user(), f.user(), f.user()
	f.bind(f.grant, u1)
	r1 := f.receivedID()
	g2, r2 := f.namedGrant(u2, "", true)

	env := f.comment()
	f.delivered(env, f.grant, u1)
	if ok, why := f.apply(env); !ok {
		t.Fatalf("u1's delivery: %s", why)
	}
	f.noticed("u1 after the first delivery", u1, r1)
	f.noticed("u2 before their delivery", u2)
	if got := f.n.invalidations(); len(got) != 1 || got[0] != u1 {
		t.Fatalf("invalidations after the first delivery: %v", got)
	}

	env2 := under(env, g2)
	f.delivered(env2, g2, u2)
	if ok, why := f.apply(env2); !ok {
		t.Fatalf("u2's delivery: %s", why)
	}
	f.noticed("u1 after u2's delivery", u1, r1)
	f.noticed("u2 after their delivery", u2, r2)

	for _, e := range []*federation.Envelope{env, env2} {
		if ok, why := f.apply(e); !ok {
			t.Fatalf("a repeated delivery: %s", why)
		}
	}
	f.noticed("u1 after the repeats", u1, r1)
	f.noticed("u2 after the repeats", u2, r2)
	f.noticed("an unrelated account", other)
	if got := f.n.invalidations(); len(got) != 2 || got[1] != u2 {
		t.Fatalf("invalidations: %v, want u1 then u2 only", got)
	}
	var logical, assoc int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(DISTINCT c.id), count(a.*) FROM federation_received_post_comments c
		 LEFT JOIN federation_received_comment_associations a ON a.comment_id = c.id WHERE c.peer_id = $1 AND c.activity_uri = $2`,
		f.peerID, env.ID).Scan(&logical, &assoc); err != nil || logical != 1 || assoc != 2 {
		t.Fatalf("logical comments %d, associations %d (%v)", logical, assoc, err)
	}
	if f.markers(u1) != 1 || f.markers(u2) != 1 || f.markers(other) != 0 {
		t.Fatalf("markers u1 %d, u2 %d, other %d", f.markers(u1), f.markers(u2), f.markers(other))
	}
	var everyone int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM notifications WHERE verb = $1 AND recipient_user_ref NOT IN ($2, $3)
		 AND target_id IN ($4, $5)`, notifications.VerbReceivedPostComment, u1, u2, r1.String(), r2.String()).Scan(&everyone); err != nil || everyone != 0 {
		t.Fatalf("notices of these records for other accounts: %d (%v)", everyone, err)
	}
}

// A muted user is considered once: the marker is recorded with no notice
// and no invalidation. After unmuting, the same logical comment applied
// under the user's successor grant (another association of the same user)
// writes nothing, while a new comment does notify; a preference without
// in_app (email only) writes no in-app row and queues nothing.
func TestReceivedNotice_MuteAndSuccessorNeverRepeat(t *testing.T) {
	f := newNoticeFx(t)
	u1 := f.user()
	f.bind(f.grant, u1)
	prefs := func(channels string) {
		t.Helper()
		f.exec(`INSERT INTO user_preferences (user_ref, notification_channels) VALUES ($1, $2::jsonb)
			ON CONFLICT (user_ref) DO UPDATE SET notification_channels = EXCLUDED.notification_channels`, u1, channels)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM user_preferences WHERE user_ref = $1`, u1)
	})
	prefs(`{"received_post_comment": []}`)

	env := f.comment()
	f.delivered(env, f.grant, u1)
	if ok, why := f.apply(env); !ok {
		t.Fatalf("the muted user's delivery: %s", why)
	}
	f.noticed("muted", u1)
	if f.markers(u1) != 1 || len(f.n.invalidations()) != 0 {
		t.Fatalf("muted: markers %d, invalidations %v; want one marker and none", f.markers(u1), f.n.invalidations())
	}

	// Unmuted; the grant is superseded by the user's successor in the same tuple.
	f.exec(`DELETE FROM user_preferences WHERE user_ref = $1`, u1)
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'superseded', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, f.grant)
	succ, rs := f.namedGrant(u1, f.grant, true)
	again := under(env, succ)
	f.delivered(again, succ, u1)
	if ok, why := f.apply(again); !ok {
		t.Fatalf("the same comment under the successor: %s", why)
	}
	f.noticed("the same comment under the successor", u1)

	fresh := under(f.comment(), succ)
	f.delivered(fresh, succ, u1)
	if ok, why := f.apply(fresh); !ok {
		t.Fatalf("a new comment under the successor: %s", why)
	}
	f.noticed("a new comment under the successor", u1, rs)

	prefs(`{"received_post_comment": ["email"]}`)
	mail := under(f.comment(), succ)
	f.delivered(mail, succ, u1)
	if ok, why := f.apply(mail); !ok {
		t.Fatalf("an email-only comment: %s", why)
	}
	f.noticed("email only", u1, rs)
	if f.markers(u1) != 3 {
		t.Fatalf("markers: %d, want one per logical comment (3)", f.markers(u1))
	}
}

// Contributions the named user cannot read now, or that are not applied,
// notify nobody; a waiting comment notifies once it applies, and a reply
// under the grant is its own notice.
func TestReceivedNotice_OnlyAppliedReadableNamedContributions(t *testing.T) {
	f := newNoticeFx(t)
	u1 := f.user()
	r1 := f.receivedID()

	// A peer-wide grant names no recipient: applied, no notice, no marker.
	plain := f.comment()
	if ok, why := f.apply(plain); !ok {
		t.Fatalf("a peer-wide comment: %s", why)
	}
	var notes int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM notifications WHERE verb = $1 AND target_id = $2`,
		notifications.VerbReceivedPostComment, r1.String()).Scan(&notes); err != nil || notes != 0 {
		t.Fatalf("notices of a peer-wide comment: %d (%v)", notes, err)
	}

	f.bind(f.grant, u1)
	// Deleted before it arrived: stored deleted under this grant, no notice.
	early := f.comment()
	f.exec(`INSERT INTO federation_received_post_comment_tombstones (peer_id, original_activity_uri, actor_uri, grant_activity_uri, delete_activity_uri)
		VALUES ($1, $2, $3, $4, $5)`, f.peerID, early.ID, early.Actor, f.grant, f.origin+"/activities/"+uuid.NewString())
	f.delivered(early, f.grant, u1)
	if ok, why := f.apply(early); !ok {
		t.Fatalf("a tombstoned comment: %s", why)
	}
	f.noticed("a tombstoned comment", u1)

	// A snapshot the read rule does not show (team): applied, no notice.
	f.exec(`UPDATE federation_received_posts SET sensitivity = 'team' WHERE id = $1`, r1)
	team := f.comment()
	f.delivered(team, f.grant, u1)
	if ok, why := f.apply(team); !ok {
		t.Fatalf("a comment on a team snapshot: %s", why)
	}
	f.noticed("a team snapshot", u1)
	f.exec(`UPDATE federation_received_posts SET sensitivity = 'public' WHERE id = $1`, r1)

	// A readable comment, then a reply to it: one notice each.
	top := f.comment()
	f.delivered(top, f.grant, u1)
	if ok, why := f.apply(top); !ok {
		t.Fatalf("a readable comment: %s", why)
	}
	reply := f.comment()
	rb, _ := json.Marshal(top.ID)
	reply.Extra[federation.MemberInReplyTo] = rb
	f.delivered(reply, f.grant, u1)
	if ok, why := f.apply(reply); !ok {
		t.Fatalf("a reply: %s", why)
	}
	f.noticed("a comment and its reply", u1, r1, r1)

	// A second named user whose snapshot has not arrived: the comment waits
	// and notifies nobody; once the snapshot is stored it applies and
	// notifies them once.
	u2 := f.user()
	g2, _ := f.namedGrant(u2, "", false)
	waiting := under(f.comment(), g2)
	f.delivered(waiting, g2, u2)
	if ok, why := f.apply(waiting); ok || why != "awaiting_post" {
		t.Fatalf("a comment before its snapshot: applied %v (%s), want awaiting_post", ok, why)
	}
	f.noticed("while waiting", u2)
	r2 := f.snapshot(g2)
	if ok, why := f.apply(waiting); !ok {
		t.Fatalf("the waiting comment after its snapshot: %s", why)
	}
	f.noticed("after the wait", u2, r2)

	// A revoked grant refuses the comment: nothing applied, no notice.
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, g2)
	late := under(f.comment(), g2)
	f.delivered(late, g2, u2)
	if ok, why := f.apply(late); ok || why == "" {
		t.Fatalf("a comment under a revoked grant: applied %v (%s)", ok, why)
	}
	f.noticed("after the revoke", u2, r2)
	if f.markers(u1) != 2 || f.markers(u2) != 1 {
		t.Fatalf("markers u1 %d, u2 %d; want 2 and 1", f.markers(u1), f.markers(u2))
	}
}

// A failed notice write rolls back the whole apply: no comment, no
// association, no marker, no notice and no invalidation. The retried
// delivery then applies and notifies once.
func TestReceivedNotice_RollsBackWithTheApply(t *testing.T) {
	f := newNoticeFx(t)
	u1 := f.user()
	f.bind(f.grant, u1)
	env := f.comment()
	f.delivered(env, f.grant, u1)
	f.n.fail = errors.New("the notice write failed")
	if _, err := f.svc.ApplyComment(context.Background(), f.peerID, env); err == nil {
		t.Fatal("the apply succeeded with a failing notice write")
	}
	if f.stored(env.ID) != 0 || f.markers(u1) != 0 || len(f.n.invalidations()) != 0 {
		t.Fatalf("after the failure: stored %d, markers %d, invalidations %v", f.stored(env.ID), f.markers(u1), f.n.invalidations())
	}
	f.noticed("after the failure", u1)
	f.n.fail = nil
	if ok, why := f.apply(env); !ok {
		t.Fatalf("the retried delivery: %s", why)
	}
	f.noticed("after the retry", u1, f.receivedID())
}

// Concurrent deliveries of one logical comment, twice under the first
// user's grant and twice under the second user's: each user is notified
// exactly once.
func TestReceivedNotice_ConcurrentDeliveriesOnce(t *testing.T) {
	f := newNoticeFx(t)
	u1, u2 := f.user(), f.user()
	f.bind(f.grant, u1)
	g2, r2 := f.namedGrant(u2, "", true)
	env := f.comment()
	env2 := under(env, g2)
	f.delivered(env, f.grant, u1)
	f.delivered(env2, g2, u2)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, e := range []*federation.Envelope{env, env2, env, env2} {
		wg.Add(1)
		go func(e *federation.Envelope) {
			defer wg.Done()
			dec, err := f.svc.ApplyComment(context.Background(), f.peerID, e)
			if err == nil && !dec.Applied {
				err = errors.New("not applied: " + string(dec.Refused) + dec.Wait)
			}
			errs <- err
		}(e)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	f.noticed("u1", u1, f.receivedID())
	f.noticed("u2", u2, r2)
	if got := f.n.invalidations(); len(got) != 2 {
		t.Fatalf("invalidations: %v, want one per user", got)
	}
}

// The notice decision judges the exact grant again by the database's
// current clock. A named delivery takes its grant's lock while the grant is
// live, then waits on the activity's own lock (another transaction holds
// that advisory lock) until the grant has expired by the database clock.
// The apply keeps its existing result (the comment is applied and
// associated), but the grant no longer gives that user read access at the
// decision, so neither the marker nor the notice is written and nothing is
// invalidated. Once the expiry is lifted, a new comment notifies as before.
//
// Deterministic interleaving: the apply is observed blocked on the advisory
// lock (pg_stat_activity) while the grant's expiry is still ahead of the
// database clock (it reached the lock after lockGrant read the grant
// live); the test then waits for the database clock to pass the expiry
// before it releases the lock.
func TestReceivedNotice_GrantExpiringBeforeTheDecision(t *testing.T) {
	f := newNoticeFx(t)
	ctx := context.Background()
	u1 := f.user()
	f.bind(f.grant, u1)
	env := f.comment()
	f.delivered(env, f.grant, u1)
	var expires time.Time
	if err := f.pool.QueryRow(ctx, `UPDATE federation_inbound_grants SET expires_at = clock_timestamp() + interval '3 seconds'
		 WHERE peer_id = $1 AND grant_activity_uri = $2 RETURNING expires_at`, f.peerID, f.grant).Scan(&expires); err != nil {
		t.Fatal(err)
	}

	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text || ' ' || $2, 0))`, f.peerID, env.ID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		applied bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		dec, err := f.svc.ApplyComment(ctx, f.peerID, env)
		done <- result{dec.Applied, err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		var stillLive bool
		if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_stat_activity
			   WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'
			     AND query LIKE 'SELECT pg_advisory_xact_lock(hashtextextended(%'),
			   $1::timestamptz > clock_timestamp()`, expires).Scan(&waiting, &stillLive); err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			if !stillLive {
				t.Fatal("the grant expired before the apply reached the activity lock: the case proves nothing")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d applies waiting on the activity lock, want 1", waiting)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for {
		var past bool
		if err := f.pool.QueryRow(ctx, `SELECT clock_timestamp() > $1::timestamptz`, expires).Scan(&past); err != nil {
			t.Fatal(err)
		}
		if past {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.err != nil || !res.applied {
		t.Fatalf("the apply after the wait: applied %v, %v; want the existing result (applied)", res.applied, res.err)
	}
	if f.stored(env.ID) != 1 {
		t.Fatal("the comment was not stored")
	}
	f.noticed("after the grant expired before the decision", u1)
	if f.markers(u1) != 0 || len(f.n.invalidations()) != 0 {
		t.Fatalf("markers %d, invalidations %v; want none", f.markers(u1), f.n.invalidations())
	}

	f.exec(`UPDATE federation_inbound_grants SET expires_at = NULL WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	next := f.comment()
	f.delivered(next, f.grant, u1)
	if ok, why := f.apply(next); !ok {
		t.Fatalf("a comment under the live grant: %s", why)
	}
	f.noticed("a comment under the live grant", u1, f.receivedID())
}
