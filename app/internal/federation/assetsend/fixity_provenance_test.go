// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776: the origin's aa:Provenance of its own fixity checks
// (fixity_provenance.go, migration 00147). Each check is recorded through
// the production statement (storage InsertFixityEvent), whose trigger
// writes the obligations with it, and decided through FixityWork.RunOnce;
// the member is built by Source.ProvenanceMember as the delivery worker
// builds it. Skips without AA_DB_PASSWORD.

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
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetsend"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// deliveredAt sets when g's announcement to peer was delivered.
func (f *fx) deliveredAt(g grant, peer uuid.UUID, at time.Time) {
	f.t.Helper()
	f.exec(`UPDATE federation_outbox SET sent_at = $3 WHERE activity_id = $1 AND peer_id = $2`, g.announcement, peer, at)
}

func (f *fx) sweepRun() uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO storage_sweep_runs (id, kind) VALUES ($1, 'checksum_verify')`, id)
	return id
}

// check records one local fixity check of a's object hash (variant) at,
// with reason, through the sweep's statement, and returns its id.
func (f *fx) check(a asset, hash, variant, reason string, at time.Time) uuid.UUID {
	f.t.Helper()
	sha := "sha256"
	other := strings.Repeat("e", 64)
	size := int64(3)
	p := storage.InsertFixityEventParams{OccurredAt: pgtype.Timestamptz{Time: at, Valid: true}, OutcomeReason: reason,
		ObjectHash: hash, VariantKey: variant, ObservedGeneration: 1, SweepRunID: pgtype.UUID{Bytes: f.sweepRun(), Valid: true},
		AgentName: "artist-alley-fixity-sweep", AssetID: pgtype.UUID{Bytes: a.id, Valid: true}}
	switch reason {
	case "digest_match":
		p.Outcome, p.Algorithm, p.ObservedSha256, p.ObservedSizeBytes, p.RecordedSha256, p.FixityStatus = "success", &sha, &hash, &size, &hash, "verified"
	case "no_recorded_digest":
		p.Outcome, p.Algorithm, p.ObservedSha256, p.ObservedSizeBytes, p.FixityStatus = "warning", &sha, &hash, &size, "unverifiable"
	case "checksum_mismatch":
		p.Outcome, p.Algorithm, p.ObservedSha256, p.ObservedSizeBytes, p.RecordedSha256, p.FixityStatus = "failure", &sha, &other, &size, &hash, "mismatch"
	case "missing_object":
		p.Outcome, p.FixityStatus = "failure", "missing"
	case "read_error":
		p.Outcome, p.FixityStatus = "failure", "missing"
	default:
		f.t.Fatalf("no fixture for %s", reason)
	}
	if n, err := storage.New(f.pool).InsertFixityEvent(context.Background(), p); err != nil || n != 1 {
		f.t.Fatalf("record the check: %d %v", n, err)
	}
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM asset_preservation_events WHERE sweep_run_id = $1`, p.SweepRunID).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

type fixityRow struct {
	peer                      uuid.UUID
	state, reason, lastReason string
	attempts                  int
	activity                  *uuid.UUID
}

// fixityRows are the obligations of check event, by peer.
func (f *fx) fixityRows(event uuid.UUID) map[uuid.UUID]fixityRow {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT peer_id, state, COALESCE(reason, ''), COALESCE(last_reason, ''), attempts, activity_id
		FROM federation_origin_fixity_work WHERE preservation_event_id = $1`, event)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[uuid.UUID]fixityRow{}
	for rows.Next() {
		var r fixityRow
		if err := rows.Scan(&r.peer, &r.state, &r.reason, &r.lastReason, &r.attempts, &r.activity); err != nil {
			f.t.Fatal(err)
		}
		out[r.peer] = r
	}
	return out
}

func (f *fx) fixityWork() assetsend.FixityWork {
	return assetsend.FixityWork{Pool: f.pool, Writer: f.writer, BaseURL: base}
}

// decideFixity runs the processor until event's obligation to peer is no
// longer pending (other rows of the shared database may be due first).
func (f *fx) decideFixity(event, peer uuid.UUID, w assetsend.FixityWork) fixityRow {
	f.t.Helper()
	for i := 0; i < 500; i++ {
		if _, _, err := w.RunOnce(context.Background()); err != nil {
			f.t.Fatalf("RunOnce: %v", err)
		}
		if r, ok := f.fixityRows(event)[peer]; !ok || r.state != "pending" || r.attempts > 0 {
			return r
		}
	}
	f.t.Fatal("the obligation was never decided")
	return fixityRow{}
}

// fixityMember builds the aa:event of activity for peer as the delivery
// worker does.
func (f *fx) fixityMember(activity, peer uuid.UUID) (json.RawMessage, error) {
	f.t.Helper()
	var objectURI string
	var payload []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT object_uri, payload FROM activities WHERE id = $1`, activity).Scan(&objectURI, &payload); err != nil {
		f.t.Fatal(err)
	}
	return f.src.ProvenanceMember(context.Background(), activity, peer, objectURI, payload)
}

// fixityReady is a public sealed asset announced to the fixture's peer,
// that announcement delivered an hour ago.
func (f *fx) fixityReady() (asset, grant) {
	f.t.Helper()
	a := f.newAsset("public", true)
	g := f.provenanceReady(a)
	f.deliveredAt(g, f.peer, time.Now().Add(-time.Hour))
	return a, g
}

func TestFixityProvenance_EachOutcomeAfterTheAnnouncement(t *testing.T) {
	f := newFx(t)
	sentences := map[string][2]string{
		"digest_match":       {"success", "The origin read the whole stored original and its SHA-256 digest matched the recorded digest."},
		"no_recorded_digest": {"warning", "The origin read the whole stored original but held no recorded digest to compare it with."},
		"checksum_mismatch":  {"failure", "The origin read the stored original and its SHA-256 digest did not match the recorded digest."},
		"missing_object":     {"failure", "The origin did not find the stored original."},
	}
	for reason, want := range sentences {
		t.Run(reason, func(t *testing.T) {
			a, _ := f.fixityReady()
			at := time.Now().UTC().Truncate(time.Microsecond)
			ev := f.check(a, a.hash, "original", reason, at)
			rows := f.fixityRows(ev)
			if len(rows) != 1 || rows[f.peer].state != "pending" {
				t.Fatalf("obligations %+v", rows)
			}
			r := f.decideFixity(ev, f.peer, f.fixityWork())
			if r.state != "recorded" || r.activity == nil {
				t.Fatalf("decided %+v", r)
			}
			raw, err := f.fixityMember(*r.activity, f.peer)
			if err != nil {
				t.Fatalf("member: %v", err)
			}
			e, err := federation.ParseArchivalEvent(raw)
			if err != nil {
				t.Fatalf("not a valid aa:event: %v %s", err, raw)
			}
			uri := base + "/assets/" + a.id.String()
			if e.ID != uri+"/events/"+ev.String() || e.EventType != "fixity-check" || e.Outcome != want[0] || e.OutcomeDetail != want[1] ||
				e.Object.Asset != uri || e.Object.ContentURI != "cas://"+a.hash || e.Object.Version != "" || e.Detail != "" {
				t.Fatalf("event %+v", e)
			}
			if got, _ := time.Parse(time.RFC3339Nano, e.DateTime); !got.Equal(at) {
				t.Fatalf("dateTime %s, checked %s", e.DateTime, at)
			}
			if len(e.Agents) != 1 || e.Agents[0].Role != "executing-program" || e.Agents[0].Actor != base+"/federation/instance" || e.Agents[0].Software != nil {
				t.Fatalf("agents %+v", e.Agents)
			}
			for _, local := range []string{"artist-alley-fixity-sweep", "sweep", "generation", "verified", "unverifiable", strings.Repeat("e", 64)} {
				if strings.Contains(string(raw), local) {
					t.Fatalf("%q is on the wire: %s", local, raw)
				}
			}
			// The same bytes on every build: a retry resends the same event.
			again, err := f.fixityMember(*r.activity, f.peer)
			if err != nil || string(again) != string(raw) {
				t.Fatalf("a second build differs: %v", err)
			}
		})
	}
}

// Only a check strictly after a delivery of an announcement listing those
// bytes travels, only of the original, only after the cutoff, and only to
// the peers eligible when it was recorded.
func TestFixityProvenance_OnlyStrictlyAfterDeliveryAndNeverLater(t *testing.T) {
	f := newFx(t)
	a, g := f.fixityReady()
	sent := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	f.deliveredAt(g, f.peer, sent)
	none := func(what string, ev uuid.UUID) {
		t.Helper()
		if rows := f.fixityRows(ev); len(rows) != 0 {
			t.Fatalf("%s: obligations %+v", what, rows)
		}
	}
	none("a check at the delivery instant", f.check(a, a.hash, "original", "digest_match", sent))
	none("a check before the delivery", f.check(a, a.hash, "original", "digest_match", sent.Add(-time.Second)))
	none("a derived variant", f.check(a, a.hash, "thumbnail", "digest_match", time.Now()))
	none("bytes not announced", f.check(a, strings.Repeat("ab", 32), "original", "missing_object", time.Now()))
	var cutoff time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT cutoff FROM federation_origin_fixity_cutoff`).Scan(&cutoff); err != nil {
		t.Fatal(err)
	}
	f.deliveredAt(g, f.peer, cutoff.Add(-2*time.Hour))
	none("a check before the cutoff, after its delivery", f.check(a, a.hash, "original", "digest_match", cutoff.Add(-time.Hour)))
	f.deliveredAt(g, f.peer, sent)
	if _, err := f.pool.Exec(context.Background(), `UPDATE federation_origin_fixity_cutoff SET cutoff = now()`); err == nil {
		t.Fatal("the cutoff changed")
	}

	// A peer told only later never gets the earlier check, however
	// eligible it becomes; the next check reaches both.
	earlier := f.check(a, a.hash, "original", "digest_match", time.Now())
	p2 := f.addPeer()
	g2 := f.announceTo(a, p2, "sent")
	f.exec(`UPDATE activities SET actor_uri = $2 WHERE id = $1`, g2.announcement, f.ownerURI())
	f.deliveredAt(g2, p2, time.Now().Add(-time.Minute))
	if rows := f.fixityRows(earlier); len(rows) != 1 || rows[f.peer].state != "pending" {
		t.Fatalf("the earlier check: %+v", rows)
	}
	later := f.check(a, a.hash, "original", "no_recorded_digest", time.Now())
	if rows := f.fixityRows(later); len(rows) != 2 || rows[p2].state != "pending" {
		t.Fatalf("the later check: %+v", rows)
	}
	// Each peer's obligation is its own: P2's activity is never P's.
	r2 := f.decideFixity(later, p2, f.fixityWork())
	if r2.state != "recorded" {
		t.Fatalf("P2 %+v", r2)
	}
	if _, err := f.fixityMember(*r2.activity, f.peer); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("P2's activity built for P: %v", err)
	}
	// An announcement still queued at the check is no delivery.
	b := f.newAsset("public", true)
	gq := f.announceTo(b, f.peer, "inflight")
	f.exec(`UPDATE activities SET actor_uri = $2 WHERE id = $1`, gq.announcement, f.ownerURI())
	none("an announcement still queued", f.check(b, b.hash, "original", "digest_match", time.Now()))
}

// The same bytes announced twice (a regrant) are one check identity: one
// obligation and one aa:Provenance per peer, the event naming no version.
func TestFixityProvenance_OneIdentityAcrossAnnouncements(t *testing.T) {
	f := newFx(t)
	a, g := f.fixityReady()
	f.revokeShare(g)
	g2 := f.provenanceReady(a)
	f.deliveredAt(g2, f.peer, time.Now().Add(-time.Minute))
	ev := f.check(a, a.hash, "original", "digest_match", time.Now())
	rows := f.fixityRows(ev)
	if len(rows) != 1 {
		t.Fatalf("obligations %+v", rows)
	}
	r := f.decideFixity(ev, f.peer, f.fixityWork())
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activities WHERE activity_type = 'aa:Provenance'
		AND payload->>'fixity_event_id' = $1`, ev.String()).Scan(&n); err != nil || n != 1 || r.state != "recorded" {
		t.Fatalf("%d activities, %+v (%v)", n, r, err)
	}
	raw, err := f.fixityMember(*r.activity, f.peer)
	if err != nil || strings.Contains(string(raw), `"version"`) {
		t.Fatalf("member %s %v", raw, err)
	}
}

// A change of authority after the check declines its obligation for good,
// and a change after recording refuses the delivery: never a send.
func TestFixityProvenance_DeclinedOrRefusedWhenAuthorityChanges(t *testing.T) {
	f := newFx(t)
	cases := []struct {
		name, reason string
		change       func(a asset, g grant)
	}{
		{"the tier restricted", assetsend.ProvenanceTierRefused, func(a asset, _ grant) {
			f.exec(`UPDATE assets SET sensitivity = 'restricted' WHERE id = $1`, a.id)
		}},
		{"the asset deleted", assetsend.ProvenanceAssetUnavailable, func(a asset, _ grant) {
			f.exec(`UPDATE assets SET deleted_at = now() WHERE id = $1`, a.id)
		}},
		{"the share revoked", assetsend.ProvenanceShareEnded, func(_ asset, g grant) { f.revokeShare(g) }},
		{"the peer dropped original-transfer-1", assetsend.ProvenanceProfile, func(_ asset, _ grant) {
			f.exec(`UPDATE federation_peers SET capabilities = capabilities - 'original-transfer-1' WHERE id = $1`, f.peer)
		}},
		{"the peer blocked", assetsend.ProvenancePeerUnavailable, func(_ asset, _ grant) {
			f.exec(`UPDATE federation_peers SET blocked = TRUE, enabled = FALSE WHERE id = $1`, f.peer)
		}},
		{"the announcement no longer delivered", assetsend.ProvenanceNotAnnounced, func(_ asset, g grant) {
			f.exec(`UPDATE federation_outbox SET status = 'failed' WHERE activity_id = $1 AND peer_id = $2`, g.announcement, f.peer)
		}},
		{"the owner's actor moved", assetsend.ProvenanceActorChanged, func(_ asset, _ grant) {
			f.exec(`UPDATE "user" SET username = username || '-moved' WHERE ref = $1`, f.owner)
		}},
	}
	restore := func() {
		f.exec(`UPDATE federation_peers SET blocked = FALSE, enabled = TRUE, status = 'connected',
			capabilities = '["share-lifecycle-1","archival-1","original-transfer-1"]'::jsonb WHERE id = $1`, f.peer)
	}
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT username FROM "user" WHERE ref = $1`, f.owner).Scan(&name); err != nil {
		t.Fatal(err)
	}
	restoreName := func() { f.exec(`UPDATE "user" SET username = $2 WHERE ref = $1`, f.owner, name) }
	for _, c := range cases {
		t.Run(c.name+": declined", func(t *testing.T) {
			defer restore()
			defer restoreName()
			a, g := f.fixityReady()
			ev := f.check(a, a.hash, "original", "digest_match", time.Now())
			c.change(a, g)
			if r := f.decideFixity(ev, f.peer, f.fixityWork()); r.state != "declined" || r.reason != c.reason || r.activity != nil {
				t.Fatalf("decided %+v, want declined %s", r, c.reason)
			}
		})
		t.Run(c.name+": refused at send", func(t *testing.T) {
			defer restore()
			defer restoreName()
			a, g := f.fixityReady()
			ev := f.check(a, a.hash, "original", "digest_match", time.Now())
			r := f.decideFixity(ev, f.peer, f.fixityWork())
			if r.state != "recorded" {
				t.Fatalf("decided %+v", r)
			}
			c.change(a, g)
			if _, err := f.fixityMember(*r.activity, f.peer); !errors.Is(err, federation.ErrNotFederated) {
				t.Fatalf("built after %s: %v", c.name, err)
			}
		})
	}
	// The aa:Share not delivered: the delivery waits, never sent.
	a, g := f.fixityReady()
	ev := f.check(a, a.hash, "original", "digest_match", time.Now())
	r := f.decideFixity(ev, f.peer, f.fixityWork())
	f.shareDelivered(g, "queued")
	if _, err := f.fixityMember(*r.activity, f.peer); err == nil || errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("with the aa:Share queued: %v, want a wait", err)
	}
}

// A failed recording keeps nothing and is counted; concurrent processors
// and repeated runs record one aa:Provenance per (check, peer).
func TestFixityProvenance_RetryAndRaceRecordOnce(t *testing.T) {
	f := newFx(t)
	a, _ := f.fixityReady()
	ev := f.check(a, a.hash, "original", "digest_match", time.Now())
	failing := f.fixityWork()
	failing.RetryBase = time.Millisecond
	failing.Recorder = func(ctx context.Context, tx pgx.Tx, w *activities.Writer, o assetsend.FixityObligation) (assetsend.ProvenanceDecision, error) {
		if _, err := assetsend.RecordFixityProvenance(ctx, tx, w, o); err != nil {
			return assetsend.ProvenanceDecision{}, err
		}
		return assetsend.ProvenanceDecision{}, errors.New("synthetic failure after recording")
	}
	if r := f.decideFixity(ev, f.peer, failing); r.state != "pending" || r.lastReason != assetsend.ProvenanceRecordFailed || r.attempts != 1 {
		t.Fatalf("after a failed recording: %+v", r)
	}
	count := func() int {
		var n int
		_ = f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activities WHERE payload->>'fixity_event_id' = $1`, ev.String()).Scan(&n)
		return n
	}
	if count() != 0 {
		t.Fatal("a rolled-back recording kept its activity")
	}
	f.exec(`UPDATE federation_origin_fixity_work SET next_attempt_at = now() WHERE preservation_event_id = $1`, ev)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				if _, _, err := f.fixityWork().RunOnce(context.Background()); err != nil {
					t.Errorf("RunOnce: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if r := f.fixityRows(ev)[f.peer]; r.state != "recorded" || count() != 1 {
		t.Fatalf("after racing processors: %+v, %d activities", r, count())
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE federation_origin_fixity_work SET state = 'pending' WHERE preservation_event_id = $1`, ev); err == nil {
		t.Fatal("a decided obligation changed")
	}
}

// laterAnnouncement records a delivered aa:AssetVersion number n of a to
// peer listing hash as its original, by the owner, sent at.
func (f *fx) laterAnnouncement(a asset, n int64, hash string, peer uuid.UUID, at time.Time) uuid.UUID {
	f.t.Helper()
	b := a
	b.hash = hash
	id := f.fixtureAnnouncement(b, n, peer, "sent", true)
	f.exec(`UPDATE activities SET actor_uri = $2 WHERE id = $1`, id, f.ownerURI())
	f.exec(`UPDATE federation_outbox SET sent_at = $3 WHERE activity_id = $1 AND peer_id = $2`, id, peer, at)
	return id
}

// The versionless event keeps the transfer event's eligibility: the
// asset's current original and the highest announcement delivered to the
// peer must list the checked bytes, at recording and again at send; the
// pinned announcement must still be delivered at exactly its recorded
// instant, strictly before the check. A newer original or an incompatible
// newer announcement refuses the stale event, the local check stays.
func TestFixityProvenance_CurrentBytesAndTheHighestAnnouncement(t *testing.T) {
	f := newFx(t)
	declined := func(name string, want string, change func(a *asset, g grant, ev uuid.UUID)) {
		t.Run(name, func(t *testing.T) {
			a, g := f.fixityReady()
			ev := f.check(a, a.hash, "original", "digest_match", time.Now())
			change(&a, g, ev)
			if r := f.decideFixity(ev, f.peer, f.fixityWork()); r.state != "declined" || r.reason != want {
				t.Fatalf("decided %+v, want declined %s", r, want)
			}
			var kept int
			_ = f.pool.QueryRow(context.Background(), `SELECT count(*) FROM asset_preservation_events WHERE id = $1`, ev).Scan(&kept)
			if kept != 1 {
				t.Fatal("the local check was removed")
			}
		})
	}
	declined("a newer original before recording", assetsend.ProvenanceBytesChanged, func(a *asset, _ grant, _ uuid.UUID) {
		f.newVersion(a, 2)
	})
	declined("an incompatible newer announcement delivered", assetsend.ProvenanceNotAnnounced, func(a *asset, _ grant, _ uuid.UUID) {
		f.laterAnnouncement(*a, 2, strings.Repeat("cd", 32), f.peer, time.Now())
	})
	declined("the pinned delivery moved to the check's instant", assetsend.ProvenanceNotAnnounced, func(_ *asset, g grant, ev uuid.UUID) {
		f.exec(`UPDATE federation_outbox SET sent_at = (SELECT occurred_at FROM asset_preservation_events WHERE id = $3)
			WHERE activity_id = $1 AND peer_id = $2`, g.announcement, f.peer, ev)
	})
	declined("the pinned delivery is not the recorded instant", assetsend.ProvenanceNotAnnounced, func(_ *asset, g grant, _ uuid.UUID) {
		f.exec(`UPDATE federation_outbox SET sent_at = sent_at - interval '1 microsecond' WHERE activity_id = $1 AND peer_id = $2`, g.announcement, f.peer)
	})
	declined("a later announcement never stands in for the pinned one", assetsend.ProvenanceNotAnnounced, func(a *asset, g grant, _ uuid.UUID) {
		f.setOutbox(g.announcement, f.peer, "failed")
		f.laterAnnouncement(*a, 2, a.hash, f.peer, time.Now())
	})

	t.Run("a newer original after recording refuses the queued send", func(t *testing.T) {
		a, _ := f.fixityReady()
		ev := f.check(a, a.hash, "original", "digest_match", time.Now())
		r := f.decideFixity(ev, f.peer, f.fixityWork())
		if r.state != "recorded" {
			t.Fatalf("decided %+v", r)
		}
		if _, err := f.fixityMember(*r.activity, f.peer); err != nil {
			t.Fatalf("before the change: %v", err)
		}
		f.newVersion(&a, 2)
		if _, err := f.fixityMember(*r.activity, f.peer); !errors.Is(err, federation.ErrNotFederated) {
			t.Fatalf("after a newer original: %v", err)
		}
	})
	t.Run("an incompatible newer announcement after recording refuses the queued send", func(t *testing.T) {
		a, _ := f.fixityReady()
		ev := f.check(a, a.hash, "original", "digest_match", time.Now())
		r := f.decideFixity(ev, f.peer, f.fixityWork())
		f.laterAnnouncement(a, 2, strings.Repeat("cd", 32), f.peer, time.Now())
		if _, err := f.fixityMember(*r.activity, f.peer); !errors.Is(err, federation.ErrNotFederated) {
			t.Fatalf("after an incompatible announcement: %v", err)
		}
	})
	t.Run("the same bytes under a newer announcement are still sent", func(t *testing.T) {
		a, _ := f.fixityReady()
		ev := f.check(a, a.hash, "original", "digest_match", time.Now())
		f.laterAnnouncement(a, 2, a.hash, f.peer, time.Now())
		r := f.decideFixity(ev, f.peer, f.fixityWork())
		if r.state != "recorded" {
			t.Fatalf("decided %+v", r)
		}
		if _, err := f.fixityMember(*r.activity, f.peer); err != nil {
			t.Fatalf("member: %v", err)
		}
	})
}
