// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1577 (spec v1 §17.4, ADR 0101): the receiver of aa:Provenance between two
// real servers, before any sender emits it. A uploads, seals, grants and
// announces an asset; B imports and verifies it. A's events about it reach
// B's production inbox and dispatcher, which keep each as A's claim about the
// exact received record, apart from what B observed itself.
//
// Test-only, labelled where installed: the TEST-ONLY ADVERTISEMENT of
// archival-1 and original-transfer-1 (archivalGate, newCASGate) before the
// real handshake; and MANUAL WIRE ENVELOPES: every aa:Provenance here is built
// and signed by the test with A's real actor key and A's instance key, held
// only in test memory (never printed, persisted or exported). This is
// receiver evidence; A's own sender, which also tells B about each transfer,
// settles before any claim is counted (asset_provenance_sender_gate_test.go).

package twostack_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/httpsig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/identity"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/users"
)

// provGate is an archival gate with A's signing keys, in memory only.
type provGate struct {
	*casGate
	actor     string
	actorPEM  []byte
	instKey   ed25519.PrivateKey
	instKeyID string
}

func newProvGate(t *testing.T) *provGate {
	t.Helper()
	ctx := context.Background()
	g := &provGate{casGate: archivalGate(t)}
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	var username string
	if err := g.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, g.a.admin).Scan(&username); err != nil {
		t.Fatalf("A's admin: %v", err)
	}
	g.actor = g.a.url + "/users/" + username
	km, err := users.NewHandler(g.a.pool, g.logger, nil).EnsureActorKeyMaterial(ctx, g.a.admin, g.a.url, username)
	if err != nil {
		t.Fatalf("A's actor key material: %v", err)
	}
	if g.actorPEM, err = km.DecryptSigningPrivateKey(); err != nil {
		t.Fatalf("A's actor key: %v", err)
	}
	id, err := identity.NewManager(g.a.pool, g.logger).Load(ctx)
	if err != nil {
		t.Fatalf("A's identity: %v", err)
	}
	g.instKey, g.instKeyID = id.PrivateKey(), g.a.url+"/federation/instance#main-key"
	return g
}

func (g *provGate) assetURI(o original) string { return g.a.url + "/assets/" + o.asset.String() }

// versionOnB is the version URI B recorded for its record id.
func (g *provGate) versionOnB(id string) string {
	g.t.Helper()
	var v string
	if err := g.b.pool.QueryRow(context.Background(), `SELECT version_uri FROM federation_received_assets WHERE id = $1::uuid`, id).Scan(&v); err != nil {
		g.t.Fatal(err)
	}
	return v
}

// event is a fixity-check event about o's version and original.
func (g *provGate) event(o original, version string) map[string]any {
	return map[string]any{
		"id": g.a.url + "/events/" + uuid.NewString(), "eventType": "fixity-check", "dateTime": time.Now().UTC().Format(time.RFC3339Nano),
		"outcome": "success", "detail": "SHA-256 recomputed by the origin",
		"object": map[string]any{"asset": g.assetURI(o), "version": version, "contentUri": "cas://" + o.hash},
		"agents": []map[string]any{{"role": "executing-program", "software": map[string]string{"name": "artist-alley", "version": "0.12.0"}}},
	}
}

// build signs an aa:Provenance about object carrying ev as A's actor; an
// empty id is a fresh one.
func (g *provGate) build(id, object string, ev map[string]any) (*federation.Envelope, []byte) {
	g.t.Helper()
	return g.buildAs(g.actor, g.actorPEM, id, object, ev)
}

// buildAs is build signed as actor with key.
func (g *provGate) buildAs(actor string, key []byte, id, object string, ev map[string]any) (*federation.Envelope, []byte) {
	g.t.Helper()
	if id == "" {
		id = g.a.url + "/activities/" + uuid.NewString()
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		g.t.Fatal(err)
	}
	env := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityAAProvenance, ID: id, Actor: actor,
		Object: object, Published: time.Now().UTC(), Extra: map[string]json.RawMessage{federation.MemberArchivalEvent: raw}}
	if err := env.Sign(key, actor+"#main-key"); err != nil {
		g.t.Fatalf("setup: sign: %v", err)
	}
	body, err := env.Marshal()
	if err != nil {
		g.t.Fatalf("setup: marshal: %v", err)
	}
	return env, body
}

// post delivers body to B's inbox over TLS, HTTP-signed with A's instance
// key, and returns the status and reason.
func (g *provGate) post(body []byte) (int, string) {
	g.t.Helper()
	req, err := http.NewRequest(http.MethodPost, g.b.url+"/federation/inbox", bytes.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Host", req.URL.Host)
	if err := httpsig.SignAndAttach(req, body, g.instKeyID, g.instKey); err != nil {
		g.t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: g.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out.Reason
}

// settled waits for B's inbox row of id to leave pending.
func (g *provGate) settled(id string) (status, reason string) {
	g.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var r *string
		err := g.b.pool.QueryRow(context.Background(), `SELECT status, reject_reason FROM federation_inbox WHERE peer_id = $1 AND activity_uri = $2`,
			g.peerAonB, id).Scan(&status, &r)
		if err == nil && status != "pending" {
			if r != nil {
				reason = *r
			}
			return status, reason
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			g.t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	g.t.Fatalf("B's inbox row %s never settled", id)
	return "", ""
}

// claimsOnB are B's kept claims about o.
func (g *provGate) claimsOnB(o original) int {
	return g.countOnB(`SELECT count(*) FROM federation_received_asset_provenance WHERE peer_id = $1 AND origin_asset_uri = $2`, g.peerAonB, g.assetURI(o))
}

// observedOnB is everything B observed itself about record id: its state
// and grant, its files, its ledger, the pins of its bytes and its local
// preservation history.
func (g *provGate) observedOnB(id string, o original) string {
	g.t.Helper()
	var s string
	if err := g.b.pool.QueryRow(context.Background(), `SELECT concat_ws(' | ',
	    (SELECT state || coalesce(reason, '') || coalesce(authorizing_grant_id::text, '') FROM federation_received_assets WHERE id = $1::uuid),
	    (SELECT string_agg(position::text || role || state || coalesce(verified_at::text, ''), ',' ORDER BY position)
	       FROM federation_received_asset_files WHERE received_asset_id = $1::uuid),
	    (SELECT count(*)::text || coalesce(max(occurred_at)::text, '') FROM federation_transfer_events WHERE received_asset_id = $1::uuid),
	    (SELECT count(*)::text FROM storage_pins WHERE object_hash = $2),
	    (SELECT count(*)::text FROM asset_preservation_events))`, id, o.hash).Scan(&s); err != nil {
		g.t.Fatal(err)
	}
	return s
}

func TestTwoStack_AssetProvenance(t *testing.T) {
	g := newProvGate(t)
	ctx := context.Background()
	member := g.memberOnB()
	o, _, _, id := g.importedOnB()
	other, _, otherAnn, otherID := g.importedOnB()
	// A's own sender (asset_provenance_sender_gate_test.go) tells B about
	// each transfer; the claims below are counted after it settled.
	g.provenanceSettled(o)
	g.provenanceSettled(other)
	version := g.versionOnB(id)

	t.Run("a claim about the live asset is kept apart from what B observed", func(t *testing.T) {
		before := g.observedOnB(id, o)
		_, original0 := g.getOnB(member, "/federation/received-assets/"+id+"/original")
		// A claims a fixity failure of the file B verified itself.
		ev := g.event(o, version)
		ev["outcome"] = "failure"
		env, body := g.build("", g.assetURI(o), ev)
		if st, reason := g.post(body); st != http.StatusAccepted {
			t.Fatalf("receipt: %d %s", st, reason)
		}
		if st, reason := g.settled(env.ID); st != "processed" {
			t.Fatalf("dispatch: %s %s", st, reason)
		}
		var rec, ver, hash, outcome, actor string
		var pos int32
		if err := g.b.pool.QueryRow(ctx, `SELECT received_asset_id::text, version_uri, content_hash, file_position, outcome, actor_uri
		   FROM federation_received_asset_provenance WHERE peer_id = $1 AND activity_uri = $2`, g.peerAonB, env.ID).Scan(&rec, &ver, &hash, &pos, &outcome, &actor); err != nil {
			t.Fatalf("the claim on B: %v", err)
		}
		// The position B recorded for those bytes, held by exactly one file.
		var held int
		var at int32
		if err := g.b.pool.QueryRow(ctx, `SELECT count(*), min(position) FROM federation_received_asset_files
		   WHERE received_asset_id = $1::uuid AND object_hash = $2`, id, o.hash).Scan(&held, &at); err != nil || held != 1 {
			t.Fatalf("B's files holding the original: %d (%v)", held, err)
		}
		if rec != id || ver != version || hash != o.hash || pos != at || outcome != "failure" || actor != g.actor {
			t.Fatalf("claim: record %s version %s hash %s pos %d (want %d) %s %s", rec, ver, hash, pos, at, outcome, actor)
		}
		if after := g.observedOnB(id, o); after != before {
			t.Fatalf("the claim changed what B observed:\nbefore %s\nafter  %s", before, after)
		}
		if st, got := g.getOnB(member, "/federation/received-assets/"+id+"/original"); st != http.StatusOK || !bytes.Equal(got, original0) {
			t.Fatalf("B's original after the claim: %d", st)
		}
	})

	t.Run("optional fields: no version and no content name the current record", func(t *testing.T) {
		ev := g.event(o, version)
		ev["object"] = map[string]any{"asset": g.assetURI(o)}
		delete(ev, "detail")
		ev["eventType"] = "transfer"
		env, body := g.build("", g.assetURI(o), ev)
		if st, reason := g.post(body); st != http.StatusAccepted {
			t.Fatalf("receipt: %d %s", st, reason)
		}
		if st, reason := g.settled(env.ID); st != "processed" {
			t.Fatalf("dispatch: %s %s", st, reason)
		}
		var rec string
		var ver, hash *string
		var pos *int32
		if err := g.b.pool.QueryRow(ctx, `SELECT received_asset_id::text, version_uri, content_hash, file_position
		   FROM federation_received_asset_provenance WHERE peer_id = $1 AND activity_uri = $2`, g.peerAonB, env.ID).Scan(&rec, &ver, &hash, &pos); err != nil ||
			rec != id || ver != nil || hash != nil || pos != nil {
			t.Fatalf("bare claim: %s %v %v %v %v", rec, ver, hash, pos, err)
		}
	})

	t.Run("replay and id conflict keep the accepted claim", func(t *testing.T) {
		ev := g.event(o, version)
		env, body := g.build("", g.assetURI(o), ev)
		if st, _ := g.post(body); st != http.StatusAccepted {
			t.Fatal(st)
		}
		g.settled(env.ID)
		n := g.claimsOnB(o)
		var kept string
		if err := g.b.pool.QueryRow(ctx, `SELECT event::text FROM federation_received_asset_provenance WHERE peer_id = $1 AND activity_uri = $2`,
			g.peerAonB, env.ID).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		// The exact redelivery is a replay at receipt.
		if st, reason := g.post(body); st == http.StatusAccepted {
			t.Fatalf("redelivery accepted again: %d %s", st, reason)
		}
		// Another activity reusing the event id: refused at dispatch.
		ev2 := map[string]any{}
		for k, v := range ev {
			ev2[k] = v
		}
		ev2["outcome"] = "warning"
		env2, body2 := g.build("", g.assetURI(o), ev2)
		if st, _ := g.post(body2); st != http.StatusAccepted {
			t.Fatal(st)
		}
		if st, reason := g.settled(env2.ID); st != "rejected" || reason != string(federation.InboxStatusReplay) {
			t.Fatalf("event id reused: %s %s", st, reason)
		}
		var now string
		if err := g.b.pool.QueryRow(ctx, `SELECT event::text FROM federation_received_asset_provenance WHERE peer_id = $1 AND activity_uri = $2`,
			g.peerAonB, env.ID).Scan(&now); err != nil || now != kept || g.claimsOnB(o) != n {
			t.Fatalf("the accepted claim changed: %v (%d claims, want %d)", err, g.claimsOnB(o), n)
		}
	})

	t.Run("another authenticated actor of A: refused like any mismatch", func(t *testing.T) {
		before := g.claimsOnB(o)
		name := "prov-" + uuid.NewString()[:8]
		var ref int64
		if err := g.a.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Second actor', 1) RETURNING ref`, name).Scan(&ref); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = g.a.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, ref) })
		km, err := users.NewHandler(g.a.pool, g.logger, nil).EnsureActorKeyMaterial(ctx, ref, g.a.url, name)
		if err != nil {
			t.Fatal(err)
		}
		key, err := km.DecryptSigningPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		env, body := g.buildAs(g.a.url+"/users/"+name, key, "", g.assetURI(o), g.event(o, version))
		if st, reason := g.post(body); st != http.StatusAccepted {
			t.Fatalf("receipt (the actor's signature verifies): %d %s", st, reason)
		}
		if st, reason := g.settled(env.ID); st != "rejected" || reason != string(federation.InboxStatusUnsharedObject) {
			t.Fatalf("another actor: %s %s", st, reason)
		}
		if g.claimsOnB(o) != before {
			t.Fatal("a claim by another actor was kept")
		}
	})

	t.Run("mismatches: another asset's version, another origin's asset", func(t *testing.T) {
		before := g.claimsOnB(o)
		ev := g.event(o, g.versionOnB(otherID))
		delete(ev["object"].(map[string]any), "contentUri")
		env, body := g.build("", g.assetURI(o), ev)
		if st, _ := g.post(body); st != http.StatusAccepted {
			t.Fatal(st)
		}
		if st, reason := g.settled(env.ID); st != "rejected" || reason != string(federation.InboxStatusUnsharedObject) {
			t.Fatalf("another asset's version: %s %s", st, reason)
		}
		// Bytes of the other asset under this asset's version.
		ev = g.event(o, version)
		ev["object"].(map[string]any)["contentUri"] = "cas://" + other.hash
		env, body = g.build("", g.assetURI(o), ev)
		if st, _ := g.post(body); st != http.StatusAccepted {
			t.Fatal(st)
		}
		if st, reason := g.settled(env.ID); st != "rejected" || reason != string(federation.InboxStatusUnsharedObject) {
			t.Fatalf("another asset's bytes: %s %s", st, reason)
		}
		// An asset of another origin: refused at receipt, never stored.
		foreign := "https://third.example/assets/" + o.asset.String()
		fev := g.event(o, version)
		fev["object"].(map[string]any)["asset"] = foreign
		env, body = g.build("", foreign, fev)
		if st, reason := g.post(body); st != http.StatusBadRequest || reason != string(federation.InboxStatusInvalidMember) {
			t.Fatalf("another origin's asset: %d %s", st, reason)
		}
		if n := g.countOnB(`SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, env.ID); n != 0 {
			t.Fatalf("%d rows stored", n)
		}
		if g.claimsOnB(o) != before {
			t.Fatal("a mismatched claim was kept")
		}
	})

	t.Run("after the origin withdraws the asset, a claim is refused", func(t *testing.T) {
		before := g.claimsOnB(other)
		g.deleteOnA(other, "")
		wd, _ := g.withdrawalOnA(other)
		g.outboxStatusOnA(wd, "sent")
		g.recordStateOnB(otherAnn, "withdrawn/withdrawn")
		env, body := g.build("", g.assetURI(other), g.event(other, g.versionOnB(otherID)))
		if st, _ := g.post(body); st != http.StatusAccepted {
			t.Fatal(st)
		}
		if st, reason := g.settled(env.ID); st != "rejected" || reason != string(federation.InboxStatusUnsharedObject) {
			t.Fatalf("after the withdrawal: %s %s", st, reason)
		}
		if g.claimsOnB(other) != before {
			t.Fatal("a claim was kept about a withdrawn asset")
		}
		if n := g.countOnB(`SELECT count(*) FROM federation_received_assets WHERE id = $1::uuid AND state = 'withdrawn'`, otherID); n != 1 {
			t.Fatal("the withdrawn record changed")
		}
	})

	if strings.TrimSpace(g.observedOnB(id, o)) == "" {
		t.Fatal("no observation")
	}
}
