// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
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
