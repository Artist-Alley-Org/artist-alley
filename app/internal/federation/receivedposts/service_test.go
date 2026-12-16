// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// convFx is one receiver's view of one peer with conversation-1 in effect:
// a peer row, one live peer-wide comment-scope grant of one post, and that
// grant's received snapshot (comments enabled). The peer row cascades
// everything at cleanup.
type convFx struct {
	t      *testing.T
	pool   *pgxpool.Pool
	svc    receivedposts.Service
	peerID uuid.UUID
	origin string
	grant  string
	post   string
}

func newConvFx(t *testing.T, expiresSQL string) *convFx {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	pool, err := pgxpool.New(context.Background(), fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		env("AA_DB_HOST", "postgres"), env("AA_DB_PORT", "5432"), env("AA_DB_USER", "artist_alley"), pwd, testdb.Name(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := context.Background()
	tag := uuid.NewString()[:8]
	f := &convFx{t: t, pool: pool, svc: receivedposts.Service{Pool: pool}, origin: "https://peer-" + tag + ".example"}
	f.grant = f.origin + "/activities/" + uuid.NewString()
	f.post = f.origin + "/posts/" + uuid.NewString()
	var admin int64
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'conversation test', 1) RETURNING ref`,
		"rp-"+tag).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, f.peerID); err != nil {
			t.Errorf("cleanup peer: %v", err)
		}
		if _, err := pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, admin); err != nil {
			t.Errorf("cleanup user: %v", err)
		}
	})
	if err := pool.QueryRow(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref, capabilities)
		 VALUES ($1, 'conversation peer', 'k', TRUE, 'connected', $2, $3::jsonb) RETURNING id`,
		f.origin, admin, `["`+federation.ProfileShareLifecycle1+`","`+federation.ProfileConversation1+`"]`).Scan(&f.peerID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, expires_at)
		 VALUES ($1, $2, $3, 'post', $4, 'comment', 'live', `+expiresSQL+`)`,
		f.peerID, f.grant, f.origin+"/users/alice", f.post); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour', 'Lighting pass.', 'public', TRUE, now(), now(), 'fixture')`,
		f.peerID, f.grant, f.post, f.origin+"/users/alice"); err != nil {
		t.Fatal(err)
	}
	return f
}

// comment is a conversation Create of the fixture's post under its grant.
func (f *convFx) comment() *federation.Envelope {
	raw := func(v string) json.RawMessage { b, _ := json.Marshal(v); return b }
	return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityCreate,
		ID: f.origin + "/activities/" + uuid.NewString(), Actor: f.origin + "/users/alice",
		Published: time.Now().UTC().Truncate(time.Second), Object: f.post,
		Extra: map[string]json.RawMessage{
			federation.MemberObjectType: raw("Note"), federation.MemberContent: raw("Nice lighting."),
			federation.MemberAudience: raw(f.grant),
		}}
}

func (f *convFx) stored(activity string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_comments
		 WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, activity).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// The fixture applies while its grant is live: the positive baseline of
// the expiry case below.
func TestApplyComment_LiveGrantApplies(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	env := f.comment()
	dec, err := f.svc.ApplyComment(context.Background(), f.peerID, env)
	if err != nil || !dec.Applied {
		t.Fatalf("a comment under a live grant: %+v, %v", dec, err)
	}
	if f.stored(env.ID) != 1 {
		t.Fatal("the applied comment was not stored")
	}
}

// A grant that expires while ApplyComment waits for its row lock is judged
// by the database clock after the wait, not by the transaction's start
// time: the comment is refused and nothing is stored.
//
// Deterministic interleaving: another transaction holds the grant row FOR
// UPDATE; ApplyComment's transaction is observed blocked on that row and
// is shown to have started BEFORE the grant's expiry (otherwise either
// clock would refuse and the case would prove nothing); the holder then
// waits for the database clock to pass the expiry and commits without
// changing the row.
func TestApplyComment_GrantExpiringDuringLockWaitIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newConvFx(t, "clock_timestamp() + interval '3 seconds'")
	var expires time.Time
	if err := f.pool.QueryRow(ctx, `SELECT expires_at FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, f.grant).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 FOR UPDATE`,
		f.peerID, f.grant); err != nil {
		t.Fatal(err)
	}

	type result struct {
		applied bool
		refused federation.InboxStatus
		err     error
	}
	env := f.comment()
	done := make(chan result, 1)
	go func() {
		dec, err := f.svc.ApplyComment(ctx, f.peerID, env)
		done <- result{dec.Applied, dec.Refused, err}
	}()

	// ApplyComment blocked on the grant row, inside a transaction that
	// started before the expiry.
	var started time.Time
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := f.pool.QueryRow(ctx, `SELECT xact_start FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE '%FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 FOR SHARE%'`).Scan(&started)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) || time.Now().After(deadline) {
			t.Fatalf("ApplyComment never blocked on the grant row: %v", err)
		}
		select {
		case r := <-done:
			t.Fatalf("ApplyComment returned without waiting for the grant row: %+v", r)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !started.Before(expires) {
		t.Fatalf("fixture not established: the waiting transaction started at %s, not before the expiry %s", started, expires)
	}
	// Hold the row until the database clock has passed the expiry.
	for {
		var past bool
		if err := f.pool.QueryRow(ctx, `SELECT clock_timestamp() > $1`, expires).Scan(&past); err != nil {
			t.Fatal(err)
		}
		if past {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil || r.applied || r.refused != federation.InboxStatusAudienceRefused {
		t.Fatalf("a grant that expired during the lock wait: applied=%v refused=%q err=%v, want audience_refused", r.applied, r.refused, r.err)
	}
	if f.stored(env.ID) != 0 {
		t.Fatal("a comment was stored under a grant that had expired")
	}
}

// followUp is an edit (content non-empty) or a retraction (content empty)
// of the comment createURI, by actor, under audience.
func (f *convFx) followUp(createURI, actor, audience, content string, published time.Time) *federation.Envelope {
	raw := func(v string) json.RawMessage { b, _ := json.Marshal(v); return b }
	env := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityDelete,
		ID: f.origin + "/activities/" + uuid.NewString(), Actor: actor, Published: published, Object: createURI,
		Extra: map[string]json.RawMessage{federation.MemberObjectType: raw("Note"), federation.MemberAudience: raw(audience)}}
	if content != "" {
		env.Type = federation.ActivityUpdate
		env.Extra[federation.MemberContent] = raw(content)
	}
	return env
}

// row is the received comment as stored: text, whether it is deleted,
// and the edit it shows.
func (f *convFx) row(activity string) (content string, deleted bool, revision string) {
	f.t.Helper()
	var rev *string
	err := f.pool.QueryRow(context.Background(), `SELECT content, deleted_at IS NOT NULL, revision_activity_uri
		 FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, activity).Scan(&content, &deleted, &rev)
	if err != nil {
		f.t.Fatalf("received comment %s: %v", activity, err)
	}
	if rev != nil {
		revision = *rev
	}
	return content, deleted, revision
}

func (f *convFx) apply(env *federation.Envelope) (bool, federation.InboxStatus, string) {
	f.t.Helper()
	dec, err := f.svc.ApplyCommentFollowUp(context.Background(), f.peerID, env)
	if err != nil {
		f.t.Fatalf("%s: %v", env.Type, err)
	}
	return dec.Applied, dec.Refused, dec.Wait
}

func (f *convFx) created() (*federation.Envelope, string) {
	f.t.Helper()
	env := f.comment()
	if dec, err := f.svc.ApplyComment(context.Background(), f.peerID, env); err != nil || !dec.Applied {
		f.t.Fatalf("the comment did not apply: %+v %v", dec, err)
	}
	return env, f.origin + "/users/alice"
}

// Edits apply in (published, id) order whatever order they arrive in; an
// older or repeated edit changes nothing; a retraction is final, and a
// distinct edit after it is refused.
func TestApplyCommentFollowUp_EditOrderAndFinalDelete(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	c, alice := f.created()
	t0 := time.Now().UTC().Truncate(time.Microsecond)
	newer := f.followUp(c.ID, alice, f.grant, "Second edit.", t0.Add(2*time.Second))
	older := f.followUp(c.ID, alice, f.grant, "First edit.", t0.Add(time.Second))
	if ok, ref, _ := f.apply(newer); !ok || ref != "" {
		t.Fatalf("the newer edit: applied=%v refused=%q", ok, ref)
	}
	if ok, _, _ := f.apply(older); !ok {
		t.Fatal("an older edit must be processed (and change nothing)")
	}
	if content, _, rev := f.row(c.ID); content != "Second edit." || rev != newer.ID {
		t.Fatalf("after reordered edits: %q shown by %s, want the newer edit", content, rev)
	}
	if ok, _, _ := f.apply(newer); !ok {
		t.Fatal("a repeated edit must be processed")
	}
	// Equal published time: the greater id wins, byte by byte.
	tie := f.followUp(c.ID, alice, f.grant, "Tie edit.", newer.Published)
	tie.ID = newer.ID + "z"
	f.apply(tie)
	if content, _, rev := f.row(c.ID); content != "Tie edit." || rev != tie.ID {
		t.Fatalf("an equal-time edit with a greater id: %q by %s", content, rev)
	}
	del := f.followUp(c.ID, alice, f.grant, "", t0.Add(3*time.Second))
	if ok, ref, _ := f.apply(del); !ok || ref != "" {
		t.Fatalf("the retraction: applied=%v refused=%q", ok, ref)
	}
	if content, deleted, _ := f.row(c.ID); !deleted || content != "" {
		t.Fatalf("after the retraction: %q deleted=%v", content, deleted)
	}
	late := f.followUp(c.ID, alice, f.grant, "Resurrected?", t0.Add(4*time.Second))
	if ok, ref, _ := f.apply(late); ok || ref != federation.InboxStatusConversationInvalid {
		t.Fatalf("a distinct edit after the retraction: applied=%v refused=%q, want conversation_invalid", ok, ref)
	}
	if content, deleted, _ := f.row(c.ID); !deleted || content != "" {
		t.Fatalf("an edit after the retraction brought the comment back: %q deleted=%v", content, deleted)
	}
	if ok, _, _ := f.apply(del); !ok {
		t.Fatal("a repeated retraction must be processed")
	}
}

// An edit waits for a comment that has not arrived; a retraction that
// arrives first, under the live grant of its post, is recorded, so the
// waiting edit is refused and the comment, when it arrives, is stored
// deleted.
func TestApplyCommentFollowUp_BeforeTheComment(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	c := f.comment()
	alice := f.origin + "/users/alice"
	edit := f.followUp(c.ID, alice, f.grant, "Early edit.", time.Now().UTC())
	if ok, ref, wait := f.apply(edit); ok || ref != "" || wait != "awaiting_original" {
		t.Fatalf("an edit before its comment: applied=%v refused=%q wait=%q, want awaiting_original", ok, ref, wait)
	}
	del := f.followUp(c.ID, alice, f.grant, "", time.Now().UTC())
	if ok, ref, _ := f.apply(del); !ok || ref != "" {
		t.Fatalf("a retraction before its comment: applied=%v refused=%q", ok, ref)
	}
	if ok, ref, wait := f.apply(edit); ok || ref != federation.InboxStatusConversationInvalid || wait != "" {
		t.Fatalf("the waiting edit after the retraction: applied=%v refused=%q wait=%q, want conversation_invalid", ok, ref, wait)
	}
	if dec, err := f.svc.ApplyComment(context.Background(), f.peerID, c); err != nil || !dec.Applied {
		t.Fatalf("the comment after its retraction: %+v %v", dec, err)
	}
	if content, deleted, rev := f.row(c.ID); !deleted || content != "" || rev != "" {
		t.Fatalf("the comment arriving after its retraction: %q deleted=%v revision=%q, want stored deleted", content, deleted, rev)
	}
}

// Only the exact association: another actor or another grant is refused,
// and nothing changes.
func TestApplyCommentFollowUp_RefusesAnotherActorOrGrant(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	c, alice := f.created()
	other := f.origin + "/activities/" + uuid.NewString()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'post', $4, 'comment', 'live')`, f.peerID, other, alice, f.origin+"/posts/"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	cases := map[string]*federation.Envelope{
		"edit by another actor":          f.followUp(c.ID, f.origin+"/users/mallory", f.grant, "Not mine.", time.Now().UTC()),
		"retraction by another actor":    f.followUp(c.ID, f.origin+"/users/mallory", f.grant, "", time.Now().UTC()),
		"retraction under another grant": f.followUp(c.ID, alice, other, "", time.Now().UTC()),
	}
	for name, env := range cases {
		if ok, ref, _ := f.apply(env); ok || ref != federation.InboxStatusConversationInvalid {
			t.Errorf("%s: applied=%v refused=%q, want conversation_invalid", name, ok, ref)
		}
	}
	if content, deleted, rev := f.row(c.ID); content != "Nice lighting." || deleted || rev != "" {
		t.Fatalf("a refused follow-up changed the comment: %q deleted=%v revision=%q", content, deleted, rev)
	}
}

// Under a grant that ended (revoked) or expired, an edit is refused, so no
// new content arrives, and the exact retraction still applies.
func TestApplyCommentFollowUp_AfterTheGrantEnds(t *testing.T) {
	for _, end := range []string{
		`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`,
		`UPDATE federation_inbound_grants SET expires_at = clock_timestamp() - interval '1 second' WHERE peer_id = $1 AND grant_activity_uri = $2`,
	} {
		f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
		c, alice := f.created()
		if _, err := f.pool.Exec(context.Background(), end, f.peerID, f.grant); err != nil {
			t.Fatal(err)
		}
		edit := f.followUp(c.ID, alice, f.grant, "Too late.", time.Now().UTC())
		if ok, ref, _ := f.apply(edit); ok || ref != federation.InboxStatusAudienceRefused {
			t.Fatalf("an edit under an ended grant: applied=%v refused=%q, want audience_refused", ok, ref)
		}
		if content, _, _ := f.row(c.ID); content != "Nice lighting." {
			t.Fatalf("new content arrived under an ended grant: %q", content)
		}
		if ok, ref, _ := f.apply(f.followUp(c.ID, alice, f.grant, "", time.Now().UTC())); !ok || ref != "" {
			t.Fatalf("the exact retraction under an ended grant: applied=%v refused=%q", ok, ref)
		}
		if _, deleted, _ := f.row(c.ID); !deleted {
			t.Fatal("the exact retraction did not remove the comment")
		}
		// A retraction of a comment that never arrived, under the ended
		// grant, records nothing.
		if ok, ref, _ := f.apply(f.followUp(f.origin+"/activities/"+uuid.NewString(), alice, f.grant, "", time.Now().UTC())); ok || ref != federation.InboxStatusAudienceRefused {
			t.Fatalf("a retraction of an unknown comment under an ended grant: applied=%v refused=%q", ok, ref)
		}
	}
}

// The peer is decided in the receiver's transaction, not by the
// dispatcher's earlier snapshot: a retraction queued while the peer is
// paused, or after it renegotiated without the profile, is refused and
// changes nothing.
func TestApplyCommentFollowUp_PeerStateDecides(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	c, alice := f.created()
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerID); err != nil {
		t.Fatal(err)
	}
	if ok, ref, _ := f.apply(f.followUp(c.ID, alice, f.grant, "", time.Now().UTC())); ok || ref != federation.InboxStatusPeerDisabled {
		t.Fatalf("a retraction from a paused peer: applied=%v refused=%q, want peer_disabled", ok, ref)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = TRUE, capabilities = $2::jsonb WHERE id = $1`,
		f.peerID, `["`+federation.ProfileShareLifecycle1+`"]`); err != nil {
		t.Fatal(err)
	}
	if ok, ref, _ := f.apply(f.followUp(c.ID, alice, f.grant, "", time.Now().UTC())); ok || ref != federation.InboxStatusProfileNotNegotiated {
		t.Fatalf("a retraction after the peer renegotiated without the profile: applied=%v refused=%q", ok, ref)
	}
	if content, deleted, _ := f.row(c.ID); deleted || content != "Nice lighting." {
		t.Fatalf("a refused retraction changed the comment: %q deleted=%v", content, deleted)
	}
}

// A retraction with no applied grant and no accepted comment is refused
// and records no tombstone.
func TestApplyCommentFollowUp_NoAppliedGrant(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	alice := f.origin + "/users/alice"
	original := f.origin + "/activities/" + uuid.NewString()
	unknownGrant := f.origin + "/activities/" + uuid.NewString()
	if ok, ref, _ := f.apply(f.followUp(original, alice, unknownGrant, "", time.Now().UTC())); ok || ref != federation.InboxStatusAudienceRefused {
		t.Fatalf("a retraction under no applied grant: applied=%v refused=%q, want audience_refused", ok, ref)
	}
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_comment_tombstones WHERE peer_id = $1`, f.peerID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused retraction recorded %d tombstones (%v)", n, err)
	}
}

// An original and its early retraction serialize on the comment identity:
// with both observed waiting for it, whichever runs first, the comment
// ends deleted.
func TestApplyCommentFollowUp_OriginalAndRetractionSerialize(t *testing.T) {
	ctx := context.Background()
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	c := f.comment()
	alice := f.origin + "/users/alice"
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text || ' ' || $2, 0))`, f.peerID, c.ID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		what string
		ok   bool
		err  error
	}
	done := make(chan result, 2)
	go func() {
		dec, err := f.svc.ApplyComment(ctx, f.peerID, c)
		done <- result{"original", dec.Applied, err}
	}()
	go func() {
		dec, err := f.svc.ApplyCommentFollowUp(ctx, f.peerID, f.followUp(c.ID, alice, f.grant, "", time.Now().UTC()))
		done <- result{"retraction", dec.Applied, err}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the original and the retraction did not both wait on the comment identity (%d waiting)", waiting)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		r := <-done
		if r.err != nil || !r.ok {
			t.Fatalf("the %s: applied=%v err=%v", r.what, r.ok, r.err)
		}
	}
	if content, deleted, _ := f.row(c.ID); !deleted || content != "" {
		t.Fatalf("after the original and its retraction: %q deleted=%v, want stored deleted", content, deleted)
	}
}

// Edits are ordered by the full signed published instant: two edits
// inside one microsecond apply in nanosecond order whatever order they
// arrive in, and the nanoseconds are kept.
func TestApplyCommentFollowUp_NanosecondOrder(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	c, alice := f.created()
	// After the comment's Create, which is now its initial version.
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	later := f.followUp(c.ID, alice, f.grant, "Later by 500ns.", base.Add(600*time.Nanosecond))
	earlier := f.followUp(c.ID, alice, f.grant, "Earlier by 500ns.", base.Add(100*time.Nanosecond))
	later.ID, earlier.ID = f.origin+"/activities/00000000-0000-4000-8000-000000000001", f.origin+"/activities/ffffffff-ffff-4fff-bfff-ffffffffffff"
	f.apply(later)
	f.apply(earlier)
	content, _, rev := f.row(c.ID)
	if content != "Later by 500ns." || rev != later.ID {
		t.Fatalf("edits inside one microsecond: %q by %s, want the later one whatever the id order", content, rev)
	}
	var seconds int64
	var nanos int32
	if err := f.pool.QueryRow(context.Background(), `SELECT revision_published_seconds, revision_published_nanos
		 FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, c.ID).Scan(&seconds, &nanos); err != nil {
		t.Fatal(err)
	}
	if seconds != later.Published.Unix() || nanos != int32(later.Published.Nanosecond()) || nanos%1000 == 0 {
		t.Fatalf("stored revision time %d.%09d, want %d.%09d", seconds, nanos, later.Published.Unix(), later.Published.Nanosecond())
	}
}

// §16.8: a retraction waits for nothing. Received under an applied, live,
// peer-wide comment grant before that grant's snapshot is stored, it is
// kept for the exact peer, actor, grant and Create; the snapshot and then
// the comment arrive, and the comment is stored retracted.
func TestApplyCommentFollowUp_EarlyRetractionBeforeSnapshot(t *testing.T) {
	ctx := context.Background()
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	if _, err := f.pool.Exec(ctx, `DELETE FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant); err != nil {
		t.Fatal(err)
	}
	c := f.comment()
	alice := f.origin + "/users/alice"
	if ok, ref, wait := f.apply(f.followUp(c.ID, alice, f.grant, "", time.Now().UTC())); !ok || ref != "" || wait != "" {
		t.Fatalf("an early retraction before the snapshot: applied=%v refused=%q wait=%q, want recorded", ok, ref, wait)
	}
	var n int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_post_comment_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4`,
		f.peerID, c.ID, alice, f.grant).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the early retraction was not kept for its exact identity (%d, %v)", n, err)
	}
	// The snapshot arrives, then the comment.
	if _, err := f.pool.Exec(ctx, `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour', 'Lighting pass.', 'public', TRUE, now(), now(), 'fixture')`,
		f.peerID, f.grant, f.post, alice); err != nil {
		t.Fatal(err)
	}
	if dec, err := f.svc.ApplyComment(ctx, f.peerID, c); err != nil || !dec.Applied {
		t.Fatalf("the comment after its early retraction: %+v %v", dec, err)
	}
	if content, deleted, _ := f.row(c.ID); !deleted || content != "" {
		t.Fatalf("the comment arriving after the snapshot: %q deleted=%v, want stored retracted", content, deleted)
	}
}

// ADR 0108 Lifecycle: an edit replaces the current version only when it is
// newer by signed published, then activity id, and before any edit the
// current version is the signed Create. A first edit that sorts before the
// Create leaves the original text; an edit later in the same microsecond
// is ordered by the exact instant.
func TestApplyCommentFollowUp_FirstEditOrderedAfterCreate(t *testing.T) {
	ctx := context.Background()
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	created := time.Date(2026, 12, 9, 9, 0, 0, 123456500, time.UTC)
	c := f.comment()
	c.Published = created
	if dec, err := f.svc.ApplyComment(ctx, f.peerID, c); err != nil || !dec.Applied {
		t.Fatalf("the comment: %+v %v", dec, err)
	}
	alice := f.origin + "/users/alice"
	before := f.followUp(c.ID, alice, f.grant, "Before the Create.", created.Add(-200*time.Nanosecond))
	before.ID = f.origin + "/activities/ffffffff-ffff-4fff-bfff-ffffffffffff"
	if ok, ref, _ := f.apply(before); !ok || ref != "" {
		t.Fatalf("a first edit older than the Create: applied=%v refused=%q, want processed and unchanged", ok, ref)
	}
	if content, _, rev := f.row(c.ID); content != "Nice lighting." || rev != "" {
		t.Fatalf("a first edit older than the Create changed the comment: %q revision %q", content, rev)
	}
	after := f.followUp(c.ID, alice, f.grant, "After the Create.", created.Add(200*time.Nanosecond))
	after.ID = f.origin + "/activities/00000000-0000-4000-8000-000000000001"
	f.apply(after)
	if content, _, rev := f.row(c.ID); content != "After the Create." || rev != after.ID {
		t.Fatalf("an edit later in the same microsecond: %q revision %q, want it applied", content, rev)
	}
	// A row stored before the Create's nanoseconds were kept is ordered by
	// published_at, to the microsecond.
	legacy := f.comment()
	if dec, err := f.svc.ApplyComment(ctx, f.peerID, legacy); err != nil || !dec.Applied {
		t.Fatalf("the legacy comment: %+v %v", dec, err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE federation_received_post_comments SET published_seconds = NULL, published_nanos = NULL
		 WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, legacy.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := f.apply(f.followUp(legacy.ID, alice, f.grant, "Older than the legacy Create.", legacy.Published.Add(-time.Second))); !ok {
		t.Fatal("an older edit of a legacy row must be processed")
	}
	if content, _, _ := f.row(legacy.ID); content != "Nice lighting." {
		t.Fatalf("an older edit changed a legacy row: %q", content)
	}
	if ok, _, _ := f.apply(f.followUp(legacy.ID, alice, f.grant, "Newer than the legacy Create.", legacy.Published.Add(time.Second))); !ok {
		t.Fatal("a newer edit of a legacy row must be processed")
	}
	if content, _, _ := f.row(legacy.ID); content != "Newer than the legacy Create." {
		t.Fatalf("a newer edit did not apply to a legacy row: %q", content)
	}
}

// commenter is a local user of the fixture's receiver; AuthorizeComment
// runs for it in its own transaction.
func (f *convFx) commenter() int64 {
	f.t.Helper()
	var ref int64
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'commenter', 1) RETURNING ref`,
		"rc-"+uuid.NewString()[:8]).Scan(&ref); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		if _, err := f.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, ref); err != nil {
			f.t.Errorf("cleanup commenter: %v", err)
		}
	})
	return ref
}

func (f *convFx) receivedID() uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, f.grant).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *convFx) authorizeComment(caller int64, id uuid.UUID) (receivedposts.CommentTarget, receivedposts.CommentDecision, error) {
	var target receivedposts.CommentTarget
	var dec receivedposts.CommentDecision
	err := pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error {
		var err error
		target, dec, err = f.svc.AuthorizeComment(context.Background(), tx, caller, id)
		return err
	})
	return target, dec, err
}

func (f *convFx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// A comment on a received post (#1608) needs what reading its
// conversation needs, and the snapshot's comments_enabled; the target is
// the received record's.
func TestAuthorizeComment_ScopeSnapshotGrantAndPeerDecide(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, id := f.commenter(), f.receivedID()
	decide := func(what string, want receivedposts.CommentDecision) receivedposts.CommentTarget {
		t.Helper()
		target, dec, err := f.authorizeComment(caller, id)
		if err != nil || dec != want {
			t.Fatalf("%s: decision %d (%v), want %d", what, dec, err, want)
		}
		return target
	}
	target := decide("live peer-wide comment grant", receivedposts.CommentAllowed)
	if target.ReceivedID != id || target.PeerID != f.peerID || target.ObjectURI != f.post || target.AuthorURI != f.origin+"/users/alice" || target.Title != "Harbour" {
		t.Fatalf("target %+v", target)
	}
	if _, dec, err := f.authorizeComment(caller, uuid.New()); err != nil || dec != receivedposts.CommentNotFound {
		t.Fatalf("unknown id: %d (%v)", dec, err)
	}
	if _, dec, err := f.authorizeComment(0, id); err != nil || dec != receivedposts.CommentNotFound {
		t.Fatalf("no caller: %d (%v)", dec, err)
	}

	f.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	decide("view scope", receivedposts.CommentOutOfScope)
	f.exec(`UPDATE federation_inbound_grants SET scope = 'comment' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)

	f.exec(`UPDATE federation_received_posts SET comments_enabled = FALSE WHERE id = $1`, id)
	decide("comments disabled", receivedposts.CommentsDisabled)
	f.exec(`UPDATE federation_received_posts SET comments_enabled = TRUE WHERE id = $1`, id)

	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerID)
	decide("peer disabled", receivedposts.CommentNotFound)
	f.exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peerID)

	f.exec(`UPDATE federation_received_posts SET author_actor_uri = 'https://elsewhere.example/users/alice' WHERE id = $1`, id)
	decide("author on another origin", receivedposts.CommentNotFound)
	f.exec(`UPDATE federation_received_posts SET author_actor_uri = $2 WHERE id = $1`, id, f.origin+"/users/alice")

	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	decide("revoked", receivedposts.CommentNotFound)
}

// A grant bound to one user takes that user's comment, and only that
// user's (#1608): the record is read by its recipient alone, so a named
// grant at comment scope or above allows its user to comment while the
// snapshot takes comments, a named view grant shows no conversation and
// refuses the action as out of scope, and any other local user is
// answered as for a read, not found. Rebinding the grant to another user
// moves the action with it.
func TestAuthorizeComment_NamedGrantIsItsUsersAlone(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, id := f.commenter(), f.receivedID()
	ctx := context.Background()
	var other int64
	if err := f.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'named other', 1) RETURNING ref`,
		"named_other_"+uuid.NewString()[:8]).Scan(&other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, other) })
	bind := func(ref int64) {
		t.Helper()
		f.exec(`UPDATE federation_inbound_grants SET target_user_uri = $3, recipient_user_ref = $4 WHERE peer_id = $1 AND grant_activity_uri = $2`,
			f.peerID, f.grant, "https://named.example/users/"+strconv.FormatInt(ref, 10), ref)
	}
	decide := func(what string, who int64, want receivedposts.CommentDecision) {
		t.Helper()
		_, dec, err := f.authorizeComment(who, id)
		if err != nil || dec != want {
			t.Fatalf("%s: decision %d (%v), want %d", what, dec, err, want)
		}
	}
	bind(caller)
	decide("named comment grant, its user", caller, receivedposts.CommentAllowed)
	decide("named comment grant, another user", other, receivedposts.CommentNotFound)

	f.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	decide("named view grant, its user", caller, receivedposts.CommentOutOfScope)
	f.exec(`UPDATE federation_inbound_grants SET scope = 'remix' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	decide("named remix grant, its user", caller, receivedposts.CommentAllowed)

	f.exec(`UPDATE federation_received_posts SET comments_enabled = FALSE WHERE id = $1`, id)
	decide("named grant, comments disabled", caller, receivedposts.CommentsDisabled)
	f.exec(`UPDATE federation_received_posts SET comments_enabled = TRUE WHERE id = $1`, id)

	bind(other)
	decide("rebound to another user, the first", caller, receivedposts.CommentNotFound)
	decide("rebound to another user, that user", other, receivedposts.CommentAllowed)

	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	decide("named grant revoked", other, receivedposts.CommentNotFound)
}

// authorizeBlocked runs AuthorizeComment under blockedOnGrants and
// returns the decision.
func (f *convFx) authorizeBlocked(caller int64, id uuid.UUID, ready func() bool, change string) (receivedposts.CommentDecision, time.Time) {
	f.t.Helper()
	var dec receivedposts.CommentDecision
	started := f.blockedOnGrants("AuthorizeComment", func() error {
		var err error
		_, dec, err = f.authorizeComment(caller, id)
		return err
	}, ready, change)
	return dec, started
}

// blockedOnGrants runs authorize (an authorisation that takes the post's
// grant rows FOR SHARE, as lockAuthorized does) while another transaction
// holds the grant row FOR UPDATE, waits until it is observed blocked on
// that row, runs change in the holder (which then commits) once ready
// allows, waits for authorize to return and returns when its transaction
// started.
func (f *convFx) blockedOnGrants(what string, authorize func() error, ready func() bool, change string) time.Time {
	f.t.Helper()
	ctx := context.Background()
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 FOR UPDATE`,
		f.peerID, f.grant); err != nil {
		f.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- authorize() }()
	var started time.Time
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := f.pool.QueryRow(ctx, `SELECT xact_start FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE '%FROM federation_inbound_grants%object_uri = $3%FOR SHARE%'`).Scan(&started)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) || time.Now().After(deadline) {
			f.t.Fatalf("%s never blocked on the grant rows: %v", what, err)
		}
		select {
		case err := <-done:
			f.t.Fatalf("%s returned without waiting for the grant rows: %v", what, err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	for !ready() {
		time.Sleep(20 * time.Millisecond)
	}
	if change != "" {
		if _, err := holder.Exec(ctx, change, f.peerID, f.grant); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := holder.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	if err := <-done; err != nil {
		f.t.Fatal(err)
	}
	return started
}

// A revoke committed while AuthorizeComment waits for the grant rows is
// seen by its second read: nothing is authorised.
func TestAuthorizeComment_RevokeDuringLockWaitIsSeen(t *testing.T) {
	f := newConvFx(t, "NULL")
	dec, _ := f.authorizeBlocked(f.commenter(), f.receivedID(), func() bool { return true },
		`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`)
	if dec != receivedposts.CommentNotFound {
		t.Fatalf("a grant revoked during the lock wait: decision %d, want not found", dec)
	}
}

// A grant that expires while AuthorizeComment waits for the grant rows is
// judged by the database clock after the wait, not by the transaction's
// start time (which the read rule's now() is): nothing is authorised.
func TestAuthorizeComment_GrantExpiringDuringLockWaitIsRefused(t *testing.T) {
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
	dec, started := f.authorizeBlocked(f.commenter(), f.receivedID(), past, "")
	if !started.Before(expires) {
		t.Fatalf("fixture not established: the waiting transaction started at %s, not before the expiry %s", started, expires)
	}
	if dec != receivedposts.CommentNotFound {
		t.Fatalf("a grant that expired during the lock wait: decision %d, want not found", dec)
	}
}

// listedIDs is the received-post list the handler answers caller, in order.
func (f *convFx) listedIDs(caller int64) []uuid.UUID {
	f.t.Helper()
	h := &receivedposts.Handler{Service: f.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: caller})
	resp, err := h.ListReceivedPosts(ctx, openapi.ListReceivedPostsRequestObject{})
	if err != nil {
		f.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitListReceivedPostsResponse(w); err != nil || w.Code != http.StatusOK {
		f.t.Fatalf("list: %d (%v) %s", w.Code, err, w.Body.String())
	}
	var out struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		f.t.Fatal(err)
	}
	var ids []uuid.UUID
	for _, it := range out.Items {
		ids = append(ids, it.ID)
	}
	return ids
}

// readable is the handler's answer to a read of received post id by
// caller: the status and whether the conversation is visible.
func (f *convFx) readable(caller int64, id uuid.UUID) (int, bool) {
	f.t.Helper()
	h := &receivedposts.Handler{Service: f.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: caller})
	resp, err := h.GetReceivedPost(ctx, openapi.GetReceivedPostRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitGetReceivedPostResponse(w); err != nil {
		f.t.Fatal(err)
	}
	var out struct {
		ConversationVisible bool `json:"conversation_visible"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out.ConversationVisible
}

// successor ends the grant prev and adds a live peer-wide grant of the
// fixture's post that supersedes it in the same tuple, at scope; with
// snapshot it also stores that grant's own received post, whose id it
// returns.
func (f *convFx) successor(prev, scope string, snapshot bool) (string, uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'superseded', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, prev)
	next := f.origin + "/activities/" + uuid.NewString()
	f.exec(`INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, supersedes_activity_uri)
		 VALUES ($1, $2, $3, 'post', $4, $5, 'live', $6)`, f.peerID, next, f.origin+"/users/alice", f.post, scope, prev)
	if !snapshot {
		return next, uuid.Nil
	}
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour, revised', 'Lighting pass.', 'public', TRUE, now(), now(), 'fixture') RETURNING id`,
		f.peerID, next, f.post, f.origin+"/users/alice").Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return next, id
}

// The list shows a post once per live grant: an earlier record read through
// a successor is left out once that successor's own snapshot is held, and
// listed while it is not. A read by id is unchanged, each record keeping
// its own scope, and an independent grant tuple is never merged.
func TestListReceivedPosts_PrefersTheCurrentGrantsOwnSnapshot(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, original := f.commenter(), f.receivedID()
	want := func(what string, ids ...uuid.UUID) {
		t.Helper()
		if got := f.listedIDs(caller); len(got) != len(ids) || (len(ids) > 0 && !sameIDs(got, ids)) {
			t.Fatalf("%s: listed %v, want %v", what, got, ids)
		}
	}
	read := func(what string, id uuid.UUID, conversation bool) {
		t.Helper()
		if st, conv := f.readable(caller, id); st != http.StatusOK || conv != conversation {
			t.Fatalf("%s: %d conversation %v, want 200 %v", what, st, conv, conversation)
		}
	}
	want("one comment grant", original)

	// A view successor with no snapshot of its own: the original is listed,
	// read through it, view only.
	view, _ := f.successor(f.grant, "view", false)
	want("successor without a snapshot", original)
	read("the original through the view successor", original, false)

	// Its own snapshot arrives: listed instead; the original stays readable
	// by its id, view only.
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour, revised', 'Lighting pass.', 'public', TRUE, now(), now(), 'fixture')`,
		f.peerID, view, f.post, f.origin+"/users/alice"); err != nil {
		t.Fatal(err)
	}
	var current uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, view).Scan(&current); err != nil {
		t.Fatal(err)
	}
	want("the successor's own snapshot is held", current)
	read("the original by its id", original, false)
	read("the current snapshot", current, false)

	// An independent tuple (a grant for this user only) is its own entry.
	named := f.origin + "/activities/" + uuid.NewString()
	f.exec(`INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, target_user_uri, recipient_user_ref)
		 VALUES ($1, $2, $3, 'post', $4, 'comment', 'live', 'https://receiver.example/users/c', $5)`, f.peerID, named, f.origin+"/users/alice", f.post, caller)
	var namedID uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour', 'Lighting pass.', 'public', TRUE, now(), now(), 'fixture') RETURNING id`,
		f.peerID, named, f.post, f.origin+"/users/alice").Scan(&namedID); err != nil {
		t.Fatal(err)
	}
	want("an independent tuple", namedID, current)

	// Another user sees neither the named grant nor more than one entry.
	other := f.commenter()
	if got := f.listedIDs(other); len(got) != 1 || got[0] != current {
		t.Fatalf("another user lists %v, want only %s", got, current)
	}
}

// The other direction: a view grant's record is left out of the list once
// a comment successor's own snapshot is held, and keeps its own view scope
// when read by its id, while the successor's shows the conversation.
func TestListReceivedPosts_ViewThenCommentSuccessor(t *testing.T) {
	f := newConvFx(t, "NULL")
	f.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	caller, original := f.commenter(), f.receivedID()
	_, current := f.successor(f.grant, "comment", true)
	if got := f.listedIDs(caller); len(got) != 1 || got[0] != current {
		t.Fatalf("listed %v, want only the comment successor's %s", got, current)
	}
	if st, conv := f.readable(caller, original); st != http.StatusOK || conv {
		t.Fatalf("the view record by its id: %d conversation %v, want 200 and none", st, conv)
	}
	if st, conv := f.readable(caller, current); st != http.StatusOK || !conv {
		t.Fatalf("the comment successor's record: %d conversation %v, want 200 and visible", st, conv)
	}
}

func sameIDs(a, b []uuid.UUID) bool {
	seen := map[uuid.UUID]int{}
	for _, x := range a {
		seen[x]++
	}
	for _, x := range b {
		seen[x]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// replyFx posts through the handler on the conversation fixture.
type replyFx struct{ *ownCommentFx }

// post is one CreateReceivedPostComment of received post id by who, with
// caps: the written answer.
func (f replyFx) post(who int64, id uuid.UUID, body openapi.ReceivedPostCommentCreate, caps ...string) answer {
	f.t.Helper()
	resp, err := f.h.CreateReceivedPostComment(f.as(who, caps...), openapi.CreateReceivedPostCommentRequestObject{Id: id, Body: &body})
	if err != nil {
		f.t.Fatal(err)
	}
	return written(f.t, resp.VisitCreateReceivedPostCommentResponse)
}

// applied applies env (a conversation Create of the fixture's peer) and
// returns its Create id.
func (f replyFx) applied(env *federation.Envelope) string {
	f.t.Helper()
	if dec, err := f.svc.ApplyComment(context.Background(), f.peerID, env); err != nil || !dec.Applied {
		f.t.Fatalf("the conversation comment did not apply: %+v %v", dec, err)
	}
	return env.ID
}

// A reply on a received post (#1608) names its parent by the Create id the
// record's conversation shows, and only such a parent: one delivered by
// the record's peer, associated with exactly this record under the grant it
// arrived under, and not deleted. The reply is the caller's v1 comment
// Create with the parent's exact id as in_reply_to_uri (the wire
// inReplyTo), bound to the record's peer, addressed to the post's author
// alone and with no conversation-1 member. Every other parent (unknown, of
// another post's record, an older record's association hidden by a
// successor's own snapshot, deleted) is the same 404 as an unknown post and
// records nothing; an empty in_reply_to is a 400. The comment rule decides
// first: below comment scope is 403 and a revoke 404, whatever the parent.
// A named grant takes its own user's reply only. Without in_reply_to the
// comment stays top-level.
func TestCreateReceivedPostComment_ReplyToTheVisibleConversation(t *testing.T) {
	f := replyFx{newOwnCommentFx(t)}
	ctx := context.Background()
	caller, id := f.commenter(), f.receivedID()
	parent := f.applied(f.convFx.comment())
	str := func(s string) *string { return &s }

	refused := func(what string, who int64, rec uuid.UUID, body openapi.ReceivedPostCommentCreate, want int) {
		t.Helper()
		before := f.activityCount(caller, who)
		if a := f.post(who, rec, body, "posts.comment"); a.status != want || a.cache != "no-store" {
			t.Fatalf("%s: %+v, want %d no-store", what, a, want)
		}
		if n := f.activityCount(caller, who); n != before {
			t.Fatalf("%s recorded %d activities", what, n-before)
		}
	}

	// The reply: recorded with the parent's exact id, bound and addressed
	// as a top-level comment is.
	a := f.post(caller, id, openapi.ReceivedPostCommentCreate{Body: "  Agreed, the dusk light works.  ", InReplyTo: str(parent)}, "posts.comment")
	var created struct {
		ActivityURI string `json:"activity_uri"`
		Content     string `json:"content"`
	}
	if a.status != http.StatusCreated || a.cache != "no-store" || json.Unmarshal([]byte(a.body), &created) != nil || created.Content != "Agreed, the dusk light works." {
		t.Fatalf("reply: %+v", a)
	}
	var payload []byte
	var to, cc string
	if err := f.pool.QueryRow(ctx, `SELECT payload, to_uris::text, cc_uris::text FROM activities
		 WHERE activity_uri = $1 AND actor_user_ref = $2 AND activity_type = 'Create' AND object_kind = 'comment'`,
		created.ActivityURI, caller).Scan(&payload, &to, &cc); err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatal(err)
	}
	if p["in_reply_to_uri"] != parent || p["target_peer_id"] != f.peerID.String() || p["target_uri"] != f.convFx.post || p["target_post_id"] != id.String() {
		t.Fatalf("the reply's payload: %s", payload)
	}
	if to != `["`+f.origin+`/users/alice"]` || cc != "[]" {
		t.Fatalf("the reply is addressed to %s, cc %s: want the post's author alone", to, cc)
	}
	wire, err := federation.WireMembers(federation.ActivityCreate, "comment", payload, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	var inReplyTo string
	if err := json.Unmarshal(wire[federation.MemberInReplyTo], &inReplyTo); err != nil || inReplyTo != parent || len(wire) != 3 ||
		wire[federation.MemberContent] == nil || wire[federation.MemberObjectType] == nil {
		t.Fatalf("the reply's wire members: %v, want exactly object_type, content and inReplyTo %s", wire, parent)
	}

	// No in_reply_to: top-level, as before.
	if a := f.post(caller, id, openapi.ReceivedPostCommentCreate{Body: "A top-level note."}, "posts.comment"); a.status != http.StatusCreated {
		t.Fatalf("top-level: %+v", a)
	}
	var topLevelParent *string
	if err := f.pool.QueryRow(ctx, `SELECT payload->>'in_reply_to_uri' FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Create'
		 ORDER BY published_at DESC, id DESC LIMIT 1`, caller).Scan(&topLevelParent); err != nil || topLevelParent != nil {
		t.Fatalf("the top-level comment names a parent: %v (%v)", topLevelParent, err)
	}

	refused("an empty in_reply_to", caller, id, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str("")}, http.StatusBadRequest)
	refused("an unknown parent", caller, id, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(f.origin + "/activities/" + uuid.NewString())}, http.StatusNotFound)
	refused("the post's own URI as the parent", caller, id, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(f.convFx.post)}, http.StatusNotFound)
	refused("an unknown record", caller, uuid.New(), openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(parent)}, http.StatusNotFound)

	// A comment of the same peer on another post's record, under that
	// record's own grant.
	otherGrant, otherPost := f.origin+"/activities/"+uuid.NewString(), f.origin+"/posts/"+uuid.NewString()
	f.exec(`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'post', $4, 'comment', 'live')`, f.peerID, otherGrant, f.origin+"/users/alice", otherPost)
	f.exec(`INSERT INTO federation_received_posts (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Elsewhere', 'Another post.', 'public', TRUE, now(), now(), 'fixture')`, f.peerID, otherGrant, otherPost, f.origin+"/users/alice")
	elsewhere := f.convFx.comment()
	elsewhere.Object = otherPost
	audience, _ := json.Marshal(otherGrant)
	elsewhere.Extra[federation.MemberAudience] = audience
	refused("a comment of another post's record", caller, id, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(f.applied(elsewhere))}, http.StatusNotFound)

	// The comment rule decides first.
	f.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	refused("a reply below comment scope", caller, id, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(parent)}, http.StatusForbidden)
	f.exec(`UPDATE federation_inbound_grants SET scope = 'comment' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)

	// A named grant: its user's reply, nobody else's.
	other := f.commenter()
	var callerName string
	if err := f.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, caller).Scan(&callerName); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE federation_inbound_grants SET target_user_uri = $3, recipient_user_ref = $4 WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, f.grant, receiverBase+"/users/"+callerName, caller)
	if a := f.post(caller, id, openapi.ReceivedPostCommentCreate{Body: "Named reply.", InReplyTo: str(parent)}, "posts.comment"); a.status != http.StatusCreated {
		t.Fatalf("the named grant's own user: %+v", a)
	}
	refused("another user under the named grant", other, id, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(parent)}, http.StatusNotFound)
	f.exec(`UPDATE federation_inbound_grants SET target_user_uri = NULL, recipient_user_ref = NULL WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)

	// A parent its author has since deleted (the peer's Delete, applied).
	gone := f.applied(f.convFx.comment())
	if ok, refusedBy, _ := f.convFx.apply(f.followUp(gone, f.origin+"/users/alice", f.grant, "", time.Now().UTC().Add(time.Second))); !ok || refusedBy != "" {
		t.Fatalf("the parent's Delete did not apply: %q", refusedBy)
	}
	if _, deleted, _ := f.row(gone); !deleted {
		t.Fatal("fixture not established: the parent is not deleted")
	}
	refused("a deleted parent", caller, id, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(gone)}, http.StatusNotFound)

	// A successor's own snapshot: its record shows only its own grant's
	// conversation, so the earlier record's comment is not its parent.
	_, current := f.successor(f.grant, "comment", true)
	refused("an earlier record's comment on the successor's record", caller, current, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(parent)}, http.StatusNotFound)

	// A revoke: 404, whatever the parent.
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1`, f.peerID)
	refused("a reply after the revoke", caller, id, openapi.ReceivedPostCommentCreate{Body: "x", InReplyTo: str(parent)}, http.StatusNotFound)
}

// replaceGrantSQL is a routine signed replacement of the grant ($1 peer,
// $2 grant), as an applied aa:Share superseding it writes it, in one
// statement: the grant ends (superseded) and its live successor, in
// exactly the grant's tuple, names it through aa:supersedes. The successor's
// id is the grant's with "-successor".
const replaceGrantSQL = `WITH ended AS (
	UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'superseded', ended_at = now()
	 WHERE peer_id = $1 AND grant_activity_uri = $2
	 RETURNING peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, target_user_uri, recipient_user_ref)
INSERT INTO federation_inbound_grants
	(peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, target_user_uri, recipient_user_ref, supersedes_activity_uri)
SELECT peer_id, grant_activity_uri || '-successor', grantor_actor_uri, object_kind, object_uri, scope, 'live', target_user_uri, recipient_user_ref, grant_activity_uri
  FROM ended`

// The write decision is made only on grant rows its transaction holds. A
// routine signed replacement of the grant commits while a comment's
// (AuthorizeComment) or a Like's (AuthorizeLike) decision waits for the
// post's grant rows: the held grant ends and its successor, committed after
// the locking statement began, is not held, so although the second read
// resolves the post through the successor, nothing is authorised (the
// read's own answer). The post is readable through the successor at once,
// and the next decision, which locks the successor, is allowed.
func TestLockAuthorized_ReplacementAfterTheLockIsNotUsed(t *testing.T) {
	for _, c := range []struct {
		what   string
		decide func(f *convFx, caller int64, id uuid.UUID) (bool, error)
	}{
		{"a comment", func(f *convFx, caller int64, id uuid.UUID) (bool, error) {
			_, dec, err := f.authorizeComment(caller, id)
			return dec == receivedposts.CommentAllowed, err
		}},
		{"a Like", func(f *convFx, caller int64, id uuid.UUID) (bool, error) {
			_, ok, err := f.authorizeLike(caller, id)
			return ok, err
		}},
	} {
		t.Run(c.what, func(t *testing.T) {
			f := newConvFx(t, "NULL")
			caller, id := f.commenter(), f.receivedID()
			var allowed bool
			f.blockedOnGrants(c.what, func() error {
				var err error
				allowed, err = c.decide(f, caller, id)
				return err
			}, func() bool { return true }, replaceGrantSQL)
			if allowed {
				t.Fatalf("%s was authorised on a successor its transaction did not hold", c.what)
			}
			var state, successor string
			if err := f.pool.QueryRow(context.Background(), `SELECT g.state, n.state FROM federation_inbound_grants g
				 JOIN federation_inbound_grants n ON n.peer_id = g.peer_id AND n.grant_activity_uri = g.grant_activity_uri || '-successor'
				 WHERE g.peer_id = $1 AND g.grant_activity_uri = $2`, f.peerID, f.grant).Scan(&state, &successor); err != nil || state != "ended" || successor != "live" {
				t.Fatalf("fixture not established: grant %s, successor %s (%v)", state, successor, err)
			}
			if st, conv := f.readable(caller, id); st != http.StatusOK || !conv {
				t.Fatalf("the post through its successor: %d conversation %v, want 200 and visible", st, conv)
			}
			ok, err := c.decide(f, caller, id)
			if err != nil || !ok {
				t.Fatalf("the next decision, holding the successor: allowed %v (%v)", ok, err)
			}
		})
	}
}
