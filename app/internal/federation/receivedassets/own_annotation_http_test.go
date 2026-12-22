// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	fedpeer "github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

const ownAnnotationsPath = receivedassets.ContributionsPathPrefix + "/annotations"

// sealablePeer stores, on p's peer row, the end-to-end capabilities a
// sealable peer advertises (fedpeer.CapabilitySet.SupportsE2E), enabled and
// connected, as the handshake leaves them.
func (f *annFx) sealablePeer(p peer) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE federation_peers SET enabled = TRUE, status = 'connected',
		capabilities = capabilities || jsonb_build_array($2::text, $3::text, $4::text) WHERE id = $1`,
		p.id, string(fedpeer.CapE2EEncrypted), string(fedpeer.CapNaClBox), string(fedpeer.CapX25519)); err != nil {
		f.t.Fatal(err)
	}
}

// shareOriginal applies an aa:Share of r at scope from r's peer, bound to the
// local user named target when it is set, with or without the original.
func (f *annFx) shareOriginal(r record, scope federation.ShareScope, target string, original bool) string {
	f.t.Helper()
	act := r.peer.url + "/activities/share-" + uuid.NewString()
	var uri string
	if target != "" {
		uri = localBase + "/users/" + target
	}
	if _, err := f.grants.ApplyShare(context.Background(), inboundgrants.Share{
		PeerID: r.peer.id, ActivityURI: act, GrantorActorURI: r.peer.url + "/users/alice",
		ObjectKind: federation.ShareObjectKindAsset, ObjectURI: r.object, Scope: scope, AllowOriginal: original, TargetUserURI: uri,
	}); err != nil {
		f.t.Fatal(err)
	}
	return act
}

func (f *annFx) listOwnAnnotations(ctx context.Context) answer {
	f.t.Helper()
	resp, err := f.lh.ListOwnReceivedAssetAnnotations(ctx, openapi.ListOwnReceivedAssetAnnotationsRequestObject{})
	if err != nil {
		f.t.Fatal(err)
	}
	return writtenAt(f.t, ownAnnotationsPath, resp.VisitListOwnReceivedAssetAnnotationsResponse)
}

func (f *annFx) getOwnAnnotation(ctx context.Context, id uuid.UUID) answer {
	f.t.Helper()
	resp, err := f.lh.GetOwnReceivedAssetAnnotation(ctx, openapi.GetOwnReceivedAssetAnnotationRequestObject{Id: openapi_types.UUID(id)})
	if err != nil {
		f.t.Fatal(err)
	}
	return writtenAt(f.t, ownAnnotationsPath+"/"+id.String(), resp.VisitGetOwnReceivedAssetAnnotationResponse)
}

func (f *annFx) reviseOwnAnnotation(ctx context.Context, id uuid.UUID, expected int64, body openapi.ReceivedAssetAnnotationCreate) answer {
	f.t.Helper()
	resp, err := f.lh.ReviseOwnReceivedAssetAnnotation(ctx, openapi.ReviseOwnReceivedAssetAnnotationRequestObject{Id: openapi_types.UUID(id),
		Body: &openapi.ReviseOwnReceivedAssetAnnotationJSONRequestBody{ExpectedRevision: expected, Annotation: body}})
	if err != nil {
		f.t.Fatal(err)
	}
	return writtenAt(f.t, ownAnnotationsPath+"/"+id.String(), resp.VisitReviseOwnReceivedAssetAnnotationResponse)
}

func (f *annFx) withdrawOwnAnnotation(ctx context.Context, id uuid.UUID) answer {
	f.t.Helper()
	resp, err := f.lh.WithdrawOwnReceivedAssetAnnotation(ctx, openapi.WithdrawOwnReceivedAssetAnnotationRequestObject{Id: openapi_types.UUID(id)})
	if err != nil {
		f.t.Fatal(err)
	}
	return writtenAt(f.t, ownAnnotationsPath+"/"+id.String(), resp.VisitWithdrawOwnReceivedAssetAnnotationResponse)
}

// #1578: the author's own annotation routes. Every answer is no-store. The
// list and one item carry the text as last recorded, the local revision,
// the received record while viewable and can_revise with the measured size
// only while a revision would be recorded; nothing of the studio, peer,
// actor or recipient. A revision needs the capability, a valid body and the
// newest expected revision (409 otherwise, nothing recorded); another user,
// an unknown id, a withdrawn annotation and an ended grant or missing sealed
// route all answer the same 404. The withdrawal is a uniform, repeat-safe
// 204 that needs no grant, and a withdrawn annotation reads back with its
// status only.
func TestOwnAnnotationRoutes(t *testing.T) {
	f := newAnnFx(t)
	f.sealedRoute(true)
	f.sealablePeer(f.peerA)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	ctx2 := f.signedIn(f.u2, "posts.comment")
	r := f.record(f.peerA, 800, 600)
	share := f.share(r, federation.ShareScopeAnnotate, "")
	create, err := f.annotate(ctx1, r, plainText)
	if err != nil {
		t.Fatal(err)
	}
	id := f.createID(create)
	is := func(what string, got answer, status int) {
		t.Helper()
		if got.status != status || got.cache != "no-store" {
			t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, got.status, got.cache, got.body, status)
		}
	}
	item := func(what string, got answer) openapi.OwnReceivedAssetAnnotation {
		t.Helper()
		is(what, got, http.StatusOK)
		var it openapi.OwnReceivedAssetAnnotation
		if err := json.Unmarshal([]byte(got.body), &it); err != nil {
			t.Fatal(err)
		}
		return it
	}
	text := func(s string) openapi.ReceivedAssetAnnotationCreate {
		return openapi.ReceivedAssetAnnotationCreate{Body: s}
	}
	recorded := func() int { return f.annotations(f.u1, f.u2, f.admin) }

	// Anonymous.
	anon := context.Background()
	is("anonymous list", f.listOwnAnnotations(anon), http.StatusUnauthorized)
	is("anonymous read", f.getOwnAnnotation(anon, id), http.StatusUnauthorized)
	is("anonymous revision", f.reviseOwnAnnotation(anon, id, 1, text("x")), http.StatusUnauthorized)
	is("anonymous withdrawal", f.withdrawOwnAnnotation(anon, id), http.StatusUnauthorized)

	got := f.listOwnAnnotations(ctx1)
	is("the list", got, http.StatusOK)
	var page openapi.OwnReceivedAssetAnnotationList
	if err := json.Unmarshal([]byte(got.body), &page); err != nil || len(page.Items) != 1 {
		t.Fatalf("the list: %s", got.body)
	}
	it := page.Items[0]
	if it.Id != id || it.Revision != 1 || it.Withdrawn || it.Body == nil || *it.Body != strings.TrimSpace(plainText.Text) ||
		it.Motivation == nil || *it.Motivation != "commenting" || it.ReceivedAssetId == nil || *it.ReceivedAssetId != r.id ||
		!it.CanRevise || it.OriginalSize == nil || it.OriginalSize.Width != 800 || it.OriginalSize.Height != 600 || it.Region != nil {
		t.Fatalf("the item: %s", got.body)
	}
	for _, leak := range []string{r.peer.url, r.object, f.peerA.id.String(), "/users/alice"} {
		if strings.Contains(got.body, leak) {
			t.Fatalf("the list carries %q: %s", leak, got.body)
		}
	}
	if b := f.listOwnAnnotations(ctx2).body; strings.Contains(b, id.String()) {
		t.Fatalf("another user's list shows it: %s", b)
	}
	is("another user's read", f.getOwnAnnotation(ctx2, id), http.StatusNotFound)
	is("an unknown id", f.getOwnAnnotation(ctx1, uuid.New()), http.StatusNotFound)

	// A revision, then a stale one.
	before := recorded()
	region := openapi.ReceivedAssetAnnotationRegion{X: 0, Y: 0, W: 800, H: 600}
	got = f.reviseOwnAnnotation(ctx1, id, 1, openapi.ReceivedAssetAnnotationCreate{Body: " revised ", Region: &region})
	is("a revision", got, http.StatusAccepted)
	var revised openapi.OwnReceivedAssetAnnotationRevised
	if err := json.Unmarshal([]byte(got.body), &revised); err != nil || revised.Id != id || revised.Revision != 2 || revised.ActivityUri == "" {
		t.Fatalf("the revision answered %s", got.body)
	}
	if it := item("after the revision", f.getOwnAnnotation(ctx1, id)); it.Revision != 2 || *it.Body != "revised" || it.Region == nil || it.Region.W != 800 {
		t.Fatalf("after the revision: %+v", it)
	}
	before++
	refused := func(what string, got answer, status int) {
		t.Helper()
		is(what, got, status)
		if n := recorded(); n != before {
			t.Fatalf("%s recorded: %d -> %d", what, before, n)
		}
	}
	refused("a stale expected revision", f.reviseOwnAnnotation(ctx1, id, 1, text("stale")), http.StatusConflict)
	refused("expected revision 0", f.reviseOwnAnnotation(ctx1, id, 0, text("x")), http.StatusBadRequest)
	refused("a blank body", f.reviseOwnAnnotation(ctx1, id, 2, text("  ")), http.StatusBadRequest)
	refused("a region outside the original", f.reviseOwnAnnotation(ctx1, id, 2, openapi.ReceivedAssetAnnotationCreate{Body: "x",
		Region: &openapi.ReceivedAssetAnnotationRegion{X: 1, Y: 0, W: 800, H: 1}}), http.StatusBadRequest)
	refused("without posts.comment", f.reviseOwnAnnotation(f.signedIn(f.u1), id, 2, text("x")), http.StatusForbidden)
	refused("another user", f.reviseOwnAnnotation(ctx2, id, 2, text("x")), http.StatusNotFound)
	refused("an unknown id", f.reviseOwnAnnotation(ctx1, uuid.New(), 2, text("x")), http.StatusNotFound)
	f.sealedRoute(false)
	refused("no sealed route", f.reviseOwnAnnotation(ctx1, id, 2, text("x")), http.StatusNotFound)
	if it := item("no sealed route", f.getOwnAnnotation(ctx1, id)); it.CanRevise || it.OriginalSize != nil {
		t.Fatalf("without a sealed route the item offers a revision: %+v", it)
	}
	f.sealedRoute(true)

	// The grant ends: no revision, no received record; the withdrawal still goes.
	f.revoke(r, share)
	refused("the grant ended", f.reviseOwnAnnotation(ctx1, id, 2, text("x")), http.StatusNotFound)
	if it := item("the grant ended", f.getOwnAnnotation(ctx1, id)); it.CanRevise || it.ReceivedAssetId != nil || it.OriginalSize != nil || *it.Body != "revised" {
		t.Fatalf("after the grant ended: %+v", it)
	}
	refused("another user's withdrawal", f.withdrawOwnAnnotation(ctx2, id), http.StatusNoContent)
	refused("an unknown withdrawal", f.withdrawOwnAnnotation(ctx1, uuid.New()), http.StatusNoContent)
	is("the withdrawal", f.withdrawOwnAnnotation(f.signedIn(f.u1), id), http.StatusNoContent)
	before++
	refused("the withdrawal again", f.withdrawOwnAnnotation(ctx1, id), http.StatusNoContent)
	got = f.getOwnAnnotation(ctx1, id)
	if it := item("the withdrawn annotation", got); !it.Withdrawn || it.Revision != 3 || it.Body != nil || it.Motivation != nil ||
		it.Region != nil || it.ReceivedAssetId != nil || it.CanRevise || strings.Contains(got.body, "revised") {
		t.Fatalf("the withdrawn annotation reads back as %s", got.body)
	}
	if b := f.listOwnAnnotations(ctx1).body; strings.Contains(b, id.String()) {
		t.Fatalf("the withdrawn annotation is listed: %s", b)
	}
	f.share(r, federation.ShareScopeAnnotate, "")
	refused("a revision after the withdrawal", f.reviseOwnAnnotation(ctx1, id, 3, text("back")), http.StatusNotFound)

	// The list's own refusals.
	limit := 0
	resp, err := f.lh.ListOwnReceivedAssetAnnotations(ctx1, openapi.ListOwnReceivedAssetAnnotationsRequestObject{
		Params: openapi.ListOwnReceivedAssetAnnotationsParams{Limit: &limit}})
	if err != nil {
		t.Fatal(err)
	}
	is("limit 0", writtenAt(t, ownAnnotationsPath, resp.VisitListOwnReceivedAssetAnnotationsResponse), http.StatusBadRequest)
	bad := "not-a-cursor"
	resp, err = f.lh.ListOwnReceivedAssetAnnotations(ctx1, openapi.ListOwnReceivedAssetAnnotationsRequestObject{
		Params: openapi.ListOwnReceivedAssetAnnotationsParams{Cursor: &bad}})
	if err != nil {
		t.Fatal(err)
	}
	is("a malformed cursor", writtenAt(t, ownAnnotationsPath, resp.VisitListOwnReceivedAssetAnnotationsResponse), http.StatusBadRequest)
}

// #1578: the author's list and one annotation answer on the request's one
// read-only transaction alone. With a pool of exactly one connection and a
// genuinely sealable peer (enabled, connected, the stored end-to-end
// capabilities), both complete within a short deadline and offer the
// revision; the route's PeerSealable hook, which in production reads the
// peer registry through the pool, is never asked during these reads.
func TestOwnAnnotationRoutes_OneConnection(t *testing.T) {
	f := newAnnFx(t)
	f.sealedRoute(true)
	f.sealablePeer(f.peerA)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	r := f.record(f.peerA, 800, 600)
	f.share(r, federation.ShareScopeAnnotate, "")
	create, err := f.annotate(ctx1, r, plainText)
	if err != nil {
		t.Fatal(err)
	}
	id := f.createID(create)

	cfg, err := pgxpool.ParseConfig(fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=disable pool_max_conns=1",
		env("AA_DB_HOST", "postgres"), env("AA_DB_PORT", "5432"), env("AA_DB_USER", "artist_alley"),
		os.Getenv("AA_DB_PASSWORD"), env("AA_DB_NAME", "artist_alley")))
	if err != nil {
		t.Fatal(err)
	}
	one, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	var asked atomic.Int32
	h := &receivedassets.Handler{Pool: one, Storage: f.svc, SiteBaseURL: f.lh.SiteBaseURL, Activities: f.lh.Activities,
		SealedTransport: func() bool { return true },
		// As production's: a second read through the same pool.
		PeerSealable: func(ctx context.Context, p uuid.UUID) bool {
			asked.Add(1)
			var ok bool
			return one.QueryRow(ctx, `SELECT enabled FROM federation_peers WHERE id = $1`, p).Scan(&ok) == nil && ok
		}}
	ctx, cancel := context.WithTimeout(ctx1, 10*time.Second)
	defer cancel()

	list, err := h.ListOwnReceivedAssetAnnotations(ctx, openapi.ListOwnReceivedAssetAnnotationsRequestObject{})
	if err != nil {
		t.Fatalf("the list on one connection: %v", err)
	}
	page, ok := list.(openapi.ListOwnReceivedAssetAnnotations200JSONResponse)
	if !ok || len(page.Body.Items) != 1 || page.Body.Items[0].Id != id || !page.Body.Items[0].CanRevise || page.Body.Items[0].OriginalSize == nil {
		t.Fatalf("the list on one connection: %#v", list)
	}
	one1, err := h.GetOwnReceivedAssetAnnotation(ctx, openapi.GetOwnReceivedAssetAnnotationRequestObject{Id: openapi_types.UUID(id)})
	if err != nil {
		t.Fatalf("the read on one connection: %v", err)
	}
	if it, ok := one1.(openapi.GetOwnReceivedAssetAnnotation200JSONResponse); !ok || !it.Body.CanRevise {
		t.Fatalf("the read on one connection: %#v", one1)
	}
	if n := asked.Load(); n != 0 {
		t.Fatalf("the reads asked the pool-backed PeerSealable %d times", n)
	}
	if ctx.Err() != nil {
		t.Fatal("the reads ran into the deadline")
	}
}

// #1578: a caller who may revise the text (a live annotate grant without the
// original) but may not receive the original is offered no rectangle and
// keeps the recorded one: a revision with the same region is recorded and
// keeps it, while none in its place or another one is refused (400) with
// nothing recorded. Once a distinct grant also admits the caller to the
// original, the size is offered and the region may change.
func TestOwnAnnotationRoutes_RegionNeedsTheOriginal(t *testing.T) {
	f := newAnnFx(t)
	f.sealedRoute(true)
	f.sealablePeer(f.peerA)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	r := f.record(f.peerA, 800, 600)
	f.shareOriginal(r, federation.ShareScopeAnnotate, "", false)
	create, err := f.annotate(ctx1, r, receivedassets.AnnotationInput{Text: "the left tower", Region: &receivedassets.AnnotationRegion{X: 10, Y: 20, W: 30, H: 40}})
	if err != nil {
		t.Fatal(err)
	}
	id := f.createID(create)
	read := func(what string) openapi.OwnReceivedAssetAnnotation {
		t.Helper()
		got := f.getOwnAnnotation(ctx1, id)
		if got.status != http.StatusOK || got.cache != "no-store" {
			t.Fatalf("%s: %d %q %s", what, got.status, got.cache, got.body)
		}
		var it openapi.OwnReceivedAssetAnnotation
		if err := json.Unmarshal([]byte(got.body), &it); err != nil {
			t.Fatal(err)
		}
		return it
	}
	it := read("without the original")
	if !it.CanRevise || it.OriginalSize != nil || it.Region == nil || it.Region.X != 10 || it.Region.W != 30 {
		t.Fatalf("without the original: %+v", it)
	}
	same := openapi.ReceivedAssetAnnotationRegion{X: 10, Y: 20, W: 30, H: 40}
	if got := f.reviseOwnAnnotation(ctx1, id, 1, openapi.ReceivedAssetAnnotationCreate{Body: "the left tower, leaning", Region: &same}); got.status != http.StatusAccepted {
		t.Fatalf("a text edit keeping the region: %d %s", got.status, got.body)
	}
	if it := read("after the text edit"); it.Revision != 2 || it.Region == nil || it.Region.H != 40 || *it.Body != "the left tower, leaning" {
		t.Fatalf("after the text edit: %+v", it)
	}
	before := f.annotations(f.u1, f.u2, f.admin)
	for what, region := range map[string]*openapi.ReceivedAssetAnnotationRegion{
		"no region in place of the recorded one": nil,
		"another region":                         {X: 0, Y: 0, W: 800, H: 600},
	} {
		got := f.reviseOwnAnnotation(ctx1, id, 2, openapi.ReceivedAssetAnnotationCreate{Body: "x", Region: region})
		if got.status != http.StatusBadRequest || got.cache != "no-store" || !strings.Contains(got.body, "original") {
			t.Fatalf("%s: %d %q %s", what, got.status, got.cache, got.body)
		}
		if n := f.annotations(f.u1, f.u2, f.admin); n != before {
			t.Fatalf("%s recorded", what)
		}
	}

	// A distinct grant, bound to u1, admits the original: the size is
	// offered and the region may change.
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT username FROM "user" WHERE ref = $1`, f.u1).Scan(&name); err != nil {
		t.Fatal(err)
	}
	f.shareOriginal(r, federation.ShareScopeView, name, true)
	if it := read("with the original"); !it.CanRevise || it.OriginalSize == nil || it.OriginalSize.Width != 800 {
		t.Fatalf("with the original: %+v", it)
	}
	if got := f.reviseOwnAnnotation(ctx1, id, 2, openapi.ReceivedAssetAnnotationCreate{Body: "the whole view"}); got.status != http.StatusAccepted {
		t.Fatalf("a region change with the original: %d %s", got.status, got.body)
	}
	if it := read("after the region change"); it.Revision != 3 || it.Region != nil {
		t.Fatalf("after the region change: %+v", it)
	}
}
