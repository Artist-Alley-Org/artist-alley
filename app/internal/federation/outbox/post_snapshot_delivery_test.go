// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 (spec v1 §16.8): the sender's durable evidence of a delivered post
// snapshot (federation_conversation_snapshot_deliveries). Real Postgres,
// the production Dispatcher, Resolver and delivery Worker with the
// production ConversationSource, and fake peers that answer each envelope,
// singleton or in a batch, as a test says. Skips without AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// fakePeer is one peer instance: every envelope it was sent, and how it
// answers. single answers a POST to its inbox (default 202); entry answers
// one batch entry ("accepted", "replayed", "rejected", or "omit" to leave
// it out; default "accepted"); batchStatus, when set, answers a whole
// batch with that status.
type fakePeer struct {
	id     uuid.UUID
	url    string
	caps   []string
	srv    *httptest.Server
	mu     sync.Mutex
	got    []map[string]json.RawMessage
	single func(env map[string]json.RawMessage) int
	entry  func(env map[string]json.RawMessage) string
	// entries, when set, answers one batch entry with any number of
	// results for its id (none, one, or several, consistent or not).
	entries     func(env map[string]json.RawMessage) []string
	batchStatus int
}

// answerAll answers every envelope by code, singleton or in a batch: a
// 2xx is accepted, a 4xx rejected, and anything else left out of a batch
// answer (or answered with that code alone).
func (p *fakePeer) answerAll(code func(env map[string]json.RawMessage) int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.single = code
	p.entry = func(env map[string]json.RawMessage) string {
		switch c := code(env); {
		case c >= 200 && c < 300:
			return "accepted"
		case c >= 400 && c < 500:
			return "rejected"
		}
		return "omit"
	}
}

func (p *fakePeer) received() []map[string]json.RawMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]map[string]json.RawMessage(nil), p.got...)
}

func (p *fakePeer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	defer p.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/batch") {
		var b struct {
			Envelopes []map[string]json.RawMessage `json:"envelopes"`
		}
		_ = json.Unmarshal(body, &b)
		p.got = append(p.got, b.Envelopes...)
		if p.batchStatus != 0 {
			w.WriteHeader(p.batchStatus)
			return
		}
		type result struct {
			ActivityURI string `json:"activity_uri"`
			Status      string `json:"status"`
			Reason      string `json:"reason,omitempty"`
		}
		var out []result
		for _, env := range b.Envelopes {
			sts := []string{"accepted"}
			if p.entries != nil {
				sts = p.entries(env)
			} else if p.entry != nil {
				sts = []string{p.entry(env)}
			}
			var id string
			_ = json.Unmarshal(env["id"], &id)
			for _, st := range sts {
				if st == "omit" {
					continue
				}
				res := result{ActivityURI: id, Status: st}
				if st == "foreign" {
					// A result for an id the request did not carry.
					res = result{ActivityURI: id + "-foreign", Status: "accepted"}
				}
				if st == "rejected" {
					res.Reason = "audience_refused"
				}
				out = append(out, res)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": out})
		return
	}
	var env map[string]json.RawMessage
	_ = json.Unmarshal(body, &env)
	p.got = append(p.got, env)
	code := http.StatusAccepted
	if p.single != nil {
		code = p.single(env)
	}
	w.WriteHeader(code)
}

// retrFx is one author on this instance, fake peers, and the production
// dispatcher and delivery worker.
type retrFx struct {
	t      *testing.T
	pool   *pgxpool.Pool
	reg    *cache.Registry
	w      *activities.Writer
	ref    int64
	name   string
	actor  string
	peers  map[uuid.UUID]*fakePeer
	worker *outbox.Worker
	audit  *auditSpy
	posts  []uuid.UUID
}

// newRetrFx wires the fixture on the test database, or on the one pool
// given (a scratch database a test migrates itself).
func newRetrFx(t *testing.T, on ...*pgxpool.Pool) *retrFx {
	t.Helper()
	var pool *pgxpool.Pool
	if len(on) == 1 {
		pool = on[0]
	} else {
		pool = openTestPool(t)
	}
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := cache.NewRegistry(pool, logger)
	t.Cleanup(reg.Stop)
	f := &retrFx{t: t, pool: pool, reg: reg, w: activities.NewWriter(pool, logger, nil), peers: map[uuid.UUID]*fakePeer{}, audit: &auditSpy{}}
	f.ref, f.name = f.user("retr")
	f.actor = dispatcherTestBase + "/users/" + f.name
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	f.worker = outbox.NewWorker(outbox.DeliveryConfig{Interval: time.Hour, BatchSize: 100, RequestTimeout: 5 * time.Second},
		pool, &outbox.IdentitySigner{PrivateKey: priv, KeyURL: dispatcherTestBase + "/instance#main-key"},
		func(_ context.Context, id uuid.UUID) (outbox.PeerInfo, error) {
			p, ok := f.peers[id]
			if !ok {
				return outbox.PeerInfo{}, fmt.Errorf("unknown peer %s", id)
			}
			return outbox.PeerInfo{ID: id, InstanceURL: p.srv.URL, Enabled: true, Connected: true}, nil
		}, logger)
	wireTestActorSigner(t, f.worker)
	f.worker.SetConversationMembers(outbox.ConversationSource{Pool: pool, Sensitivity: f.tier}.Members)
	f.worker.SetSensitivityLookup(f.tier)
	t.Cleanup(func() {
		c := context.Background()
		for id := range f.peers {
			for _, q := range []string{
				`DELETE FROM federation_conversation_deliveries WHERE peer_id = $1`,
				`DELETE FROM federation_outbox WHERE peer_id = $1`,
				`DELETE FROM federation_shares WHERE peer_id = $1`,
				`DELETE FROM federation_peers WHERE id = $1`,
			} {
				_, _ = pool.Exec(c, q, id)
			}
		}
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref IN (SELECT ref FROM "user" WHERE username LIKE 'retr%' AND fullname = 'Retraction')`)
		for _, p := range f.posts {
			_, _ = pool.Exec(c, `DELETE FROM posts WHERE id = $1`, p)
		}
	})
	_ = ctx
	f.drain()
	return f
}

// user is a new user of this instance.
func (f *retrFx) user(prefix string) (int64, string) {
	f.t.Helper()
	name := prefix + "-" + randHex(4)
	var ref int64
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Retraction', 1) RETURNING ref`,
		name).Scan(&ref); err != nil {
		f.t.Fatalf("seed user: %v", err)
	}
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, ref) })
	return ref, name
}

// peer is a connected peer with caps.
func (f *retrFx) peer(caps []string) *fakePeer {
	f.t.Helper()
	p := &fakePeer{caps: caps}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	f.t.Cleanup(p.srv.Close)
	capsJSON, _ := json.Marshal(caps)
	p.url = "https://retr-" + randHex(4) + ".example"
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref, capabilities)
		 VALUES ($1, 'Retraction Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2, $3::jsonb) RETURNING id`,
		p.url, f.ref, string(capsJSON)).Scan(&p.id); err != nil {
		f.t.Fatalf("seed peer: %v", err)
	}
	f.peers[p.id] = p
	return p
}

// post is a public, published post of author, comments enabled or not
// (the bootstrap carries a snapshot only with comments enabled).
func (f *retrFx) post(author int64, comments bool) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO posts (id, author_user_ref, title, description, visibility, posted_at, comments_enabled)
		 VALUES ($1, $2, 'Harbour', 'First pass.', 'public', NOW() - INTERVAL '1 hour', $3)`, id, author, comments); err != nil {
		f.t.Fatalf("seed post: %v", err)
	}
	f.posts = append(f.posts, id)
	return id
}

func postURI(id uuid.UUID) string { return dispatcherTestBase + "/posts/" + id.String() }

// tier is the production post tier rule.
func (f *retrFx) tier(ctx context.Context, kind string, id uuid.UUID) (outbox.Sensitivity, error) {
	if kind != "post" {
		return "", fmt.Errorf("no tier for %s", kind)
	}
	s, err := visibility.PostSensitivity(ctx, f.pool, id)
	return outbox.Sensitivity(s), err
}

// drain runs a production-wired Dispatcher until a scan handles nothing.
func (f *retrFx) drain() {
	f.t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	resolver := outbox.NewResolver(f.pool, f.reg, func(context.Context) bool { return true })
	resolver.SetConversationSensitivity(f.tier)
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

// deliver runs the delivery worker over every due row once.
func (f *retrFx) deliver() {
	f.t.Helper()
	f.worker.RunOnce(context.Background())
}

// due makes every queued row of the fixture's peers due now.
func (f *retrFx) due() {
	f.t.Helper()
	for id := range f.peers {
		f.exec(`UPDATE federation_outbox SET next_attempt_at = now() WHERE peer_id = $1 AND status = 'queued'`, id)
	}
}

func (f *retrFx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

type share struct {
	id          uuid.UUID
	activity    uuid.UUID
	activityURI string
}

// grant commits a share of post to peer by grantor at scope and its
// aa:Share (emit.Share), as the grant handler does, and queues it.
func (f *retrFx) grant(grantor int64, grantorName string, post uuid.UUID, p *fakePeer, scope string) share {
	f.t.Helper()
	g := f.recordGrant(grantor, grantorName, post, p, scope)
	f.drain()
	return g
}

// recordGrant commits an aa:Share of post to p and its share row, as the
// grant handler does, without dispatching it.
func (f *retrFx) recordGrant(grantor int64, grantorName string, post uuid.UUID, p *fakePeer, scope string) share {
	f.t.Helper()
	g := share{id: uuid.New()}
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	em := emit.Share(emit.ActorContext{UserRef: grantor, Username: grantorName, BaseURL: dispatcherTestBase}, emit.ShareRef{
		ShareID: g.id, ObjectKind: federation.ShareObjectKindPost, ObjectID: post, PeerURL: p.url, Scope: federation.ShareScope(scope),
	})
	g.activityURI = em.Activity.ActivityURI
	rec, err := f.w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		f.t.Fatal(err)
	}
	g.activity = rec.ID
	if _, err := tx.Exec(ctx, `INSERT INTO federation_shares (id, grantor_user_ref, object_kind, object_id, peer_id,
		    scope, granted_activity_id) VALUES ($1, $2, 'post', $3, $4, $5, $6)`, g.id, grantor, post, p.id, scope, rec.ID); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	return g
}

// legacyQueuedGrant records a grant (recordGrant) and queues it as a
// sender before migration 00121 did, on that older schema: one outbox row
// to the peer as a whole, with the columns that schema has, and the
// activity's dispatch work acknowledged in the same transaction (the
// dispatcher's AckDispatchWork). Today's dispatcher names columns that
// schema does not have, so it is not run against it.
func (f *retrFx) legacyQueuedGrant(grantor int64, grantorName string, post uuid.UUID, p *fakePeer, scope string) share {
	f.t.Helper()
	g := f.recordGrant(grantor, grantorName, post, p, scope)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, status, next_attempt_at, sensitivity)
		 VALUES ($1, $2, NULL, 'queued', NOW(), 'public')`, g.activity, p.id); err != nil {
		f.t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM federation_dispatch_work WHERE activity_id = $1`, g.activity); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	return g
}

// revise records the author's captured revision of post, as posts
// UpdatePost does, and queues it.
func (f *retrFx) revise(post uuid.UUID, title string) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var posted, updated time.Time
	var description string
	var comments bool
	if err := tx.QueryRow(ctx, `UPDATE posts SET title = $2, updated_at = clock_timestamp() WHERE id = $1
		 RETURNING posted_at, updated_at, description, comments_enabled`, post, title).Scan(&posted, &updated, &description, &comments); err != nil {
		f.t.Fatal(err)
	}
	em := emit.UpdatePost(emit.ActorContext{UserRef: f.ref, Username: f.name, BaseURL: dispatcherTestBase},
		emit.PostRef{ID: post.String(), Title: title, AuthorUserRef: f.ref}, emit.PostVisibilityPublic,
		&emit.PostRevision{Published: posted, Updated: updated, Title: title, Description: description, CommentsEnabled: comments})
	rec, err := f.w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.drain()
	return rec.ID
}

// remove deletes post as posts DeletePost does: the post row, then one
// retraction per association with evidence (PostRetractionRoutes,
// emit.RetractPost), in one transaction; and queues them.
func (f *retrFx) remove(post uuid.UUID) []federation.PostRetractionRoute {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var author int64
	var name string
	if err := tx.QueryRow(ctx, `UPDATE posts p SET deleted_at = COALESCE(p.deleted_at, now()) FROM "user" u
		 WHERE p.id = $1 AND u.ref = p.author_user_ref RETURNING p.author_user_ref, u.username`, post).Scan(&author, &name); err != nil {
		f.t.Fatal(err)
	}
	routes, err := outbox.PostRetractionRoutes(ctx, tx, post, author)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, r := range routes {
		em := emit.RetractPost(emit.ActorContext{UserRef: author, Username: name, BaseURL: dispatcherTestBase}, post.String(), r)
		if _, err := f.w.RecordActivity(ctx, tx, em.Activity); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.drain()
	return routes
}

// evidence is the recorded snapshot delivery of the activity to the peer:
// whether one that carried a snapshot is recorded, delivered, and its
// unconfirmed attempts. A delivery recorded share-only is not one.
func (f *retrFx) evidence(activity uuid.UUID, p *fakePeer) (recorded, delivered bool, unconfirmed int) {
	f.t.Helper()
	err := f.pool.QueryRow(context.Background(), `SELECT delivered_at IS NOT NULL, unconfirmed_attempts
		 FROM federation_conversation_snapshot_deliveries WHERE activity_id = $1 AND peer_id = $2 AND carried_snapshot`, activity, p.id).Scan(&delivered, &unconfirmed)
	if err != nil {
		return false, false, 0
	}
	return true, delivered, unconfirmed
}

// shape is the recorded first-attempt shape of the delivery: "snapshot",
// "share-only", or "" when none is recorded.
func (f *retrFx) shape(activity uuid.UUID, p *fakePeer) string {
	f.t.Helper()
	var carried bool
	if err := f.pool.QueryRow(context.Background(), `SELECT carried_snapshot FROM federation_conversation_snapshot_deliveries
		 WHERE activity_id = $1 AND peer_id = $2`, activity, p.id).Scan(&carried); err != nil {
		return ""
	}
	if carried {
		return "snapshot"
	}
	return "share-only"
}

func (f *retrFx) status(activity uuid.UUID, p *fakePeer) string {
	f.t.Helper()
	var s, last string
	if err := f.pool.QueryRow(context.Background(), `SELECT status, last_error FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`,
		activity, p.id).Scan(&s, &last); err != nil {
		return ""
	}
	if last != "" && s != "sent" {
		f.t.Logf("outbox row %s to %s: %s (%s)", activity, p.id, s, last)
	}
	return s
}

func envID(env map[string]json.RawMessage) string {
	var s string
	_ = json.Unmarshal(env["id"], &s)
	return s
}

// sentWith reports whether p received activityURI and whether one of
// those envelopes carried aa:post.
func sentWith(p *fakePeer, activityURI string) (got, snapshot bool) {
	for _, env := range p.received() {
		if envID(env) == activityURI {
			got = true
			if _, ok := env[federation.MemberPost]; ok {
				snapshot = true
			}
		}
	}
	return got, snapshot
}

// A bootstrap aa:Share that carries a snapshot and is acknowledged (202)
// records its association delivered; one with no snapshot (comments off,
// or a peer without the profile) records nothing.
func TestSnapshotDelivery_RecordedOnlyForAnAcknowledgedSnapshot(t *testing.T) {
	f := newRetrFx(t)
	p, legacy := f.peer(bothProfiles), f.peer([]string{federation.ProfileShareLifecycle1})
	withSnapshot, shareOnly := f.post(f.ref, true), f.post(f.ref, false)
	g := f.grant(f.ref, f.name, withSnapshot, p, "view")
	f.deliver()
	if got, snap := sentWith(p, g.activityURI); !got || !snap {
		t.Fatalf("the bootstrap: sent %v, with aa:post %v", got, snap)
	}
	if rec, delivered, n := f.evidence(g.activity, p); !rec || !delivered || n != 0 || f.status(g.activity, p) != "sent" {
		t.Fatalf("evidence %v %v %d, row %s; want delivered, 0 unconfirmed, sent", rec, delivered, n, f.status(g.activity, p))
	}
	for _, c := range []struct {
		what string
		post uuid.UUID
		peer *fakePeer
	}{{"share-only (comments off)", shareOnly, p}, {"a peer without the profile", withSnapshot, legacy}} {
		g := f.grant(f.ref, f.name, c.post, c.peer, "view")
		f.deliver()
		got, snap := sentWith(c.peer, g.activityURI)
		if rec, _, _ := f.evidence(g.activity, c.peer); !got || snap || rec || f.shape(g.activity, c.peer) != "share-only" {
			t.Fatalf("%s: sent %v, with aa:post %v, snapshot evidence %v, shape %q", c.what, got, snap, rec, f.shape(g.activity, c.peer))
		}
	}
}

// Singleton answers: a 4xx (the receiver stored nothing) leaves nothing
// unconfirmed; a 429 likewise, and the row is retried; a 5xx or no answer
// leaves the attempt unconfirmed, and each retry that carries the snapshot
// adds one; an acknowledged retry marks the association delivered in the
// same statement that marks the row sent.
func TestSnapshotDelivery_SingletonAnswers(t *testing.T) {
	f := newRetrFx(t)
	refused, busy, flaky := f.peer(bothProfiles), f.peer(bothProfiles), f.peer(bothProfiles)
	refused.single = func(map[string]json.RawMessage) int { return http.StatusUnprocessableEntity }
	busy.single = func(map[string]json.RawMessage) int { return http.StatusTooManyRequests }
	attempts := 0
	flaky.single = func(map[string]json.RawMessage) int {
		attempts++
		if attempts < 3 {
			return http.StatusServiceUnavailable
		}
		return http.StatusAccepted
	}
	post := f.post(f.ref, true)
	gr, gb, gf := f.grant(f.ref, f.name, post, refused, "view"), f.grant(f.ref, f.name, post, busy, "view"), f.grant(f.ref, f.name, post, flaky, "view")
	f.deliver()
	if rec, delivered, n := f.evidence(gr.activity, refused); !rec || delivered || n != 0 || f.status(gr.activity, refused) != "failed" {
		t.Fatalf("422: evidence %v %v %d, row %s", rec, delivered, n, f.status(gr.activity, refused))
	}
	if rec, delivered, n := f.evidence(gb.activity, busy); !rec || delivered || n != 0 || f.status(gb.activity, busy) != "queued" {
		t.Fatalf("429: evidence %v %v %d, row %s", rec, delivered, n, f.status(gb.activity, busy))
	}
	if rec, delivered, n := f.evidence(gf.activity, flaky); !rec || delivered || n != 1 {
		t.Fatalf("503: evidence %v %v %d", rec, delivered, n)
	}
	f.due()
	f.deliver()
	if _, delivered, n := f.evidence(gf.activity, flaky); delivered || n != 2 {
		t.Fatalf("a second 503: delivered %v, %d unconfirmed; want 2", delivered, n)
	}
	f.due()
	f.deliver()
	// Delivered; the two 503 attempts stay unconfirmed.
	if _, delivered, n := f.evidence(gf.activity, flaky); !delivered || n != 2 || f.status(gf.activity, flaky) != "sent" {
		t.Fatalf("acknowledged after two 503s: delivered %v, %d unconfirmed, row %s", delivered, n, f.status(gf.activity, flaky))
	}
}

// Batch answers, correlated by each entry's own id: accepted and replayed
// mark the association delivered with the row sent; rejected leaves
// nothing unconfirmed; an entry missing from the answer stays unconfirmed
// and is retried; a whole batch refused with a 4xx stored nothing.
func TestSnapshotDelivery_BatchAnswers(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	a, b, c, d := f.post(f.ref, true), f.post(f.ref, true), f.post(f.ref, true), f.post(f.ref, true)
	ga, gb, gc, gd := f.grant(f.ref, f.name, a, p, "view"), f.grant(f.ref, f.name, b, p, "view"), f.grant(f.ref, f.name, c, p, "comment"), f.grant(f.ref, f.name, d, p, "view")
	answer := map[string]string{ga.activityURI: "accepted", gb.activityURI: "rejected", gc.activityURI: "omit", gd.activityURI: "replayed"}
	p.entry = func(env map[string]json.RawMessage) string { return answer[envID(env)] }
	f.deliver()
	for _, c := range []struct {
		what        string
		g           share
		delivered   bool
		unconfirmed int
		status      string
	}{{"accepted", ga, true, 0, "sent"}, {"rejected", gb, false, 0, "failed"}, {"omitted", gc, false, 1, "queued"}, {"replayed", gd, true, 0, "sent"}} {
		if rec, delivered, n := f.evidence(c.g.activity, p); !rec || delivered != c.delivered || n != c.unconfirmed || f.status(c.g.activity, p) != c.status {
			t.Errorf("%s: evidence %v delivered %v unconfirmed %d row %s; want delivered %v unconfirmed %d row %s",
				c.what, rec, delivered, n, f.status(c.g.activity, p), c.delivered, c.unconfirmed, c.status)
		}
	}
	// A whole batch refused with a 4xx: nothing stored.
	q := f.peer(bothProfiles)
	q.batchStatus = http.StatusBadRequest
	e, g2 := f.post(f.ref, true), f.post(f.ref, true)
	ge, gg := f.grant(f.ref, f.name, e, q, "view"), f.grant(f.ref, f.name, g2, q, "view")
	f.deliver()
	for _, g := range []share{ge, gg} {
		if rec, delivered, n := f.evidence(g.activity, q); !rec || delivered || n != 0 || f.status(g.activity, q) != "failed" {
			t.Errorf("whole batch 400: evidence %v %v %d row %s", rec, delivered, n, f.status(g.activity, q))
		}
	}
}

// A deletion that commits while a bootstrap is being built, after the
// snapshot was read and before its delivery is recorded, wins: the
// recording waits for the deletion's row lock, then finds the post gone,
// sends nothing and leaves the row to be built again, which carries no
// snapshot. Nothing is recorded and nothing is retracted.
func TestSnapshotDelivery_RemovalWhileTheSnapshotIsBuilt(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "view")
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE posts SET deleted_at = now() WHERE id = $1`, post); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.worker.RunOnce(ctx)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%federation_conversation_snapshot_deliveries%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the snapshot delivery was never recorded against the locked post")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if got, _ := sentWith(p, g.activityURI); got || f.status(g.activity, p) != "queued" {
		t.Fatalf("sent %v after the deletion won, row %s; want nothing sent, queued", got, f.status(g.activity, p))
	}
	if rec, _, _ := f.evidence(g.activity, p); rec {
		t.Fatal("a snapshot delivery was recorded for a deleted post")
	}
	f.due()
	f.deliver()
	if got, snap := sentWith(p, g.activityURI); !got || snap {
		t.Fatalf("rebuilt: sent %v, with aa:post %v; want the aa:Share without a snapshot", got, snap)
	}
	if routes, _ := outbox.PostRetractionRoutes(ctx, f.pool, post, f.ref); len(routes) != 0 {
		t.Fatalf("routes to retract %+v; want none", routes)
	}
}

// envelopesOf is every envelope p received with id activityURI, and
// whether each carried aa:post.
func envelopesOf(p *fakePeer, activityURI string) []bool {
	var out []bool
	for _, env := range p.received() {
		if envID(env) == activityURI {
			_, snap := env[federation.MemberPost]
			out = append(out, snap)
		}
	}
	return out
}

// An aa:Share of a post first sent without a snapshot (the peer had not
// negotiated conversation-1, or the post did not qualify) and not
// acknowledged keeps that shape when it is retried after the peer gains
// the profile or the post qualifies: the retry carries no aa:post, so the
// receiver's answer (here 200, or a batch entry replayed, as a receiver
// holding the share-only row answers) is never taken for a stored
// snapshot, and nothing is retracted. Singleton and batch alike.
func TestSnapshotDelivery_ShareOnlyFirstAttemptStaysShareOnly(t *testing.T) {
	f := newRetrFx(t)
	lost := func(p *fakePeer) {
		attempts := 0
		p.answerAll(func(map[string]json.RawMessage) int {
			attempts++
			if attempts == 1 {
				return http.StatusServiceUnavailable
			}
			return http.StatusOK
		})
	}
	// Singleton: the peer negotiates the profile between the attempts.
	np := f.peer([]string{federation.ProfileShareLifecycle1})
	lost(np)
	a := f.post(f.ref, true)
	ga := f.grant(f.ref, f.name, a, np, "view")
	f.deliver()
	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, np.id, `["`+federation.ProfileShareLifecycle1+`","`+federation.ProfileConversation1+`"]`)
	np.caps = bothProfiles
	f.due()
	f.deliver()
	// Singleton: the post qualifies (comments on) between the attempts.
	ep := f.peer(bothProfiles)
	lost(ep)
	b := f.post(f.ref, false)
	gb := f.grant(f.ref, f.name, b, ep, "view")
	f.deliver()
	f.exec(`UPDATE posts SET comments_enabled = TRUE WHERE id = $1`, b)
	f.due()
	f.deliver()
	// Batch: two aa:Shares, the first batch answer lost (no entries),
	// then the profile, then a batch answered replayed.
	bp := f.peer([]string{federation.ProfileShareLifecycle1})
	c, d := f.post(f.ref, true), f.post(f.ref, true)
	gc, gd := f.grant(f.ref, f.name, c, bp, "view"), f.grant(f.ref, f.name, d, bp, "view")
	bp.entries = func(map[string]json.RawMessage) []string { return nil }
	f.deliver()
	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, bp.id, `["`+federation.ProfileShareLifecycle1+`","`+federation.ProfileConversation1+`"]`)
	bp.caps = bothProfiles
	bp.entries = func(map[string]json.RawMessage) []string { return []string{"replayed"} }
	f.due()
	f.deliver()
	for _, x := range []struct {
		what string
		g    share
		p    *fakePeer
		post uuid.UUID
	}{{"singleton, profile gained", ga, np, a}, {"singleton, post qualified", gb, ep, b}, {"batch, profile gained", gc, bp, c}, {"batch, profile gained (2)", gd, bp, d}} {
		shapes := envelopesOf(x.p, x.g.activityURI)
		if len(shapes) != 2 || shapes[0] || shapes[1] {
			t.Errorf("%s: attempts carrying aa:post %v; want two, neither", x.what, shapes)
		}
		if rec, _, _ := f.evidence(x.g.activity, x.p); rec || f.shape(x.g.activity, x.p) != "share-only" || f.status(x.g.activity, x.p) != "sent" {
			t.Errorf("%s: snapshot evidence %v, shape %q, row %s", x.what, rec, f.shape(x.g.activity, x.p), f.status(x.g.activity, x.p))
		}
		if routes := f.remove(x.post); len(routes) != 0 {
			t.Errorf("%s: routes %+v; a share-only delivery is never retracted", x.what, routes)
		}
	}
}

// Only this profile's positive answers affirm a snapshot: 202 and 200
// (a replay of the same bytes) do. Another 2xx leaves an aa:Share of a
// post queued (it is the named grant, §16.8) and a revision sent as before;
// in both, the snapshot stays unconfirmed.
func TestSnapshotDelivery_PositiveAnswersOnly(t *testing.T) {
	f := newRetrFx(t)
	ok200, other := f.peer(bothProfiles), f.peer(bothProfiles)
	ok200.single = func(map[string]json.RawMessage) int { return http.StatusOK }
	other.single = func(map[string]json.RawMessage) int { return http.StatusNoContent }
	post := f.post(f.ref, true)
	g200, gOther := f.grant(f.ref, f.name, post, ok200, "view"), f.grant(f.ref, f.name, post, other, "view")
	f.deliver()
	if rec, delivered, n := f.evidence(g200.activity, ok200); !rec || !delivered || n != 0 || f.status(g200.activity, ok200) != "sent" {
		t.Fatalf("200: evidence %v %v %d row %s", rec, delivered, n, f.status(g200.activity, ok200))
	}
	if rec, delivered, n := f.evidence(gOther.activity, other); !rec || delivered || n != 1 || f.status(gOther.activity, other) != "queued" {
		t.Fatalf("204 to an aa:Share: evidence %v %v %d row %s; want queued, unconfirmed", rec, delivered, n, f.status(gOther.activity, other))
	}
	// A revision answered 204: sent, its snapshot unconfirmed.
	rp := f.peer(bothProfiles)
	revPost := f.post(f.ref, false)
	f.grant(f.ref, f.name, revPost, rp, "view")
	f.deliver()
	rp.single = func(map[string]json.RawMessage) int { return http.StatusNoContent }
	rev := f.revise(revPost, "Harbour at night")
	f.deliver()
	if rec, delivered, n := f.evidence(rev, rp); !rec || delivered || n != 1 || f.status(rev, rp) != "sent" {
		t.Fatalf("204 to a revision: evidence %v %v %d row %s; want sent, unconfirmed", rec, delivered, n, f.status(rev, rp))
	}
}

// One stable shape per id, decided where it is reserved, right before the
// request is sent, whichever attempt reaches that point first. A competing
// attempt holding its reservation uncommitted makes the other wait, and
// the other then follows it: a share-only attempt meeting a snapshot
// reservation is never sent (it ends: the post no longer qualifies for the
// snapshot it may have been sent with), and a snapshot attempt meeting a
// share-only reservation is not counted, waits, and is rebuilt share-only.
// Ordinary eligibility changes behave the same: a snapshot first sent
// (503) and then no longer qualifying (comments off) ends without a
// share-only send.
func TestSnapshotDelivery_OneShapePerID(t *testing.T) {
	f := newRetrFx(t)
	ctx := context.Background()
	compete := func(g share, p *fakePeer, post uuid.UUID, carried bool) {
		t.Helper()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `INSERT INTO federation_conversation_snapshot_deliveries
			    (activity_id, peer_id, share_id, audience_activity_uri, post_id, author_user_ref, carried_snapshot, unconfirmed_attempts)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, CASE WHEN $7 THEN 1 ELSE 0 END)`, g.activity, p.id, g.id, g.activityURI, post, f.ref, carried); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { defer close(done); f.worker.RunOnce(ctx) }()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var n int
			if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
				 AND wait_event_type = 'Lock' AND query LIKE '%federation_conversation_snapshot_deliveries%'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the attempt never met the competing reservation")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		<-done
	}
	// A snapshot reserved first by a competing attempt; this attempt is
	// built share-only (the post no longer qualifies: comments off).
	ps := f.peer(bothProfiles)
	a := f.post(f.ref, false)
	ga := f.grant(f.ref, f.name, a, ps, "view")
	compete(ga, ps, a, true)
	if got := envelopesOf(ps, ga.activityURI); len(got) != 0 || f.status(ga.activity, ps) != "failed" || f.shape(ga.activity, ps) != "snapshot" {
		t.Fatalf("share-only after a snapshot reservation: sent %v, row %s, shape %q; want never sent, ended", got, f.status(ga.activity, ps), f.shape(ga.activity, ps))
	}
	// A share-only reserved first; this attempt is built with a snapshot.
	po := f.peer(bothProfiles)
	b := f.post(f.ref, true)
	gb := f.grant(f.ref, f.name, b, po, "view")
	compete(gb, po, b, false)
	if got := envelopesOf(po, gb.activityURI); len(got) != 0 || f.status(gb.activity, po) != "queued" || f.shape(gb.activity, po) != "share-only" {
		t.Fatalf("a snapshot after a share-only reservation: sent %v, row %s, shape %q; want not sent, waiting", got, f.status(gb.activity, po), f.shape(gb.activity, po))
	}
	f.due()
	f.deliver()
	if got := envelopesOf(po, gb.activityURI); !slices.Equal(got, []bool{false}) || f.status(gb.activity, po) != "sent" {
		t.Fatalf("rebuilt: attempts carrying aa:post %v, row %s; want one, share-only, sent", got, f.status(gb.activity, po))
	}
	if rec, _, _ := f.evidence(gb.activity, po); rec {
		t.Fatal("a share-only delivery holds snapshot evidence")
	}
	// An ordinary eligibility change: a snapshot sent (503), then comments
	// off; the retry ends without a share-only send.
	pe := f.peer(bothProfiles)
	pe.single = func(map[string]json.RawMessage) int { return http.StatusServiceUnavailable }
	c := f.post(f.ref, true)
	gc := f.grant(f.ref, f.name, c, pe, "view")
	f.deliver()
	f.exec(`UPDATE posts SET comments_enabled = FALSE WHERE id = $1`, c)
	f.due()
	f.deliver()
	if got := envelopesOf(pe, gc.activityURI); !slices.Equal(got, []bool{true}) || f.status(gc.activity, pe) != "failed" {
		t.Fatalf("snapshot first, then no longer qualifying: attempts carrying aa:post %v, row %s; want one with it, then ended", got, f.status(gc.activity, pe))
	}
	if _, delivered, n := f.evidence(gc.activity, pe); delivered || n != 1 {
		t.Fatalf("its evidence: delivered %v, %d unconfirmed; want the one unconfirmed attempt", delivered, n)
	}
}

// Each batch entry is settled by exactly one result for its own id. An
// entry answered twice (consistently or not) or not at all is retried,
// and its snapshot is neither affirmed nor counted down; a result for an
// id the request did not carry is ignored.
func TestSnapshotDelivery_BatchResultsAreUnique(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	a, b, c, d := f.post(f.ref, true), f.post(f.ref, true), f.post(f.ref, true), f.post(f.ref, true)
	ga, gb, gc, gd := f.grant(f.ref, f.name, a, p, "view"), f.grant(f.ref, f.name, b, p, "view"), f.grant(f.ref, f.name, c, p, "view"), f.grant(f.ref, f.name, d, p, "view")
	answer := map[string][]string{
		ga.activityURI: {"accepted", "accepted"},
		gb.activityURI: {"accepted", "rejected"},
		gc.activityURI: {"accepted", "foreign"},
		gd.activityURI: nil,
	}
	p.entries = func(env map[string]json.RawMessage) []string { return answer[envID(env)] }
	f.deliver()
	for _, x := range []struct {
		what        string
		g           share
		delivered   bool
		unconfirmed int
		status      string
	}{{"answered twice alike", ga, false, 1, "queued"}, {"answered twice differently", gb, false, 1, "queued"},
		{"answered once (and a foreign id)", gc, true, 0, "sent"}, {"not answered", gd, false, 1, "queued"}} {
		if rec, delivered, n := f.evidence(x.g.activity, p); !rec || delivered != x.delivered || n != x.unconfirmed || f.status(x.g.activity, p) != x.status {
			t.Errorf("%s: evidence %v delivered %v unconfirmed %d row %s; want delivered %v unconfirmed %d row %s",
				x.what, rec, delivered, n, f.status(x.g.activity, p), x.delivered, x.unconfirmed, x.status)
		}
	}
}

// The acknowledgement and the outbox transition are one transaction that
// locks the row. A row that settled meanwhile (terminal, or sent by
// another attempt) is left as it is, with no second transition, while a
// snapshot the acknowledged attempt carried is still recorded delivered.
// When writing the acknowledgement fails, nothing is recorded: the row
// stays queued and is reported for a retry, and the next acknowledged
// attempt records both.
func TestSnapshotDelivery_ReceiptWriteOutcomes(t *testing.T) {
	f := newRetrFx(t)
	ctx := context.Background()
	settle := func(status string) (share, *fakePeer) {
		t.Helper()
		p := f.peer(bothProfiles)
		post := f.post(f.ref, true)
		var g share
		p.single = func(map[string]json.RawMessage) int {
			// Settled meanwhile, while the request is in flight.
			_, _ = f.pool.Exec(ctx, `UPDATE federation_outbox SET status = $2 WHERE activity_id = $1 AND peer_id = $3`, g.activity, status, p.id)
			return http.StatusAccepted
		}
		g = f.grant(f.ref, f.name, post, p, "view")
		return g, p
	}
	gFailed, pFailed := settle("failed")
	gSent, pSent := settle("sent")
	f.deliver()
	for _, x := range []struct {
		what   string
		g      share
		p      *fakePeer
		status string
	}{{"terminal meanwhile", gFailed, pFailed, "failed"}, {"sent meanwhile", gSent, pSent, "sent"}} {
		if rec, delivered, n := f.evidence(x.g.activity, x.p); !rec || !delivered || n != 0 || f.status(x.g.activity, x.p) != x.status {
			t.Errorf("%s: evidence %v %v %d, row %s; want delivered, the row left %s", x.what, rec, delivered, n, f.status(x.g.activity, x.p), x.status)
		}
	}

	// The acknowledgement cannot be written (a test-only trigger refuses
	// this row's move to sent).
	p := f.peer(bothProfiles)
	post := f.post(f.ref, true)
	p.single = func(map[string]json.RawMessage) int { return http.StatusAccepted }
	g := f.grant(f.ref, f.name, post, p, "view")
	fn := "aa_rev_refuse_sent_" + randHex(4)
	f.exec(`CREATE FUNCTION ` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.status = 'sent' AND NEW.activity_id = '` + g.activity.String() + `'::uuid THEN
				RAISE EXCEPTION 'test: the outbox write fails';
			END IF;
			RETURN NEW;
		END $$`)
	f.exec(`CREATE TRIGGER ` + fn + ` BEFORE UPDATE ON federation_outbox FOR EACH ROW EXECUTE FUNCTION ` + fn + `()`)
	dropped := false
	drop := func() {
		if !dropped {
			dropped = true
			_, _ = f.pool.Exec(ctx, `DROP TRIGGER IF EXISTS `+fn+` ON federation_outbox`)
			_, _ = f.pool.Exec(ctx, `DROP FUNCTION IF EXISTS `+fn+`()`)
		}
	}
	t.Cleanup(drop)
	sent, _, deferred := f.worker.RunOnce(ctx)
	if sent != 0 || deferred != 1 {
		t.Fatalf("an acknowledgement that could not be written: sent %d deferred %d; want reported for a retry", sent, deferred)
	}
	if rec, delivered, n := f.evidence(g.activity, p); !rec || delivered || n != 1 || f.status(g.activity, p) != "queued" {
		t.Fatalf("after the failed write: evidence %v %v %d, row %s; want unconfirmed, queued", rec, delivered, n, f.status(g.activity, p))
	}
	drop()
	p.single = func(map[string]json.RawMessage) int { return http.StatusOK }
	f.due()
	f.deliver()
	if rec, delivered, n := f.evidence(g.activity, p); !rec || !delivered || n != 1 || f.status(g.activity, p) != "sent" {
		t.Fatalf("the retry acknowledged (200): evidence %v %v %d, row %s", rec, delivered, n, f.status(g.activity, p))
	}
}

// An upgrade across 00121 (the real migration files): aa:Share deliveries
// of posts queued or failed before it, which may already have reached
// their peer share-only with the answer lost, are reserved share-only by
// the migration, keeping their outbox status, attempts and error. Once the
// peer negotiates both profiles, the ordinary worker resumes them (the
// queued one as it was, the failed ones requeued by the operator, which
// resets their attempts) without aa:post, and a positive answer, singleton
// 200 or batch replayed, records no snapshot: removing the post retracts
// nothing under them. A new grant made after the upgrade still carries a
// snapshot, and a revision of the post under the old grant, under its own
// id, establishes the first snapshot there, which is then retracted.
func TestSnapshotDelivery_LegacyShareOnlyAcrossTheUpgrade(t *testing.T) {
	base := openTestPool(t)
	ctx := context.Background()
	name := fmt.Sprintf("aa_upgrade_test_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := base.Exec(dropCtx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Logf("cleanup: drop database %s: %v", name, err)
		}
	})
	cfg := base.Config().Copy()
	cfg.ConnConfig.Database = name
	sqlDB := stdlib.OpenDB(*cfg.ConnConfig)
	t.Cleanup(func() { _ = sqlDB.Close() })
	migrations, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS("../../db/migrations"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 120); err != nil {
		t.Fatalf("up to 120: %v", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := newRetrFx(t, pool)

	// Before the upgrade: peers without conversation-1, grants recorded
	// and queued as before. One delivery was attempted twice, its answers
	// lost; two failed for good.
	lifecycle := []string{federation.ProfileShareLifecycle1}
	qp, fp := f.peer(lifecycle), f.peer(lifecycle)
	a, b, c := f.post(f.ref, true), f.post(f.ref, true), f.post(f.ref, true)
	ga, gb, gc := f.legacyQueuedGrant(f.ref, f.name, a, qp, "view"), f.legacyQueuedGrant(f.ref, f.name, b, fp, "view"), f.legacyQueuedGrant(f.ref, f.name, c, fp, "view")
	f.exec(`UPDATE federation_outbox SET attempts = 2, last_attempt_at = now(), last_error = 'HTTP 503 from the peer' WHERE activity_id = $1`, ga.activity)
	f.exec(`UPDATE federation_outbox SET status = 'failed', attempts = 8, last_attempt_at = now(), last_error = 'max attempts reached'
		 WHERE activity_id = ANY($1)`, []uuid.UUID{gb.activity, gc.activity})
	type row struct {
		id       uuid.UUID
		status   string
		attempts int
		lastErr  string
	}
	rowOf := func(g share) row {
		t.Helper()
		var r row
		if err := pool.QueryRow(ctx, `SELECT id, status, attempts, last_error FROM federation_outbox WHERE activity_id = $1`, g.activity).
			Scan(&r.id, &r.status, &r.attempts, &r.lastErr); err != nil {
			t.Fatal(err)
		}
		return r
	}
	legacy := []struct {
		what string
		g    share
		p    *fakePeer
		post uuid.UUID
	}{{"queued", ga, qp, a}, {"failed (1)", gb, fp, b}, {"failed (2)", gc, fp, c}}
	before := map[uuid.UUID]row{}
	for _, l := range legacy {
		before[l.g.activity] = rowOf(l.g)
	}

	if _, err := migrations.UpTo(ctx, 121); err != nil {
		t.Fatalf("up to 121: %v", err)
	}
	for _, l := range legacy {
		var shareID uuid.UUID
		var audience string
		var post uuid.UUID
		var author int64
		var carried, delivered bool
		var unconfirmed int
		if err := pool.QueryRow(ctx, `SELECT share_id, audience_activity_uri, post_id, author_user_ref, carried_snapshot,
			       delivered_at IS NOT NULL, unconfirmed_attempts
			  FROM federation_conversation_snapshot_deliveries WHERE activity_id = $1 AND peer_id = $2`, l.g.activity, l.p.id).
			Scan(&shareID, &audience, &post, &author, &carried, &delivered, &unconfirmed); err != nil {
			t.Errorf("%s: no reservation after the migration: %v", l.what, err)
		} else if shareID != l.g.id || audience != l.g.activityURI || post != l.post || author != f.ref || carried || delivered || unconfirmed != 0 {
			t.Errorf("%s: reserved %s %s %s %d carried=%v delivered=%v unconfirmed=%d; want share-only, nothing else",
				l.what, shareID, audience, post, author, carried, delivered, unconfirmed)
		}
		if got := rowOf(l.g); got != before[l.g.activity] {
			t.Fatalf("%s: the migration changed the outbox row: %+v, was %+v", l.what, got, before[l.g.activity])
		}
	}
	var reserved int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM federation_conversation_snapshot_deliveries`).Scan(&reserved); err != nil || reserved != len(legacy) {
		t.Errorf("%d reservations (%v), want exactly the %d legacy deliveries", reserved, err, len(legacy))
	}
	// The remaining migrations, through this binary's schema, before any of
	// today's sender code (worker, resolver, generated queries) runs; the
	// legacy rows stay exactly as they were.
	if _, err := migrations.Up(ctx); err != nil {
		t.Fatalf("up to the current schema: %v", err)
	}
	for _, l := range legacy {
		if got := rowOf(l.g); got != before[l.g.activity] {
			t.Fatalf("%s: the remaining migrations changed the outbox row: %+v, was %+v", l.what, got, before[l.g.activity])
		}
	}

	// After the upgrade: both peers negotiate conversation-1, the operator
	// requeues the failed rows, and the ordinary worker resumes. The
	// queued one is answered 200; the requeued pair goes as a batch
	// answered replayed (a singleton there would fail).
	for _, p := range []*fakePeer{qp, fp} {
		f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, p.id, `["`+federation.ProfileShareLifecycle1+`","`+federation.ProfileConversation1+`"]`)
		p.caps = bothProfiles
	}
	q := outbox.New(pool)
	for _, g := range []share{gb, gc} {
		if n, err := q.RequeueFailedOutbox(ctx, pgtype.UUID{Bytes: rowOf(g).id, Valid: true}); err != nil || n != 1 {
			t.Fatalf("requeue: %d %v", n, err)
		}
		if r := rowOf(g); r.status != "queued" || r.attempts != 0 {
			t.Fatalf("requeued row %+v", r)
		}
	}
	qp.answerAll(func(map[string]json.RawMessage) int { return http.StatusOK })
	fp.single = func(map[string]json.RawMessage) int { return http.StatusInternalServerError }
	fp.entries = func(map[string]json.RawMessage) []string { return []string{"replayed"} }
	f.due()
	f.deliver()
	for _, l := range legacy {
		shapes := envelopesOf(l.p, l.g.activityURI)
		if len(shapes) != 1 || shapes[0] {
			t.Errorf("%s: attempts carrying aa:post %v; want one, without", l.what, shapes)
		}
		if rec, _, _ := f.evidence(l.g.activity, l.p); rec || f.shape(l.g.activity, l.p) != "share-only" || f.status(l.g.activity, l.p) != "sent" {
			t.Errorf("%s: snapshot evidence %v, shape %q, row %s; want none, share-only, sent", l.what, rec, f.shape(l.g.activity, l.p), f.status(l.g.activity, l.p))
		}
		var rows int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM federation_outbox WHERE activity_id = $1`, l.g.activity).Scan(&rows); err != nil || rows != 1 || rowOf(l.g).id != before[l.g.activity].id {
			t.Errorf("%s: %d outbox rows (%v); want only the legacy row", l.what, rows, err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	if routes := f.remove(b); len(routes) != 0 {
		t.Fatalf("routes %+v; a legacy share-only delivery is never retracted", routes)
	}

	// A new grant after the upgrade carries its snapshot.
	d := f.post(f.ref, true)
	gd := f.grant(f.ref, f.name, d, qp, "view")
	f.deliver()
	if _, snap := sentWith(qp, gd.activityURI); !snap {
		t.Fatal("a new grant after the upgrade was sent without its snapshot")
	}
	if rec, delivered, _ := f.evidence(gd.activity, qp); !rec || !delivered || f.shape(gd.activity, qp) != "snapshot" {
		t.Fatalf("the new grant's snapshot delivery: %v %v %q", rec, delivered, f.shape(gd.activity, qp))
	}
	// A revision under the legacy grant establishes the first snapshot
	// there, under its own id, and the removal retracts it under that grant.
	rev := f.revise(a, "Harbour at night")
	f.deliver()
	if rec, delivered, _ := f.evidence(rev, qp); !rec || !delivered {
		t.Fatalf("the revision's snapshot delivery under the legacy grant: %v %v", rec, delivered)
	}
	routes := f.remove(a)
	if len(routes) != 1 || routes[0].Audience != ga.activityURI || routes[0].ShareID != ga.id.String() {
		t.Fatalf("routes %+v; want the legacy grant, established by the revision", routes)
	}
	f.deliver()
	got := retractions(qp, a)
	if len(got) != 1 {
		t.Fatalf("%d retractions under the legacy grant", len(got))
	}
	f.wantWireRetraction(got[0], f.actor, a, ga.activityURI, qp.caps)
}
