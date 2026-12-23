// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetingest"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/iiif/presentation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// annFx is the Like fixture with annotation helpers.
type annFx struct{ *likeFx }

func newAnnFx(t *testing.T) *annFx {
	f := &annFx{newLikeFx(t)}
	f.cleanActivities(f.u1, f.u2, f.admin)
	return f
}

// recOpts shapes a record as the receiver core would have written it (a
// complete record is never changed afterwards, only superseded or
// withdrawn): its tier, the asset's mature claim, its signed version's
// spelling, an origin asset id other than the one its URI names, a second
// original, and the measured size of its original.
type recOpts struct {
	sensitivity    string
	mature         bool
	versionSuffix  string
	mismatchID     bool
	secondOriginal bool
	geometry       []int
}

// record is a complete public received record from p, measured when
// geometry is given.
func (f *annFx) record(p peer, geometry ...int) record {
	return f.recordWith(p, recOpts{geometry: geometry})
}

// recordWith writes a complete received record from p for fresh bytes in
// one transaction, as the fixture's complete does (pending, its file set,
// pinned, verified and measured, then complete), shaped by o.
func (f *annFx) recordWith(p peer, o recOpts) record {
	f.t.Helper()
	ctx := context.Background()
	body := make([]byte, 4096)
	_, _ = rand.Read(body)
	copy(body, []byte("\x89PNG\r\n\x1a\n"))
	sum := sha256.Sum256(body)
	assetID := uuid.New()
	r := record{id: uuid.New(), hash: hex.EncodeToString(sum[:]), body: body, peer: p, object: p.url + "/assets/" + assetID.String()}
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
	sensitivity := o.sensitivity
	if sensitivity == "" {
		sensitivity = "public"
	}
	suffix := o.versionSuffix
	if suffix == "" {
		suffix = "/versions/1"
	}
	originID := assetID
	if o.mismatchID {
		originID = uuid.New()
	}
	member := fmt.Sprintf(`{"id":%q,"rights":"http://rightsstatements.org/vocab/InC/1.0/","description":{"title":"Harbour at dusk"},"mature":%v}`, r.object, o.mature)
	var w, h *int
	var by *string
	if len(o.geometry) == 2 {
		gb := assetingest.GeometryBy
		w, h, by = &o.geometry[0], &o.geometry[1], &gb
	}
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		qs := []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO federation_received_assets
				(id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
				 file_set_sha256, record, sensitivity, signer_key_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8, $9::jsonb, $10, 'k')`,
				[]any{r.id, p.id, p.url + "/activities/" + uuid.NewString(), p.url + "/users/alice", r.object, originID,
					r.object + suffix, strings.Repeat("0", 64), member, sensitivity}},
			{`INSERT INTO federation_received_asset_files
				(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename)
				VALUES ($1, 0, 'original', $2, $3, '[]'::jsonb, 'image/png', 'harbour.png')`, []any{r.id, r.hash, len(body)}},
		}
		if o.secondOriginal {
			qs = append(qs, struct {
				sql  string
				args []any
			}{`INSERT INTO federation_received_asset_files
				(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename)
				VALUES ($1, 1, 'original', $2, $3, '[]'::jsonb, 'image/png', 'harbour-2.png')`, []any{r.id, r.hash, len(body)}})
		}
		qs = append(qs, []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id) VALUES ($2, 'federation_received_asset', $1::text)`, []any{r.id, r.hash}},
			{`UPDATE storage_objects SET gc_eligible_at = NULL WHERE hash = $1`, []any{r.hash}},
			{`UPDATE federation_received_asset_files SET state = 'verified', verified_at = now(),
			    detected_media_type = 'image/png', detected_by = 'net/http.DetectContentType',
			    pixel_width = $2, pixel_height = $3, geometry_by = $4
			  WHERE received_asset_id = $1`, []any{r.id, w, h, by}},
			{`UPDATE federation_received_assets SET state = 'complete', completed_at = now(), authorizing_grant_id = gen_random_uuid()
			  WHERE id = $1`, []any{r.id}},
		}...)
		for _, q := range qs {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatalf("record: %v", err)
	}
	if err := f.svc.RemovePin(ctx, temp, r.hash); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// supersede replaces r with a complete successor version of the same asset
// and bytes, as the receiver core does when a successor arrives: the
// successor written, verified, pinned and completed, and r superseded, in
// one transaction.
func (f *annFx) supersede(r record) {
	f.t.Helper()
	ctx := context.Background()
	next := uuid.New()
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		for _, q := range []string{
			`INSERT INTO federation_received_assets (id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
		    file_set_sha256, record, sensitivity, signer_key_id, signer_actor_uri, predecessor_version_uri)
		 SELECT $2, peer_id, activity_uri || '#successor', actor_uri, origin_asset_uri, origin_asset_id,
		        origin_asset_uri || '/versions/' || (version_number + 1), version_number + 1,
		        file_set_sha256, record, sensitivity, signer_key_id, signer_actor_uri, version_uri
		   FROM federation_received_assets WHERE id = $1`,
			`INSERT INTO federation_received_asset_files (received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type,
		    declared_original_filename)
		 SELECT $2, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename
		   FROM federation_received_asset_files WHERE received_asset_id = $1 AND role = 'original'`,
			`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id)
		 SELECT DISTINCT object_hash, 'federation_received_asset', received_asset_id::text FROM federation_received_asset_files
			  WHERE received_asset_id = $2 AND $1::uuid IS NOT NULL`,
			`UPDATE federation_received_asset_files s SET state = 'verified', verified_at = now(), detected_media_type = o.detected_media_type,
		    detected_by = o.detected_by
		   FROM federation_received_asset_files o
		  WHERE s.received_asset_id = $2 AND o.received_asset_id = $1 AND o.position = s.position`,
			`UPDATE federation_received_assets SET state = 'superseded', superseded_at = now() WHERE id = $1 AND $2::uuid IS NOT NULL`,
			`UPDATE federation_received_assets SET state = 'complete', completed_at = now(),
		    authorizing_grant_id = (SELECT authorizing_grant_id FROM federation_received_assets WHERE id = $1), predecessor_id = $1
		  WHERE id = $2`,
		} {
			if _, err := tx.Exec(ctx, q, r.id, next); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatalf("supersede: %v", err)
	}
	f.cleanup = append(f.cleanup, func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM storage_pins WHERE pin_subject_id = $1`, next.String())
	})
}

// matureNow records a newer flags revision of r from its peer marking the
// asset mature, as the receiver keeps an Update of the asset's flags.
func (f *annFx) matureNow(r record) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO federation_received_asset_revisions
		(peer_id, origin_asset_uri, activity_uri, activity_type, actor_uri, published, version_uri, file_set_sha256, mature, record)
		VALUES ($1, $2, $3, 'Update', $4, now(), $5, $6, TRUE, '{}'::jsonb)`,
		r.peer.id, r.object, r.peer.url+"/activities/"+uuid.NewString(), r.peer.url+"/users/alice", r.object+"/versions/1", strings.Repeat("0", 64)); err != nil {
		f.t.Fatal(err)
	}
}

// share applies an aa:Share of r at scope from r's peer, bound to the
// local user named target when it is set.
func (f *annFx) share(r record, scope federation.ShareScope, target string) string {
	f.t.Helper()
	act := r.peer.url + "/activities/share-" + uuid.NewString()
	var uri string
	if target != "" {
		uri = localBase + "/users/" + target
	}
	if _, err := f.grants.ApplyShare(context.Background(), inboundgrants.Share{
		PeerID: r.peer.id, ActivityURI: act, GrantorActorURI: r.peer.url + "/users/alice",
		ObjectKind: federation.ShareObjectKindAsset, ObjectURI: r.object, Scope: scope, AllowOriginal: true, TargetUserURI: uri,
	}); err != nil {
		f.t.Fatal(err)
	}
	return act
}

func (f *annFx) annotate(ctx context.Context, r record, in receivedassets.AnnotationInput) (string, error) {
	return f.lh.AnnotateReceivedAsset(ctx, r.id, in)
}

// annotations counts the aa:Annotation activities of users.
func (f *annFx) annotations(users ...int64) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activities WHERE activity_type = 'aa:Annotation' AND actor_user_ref = ANY($1)`,
		users).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// refused fails unless the request answers want and records nothing.
func (f *annFx) refused(what string, ctx context.Context, r record, in receivedassets.AnnotationInput, want error) {
	f.t.Helper()
	before := f.annotations(f.u1, f.u2, f.admin)
	if _, err := f.annotate(ctx, r, in); !errors.Is(err, want) {
		f.t.Fatalf("%s: %v, want %v", what, err, want)
	}
	if n := f.annotations(f.u1, f.u2, f.admin); n != before {
		f.t.Fatalf("%s recorded an annotation: %d -> %d", what, before, n)
	}
}

// recordedActivity is an annotation's activity row as recorded.
type recordedActivity struct {
	Kind, Object, Actor string
	To                  []string
	ActorRef            int64
	Payload             map[string]json.RawMessage
	RawPayload          []byte
}

func (f *annFx) activity(uri string) recordedActivity {
	f.t.Helper()
	var a recordedActivity
	var to []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT object_kind, object_uri, actor_uri, to_uris, actor_user_ref, payload
		  FROM activities WHERE activity_uri = $1 AND activity_type = 'aa:Annotation' AND object_local_id IS NULL`, uri).
		Scan(&a.Kind, &a.Object, &a.Actor, &to, &a.ActorRef, &a.RawPayload); err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(to, &a.To); err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(a.RawPayload, &a.Payload); err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *annFx) canvasOf(r record) string {
	return presentation.AssetCanvasURI(r.peer.url, uuid.MustParse(r.object[strings.LastIndex(r.object, "/")+1:]))
}

var plainText = receivedassets.AnnotationInput{Text: "  the horizon is tilted  "}

// #1578: a holder with a live direct grant at annotate scope records one
// aa:Annotation of the received asset: the origin's canonical canvas, the
// record's exact signed version and original, addressed to the record's
// peer and announcing actor, with no local id on the object.
func TestAnnotateReceivedAsset_WholeCanvasAndRegion(t *testing.T) {
	f := newAnnFx(t)
	r := f.record(f.peerA, 800, 600)
	f.share(r, federation.ShareScopeAnnotate, "")
	ctx := f.signedIn(f.u1, "posts.comment")

	uri, err := f.annotate(ctx, r, plainText)
	if err != nil {
		t.Fatal(err)
	}
	a := f.activity(uri)
	if a.Kind != "asset" || a.Object != r.object || a.Actor != localBase+"/users/"+f.u1Name || a.ActorRef != f.u1 ||
		len(a.To) != 1 || a.To[0] != r.peer.url+"/users/alice" {
		t.Fatalf("recorded %+v", a)
	}
	var peerID, target, received string
	_ = json.Unmarshal(a.Payload["target_peer_id"], &peerID)
	_ = json.Unmarshal(a.Payload["target_uri"], &target)
	_ = json.Unmarshal(a.Payload["target_received_asset_id"], &received)
	if peerID != r.peer.id.String() || target != r.object || received != r.id.String() || string(a.Payload[receivedassets.AnnotationMatureKey]) != "false" {
		t.Fatalf("local payload %s", a.RawPayload)
	}
	ann, err := federation.ParseArchivalAnnotation(a.Payload[federation.CanvasAnnotationMemberKey])
	if err != nil || ann.Target.Source != f.canvasOf(r) || ann.Target.Selector != nil || ann.Body.Value != "the horizon is tilted" ||
		ann.Motivation != "commenting" || ann.Body.Format != "text/plain" {
		t.Fatalf("annotation %s (%v)", a.Payload[federation.CanvasAnnotationMemberKey], err)
	}
	n, h, err := federation.ParseArchivalAnnotationMedia(a.Payload[federation.CanvasAnnotationMediaKey], r.object)
	if err != nil || n != 1 || h != r.hash {
		t.Fatalf("media %s: %d %s %v", a.Payload[federation.CanvasAnnotationMediaKey], n, h, err)
	}
	// The pair as recorded is exactly what the receiver checks (§17.5).
	if err := federation.ValidateArchivalMembers(&federation.Envelope{Type: federation.ActivityAAAnnotation, Object: a.Object,
		Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotation: a.Payload[federation.CanvasAnnotationMemberKey],
			federation.MemberArchivalAnnotationMedia: a.Payload[federation.CanvasAnnotationMediaKey]}}, true); err != nil {
		t.Fatal(err)
	}

	// A region inside the measured original, to its far edge.
	uri, err = f.annotate(ctx, r, receivedassets.AnnotationInput{Text: "the sky", Motivation: "highlighting",
		Region: &receivedassets.AnnotationRegion{X: 100, Y: 200, W: 700, H: 400}})
	if err != nil {
		t.Fatal(err)
	}
	ann, err = federation.ParseArchivalAnnotation(f.activity(uri).Payload[federation.CanvasAnnotationMemberKey])
	if err != nil || ann.Target.Selector == nil || ann.Target.Selector.Value != "xywh=100,200,700,400" || ann.Motivation != "highlighting" {
		t.Fatalf("region %+v (%v)", ann, err)
	}

	// The request's own refusals, nothing recorded.
	for name, in := range map[string]receivedassets.AnnotationInput{
		"past the right edge":  {Text: "x", Region: &receivedassets.AnnotationRegion{X: 101, Y: 0, W: 700, H: 10}},
		"past the bottom edge": {Text: "x", Region: &receivedassets.AnnotationRegion{X: 0, Y: 1, W: 10, H: 600}},
		"an empty region":      {Text: "x", Region: &receivedassets.AnnotationRegion{X: 0, Y: 0, W: 0, H: 10}},
		"a negative offset":    {Text: "x", Region: &receivedassets.AnnotationRegion{X: -1, Y: 0, W: 10, H: 10}},
		"a time selector":      {Text: "x", Time: "t=1,2"},
		"no text":              {Text: "   "},
		"an unknown purpose":   {Text: "x", Motivation: "editing"},
	} {
		f.refused(name, ctx, r, in, receivedassets.ErrAnnotationInvalid)
	}
	if n := f.annotations(f.u1); n != 2 {
		t.Fatalf("%d annotations recorded, want 2", n)
	}
}

// #1578: an unmeasured original takes a whole-canvas annotation only.
func TestAnnotateReceivedAsset_UnmeasuredTakesNoRegion(t *testing.T) {
	f := newAnnFx(t)
	r := f.record(f.peerA)
	f.share(r, federation.ShareScopeRemix, "")
	ctx := f.signedIn(f.u1, "posts.comment")
	if _, err := f.annotate(ctx, r, plainText); err != nil {
		t.Fatalf("whole canvas under remix: %v", err)
	}
	f.refused("a region on an unmeasured original", ctx, r,
		receivedassets.AnnotationInput{Text: "x", Region: &receivedassets.AnnotationRegion{X: 0, Y: 0, W: 1, H: 1}}, receivedassets.ErrAnnotationInvalid)
}

// #1578: every refusal of the caller or the record is the one opaque
// not-found, and records nothing.
func TestAnnotateReceivedAsset_Refusals(t *testing.T) {
	f := newAnnFx(t)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	ctx2 := f.signedIn(f.u2, "posts.comment")

	r := f.record(f.peerA, 800, 600)
	f.refused("no grant", ctx1, r, plainText, receivedassets.ErrAnnotationNotFound)
	f.share(r, federation.ShareScopeView, "")
	f.refused("a view grant", ctx1, r, plainText, receivedassets.ErrAnnotationNotFound)
	f.share(r, federation.ShareScopeComment, "")
	f.refused("a comment grant", ctx1, r, plainText, receivedassets.ErrAnnotationNotFound)

	// A grant bound to another user covers only that user.
	bound := f.record(f.peerA, 800, 600)
	f.share(bound, federation.ShareScopeAnnotate, f.u1Name)
	f.refused("another user's direct grant", ctx2, bound, plainText, receivedassets.ErrAnnotationNotFound)
	if _, err := f.annotate(ctx1, bound, plainText); err != nil {
		t.Fatalf("the grant's own user: %v", err)
	}

	f.refused("no posts.comment", f.signedIn(f.u1), bound, plainText, receivedassets.ErrAnnotationForbidden)
	f.refused("anonymous", context.Background(), bound, plainText, receivedassets.ErrAnnotationUnauthenticated)
	f.refused("an unknown record", ctx1, record{id: uuid.New()}, plainText, receivedassets.ErrAnnotationNotFound)

	// The peer: without archival-1, or disabled.
	ok := f.record(f.peerA, 800, 600)
	f.share(ok, federation.ShareScopeAnnotate, "")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE federation_peers SET capabilities = capabilities - 'archival-1' WHERE id = $1`, f.peerA.id)
	f.refused("a peer without archival-1", ctx1, ok, plainText, receivedassets.ErrAnnotationNotFound)
	exec(`UPDATE federation_peers SET capabilities = capabilities || '["archival-1"]'::jsonb, enabled = FALSE WHERE id = $1`, f.peerA.id)
	f.refused("a disabled peer", ctx1, ok, plainText, receivedassets.ErrAnnotationNotFound)
	exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peerA.id)
	if _, err := f.annotate(ctx1, ok, plainText); err != nil {
		t.Fatalf("the peer restored: %v", err)
	}

	// The media, as written: a team record, an ambiguous original, another
	// signed version spelling, an origin asset id other than its URI's.
	for name, o := range map[string]recOpts{
		"team":                         {sensitivity: "team"},
		"a second original":            {secondOriginal: true},
		"another version spelling":     {versionSuffix: "/versions/01"},
		"a mismatched origin asset id": {mismatchID: true},
	} {
		o.geometry = []int{800, 600}
		m := f.recordWith(f.peerA, o)
		f.share(m, federation.ShareScopeAnnotate, "")
		f.refused(name, ctx1, m, plainText, receivedassets.ErrAnnotationNotFound)
	}
	// And after a supersession or a withdrawal.
	for name, mutate := range map[string]func(r record){
		"superseded": func(r record) { f.supersede(r) },
		"withdrawn":  func(r record) { f.withdraw(r, nil) },
	} {
		m := f.record(f.peerA, 800, 600)
		f.share(m, federation.ShareScopeAnnotate, "")
		if _, err := f.annotate(ctx1, m, plainText); err != nil {
			t.Fatalf("%s, before: %v", name, err)
		}
		mutate(m)
		f.refused(name, ctx1, m, plainText, receivedassets.ErrAnnotationNotFound)
	}
}

// #1578: mature content is annotated only by a viewer who may see it.
func TestAnnotateReceivedAsset_Mature(t *testing.T) {
	f := newAnnFx(t)
	r := f.recordWith(f.peerA, recOpts{mature: true, geometry: []int{800, 600}})
	f.share(r, federation.ShareScopeAnnotate, "")
	ctx := f.signedIn(f.u1, "posts.comment")
	f.refused("mature without a qualifying viewer", ctx, r, plainText, receivedassets.ErrAnnotationNotFound)
	f.refused("mature, opted in on an instance that disallows it",
		visibility.WithMatureViewer(ctx, visibility.MatureViewer{SignedIn: true, OptedIn: true}), r, plainText, receivedassets.ErrAnnotationNotFound)
	uri, err := f.annotate(visibility.WithMatureViewer(ctx, visibility.MatureViewer{SignedIn: true, OptedIn: true, InstanceAllows: true}), r, plainText)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(f.activity(uri).Payload[receivedassets.AnnotationMatureKey]); got != "true" {
		t.Fatalf("recorded mature %s", got)
	}
}

// #1578: the delivery worker's check passes an annotation whose record,
// grant and media still hold, and refuses it for good once any of them has
// changed since it was recorded.
func TestAnnotationSendCheck(t *testing.T) {
	f := newAnnFx(t)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	check := receivedassets.AnnotationSendCheck{Pool: f.pool}.Check
	run := func(uri string, peerID uuid.UUID) error {
		a := f.activity(uri)
		return check(context.Background(), peerID, uri, &a.ActorRef, a.Actor, a.Object, a.To, a.RawPayload)
	}
	type annotated struct {
		r     record
		share string
		uri   string
	}
	fresh := func(region bool) annotated {
		t.Helper()
		r := f.record(f.peerA, 800, 600)
		share := f.share(r, federation.ShareScopeAnnotate, "")
		in := plainText
		if region {
			in = receivedassets.AnnotationInput{Text: "x", Region: &receivedassets.AnnotationRegion{X: 0, Y: 0, W: 800, H: 600}}
		}
		uri, err := f.annotate(ctx1, r, in)
		if err != nil {
			t.Fatal(err)
		}
		if err := run(uri, f.peerA.id); err != nil {
			t.Fatalf("a current annotation: %v", err)
		}
		return annotated{r, share, uri}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(what string, a annotated, peerID uuid.UUID) {
		t.Helper()
		if err := run(a.uri, peerID); !errors.Is(err, federation.ErrNotFederated) {
			t.Fatalf("%s: %v, want a refusal for good", what, err)
		}
	}
	a := fresh(false)
	refused("another peer", a, f.peerX.id)
	f.revoke(a.r, a.share)
	refused("the grant ended", a, f.peerA.id)

	a = fresh(false)
	f.supersede(a.r)
	refused("the record superseded", a, f.peerA.id)

	a = fresh(false)
	exec(`UPDATE federation_peers SET capabilities = capabilities - 'archival-1' WHERE id = $1`, f.peerA.id)
	refused("archival-1 gone", a, f.peerA.id)
	exec(`UPDATE federation_peers SET capabilities = capabilities || '["archival-1"]'::jsonb WHERE id = $1`, f.peerA.id)

	a = fresh(false)
	f.matureNow(a.r)
	refused("the asset became mature", a, f.peerA.id)

	// A region inside the measured original passes as recorded.
	fresh(true)

	a = fresh(false)
	f.withdraw(a.r, nil)
	refused("the record withdrawn", a, f.peerA.id)
}
