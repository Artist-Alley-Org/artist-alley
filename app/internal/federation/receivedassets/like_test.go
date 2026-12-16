// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a signed-in user's own Like of a received asset, against a live
// database, the production inbound grant record and the production
// activities writer. Skips without AA_DB_PASSWORD.

package receivedassets_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// likeFx is the received-asset fixture with a handler wired as the API
// wires it for Likes: the activities writer and the site base URL.
type likeFx struct {
	*fx
	lh *receivedassets.Handler
}

func newLikeFx(t *testing.T) *likeFx {
	f := newFx(t)
	return &likeFx{fx: f, lh: &receivedassets.Handler{Pool: f.pool, Storage: f.svc,
		SiteBaseURL: func(context.Context) string { return localBase },
		Activities:  activities.NewWriter(f.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)}}
}

// signedIn is user signed in with caps, with their username (the actor).
func (f *likeFx) signedIn(user int64, caps ...string) context.Context {
	f.t.Helper()
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT username FROM "user" WHERE ref = $1`, user).Scan(&name); err != nil {
		f.t.Fatal(err)
	}
	return auth.WithIdentity(context.Background(), &auth.Identity{UserRef: user, Username: name, AuthMethod: "session", Capabilities: caps})
}

// answer is a response as written: status, Cache-Control and body.
type answer struct {
	status int
	cache  string
	body   string
}

// written writes a response as the server serves these routes: through
// receivedassets.NoStore, which sets Cache-Control on every answer under
// the received-asset prefix, refusals included (the handler itself sets it
// on its 200 and 204).
func written(t *testing.T, visit func(http.ResponseWriter) error) answer {
	t.Helper()
	rec := httptest.NewRecorder()
	var verr error
	receivedassets.NoStore(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { verr = visit(w) })).
		ServeHTTP(rec, httptest.NewRequest(http.MethodPost, receivedassets.PathPrefix+"/"+uuid.NewString()+"/like", nil))
	if verr != nil {
		t.Fatal(verr)
	}
	return answer{rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String()}
}

func (f *likeFx) like(ctx context.Context, id uuid.UUID) answer {
	f.t.Helper()
	resp, err := f.lh.LikeReceivedAsset(ctx, openapi.LikeReceivedAssetRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	return written(f.t, resp.VisitLikeReceivedAssetResponse)
}

func (f *likeFx) unlike(ctx context.Context, id uuid.UUID) answer {
	f.t.Helper()
	resp, err := f.lh.UnlikeReceivedAsset(ctx, openapi.UnlikeReceivedAssetRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	return written(f.t, resp.VisitUnlikeReceivedAssetResponse)
}

// state is GET .../like as written; liked is read from a 200.
func (f *likeFx) state(ctx context.Context, id uuid.UUID) (answer, bool) {
	f.t.Helper()
	resp, err := f.lh.GetReceivedAssetLike(ctx, openapi.GetReceivedAssetLikeRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	a := written(f.t, resp.VisitGetReceivedAssetLikeResponse)
	var s struct {
		Liked bool `json:"liked"`
	}
	if a.status == http.StatusOK {
		if err := json.Unmarshal([]byte(a.body), &s); err != nil {
			f.t.Fatalf("state body %q: %v", a.body, err)
		}
	}
	return a, s.Liked
}

// recorded counts every activity of the given users, and their active
// ledger rows.
func (f *likeFx) recorded(users ...int64) (acts, active int) {
	f.t.Helper()
	ctx := context.Background()
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM activities WHERE actor_user_ref = ANY($1)`, users).Scan(&acts); err != nil {
		f.t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_asset_likes WHERE actor_user_ref = ANY($1) AND withdrawn_at IS NULL`,
		users).Scan(&active); err != nil {
		f.t.Fatal(err)
	}
	return acts, active
}

func (f *likeFx) cleanActivities(users ...int64) {
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM activities WHERE actor_user_ref = ANY($1)`, users)
	})
}

// is fails unless a matches status with no-store.
func is(t *testing.T, what string, a answer, status int) {
	t.Helper()
	if a.status != status || a.cache != "no-store" {
		t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, a.status, a.cache, a.body, status)
	}
}

const notFoundBody = `{"error":"received asset not found"}`

// refused fails unless a Like of id by ctx's user is the opaque 404 and
// records nothing.
func (f *likeFx) refused(what string, ctx context.Context, id uuid.UUID, users ...int64) {
	f.t.Helper()
	acts, active := f.recorded(users...)
	a := f.like(ctx, id)
	is(f.t, what, a, http.StatusNotFound)
	if got := a.body; len(got) == 0 || got[:len(got)-1] != notFoundBody {
		f.t.Fatalf("%s: body %q, want %s", what, got, notFoundBody)
	}
	if st, _ := f.state(ctx, id); st.status != http.StatusNotFound || st.cache != "no-store" {
		f.t.Fatalf("%s: state %+v, want 404 no-store", what, st)
	}
	if a2, r2 := f.recorded(users...); a2 != acts || r2 != active {
		f.t.Fatalf("%s recorded something: activities %d -> %d, active Likes %d -> %d", what, acts, a2, active, r2)
	}
}

// likeActivity is a Like activity as recorded: its object kind and URI,
// its `to` and its payload's target and peer.
type likeActivity struct {
	kind, object, to, target, peer string
	title                          bool
}

func (f *likeFx) likeOf(user int64) (string, likeActivity) {
	f.t.Helper()
	var uri string
	var l likeActivity
	var to []byte
	err := f.pool.QueryRow(context.Background(), `SELECT activity_uri, object_kind, object_uri, to_uris, payload->>'target_uri', payload->>'target_peer_id',
		       payload ? 'post_title'
		  FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Like' ORDER BY published_at DESC, id DESC LIMIT 1`, user).
		Scan(&uri, &l.kind, &l.object, &to, &l.target, &l.peer, &l.title)
	if err != nil {
		f.t.Fatalf("Like of %d: %v", user, err)
	}
	var list []string
	if err := json.Unmarshal(to, &list); err != nil || len(list) != 1 {
		f.t.Fatalf("Like of %d: to %s", user, to)
	}
	l.to = list[0]
	return uri, l
}

// Two signed-in users under one peer-wide view grant each like the asset
// once: independent Likes, each the v1 Like of the asset's URI on its
// origin with the asset kind, addressed to the record's verified
// announcing actor and bound to the record's peer. A repeat answers 204 and
// records nothing; GET shows each caller only their own state.
func TestLikeReceivedAsset_TwoUsersOnceEach(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2, f.admin)
	r := f.complete(f.peerA, "public")
	f.grant(r, false, "", "")
	u1, u2, other := f.signedIn(f.u1, "posts.like"), f.signedIn(f.u2, "posts.like"), f.signedIn(f.admin)

	for _, c := range []struct {
		what string
		ctx  context.Context
		user int64
	}{{"u1", u1, f.u1}, {"u2", u2, f.u2}} {
		is(t, c.what+" likes", f.like(c.ctx, r.id), http.StatusNoContent)
		uri, l := f.likeOf(c.user)
		want := likeActivity{kind: "asset", object: r.object, to: r.peer.url + "/users/alice", target: r.object, peer: r.peer.id.String()}
		if l != want {
			t.Fatalf("%s's Like: %+v, want %+v", c.what, l, want)
		}
		var ledger, peer, recipient string
		if err := f.pool.QueryRow(context.Background(), `SELECT like_activity_uri, peer_id::text, recipient_uri FROM federation_received_asset_likes
			 WHERE actor_user_ref = $1 AND origin_asset_uri = $2 AND withdrawn_at IS NULL`, c.user, r.object).Scan(&ledger, &peer, &recipient); err != nil {
			t.Fatal(err)
		}
		if ledger != uri || peer != r.peer.id.String() || recipient != want.to {
			t.Fatalf("%s's ledger row: %s %s %s", c.what, ledger, peer, recipient)
		}
		acts, active := f.recorded(c.user)
		is(t, c.what+" repeats", f.like(c.ctx, r.id), http.StatusNoContent)
		if a, n := f.recorded(c.user); a != acts || n != active || n != 1 {
			t.Fatalf("%s's repeat recorded something: %d -> %d activities, %d active", c.what, acts, a, n)
		}
		if st, liked := f.state(c.ctx, r.id); st.status != http.StatusOK || st.cache != "no-store" || !liked {
			t.Fatalf("%s's state: %+v liked=%v", c.what, st, liked)
		}
	}
	// Another viewer has no Like of their own; anonymous and no capability.
	if st, liked := f.state(other, r.id); st.status != http.StatusOK || liked {
		t.Fatalf("another viewer's state: %+v liked=%v", st, liked)
	}
	acts, active := f.recorded(f.u1, f.u2, f.admin)
	is(t, "no posts.like", f.like(other, r.id), http.StatusForbidden)
	is(t, "anonymous Like", f.like(context.Background(), r.id), http.StatusUnauthorized)
	if st, _ := f.state(context.Background(), r.id); st.status != http.StatusUnauthorized {
		t.Fatalf("anonymous state: %+v", st)
	}
	is(t, "system.admin passes the capability check", f.like(f.signedIn(f.admin, "system.admin"), r.id), http.StatusNoContent)
	if a, n := f.recorded(f.u1, f.u2, f.admin); a != acts+1 || n != active+1 {
		t.Fatalf("refusals or the admin's Like recorded %d activities, %d active Likes, want +1 each", a-acts, n-active)
	}
	f.refused("an unknown record", u1, uuid.New(), f.u1)
}

// The record must be viewable by exactly the caller now: a grant bound to
// one user covers only that user; a team record, an expired, revoked or
// unrelated peer's grant, a disabled peer, a withdrawn record and an
// earlier version a later one replaced are each the same opaque 404 with
// nothing recorded. Likes dedupe across received versions.
func TestLikeReceivedAsset_ViewRuleAndVersions(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	u1, u2 := f.signedIn(f.u1, "posts.like"), f.signedIn(f.u2, "posts.like")
	ctx := context.Background()

	named := f.complete(f.peerA, "public")
	f.grant(named, false, localBase+"/users/"+f.u1Name, "")
	f.refused("another user under a grant bound to u1", u2, named.id, f.u2)
	is(t, "u1 under the grant bound to u1", f.like(u1, named.id), http.StatusNoContent)

	team := f.complete(f.peerA, "team")
	f.grant(team, false, "", "")
	f.refused("a team record", u1, team.id, f.u1)

	foreign := f.complete(f.peerA, "public")
	f.grantFrom(f.peerX, foreign)
	f.refused("a grant from an unrelated peer", u1, foreign.id, f.u1)

	expired := f.complete(f.peerA, "public")
	f.grant(expired, false, "", "")
	if _, err := f.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second' WHERE object_uri = $1`, expired.object); err != nil {
		t.Fatal(err)
	}
	f.refused("an expired grant", u1, expired.id, f.u1)

	revoked := f.complete(f.peerA, "public")
	share := f.grant(revoked, false, "", "")
	f.revoke(revoked, share)
	f.refused("a revoked grant", u1, revoked.id, f.u1)

	withdrawn := f.complete(f.peerA, "public")
	f.grant(withdrawn, false, "", "")
	f.withdraw(withdrawn, nil)
	f.refused("a withdrawn record", u1, withdrawn.id, f.u1)

	// Versions: a Like through version 1 is the Like of the asset; once
	// version 2 replaces it, version 1's id is 404 and a Like through
	// version 2 is the same Like (204, nothing new).
	v1 := f.complete(f.peerA, "public")
	f.grant(v1, false, "", "")
	is(t, "u2 likes version 1", f.like(u2, v1.id), http.StatusNoContent)
	v2 := f.supersede(v1, "public")
	f.refused("the superseded version 1", u2, v1.id, f.u2)
	acts, active := f.recorded(f.u2)
	is(t, "u2 likes version 2", f.like(u2, v2.id), http.StatusNoContent)
	if a, n := f.recorded(f.u2); a != acts || n != active {
		t.Fatalf("a Like through version 2 recorded something: %d -> %d activities, %d -> %d active", acts, a, active, n)
	}
	if st, liked := f.state(u2, v2.id); st.status != http.StatusOK || !liked {
		t.Fatalf("u2's state through version 2: %+v liked=%v", st, liked)
	}

	// A disabled peer: every record of it is 404.
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerA.id); err != nil {
		t.Fatal(err)
	}
	f.refused("a disabled peer", u1, v2.id, f.u1)
}

// A revoke committed while the Like waits for the asset's grant rows is
// seen by its second read: 404, nothing recorded. The Like is observed
// blocked on exactly its FOR SHARE of the grants before the revoke
// commits, so the order is deterministic.
func TestLikeReceivedAsset_RevokeDuringGrantLockWait(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	ctx := context.Background()
	r := f.complete(f.peerA, "public")
	share := f.grant(r, false, "", "")
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 FOR UPDATE`,
		r.peer.id, share); err != nil {
		t.Fatal(err)
	}
	done := make(chan answer, 1)
	go func() { done <- f.like(f.signedIn(f.u1, "posts.like"), r.id) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var pid int
		err := f.pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE '%FROM federation_inbound_grants%object_kind = ''asset''%ORDER BY grant_activity_uri FOR SHARE%'`).Scan(&pid)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) || time.Now().After(deadline) {
			t.Fatalf("the Like never blocked on the grant rows: %v", err)
		}
		select {
		case a := <-done:
			t.Fatalf("the Like returned without waiting for the grant rows: %+v", a)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := holder.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, r.peer.id, share); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a := <-done
	is(t, "a Like waiting while the grant is revoked", a, http.StatusNotFound)
	if acts, active := f.recorded(f.u1); acts != 0 || active != 0 {
		t.Fatalf("the refused Like recorded %d activities and %d Likes", acts, active)
	}
}

// The withdrawal: after the grant ends (and through a withdrawn record),
// the caller's own Like is withdrawn once, by one Undo naming the Like and
// addressed to its recipient; a repeat, another user's request and an
// unknown id answer the same 204 and record nothing. A handler with no
// recorder still answers a no-op 204, and refuses (an error) only when a
// Like exists to withdraw. No capability is needed.
func TestUnlikeReceivedAsset_OnceAfterGrantLoss(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	ctx := context.Background()
	r := f.complete(f.peerA, "public")
	share := f.grant(r, false, "", "")
	u1 := f.signedIn(f.u1, "posts.like")
	is(t, "u1 likes", f.like(u1, r.id), http.StatusNoContent)
	likeURI, _ := f.likeOf(f.u1)
	f.revoke(r, share)
	f.withdraw(r, nil)

	// Without a recorder: a no-op is 204; u1's Like is a wiring fault.
	bare := &receivedassets.Handler{Pool: f.pool, Storage: f.svc}
	for _, c := range []struct {
		what string
		ctx  context.Context
		id   uuid.UUID
	}{{"u2 on u1's record", f.signedIn(f.u2), r.id}, {"an unknown id", u1, uuid.New()}} {
		resp, err := bare.UnlikeReceivedAsset(c.ctx, openapi.UnlikeReceivedAssetRequestObject{Id: c.id})
		if err != nil {
			t.Fatalf("%s with no recorder: %v", c.what, err)
		}
		is(t, c.what+" with no recorder", written(t, resp.VisitUnlikeReceivedAssetResponse), http.StatusNoContent)
	}
	if _, err := bare.UnlikeReceivedAsset(u1, openapi.UnlikeReceivedAssetRequestObject{Id: r.id}); err == nil {
		t.Fatal("u1's withdrawal with no recorder succeeded")
	}

	acts, _ := f.recorded(f.u1, f.u2)
	is(t, "u2 on u1's record", f.unlike(f.signedIn(f.u2), r.id), http.StatusNoContent)
	is(t, "an unknown id", f.unlike(u1, uuid.New()), http.StatusNoContent)
	is(t, "anonymous", f.unlike(context.Background(), r.id), http.StatusUnauthorized)
	if a, _ := f.recorded(f.u1, f.u2); a != acts {
		t.Fatalf("no-op withdrawals recorded %d activities", a-acts)
	}
	is(t, "u1 withdraws without posts.like", f.unlike(f.signedIn(f.u1), r.id), http.StatusNoContent)
	is(t, "u1 repeats", f.unlike(u1, r.id), http.StatusNoContent)
	var undos int
	var object, to, undoURI string
	if err := f.pool.QueryRow(ctx, `SELECT count(*), max(object_uri), max(to_uris->>0), max(activity_uri) FROM activities
		 WHERE actor_user_ref = $1 AND activity_type = 'Undo'`, f.u1).Scan(&undos, &object, &to, &undoURI); err != nil {
		t.Fatal(err)
	}
	if undos != 1 || object != likeURI || to != r.peer.url+"/users/alice" {
		t.Fatalf("Undos %d, object %s, to %s; want one naming %s to the recipient", undos, object, to, likeURI)
	}
	var withdrawnBy string
	if err := f.pool.QueryRow(ctx, `SELECT undo_activity_uri FROM federation_received_asset_likes WHERE like_activity_uri = $1 AND withdrawn_at IS NOT NULL`,
		likeURI).Scan(&withdrawnBy); err != nil || withdrawnBy != undoURI {
		t.Fatalf("the Like is withdrawn by %q (%v), want %s", withdrawnBy, err, undoURI)
	}
}

// completeAs is f.complete with the announcement's actor named: a complete,
// verified, pinned public record from p whose actor_uri is actor (a
// record's actor is fixed when it is inserted). object, when given, is the
// record's origin asset URI (also fixed at insert); by default one on p.
func (f *likeFx) completeAs(p peer, actor string, object ...string) record {
	f.t.Helper()
	ctx := context.Background()
	body := make([]byte, 4096)
	_, _ = rand.Read(body)
	copy(body, []byte("\x89PNG\r\n\x1a\n"))
	sum := sha256.Sum256(body)
	r := record{id: uuid.New(), hash: hex.EncodeToString(sum[:]), body: body, peer: p}
	r.object = p.url + "/assets/" + uuid.NewString()
	if len(object) > 0 {
		r.object = object[0]
	}
	temp := storage.PinRef{SubjectType: "ra-test", SubjectID: r.id.String()}
	if _, err := f.svc.UploadOriginal(ctx, bytes.NewReader(body), "image/png", temp); err != nil {
		f.t.Fatal(err)
	}
	f.cleanup = append(f.cleanup, func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, r.hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, r.hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, r.hash)
	})
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO federation_received_assets
			    (id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
			     file_set_sha256, record, sensitivity, signer_key_id)
			  VALUES ($1, $2, $3, $4, $5, gen_random_uuid(), $6, 1, $7, jsonb_build_object('id', $5::text), 'public', 'k')`,
				[]any{r.id, p.id, p.url + "/activities/" + uuid.NewString(), actor, r.object, r.object + "/versions/1", "0000000000000000000000000000000000000000000000000000000000000000"}},
			{`INSERT INTO federation_received_asset_files
			    (received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename)
			  VALUES ($1, 0, 'original', $2, $3, '[]'::jsonb, 'image/png', 'harbour.png')`, []any{r.id, r.hash, len(body)}},
			{`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id) VALUES ($2, 'federation_received_asset', $1::text)`, []any{r.id, r.hash}},
			{`UPDATE storage_objects SET gc_eligible_at = NULL WHERE hash = $1`, []any{r.hash}},
			{`UPDATE federation_received_asset_files SET state = 'verified', verified_at = now(),
			    detected_media_type = 'image/png', detected_by = 'net/http.DetectContentType'
			  WHERE received_asset_id = $1`, []any{r.id}},
			{`UPDATE federation_received_assets SET state = 'complete', completed_at = now(), authorizing_grant_id = gen_random_uuid()
			  WHERE id = $1`, []any{r.id}},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatalf("complete record announced by %s: %v", actor, err)
	}
	if err := f.svc.RemovePin(ctx, temp, r.hash); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// The Like's final decision is made only over grant rows its transaction
// holds. While the Like waits for the asset's grant rows, an ordinary share
// replacement commits: the held grant ends (superseded) and a new live
// grant of the same asset, peer-wide, takes its place. The new grant was
// committed after the Like's locking statement began, so the Like does not
// hold it, and although the record is viewable again through it, the Like
// is refused and records nothing. The next request locks the new grant and
// records the Like. Without the held-set decision the refused request would
// have recorded a Like on the unheld replacement.
func TestLikeReceivedAsset_ReplacementGrantOutsideTheLockIsNotUsed(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	ctx := context.Background()
	r := f.complete(f.peerA, "public")
	old := f.grant(r, false, "", "")
	u1 := f.signedIn(f.u1, "posts.like")
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 FOR UPDATE`,
		r.peer.id, old); err != nil {
		t.Fatal(err)
	}
	done := make(chan answer, 1)
	go func() { done <- f.like(u1, r.id) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var pid int
		err := f.pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE '%FROM federation_inbound_grants%object_kind = ''asset''%ORDER BY grant_activity_uri FOR SHARE%'`).Scan(&pid)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) || time.Now().After(deadline) {
			t.Fatalf("the Like never blocked on the grant rows: %v", err)
		}
		select {
		case a := <-done:
			t.Fatalf("the Like returned without waiting for the grant rows: %+v", a)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// The replacement, as an applied aa:Share superseding the held grant
	// writes it (inboundgrants endGrant, then the new live row), in one
	// transaction.
	replacement := r.peer.url + "/activities/share-" + uuid.NewString()
	if _, err := holder.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'superseded', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, r.peer.id, old); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state, supersedes_activity_uri)
		 VALUES ($1, $2, $3, 'asset', $4, 'view', 'live', $5)`, r.peer.id, replacement, r.peer.url+"/users/alice", r.object, old); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a := <-done
	is(t, "a Like waiting while its grant is replaced", a, http.StatusNotFound)
	if acts, active := f.recorded(f.u1); acts != 0 || active != 0 {
		t.Fatalf("the Like recorded %d activities and %d Likes on a grant it did not hold", acts, active)
	}
	// The record is viewable through the replacement, and the next request
	// decides on it.
	if st, liked := f.state(u1, r.id); st.status != http.StatusOK || liked {
		t.Fatalf("state after the replacement: %+v liked=%v", st, liked)
	}
	is(t, "the next Like, holding the replacement", f.like(u1, r.id), http.StatusNoContent)
	if acts, active := f.recorded(f.u1); acts != 1 || active != 1 {
		t.Fatalf("the next Like recorded %d activities and %d Likes, want 1 and 1", acts, active)
	}
}

// A Like is recorded only for a recipient the outbox can address: the
// record's announcing actor must be a canonical actor of the peer's origin
// (receivedassets.RecipientOK, the rule the asset queue applies). A record
// announced by a same-origin actor URI that is not one is refused, the
// same 404, with nothing recorded and no peer-wide fallback; the reference
// actor (https://<origin>/users/<name>) is accepted.
func TestLikeReceivedAsset_RecipientMustBeACanonicalActor(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	u1 := f.signedIn(f.u1, "posts.like")
	for _, actor := range []string{
		f.peerA.url + "/users/alice/",
		f.peerA.url + "/actors/alice",
		f.peerA.url + "/users/alice?x=1",
		f.peerA.url + "/users",
	} {
		r := f.completeAs(f.peerA, actor)
		f.grant(r, false, "", "")
		if receivedassets.RecipientOK(actor, f.peerA.url) {
			t.Fatalf("RecipientOK accepts %s", actor)
		}
		// Recording is refused; reading the caller's own state follows the
		// viewing rule alone, which the record passes.
		acts, active := f.recorded(f.u1)
		a := f.like(u1, r.id)
		is(t, "a Like of a record announced by "+actor, a, http.StatusNotFound)
		if len(a.body) == 0 || a.body[:len(a.body)-1] != notFoundBody {
			t.Fatalf("a record announced by %s: body %q", actor, a.body)
		}
		if a2, n2 := f.recorded(f.u1); a2 != acts || n2 != active {
			t.Fatalf("a record announced by %s recorded something", actor)
		}
		if st, liked := f.state(u1, r.id); st.status != http.StatusOK || liked {
			t.Fatalf("the state of a record announced by %s: %+v liked=%v", actor, st, liked)
		}
	}
	canonical := f.completeAs(f.peerA, f.peerA.url+"/users/alice")
	f.grant(canonical, false, "", "")
	is(t, "a record announced by the canonical actor", f.like(u1, canonical.id), http.StatusNoContent)
	if _, l := f.likeOf(f.u1); l.to != f.peerA.url+"/users/alice" {
		t.Fatalf("the Like is addressed to %s", l.to)
	}
}
