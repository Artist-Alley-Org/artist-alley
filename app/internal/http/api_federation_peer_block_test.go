// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 C1: the production inbound peer resolver (inboxPeerLookupFor, used by
// both inbox endpoints and CAS serving) decides on the peer's committed row,
// not on this process's by-URL cache. The fixture is an explicitly stale
// cache: this process's registry has the peer cached unblocked (asserted),
// and another writer, the production registry with no cache of its own,
// commits a block, so no invalidation reaches this cache. The resolver still
// answers the peer blocked and not enabled, keeps the canonical URL and key
// check, and follows the unblock and resume the same way.
//
// Skips without AA_DB_PASSWORD.

package http

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

func TestInboxPeerLookup_HonoursABlockBehindAStaleCache(t *testing.T) {
	pool := openPoolForSensitivity(t)
	t.Cleanup(pool.Close)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cacheReg := cache.NewRegistry(pool, logger) // not started: no invalidation arrives
	t.Cleanup(cacheReg.Stop)
	reg := peer.NewRegistry(pool, logger, cacheReg)
	other := peer.NewRegistry(pool, logger, nil)

	var admin int64
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Block lookup', 1) RETURNING ref`,
		"block-lookup-"+uuid.NewString()[:8]).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemKey, err := federation.PublicKeyToPEM(pub)
	if err != nil {
		t.Fatal(err)
	}
	url := "https://cached-" + uuid.NewString()[:8] + ".example"
	p, err := reg.Add(ctx, peer.AddInput{InstanceURL: url, DisplayName: "Cached peer", InstancePublicKey: string(pemKey),
		TrustTier: federation.TrustConnected, EncryptionPolicy: federation.EncryptionPlaintext, HandshakeByUserRef: admin})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, p.ID)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, admin)
	})
	lookup := inboxPeerLookupFor(reg)
	keyID := url + "/federation/instance#main-key"
	want := func(what string, enabled, blocked bool) {
		t.Helper()
		info, err := lookup.ByKeyID(ctx, keyID)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if info.ID != p.ID || info.InstanceURL != url || !info.InstancePublicKey.Equal(pub) || !info.Connected ||
			info.Enabled != enabled || info.Blocked != blocked {
			t.Fatalf("%s: %+v, want enabled=%v blocked=%v with the same identity and key", what, info, enabled, blocked)
		}
	}
	want("before the block", true, false)
	if c, err := reg.ByInstanceURL(ctx, url); err != nil || c.Blocked || !c.Enabled { // warm
		t.Fatalf("warm cache: %v %+v", err, c)
	}

	set := func(in peer.UpdateInput) {
		t.Helper()
		if _, err := other.Update(ctx, p.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	yes, no := true, false
	set(peer.UpdateInput{Blocked: &yes})
	if c, err := reg.ByInstanceURL(ctx, url); err != nil || c.Blocked || !c.Enabled {
		t.Fatalf("fixture: the cache is no longer stale (%v %+v)", err, c)
	}
	want("blocked by another writer, cache stale", false, true)
	set(peer.UpdateInput{Blocked: &no})
	want("unblocked, still paused", false, false)
	set(peer.UpdateInput{Enabled: &yes})
	want("resumed", true, false)

	if _, err := lookup.ByKeyID(ctx, "https://unknown-"+uuid.NewString()[:8]+".example/federation/instance#main-key"); err != inbox.ErrPeerNotFound {
		t.Fatalf("unknown key id: %v, want ErrPeerNotFound", err)
	}
}
