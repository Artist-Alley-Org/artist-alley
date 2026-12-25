// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Fixtures for the sharing policy tests (#1791). Every test builds its
// own peer, users, teams, assets and posts against the suite's test
// database and removes them, with every share, activity, ledger row and
// policy they caused, when it ends: a live policy left behind would make
// every later write in the suite queue policy work. The processor is run
// by hand (drain), never by a goroutine, so each test decides when work
// happens. Skips without AA_DB_PASSWORD.

package policies_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/policies"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func openPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	dsn := "host=" + envOr("AA_DB_HOST", "postgres") + " port=" + envOr("AA_DB_PORT", "5432") +
		" user=" + envOr("AA_DB_USER", "artist_alley") + " dbname=" + testdb.Name(t) +
		" sslmode=disable password=" + pwd
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

const baseURL = "https://policy-origin.example"

type fixture struct {
	t        *testing.T
	pool     *pgxpool.Pool
	reg      *shares.Registry
	auditRec *audit.Recorder
	proc     *policies.Processor
	admin    *policies.AdminHandler
	shareAPI *shares.AdminHandler
	resolver *auth.Resolver

	creator int64 // holds federation.policies.admin globally, not system.admin
	owner   int64 // owns every asset and post the fixture makes
	peer    uuid.UUID
	peerURL string

	draft, terminal uuid.UUID // asset:1 states

	users  []int64
	peers  []uuid.UUID
	assets []uuid.UUID
	posts  []uuid.UUID
	teams  []uuid.UUID
	fields []uuid.UUID
	states []uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := openPool(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := &fixture{t: t, pool: pool}
	f.reg = shares.NewRegistry(pool, logger, nil)
	writer := activities.NewWriter(pool, logger, nil)
	f.auditRec = audit.NewRecorder(pool, logger)
	username := func(ctx context.Context, ref int64) string {
		var name string
		if err := pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, ref).Scan(&name); err != nil {
			return "unknown"
		}
		return name
	}
	instanceURL := func(context.Context) string { return baseURL }
	f.proc = &policies.Processor{
		Pool: pool,
		Granter: shares.Granter{Registry: f.reg, Activities: writer, Audit: f.auditRec,
			InstanceURLFn: instanceURL, UsernameFn: username},
		Audit: f.auditRec, Logger: logger, Page: 4, PaceDelay: time.Millisecond,
	}
	f.admin = &policies.AdminHandler{Pool: pool, Registry: f.reg, Audit: f.auditRec}
	f.shareAPI = shares.NewAdminHandler(f.reg, writer, f.auditRec, shares.NewObjectOwnerResolver(pool),
		func(ctx context.Context, id uuid.UUID) (shares.PeerInfo, error) {
			var p shares.PeerInfo
			var status string
			err := pool.QueryRow(ctx, `SELECT id, instance_url, enabled, status FROM federation_peers WHERE id = $1`, id).
				Scan(&p.ID, &p.InstanceURL, &p.Enabled, &status)
			p.Connected = status == "connected"
			return p, err
		}, instanceURL, username)
	f.resolver = auth.NewResolver(pool, logger, nil, nil)

	ctx := t.Context()
	for _, s := range []struct {
		code string
		dst  *uuid.UUID
	}{{"draft", &f.draft}, {"deleted", &f.terminal}} {
		if err := pool.QueryRow(ctx, `SELECT id FROM workflow_states WHERE domain = 'asset:1' AND code = $1`, s.code).Scan(s.dst); err != nil {
			t.Fatalf("state %s: %v", s.code, err)
		}
	}
	f.creator = f.newUser("creator")
	f.grant(f.creator, shares.CapPoliciesAdmin, nil)
	f.owner = f.newUser("owner")
	f.peer, f.peerURL = f.newPeer()
	t.Cleanup(f.cleanup)
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *fixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (f *fixture) newUser(prefix string) int64 {
	f.t.Helper()
	var ref int64
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO "user" (username, fullname, approved) VALUES ($1, $1, 1) RETURNING ref`,
		"pol-"+prefix+"-"+randHex(f.t, 4)).Scan(&ref); err != nil {
		f.t.Fatal(err)
	}
	f.users = append(f.users, ref)
	return ref
}

func (f *fixture) grant(user int64, code string, team *uuid.UUID) {
	f.t.Helper()
	f.exec(`INSERT INTO user_capability_grants (user_ref, capability_code, team_id) VALUES ($1, $2, $3)`, user, code, team)
}

func (f *fixture) newPeer() (uuid.UUID, string) {
	f.t.Helper()
	url := "https://pol-peer-" + randHex(f.t, 4) + ".example"
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, enabled, status, handshake_by_user_ref, capabilities)
		VALUES ($1, 'Policy test peer', 'key', 'auto-sync', TRUE, 'connected', $2, '["share-lifecycle-1","original-transfer-1"]'::jsonb)
		RETURNING id`, url, f.owner).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.peers = append(f.peers, id)
	return id, url
}

func (f *fixture) newTeam() uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	slug := "pol-team-" + randHex(f.t, 4)
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO teams (name, slug) VALUES ($1, $1) RETURNING id`, slug).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.teams = append(f.teams, id)
	return id
}

// newAsset makes a local asset of type 1 in the draft state.
func (f *fixture) newAsset(sensitivity string, team *uuid.UUID) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.assets = append(f.assets, id)
	f.exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity, team_id, state_id)
		VALUES ($1, 'Policy asset', 1, $2, $3, $4, $5)`, id, f.owner, sensitivity, team, f.draft)
	return id
}

// newUploadedAsset makes a local public asset of type 1 with no workflow
// state, as POST /assets creates one when the caller names none.
func (f *fixture) newUploadedAsset(team *uuid.UUID) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.assets = append(f.assets, id)
	f.exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity, team_id)
		VALUES ($1, 'Uploaded asset', 1, $2, 'public', $3)`, id, f.owner, team)
	return id
}

// newPost makes a local post (published unless wip) with the attached assets.
func (f *fixture) newPost(visibility string, team *uuid.UUID, wip bool, attached ...uuid.UUID) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.posts = append(f.posts, id)
	f.exec(`INSERT INTO posts (id, author_user_ref, title, visibility, team_id) VALUES ($1, $2, 'Policy post', $3, $4)`,
		id, f.owner, visibility, team)
	if wip {
		f.exec(`UPDATE posts SET state_id = (SELECT id FROM workflow_states WHERE domain = 'post' AND code = 'wip') WHERE id = $1`, id)
	}
	for i, a := range attached {
		f.exec(`INSERT INTO post_assets (post_id, asset_id, sort_order) VALUES ($1, $2, $3)`, id, a, i)
	}
	return id
}

func (f *fixture) identity(user int64, caps ...string) context.Context {
	return auth.WithIdentity(context.Background(), &auth.Identity{UserRef: user, Username: "u", AuthMethod: "session", Capabilities: caps})
}

func (f *fixture) as(user int64) context.Context {
	return f.identity(user, shares.CapPoliciesAdmin)
}

// create makes a policy as user through the admin API and fails the
// test unless it is created.
func (f *fixture) create(user int64, body openapi.FederationSharePolicyCreate) uuid.UUID {
	f.t.Helper()
	if body.PeerId == uuid.Nil {
		body.PeerId = f.peer
	}
	resp, err := f.admin.CreateFederationSharePolicy(f.as(user), openapi.CreateFederationSharePolicyRequestObject{Body: &body})
	if err != nil {
		f.t.Fatal(err)
	}
	ok, isOK := resp.(openapi.CreateFederationSharePolicy201JSONResponse)
	if !isOK {
		f.t.Fatalf("create: %T %+v", resp, resp)
	}
	return ok.Id
}

func (f *fixture) library(user int64, mod func(*openapi.FederationSharePolicyCreate)) uuid.UUID {
	f.t.Helper()
	b := openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelLibrary}
	if mod != nil {
		mod(&b)
	}
	return f.create(user, b)
}

func (f *fixture) revokePolicy(user int64, id uuid.UUID) {
	f.t.Helper()
	resp, err := f.admin.RevokeFederationSharePolicy(f.as(user), openapi.RevokeFederationSharePolicyRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, ok := resp.(openapi.RevokeFederationSharePolicy204Response); !ok {
		f.t.Fatalf("revoke policy: %T %+v", resp, resp)
	}
}

// clearDeliveries stands in for the dispatcher and the delivery worker:
// the fixture peer's routed grants and queued outbox rows are gone, so
// pacing lets the next page start.
func (f *fixture) clearDeliveries() {
	f.t.Helper()
	f.exec(`DELETE FROM federation_dispatch_work w USING federation_shares s
		WHERE s.granted_activity_id = w.activity_id AND s.peer_id = ANY($1::uuid[])`, f.peers)
	f.exec(`DELETE FROM federation_outbox WHERE peer_id = ANY($1::uuid[]) AND status = 'queued'`, f.peers)
}

// drain runs the processor until no row is due, clearing the peer's
// deliveries before each page.
func (f *fixture) drain() int {
	f.t.Helper()
	pages := 0
	for i := 0; i < 2000; i++ {
		f.clearDeliveries()
		worked, err := f.proc.RunOnce(context.Background())
		if err != nil {
			f.t.Fatalf("RunOnce: %v", err)
		}
		if worked {
			pages++
			continue
		}
		if f.count(`SELECT count(*) FROM federation_policy_work WHERE not_before > now() AND not_before <= now() + interval '200 milliseconds'`) == 0 {
			return pages
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatal("the policy work did not drain")
	return pages
}

// liveShare is the live share of an object for the fixture peer by
// grantor, or nil.
func (f *fixture) liveShare(kind federation.ShareObjectKind, id uuid.UUID, grantor int64) *shares.Share {
	f.t.Helper()
	all, err := f.reg.ListByObject(context.Background(), kind, id)
	if err != nil {
		f.t.Fatal(err)
	}
	for i := range all {
		if all[i].PeerID == f.peer && all[i].GrantorUserRef == grantor && all[i].TargetUserURL == nil {
			s := all[i]
			return &s
		}
	}
	return nil
}

func (f *fixture) liveCount(kind federation.ShareObjectKind, id uuid.UUID) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM federation_shares WHERE object_kind = $1 AND object_id = $2 AND peer_id = $3 AND revoked_at IS NULL`,
		string(kind), id, f.peer)
}

func (f *fixture) exclusions(id uuid.UUID) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM federation_share_policy_exclusions WHERE object_id = $1`, id)
}

// revokedReason is the reason the last federation.share.revoked audit row
// of share recorded.
func (f *fixture) revokedReason(share uuid.UUID) string {
	f.t.Helper()
	var r string
	if err := f.pool.QueryRow(context.Background(), `SELECT metadata->>'reason' FROM audit_events
		WHERE event_type = 'federation.share.revoked' AND metadata->>'share_id' = $1 ORDER BY occurred_at DESC LIMIT 1`,
		share.String()).Scan(&r); err != nil {
		f.t.Fatalf("revoked reason of %s: %v", share, err)
	}
	return r
}

func (f *fixture) activities(kind federation.ActivityType, object uuid.UUID) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM activities WHERE activity_type = $1 AND payload->>'object_id' = $2`, string(kind), object.String())
}

func (f *fixture) cleanup() {
	ctx := context.Background()
	exec := func(sql string, args ...any) { _, _ = f.pool.Exec(ctx, sql, args...) }
	var acts []uuid.UUID
	if rows, err := f.pool.Query(ctx, `SELECT granted_activity_id FROM federation_shares WHERE peer_id = ANY($1::uuid[])
		UNION SELECT revoked_activity_id FROM federation_shares WHERE peer_id = ANY($1::uuid[]) AND revoked_activity_id IS NOT NULL`, f.peers); err == nil {
		for rows.Next() {
			var id uuid.UUID
			if rows.Scan(&id) == nil {
				acts = append(acts, id)
			}
		}
		rows.Close()
	}
	exec(`DELETE FROM federation_peers WHERE id = ANY($1::uuid[])`, f.peers)
	exec(`DELETE FROM federation_policy_work WHERE peer_id = ANY($1::uuid[]) OR asset_id = ANY($2::uuid[]) OR post_id = ANY($3::uuid[])`,
		f.peers, f.assets, f.posts)
	exec(`DELETE FROM federation_metadata_work WHERE asset_id = ANY($1::uuid[])`, f.assets)
	exec(`DELETE FROM federation_field_work WHERE asset_id = ANY($1::uuid[])`, f.assets)
	exec(`DELETE FROM federation_dispatch_work WHERE activity_id = ANY($1::uuid[])`, acts)
	exec(`DELETE FROM federation_outbox WHERE activity_id = ANY($1::uuid[])`, acts)
	exec(`DELETE FROM activities WHERE id = ANY($1::uuid[])`, acts)
	exec(`DELETE FROM post_assets WHERE post_id = ANY($1::uuid[])`, f.posts)
	exec(`DELETE FROM posts WHERE id = ANY($1::uuid[])`, f.posts)
	exec(`DELETE FROM storage_objects WHERE hash IN (SELECT file_hash FROM assets WHERE id = ANY($1::uuid[]))`, f.assets)
	exec(`DELETE FROM assets WHERE id = ANY($1::uuid[])`, f.assets)
	exec(`DELETE FROM workflow_states WHERE id = ANY($1::uuid[])`, f.states)
	exec(`DELETE FROM teams WHERE id = ANY($1::uuid[])`, f.teams)
	exec(`DELETE FROM field_definition WHERE id = ANY($1::uuid[])`, f.fields)
	exec(`DELETE FROM user_capability_grants WHERE user_ref = ANY($1::bigint[])`, f.users)
	exec(`DELETE FROM user_capability_revokes WHERE user_ref = ANY($1::bigint[])`, f.users)
	exec(`DELETE FROM "user" WHERE ref = ANY($1::bigint[])`, f.users)
	exec(`DELETE FROM federation_policy_work WHERE asset_id = ANY($1::uuid[]) OR post_id = ANY($2::uuid[])`, f.assets, f.posts)
}

// newField makes an asset custom field of type typ, readable by anyone
// unless readCap is set.
func (f *fixture) newField(typ string, readCap *string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	code := "pol_" + typ + "_" + randHex(f.t, 4)
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO field_definition (code, label, type, read_capability)
		VALUES ($1, $1, $2, $3) RETURNING id`, code, typ, readCap).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.fields = append(f.fields, id)
	return id
}

// setValue sets one asset's value of a field in column.
func (f *fixture) setValue(a, field uuid.UUID, column string, v any) {
	f.t.Helper()
	f.exec(`INSERT INTO asset_field_value (asset_id, field_id, `+column+`) VALUES ($1, $2, $3)
		ON CONFLICT (asset_id, field_id) DO UPDATE SET `+column+` = EXCLUDED.`+column, a, field, v)
}

// state is the id of the asset:1 workflow state code.
func (f *fixture) state(code string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM workflow_states WHERE domain = 'asset:1' AND code = $1`, code).Scan(&id); err != nil {
		f.t.Fatalf("state %s: %v", code, err)
	}
	return id
}

// setState moves an asset to the asset:1 workflow state code.
func (f *fixture) setState(a uuid.UUID, code string) {
	f.t.Helper()
	f.exec(`UPDATE assets SET state_id = $2 WHERE id = $1`, a, f.state(code))
}

// setType changes an asset's asset_type and nothing else, so its state
// stays in the domain it was in: as POST /assets leaves an asset:1 state
// on an asset it promotes to another type (ADR 0111, amendment of
// 2026-12-25 for #1813).
func (f *fixture) setType(a uuid.UUID, assetType int) {
	f.t.Helper()
	f.exec(`UPDATE assets SET asset_type = $2 WHERE id = $1`, a, assetType)
}

// newState makes a workflow state of domain, removed when the test ends.
// Its id sorts after every gen_random_uuid() one, so a test elsewhere in
// the suite that takes the first state by id never picks it.
func (f *fixture) newState(domain string, terminal bool) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	id[0], id[1], id[2], id[3] = 0xff, 0xff, 0xff, 0xff
	code := "pol_state_" + randHex(f.t, 4)
	f.exec(`INSERT INTO workflow_states (id, domain, code, label, is_terminal) VALUES ($1, $2, $3, $3, $4)`, id, domain, code, terminal)
	f.states = append(f.states, id)
	return id
}

// textIs is a field_value criterion over a text field.
func textIs(field uuid.UUID, values ...string) openapi.FederationSharePolicyCriterion {
	return openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindFieldValue, FieldId: &field, ValueTexts: &values}
}

// stateIn is a workflow_state criterion.
func stateIn(states ...uuid.UUID) openapi.FederationSharePolicyCriterion {
	return openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindWorkflowState, StateIds: &states}
}

// rule makes a rule policy as user with includes (and excludes).
func (f *fixture) rule(user int64, includes []openapi.FederationSharePolicyCriterion, excludes ...openapi.FederationSharePolicyCriterion) uuid.UUID {
	f.t.Helper()
	b := openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelRule, Includes: &includes}
	if len(excludes) > 0 {
		b.Excludes = &excludes
	}
	return f.create(user, b)
}

// shared is the subset of ids that hold a live policy-made share from
// grantor to the fixture peer.
func (f *fixture) shared(kind federation.ShareObjectKind, grantor int64, ids ...uuid.UUID) map[uuid.UUID]bool {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT object_id FROM federation_shares
		WHERE object_kind = $1 AND object_id = ANY($2::uuid[]) AND peer_id = $3 AND grantor_user_ref = $4
		  AND policy_made AND revoked_at IS NULL`, string(kind), ids, f.peer, grantor)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[uuid.UUID]bool{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			f.t.Fatal(err)
		}
		out[id] = true
	}
	return out
}
