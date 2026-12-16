// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 (spec v1 §16.8): the sender of a post revision. Real Postgres,
// the production Dispatcher and Resolver, revisions recorded by
// emit.UpdatePost through the production activities.Writer, and the
// production ConversationSource and WireMembers at send. Skips without
// AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

var bothProfiles = []string{federation.ProfileShareLifecycle1, federation.ProfileConversation1}

type revFixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	reg     *cache.Registry
	w       *activities.Writer
	ref     int64
	name    string
	actor   string
	peer    uuid.UUID
	caps    []string
	post    uuid.UUID
	postURI string
	audit   *auditSpy
	skipped []string
}

// newRevFixture is one author, one connected peer with caps, and one
// public, published post of public tier (no asset) by the author.
func newRevFixture(t *testing.T, caps []string) *revFixture {
	t.Helper()
	pool := openTestPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := cache.NewRegistry(pool, logger)
	t.Cleanup(reg.Stop)
	f := &revFixture{t: t, pool: pool, reg: reg, w: activities.NewWriter(pool, logger, nil), caps: caps, audit: &auditSpy{}}
	f.name = "rev-" + randHex(4)
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Revision', 1) RETURNING ref`,
		f.name).Scan(&f.ref); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	f.actor = dispatcherTestBase + "/users/" + f.name
	capsJSON, _ := json.Marshal(caps)
	if err := pool.QueryRow(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref, capabilities)
		 VALUES ($1, 'Revision Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2, $3::jsonb) RETURNING id`,
		"https://rev-"+randHex(4)+".example", f.ref, string(capsJSON)).Scan(&f.peer); err != nil {
		t.Fatalf("seed peer: %v", err)
	}
	f.post = uuid.New()
	f.postURI = dispatcherTestBase + "/posts/" + f.post.String()
	if _, err := pool.Exec(ctx, `INSERT INTO posts (id, author_user_ref, title, description, visibility, posted_at, comments_enabled)
		 VALUES ($1, $2, 'Harbour', 'First pass.', 'public', NOW() - INTERVAL '1 hour', FALSE)`, f.post, f.ref); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, q := range []string{
			`DELETE FROM federation_conversation_deliveries WHERE peer_id = $1`,
			`DELETE FROM federation_outbox WHERE peer_id = $1`,
			`DELETE FROM federation_shares WHERE peer_id = $1`,
		} {
			if _, err := pool.Exec(c, q, f.peer); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref = $1`, f.ref)
		_, _ = pool.Exec(c, `DELETE FROM posts WHERE id = $1`, f.post)
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, f.peer)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, f.ref)
	})
	f.drain()
	return f
}

// tier is the production post tier rule, through the pool.
func (f *revFixture) tier(ctx context.Context, kind string, id uuid.UUID) (outbox.Sensitivity, error) {
	if kind != "post" {
		return "", fmt.Errorf("no tier for %s", kind)
	}
	s, err := visibility.PostSensitivity(ctx, f.pool, id)
	return outbox.Sensitivity(s), err
}

// drain runs a production-wired Dispatcher until a scan handles nothing.
func (f *revFixture) drain() {
	f.t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	resolver := outbox.NewResolver(f.pool, f.reg, func(context.Context) bool { return true })
	resolver.SetConversationSensitivity(f.tier)
	resolver.SetEmissionSkippedForPeer(func(_ context.Context, peer uuid.UUID, reason outbox.SkippedReason, verb string) {
		if peer == f.peer {
			f.skipped = append(f.skipped, verb+" "+string(reason))
		}
	})
	d := outbox.NewDispatcher(outbox.DispatcherConfig{TickInterval: time.Hour, BatchSize: 100}, f.pool, resolver, logger)
	d.SetSkippedAudit(f.audit.record)
	d.SetSensitivityLookup(f.tier)
	for i := 0; i < 200; i++ {
		if p, _, _ := d.RunOnce(context.Background()); p == 0 {
			return
		}
	}
	f.t.Fatal("drain: still handling work after 200 scans")
}

func (f *revFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *revFixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

type revGrant struct {
	id          uuid.UUID
	activity    uuid.UUID
	activityURI string
}

// grant commits an aa:Share of the post and its share row, as the grant
// handler does. target "" = the peer as a whole.
func (f *revFixture) grant(scope, target string) revGrant {
	f.t.Helper()
	g := revGrant{id: uuid.New(), activityURI: dispatcherTestBase + "/activities/" + uuid.NewString()}
	ref := f.ref
	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	rec, err := f.w.RecordActivity(context.Background(), tx, activities.Input{
		Type: federation.ActivityAAShare, ActivityURI: g.activityURI, ActorUserRef: &ref, ActorURI: f.actor,
		Object:  &activities.ObjectRef{URI: f.postURI, Kind: activities.ObjectKindPost, LocalID: f.post.String()},
		Payload: map[string]any{"share_id": g.id.String()},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	g.activity = rec.ID
	var tgt *string
	if target != "" {
		tgt = &target
	}
	if _, err := tx.Exec(context.Background(), `INSERT INTO federation_shares (id, grantor_user_ref, object_kind, object_id, peer_id,
		    target_user_url, scope, granted_activity_id) VALUES ($1, $2, 'post', $3, $4, $5, $6, $7)`,
		g.id, f.ref, f.post, f.peer, tgt, scope, rec.ID); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		f.t.Fatal(err)
	}
	f.drain()
	return g
}

// shareStatus sets the grant's aa:Share outbox row to the peer.
func (f *revFixture) shareStatus(g revGrant, status string) {
	f.t.Helper()
	if n := f.count(`SELECT count(*) FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`, g.activity, f.peer); n != 1 {
		f.t.Fatalf("the aa:Share has %d outbox rows to the peer", n)
	}
	f.exec(`UPDATE federation_outbox SET status = $3 WHERE activity_id = $1 AND peer_id = $2`, g.activity, f.peer, status)
}

type revision struct {
	id  uuid.UUID
	uri string
}

// revise records an author's edit as posts UpdatePost does: the post row
// updated, then the Update, with its capture or (capture false) none.
func (f *revFixture) revise(title string, comments bool, capture bool) revision {
	f.t.Helper()
	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var posted, updated time.Time
	var description string
	if err := tx.QueryRow(context.Background(), `UPDATE posts SET title = $2, comments_enabled = $3, updated_at = clock_timestamp()
		 WHERE id = $1 RETURNING posted_at, updated_at, description`, f.post, title, comments).Scan(&posted, &updated, &description); err != nil {
		f.t.Fatal(err)
	}
	var r *emit.PostRevision
	if capture {
		r = &emit.PostRevision{Published: posted, Updated: updated, Title: title, Description: description, CommentsEnabled: comments}
	}
	em := emit.UpdatePost(emit.ActorContext{UserRef: f.ref, Username: f.name, BaseURL: dispatcherTestBase},
		emit.PostRef{ID: f.post.String(), Title: title, AuthorUserRef: f.ref}, emit.PostVisibilityPublic, r)
	rec, err := f.w.RecordActivity(context.Background(), tx, em.Activity)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		f.t.Fatal(err)
	}
	return revision{id: rec.ID, uri: em.Activity.ActivityURI}
}

func (f *revFixture) payload(r revision) []byte {
	f.t.Helper()
	var p []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT payload FROM activities WHERE id = $1`, r.id).Scan(&p); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// members is what the delivery worker builds for the peer at send, for
// the revision's own delivery row: its id and recipient ("" for the peer
// as a whole; no row when none was queued).
func (f *revFixture) members(r revision) ([]byte, error) {
	var recipient string
	var row uuid.UUID
	_ = f.pool.QueryRow(context.Background(), `SELECT id, COALESCE(target_user_url, '') FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`,
		r.id, f.peer).Scan(&row, &recipient)
	return f.membersFor(r, row, recipient)
}

// rowID is the revision's delivery row to the peer (zero when none).
func (f *revFixture) rowID(r revision) uuid.UUID {
	var row uuid.UUID
	_ = f.pool.QueryRow(context.Background(), `SELECT id FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`, r.id, f.peer).Scan(&row)
	return row
}

// membersFor is what the delivery worker builds for the delivery row of
// the revision to recipient.
func (f *revFixture) membersFor(r revision, row uuid.UUID, recipient string) ([]byte, error) {
	src := outbox.ConversationSource{Pool: f.pool, Sensitivity: f.tier}
	return src.Members(context.Background(), r.id, f.peer, row, recipient, federation.ActivityUpdate, "post", f.postURI, f.payload(r))
}

// wire projects built for the peer and checks the envelope as the
// receiver will; it returns the members.
func (f *revFixture) wire(r revision, built []byte) map[string]json.RawMessage {
	f.t.Helper()
	wire, err := federation.WireMembers(federation.ActivityUpdate, "post", built, func(tok string) bool { return slices.Contains(f.caps, tok) })
	if err != nil {
		f.t.Fatalf("WireMembers: %v", err)
	}
	env := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityUpdate, ID: r.uri, Actor: f.actor,
		Object: f.postURI, Published: time.Now().UTC(), Extra: wire}
	if err := federation.ValidateMembers(env, federation.MemberContext{
		Negotiated: func(tok string) bool { return slices.Contains(f.caps, tok) },
		Applied:    func(t federation.ActivityType) bool { return t == federation.ActivityUpdate },
	}); err != nil {
		f.t.Fatalf("the built revision fails the receiver's member checks: %v", err)
	}
	return wire
}

func (f *revFixture) outboxRows(r revision) int {
	return f.count(`SELECT count(*) FROM federation_outbox WHERE activity_id = $1`, r.id)
}

func (f *revFixture) skipReason(r revision) string {
	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	for _, e := range f.audit.entries {
		if e.activityID == r.id.String() {
			return e.reason
		}
	}
	return ""
}

// TestPostRevision_RoutedAndBuiltFromTheCapture: a revision of a public
// post with comments disabled is routed to the peer-wide view grant, one
// row at the public tier, under exactly that grant. At send it carries
// the capture as aa:post (commentsEnabled false) and the grant's aa:Share
// id as aa:audience, nothing else, and passes the receiver's checks.
// Later edits and retries never change what it carries.
func TestPostRevision_RoutedAndBuiltFromTheCapture(t *testing.T) {
	f := newRevFixture(t, bothProfiles)
	g := f.grant("view", "")
	f.shareStatus(g, "sent")
	r := f.revise("Harbour at night", false, true)
	f.drain()

	var sensitivity, status string
	if err := f.pool.QueryRow(context.Background(), `SELECT sensitivity, status FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`,
		r.id, f.peer).Scan(&sensitivity, &status); err != nil || sensitivity != "public" || status != "queued" {
		t.Fatalf("outbox row: %q %q (%v)", sensitivity, status, err)
	}
	if n := f.outboxRows(r); n != 1 {
		t.Fatalf("%d outbox rows, want 1", n)
	}
	var shareID uuid.UUID
	var audience string
	if err := f.pool.QueryRow(context.Background(), `SELECT share_id, audience_activity_uri FROM federation_conversation_deliveries
		 WHERE activity_id = $1 AND peer_id = $2`, r.id, f.peer).Scan(&shareID, &audience); err != nil ||
		shareID != g.id || audience != g.activityURI {
		t.Fatalf("route %v %q (%v), want %v %q", shareID, audience, err, g.id, g.activityURI)
	}

	built, err := f.members(r)
	if err != nil {
		t.Fatalf("Members: %v", err)
	}
	wire := f.wire(r, built)
	if len(wire) != 2 {
		t.Fatalf("members %v, want aa:post and aa:audience only", wire)
	}
	var snap federation.PostSnapshot
	if err := json.Unmarshal(wire[federation.MemberPost], &snap); err != nil || snap.Title != "Harbour at night" ||
		snap.CommentsEnabled || snap.ID != f.postURI || snap.AttributedTo != f.actor || snap.Sensitivity != "public" {
		t.Fatalf("aa:post %s (%v)", wire[federation.MemberPost], err)
	}

	// A later edit (its own revision) and a retry: the first revision
	// still carries exactly its capture.
	r2 := f.revise("Harbour, final", true, true)
	f.drain()
	again, err := f.members(r)
	if err != nil || string(again) != string(built) {
		t.Fatalf("a retry built %s (%v), first %s", again, err, built)
	}
	b2, err := f.members(r2)
	if err != nil {
		t.Fatal(err)
	}
	var snap2 federation.PostSnapshot
	if err := json.Unmarshal(f.wire(r2, b2)[federation.MemberPost], &snap2); err != nil || snap2.Title != "Harbour, final" || !snap2.CommentsEnabled {
		t.Fatalf("the later revision's aa:post %+v (%v)", snap2, err)
	}
}

// TestPostRevision_LegacyCapabilitySilence: a peer without conversation-1
// hears nothing of a revision: no row, no route, an audited skip.
func TestPostRevision_LegacyCapabilitySilence(t *testing.T) {
	f := newRevFixture(t, []string{federation.ProfileShareLifecycle1})
	f.grant("comment", "")
	r := f.revise("Harbour at night", true, true)
	f.drain()
	if n := f.outboxRows(r); n != 0 {
		t.Fatalf("%d outbox rows to a peer without conversation-1", n)
	}
	if got := f.skipReason(r); got != string(outbox.SkippedRecipientSetEmpty) {
		t.Fatalf("skip %q", got)
	}
	if !slices.Contains(f.skipped, "Update "+string(outbox.SkippedProfileNotNegotiated)) {
		t.Fatalf("no per-peer profile skip: %v", f.skipped)
	}
}

// TestPostRevision_NoCaptureStaysLocal: an Update recorded without a
// capture (an admin's edit, or an edit saved while the post was not of
// public tier) stays local, even when the post becomes public tier before
// the dispatcher claims it.
func TestPostRevision_NoCaptureStaysLocal(t *testing.T) {
	f := newRevFixture(t, bothProfiles)
	g := f.grant("view", "")
	f.shareStatus(g, "sent")
	team := uuid.New()
	f.exec(`INSERT INTO assets (id, title, asset_type, sensitivity) VALUES ($1, 'team', (SELECT MIN(ref) FROM asset_types), 'team')`, team)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, team) })
	f.exec(`UPDATE posts SET cover_asset_id = $2 WHERE id = $1`, f.post, team)
	r := f.revise("Saved under a team cover", true, false)
	// Before the claim, the post becomes public tier.
	f.exec(`UPDATE posts SET cover_asset_id = NULL WHERE id = $1`, f.post)
	f.drain()
	if n := f.outboxRows(r); n != 0 {
		t.Fatalf("%d outbox rows for an Update with no capture", n)
	}
	if got := f.skipReason(r); got != string(outbox.SkippedActivityNotFederated) {
		t.Fatalf("skip %q, want activity_not_federated", got)
	}
}

// TestPostRevision_OnlyQualifyingGrantsAndPosts: nothing is addressed
// without a live, peer-wide grant at view scope or above on an enabled,
// connected peer, or while the post is not its author's live, published,
// public post of public tier at the claim.
func TestPostRevision_OnlyQualifyingGrantsAndPosts(t *testing.T) {
	cases := map[string]func(f *revFixture){
		"a named grant only": func(f *revFixture) { f.grant("comment", "https://rev.example/users/bob") },
		"a revoked grant": func(f *revFixture) {
			g := f.grant("view", "")
			f.exec(`UPDATE federation_shares SET revoked_at = NOW() WHERE id = $1`, g.id)
		},
		"an expired grant": func(f *revFixture) {
			g := f.grant("view", "")
			f.exec(`UPDATE federation_shares SET expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, g.id)
		},
		"a disabled peer": func(f *revFixture) {
			f.grant("view", "")
			f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peer)
		},
		"a private post": func(f *revFixture) {
			f.grant("view", "")
			f.exec(`UPDATE posts SET visibility = 'private' WHERE id = $1`, f.post)
		},
		"a deleted post": func(f *revFixture) {
			f.grant("view", "")
			f.exec(`UPDATE posts SET deleted_at = NOW() WHERE id = $1`, f.post)
		},
		"another author now": func(f *revFixture) {
			f.grant("view", "")
			f.exec(`UPDATE posts SET author_user_ref = 1 WHERE id = $1`, f.post)
		},
		"an unpublished post": func(f *revFixture) {
			f.grant("view", "")
			f.exec(`UPDATE posts SET state_id = (SELECT id FROM workflow_states WHERE domain = 'post' AND code <> 'published' LIMIT 1) WHERE id = $1`, f.post)
		},
		"a post of team tier": func(f *revFixture) {
			f.grant("view", "")
			team := uuid.New()
			f.exec(`INSERT INTO assets (id, title, asset_type, sensitivity) VALUES ($1, 'team', (SELECT MIN(ref) FROM asset_types), 'team')`, team)
			f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, team) })
			f.exec(`INSERT INTO post_assets (post_id, asset_id) VALUES ($1, $2)`, f.post, team)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRevFixture(t, bothProfiles)
			setup(f)
			r := f.revise("Harbour at night", true, true)
			f.drain()
			if n := f.outboxRows(r); n != 0 {
				t.Fatalf("%d outbox rows", n)
			}
			if got := f.skipReason(r); got != string(outbox.SkippedRecipientSetEmpty) {
				t.Fatalf("skip %q", got)
			}
		})
	}
}

// TestPostRevision_RecheckedAtSend: a queued revision is refused for good
// at send once its post, its grant or the peer's profiles no longer
// qualify, and builds again once they do; it waits while the grant's
// aa:Share is queued, and is refused when that aa:Share was never queued
// or failed, or the record holds a wire member. Comments disabled at send
// changes nothing.
func TestPostRevision_RecheckedAtSend(t *testing.T) {
	f := newRevFixture(t, bothProfiles)
	g := f.grant("comment", "")
	r := f.revise("Harbour at night", true, true)
	f.drain()
	if n := f.outboxRows(r); n != 1 {
		t.Fatalf("%d outbox rows", n)
	}
	if _, err := f.members(r); !errors.Is(err, federation.ErrWaitingForDelivery) {
		t.Fatalf("before the aa:Share is sent: %v, want waiting", err)
	}
	f.shareStatus(g, "sent")
	want, err := f.members(r)
	if err != nil {
		t.Fatalf("after the aa:Share is sent: %v", err)
	}
	refuse := []struct {
		name     string
		change   string
		undo     string
		arg      any
		profile  bool
		shareArg bool
	}{
		{"made private", `UPDATE posts SET visibility = 'private' WHERE id = $1`, `UPDATE posts SET visibility = 'public' WHERE id = $1`, f.post, false, false},
		{"deleted", `UPDATE posts SET deleted_at = NOW() WHERE id = $1`, `UPDATE posts SET deleted_at = NULL WHERE id = $1`, f.post, false, false},
		{"grant revoked", `UPDATE federation_shares SET revoked_at = NOW() WHERE id = $1`, `UPDATE federation_shares SET revoked_at = NULL WHERE id = $1`, g.id, false, true},
		{"grant expired", `UPDATE federation_shares SET expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, `UPDATE federation_shares SET expires_at = NULL WHERE id = $1`, g.id, false, true},
		{"grant narrowed to a user", `UPDATE federation_shares SET target_user_url = 'https://rev.example/users/bob' WHERE id = $1`, `UPDATE federation_shares SET target_user_url = NULL WHERE id = $1`, g.id, false, true},
		{"profile dropped", `UPDATE federation_peers SET capabilities = '["share-lifecycle-1"]'::jsonb WHERE id = $1`,
			`UPDATE federation_peers SET capabilities = '["share-lifecycle-1","conversation-1"]'::jsonb WHERE id = $1`, f.peer, true, false},
		{"peer disabled", `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, `UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peer, true, false},
	}
	for _, c := range refuse {
		f.exec(c.change, c.arg)
		if b, err := f.members(r); !errors.Is(err, federation.ErrNotFederated) || errors.Is(err, federation.ErrProfileNotNegotiated) != c.profile || b != nil {
			t.Errorf("%s: %v (built %s)", c.name, err, b)
		}
		f.exec(c.undo, c.arg)
		if b, err := f.members(r); err != nil || string(b) != string(want) {
			t.Fatalf("%s undone: %v", c.name, err)
		}
	}
	// A team member attached after the edit: refused, never sent at the
	// new tier.
	team := uuid.New()
	f.exec(`INSERT INTO assets (id, title, asset_type, sensitivity) VALUES ($1, 'team', (SELECT MIN(ref) FROM asset_types), 'team')`, team)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, team) })
	f.exec(`INSERT INTO post_assets (post_id, asset_id) VALUES ($1, $2)`, f.post, team)
	if _, err := f.members(r); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("team member attached: %v", err)
	}
	f.exec(`DELETE FROM post_assets WHERE post_id = $1`, f.post)
	// Comments disabled after the edit: still built, with the capture's
	// own commentsEnabled.
	f.exec(`UPDATE posts SET comments_enabled = FALSE WHERE id = $1`, f.post)
	if b, err := f.members(r); err != nil || string(b) != string(want) {
		t.Fatalf("comments disabled at send: %v", err)
	}
	// The grant's aa:Share failed, or was never queued: refused.
	f.shareStatus(g, "failed")
	if _, err := f.members(r); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("aa:Share failed: %v", err)
	}
	f.exec(`DELETE FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`, g.activity, f.peer)
	if _, err := f.members(r); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("aa:Share never queued: %v", err)
	}
	// No route: refused, never sent another way.
	f.exec(`DELETE FROM federation_conversation_deliveries WHERE activity_id = $1`, r.id)
	if _, err := f.members(r); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("no route: %v", err)
	}
	// A stored record that already holds a wire member is refused.
	src := outbox.ConversationSource{Pool: f.pool, Sensitivity: f.tier}
	var local map[string]json.RawMessage
	_ = json.Unmarshal(f.payload(r), &local)
	local[federation.MemberPost] = local[federation.PostRevisionCaptureKey]
	forged, _ := json.Marshal(local)
	if _, err := src.Members(context.Background(), r.id, f.peer, uuid.UUID{}, "", federation.ActivityUpdate, "post", f.postURI, forged); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("a stored aa:post: %v", err)
	}
}

// failingSourcePool is the real pool, except that the revision's source
// activity lookup (the activities row of a local post Update) answers err.
type failingSourcePool struct {
	outbox.Pooler
	err error
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

func (p failingSourcePool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "FROM activities") && strings.Contains(sql, "activity_type = 'Update' AND object_kind = 'post'") {
		return errRow{p.err}
	}
	return p.Pooler.QueryRow(ctx, sql, args...)
}

// TestPostRevision_SourceLookupFailureIsRetried: a database or context
// failure reading the revision's source activity is returned as itself,
// neither a refusal for good nor a wait, so the worker retries; the retry
// builds the same stored capture under the same grant. A missing source
// row is still refused for good.
func TestPostRevision_SourceLookupFailureIsRetried(t *testing.T) {
	f := newRevFixture(t, bothProfiles)
	g := f.grant("view", "")
	f.shareStatus(g, "sent")
	r := f.revise("Harbour at night", false, true)
	f.drain()
	want, err := f.members(r)
	if err != nil {
		t.Fatalf("Members: %v", err)
	}
	// The revision's own queued delivery row, as the worker passes it: the
	// source lookup is reached only through its linked route.
	row := f.rowID(r)
	if row == (uuid.UUID{}) {
		t.Fatal("the revision has no queued delivery row")
	}
	for _, injected := range []error{errors.New("connection reset by peer"), context.DeadlineExceeded, context.Canceled} {
		src := outbox.ConversationSource{Pool: failingSourcePool{Pooler: f.pool, err: injected}, Sensitivity: f.tier}
		b, err := src.Members(context.Background(), r.id, f.peer, row, "", federation.ActivityUpdate, "post", f.postURI, f.payload(r))
		if !errors.Is(err, injected) || errors.Is(err, federation.ErrNotFederated) || errors.Is(err, federation.ErrWaitingForDelivery) || b != nil {
			t.Fatalf("source lookup failing with %v: %v (built %s), want the failure itself, retryable", injected, err, b)
		}
		// The retry, with the database back: the same capture, the same grant.
		again, err := f.members(r)
		if err != nil || string(again) != string(want) {
			t.Fatalf("retry after %v: %v", injected, err)
		}
		if f.wire(r, again)[federation.MemberAudience] == nil {
			t.Fatal("the retry carries no aa:audience")
		}
	}
	src := outbox.ConversationSource{Pool: failingSourcePool{Pooler: f.pool, err: pgx.ErrNoRows}, Sensitivity: f.tier}
	if _, err := src.Members(context.Background(), r.id, f.peer, row, "", federation.ActivityUpdate, "post", f.postURI, f.payload(r)); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("no source row: %v, want refused for good", err)
	}
	// The outbox row is untouched by any of this: still queued for retry.
	var status string
	if err := f.pool.QueryRow(context.Background(), `SELECT status FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`,
		r.id, f.peer).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("outbox row %q (%v)", status, err)
	}
}

// A named (user-bound) association of the post (#1608): with the evidence
// that its snapshot was delivered under it, the edit's routes list it
// (NamedPostRevisionRoutes); that association's own revision resolves to
// exactly its peer and named user under its aa:Share id, and is built
// with that aa:audience only while the route it names is the one it was
// queued under. Without the evidence nothing is listed, and the peer-wide
// revision of the same edit still addresses no named grant.
func TestPostRevision_NamedAssociationRoute(t *testing.T) {
	f := newRevFixture(t, bothProfiles)
	ctx := context.Background()
	target := "https://rev.example/users/viewer"
	g := f.grant("view", target)
	f.shareStatus(g, "sent")
	if routes, err := outbox.NamedPostRevisionRoutes(ctx, f.pool, f.post, f.ref); err != nil || len(routes) != 0 {
		t.Fatalf("routes without snapshot evidence: %v %v", routes, err)
	}
	f.exec(`INSERT INTO federation_conversation_snapshot_deliveries
		    (activity_id, peer_id, share_id, audience_activity_uri, post_id, author_user_ref, carried_snapshot, delivered_at)
		    VALUES ($1, $2, $3, $4, $5, $6, TRUE, now())`, g.activity, f.peer, g.id, g.activityURI, f.post, f.ref)
	routes, err := outbox.NamedPostRevisionRoutes(ctx, f.pool, f.post, f.ref)
	if err != nil || len(routes) != 1 || routes[0].ShareID != g.id.String() || routes[0].PeerID != f.peer.String() || routes[0].Audience != g.activityURI {
		t.Fatalf("named routes: %+v %v", routes, err)
	}

	wide := f.revise("Edited", true, true)
	named := func(route federation.PostRetractionRoute) revision {
		t.Helper()
		var posted, updated time.Time
		if err := f.pool.QueryRow(ctx, `SELECT posted_at, updated_at FROM posts WHERE id = $1`, f.post).Scan(&posted, &updated); err != nil {
			t.Fatal(err)
		}
		em, ok := emit.NamedPostRevision(emit.ActorContext{UserRef: f.ref, Username: f.name, BaseURL: dispatcherTestBase},
			emit.PostRef{ID: f.post.String(), Title: "Edited", AuthorUserRef: f.ref}, emit.PostVisibilityPublic,
			&emit.PostRevision{Published: posted, Updated: updated, Title: "Edited", CommentsEnabled: true}, route)
		if !ok {
			t.Fatal("no named revision")
		}
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		rec, err := f.w.RecordActivity(ctx, tx, em.Activity)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return revision{id: rec.ID, uri: em.Activity.ActivityURI}
	}
	r := named(routes[0])
	f.drain()
	if n := f.outboxRows(wide); n != 0 {
		t.Fatalf("the peer-wide revision was queued to %d rows under a named grant", n)
	}
	var rowTarget string
	if err := f.pool.QueryRow(ctx, `SELECT target_user_url FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`, r.id, f.peer).Scan(&rowTarget); err != nil || rowTarget != target {
		t.Fatalf("the named revision's row is addressed to %q (%v)", rowTarget, err)
	}
	var routedShare uuid.UUID
	var routedAudience string
	if err := f.pool.QueryRow(ctx, `SELECT share_id, audience_activity_uri FROM federation_conversation_deliveries WHERE activity_id = $1 AND peer_id = $2`,
		r.id, f.peer).Scan(&routedShare, &routedAudience); err != nil || routedShare != g.id || routedAudience != g.activityURI {
		t.Fatalf("named route %s %s (%v)", routedShare, routedAudience, err)
	}
	built, err := f.members(r)
	if err != nil {
		t.Fatalf("named revision members: %v", err)
	}
	// Built only for the row's own recipient: not for the peer as a whole,
	// nor for another user of the peer.
	for _, other := range []string{"", "https://rev.example/users/someone-else"} {
		if _, err := f.membersFor(r, f.rowID(r), other); !errors.Is(err, federation.ErrNotFederated) {
			t.Fatalf("the named revision built for recipient %q: %v", other, err)
		}
	}
	// And the peer-wide revision is never built for a named recipient.
	if _, err := f.membersFor(wide, uuid.UUID{}, target); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("the peer-wide revision built for a named recipient: %v", err)
	}
	wire := f.wire(r, built)
	var audience string
	if err := json.Unmarshal(wire[federation.MemberAudience], &audience); err != nil || audience != g.activityURI {
		t.Fatalf("named revision aa:audience %q (%v)", audience, err)
	}
	// A record whose route names another association is never sent under
	// this route.
	f.exec(`UPDATE activities SET payload = jsonb_set(payload, '{`+federation.PostRevisionRouteKey+`,audience}', to_jsonb($2::text)) WHERE id = $1`,
		r.id, dispatcherTestBase+"/activities/"+uuid.NewString())
	if _, err := f.members(r); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("a named revision under another route: %v", err)
	}
}

// The bootstrap snapshot of a named (user-bound) share (#1608): built for
// the share's own aa:Share only when the delivery row's recipient is the
// share's named user, and also while the post's comments are disabled
// (the snapshot depends on the view grant alone). A peer-wide share keeps
// its rules: delivered to the peer as a whole, and only while comments
// are enabled.
func TestPostRevision_NamedBootstrapRecipient(t *testing.T) {
	f := newRevFixture(t, bothProfiles)
	ctx := context.Background()
	src := outbox.ConversationSource{Pool: f.pool, Sensitivity: f.tier}
	target := "https://rev.example/users/viewer"
	named := f.grant("view", target)
	wide := f.grant("view", "")
	f.exec(`UPDATE posts SET comments_enabled = FALSE WHERE id = $1`, f.post)
	carries := func(g revGrant, recipient string) bool {
		t.Helper()
		payload := []byte(`{"share_id":"` + g.id.String() + `"}`)
		out, err := src.Members(ctx, g.activity, f.peer, uuid.UUID{}, recipient, federation.ActivityAAShare, "post", f.postURI, payload)
		if err != nil {
			t.Fatalf("bootstrap for %q: %v", recipient, err)
		}
		var local map[string]json.RawMessage
		if err := json.Unmarshal(out, &local); err != nil {
			t.Fatal(err)
		}
		_, ok := local[federation.MemberPost]
		return ok
	}
	if !carries(named, target) {
		t.Fatal("the named share's own delivery to its user carries no snapshot while comments are disabled")
	}
	for _, other := range []string{"", "https://rev.example/users/someone-else"} {
		if carries(named, other) {
			t.Fatalf("the named share's snapshot was built for recipient %q", other)
		}
	}
	if carries(wide, "") {
		t.Fatal("a peer-wide share carries a snapshot while comments are disabled")
	}
	f.exec(`UPDATE posts SET comments_enabled = TRUE WHERE id = $1`, f.post)
	if !carries(wide, "") || carries(wide, target) {
		t.Fatal("the peer-wide bootstrap rules changed")
	}
}
