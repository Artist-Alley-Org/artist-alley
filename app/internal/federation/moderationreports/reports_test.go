// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: local abuse reports against the test database, with the production
// read rules of received posts (receivedposts.Service.AuthorizeReport) and
// received assets (receivedassets.AuthorizeReport) and the production audit
// Recorder.
//
//   - An eligible view-only reader reports a received post or asset once;
//     a repeat (also concurrent) is the same report, its note never
//     replaced and no second audit record written.
//   - A caller who cannot read the record now (another user under a named
//     grant, an ended or expired grant, a blocked peer, an unknown id) gets
//     the read's not-found answer, also after reporting it earlier, and
//     nothing is written.
//   - The report outlives the record and is removed with the reporter's
//     account.
//   - Only system.admin lists or decides reports; one decision wins and
//     the other is refused; the note appears only in the admin queue, never
//     in an audit record or the reporter's answer.
//
// Skips without AA_DB_PASSWORD per project convention.

package moderationreports_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	mr "github.com/Artist-Alley-Org/artist-alley/app/internal/federation/moderationreports"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage/fs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// recAudit is the production Recorder behind the Auditor hook, as api.go
// wires it.
type recAudit struct{ rec *audit.Recorder }

func (a recAudit) Submitted(ctx context.Context, tx pgx.Tx, reporter int64, id, peer uuid.UUID, kind mr.TargetKind, cat mr.Category) {
	a.rec.FederationReportSubmittedInTx(ctx, audit.New(tx), reporter, id.String(), peer.String(), string(kind), string(cat))
}

func (a recAudit) Decided(ctx context.Context, tx pgx.Tx, actor int64, id, peer uuid.UUID, prev, cur mr.State) {
	a.rec.FederationReportDecidedInTx(ctx, audit.New(tx), actor, id.String(), peer.String(), string(prev), string(cur))
}

type fx struct {
	t                 *testing.T
	pool              *pgxpool.Pool
	svc               *mr.Service
	h                 *mr.Handler
	store             *storage.Service
	grants            *inboundgrants.Store
	admin, alice, bob int64
	peerID            uuid.UUID
	origin            string
	users             []int64
	cleanup           []func()
}

func newFx(t *testing.T) *fx {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	pool, err := pgxpool.New(context.Background(), fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=disable pool_max_conns=12",
		env("AA_DB_HOST", "postgres"), env("AA_DB_PORT", "5432"), env("AA_DB_USER", "artist_alley"), pwd, testdb.Name(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	backend, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fx{t: t, pool: pool, store: storage.NewService(backend, pool), origin: "https://reported-" + uuid.NewString()[:8] + ".example"}
	f.grants = inboundgrants.New(pool, func(context.Context) string { return "https://receiver.example" }, nil, nil)
	rec := audit.NewRecorder(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	posts := receivedposts.Service{Pool: pool}
	f.svc = &mr.Service{Pool: pool, Audit: recAudit{rec},
		AuthorizePost: func(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (uuid.UUID, bool, error) {
			t, ok, err := posts.AuthorizeReport(ctx, tx, caller, id)
			return t.PeerID, ok, err
		},
		AuthorizeAsset: func(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (uuid.UUID, bool, error) {
			t, ok, err := receivedassets.AuthorizeReport(ctx, tx, caller, id)
			return t.PeerID, ok, err
		}}
	f.h = &mr.Handler{Service: f.svc}
	f.admin, f.alice, f.bob = f.user("mr-admin"), f.user("mr-alice"), f.user("mr-bob")
	if err := pool.QueryRow(context.Background(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref, capabilities)
		 VALUES ($1, 'Reported peer', 'k', TRUE, 'connected', $2, $3::jsonb) RETURNING id`,
		f.origin, f.admin, `["`+federation.ProfileShareLifecycle1+`","`+federation.ProfileConversation1+`","archival-1","original-transfer-1"]`).Scan(&f.peerID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM audit_events WHERE metadata->>'peer_id' = $1`, f.peerID.String())
		_, _ = pool.Exec(c, `DELETE FROM federation_abuse_reports WHERE peer_id = $1`, f.peerID)
		_, _ = pool.Exec(c, `UPDATE federation_peers SET blocked = FALSE WHERE id = $1`, f.peerID)
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, f.peerID)
		for i := len(f.cleanup) - 1; i >= 0; i-- {
			f.cleanup[i]()
		}
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = ANY($1)`, f.users)
	})
	return f
}

func (f *fx) user(prefix string) int64 {
	f.t.Helper()
	var ref int64
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'MR', 1) RETURNING ref`,
		prefix+"-"+uuid.NewString()[:6]).Scan(&ref); err != nil {
		f.t.Fatal(err)
	}
	f.users = append(f.users, ref)
	return ref
}

func (f *fx) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// post writes a received post under a fresh view grant from the peer,
// bound to recipient when it is not 0; it answers the record id and the
// grant activity id.
func (f *fx) post(recipient int64, expiresSQL string) (uuid.UUID, string) {
	f.t.Helper()
	grant := f.origin + "/activities/" + uuid.NewString()
	object := f.origin + "/posts/" + uuid.NewString()
	var rcpt *int64
	var target *string
	if recipient != 0 {
		rcpt = &recipient
		u := "https://receiver.example/users/named"
		target = &u
	}
	f.exec(`INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, expires_at, recipient_user_ref, target_user_uri)
		 VALUES ($1, $2, $3, 'post', $4, 'view', 'live', `+expiresSQL+`, $5, $6)`,
		f.peerID, grant, f.origin+"/users/alice", object, rcpt, target)
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour', 'Lighting pass.', 'public', FALSE, now(), now(), 'fixture') RETURNING id`,
		f.peerID, grant, object, f.origin+"/users/alice").Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id, grant
}

func (f *fx) endGrant(grant string) {
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, grant)
}

// asset writes a complete received asset record of fresh stored bytes, as
// the receiver core leaves one, under a peer-wide view grant applied as the
// inbox applies it; it answers the record id and the grant activity id.
func (f *fx) asset() (uuid.UUID, string) {
	f.t.Helper()
	ctx := context.Background()
	body := make([]byte, 4096)
	_, _ = rand.Read(body)
	copy(body, []byte("\x89PNG\r\n\x1a\n"))
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	id := uuid.New()
	object := f.origin + "/assets/" + uuid.NewString()
	temp := storage.PinRef{SubjectType: "mr-test", SubjectID: id.String()}
	if _, err := f.store.UploadOriginal(ctx, bytes.NewReader(body), "image/png", temp); err != nil {
		f.t.Fatal(err)
	}
	f.cleanup = append(f.cleanup, func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, hash)
	})
	member := fmt.Sprintf(`{"id":%q,"rights":"http://rightsstatements.org/vocab/InC/1.0/","description":{"title":"Harbour at dusk"},"mature":false}`, object)
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO federation_received_assets
				(id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
				 file_set_sha256, record, sensitivity, signer_key_id)
				VALUES ($1, $2, $3, $4, $5, gen_random_uuid(), $6, 1, $7, $8::jsonb, 'public', 'k')`,
				[]any{id, f.peerID, f.origin + "/activities/" + uuid.NewString(), f.origin + "/users/alice", object, object + "/versions/1", strings.Repeat("0", 64), member}},
			{`INSERT INTO federation_received_asset_files
				(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename)
				VALUES ($1, 0, 'original', $2, $3, '[]'::jsonb, 'image/jpeg', 'harbour.jpg')`, []any{id, hash, len(body)}},
			{`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id) VALUES ($2, 'federation_received_asset', $1::text)`, []any{id, hash}},
			{`UPDATE storage_objects SET gc_eligible_at = NULL WHERE hash = $1`, []any{hash}},
			{`UPDATE federation_received_asset_files SET state = 'verified', verified_at = now(),
			    detected_media_type = 'image/png', detected_by = 'net/http.DetectContentType'
			  WHERE received_asset_id = $1`, []any{id}},
			{`UPDATE federation_received_assets SET state = 'complete', completed_at = now(), authorizing_grant_id = gen_random_uuid()
			  WHERE id = $1`, []any{id}},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatalf("asset record: %v", err)
	}
	if err := f.store.RemovePin(ctx, temp, hash); err != nil {
		f.t.Fatal(err)
	}
	grant := f.origin + "/activities/share-" + uuid.NewString()
	if _, err := f.grants.ApplyShare(ctx, inboundgrants.Share{PeerID: f.peerID, ActivityURI: grant, GrantorActorURI: f.origin + "/users/alice",
		ObjectKind: federation.ShareObjectKindAsset, ObjectURI: object, Scope: federation.ShareScopeView}); err != nil {
		f.t.Fatal(err)
	}
	f.cleanup = append(f.cleanup, func() {
		_, _ = f.pool.Exec(context.Background(), `SELECT federation_received_asset_release_pins(ARRAY[$1::text])`, id.String())
	})
	return id, object + "|" + grant
}

func (f *fx) submit(caller int64, kind mr.TargetKind, id uuid.UUID, cat mr.Category, note string) (uuid.UUID, bool) {
	f.t.Helper()
	var n *string
	if note != "" {
		n = &note
	}
	rid, ok, err := f.svc.Submit(context.Background(), caller, kind, id, cat, n)
	if err != nil {
		f.t.Fatalf("submit: %v", err)
	}
	return rid, ok
}

type stored struct {
	reporter         int64
	kind, cat, state string
	target, peer     uuid.UUID
	note             *string
}

func (f *fx) row(id uuid.UUID) stored {
	f.t.Helper()
	var s stored
	if err := f.pool.QueryRow(context.Background(), `SELECT reporter_user_ref, target_kind, category, state, target_id, peer_id, note
		FROM federation_abuse_reports WHERE id = $1`, id).Scan(&s.reporter, &s.kind, &s.cat, &s.state, &s.target, &s.peer, &s.note); err != nil {
		f.t.Fatalf("report %s: %v", id, err)
	}
	return s
}

func (f *fx) reports(target uuid.UUID) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_abuse_reports WHERE target_id = $1`, target).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// audits answers the metadata of every audit record of eventType for report id.
func (f *fx) audits(eventType string, id uuid.UUID) []map[string]any {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT COALESCE(actor_user_ref, 0), metadata FROM audit_events
		WHERE event_type = $1 AND metadata->>'report_id' = $2 ORDER BY occurred_at, id`, eventType, id.String())
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var actor int64
		var raw []byte
		if err := rows.Scan(&actor, &raw); err != nil {
			f.t.Fatal(err)
		}
		m := map[string]any{}
		_ = json.Unmarshal(raw, &m)
		m["_actor"] = actor
		m["_raw"] = string(raw)
		out = append(out, m)
	}
	return out
}

const secret = "private explanation 7f3a"

func TestSubmit_ViewReaderReportsAReceivedPostOnce(t *testing.T) {
	f := newFx(t)
	post, _ := f.post(0, "NULL")
	id, ok := f.submit(f.alice, mr.TargetReceivedPost, post, mr.CategorySpam, "  "+secret+"  ")
	if !ok {
		t.Fatal("an eligible view-only reader could not report the post")
	}
	s := f.row(id)
	if s.reporter != f.alice || s.kind != "received_post" || s.target != post || s.peer != f.peerID || s.cat != "spam" ||
		s.state != "open" || s.note == nil || *s.note != secret {
		t.Fatalf("stored report %+v, want alice's open spam report of the post from the peer with the trimmed note", s)
	}
	// A repeat, with another category and note, is the same report.
	again, ok := f.submit(f.alice, mr.TargetReceivedPost, post, mr.CategoryOther, "a replacement note")
	if !ok || again != id {
		t.Fatalf("repeat: %s %v, want the same report %s", again, ok, id)
	}
	if s := f.row(id); s.cat != "spam" || s.note == nil || *s.note != secret {
		t.Fatalf("the repeat replaced the report: %+v", s)
	}
	au := f.audits(audit.EventFederationReportSubmitted, id)
	if len(au) != 1 {
		t.Fatalf("submitted audit records: %d, want 1", len(au))
	}
	if au[0]["_actor"] != f.alice || au[0]["peer_id"] != f.peerID.String() || au[0]["target_kind"] != "received_post" ||
		au[0]["category"] != "spam" || len(au[0]) != 6 || strings.Contains(au[0]["_raw"].(string), secret) || strings.Contains(au[0]["_raw"].(string), post.String()) {
		t.Fatalf("submitted audit %v: want the reporter, report, peer, kind and category only", au[0])
	}
	// Another reader's report is their own.
	other, ok := f.submit(f.bob, mr.TargetReceivedPost, post, mr.CategoryHarassment, "")
	if !ok || other == id || f.row(other).note != nil || f.reports(post) != 2 {
		t.Fatalf("bob's report: %s %v, %d reports", other, ok, f.reports(post))
	}
}

func TestSubmit_OnlyWhoCanReadTheRecordNowCanReport(t *testing.T) {
	f := newFx(t)
	named, _ := f.post(f.alice, "NULL")
	if _, ok := f.submit(f.bob, mr.TargetReceivedPost, named, mr.CategorySpam, ""); ok {
		t.Fatal("another user reported a post shared with one named user")
	}
	if _, ok := f.submit(f.alice, mr.TargetReceivedPost, named, mr.CategorySpam, ""); !ok {
		t.Fatal("the named recipient could not report the post shared with them")
	}

	ended, grant := f.post(0, "NULL")
	if _, ok := f.submit(f.alice, mr.TargetReceivedPost, ended, mr.CategorySpam, ""); !ok {
		t.Fatal("report before the grant ended")
	}
	f.endGrant(grant)
	if _, ok := f.submit(f.alice, mr.TargetReceivedPost, ended, mr.CategorySpam, ""); ok {
		t.Fatal("a repeat after the grant ended was answered as a report (want the read's not-found answer)")
	}
	if _, ok := f.submit(f.bob, mr.TargetReceivedPost, ended, mr.CategorySpam, ""); ok {
		t.Fatal("a report after the grant ended was recorded")
	}

	expired, _ := f.post(0, "now() - interval '1 minute'")
	if _, ok := f.submit(f.alice, mr.TargetReceivedPost, expired, mr.CategorySpam, ""); ok {
		t.Fatal("a post under an expired grant was reported")
	}
	if _, ok := f.submit(f.alice, mr.TargetReceivedAsset, expired, mr.CategorySpam, ""); ok {
		t.Fatal("a post id was reported as an asset")
	}
	if _, ok := f.submit(f.alice, mr.TargetReceivedPost, uuid.New(), mr.CategorySpam, ""); ok {
		t.Fatal("an unknown id was reported")
	}
	if _, ok := f.submit(0, mr.TargetReceivedPost, ended, mr.CategorySpam, ""); ok {
		t.Fatal("an anonymous caller reported")
	}

	stopped, _ := f.post(0, "NULL")
	f.exec(`UPDATE federation_peers SET blocked = TRUE, enabled = FALSE WHERE id = $1`, f.peerID)
	if _, ok := f.submit(f.alice, mr.TargetReceivedPost, stopped, mr.CategorySpam, ""); ok {
		t.Fatal("a post from a blocked peer was reported")
	}
	if n := f.reports(expired) + f.reports(stopped); n != 0 || f.reports(ended) != 1 {
		t.Fatalf("refused reports wrote rows: expired+stopped %d, ended %d (want 0 and the 1 from before)", n, f.reports(ended))
	}
}

func TestSubmit_ReceivedAssetRoute(t *testing.T) {
	f := newFx(t)
	asset, ref := f.asset()
	id, ok := f.submit(f.bob, mr.TargetReceivedAsset, asset, mr.CategoryRightsViolation, "")
	if !ok {
		t.Fatal("an eligible view-only reader could not report the asset")
	}
	if s := f.row(id); s.kind != "received_asset" || s.target != asset || s.peer != f.peerID || s.reporter != f.bob {
		t.Fatalf("stored asset report %+v", s)
	}
	if _, ok := f.submit(f.bob, mr.TargetReceivedPost, asset, mr.CategorySpam, ""); ok {
		t.Fatal("an asset id was reported as a post")
	}
	object, grant, _ := strings.Cut(ref, "|")
	if _, err := f.grants.ApplyUnshare(context.Background(), inboundgrants.Unshare{PeerID: f.peerID, ActivityURI: f.origin + "/activities/unshare-" + uuid.NewString(),
		ActorURI: f.origin + "/users/alice", ObjectKind: federation.ShareObjectKindAsset, ObjectURI: object, Revokes: grant}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.submit(f.alice, mr.TargetReceivedAsset, asset, mr.CategorySpam, ""); ok {
		t.Fatal("an asset was reported after its grant was revoked")
	}
	// The earlier report outlives the access change.
	if f.reports(asset) != 1 || f.row(id).state != "open" {
		t.Fatal("the report did not outlive the revoke")
	}
}

func TestSubmit_ConcurrentIdenticalSubmitsRecordOne(t *testing.T) {
	f := newFx(t)
	post, _ := f.post(0, "NULL")
	const n = 8
	ids := make([]uuid.UUID, n)
	var wg sync.WaitGroup
	var start sync.WaitGroup
	start.Add(1)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start.Wait()
			note := fmt.Sprintf("note %d", i)
			id, ok, err := f.svc.Submit(context.Background(), f.alice, mr.TargetReceivedPost, post, mr.CategorySpam, &note)
			if err != nil || !ok {
				t.Errorf("submit %d: %v %v", i, ok, err)
			}
			ids[i] = id
		}(i)
	}
	start.Done()
	wg.Wait()
	for _, id := range ids[1:] {
		if id != ids[0] {
			t.Fatalf("concurrent submits answered different reports: %v", ids)
		}
	}
	if f.reports(post) != 1 || len(f.audits(audit.EventFederationReportSubmitted, ids[0])) != 1 {
		t.Fatalf("concurrent submits: %d rows, %d audit records, want 1 and 1", f.reports(post), len(f.audits(audit.EventFederationReportSubmitted, ids[0])))
	}
}

func TestSubmit_CategoryAndNoteAreValidated(t *testing.T) {
	f := newFx(t)
	post, _ := f.post(0, "NULL")
	str := func(s string) *string { return &s }
	cases := []struct {
		name string
		cat  mr.Category
		note *string
		want error
	}{
		{"unknown category", "abuse", nil, mr.ErrInvalidCategory},
		{"1001 characters after trimming", mr.CategoryOther, str(" " + strings.Repeat("é", 1001) + " "), mr.ErrInvalidNote},
		{"a control character", mr.CategoryOther, str("bell \a"), mr.ErrInvalidNote},
		{"invalid UTF-8", mr.CategoryOther, str("bad \xff"), mr.ErrInvalidNote},
	}
	for _, c := range cases {
		if _, _, err := f.svc.Submit(context.Background(), f.alice, mr.TargetReceivedPost, post, c.cat, c.note); err != c.want {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if f.reports(post) != 0 {
		t.Fatal("an invalid report wrote a row")
	}
	id, ok, err := f.svc.Submit(context.Background(), f.alice, mr.TargetReceivedPost, post, mr.CategoryOther, str("  \n"+strings.Repeat("é", 1000)+"\t "))
	if err != nil || !ok || f.row(id).note == nil || len([]rune(*f.row(id).note)) != 1000 {
		t.Fatalf("a 1000-character note after trimming: %v %v", ok, err)
	}
	if n, _ := mr.NormalizeNote(str("   ")); n != nil {
		t.Fatal("a blank note is not none")
	}
}

func TestReport_OutlivesTheRecordAndGoesWithTheReporter(t *testing.T) {
	f := newFx(t)
	post, _ := f.post(0, "NULL")
	carol := f.user("mr-carol")
	id, _ := f.submit(carol, mr.TargetReceivedPost, post, mr.CategorySpam, secret)
	kept, _ := f.submit(f.alice, mr.TargetReceivedPost, post, mr.CategorySpam, "")
	f.exec(`DELETE FROM federation_received_posts WHERE id = $1`, post)
	if f.row(id).state != "open" || f.row(kept).target != post {
		t.Fatal("the reports did not outlive the record")
	}
	decider := f.user("mr-decider")
	if _, outcome, err := f.svc.Decide(context.Background(), decider, kept, mr.StateDismissed); err != nil || outcome != mr.Decided {
		t.Fatalf("decide: %v %v", outcome, err)
	}
	f.exec(`DELETE FROM "user" WHERE ref = $1`, carol)
	if n := f.reports(post); n != 1 {
		t.Fatalf("reports after the reporter's account was removed: %d, want 1 (theirs removed)", n)
	}
	f.exec(`DELETE FROM "user" WHERE ref = $1`, decider)
	var by *int64
	if err := f.pool.QueryRow(context.Background(), `SELECT decided_by_user_ref FROM federation_abuse_reports WHERE id = $1`, kept).Scan(&by); err != nil || by != nil {
		t.Fatalf("the deciding admin's removal: decided_by %v (%v), want cleared", by, err)
	}
}

func TestDecide_OneWinnerAndNoOverwrite(t *testing.T) {
	f := newFx(t)
	post, _ := f.post(0, "NULL")
	id, _ := f.submit(f.alice, mr.TargetReceivedPost, post, mr.CategorySpam, secret)
	var wg sync.WaitGroup
	var start sync.WaitGroup
	start.Add(1)
	outcomes := make([]mr.Outcome, 2)
	for i, d := range []mr.State{mr.StateResolved, mr.StateDismissed} {
		wg.Add(1)
		go func(i int, d mr.State) {
			defer wg.Done()
			start.Wait()
			_, o, err := f.svc.Decide(context.Background(), f.admin, id, d)
			if err != nil {
				t.Errorf("decide %s: %v", d, err)
			}
			outcomes[i] = o
		}(i, d)
	}
	start.Done()
	wg.Wait()
	if !((outcomes[0] == mr.Decided && outcomes[1] == mr.Conflict) || (outcomes[0] == mr.Conflict && outcomes[1] == mr.Decided)) {
		t.Fatalf("concurrent opposite decisions: %v, want one Decided and one Conflict", outcomes)
	}
	winner := mr.StateResolved
	if outcomes[1] == mr.Decided {
		winner = mr.StateDismissed
	}
	if s := f.row(id); s.state != string(winner) {
		t.Fatalf("state %s, want the winner's %s", s.state, winner)
	}
	au := f.audits(audit.EventFederationReportDecided, id)
	if len(au) != 1 || au[0]["_actor"] != f.admin || au[0]["previous_state"] != "open" || au[0]["current_state"] != string(winner) ||
		au[0]["peer_id"] != f.peerID.String() || len(au[0]) != 6 || strings.Contains(au[0]["_raw"].(string), secret) {
		t.Fatalf("decided audit %v", au)
	}
	if _, o, _ := f.svc.Decide(context.Background(), f.admin, id, winner); o != mr.Unchanged {
		t.Fatalf("repeat of the decision: %v, want Unchanged", o)
	}
	if len(f.audits(audit.EventFederationReportDecided, id)) != 1 {
		t.Fatal("a repeated decision wrote another audit record")
	}
	if _, o, _ := f.svc.Decide(context.Background(), f.admin, uuid.New(), mr.StateResolved); o != mr.NotFound {
		t.Fatalf("unknown report: %v", o)
	}
	if _, _, err := f.svc.Decide(context.Background(), f.admin, id, mr.StateOpen); err != mr.ErrInvalidDecision {
		t.Fatalf("decision open: %v", err)
	}
	// A new report after a decision is a new open one.
	if next, ok := f.submit(f.alice, mr.TargetReceivedPost, post, mr.CategorySpam, ""); !ok || next == id {
		t.Fatal("a report after the decision did not open a new one")
	}
}

type answer struct {
	status int
	cache  string
	body   string
}

func write(t *testing.T, visit func(http.ResponseWriter) error) answer {
	t.Helper()
	rr := httptest.NewRecorder()
	if err := visit(rr); err != nil {
		t.Fatal(err)
	}
	return answer{rr.Code, rr.Header().Get("Cache-Control"), rr.Body.String()}
}

func as(ref int64, caps ...string) context.Context {
	if ref == 0 {
		return context.Background()
	}
	return auth.WithIdentity(context.Background(), &auth.Identity{UserRef: ref, AuthMethod: "session", Capabilities: caps})
}

func TestHandler_ReporterAnswersAndAdminOnlyQueue(t *testing.T) {
	f := newFx(t)
	post, grant := f.post(0, "NULL")
	note := "  " + secret + " "
	body := &openapi.FederationReportRequest{Category: openapi.FederationReportCategorySpam, Note: &note}
	report := func(ctx context.Context, id uuid.UUID) answer {
		r, err := f.h.ReportReceivedPost(ctx, openapi.ReportReceivedPostRequestObject{Id: id, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return write(t, r.VisitReportReceivedPostResponse)
	}
	first := report(as(f.alice), post)
	var receipt map[string]any
	_ = json.Unmarshal([]byte(first.body), &receipt)
	if first.status != 200 || first.cache != "no-store" || len(receipt) != 2 || receipt["state"] != "open" || strings.Contains(first.body, secret) {
		t.Fatalf("report answer %+v: want 200 no-store with the id and state only", first)
	}
	if again := report(as(f.alice), post); again.status != 200 || again.body != first.body {
		t.Fatalf("repeat answer %+v, want the same confirmation %s", again, first.body)
	}
	if a := report(as(0), post); a.status != 401 || a.cache != "no-store" {
		t.Fatalf("anonymous report: %+v", a)
	}
	hidden, err := f.h.ReportReceivedAsset(as(f.alice), openapi.ReportReceivedAssetRequestObject{Id: post, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if a := write(t, hidden.VisitReportReceivedAssetResponse); a.status != 404 || a.body != "{\"error\":\"received asset not found\"}\n" {
		t.Fatalf("a post id on the asset route: %+v", a)
	}
	f.endGrant(grant)
	if a := report(as(f.alice), post); a.status != 404 || a.body != "{\"error\":\"received post not found\"}\n" || a.cache != "no-store" {
		t.Fatalf("repeat after the grant ended: %+v, want the read's opaque 404", a)
	}
	bad, _ := f.h.ReportReceivedPost(as(f.alice), openapi.ReportReceivedPostRequestObject{Id: post, Body: &openapi.FederationReportRequest{Category: "abuse"}})
	if a := write(t, bad.VisitReportReceivedPostResponse); a.status != 400 {
		t.Fatalf("invalid category: %+v", a)
	}

	list := func(ctx context.Context, state *openapi.ListFederationReportsParamsState) answer {
		r, err := f.h.ListFederationReports(ctx, openapi.ListFederationReportsRequestObject{Params: openapi.ListFederationReportsParams{State: state}})
		if err != nil {
			t.Fatal(err)
		}
		return write(t, r.VisitListFederationReportsResponse)
	}
	id := uuid.MustParse(receipt["id"].(string))
	decide := func(ctx context.Context, d openapi.FederationReportDecisionRequestDecision) answer {
		r, err := f.h.DecideFederationReport(ctx, openapi.DecideFederationReportRequestObject{Id: id, Body: &openapi.FederationReportDecisionRequest{Decision: d}})
		if err != nil {
			t.Fatal(err)
		}
		return write(t, r.VisitDecideFederationReportResponse)
	}
	// Nobody but system.admin: the reporter, another member, an auditor
	// and a federation read operator are refused, also on direct calls.
	for _, who := range []struct {
		name string
		ctx  context.Context
		want int
	}{
		{"anonymous", as(0), 401},
		{"the reporter", as(f.alice), 403},
		{"another member", as(f.bob), 403},
		{"an auditor", as(f.bob, "system.audit.read"), 403},
		{"a federation read operator", as(f.bob, "federation.read", "federation.write"), 403},
	} {
		if a := list(who.ctx, nil); a.status != who.want || strings.Contains(a.body, secret) || a.cache != "no-store" {
			t.Errorf("%s listing: %+v, want %d", who.name, a, who.want)
		}
		if a := decide(who.ctx, openapi.FederationReportDecisionResolved); a.status != who.want {
			t.Errorf("%s deciding: %+v, want %d", who.name, a, who.want)
		}
	}
	if s := f.row(id); s.state != "open" {
		t.Fatalf("a refused decision changed the report: %s", s.state)
	}
	queue := list(as(f.admin, auth.SuperAdminCapability), nil)
	var page openapi.FederationReportList
	_ = json.Unmarshal([]byte(queue.body), &page)
	if queue.status != 200 || len(page.Items) != 1 || page.Items[0].Id != id || page.Items[0].Note == nil || *page.Items[0].Note != secret ||
		page.Items[0].TargetId != post || page.Items[0].PeerDisplayName == nil || *page.Items[0].PeerDisplayName != "Reported peer" ||
		strings.Contains(queue.body, "Harbour") || strings.Contains(queue.body, f.origin) {
		t.Fatalf("admin queue %+v: want the one open report with its note, the local ids and no received content", queue)
	}
	if a := decide(as(f.admin, auth.SuperAdminCapability), openapi.FederationReportDecisionResolved); a.status != 200 || !strings.Contains(a.body, `"state":"resolved"`) {
		t.Fatalf("admin resolve: %+v", a)
	}
	if a := decide(as(f.admin, auth.SuperAdminCapability), openapi.FederationReportDecisionDismissed); a.status != 409 {
		t.Fatalf("dismiss after resolve: %+v, want 409", a)
	}
	processed := openapi.ListFederationReportsParamsStateProcessed
	var done openapi.FederationReportList
	_ = json.Unmarshal([]byte(list(as(f.admin, auth.SuperAdminCapability), &processed).body), &done)
	if len(done.Items) != 1 || done.Items[0].State != openapi.FederationReportStateResolved || done.Items[0].DecidedByUsername == nil {
		t.Fatalf("processed list %+v", done)
	}
	if open := list(as(f.admin, auth.SuperAdminCapability), nil); strings.Contains(open.body, id.String()) {
		t.Fatal("a resolved report is still in the open queue")
	}
}

func TestList_PagesNewestFirst(t *testing.T) {
	f := newFx(t)
	var want []uuid.UUID
	for i := 0; i < 3; i++ {
		post, _ := f.post(0, "NULL")
		id, _ := f.submit(f.alice, mr.TargetReceivedPost, post, mr.CategorySpam, "")
		want = append([]uuid.UUID{id}, want...)
	}
	var got []uuid.UUID
	cursor := ""
	for pages := 0; pages < 5; pages++ {
		items, next, err := f.svc.List(context.Background(), []mr.State{mr.StateOpen}, 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range items {
			if r.PeerID == f.peerID {
				got = append(got, r.ID)
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if len(got) < 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("paged ids %v, want newest first %v", got, want)
	}
	if _, _, err := f.svc.List(context.Background(), []mr.State{mr.StateOpen}, 2, "not-a-cursor"); err != mr.ErrInvalidCursor {
		t.Fatalf("bad cursor: %v", err)
	}
}
