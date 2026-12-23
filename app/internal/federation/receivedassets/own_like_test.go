// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a signed-in user's own list of Likes of received assets and the
// withdrawal of one by its Like record id, against a live database, the
// production inbound grant record and the production activities writer.
// Skips without AA_DB_PASSWORD.

package receivedassets_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// ownLikes is GET .../received-asset-contributions/likes as written, with
// its items' ids and the next cursor when the answer is 200. Every item must
// carry exactly id and liked_at.
func (f *likeFx) ownLikes(ctx context.Context, limit *int, cursor *string) (answer, []string, string) {
	f.t.Helper()
	resp, err := f.lh.ListOwnReceivedAssetLikes(ctx, openapi.ListOwnReceivedAssetLikesRequestObject{
		Params: openapi.ListOwnReceivedAssetLikesParams{Limit: limit, Cursor: cursor}})
	if err != nil {
		f.t.Fatal(err)
	}
	a := writtenAt(f.t, receivedassets.ContributionsPathPrefix+"/likes", resp.VisitListOwnReceivedAssetLikesResponse)
	if a.status != http.StatusOK {
		return a, nil, ""
	}
	var page struct {
		Items []map[string]any `json:"items"`
		Next  string           `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(a.body), &page); err != nil {
		f.t.Fatalf("list body %q: %v", a.body, err)
	}
	var top map[string]any
	_ = json.Unmarshal([]byte(a.body), &top)
	for k := range top {
		if k != "items" && k != "next_cursor" {
			f.t.Fatalf("the list carries %q beside its items", k)
		}
	}
	ids := []string{}
	for _, it := range page.Items {
		keys := make([]string, 0, len(it))
		for k := range it {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != "id,liked_at" {
			f.t.Fatalf("a list item carries %v, want only id and liked_at", keys)
		}
		ids = append(ids, it["id"].(string))
	}
	return a, ids, page.Next
}

// withdrawOwn is DELETE .../received-asset-contributions/likes/{id} as
// written, through h.
func (f *likeFx) withdrawOwn(h *receivedassets.Handler, ctx context.Context, id uuid.UUID) (answer, error) {
	f.t.Helper()
	resp, err := h.WithdrawOwnReceivedAssetLike(ctx, openapi.WithdrawOwnReceivedAssetLikeRequestObject{Id: id})
	if err != nil {
		return answer{}, err
	}
	return writtenAt(f.t, receivedassets.ContributionsPathPrefix+"/likes/"+id.String(), resp.VisitWithdrawOwnReceivedAssetLikeResponse), nil
}

// likeID is the id of user's newest Like row of r's asset.
func (f *likeFx) likeID(user int64, r record) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM federation_received_asset_likes
		 WHERE actor_user_ref = $1 AND peer_id = $2 AND origin_asset_uri = $3 ORDER BY liked_at DESC, id DESC LIMIT 1`,
		user, r.peer.id, r.object).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// undos counts the Undo activities user recorded.
func (f *likeFx) undos(user int64) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Undo'`, user).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// active is whether Like row id is not withdrawn.
func (f *likeFx) active(id uuid.UUID) bool {
	f.t.Helper()
	var a bool
	if err := f.pool.QueryRow(context.Background(), `SELECT withdrawn_at IS NULL FROM federation_received_asset_likes WHERE id = $1`, id).Scan(&a); err != nil {
		f.t.Fatal(err)
	}
	return a
}

// Each of two accounts lists only their own Likes of received assets that
// are not withdrawn, newest first by liked_at then id, each item only an id
// and a time, with no count, asset, peer or recipient. Paging follows the
// cursor; the list needs no capability and no access to any asset (after
// the grants end and a record is gone it is unchanged). A bad limit or
// cursor is 400 and anonymous 401, every answer no-store.
func TestListOwnReceivedAssetLikes_AuthorOnlyAndPaging(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	ctx := context.Background()
	u1, u2 := f.signedIn(f.u1, "posts.like"), f.signedIn(f.u2, "posts.like")
	var recs []record
	var shares []string
	for i := 0; i < 3; i++ {
		r := f.complete(f.peerA, "public")
		shares = append(shares, f.grant(r, false, "", ""))
		recs = append(recs, r)
		is(t, "u1 likes", f.like(u1, r.id), http.StatusNoContent)
	}
	is(t, "u2 likes the first", f.like(u2, recs[0].id), http.StatusNoContent)
	// u1's Like of a fourth asset is withdrawn: never listed.
	gone := f.complete(f.peerA, "public")
	f.grant(gone, false, "", "")
	is(t, "u1 likes a fourth", f.like(u1, gone.id), http.StatusNoContent)
	is(t, "u1 withdraws it on its page", f.unlike(u1, gone.id), http.StatusNoContent)

	want := func(user int64) []string {
		rows, err := f.pool.Query(ctx, `SELECT id FROM federation_received_asset_likes WHERE actor_user_ref = $1 AND withdrawn_at IS NULL
			 ORDER BY liked_at DESC, id DESC`, user)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id.String())
		}
		return out
	}
	w1, w2 := want(f.u1), want(f.u2)
	if len(w1) != 3 || len(w2) != 1 {
		t.Fatalf("active Likes u1 %d, u2 %d; want 3 and 1", len(w1), len(w2))
	}
	check := func(what string, ctx context.Context, want []string) {
		t.Helper()
		a, ids, next := f.ownLikes(ctx, nil, nil)
		is(t, what, a, http.StatusOK)
		if strings.Join(ids, ",") != strings.Join(want, ",") || next != "" {
			t.Fatalf("%s: %v (next %q), want %v", what, ids, next, want)
		}
	}
	check("u1's list", u1, w1)
	check("u2's list", u2, w2)

	// Paging: two, then the rest.
	two := 2
	a, ids, next := f.ownLikes(u1, &two, nil)
	is(t, "page 1", a, http.StatusOK)
	if strings.Join(ids, ",") != strings.Join(w1[:2], ",") || next == "" {
		t.Fatalf("page 1: %v next %q, want %v and a cursor", ids, next, w1[:2])
	}
	a, ids, next2 := f.ownLikes(u1, &two, &next)
	is(t, "page 2", a, http.StatusOK)
	if strings.Join(ids, ",") != w1[2] || next2 != "" {
		t.Fatalf("page 2: %v next %q, want [%s] and no cursor", ids, next2, w1[2])
	}

	// No capability, no access: the grants end, a record is gone.
	for i, r := range recs {
		f.revoke(r, shares[i])
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM federation_received_assets WHERE id = $1`, recs[1].id); err != nil {
		t.Fatal(err)
	}
	check("u1's list without capability after access loss", f.signedIn(f.u1), w1)

	for _, c := range []struct {
		what   string
		limit  int
		cursor string
	}{{"limit 0", 0, ""}, {"limit 201", 201, ""}, {"a malformed cursor", 1, "not-a-cursor"}} {
		l, cur := c.limit, c.cursor
		a, _, _ := f.ownLikes(u1, &l, &cur)
		is(t, c.what, a, http.StatusBadRequest)
	}
	a, _, _ = f.ownLikes(context.Background(), nil, nil)
	is(t, "anonymous", a, http.StatusUnauthorized)
}

// A Like is withdrawn by its record id after the grant ended, the record was
// withdrawn and then physically removed, by its author without any
// capability: one Undo naming the Like, addressed to its recorded
// recipient, recorded with the withdrawn marker. Another user's request, an
// unknown id, a repeat and anonymous record nothing; without a recorder a
// no-op still answers 204 and a real withdrawal fails with nothing
// recorded. The asset page's route, keyed by the record, has nothing left
// to name and records nothing.
func TestWithdrawOwnReceivedAssetLike_AfterAccessLossAndUniformNoOps(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	ctx := context.Background()
	r := f.complete(f.peerA, "public")
	share := f.grant(r, false, "", "")
	u1, u2 := f.signedIn(f.u1, "posts.like"), f.signedIn(f.u2, "posts.like")
	is(t, "u1 likes", f.like(u1, r.id), http.StatusNoContent)
	is(t, "u2 likes", f.like(u2, r.id), http.StatusNoContent)
	likeURI, _ := f.likeOf(f.u1)
	id, other := f.likeID(f.u1, r), f.likeID(f.u2, r)
	f.revoke(r, share)
	f.withdraw(r, nil)
	if _, err := f.pool.Exec(ctx, `DELETE FROM federation_received_assets WHERE id = $1`, r.id); err != nil {
		t.Fatal(err)
	}

	bare := &receivedassets.Handler{Pool: f.pool, Storage: f.svc}
	for _, c := range []struct {
		what string
		ctx  context.Context
		id   uuid.UUID
	}{{"u2 on u1's Like", u2, id}, {"an unknown id", u1, uuid.New()}} {
		a, err := f.withdrawOwn(bare, c.ctx, c.id)
		if err != nil {
			t.Fatalf("%s with no recorder: %v", c.what, err)
		}
		is(t, c.what+" with no recorder", a, http.StatusNoContent)
	}
	if _, err := f.withdrawOwn(bare, u1, id); err == nil {
		t.Fatal("u1's withdrawal with no recorder succeeded")
	}
	if !f.active(id) || f.undos(f.u1) != 0 {
		t.Fatal("the failed withdrawal changed the Like or recorded an Undo")
	}

	acts, _ := f.recorded(f.u1, f.u2)
	for _, c := range []struct {
		what string
		ctx  context.Context
		id   uuid.UUID
		want int
	}{{"u2 on u1's Like", u2, id, http.StatusNoContent}, {"an unknown id", u1, uuid.New(), http.StatusNoContent},
		{"u1 names the record id", u1, r.id, http.StatusNoContent}, {"anonymous", context.Background(), id, http.StatusUnauthorized}} {
		a, err := f.withdrawOwn(f.lh, c.ctx, c.id)
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		is(t, c.what, a, c.want)
		if c.want == http.StatusNoContent && a.body != "" {
			t.Fatalf("%s: body %q, want none", c.what, a.body)
		}
	}
	is(t, "the asset page's route on the removed record", f.unlike(u1, r.id), http.StatusNoContent)
	if a, _ := f.recorded(f.u1, f.u2); a != acts {
		t.Fatalf("no-op withdrawals recorded %d activities", a-acts)
	}

	a, err := f.withdrawOwn(f.lh, f.signedIn(f.u1), id)
	if err != nil {
		t.Fatal(err)
	}
	is(t, "u1 withdraws without posts.like", a, http.StatusNoContent)
	if a, err = f.withdrawOwn(f.lh, u1, id); err != nil {
		t.Fatal(err)
	}
	is(t, "u1 repeats", a, http.StatusNoContent)
	var n int
	var object, to, undoURI string
	if err := f.pool.QueryRow(ctx, `SELECT count(*), max(object_uri), max(to_uris->>0), max(activity_uri) FROM activities
		 WHERE actor_user_ref = $1 AND activity_type = 'Undo'`, f.u1).Scan(&n, &object, &to, &undoURI); err != nil {
		t.Fatal(err)
	}
	if n != 1 || object != likeURI || to != r.peer.url+"/users/alice" {
		t.Fatalf("Undos %d, object %s, to %s; want one naming %s to the recipient", n, object, to, likeURI)
	}
	var withdrawnBy string
	if err := f.pool.QueryRow(ctx, `SELECT undo_activity_uri FROM federation_received_asset_likes WHERE id = $1 AND withdrawn_at IS NOT NULL`,
		id).Scan(&withdrawnBy); err != nil || withdrawnBy != undoURI {
		t.Fatalf("the Like is withdrawn by %q (%v), want %s", withdrawnBy, err, undoURI)
	}
	if !f.active(other) || f.undos(f.u2) != 0 {
		t.Fatal("u2's Like did not stay")
	}
	if _, ids, _ := f.ownLikes(u1, nil, nil); len(ids) != 0 {
		t.Fatalf("u1's list after the withdrawal: %v", ids)
	}
	if _, ids, _ := f.ownLikes(u2, nil, nil); len(ids) != 1 || ids[0] != other.String() {
		t.Fatalf("u2's list after u1's withdrawal: %v", ids)
	}
}

// An earlier Like's id never withdraws a Like recorded later for the same
// asset: after the first Like is withdrawn on the asset's page and the asset
// is liked again, the first id is a no-op and the new Like stays; the new
// id then withdraws only the new Like, and another user's Like of the same
// asset stays.
func TestWithdrawOwnReceivedAssetLike_AnObsoleteIDNeverWithdrawsANewerLike(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	r := f.complete(f.peerA, "public")
	f.grant(r, false, "", "")
	u1, u2 := f.signedIn(f.u1, "posts.like"), f.signedIn(f.u2, "posts.like")
	is(t, "u2 likes", f.like(u2, r.id), http.StatusNoContent)
	is(t, "u1 likes", f.like(u1, r.id), http.StatusNoContent)
	first := f.likeID(f.u1, r)
	is(t, "u1 withdraws on the asset's page", f.unlike(u1, r.id), http.StatusNoContent)
	is(t, "u1 likes again", f.like(u1, r.id), http.StatusNoContent)
	second := f.likeID(f.u1, r)
	if second == first {
		t.Fatal("the second Like reused the first row")
	}
	acts, _ := f.recorded(f.u1)
	a, err := f.withdrawOwn(f.lh, u1, first)
	if err != nil {
		t.Fatal(err)
	}
	is(t, "the obsolete id", a, http.StatusNoContent)
	if a2, _ := f.recorded(f.u1); a2 != acts || !f.active(second) {
		t.Fatalf("the obsolete id recorded %d activities or withdrew the new Like", a2-acts)
	}
	if _, ids, _ := f.ownLikes(u1, nil, nil); len(ids) != 1 || ids[0] != second.String() {
		t.Fatalf("u1's list: %v, want [%s]", ids, second)
	}
	if a, err = f.withdrawOwn(f.lh, u1, second); err != nil {
		t.Fatal(err)
	}
	is(t, "the new id", a, http.StatusNoContent)
	if f.active(second) || f.undos(f.u1) != 2 {
		t.Fatalf("the new Like active %v, Undos %d; want withdrawn and two Undos (one per Like)", f.active(second), f.undos(f.u1))
	}
	if !f.active(f.likeID(f.u2, r)) {
		t.Fatal("u2's Like did not stay")
	}
}

// The asset page's withdrawal (keyed by the record) and the own-list
// withdrawal (keyed by the Like id) lock the same Like row. With that row
// held, one request through each waits on it; once it is released both
// answer 204, exactly one Undo is recorded and the Like is withdrawn once.
func TestWithdrawOwnReceivedAssetLike_ConcurrentWithTheAssetPageRoute(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	ctx := context.Background()
	r := f.complete(f.peerA, "public")
	f.grant(r, false, "", "")
	u1 := f.signedIn(f.u1, "posts.like")
	is(t, "u1 likes", f.like(u1, r.id), http.StatusNoContent)
	id := f.likeID(f.u1, r)

	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM federation_received_asset_likes WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	type result struct {
		what string
		a    answer
		err  error
	}
	done := make(chan result, 2)
	go func() {
		resp, err := f.lh.UnlikeReceivedAsset(u1, openapi.UnlikeReceivedAssetRequestObject{Id: r.id})
		if err != nil {
			done <- result{"the asset page's route", answer{}, err}
			return
		}
		done <- result{"the asset page's route", writtenAt(t, receivedassets.PathPrefix+"/"+r.id.String()+"/like", resp.VisitUnlikeReceivedAssetResponse), nil}
	}()
	go func() {
		a, err := f.withdrawOwn(f.lh, u1, id)
		done <- result{"the own-list route", a, err}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		// Both lock statements open with the same select list (lockLike),
		// which no other statement shares.
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE 'SELECT l.id, l.like_activity_uri, l.recipient_uri%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d withdrawals waiting on the Like's row, want 2", waiting)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		res := <-done
		if res.err != nil || res.a.status != http.StatusNoContent || res.a.cache != "no-store" {
			t.Fatalf("%s: %+v %v", res.what, res.a, res.err)
		}
	}
	if n := f.undos(f.u1); n != 1 {
		t.Fatalf("concurrent withdrawals recorded %d Undos, want 1", n)
	}
	var withdrawn int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_asset_likes WHERE actor_user_ref = $1 AND withdrawn_at IS NOT NULL`,
		f.u1).Scan(&withdrawn); err != nil || withdrawn != 1 {
		t.Fatalf("%d withdrawn Likes (%v), want 1", withdrawn, err)
	}
}

// NoStore covers the own Like routes under the contributions prefix.
func TestNoStore_OwnLikeRoutes(t *testing.T) {
	for _, path := range []string{receivedassets.ContributionsPathPrefix + "/likes", receivedassets.ContributionsPathPrefix + "/likes/" + uuid.NewString()} {
		a := writtenAt(t, path, func(w http.ResponseWriter) error { w.WriteHeader(http.StatusUnauthorized); return nil })
		if a.cache != "no-store" {
			t.Fatalf("%s: Cache-Control %q, want no-store", path, a.cache)
		}
	}
}
