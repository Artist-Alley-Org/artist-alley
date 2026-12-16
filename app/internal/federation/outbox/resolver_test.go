// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Resolver unit tests — visibility × sensitivity coverage
// matrix per the gold-standard test layering requirement.
// Phase 1.22.D-b-2.
//
// Skips without AA_DB_PASSWORD (the explicit-share path
// hits the real federation_shares table; mocking it would
// just re-implement Postgres).

package outbox_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"crypto/rand"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	host := envOr("AA_DB_HOST", "postgres")
	port := envOr("AA_DB_PORT", "5432")
	user := envOr("AA_DB_USER", "artist_alley")
	name := testdb.Name(t)
	dsn := "host=" + host + " port=" + port + " user=" + user +
		" dbname=" + name + " sslmode=disable password=" + pwd
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	const hex = "0123456789abcdef"
	out := make([]byte, n*2)
	for i, x := range b {
		out[i*2] = hex[x>>4]
		out[i*2+1] = hex[x&0xf]
	}
	return string(out)
}

func newResolverFixture(t *testing.T, encSupported bool) (*outbox.Resolver, *pgxpool.Pool, uuid.UUID, uuid.UUID, int64) {
	t.Helper()
	pool := openTestPool(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := cache.NewRegistry(pool, logger)
	t.Cleanup(reg.Stop)

	// Seed: one user (grantor), one peer (connected), one post
	// (target object), one federation_shares row for the post.
	ctx := context.Background()
	var grantorRef int64
	username := "resolver-" + randHex(4)
	if err := pool.QueryRow(ctx,
		`INSERT INTO "user" (username, fullname, approved) VALUES ($1, $2, 1) RETURNING ref`,
		username, "Resolver Test",
	).Scan(&grantorRef); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	var peerID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Test Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2)
		 RETURNING id`,
		"https://resolver-"+randHex(4)+".example", grantorRef,
	).Scan(&peerID); err != nil {
		t.Fatalf("seed peer: %v", err)
	}
	postID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO posts (id, author_user_ref, title, visibility) VALUES ($1, $2, $3, 'explicit-share')`,
		postID, grantorRef, "Resolver Test",
	); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	// Seed a real activities row for the share's granted_activity_id FK.
	var activityID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
		 VALUES ($1, 'aa:Share', $2, $3, '{}'::jsonb)
		 RETURNING id`,
		"https://resolver-test.example/activities/"+randHex(8),
		"https://resolver-test.example/users/alice",
		grantorRef,
	).Scan(&activityID); err != nil {
		t.Fatalf("seed activity: %v", err)
	}
	// One share row for the post → peer.
	if _, err := pool.Exec(ctx,
		`INSERT INTO federation_shares (
		    grantor_user_ref, object_kind, object_id, peer_id,
		    target_user_url, scope, granted_activity_id
		 ) VALUES ($1, 'post', $2, $3, $4, 'view', $5)`,
		grantorRef, postID, peerID,
		"https://resolver-test.example/users/bob",
		activityID,
	); err != nil {
		t.Fatalf("seed share: %v", err)
	}

	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_shares WHERE peer_id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM federation_outbox WHERE peer_id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE id = $1`, activityID)
		_, _ = pool.Exec(c, `DELETE FROM posts WHERE id = $1`, postID)
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, grantorRef)
	})

	encFn := func(context.Context) bool { return encSupported }
	r := outbox.NewResolver(pool, reg, encFn)
	return r, pool, peerID, postID, grantorRef
}

// --- visibility × sensitivity matrix --------------------------------

// visibilityRoutedVerb is the verb these tests resolve: one with no
// dedicated route, so Resolve takes the visibility / explicit-share
// tiers they are about. Before #1611 they used Like; a Like now has its
// own route (likeRecipient: the owner of the liked object, under a
// received grant, TestTwoStack_LikeWire) and never reaches these tiers.
// No activity v1 federates reaches them today; they remain the
// contract for one that will.
const visibilityRoutedVerb = "Announce"

func TestResolver_Private_ReturnsRecipientSetEmpty(t *testing.T) {
	r, _, _, postID, ref := newResolverFixture(t, false)
	got, err := r.Resolve(context.Background(), outbox.Input{
		Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
		AuthorRef: ref, AuthorURI: "https://local.example/users/alice",
		Visibility: outbox.VisibilityPrivate, Sensitivity: outbox.SensitivityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Skipped != outbox.SkippedRecipientSetEmpty {
		t.Errorf("private visibility: got %q want recipient_set_empty", got.Skipped)
	}
	if len(got.Recipients) != 0 {
		t.Errorf("private visibility: got %d recipients want 0", len(got.Recipients))
	}
}

func TestResolver_OrgOnly_ReturnsRecipientSetEmpty(t *testing.T) {
	r, _, _, postID, ref := newResolverFixture(t, false)
	got, err := r.Resolve(context.Background(), outbox.Input{
		Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
		AuthorRef: ref, Visibility: outbox.VisibilityOrgOnly,
		Sensitivity: outbox.SensitivityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Skipped != outbox.SkippedRecipientSetEmpty {
		t.Errorf("org-only: got %q want recipient_set_empty", got.Skipped)
	}
}

func TestResolver_ExplicitShare_ReturnsRecipientWithSeededShare(t *testing.T) {
	r, _, peerID, postID, ref := newResolverFixture(t, false)
	got, err := r.Resolve(context.Background(), outbox.Input{
		Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
		AuthorRef: ref, Visibility: outbox.VisibilityExplicitShare,
		Sensitivity: outbox.SensitivityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Skipped != outbox.SkippedNone {
		t.Fatalf("explicit-share: got skipped=%q; want none", got.Skipped)
	}
	if len(got.Recipients) != 1 {
		t.Fatalf("explicit-share: got %d recipients want 1", len(got.Recipients))
	}
	if got.Recipients[0].PeerID != peerID {
		t.Errorf("recipient peer: got %v want %v", got.Recipients[0].PeerID, peerID)
	}
	if got.Recipients[0].TargetUserURL != "https://resolver-test.example/users/bob" {
		t.Errorf("recipient target URL: got %q", got.Recipients[0].TargetUserURL)
	}
	if got.Recipients[0].Scope != "view" {
		t.Errorf("recipient scope: got %q want view", got.Recipients[0].Scope)
	}
}

func TestResolver_Followers_NotYetWired_ReturnsRecipientSetEmpty(t *testing.T) {
	// Per the TODO(1.22.D-b-7) marker in followers(): the
	// followers tier returns empty until user.uuid lands.
	// Resolver maps empty → SkippedRecipientSetEmpty.
	r, _, _, postID, ref := newResolverFixture(t, false)
	got, err := r.Resolve(context.Background(), outbox.Input{
		Verb: "Create", TargetKind: "post", TargetID: postID,
		AuthorRef: ref, Visibility: outbox.VisibilityFollowers,
		Sensitivity: outbox.SensitivityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Skipped != outbox.SkippedRecipientSetEmpty {
		t.Errorf("followers (not wired): got %q want recipient_set_empty", got.Skipped)
	}
}

// --- sensitivity refusal --------------------------------------------

func TestResolver_RestrictedSensitivity_NoEncryption_RefusesEmission(t *testing.T) {
	r, _, _, postID, ref := newResolverFixture(t, false /* encryption NOT supported */)
	got, err := r.Resolve(context.Background(), outbox.Input{
		Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
		AuthorRef: ref, Visibility: outbox.VisibilityExplicitShare,
		Sensitivity: outbox.SensitivityRestricted,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Skipped != outbox.SkippedEncryptionRequiredButNotSupported {
		t.Errorf("restricted sensitivity: got %q want encryption_required_but_not_supported", got.Skipped)
	}
	if len(got.Recipients) != 0 {
		t.Errorf("restricted: should have ZERO recipients; got %d", len(got.Recipients))
	}
}

func TestResolver_EmbargoSensitivity_NoEncryption_RefusesEmission(t *testing.T) {
	r, _, _, postID, ref := newResolverFixture(t, false)
	got, err := r.Resolve(context.Background(), outbox.Input{
		Verb: "Create", TargetKind: "post", TargetID: postID,
		AuthorRef: ref, Visibility: outbox.VisibilityExplicitShare,
		Sensitivity: outbox.SensitivityEmbargo,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Skipped != outbox.SkippedEncryptionRequiredButNotSupported {
		t.Errorf("embargo sensitivity: got %q want encryption_required_but_not_supported", got.Skipped)
	}
}

func TestResolver_RestrictedSensitivity_WithEncryption_AllowsEmission(t *testing.T) {
	// When 1.22.I ships X25519, encryptionSupported returns true
	// + the refusal path drops out → recipients return normally.
	r, _, peerID, postID, ref := newResolverFixture(t, true /* encryption SUPPORTED */)
	got, err := r.Resolve(context.Background(), outbox.Input{
		Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
		AuthorRef: ref, Visibility: outbox.VisibilityExplicitShare,
		Sensitivity: outbox.SensitivityRestricted,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Skipped != outbox.SkippedNone {
		t.Errorf("encryption supported: got skipped=%q want none", got.Skipped)
	}
	if len(got.Recipients) != 1 || got.Recipients[0].PeerID != peerID {
		t.Errorf("encryption supported: expected recipient with peer=%v, got %+v", peerID, got.Recipients)
	}
}

// --- every legal tier + public (#1233) ------------------------------
//
// `public` reached the posts/collections CHECK constraints in
// migration 00008 without a case in Resolve, so a Like on a public
// post returned `unsupported visibility: "public"`; the dispatcher
// rolled back its whole batch on that error and never advanced the
// cursor, so every activity behind it stalled (#1233). These tests
// read the legal tiers from the LIVE constraints rather than from a
// list in this file, so a tier added to the schema without a
// deliberate resolver outcome fails here instead of in production.
//
// Tiers are built with outbox.Visibility("...") from those strings on
// purpose: the tests compile against a resolver that predates the
// public constant, which is how they were checked to fail on it.

var quotedTextLiteral = regexp.MustCompile(`'([^']+)'::text`)

// schemaVisibilityTiers returns the values a CHECK constraint allows,
// sorted.
func schemaVisibilityTiers(t *testing.T, pool *pgxpool.Pool, constraint string) []string {
	t.Helper()
	var def string
	if err := pool.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = $1`, constraint,
	).Scan(&def); err != nil {
		t.Fatalf("read constraint %s: %v", constraint, err)
	}
	var out []string
	for _, m := range quotedTextLiteral.FindAllStringSubmatch(def, -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	if len(out) == 0 {
		t.Fatalf("constraint %s lists no values: %s", constraint, def)
	}
	return out
}

// seedUnsharedPeer adds an enabled, connected peer that holds NO share
// of anything: the peer a broadcast would wrongly reach.
func seedUnsharedPeer(t *testing.T, pool *pgxpool.Pool, ref int64) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Unshared Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2)
		 RETURNING id`,
		"https://unshared-"+randHex(4)+".example", ref,
	).Scan(&id); err != nil {
		t.Fatalf("seed unshared peer: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id)
	})
	return id
}

func onlyPeer(t *testing.T, label string, got outbox.Result, want uuid.UUID) {
	t.Helper()
	if got.Skipped != outbox.SkippedNone {
		t.Fatalf("%s: skipped=%q, want the shared peer as the only recipient", label, got.Skipped)
	}
	if len(got.Recipients) != 1 || got.Recipients[0].PeerID != want {
		t.Fatalf("%s: recipients=%+v, want exactly peer %v", label, got.Recipients, want)
	}
}

func noRecipients(t *testing.T, label string, got outbox.Result) {
	t.Helper()
	if got.Skipped != outbox.SkippedRecipientSetEmpty || len(got.Recipients) != 0 {
		t.Fatalf("%s: got skipped=%q recipients=%+v, want recipient_set_empty with none",
			label, got.Skipped, got.Recipients)
	}
}

func TestResolver_EveryLegalVisibilityTier_HasADeliberateOutcome(t *testing.T) {
	_, pool, _, _, _ := newResolverFixture(t, false)

	// The outcome each tier must have when the target object HAS a
	// live share to one peer and another connected peer has none.
	want := map[string]string{
		"private":        "none",
		"org-only":       "none",
		"followers":      "none", // TODO(1.22.D-b-7): not wired yet
		"explicit-share": "shared-peer-only",
		"public":         "shared-peer-only",
	}
	var expected []string
	for k := range want {
		expected = append(expected, k)
	}
	sort.Strings(expected)
	for _, c := range []string{"posts_visibility_check", "collections_visibility_check"} {
		if got := schemaVisibilityTiers(t, pool, c); !slices.Equal(got, expected) {
			t.Fatalf("%s allows %v; this test (and Resolve) cover %v. "+
				"A new tier needs a deliberate resolver case first (#1233).", c, got, expected)
		}
	}
	// The federation vocabulary catalogue must name the same tiers
	// (vocab.go: catalogue/schema drift is a code-review block; this
	// makes it a test failure).
	var catalogue []string
	for v := range federation.KnownObjectVisibilities {
		catalogue = append(catalogue, string(v))
	}
	sort.Strings(catalogue)
	if !slices.Equal(catalogue, expected) {
		t.Fatalf("federation.KnownObjectVisibilities = %v; schema and resolver cover %v", catalogue, expected)
	}

	for _, tier := range expected {
		t.Run(tier, func(t *testing.T) {
			// Fresh fixture per tier: a cold shares cache, so no tier
			// is answered from another tier's cached lookup.
			r, pool, peerID, postID, ref := newResolverFixture(t, false)
			unshared := seedUnsharedPeer(t, pool, ref)
			got, err := r.Resolve(context.Background(), outbox.Input{
				Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
				AuthorRef: ref, Visibility: outbox.Visibility(tier),
				Sensitivity: outbox.SensitivityPublic,
			})
			if err != nil {
				t.Fatalf("tier %q is legal in the schema but Resolve errored: %v "+
					"(an error rolls back the whole dispatch batch)", tier, err)
			}
			for _, rec := range got.Recipients {
				if rec.PeerID == unshared {
					t.Fatalf("tier %q reached a peer with no share: %+v", tier, got.Recipients)
				}
			}
			switch want[tier] {
			case "none":
				noRecipients(t, tier, got)
			case "shared-peer-only":
				onlyPeer(t, tier, got, peerID)
			}
		})
	}
}

func TestResolver_UnknownVisibility_StaysAnError(t *testing.T) {
	r, _, _, postID, ref := newResolverFixture(t, false)
	for _, v := range []string{"everyone", "PUBLIC", "public ", ""} {
		got, err := r.Resolve(context.Background(), outbox.Input{
			Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
			AuthorRef: ref, Visibility: outbox.Visibility(v),
			Sensitivity: outbox.SensitivityPublic,
		})
		if err == nil {
			t.Errorf("visibility %q: got %+v and no error; an unknown tier must not get an audience", v, got)
		}
	}
}

func TestResolver_Public_NoLiveShare_RecipientSetEmpty_NotAnError(t *testing.T) {
	r, pool, _, _, ref := newResolverFixture(t, false)
	// Two connected peers exist (the fixture's, which shares a
	// DIFFERENT post, and an unshared one); this post has no share.
	seedUnsharedPeer(t, pool, ref)
	postID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO posts (id, author_user_ref, title, visibility) VALUES ($1, $2, 'Public, unshared', 'public')`,
		postID, ref,
	); err != nil {
		t.Fatalf("seed public post: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM posts WHERE id = $1`, postID)
	})
	got, err := r.Resolve(context.Background(), outbox.Input{
		Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
		AuthorRef: ref, Visibility: outbox.Visibility("public"),
		Sensitivity: outbox.SensitivityPublic,
	})
	if err != nil {
		t.Fatalf("public with no share must be a skip, not an error: %v", err)
	}
	noRecipients(t, "public, no share", got)
}

func TestResolver_Public_FollowsTheLiveShareBoundary(t *testing.T) {
	cases := []struct {
		name   string
		mutate string // applied AFTER a first, warming Resolve on the same resolver
		live   bool
	}{
		{"live share", ``, true},
		{"expiry in the future", `UPDATE federation_shares SET expires_at = NOW() + INTERVAL '1 hour' WHERE peer_id = $1`, true},
		{"revoked share", `UPDATE federation_shares SET revoked_at = NOW() WHERE peer_id = $1`, false},
		{"expired share", `UPDATE federation_shares SET expires_at = NOW() - INTERVAL '1 minute' WHERE peer_id = $1`, false},
		{"disabled peer", `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, false},
		{"peer not connected", `UPDATE federation_peers SET status = 'pending_outbound' WHERE id = $1`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, pool, peerID, postID, ref := newResolverFixture(t, false)
			seedUnsharedPeer(t, pool, ref)
			resolve := func(tier string) outbox.Result {
				t.Helper()
				got, err := r.Resolve(context.Background(), outbox.Input{
					Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: postID,
					AuthorRef: ref, Visibility: outbox.Visibility(tier),
					Sensitivity: outbox.SensitivityPublic,
				})
				if err != nil {
					t.Fatalf("%s: %v", tier, err)
				}
				return got
			}
			// Warm: the same resolver has already answered for this
			// object, as it has in production once any activity on
			// it was dispatched.
			for _, tier := range []string{"public", "explicit-share"} {
				onlyPeer(t, tier+" (warm-up)", resolve(tier), peerID)
			}
			if tc.mutate != "" {
				if _, err := pool.Exec(context.Background(), tc.mutate, peerID); err != nil {
					t.Fatalf("mutate: %v", err)
				}
			}
			// No restart, no invalidation call: the next resolution
			// must reflect the change.
			for _, tier := range []string{"public", "explicit-share"} {
				if tc.live {
					onlyPeer(t, tier, resolve(tier), peerID)
				} else {
					noRecipients(t, tier, resolve(tier))
				}
			}
		})
	}
}

// --- warm-state coherence (#1233 live finding, rev344) ---------------
//
// Live, a share granted through POST /admin/federation/shares was
// ignored by the next Like on that post, and a share revoked through
// DELETE kept delivering, until studio-a restarted: the resolver kept
// a per-object recipient cache whose invalidation hook nothing called.
// Each test below warms the SAME resolver first (as any earlier
// activity on the object does in production), then changes the share
// or peer through the product path where one exists (shares.Registry
// Insert / Revoke, the service the admin handlers call), then resolves
// again with no restart and no invalidation call.

type shareFixture struct {
	r       *outbox.Resolver
	pool    *pgxpool.Pool
	svc     *shares.Registry
	peer    uuid.UUID // shared-to peer
	other   uuid.UUID // connected peer never shared to
	ref     int64
	post    uuid.UUID // a public post with NO share yet
	actorIn outbox.Input
}

func newShareFixture(t *testing.T) *shareFixture {
	t.Helper()
	r, pool, peerID, _, ref := newResolverFixture(t, false)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := cache.NewRegistry(pool, logger) // the shares service's own registry, as at boot
	t.Cleanup(reg.Stop)
	f := &shareFixture{
		r: r, pool: pool, svc: shares.NewRegistry(pool, logger, reg),
		peer: peerID, other: seedUnsharedPeer(t, pool, ref), ref: ref, post: uuid.New(),
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO posts (id, author_user_ref, title, visibility) VALUES ($1, $2, 'Warm public', 'public')`,
		f.post, ref,
	); err != nil {
		t.Fatalf("seed public post: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_shares WHERE object_id = $1`, f.post)
		_, _ = pool.Exec(c, `DELETE FROM posts WHERE id = $1`, f.post)
	})
	f.actorIn = outbox.Input{
		Verb: visibilityRoutedVerb, TargetKind: "post", TargetID: f.post, AuthorRef: ref,
		Visibility: outbox.Visibility("public"), Sensitivity: outbox.SensitivityPublic,
	}
	return f
}

// activity seeds an activities row for a share's granted/revoked FK.
func (f *shareFixture) activity(t *testing.T, typ string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(),
		`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
		 VALUES ($1, $2, 'https://resolver-test.example/users/alice', $3, '{}'::jsonb) RETURNING id`,
		"https://resolver-test.example/activities/"+randHex(8), typ, f.ref,
	).Scan(&id); err != nil {
		t.Fatalf("seed %s activity: %v", typ, err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM federation_shares WHERE granted_activity_id = $1 OR revoked_activity_id = $1`, id)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM activities WHERE id = $1`, id)
	})
	return id
}

func (f *shareFixture) grant(t *testing.T, expires *time.Time) *shares.Share {
	t.Helper()
	in := shares.InsertInput{
		GrantorUserRef: f.ref, ObjectKind: federation.ShareObjectKindPost, ObjectID: f.post,
		PeerID: f.peer, Scope: federation.ShareScopeView, GrantedActivityID: f.activity(t, "aa:Share"),
	}
	if expires != nil {
		in.ExpiresAt = &pgtype.Timestamptz{Time: *expires, Valid: true}
	}
	s, err := f.svc.Insert(context.Background(), in)
	if err != nil {
		t.Fatalf("grant via shares.Registry.Insert: %v", err)
	}
	return s
}

func (f *shareFixture) resolveWith(t *testing.T, r *outbox.Resolver, tier string) outbox.Result {
	t.Helper()
	in := f.actorIn
	in.Visibility = outbox.Visibility(tier)
	got, err := r.Resolve(context.Background(), in)
	if err != nil {
		t.Fatalf("resolve %s: %v", tier, err)
	}
	for _, rec := range got.Recipients {
		if rec.PeerID == f.other {
			t.Fatalf("%s reached the never-shared peer: %+v", tier, got.Recipients)
		}
	}
	return got
}

func TestResolver_WarmState_GrantIsSeenByTheNextResolve(t *testing.T) {
	f := newShareFixture(t)
	for _, tier := range []string{"public", "explicit-share"} {
		noRecipients(t, tier+" before grant (warms)", f.resolveWith(t, f.r, tier))
	}
	f.grant(t, nil)
	for _, tier := range []string{"public", "explicit-share"} {
		onlyPeer(t, tier+" after grant, same resolver", f.resolveWith(t, f.r, tier), f.peer)
	}
}

func TestResolver_WarmState_RevokeStopsTheNextResolve(t *testing.T) {
	f := newShareFixture(t)
	s := f.grant(t, nil)
	for _, tier := range []string{"public", "explicit-share"} {
		onlyPeer(t, tier+" before revoke (warms)", f.resolveWith(t, f.r, tier), f.peer)
	}
	if _, err := f.svc.Revoke(context.Background(), s.ID, f.activity(t, "aa:Unshare")); err != nil {
		t.Fatalf("revoke via shares.Registry.Revoke: %v", err)
	}
	for _, tier := range []string{"public", "explicit-share"} {
		noRecipients(t, tier+" after revoke, same resolver", f.resolveWith(t, f.r, tier))
	}
}

func TestResolver_WarmState_NaturalExpiryStopsTheNextResolve(t *testing.T) {
	// Expiry writes nothing: there is no event any cache could hook.
	f := newShareFixture(t)
	var dbNow time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT NOW()`).Scan(&dbNow); err != nil {
		t.Fatal(err)
	}
	expires := dbNow.Add(1500 * time.Millisecond)
	f.grant(t, &expires)
	onlyPeer(t, "public before expiry (warms)", f.resolveWith(t, f.r, "public"), f.peer)
	time.Sleep(2500 * time.Millisecond) // past expires_at (1.5s after the DB's NOW())
	for _, tier := range []string{"public", "explicit-share"} {
		noRecipients(t, tier+" after expires_at passed, same resolver", f.resolveWith(t, f.r, tier))
	}
}

func TestResolver_WarmState_PeerDisabledOrDisconnectedStopsTheNextResolve(t *testing.T) {
	for _, tc := range []struct{ name, off, on string }{
		{"disabled", `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, `UPDATE federation_peers SET enabled = TRUE WHERE id = $1`},
		{"not connected", `UPDATE federation_peers SET status = 'pending_outbound' WHERE id = $1`, `UPDATE federation_peers SET status = 'connected' WHERE id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newShareFixture(t)
			f.grant(t, nil)
			onlyPeer(t, "before (warms)", f.resolveWith(t, f.r, "public"), f.peer)
			if _, err := f.pool.Exec(context.Background(), tc.off, f.peer); err != nil {
				t.Fatal(err)
			}
			noRecipients(t, "peer "+tc.name, f.resolveWith(t, f.r, "public"))
			if _, err := f.pool.Exec(context.Background(), tc.on, f.peer); err != nil {
				t.Fatal(err)
			}
			onlyPeer(t, "peer restored", f.resolveWith(t, f.r, "public"), f.peer)
		})
	}
}

func TestResolver_TwoProcesses_AgreeOnGrantAndRevokeWithoutRestart(t *testing.T) {
	// Two resolvers with their own cache registries stand in for two
	// app processes (or replicas) behind one database.
	f := newShareFixture(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg2 := cache.NewRegistry(f.pool, logger)
	t.Cleanup(reg2.Stop)
	r2 := outbox.NewResolver(f.pool, reg2, func(context.Context) bool { return false })
	for _, r := range []*outbox.Resolver{f.r, r2} {
		noRecipients(t, "before grant (warms)", f.resolveWith(t, r, "public"))
	}
	s := f.grant(t, nil)
	for i, r := range []*outbox.Resolver{f.r, r2} {
		onlyPeer(t, "after grant, process "+strconv.Itoa(i+1), f.resolveWith(t, r, "public"), f.peer)
	}
	if _, err := f.svc.Revoke(context.Background(), s.ID, f.activity(t, "aa:Unshare")); err != nil {
		t.Fatal(err)
	}
	for i, r := range []*outbox.Resolver{f.r, r2} {
		noRecipients(t, "after revoke, process "+strconv.Itoa(i+1), f.resolveWith(t, r, "public"))
	}
}

// A comment Create on another instance's object goes, unbound, to every
// enabled and connected peer of the target's origin (#1604, unchanged).
// Bound by its emitter to a peer (target_peer_id: a comment on a received
// post is bound to the peer that sent the post, #1608) it goes to exactly
// that peer, and to nobody when that peer is unknown, disabled, not
// connected or of another origin: never to another peer of the same
// origin. A bound comment also needs a live grant received from exactly
// that peer covering the commenter on the post at comment scope (#1608):
// a view grant, or a comment grant from another peer of the same origin,
// queues nothing (no_received_grant).
func TestResolver_CommentRecipient_BoundPeerOrOrigin(t *testing.T) {
	r, pool, _, _, ref := newResolverFixture(t, false)
	withReceivedGrants(r, pool)
	ctx := context.Background()
	host := "https://comments-" + randHex(4) + ".example"
	seed := func(instanceURL string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
			    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
			 VALUES ($1, 'Comment Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2)
			 RETURNING id`, instanceURL, ref).Scan(&id); err != nil {
			t.Fatalf("seed peer %s: %v", instanceURL, err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
		return id
	}
	first := seed(host)
	second := seed(host + "/") // another row of the same origin
	elsewhere := seed("https://elsewhere-" + randHex(4) + ".example")
	author := host + "/users/alice"
	commenter := localActorURI(t, pool, ref)
	post := host + "/posts/" + uuid.NewString()
	// grant records a live, peer-wide grant received from peer for
	// object at scope, as an applied aa:Share would (#1571).
	grant := func(peer uuid.UUID, object, scope string) {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
			 VALUES ($1, $2, $3, 'post', $4, $5, 'live') RETURNING id`,
			peer, object+"#grant-"+randHex(6), object+"#owner-"+randHex(6), object, scope).Scan(&id); err != nil {
			t.Fatalf("seed %s grant: %v", scope, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE id = $1`, id)
		})
	}
	grant(first, post, "comment")
	grant(second, post, "comment")
	resolveOn := func(target string, bound uuid.UUID) outbox.Result {
		t.Helper()
		got, err := r.Resolve(ctx, outbox.Input{
			Verb: string(federation.ActivityCreate), TargetKind: "comment",
			TargetURI: target, TargetPeerID: bound, RecipientActor: author,
			AuthorRef: ref, AuthorURI: commenter,
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	resolve := func(bound uuid.UUID) outbox.Result { t.Helper(); return resolveOn(post, bound) }
	noGrant := func(label string, got outbox.Result) {
		t.Helper()
		if got.Skipped != outbox.SkippedNoReceivedGrant || len(got.Recipients) != 0 {
			t.Fatalf("%s: skipped=%q recipients=%+v, want no_received_grant with none", label, got.Skipped, got.Recipients)
		}
	}
	peers := func(got outbox.Result) []uuid.UUID {
		var out []uuid.UUID
		for _, rec := range got.Recipients {
			if rec.TargetUserURL != author {
				t.Fatalf("recipient %v target user %q, want %q", rec.PeerID, rec.TargetUserURL, author)
			}
			out = append(out, rec.PeerID)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
		return out
	}
	both := []uuid.UUID{first, second}
	sort.Slice(both, func(i, j int) bool { return both[i].String() < both[j].String() })

	if got := peers(resolve(uuid.UUID{})); !slices.Equal(got, both) {
		t.Fatalf("unbound: %v, want both peers of the origin %v", got, both)
	}
	onlyPeer(t, "bound to the first", resolve(first), first)
	onlyPeer(t, "bound to the second", resolve(second), second)
	peers(resolve(first))
	noRecipients(t, "bound to a peer of another origin", resolve(elsewhere))
	noRecipients(t, "bound to an unknown peer", resolve(uuid.New()))
	viewOnly := host + "/posts/" + uuid.NewString()
	grant(first, viewOnly, "view")
	noGrant("bound, under a view grant only", resolveOn(viewOnly, first))
	otherPeers := host + "/posts/" + uuid.NewString()
	grant(second, otherPeers, "comment")
	noGrant("bound to the first, under a comment grant from the second only", resolveOn(otherPeers, first))
	onlyPeer(t, "bound to the second, under its own comment grant", resolveOn(otherPeers, second), second)

	if _, err := pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	noRecipients(t, "bound to a disabled peer", resolve(first))
	if got := peers(resolve(uuid.UUID{})); !slices.Equal(got, []uuid.UUID{second}) {
		t.Fatalf("unbound with the first disabled: %v, want only %v", got, second)
	}
	if _, err := pool.Exec(ctx, `UPDATE federation_peers SET enabled = TRUE, status = 'pending_outbound' WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	noRecipients(t, "bound to a peer that is not connected", resolve(first))
}

// An edit (Update) of a comment bound to a peer (#1608: the edit of a
// comment on a received post carries its Create's target_peer_id and
// target_uri) is rechecked like the Create when it is resolved: the bound
// peer enabled, connected and the target's origin, and a live grant from it
// covering the editor at comment scope. It then goes only where its Create
// went (the Create's own delivery rows, each with its target user and tier),
// and only on the bound peer: a delivery row of that Create to another peer
// is never followed. Without the grant (a view grant only, or ended) nothing
// is queued (no_received_grant); a disabled peer queues nothing. An Update
// of a comment with no bound peer (every edit before this one) still goes to
// all its Create's recipients, unchanged.
func TestResolver_BoundCommentEdit_RecheckedThenPriorRecipientsOnTheBoundPeer(t *testing.T) {
	r, pool, _, _, ref := newResolverFixture(t, false)
	withReceivedGrants(r, pool)
	ctx := context.Background()
	host := "https://edits-" + randHex(4) + ".example"
	seed := func(instanceURL, enc string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
			    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
			 VALUES ($1, 'Edit Peer', '', 'connected', $2, TRUE, 'connected', $3)
			 RETURNING id`, instanceURL, enc, ref).Scan(&id); err != nil {
			t.Fatalf("seed peer %s: %v", instanceURL, err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
		return id
	}
	bound := seed(host, "e2e-encrypted")
	sibling := seed(host+"/", "plaintext") // another row of the same origin
	author := host + "/users/alice"
	editor := localActorURI(t, pool, ref)
	post := host + "/posts/" + uuid.NewString()
	grant := func(scope string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
			 VALUES ($1, $2, $3, 'post', $4, $5, 'live') RETURNING id`,
			bound, post+"#grant-"+randHex(6), post+"#owner-"+randHex(6), post, scope).Scan(&id); err != nil {
			t.Fatalf("seed %s grant: %v", scope, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE id = $1`, id)
		})
		return id
	}
	// The Create, as CreateReceivedPostComment records it, with its delivery
	// rows: one to the bound peer, sealed to the post's author at the
	// restricted tier, and one to the sibling peer (a row the resolver never
	// queues for a bound comment, seeded to show it is not followed).
	create := dispatcherTestBase + "/activities/" + randHex(8)
	var createID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, object_uri, object_kind, object_local_id, to_uris, payload)
		 VALUES ($1, 'Create', $2, $3, $4, 'comment', $5, jsonb_build_array($6::text),
		         jsonb_build_object('object_type', 'Note', 'content', 'A comment.', 'target_uri', $7::text, 'target_peer_id', $8::text))
		 RETURNING id`, create, editor, ref, dispatcherTestBase+"/comments/"+randHex(8), uuid.NewString(), author, post, bound.String(),
	).Scan(&createID); err != nil {
		t.Fatalf("seed the Create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM activities WHERE id = $1`, createID) })
	for _, row := range []struct {
		peer             uuid.UUID
		target, sens, st string
	}{{bound, author, "restricted", "sent"}, {sibling, "", "public", "sent"}} {
		var target *string
		if row.target != "" {
			target = &row.target
		}
		if _, err := pool.Exec(ctx, `INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, sensitivity, status)
			 VALUES ($1, $2, $3, $4, $5)`, createID, row.peer, target, row.sens, row.st); err != nil {
			t.Fatalf("seed the Create's delivery row: %v", err)
		}
	}
	resolve := func(bindTo uuid.UUID) outbox.Result {
		t.Helper()
		got, err := r.Resolve(ctx, outbox.Input{
			Verb: string(federation.ActivityUpdate), TargetKind: "comment",
			TargetURI: post, TargetPeerID: bindTo, RecipientActor: author,
			PriorActivityURI: create, PriorType: string(federation.ActivityCreate),
			AuthorRef: ref, AuthorURI: editor,
			Visibility: outbox.Visibility("public"), Sensitivity: outbox.SensitivityPublic,
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	noGrant := func(label string, got outbox.Result) {
		t.Helper()
		if got.Skipped != outbox.SkippedNoReceivedGrant || len(got.Recipients) != 0 {
			t.Fatalf("%s: skipped=%q recipients=%+v, want no_received_grant with none", label, got.Skipped, got.Recipients)
		}
	}

	noGrant("no grant at all", resolve(bound))
	view := grant("view")
	noGrant("a view grant only", resolve(bound))
	if _, err := pool.Exec(ctx, `DELETE FROM federation_inbound_grants WHERE id = $1`, view); err != nil {
		t.Fatal(err)
	}
	comment := grant("comment")
	got := resolve(bound)
	if got.Skipped != "" || len(got.Recipients) != 1 {
		t.Fatalf("under a comment grant: %+v, want exactly the bound peer", got)
	}
	rec := got.Recipients[0]
	if rec.PeerID != bound || rec.TargetUserURL != author || rec.EncryptionTier != "e2e-encrypted" || rec.Sensitivity != outbox.SensitivityRestricted {
		t.Fatalf("the recipient %+v; want the Create's row on %v, sealed to %s, e2e-encrypted, restricted", rec, bound, author)
	}
	// Unbound (an edit before #1608): every one of its Create's recipients, as before.
	var unbound []uuid.UUID
	for _, x := range resolve(uuid.UUID{}).Recipients {
		unbound = append(unbound, x.PeerID)
	}
	want := []uuid.UUID{bound, sibling}
	sort.Slice(unbound, func(i, j int) bool { return unbound[i].String() < unbound[j].String() })
	sort.Slice(want, func(i, j int) bool { return want[i].String() < want[j].String() })
	if !slices.Equal(unbound, want) {
		t.Fatalf("an unbound edit: %v, want the Create's recipients %v", unbound, want)
	}

	if _, err := pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE id = $1`, comment); err != nil {
		t.Fatal(err)
	}
	noGrant("after the grant ended", resolve(bound))
	if _, err := pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'live', end_reason = NULL, ended_at = NULL WHERE id = $1`, comment); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, bound); err != nil {
		t.Fatal(err)
	}
	noRecipients(t, "the bound peer disabled", resolve(bound))
}

// Dispatch of the edit of a comment on a received post (#1608): an edit
// accepted under a live comment grant whose grant then ends before the
// dispatcher resolves it queues no delivery row (no_received_grant), while
// an edit resolved under the live grant is queued exactly to the Create's
// own recipient. A retraction (Delete) of the same comment after the grant
// ended still goes to that recipient: it needs no grant, as before.
func TestDispatcher_ReceivedPostCommentEdit_GrantLossBeforeDispatchQueuesNothing(t *testing.T) {
	f := newShareFixture(t)
	ctx := context.Background()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	var marker uuid.UUID
	if err := f.pool.QueryRow(ctx,
		`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
		 VALUES ($1, 'Update', 'https://outbox-test.example/users/alice', $2, '{}'::jsonb) RETURNING id`,
		"https://outbox-test.example/activities/marker-"+randHex(8), f.ref,
	).Scan(&marker); err != nil {
		t.Fatalf("seed marker: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE federation_dispatch_state SET last_dispatched_activity_id = $1 WHERE id = 1`, marker); err != nil {
		t.Fatalf("park cursor: %v", err)
	}
	reg := cache.NewRegistry(f.pool, lg)
	t.Cleanup(reg.Stop)
	r := outbox.NewResolver(f.pool, reg, func(context.Context) bool { return true })
	withReceivedGrants(r, f.pool)
	spy := &auditSpy{}
	d := outbox.NewDispatcher(outbox.DispatcherConfig{TickInterval: time.Hour, BatchSize: 100}, f.pool, r, lg)
	d.SetSensitivityLookup(fixedSensitivity(outbox.SensitivityPublic))
	d.SetSkippedAudit(spy.record)

	var peerURL string
	if err := f.pool.QueryRow(ctx, `SELECT instance_url FROM federation_peers WHERE id = $1`, f.peer).Scan(&peerURL); err != nil {
		t.Fatal(err)
	}
	target := peerURL + "/posts/" + uuid.NewString()
	author := peerURL + "/users/owner-" + randHex(4)
	actor := localActorURI(t, f.pool, f.ref)
	commentObject := dispatcherTestBase + "/comments/" + randHex(8)
	commentID := uuid.NewString()
	create := dispatcherTestBase + "/activities/" + randHex(8)
	var grantID uuid.UUID
	if err := f.pool.QueryRow(ctx,
		`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'post', $4, 'comment', 'live') RETURNING id`,
		f.peer, target+"#grant-"+randHex(6), target+"#owner-"+randHex(6), target).Scan(&grantID); err != nil {
		t.Fatalf("seed grant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE id = $1`, grantID)
	})
	// record records an activity of the comment as the received-post
	// handlers record it: the Create, an edit (Update, with the internal
	// peer and post) or a retraction (Delete, which carries neither).
	record := func(typ string, payload string) uuid.UUID {
		t.Helper()
		uri := create
		if typ != "Create" {
			uri = dispatcherTestBase + "/activities/" + randHex(8)
		}
		var id uuid.UUID
		if err := f.pool.QueryRow(ctx,
			`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, object_uri, object_kind, object_local_id, to_uris, payload)
			 VALUES ($1, $2, $3, $4, $5, 'comment', $6, jsonb_build_array($7::text), $8::jsonb) RETURNING id`,
			uri, typ, actor, f.ref, commentObject, commentID, author, payload).Scan(&id); err != nil {
			t.Fatalf("seed %s: %v", typ, err)
		}
		return id
	}
	bound := `"target_uri": "` + target + `", "target_peer_id": "` + f.peer.String() + `"`
	rowsTo := func(activity uuid.UUID) []string {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT peer_id::text || ' ' || COALESCE(target_user_url, '') FROM federation_outbox WHERE activity_id = $1`, activity)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	drain := func(label string) {
		t.Helper()
		for i := 0; i < 10; i++ {
			if p, _, _ := d.RunOnce(ctx); p == 0 {
				return
			}
		}
		t.Fatalf("%s: dispatcher did not drain", label)
	}
	one := f.peer.String() + " " + author
	queued := func(label string, activity uuid.UUID) {
		t.Helper()
		if got := rowsTo(activity); len(got) != 1 || got[0] != one {
			t.Fatalf("%s: outbox rows %v, want exactly [%s]", label, got, one)
		}
	}

	c := record("Create", `{"object_type": "Note", "content": "A comment.", `+bound+`}`)
	drain("the Create")
	queued("the Create", c)
	e1 := record("Update", `{"object_type": "Note", "content": "Edited.", "create_activity_uri": "`+create+`", `+bound+`}`)
	drain("the first edit")
	queued("the first edit (the grant live)", e1)

	// Accepted while the grant was live, then the grant ends before the
	// dispatcher resolves it: nothing is queued.
	e2 := record("Update", `{"object_type": "Note", "content": "Edited again.", "create_activity_uri": "`+create+`", `+bound+`}`)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE id = $1`, grantID); err != nil {
		t.Fatal(err)
	}
	drain("the second edit")
	if got := rowsTo(e2); len(got) != 0 {
		t.Fatalf("the second edit after the grant ended: outbox rows %v, want none", got)
	}
	if e := spy.findByActivityID(e2.String()); e == nil || e.reason != string(outbox.SkippedNoReceivedGrant) {
		t.Fatalf("the second edit: skip audit %+v, want %s", e, outbox.SkippedNoReceivedGrant)
	}
	del := record("Delete", `{"object_type": "Note", "create_activity_uri": "`+create+`"}`)
	drain("the retraction")
	queued("the retraction after the grant ended (needs no grant)", del)
}

// A Like of a received asset (#1608: object kind asset, bound by its
// emitter to the record's peer) goes to that peer only under a direct
// asset grant of exactly that URI from that peer covering the liker, and
// only to a canonical actor of that peer's origin (the record's verified
// announcing actor, its `to`). A collection grant whose recorded
// membership lists the asset, or a grant of another kind with the same
// URI, does not substitute, and an invalid or other-origin recipient
// queues nothing, never a peer-wide delivery. A post's Like is decided as
// before under the same grants: the collection membership and the
// same-URI grant still cover it, and its recipient rule is unchanged.
func TestResolver_LikeRecipient_ReceivedAssetNeedsADirectAssetGrant(t *testing.T) {
	r, pool, _, _, ref := newResolverFixture(t, false)
	withReceivedGrants(r, pool)
	ctx := context.Background()
	host := "https://asset-likes-" + randHex(4) + ".example"
	seedPeer := func(instanceURL string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
			    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
			 VALUES ($1, 'Asset Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2)
			 RETURNING id`, instanceURL, ref).Scan(&id); err != nil {
			t.Fatalf("seed peer %s: %v", instanceURL, err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
		return id
	}
	peerA := seedPeer(host)
	peerB := seedPeer(host + "/") // another row of the same origin
	owner := host + "/users/alice"
	liker := localActorURI(t, pool, ref)
	asset := host + "/assets/" + uuid.NewString()
	collection := host + "/collections/" + uuid.NewString()
	// grant records a live, peer-wide view grant from peer of object, of kind.
	grant := func(peer uuid.UUID, kind, object string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
			 VALUES ($1, $2, $3, $4, $5, 'view', 'live') RETURNING id`,
			peer, object+"#grant-"+randHex(6), owner, kind, object).Scan(&id); err != nil {
			t.Fatalf("seed %s grant: %v", kind, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE id = $1`, id)
		})
		return id
	}
	resolve := func(kind, recipient string, bound uuid.UUID) outbox.Result {
		t.Helper()
		got, err := r.Resolve(ctx, outbox.Input{
			Verb: string(federation.ActivityLike), TargetKind: kind,
			TargetURI: asset, TargetPeerID: bound, RecipientActor: recipient,
			AuthorRef: ref, AuthorURI: liker,
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	skipped := func(label string, got outbox.Result, want outbox.SkippedReason) {
		t.Helper()
		if got.Skipped != want || len(got.Recipients) != 0 {
			t.Fatalf("%s: skipped=%q recipients=%+v, want %q with none", label, got.Skipped, got.Recipients, want)
		}
	}
	only := func(label string, got outbox.Result, peer uuid.UUID, target string) {
		t.Helper()
		if got.Skipped != "" || len(got.Recipients) != 1 || got.Recipients[0].PeerID != peer || got.Recipients[0].TargetUserURL != target {
			t.Fatalf("%s: skipped=%q recipients=%+v, want only peer %s to %q", label, got.Skipped, got.Recipients, peer, target)
		}
	}

	skipped("asset, no grant", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)

	// A collection grant whose recorded membership lists the asset.
	grant(peerA, "collection", collection)
	if _, err := pool.Exec(ctx, `INSERT INTO federation_inbound_memberships (peer_id, container_uri, member_uri) VALUES ($1, $2, $3)`,
		peerA, collection, asset); err != nil {
		t.Fatal(err)
	}
	skipped("asset, collection membership only", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
	only("post kind, collection membership (unchanged)", resolve("post", owner, peerA), peerA, owner)

	// A grant of another kind naming the same URI.
	post := grant(peerA, "post", asset)
	skipped("asset, a post grant of the same URI", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
	only("post kind, its own grant (unchanged)", resolve("post", owner, peerA), peerA, owner)
	if _, err := pool.Exec(ctx, `DELETE FROM federation_inbound_grants WHERE id = $1`, post); err != nil {
		t.Fatal(err)
	}

	// The direct asset grant.
	direct := grant(peerA, "asset", asset)
	only("asset, direct asset grant", resolve("asset", owner, peerA), peerA, owner)
	// The asset queue and the receiver's recording use one recipient rule
	// (receivedassets.RecipientOK): the queue addresses exactly the actors
	// recording accepts, and nobody else.
	for _, actor := range []string{owner, host + "/users/bob", host + "/users/alice/", host + "/actors/alice",
		host + "/users/alice?x=1", host + "/users/alice#key", host + "/users", "http://" + strings.TrimPrefix(host, "https://") + "/users/alice",
		"https://elsewhere-" + randHex(4) + ".example/users/alice", ""} {
		got := resolve("asset", actor, peerA)
		if receivedassets.RecipientOK(actor, host) {
			only("asset, a recipient recording accepts: "+actor, got, peerA, actor)
		} else {
			skipped("asset, a recipient recording refuses: "+actor, got, outbox.SkippedRecipientSetEmpty)
		}
	}
	skipped("asset, bound to another peer of the same origin", resolve("asset", owner, peerB), outbox.SkippedNoReceivedGrant)
	skipped("asset, recipient of another origin", resolve("asset", "https://elsewhere-"+randHex(4)+".example/users/alice", peerA), outbox.SkippedRecipientSetEmpty)
	skipped("asset, recipient not a canonical actor", resolve("asset", host+"/assets/"+uuid.NewString(), peerA), outbox.SkippedRecipientSetEmpty)
	skipped("asset, no recipient", resolve("asset", "", peerA), outbox.SkippedRecipientSetEmpty)
	only("post kind, recipient of another origin (unchanged: peer-wide)", resolve("post", "https://elsewhere-"+randHex(4)+".example/users/alice", peerA), peerA, "")

	// The direct grant ended: nothing again.
	if _, err := pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE id = $1`, direct); err != nil {
		t.Fatal(err)
	}
	skipped("asset, the direct grant ended", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
}

// A comment Create on a received asset (#1608: TargetObjectKind "asset",
// the local key its emitter records) is addressed only to its bound peer,
// under a live direct asset grant of exactly that URI from that peer that
// covers the commenter at comment scope or above, and only to a canonical
// actor of that peer's origin (the record's announcing actor, its `to`;
// receivedassets.RecipientOK). A view grant, a collection grant whose
// membership lists the asset, a grant of another kind with the same URI or
// a grant from another peer of the same origin does not substitute; an
// asset comment without a bound peer, or with another kind named, goes to
// nobody (never to the origin match). The same comment without the asset
// kind (a comment on a post) is decided as before.
func TestResolver_CommentRecipient_ReceivedAssetNeedsADirectAssetGrantAtCommentScope(t *testing.T) {
	r, pool, _, _, ref := newResolverFixture(t, false)
	withReceivedGrants(r, pool)
	ctx := context.Background()
	host := "https://asset-comments-" + randHex(4) + ".example"
	seedPeer := func(instanceURL string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
			    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
			 VALUES ($1, 'Asset Comment Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2)
			 RETURNING id`, instanceURL, ref).Scan(&id); err != nil {
			t.Fatalf("seed peer %s: %v", instanceURL, err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
		return id
	}
	peerA := seedPeer(host)
	peerB := seedPeer(host + "/") // another row of the same origin
	owner := host + "/users/alice"
	commenter := localActorURI(t, pool, ref)
	asset := host + "/assets/" + uuid.NewString()
	collection := host + "/collections/" + uuid.NewString()
	// grant records a live, peer-wide grant from peer of object, of kind, at scope.
	grant := func(peer uuid.UUID, kind, object, scope string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
			 VALUES ($1, $2, $3, $4, $5, $6, 'live') RETURNING id`,
			peer, object+"#grant-"+randHex(6), owner, kind, object, scope).Scan(&id); err != nil {
			t.Fatalf("seed %s %s grant: %v", kind, scope, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE id = $1`, id)
		})
		return id
	}
	end := func(id uuid.UUID) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	resolve := func(kind, recipient string, bound uuid.UUID) outbox.Result {
		t.Helper()
		got, err := r.Resolve(ctx, outbox.Input{
			Verb: string(federation.ActivityCreate), TargetKind: "comment", TargetObjectKind: kind,
			TargetURI: asset, TargetPeerID: bound, RecipientActor: recipient,
			AuthorRef: ref, AuthorURI: commenter,
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	skipped := func(label string, got outbox.Result, want outbox.SkippedReason) {
		t.Helper()
		if got.Skipped != want || len(got.Recipients) != 0 {
			t.Fatalf("%s: skipped=%q recipients=%+v, want %q with none", label, got.Skipped, got.Recipients, want)
		}
	}
	only := func(label string, got outbox.Result, peer uuid.UUID, target string) {
		t.Helper()
		if got.Skipped != "" || len(got.Recipients) != 1 || got.Recipients[0].PeerID != peer || got.Recipients[0].TargetUserURL != target {
			t.Fatalf("%s: skipped=%q recipients=%+v, want only peer %s to %q", label, got.Skipped, got.Recipients, peer, target)
		}
	}

	skipped("asset comment, no grant", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)

	// A collection grant at comment scope whose recorded membership lists the asset.
	coll := grant(peerA, "collection", collection, "comment")
	if _, err := pool.Exec(ctx, `INSERT INTO federation_inbound_memberships (peer_id, container_uri, member_uri) VALUES ($1, $2, $3)`,
		peerA, collection, asset); err != nil {
		t.Fatal(err)
	}
	skipped("asset comment, collection membership only", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
	only("comment without the asset kind, collection membership (unchanged)", resolve("", owner, peerA), peerA, owner)
	end(coll)

	// A grant of another kind naming the same URI, at comment scope.
	post := grant(peerA, "post", asset, "comment")
	skipped("asset comment, a post grant of the same URI", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
	only("comment without the asset kind, its post grant (unchanged)", resolve("", owner, peerA), peerA, owner)
	end(post)

	// A direct asset grant at view scope only.
	view := grant(peerA, "asset", asset, "view")
	skipped("asset comment, a direct view grant only", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
	end(view)

	// The direct asset grant at comment scope.
	direct := grant(peerA, "asset", asset, "comment")
	only("asset comment, direct asset grant at comment scope", resolve("asset", owner, peerA), peerA, owner)
	for _, actor := range []string{owner, host + "/users/bob", host + "/users/alice/", host + "/actors/alice",
		host + "/users/alice?x=1", host + "/users/alice#key", host + "/users",
		"https://elsewhere-" + randHex(4) + ".example/users/alice", host + "/assets/" + uuid.NewString(), ""} {
		got := resolve("asset", actor, peerA)
		if receivedassets.RecipientOK(actor, host) {
			only("asset comment, a recipient recording accepts: "+actor, got, peerA, actor)
		} else {
			skipped("asset comment, a recipient recording refuses: "+actor, got, outbox.SkippedRecipientSetEmpty)
		}
	}
	skipped("asset comment, bound to another peer of the same origin", resolve("asset", owner, peerB), outbox.SkippedNoReceivedGrant)
	skipped("asset comment without a bound peer (no origin fallback)", resolve("asset", owner, uuid.UUID{}), outbox.SkippedRecipientSetEmpty)
	skipped("a comment naming another kind", resolve("collection", owner, peerA), outbox.SkippedRecipientSetEmpty)

	if _, err := pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, peerA); err != nil {
		t.Fatal(err)
	}
	skipped("asset comment, bound to a disabled peer", resolve("asset", owner, peerA), outbox.SkippedRecipientSetEmpty)
	if _, err := pool.Exec(ctx, `UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, peerA); err != nil {
		t.Fatal(err)
	}
	only("asset comment, the peer enabled again", resolve("asset", owner, peerA), peerA, owner)
	end(direct)
	skipped("asset comment, the direct grant ended", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
}

// An edit (Update) of a comment on a received asset (#1608: it carries its
// Create's target_peer_id, target_uri and the asset kind) is rechecked like
// the asset comment's Create when it is resolved: the bound peer usable and
// the target's origin, a canonical recipient, and a live direct asset grant
// of exactly the target from that peer covering the editor at comment scope;
// a post grant of the same URI, a collection grant listing it or a view
// grant does not authorise it. It then goes only where its Create went, on
// the bound peer (the Create's row, with its target user and tier), never
// to the sibling row. The same Update without the kind keeps the post edit
// rule, and an Update naming the kind with no bound peer goes to nobody.
func TestResolver_BoundCommentEdit_ReceivedAssetNeedsADirectAssetGrant(t *testing.T) {
	r, pool, _, _, ref := newResolverFixture(t, false)
	withReceivedGrants(r, pool)
	ctx := context.Background()
	host := "https://asset-edits-" + randHex(4) + ".example"
	seed := func(instanceURL, enc string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
			    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
			 VALUES ($1, 'Asset Edit Peer', '', 'connected', $2, TRUE, 'connected', $3)
			 RETURNING id`, instanceURL, enc, ref).Scan(&id); err != nil {
			t.Fatalf("seed peer %s: %v", instanceURL, err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
		return id
	}
	bound := seed(host, "e2e-encrypted")
	sibling := seed(host+"/", "plaintext")
	owner := host + "/users/alice"
	editor := localActorURI(t, pool, ref)
	asset := host + "/assets/" + uuid.NewString()
	collection := host + "/collections/" + uuid.NewString()
	grant := func(kind, object, scope string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
			 VALUES ($1, $2, $3, $4, $5, $6, 'live') RETURNING id`,
			bound, object+"#grant-"+randHex(6), owner, kind, object, scope).Scan(&id); err != nil {
			t.Fatalf("seed %s %s grant: %v", kind, scope, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE id = $1`, id)
		})
		return id
	}
	end := func(id uuid.UUID) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	// The Create, as CreateReceivedAssetComment records it, with a delivery
	// row to the bound peer (sealed to the owner, restricted) and one to the
	// sibling (never followed for a bound edit).
	create := dispatcherTestBase + "/activities/" + randHex(8)
	var createID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, object_uri, object_kind, object_local_id, to_uris, payload)
		 VALUES ($1, 'Create', $2, $3, $4, 'comment', $5, jsonb_build_array($6::text),
		         jsonb_build_object('object_type', 'Note', 'content', 'A comment.', 'target_uri', $7::text, 'target_peer_id', $8::text,
		             'target_object_kind', 'asset', 'target_received_asset_id', $9::text))
		 RETURNING id`, create, editor, ref, dispatcherTestBase+"/comments/"+randHex(8), uuid.NewString(), owner, asset, bound.String(), uuid.NewString(),
	).Scan(&createID); err != nil {
		t.Fatalf("seed the Create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM activities WHERE id = $1`, createID) })
	for _, row := range []struct {
		peer         uuid.UUID
		target, sens string
	}{{bound, owner, "restricted"}, {sibling, "", "public"}} {
		var target *string
		if row.target != "" {
			target = &row.target
		}
		if _, err := pool.Exec(ctx, `INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, sensitivity, status)
			 VALUES ($1, $2, $3, $4, 'sent')`, createID, row.peer, target, row.sens); err != nil {
			t.Fatalf("seed the Create's delivery row: %v", err)
		}
	}
	resolve := func(kind, recipient string, bindTo uuid.UUID) outbox.Result {
		t.Helper()
		got, err := r.Resolve(ctx, outbox.Input{
			Verb: string(federation.ActivityUpdate), TargetKind: "comment", TargetObjectKind: kind,
			TargetURI: asset, TargetPeerID: bindTo, RecipientActor: recipient,
			PriorActivityURI: create, PriorType: string(federation.ActivityCreate),
			AuthorRef: ref, AuthorURI: editor,
			Visibility: outbox.Visibility("public"), Sensitivity: outbox.SensitivityPublic,
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	skipped := func(label string, got outbox.Result, want outbox.SkippedReason) {
		t.Helper()
		if got.Skipped != want || len(got.Recipients) != 0 {
			t.Fatalf("%s: skipped=%q recipients=%+v, want %q with none", label, got.Skipped, got.Recipients, want)
		}
	}
	onlyBound := func(label string, got outbox.Result) {
		t.Helper()
		if got.Skipped != "" || len(got.Recipients) != 1 {
			t.Fatalf("%s: %+v, want exactly the bound peer", label, got)
		}
		rec := got.Recipients[0]
		if rec.PeerID != bound || rec.TargetUserURL != owner || rec.EncryptionTier != "e2e-encrypted" || rec.Sensitivity != outbox.SensitivityRestricted {
			t.Fatalf("%s: the recipient %+v; want the Create's row on %v, sealed to %s, e2e-encrypted, restricted", label, rec, bound, owner)
		}
	}

	skipped("no grant", resolve("asset", owner, bound), outbox.SkippedNoReceivedGrant)
	post := grant("post", asset, "comment")
	skipped("a post grant of the same URI", resolve("asset", owner, bound), outbox.SkippedNoReceivedGrant)
	onlyBound("without the kind, the post edit rule (unchanged)", resolve("", owner, bound))
	end(post)
	coll := grant("collection", collection, "comment")
	if _, err := pool.Exec(ctx, `INSERT INTO federation_inbound_memberships (peer_id, container_uri, member_uri) VALUES ($1, $2, $3)`,
		bound, collection, asset); err != nil {
		t.Fatal(err)
	}
	skipped("a collection grant listing the asset", resolve("asset", owner, bound), outbox.SkippedNoReceivedGrant)
	end(coll)
	view := grant("asset", asset, "view")
	skipped("a direct view grant only", resolve("asset", owner, bound), outbox.SkippedNoReceivedGrant)
	end(view)

	direct := grant("asset", asset, "comment")
	onlyBound("a direct asset grant at comment scope", resolve("asset", owner, bound))
	skipped("a recipient that is not a canonical actor", resolve("asset", host+"/actors/alice", bound), outbox.SkippedRecipientSetEmpty)
	skipped("the kind with no bound peer", resolve("asset", owner, uuid.UUID{}), outbox.SkippedRecipientSetEmpty)
	skipped("bound to the sibling (no grant from it)", resolve("asset", owner, sibling), outbox.SkippedNoReceivedGrant)
	end(direct)
	skipped("after the direct grant ended", resolve("asset", owner, bound), outbox.SkippedNoReceivedGrant)
}

// The edit of a comment on a received asset goes only to the Create's own
// delivery row on the bound peer addressed to exactly its recorded canonical
// recipient (the edit's RecipientActor), keeping that row's tier: a row of
// the same Create on the same peer to another canonical actor, or a legacy
// row with no target user, is never followed, and a Create with only such
// rows has no route for the edit even under the correct direct asset grant.
// The edit of a comment on a received post (no kind) keeps every row of its
// Create on the bound peer, as before.
func TestResolver_BoundCommentEdit_ReceivedAssetExactPriorRecipientOnly(t *testing.T) {
	r, pool, _, _, ref := newResolverFixture(t, false)
	withReceivedGrants(r, pool)
	ctx := context.Background()
	host := "https://asset-edit-rows-" + randHex(4) + ".example"
	var bound uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Asset Edit Rows Peer', '', 'connected', 'e2e-encrypted', TRUE, 'connected', $2)
		 RETURNING id`, host, ref).Scan(&bound); err != nil {
		t.Fatalf("seed peer: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, bound) })
	owner, other := host+"/users/alice", host+"/users/bob"
	editor := localActorURI(t, pool, ref)
	asset := host + "/assets/" + uuid.NewString()
	var grantID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'asset', $4, 'comment', 'live') RETURNING id`,
		bound, asset+"#grant-"+randHex(6), owner, asset).Scan(&grantID); err != nil {
		t.Fatalf("seed the direct comment grant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE id = $1`, grantID)
	})
	// createWith records an asset comment Create addressed to owner with the
	// given delivery rows on the bound peer (target "" is a row with none).
	createWith := func(rows ...[2]string) string {
		t.Helper()
		create := dispatcherTestBase + "/activities/" + randHex(8)
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, object_uri, object_kind, object_local_id, to_uris, payload)
			 VALUES ($1, 'Create', $2, $3, $4, 'comment', $5, jsonb_build_array($6::text),
			         jsonb_build_object('object_type', 'Note', 'content', 'A comment.', 'target_uri', $7::text, 'target_peer_id', $8::text,
			             'target_object_kind', 'asset', 'target_received_asset_id', $9::text))
			 RETURNING id`, create, editor, ref, dispatcherTestBase+"/comments/"+randHex(8), uuid.NewString(), owner, asset, bound.String(), uuid.NewString(),
		).Scan(&id); err != nil {
			t.Fatalf("seed the Create: %v", err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM activities WHERE id = $1`, id) })
		for _, row := range rows {
			var target *string
			if row[0] != "" {
				target = &row[0]
			}
			if _, err := pool.Exec(ctx, `INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, sensitivity, status)
				 VALUES ($1, $2, $3, $4, 'sent')`, id, bound, target, row[1]); err != nil {
				t.Fatalf("seed a delivery row: %v", err)
			}
		}
		return create
	}
	resolve := func(kind, create string) outbox.Result {
		t.Helper()
		got, err := r.Resolve(ctx, outbox.Input{
			Verb: string(federation.ActivityUpdate), TargetKind: "comment", TargetObjectKind: kind,
			TargetURI: asset, TargetPeerID: bound, RecipientActor: owner,
			PriorActivityURI: create, PriorType: string(federation.ActivityCreate),
			AuthorRef: ref, AuthorURI: editor,
			Visibility: outbox.Visibility("public"), Sensitivity: outbox.SensitivityPublic,
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	targets := func(got outbox.Result) []string {
		var out []string
		for _, rec := range got.Recipients {
			out = append(out, rec.TargetUserURL+"|"+string(rec.Sensitivity))
		}
		sort.Strings(out)
		return out
	}

	// The exact row with a row to another actor and a legacy row beside it.
	mixed := createWith([2]string{owner, "restricted"}, [2]string{other, "public"}, [2]string{"", "public"})
	got := resolve("asset", mixed)
	if got.Skipped != "" || len(got.Recipients) != 1 || got.Recipients[0].PeerID != bound || got.Recipients[0].TargetUserURL != owner ||
		got.Recipients[0].Sensitivity != outbox.SensitivityRestricted || got.Recipients[0].EncryptionTier != "e2e-encrypted" {
		t.Fatalf("the asset edit beside other rows: %+v, want only the exact row to %s, restricted, e2e-encrypted", got, owner)
	}
	if want := []string{host + "/users/alice|restricted", host + "/users/bob|public", "|public"}; !slices.Equal(targets(resolve("", mixed)), want) {
		t.Fatalf("the post edit rule: %v, want every row on the bound peer %v", targets(resolve("", mixed)), want)
	}
	// A Create with only a row to another actor and a legacy row: no route,
	// under the correct grant.
	wrong := createWith([2]string{other, "public"}, [2]string{"", "public"})
	if got := resolve("asset", wrong); got.Skipped != outbox.SkippedRecipientSetEmpty || len(got.Recipients) != 0 {
		t.Fatalf("the asset edit with no exact prior row: %+v, want recipient_set_empty with none", got)
	}
	if n := len(resolve("", wrong).Recipients); n != 2 {
		t.Fatalf("the post edit rule on the same rows: %d recipients, want 2", n)
	}
}

// #1578: a holder's canvas annotation of a received asset is addressed to
// exactly its bound peer and the actor in its `to`, only while that peer is
// enabled, connected, the asset's origin and has archival-1, and a live
// direct asset grant of the URI from it covers the author at annotate scope
// or above. It has no local tier (unresolved): without encryption it is not
// queued at all. A view or comment grant, a grant from another peer of the
// same origin, or a recipient that is not a canonical actor of the origin
// never substitutes.
func TestResolver_CanvasAnnotationRecipient(t *testing.T) {
	for _, enc := range []bool{false, true} {
		r, pool, _, _, ref := newResolverFixture(t, enc)
		withReceivedGrants(r, pool)
		ctx := context.Background()
		host := "https://canvas-annotations-" + randHex(4) + ".example"
		seedPeer := func(instanceURL, caps string) uuid.UUID {
			t.Helper()
			var id uuid.UUID
			if err := pool.QueryRow(ctx,
				`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
				    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref, capabilities)
				 VALUES ($1, 'Asset Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2, $3::jsonb)
				 RETURNING id`, instanceURL, ref, caps).Scan(&id); err != nil {
				t.Fatalf("seed peer %s: %v", instanceURL, err)
			}
			t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
			return id
		}
		peerA := seedPeer(host, `["archival-1"]`)
		peerB := seedPeer(host+"/", `["archival-1"]`) // another row of the same origin
		owner := host + "/users/alice"
		author := localActorURI(t, pool, ref)
		asset := host + "/assets/" + uuid.NewString()
		grant := func(scope string) uuid.UUID {
			t.Helper()
			var id uuid.UUID
			if err := pool.QueryRow(ctx,
				`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
				 VALUES ($1, $2, $3, 'asset', $4, $5, 'live') RETURNING id`,
				peerA, asset+"#grant-"+randHex(6), owner, asset, scope).Scan(&id); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM federation_inbound_grants WHERE id = $1`, id)
			})
			return id
		}
		end := func(id uuid.UUID) {
			t.Helper()
			if _, err := pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
		resolve := func(kind, recipient string, bound uuid.UUID) outbox.Result {
			t.Helper()
			got, err := r.Resolve(ctx, outbox.Input{
				Verb: string(federation.ActivityAAAnnotation), TargetKind: kind,
				TargetURI: asset, TargetPeerID: bound, RecipientActor: recipient,
				AuthorRef: ref, AuthorURI: author, Visibility: outbox.VisibilityPrivate, Sensitivity: outbox.SensitivityUnresolved,
			})
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		skipped := func(label string, got outbox.Result, want outbox.SkippedReason) {
			t.Helper()
			if !enc {
				want = outbox.SkippedEncryptionRequiredButNotSupported
			}
			if got.Skipped != want || len(got.Recipients) != 0 {
				t.Fatalf("enc=%v %s: skipped=%q recipients=%+v, want %q with none", enc, label, got.Skipped, got.Recipients, want)
			}
		}
		only := func(label string, got outbox.Result) {
			t.Helper()
			if !enc {
				skipped(label, got, "")
				return
			}
			if got.Skipped != "" || len(got.Recipients) != 1 || got.Recipients[0].PeerID != peerA || got.Recipients[0].TargetUserURL != owner {
				t.Fatalf("%s: skipped=%q recipients=%+v, want only peer A to the owner", label, got.Skipped, got.Recipients)
			}
		}

		skipped("no grant", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
		// One live grant per tuple: each scope replaces the last.
		view := grant("view")
		skipped("a live view grant", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
		end(view)
		comment := grant("comment")
		skipped("a live comment grant", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
		end(comment)
		annotate := grant("annotate")
		only("an annotate grant", resolve("asset", owner, peerA))
		skipped("bound to another peer of the same origin", resolve("asset", owner, peerB), outbox.SkippedNoReceivedGrant)
		skipped("not an asset", resolve("comment", owner, peerA), outbox.SkippedRecipientSetEmpty)
		skipped("no bound peer", resolve("asset", owner, uuid.UUID{}), outbox.SkippedRecipientSetEmpty)
		for _, actor := range []string{host + "/users/alice/", host + "/actors/alice", "https://elsewhere-" + randHex(4) + ".example/users/alice", ""} {
			skipped("recipient "+actor, resolve("asset", actor, peerA), outbox.SkippedRecipientSetEmpty)
		}
		end(annotate)
		skipped("the grant ended", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
		remix := grant("remix")
		only("a remix grant", resolve("asset", owner, peerA))
		if _, err := pool.Exec(ctx, `UPDATE federation_peers SET capabilities = '[]'::jsonb WHERE id = $1`, peerA); err != nil {
			t.Fatal(err)
		}
		skipped("no archival-1", resolve("asset", owner, peerA), outbox.SkippedProfileNotNegotiated)
		if _, err := pool.Exec(ctx, `UPDATE federation_peers SET capabilities = '["archival-1"]'::jsonb, enabled = FALSE WHERE id = $1`, peerA); err != nil {
			t.Fatal(err)
		}
		skipped("a disabled peer", resolve("asset", owner, peerA), outbox.SkippedNoReceivedGrant)
		end(remix)
	}
}
