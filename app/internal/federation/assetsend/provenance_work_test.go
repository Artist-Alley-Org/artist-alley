// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1577: the origin's aa:Provenance of a completed transfer
// (provenance.go, provenance_work.go). Each test records a transfer event
// through the production store (cas.OriginTransferEvents), which writes the
// obligation with it, and decides it through ProvenanceWork.RunOnce.

package assetsend_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetsend"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/cas"
)

// provenanceReady announces a to the fixture's peer (delivered, its member
// built) under the owner's real actor URI, as a real announcement is.
func (f *fx) provenanceReady(a asset) grant {
	f.t.Helper()
	g := f.announceTo(a, f.peer, "sent")
	if _, err := f.pool.Exec(context.Background(), `UPDATE activities SET actor_uri = $2 WHERE id = $1`,
		g.announcement, f.ownerURI()); err != nil {
		f.t.Fatal(err)
	}
	return g
}

func (f *fx) ownerURI() string {
	f.t.Helper()
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT username FROM "user" WHERE ref = $1`, f.owner).Scan(&name); err != nil {
		f.t.Fatal(err)
	}
	return base + "/users/" + name
}

// transfer records a completed transfer of a's original to the fixture's
// peer under g's share, as the CAS route does.
func (f *fx) transfer(a asset, g grant) uuid.UUID {
	f.t.Helper()
	now := time.Now()
	id, err := cas.OriginTransferEvents{DB: f.pool}.RecordOriginTransfer(context.Background(), cas.OriginTransfer{
		AssetID: a.id, OwnerUserRef: f.owner, PeerID: f.peer, ShareID: g.share,
		SignerKeyID: "https://receiver.example/federation/instance#main-key", RequesterActorURI: "https://receiver.example/users/requester",
		ByteClass: cas.ClassOriginal, SHA256: a.hash, Size: 3, BytesSent: 3, StartedAt: now, CompletedAt: now})
	if err != nil {
		f.t.Fatalf("record the transfer: %v", err)
	}
	return id
}

type work struct {
	state, lastReason, reason string
	attempts                  int
	activity                  *uuid.UUID
}

func (f *fx) work(event uuid.UUID) work {
	f.t.Helper()
	var w work
	var last, reason *string
	if err := f.pool.QueryRow(context.Background(), `SELECT state, attempts, last_reason, reason, activity_id
		FROM federation_origin_provenance_work WHERE transfer_event_id = $1`, event).Scan(&w.state, &w.attempts, &last, &reason, &w.activity); err != nil {
		f.t.Fatalf("the obligation of %s: %v", event, err)
	}
	if last != nil {
		w.lastReason = *last
	}
	if reason != nil {
		w.reason = *reason
	}
	return w
}

func (f *fx) provenanceWork() assetsend.ProvenanceWork {
	return assetsend.ProvenanceWork{Pool: f.pool, Writer: f.writer, BaseURL: base}
}

// decide runs the processor until event's obligation is decided or waits
// for a retry (other rows of the shared database may be due first).
func (f *fx) decide(event uuid.UUID, p assetsend.ProvenanceWork) work {
	f.t.Helper()
	for i := 0; i < 500; i++ {
		_, worked, err := p.RunOnce(context.Background())
		if err != nil {
			f.t.Fatalf("RunOnce: %v", err)
		}
		if w := f.work(event); w.state != "pending" || w.attempts > 0 || !worked {
			return w
		}
	}
	f.t.Fatal("the obligation was never decided")
	return work{}
}

// attempted runs the processor until event's obligation has n attempts or
// is decided.
func (f *fx) attempted(event uuid.UUID, p assetsend.ProvenanceWork, n int) work {
	f.t.Helper()
	for i := 0; i < 500; i++ {
		if _, _, err := p.RunOnce(context.Background()); err != nil {
			f.t.Fatalf("RunOnce: %v", err)
		}
		if w := f.work(event); w.state != "pending" || w.attempts >= n {
			return w
		}
	}
	f.t.Fatalf("the obligation never reached %d attempts", n)
	return work{}
}

// provenanceActivities are the aa:Provenance activities about event.
func (f *fx) provenanceActivities(event uuid.UUID) []uuid.UUID {
	f.t.Helper()
	page, err := f.pool.Query(context.Background(), `SELECT id FROM activities
		WHERE activity_type = 'aa:Provenance' AND payload->>'transfer_event_id' = $1 ORDER BY created_at`, event.String())
	if err != nil {
		f.t.Fatal(err)
	}
	defer page.Close()
	var out []uuid.UUID
	for page.Next() {
		var id uuid.UUID
		if err := page.Scan(&id); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

func TestProvenanceWork_RecordsOneAAProvenanceForTheTransfer(t *testing.T) {
	f := newFx(t)
	a := f.newAsset("public", true)
	g := f.provenanceReady(a)
	event := f.transfer(a, g)
	if w := f.work(event); w.state != "pending" || w.attempts != 0 || w.activity != nil {
		t.Fatalf("the obligation written with the event: %+v", w)
	}
	w := f.decide(event, f.provenanceWork())
	acts := f.provenanceActivities(event)
	if w.state != "recorded" || w.activity == nil || len(acts) != 1 || acts[0] != *w.activity {
		t.Fatalf("decided %+v, activities %v", w, acts)
	}
	var (
		actorURI, objectURI, source string
		actorRef                    int64
		to                          []string
		payload                     map[string]string
	)
	var toRaw, payloadRaw []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT actor_uri, actor_user_ref, object_uri, source, to_uris, payload
		FROM activities WHERE id = $1`, acts[0]).Scan(&actorURI, &actorRef, &objectURI, &source, &toRaw, &payloadRaw); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(toRaw, &to)
	_ = json.Unmarshal(payloadRaw, &payload)
	var announcedActor string
	if err := f.pool.QueryRow(context.Background(), `SELECT actor_uri FROM activities WHERE id = $1`, g.announcement).Scan(&announcedActor); err != nil {
		t.Fatal(err)
	}
	if actorURI != announcedActor || actorRef != f.owner || objectURI != a.uri || source != "local" || len(to) != 1 ||
		payload["transfer_event_id"] != event.String() || payload["target_peer_id"] != f.peer.String() || payload["share_id"] != g.share.String() ||
		payload["announcement_activity_id"] != g.announcement.String() || payload["object_hash"] != a.hash || payload["sensitivity"] != "public" ||
		payload["event_uri"] != a.uri+"/events/"+event.String() {
		t.Fatalf("activity %s %d %s %s %v %v", actorURI, actorRef, objectURI, source, to, payload)
	}
	for _, private := range []string{"requester", "signer", "main-key"} {
		if strings.Contains(string(payloadRaw), private) {
			t.Fatalf("the local record names the request (%s): %s", private, payloadRaw)
		}
	}
	// Decided once: more runs record nothing more, and the row never changes.
	for i := 0; i < 3; i++ {
		if _, _, err := f.provenanceWork().RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if acts := f.provenanceActivities(event); len(acts) != 1 {
		t.Fatalf("%d activities after more runs", len(acts))
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE federation_origin_provenance_work SET state = 'pending', activity_id = NULL,
		decided_at = NULL WHERE transfer_event_id = $1`, event); err == nil || !strings.Contains(err.Error(), "never changes") {
		t.Fatalf("reopening a decided row: %v", err)
	}
}

func TestProvenanceWork_ConcurrentWorkersRecordOnce(t *testing.T) {
	f := newFx(t)
	a := f.newAsset("public", true)
	g := f.provenanceReady(a)
	event := f.transfer(a, g)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if _, worked, err := f.provenanceWork().RunOnce(context.Background()); err != nil {
					errs <- err
					return
				} else if !worked {
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if w, acts := f.work(event), f.provenanceActivities(event); w.state != "recorded" || len(acts) != 1 {
		t.Fatalf("eight workers: %+v, %d activities", w, len(acts))
	}
}

func TestProvenanceWork_DeclinesWithoutALiveBinding(t *testing.T) {
	cases := []struct {
		name, want string
		breakIt    func(f *fx, a asset, g grant)
	}{
		{"share revoked", assetsend.ProvenanceShareEnded, func(f *fx, _ asset, g grant) { f.revokeShare(g) }},
		{"share named to one user", assetsend.ProvenanceShareEnded, func(f *fx, _ asset, g grant) {
			f.exec(`UPDATE federation_shares SET target_user_url = 'https://receiver.example/users/one' WHERE id = $1`, g.share)
		}},
		{"peer disabled", assetsend.ProvenancePeerUnavailable, func(f *fx, _ asset, _ grant) {
			f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peer)
		}},
		{"profile lost", assetsend.ProvenanceProfile, func(f *fx, _ asset, _ grant) {
			f.exec(`UPDATE federation_peers SET capabilities = '["share-lifecycle-1","original-transfer-1"]'::jsonb WHERE id = $1`, f.peer)
		}},
		{"tier restricted", assetsend.ProvenanceTierRefused, func(f *fx, a asset, _ grant) {
			f.exec(`UPDATE assets SET sensitivity = 'restricted' WHERE id = $1`, a.id)
		}},
		{"owner changed", assetsend.ProvenanceOwnerChanged, func(f *fx, a asset, _ grant) {
			var other int64
			if err := f.pool.QueryRow(context.Background(), `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Other', 1) RETURNING ref`,
				"as-"+uuid.NewString()[:8]).Scan(&other); err != nil {
				f.t.Fatal(err)
			}
			f.exec(`UPDATE assets SET owner_user_ref = $2 WHERE id = $1`, a.id, other)
		}},
		{"bytes replaced by a new version", assetsend.ProvenanceBytesChanged, func(f *fx, a asset, _ grant) {
			f.newVersion(&a, 2)
		}},
		{"announcement not delivered", assetsend.ProvenanceNotAnnounced, func(f *fx, _ asset, g grant) {
			f.setAnnouncement(g, f.peer, "failed")
		}},
		{"announcement by another actor", assetsend.ProvenanceActorChanged, func(f *fx, _ asset, g grant) {
			f.exec(`UPDATE activities SET actor_uri = $2 WHERE id = $1`, g.announcement, base+"/users/someone-else")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			a := f.newAsset("public", true)
			g := f.provenanceReady(a)
			event := f.transfer(a, g)
			c.breakIt(f, a, g)
			w := f.decide(event, f.provenanceWork())
			if w.state != "declined" || w.reason != c.want || w.activity != nil || len(f.provenanceActivities(event)) != 0 {
				t.Fatalf("%+v, want declined %s with no activity", w, c.want)
			}
			// The event stays: local evidence.
			var kept bool
			if err := f.pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM federation_origin_transfer_events WHERE id = $1)`,
				event).Scan(&kept); err != nil || !kept {
				t.Fatalf("the event is gone: %v", err)
			}
		})
	}
}

// An announcement still on its way leaves the obligation pending, retried
// later; once it is delivered the activity is recorded. A retry that never
// succeeds is declined at the bound.
func TestProvenanceWork_WaitsForTheAnnouncementOnItsWay(t *testing.T) {
	f := newFx(t)
	a := f.newAsset("public", true)
	g := f.provenanceReady(a)
	f.setAnnouncement(g, f.peer, "queued")
	event := f.transfer(a, g)
	w := f.decide(event, f.provenanceWork())
	if w.state != "pending" || w.attempts != 1 || w.lastReason != assetsend.ProvenanceAwaitingAnnounced || w.activity != nil {
		t.Fatalf("waiting: %+v", w)
	}
	f.setAnnouncement(g, f.peer, "sent")
	f.exec(`UPDATE federation_origin_provenance_work SET next_attempt_at = now() WHERE transfer_event_id = $1`, event)
	if w := f.decide(event, f.provenanceWork()); w.state != "recorded" || len(f.provenanceActivities(event)) != 1 {
		t.Fatalf("after delivery: %+v", w)
	}

	b := f.newAsset("public", true)
	gb := f.provenanceReady(b)
	f.setAnnouncement(gb, f.peer, "queued")
	stuck := f.transfer(b, gb)
	p := f.provenanceWork()
	p.MaxAttempts = 2
	f.decide(stuck, p)
	f.exec(`UPDATE federation_origin_provenance_work SET next_attempt_at = now() WHERE transfer_event_id = $1`, stuck)
	if w := f.decide(stuck, p); w.state != "declined" || w.reason != assetsend.ProvenanceRetriesExhausted ||
		w.lastReason != assetsend.ProvenanceAwaitingAnnounced || w.attempts != 2 {
		t.Fatalf("at the bound: %+v", w)
	}
}

// The delivery member: the transfer event as §17.4 aa:event, built the same
// on every attempt, for the recorded peer only, and refused once a live
// check fails.
func TestProvenanceMember_IsTheRecordedTransfer(t *testing.T) {
	f := newFx(t)
	a := f.newAsset("public", true)
	g := f.provenanceReady(a)
	event := f.transfer(a, g)
	w := f.decide(event, f.provenanceWork())
	if w.activity == nil {
		t.Fatalf("not recorded: %+v", w)
	}
	var payload []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT payload FROM activities WHERE id = $1`, *w.activity).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	raw, err := f.src.ProvenanceMember(context.Background(), *w.activity, f.peer, a.uri, payload)
	if err != nil {
		t.Fatalf("member: %v", err)
	}
	again, err := f.src.ProvenanceMember(context.Background(), *w.activity, f.peer, a.uri, payload)
	if err != nil || string(again) != string(raw) {
		t.Fatalf("a second attempt built other bytes (%v)", err)
	}
	ev, err := federation.ParseArchivalEvent(raw)
	if err != nil {
		t.Fatalf("§17.4: %v", err)
	}
	var completed time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT completed_at FROM federation_origin_transfer_events WHERE id = $1`, event).Scan(&completed); err != nil {
		t.Fatal(err)
	}
	if ev.ID != a.uri+"/events/"+event.String() || ev.EventType != "transfer" || ev.Outcome != "success" ||
		ev.DateTime != completed.UTC().Format(time.RFC3339Nano) || ev.Object.Asset != a.uri || ev.Object.Version != "" ||
		ev.Object.ContentURI != "cas://"+a.hash || len(ev.Agents) != 1 || ev.Agents[0].Actor != base+"/federation/instance" ||
		ev.Agents[0].Role != "executing-program" || ev.Agents[0].Software != nil {
		t.Fatalf("aa:event %+v", ev)
	}
	for _, private := range []string{"requester", "main-key", g.share.String(), f.peer.String(), "version"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("aa:event names %q: %s", private, raw)
		}
	}
	// Another peer, or another object, is never sent it.
	other := f.addPeer()
	if _, err := f.src.ProvenanceMember(context.Background(), *w.activity, other, a.uri, payload); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("another peer: %v", err)
	}
	// A grant lost after recording refuses the delivery.
	f.revokeShare(g)
	if _, err := f.src.ProvenanceMember(context.Background(), *w.activity, f.peer, a.uri, payload); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("after the revocation: %v", err)
	}
}

// first makes event the most due row of the shared database, so the next
// claim considers it before any other.
func (f *fx) first(event uuid.UUID, years int) {
	f.t.Helper()
	f.exec(`UPDATE federation_origin_provenance_work SET next_attempt_at = now() - make_interval(years => $2) WHERE transfer_event_id = $1`, event, years)
}

// A physical deletion holds the asset row while a claim is attempted: the
// claim skips that asset without locking its obligation, so the deletion's
// cascade (event, then obligation) completes without waiting.
func TestProvenanceWork_ADeletionsCascadeNeverWaitsForAClaim(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.newAsset("public", true)
	g := f.provenanceReady(a)
	event := f.transfer(a, g)
	f.first(event, 10)

	del, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = del.Rollback(ctx) }()
	if _, err := del.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		t.Fatal(err)
	}
	// The deletion's asset lock, as DELETE takes it before its cascade.
	if _, err := del.Exec(ctx, `SELECT 1 FROM assets WHERE id = $1 FOR UPDATE`, a.id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for i := 0; i < 100; i++ {
			_, worked, err := f.provenanceWork().RunOnce(cctx)
			if err != nil || !worked {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a claim while the asset is held: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a claim waited for the deletion's asset lock")
	}
	if w := f.work(event); w.state != "pending" || w.attempts != 0 {
		t.Fatalf("the held asset's obligation was decided: %+v", w)
	}
	// The obligation itself is free while the deletion holds the asset.
	probe, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.Exec(ctx, `SELECT 1 FROM federation_origin_provenance_work WHERE transfer_event_id = $1 FOR UPDATE NOWAIT`, event); err != nil {
		t.Fatalf("the obligation is locked: %v", err)
	}
	_ = probe.Rollback(ctx)
	// The deletion's cascade completes, within its lock timeout.
	if _, err := del.Exec(ctx, `DELETE FROM assets WHERE id = $1`, a.id); err != nil {
		t.Fatalf("the deletion: %v", err)
	}
	if err := del.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var events, obligations int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM federation_origin_transfer_events WHERE id = $1),
		(SELECT count(*) FROM federation_origin_provenance_work WHERE transfer_event_id = $1)`, event).Scan(&events, &obligations); err != nil ||
		events != 0 || obligations != 0 {
		t.Fatalf("after the deletion: %d events, %d obligations (%v)", events, obligations, err)
	}
}

// failingFor fails the recording of one event after writing an activity in
// its savepoint, and records every other event normally.
func failingFor(event uuid.UUID, owner int64) assetsend.ProvenanceRecorder {
	return func(ctx context.Context, tx pgx.Tx, w *activities.Writer, t assetsend.ProvenanceTransfer) (assetsend.ProvenanceDecision, error) {
		if t.EventID != event {
			return assetsend.RecordProvenance(ctx, tx, w, t)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
			VALUES ($1, 'aa:Provenance', $2, $3, jsonb_build_object('transfer_event_id', $4::text))`,
			base+"/activities/"+uuid.NewString(), base+"/users/x", owner, event.String()); err != nil {
			return assetsend.ProvenanceDecision{}, err
		}
		return assetsend.ProvenanceDecision{}, errors.New("the recording failed after writing")
	}
}

// An older row whose recording keeps failing never stops a younger one,
// keeps nothing it wrote, and is declined at the bound; its event stays.
func TestProvenanceWork_AFailingRowDoesNotStarveYoungerRows(t *testing.T) {
	f := newFx(t)
	a := f.newAsset("public", true)
	older := f.transfer(a, f.provenanceReady(a))
	b := f.newAsset("public", true)
	younger := f.transfer(b, f.provenanceReady(b))
	f.first(older, 10)
	f.first(younger, 9)
	p := f.provenanceWork()
	p.MaxAttempts = 3
	p.Recorder = failingFor(older, f.owner)

	if w := f.decide(older, p); w.state != "pending" || w.attempts != 1 || w.lastReason != assetsend.ProvenanceRecordFailed || w.activity != nil {
		t.Fatalf("the failing row after one attempt: %+v", w)
	}
	if w := f.decide(younger, p); w.state != "recorded" || len(f.provenanceActivities(younger)) != 1 {
		t.Fatalf("the younger row behind it: %+v", w)
	}
	f.first(older, 10)
	if w := f.attempted(older, p, 2); w.state != "pending" || w.attempts != 2 {
		t.Fatalf("the second failure: %+v", w)
	}
	f.first(older, 10)
	w := f.attempted(older, p, 3)
	if w.state != "declined" || w.reason != assetsend.ProvenanceRetriesExhausted || w.lastReason != assetsend.ProvenanceRecordFailed ||
		w.attempts != 3 || w.activity != nil {
		t.Fatalf("at the bound: %+v", w)
	}
	if acts := f.provenanceActivities(older); len(acts) != 0 {
		t.Fatalf("a failed recording kept %d activities", len(acts))
	}
	var kept bool
	if err := f.pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM federation_origin_transfer_events WHERE id = $1)`,
		older).Scan(&kept); err != nil || !kept {
		t.Fatalf("the event is gone: %v", err)
	}
}

// A cancellation during the recording is not the row's failure: the call
// fails, nothing is kept, and the row is untouched for an ordinary retry.
func TestProvenanceWork_ACancellationIsNotTheRowsFailure(t *testing.T) {
	f := newFx(t)
	a := f.newAsset("public", true)
	event := f.transfer(a, f.provenanceReady(a))
	f.first(event, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := f.provenanceWork()
	p.Recorder = func(ctx context.Context, tx pgx.Tx, w *activities.Writer, t assetsend.ProvenanceTransfer) (assetsend.ProvenanceDecision, error) {
		cancel()
		return assetsend.ProvenanceDecision{}, ctx.Err()
	}
	if _, _, err := p.RunOnce(ctx); err == nil {
		t.Fatal("a cancelled recording returned no error")
	}
	if w := f.work(event); w.state != "pending" || w.attempts != 0 || w.lastReason != "" {
		t.Fatalf("after the cancellation: %+v", w)
	}
}
