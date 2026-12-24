// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1526: SigningKeyResolver against a fake paired peer. The peer's
// actor document endpoint verifies our instance HTTP signature, counts
// fetches and serves whatever the test configures.

package remote_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/httpsig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/remote"
)

// instanceSigner signs requests with this test instance's key.
type instanceSigner struct {
	keyID string
	priv  ed25519.PrivateKey
}

func (s instanceSigner) Sign(req *http.Request, body []byte) error {
	if req.Header.Get("Host") == "" {
		req.Header.Set("Host", req.URL.Host)
	}
	return httpsig.SignAndAttach(req, body, s.keyID, s.priv)
}

type fakePeer struct {
	t       *testing.T
	srv     *httptest.Server
	peer    inbox.PeerInfo
	ourPub  ed25519.PublicKey
	fetches atomic.Int32
	// serve answers a verified GET for actorURI.
	mu    sync.Mutex
	serve func(w http.ResponseWriter, r *http.Request, actorURI string)
	// sigErr records a request whose instance signature failed.
	sigErr atomic.Value
}

func (p *fakePeer) handler(w http.ResponseWriter, r *http.Request) {
	p.fetches.Add(1)
	if _, err := httpsig.Verify(r, []byte{}, func(string) (ed25519.PublicKey, error) { return p.ourPub, nil }, time.Now()); err != nil {
		p.sigErr.Store(err.Error())
		http.Error(w, "unsigned", http.StatusUnauthorized)
		return
	}
	p.mu.Lock()
	serve := p.serve
	p.mu.Unlock()
	serve(w, r, p.srv.URL+r.URL.Path)
}

func (p *fakePeer) setServe(f func(w http.ResponseWriter, r *http.Request, actorURI string)) {
	p.mu.Lock()
	p.serve = f
	p.mu.Unlock()
}

// serveKey answers with a well-formed actor document for key.
func serveKey(key ed25519.PublicKey) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, actorURI string) {
		pemBytes, _ := federation.PublicKeyToPEM(key)
		_ = json.NewEncoder(w).Encode(remote.ActorDocument{
			ID: actorURI, Type: "Person",
			PublicKey: remote.ActorDocumentPubKey{ID: actorURI + "#main-key", Owner: actorURI, PublicKeyPEM: string(pemBytes)},
		})
	}
}

// newSigningFixture seeds a paired peer at a fake server and returns a
// resolver signing as "us".
func newSigningFixture(t *testing.T) (*fakePeer, *remote.SigningKeyResolver, *pgxpool.Pool) {
	t.Helper()
	pool := openPool(t)
	// Registered first, so it runs after the fixture's own cleanup.
	t.Cleanup(pool.Close)
	return newSigningFixtureOn(t, pool)
}

// newSigningFixtureOn is newSigningFixture on a pool the caller opened
// and closes.
func newSigningFixtureOn(t *testing.T, pool *pgxpool.Pool) (*fakePeer, *remote.SigningKeyResolver, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	ourPub, ourPriv, _ := ed25519.GenerateKey(rand.Reader)
	fp := &fakePeer{t: t, ourPub: ourPub}
	fp.srv = httptest.NewServer(http.HandlerFunc(fp.handler))
	t.Cleanup(fp.srv.Close)

	var ownerRef int64
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (username) VALUES ($1) RETURNING ref`,
		"sigkey_owner_"+randHex(t, 4)).Scan(&ownerRef); err != nil {
		t.Fatalf("owner: %v", err)
	}
	peerID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO federation_peers (id, instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		VALUES ($1, $2, 'SIGKEY', '-----BEGIN PUBLIC KEY-----\nfake\n-----END PUBLIC KEY-----',
		        'connected', 'plaintext', TRUE, 'connected', $3)`,
		peerID, fp.srv.URL, ownerRef); err != nil {
		t.Fatalf("peer: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, ownerRef)
	})
	fp.peer = inbox.PeerInfo{ID: peerID, InstanceURL: fp.srv.URL, Enabled: true, Connected: true}
	r := remote.NewSigningKeyResolver(pool, instanceSigner{keyID: "https://us.example/federation/instance#main-key", priv: ourPriv}, nil)
	return fp, r, pool
}

func TestSigningKey_FetchesSignedThenPins(t *testing.T) {
	fp, r, pool := newSigningFixture(t)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp.setServe(serveKey(key))
	actor := fp.srv.URL + "/users/alice"

	got, err := r.SigningKey(context.Background(), fp.peer, actor)
	if err != nil {
		t.Fatalf("SigningKey: %v (peer saw signature error: %v)", err, fp.sigErr.Load())
	}
	if !got.PublicKey.Equal(key) {
		t.Error("wrong key")
	}
	var pinned []byte
	var keyID string
	var lifetime int64
	if err := pool.QueryRow(context.Background(),
		`SELECT signing_public_key, signing_key_id, key_lifetime FROM federation_remote_actors WHERE actor_uri = $1`, actor,
	).Scan(&pinned, &keyID, &lifetime); err != nil || !ed25519.PublicKey(pinned).Equal(key) || keyID != actor+"#main-key" {
		t.Errorf("pin row: key match=%v keyID=%q err=%v", ed25519.PublicKey(pinned).Equal(key), keyID, err)
	}
	// #1581: the new pin's lifetime is the RETURNING row's, which is the
	// row's stored lifetime.
	if got.Lifetime < 1 || got.Lifetime != lifetime {
		t.Errorf("new pin lifetime %d, row has %d", got.Lifetime, lifetime)
	}
	// Second lookup is served from the pin, with the same pair.
	again, err := r.SigningKey(context.Background(), fp.peer, actor)
	if err != nil {
		t.Fatal(err)
	}
	if !again.PublicKey.Equal(key) || again.Lifetime != lifetime {
		t.Errorf("existing pin: key match=%v lifetime %d, want %d", again.PublicKey.Equal(key), again.Lifetime, lifetime)
	}
	if n := fp.fetches.Load(); n != 1 {
		t.Errorf("fetches: %d want 1", n)
	}
}

// A pinned key is never replaced: the peer serving a new key changes
// nothing (rotation is #1581).
func TestSigningKey_PinNeverRotates(t *testing.T) {
	fp, r, _ := newSigningFixture(t)
	first, _, _ := ed25519.GenerateKey(rand.Reader)
	second, _, _ := ed25519.GenerateKey(rand.Reader)
	actor := fp.srv.URL + "/users/alice"
	fp.setServe(serveKey(first))
	pinnedPair, err := r.SigningKey(context.Background(), fp.peer, actor)
	if err != nil {
		t.Fatal(err)
	}
	fp.setServe(serveKey(second))
	got, err := r.SigningKey(context.Background(), fp.peer, actor)
	if err != nil || !got.PublicKey.Equal(first) || got.Lifetime != pinnedPair.Lifetime {
		t.Errorf("after the peer changed key: got first=%v lifetime %d (pinned %d) err=%v; the pin must hold",
			got.PublicKey.Equal(first), got.Lifetime, pinnedPair.Lifetime, err)
	}
	// A second resolver (another process) also sees the pin.
	_, ourPriv, _ := ed25519.GenerateKey(rand.Reader)
	r2 := remote.NewSigningKeyResolver(openPool(t), instanceSigner{keyID: "k", priv: ourPriv}, nil)
	got, err = r2.SigningKey(context.Background(), fp.peer, actor)
	if err != nil || !got.PublicKey.Equal(first) || got.Lifetime != pinnedPair.Lifetime {
		t.Errorf("fresh resolver: got first=%v lifetime %d (pinned %d) err=%v", got.PublicKey.Equal(first), got.Lifetime, pinnedPair.Lifetime, err)
	}
	if n := fp.fetches.Load(); n != 1 {
		t.Errorf("fetches: %d want 1", n)
	}
}

func TestSigningKey_ConcurrentFirstLookups_OneFetch(t *testing.T) {
	fp, r, pool := newSigningFixture(t)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	gate := make(chan struct{})
	fp.setServe(func(w http.ResponseWriter, req *http.Request, actorURI string) {
		<-gate
		serveKey(key)(w, req, actorURI)
	})
	actor := fp.srv.URL + "/users/alice"
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	lifetimes := make(chan int64, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := r.SigningKey(context.Background(), fp.peer, actor)
			if err == nil && !got.PublicKey.Equal(key) {
				err = errors.New("wrong key")
			}
			lifetimes <- got.Lifetime
			errs <- err
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	close(lifetimes)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if n := fp.fetches.Load(); n != 1 {
		t.Errorf("fetches: %d want 1 (coalesced)", n)
	}
	// #1581: every caller, the singleflight sharers included, got the
	// pinned row's lifetime with the key.
	want := rowLifetime(t, pool, actor)
	for lt := range lifetimes {
		if lt != want {
			t.Errorf("lifetime %d, row has %d", lt, want)
		}
	}
}

// rowLifetime reads an actor row's key_lifetime.
func rowLifetime(t *testing.T, pool *pgxpool.Pool, actor string) int64 {
	t.Helper()
	var lt int64
	if err := pool.QueryRow(context.Background(),
		`SELECT key_lifetime FROM federation_remote_actors WHERE actor_uri = $1`, actor).Scan(&lt); err != nil {
		t.Fatalf("lifetime: %v", err)
	}
	return lt
}

// #1581: a concurrent pin that wins between our read and our pin insert
// is returned from the re-read, with the WINNER's key and the lifetime
// of the winner's row, never our fetched key.
func TestSigningKey_ConcurrentWinner_ReturnsWinnerPair(t *testing.T) {
	fp, r, pool := newSigningFixture(t)
	ours, _, _ := ed25519.GenerateKey(rand.Reader)
	winner, _, _ := ed25519.GenerateKey(rand.Reader)
	actor := fp.srv.URL + "/users/alice"
	fp.setServe(func(w http.ResponseWriter, req *http.Request, actorURI string) {
		// Another process pins first, while our fetch is in flight.
		if _, err := pool.Exec(context.Background(), `
			INSERT INTO federation_remote_actors (actor_uri, peer_id, signing_public_key, signing_key_id, signing_key_pinned_at)
			VALUES ($1, $2, $3, $4, NOW())`, actorURI, fp.peer.ID, []byte(winner), actorURI+"#main-key"); err != nil {
			t.Errorf("winner pin: %v", err)
		}
		serveKey(ours)(w, req, actorURI)
	})
	got, err := r.SigningKey(context.Background(), fp.peer, actor)
	if err != nil {
		t.Fatal(err)
	}
	if !got.PublicKey.Equal(winner) || got.PublicKey.Equal(ours) {
		t.Error("the concurrent winner's key must be returned")
	}
	if want := rowLifetime(t, pool, actor); got.Lifetime != want {
		t.Errorf("lifetime %d, winner row has %d", got.Lifetime, want)
	}
}

// #1581: the lifetime is the row's at the read. After the documented
// manual clear and a re-pin of the same bytes, the row has a new
// lifetime and the resolver returns it, from a fresh resolver too.
func TestSigningKey_RePin_ReturnsNewLifetime(t *testing.T) {
	fp, r, pool := newSigningFixture(t)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp.setServe(serveKey(key))
	actor := fp.srv.URL + "/users/alice"
	first, err := r.SigningKey(context.Background(), fp.peer, actor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE federation_remote_actors
		SET signing_public_key = NULL, signing_key_id = NULL, signing_key_pinned_at = NULL WHERE actor_uri = $1`, actor); err != nil {
		t.Fatal(err)
	}
	second, err := r.SigningKey(context.Background(), fp.peer, actor)
	if err != nil {
		t.Fatal(err)
	}
	want := rowLifetime(t, pool, actor)
	if !second.PublicKey.Equal(key) || second.Lifetime != want || second.Lifetime == first.Lifetime {
		t.Errorf("re-pin: key match=%v lifetime %d (row %d, first %d)", second.PublicKey.Equal(key), second.Lifetime, want, first.Lifetime)
	}
	if n := fp.fetches.Load(); n != 2 {
		t.Errorf("fetches: %d want 2", n)
	}
}

// A URI that is not an actor of the peer is refused with no request at
// all: the resolver never fetches an arbitrary URL.
func TestSigningKey_ForeignURI_NoFetch(t *testing.T) {
	fp, r, _ := newSigningFixture(t)
	fp.setServe(serveKey(ed25519.PublicKey(make([]byte, 32))))
	for _, uri := range []string{
		"https://evil.example/users/alice",
		fp.srv.URL + "/admin",
		fp.srv.URL + "/users/alice/../../admin",
		fp.srv.URL + "/users/alice?redirect=https://evil.example",
	} {
		if _, err := r.SigningKey(context.Background(), fp.peer, uri); !errors.Is(err, inbox.ErrActorUnknown) {
			t.Errorf("%s: err=%v want ErrActorUnknown", uri, err)
		}
	}
	if n := fp.fetches.Load(); n != 0 {
		t.Errorf("fetches: %d want 0", n)
	}
}

func TestSigningKey_BadDocuments_Unknown(t *testing.T) {
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	pemBytes, _ := federation.PublicKeyToPEM(key)
	for _, c := range []struct {
		name  string
		serve func(w http.ResponseWriter, r *http.Request, actorURI string)
	}{
		{"404", func(w http.ResponseWriter, r *http.Request, _ string) { http.NotFound(w, r) }},
		{"410", func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusGone) }},
		{"not JSON", func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = w.Write([]byte("<html>")) }},
		{"id mismatch", func(w http.ResponseWriter, _ *http.Request, actorURI string) {
			_ = json.NewEncoder(w).Encode(remote.ActorDocument{ID: actorURI + "x",
				PublicKey: remote.ActorDocumentPubKey{ID: actorURI + "#main-key", Owner: actorURI, PublicKeyPEM: string(pemBytes)}})
		}},
		{"key id mismatch", func(w http.ResponseWriter, _ *http.Request, actorURI string) {
			_ = json.NewEncoder(w).Encode(remote.ActorDocument{ID: actorURI,
				PublicKey: remote.ActorDocumentPubKey{ID: actorURI + "#other", Owner: actorURI, PublicKeyPEM: string(pemBytes)}})
		}},
		{"owner mismatch", func(w http.ResponseWriter, _ *http.Request, actorURI string) {
			_ = json.NewEncoder(w).Encode(remote.ActorDocument{ID: actorURI,
				PublicKey: remote.ActorDocumentPubKey{ID: actorURI + "#main-key", Owner: "https://evil.example/users/x", PublicKeyPEM: string(pemBytes)}})
		}},
		{"bad PEM", func(w http.ResponseWriter, _ *http.Request, actorURI string) {
			_ = json.NewEncoder(w).Encode(remote.ActorDocument{ID: actorURI,
				PublicKey: remote.ActorDocumentPubKey{ID: actorURI + "#main-key", Owner: actorURI, PublicKeyPEM: "nope"}})
		}},
		{"oversized", func(w http.ResponseWriter, _ *http.Request, _ string) {
			_, _ = w.Write([]byte(`{"id":"` + strings.Repeat("a", remote.ActorDocumentMaxBytes) + `"}`))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fp, r, pool := newSigningFixture(t)
			fp.setServe(c.serve)
			actor := fp.srv.URL + "/users/alice"
			if _, err := r.SigningKey(context.Background(), fp.peer, actor); !errors.Is(err, inbox.ErrActorUnknown) {
				t.Errorf("err=%v want ErrActorUnknown", err)
			}
			var n int
			_ = pool.QueryRow(context.Background(),
				`SELECT COUNT(*) FROM federation_remote_actors WHERE actor_uri = $1 AND signing_public_key IS NOT NULL`, actor).Scan(&n)
			if n != 0 {
				t.Error("an invalid document was pinned")
			}
		})
	}
}

// A redirect is refused and its target is never contacted.
func TestSigningKey_Redirect_NotFollowed(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
	}))
	t.Cleanup(target.Close)
	fp, r, _ := newSigningFixture(t)
	fp.setServe(func(w http.ResponseWriter, req *http.Request, _ string) {
		http.Redirect(w, req, target.URL+"/users/alice", http.StatusFound)
	})
	if _, err := r.SigningKey(context.Background(), fp.peer, fp.srv.URL+"/users/alice"); !errors.Is(err, inbox.ErrActorUnknown) {
		t.Errorf("err=%v want ErrActorUnknown", err)
	}
	if targetHits.Load() != 0 {
		t.Error("redirect target was contacted")
	}
}

// Failures that may clear are transient: never ErrActorUnknown (which
// the inbox answers terminally) and never a key.
func TestSigningKey_TransientFailures(t *testing.T) {
	for _, c := range []struct {
		name  string
		serve func(w http.ResponseWriter, r *http.Request, actorURI string)
	}{
		{"500", func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusInternalServerError) }},
		{"503", func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusServiceUnavailable) }},
		{"timeout", func(w http.ResponseWriter, r *http.Request, _ string) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fp, r, _ := newSigningFixture(t)
			r.SetFetchTimeout(200 * time.Millisecond)
			fp.setServe(c.serve)
			key, err := r.SigningKey(context.Background(), fp.peer, fp.srv.URL+"/users/alice")
			if err == nil || key.PublicKey != nil || key.Lifetime != 0 || errors.Is(err, inbox.ErrActorUnknown) {
				t.Errorf("key=%v err=%v; want a transient error", key, err)
			}
		})
	}
}

// An actor pinned to another peer row is unknown for this one.
func TestSigningKey_PinnedToOtherPeer_Unknown(t *testing.T) {
	fp, r, _ := newSigningFixture(t)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp.setServe(serveKey(key))
	actor := fp.srv.URL + "/users/alice"
	if _, err := r.SigningKey(context.Background(), fp.peer, actor); err != nil {
		t.Fatal(err)
	}
	other := fp.peer
	other.ID = uuid.New()
	if _, err := r.SigningKey(context.Background(), other, actor); !errors.Is(err, inbox.ErrActorUnknown) {
		t.Errorf("err=%v want ErrActorUnknown", err)
	}
}

// --- #1581 S3: first-contact list capture (SigningKeyWithList) ---------

// docWithList serves a well-formed actor document for key with extra raw
// members (a fragment such as `"aa:encryptionPublicKeys":[...]`) appended
// after the signing members.
func docWithList(key ed25519.PublicKey, extra string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, actorURI string) {
		pemBytes, _ := federation.PublicKeyToPEM(key)
		pemJSON, _ := json.Marshal(string(pemBytes))
		doc := `{"id":"` + actorURI + `","type":"Person","preferredUsername":"alice","publicKey":{"id":"` + actorURI +
			`#main-key","owner":"` + actorURI + `","publicKeyPem":` + string(pemJSON) + `}`
		if extra != "" {
			doc += "," + extra
		}
		_, _ = w.Write([]byte(doc + "}"))
	}
}

// listKey is a synthetic 32-byte X25519 public key for version v.
func listKey(v int) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(v*7 + i)
	}
	return k
}

// listMember renders an aa:encryptionPublicKeys member for versions,
// given highest first.
func listMember(versions ...int) string {
	es := make([]string, len(versions))
	for i, v := range versions {
		es[i] = `{"type":"aa:X25519PublicKey","publicKeyBase64":"` + base64.StdEncoding.EncodeToString(listKey(v)) + `","version":` + strconv.Itoa(v) + `}`
	}
	return `"aa:encryptionPublicKeys":[` + strings.Join(es, ",") + `]`
}

func setHistorySwitch(t *testing.T, pool *pgxpool.Pool, raw string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO system_config (key, value) VALUES ($1, $2::jsonb)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, remote.KeyHistorySwitchKey, raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM system_config WHERE key = $1`, remote.KeyHistorySwitchKey)
	})
}

// tokenPos is how many list tokens the sequence has handed out so far.
func tokenPos(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var last int64
	var called bool
	if err := pool.QueryRow(context.Background(), `SELECT last_value, is_called FROM federation_remote_encryption_key_list_token_seq`).Scan(&last, &called); err != nil {
		t.Fatal(err)
	}
	if called {
		return last
	}
	return last - 1
}

// noLedger fails when the actor has any observation or list-state row.
func noLedger(t *testing.T, pool *pgxpool.Pool, actor string) {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM federation_remote_encryption_key_observations WHERE actor_uri = $1)
		+ (SELECT count(*) FROM federation_remote_encryption_key_lists WHERE actor_uri = $1)`, actor).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("ledger rows for %s: %d", actor, n)
	}
}

func TestSigningKeyWithList_FetcherCapturesAMatchingList(t *testing.T) {
	fp, r, pool := newSigningFixture(t)
	setHistorySwitch(t, pool, `true`)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp.setServe(docWithList(key, listMember(3, 1)))
	actor := fp.srv.URL + "/users/alice"
	before := tokenPos(t, pool)
	t0 := time.Now()
	got, p, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
	t1 := time.Now()
	if err != nil || !got.PublicKey.Equal(key) || p == nil {
		t.Fatalf("got key=%v pending=%v err=%v", got.PublicKey.Equal(key), p != nil, err)
	}
	lt := rowLifetime(t, pool, actor)
	if got.Lifetime != lt || p.Capture.Lifetime != lt || p.ActorURI != actor || p.Capture.PeerID != fp.peer.ID {
		t.Fatalf("pending binding: %+v (row lifetime %d)", p.Capture, lt)
	}
	if !ed25519.PublicKey(p.Capture.SigningKey).Equal(key) || &p.Capture.SigningKey[0] == &got.PublicKey[0] {
		t.Fatal("pending pin is not an independent copy of the effective pin")
	}
	if p.Capture.ReceivedAt.Before(t0) || p.Capture.ReceivedAt.After(t1) {
		t.Fatalf("receipt time %v outside [%v, %v]", p.Capture.ReceivedAt, t0, t1)
	}
	if after := tokenPos(t, pool); after != before+1 || p.Token != after {
		t.Fatalf("tokens %d -> %d, pending token %d", before, after, p.Token)
	}
	if len(p.Entries) != 2 || p.Entries[0].Version != 3 || p.Entries[1].Version != 1 ||
		string(p.Entries[0].PublicKey) != string(listKey(3)) || string(p.Entries[1].PublicKey) != string(listKey(1)) {
		t.Fatalf("entries: %+v", p.Entries)
	}
	// Already pinned: the same pair, no list, no fetch, no token.
	again, p2, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
	if err != nil || p2 != nil || !again.PublicKey.Equal(key) || again.Lifetime != lt {
		t.Fatalf("pinned path: pending=%v err=%v", p2 != nil, err)
	}
	plain, err := r.SigningKey(context.Background(), fp.peer, actor)
	if err != nil || !plain.PublicKey.Equal(key) || plain.Lifetime != lt {
		t.Fatalf("SigningKey after capture: %v", err)
	}
	if n := fp.fetches.Load(); n != 1 {
		t.Fatalf("fetches %d, want 1", n)
	}
	if after := tokenPos(t, pool); after != before+1 {
		t.Fatalf("tokens after the pinned calls: %d, want %d", after, before+1)
	}
	noLedger(t, pool, actor)
}

// A list that is absent or malformed is no list at all. A valid list read
// with the history switch off is still captured, with token 0: it is never
// recorded (no token, no ledger) and serves only first-contact key
// adoption (ADR 0105 O4). Neither ever changes the signing key.
func TestSigningKeyWithList_OptionalListNeverChangesSigning(t *testing.T) {
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	for _, c := range []struct {
		name, extra, sw string
		adoptOnly       bool
	}{
		{"absent member", "", `true`, false},
		{"null member", `"aa:encryptionPublicKeys":null`, `true`, false},
		{"not an array", `"aa:encryptionPublicKeys":{"type":"aa:X25519PublicKey"}`, `true`, false},
		{"empty list", `"aa:encryptionPublicKeys":[]`, `true`, false},
		{"unsupported entry type", strings.Replace(listMember(2), "aa:X25519PublicKey", "aa:Ed25519PublicKey", 1), `true`, false},
		{"ascending versions", listMember(1, 2), `true`, false},
		{"33 entries", listMember(33, 32, 31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1), `true`, false},
		{"duplicate list member", listMember(2) + "," + listMember(5), `true`, false},
		{"duplicate member elsewhere", listMember(2) + `,"type":"Service"`, `true`, false},
		{"switch absent", listMember(2), "", true},
		{"switch false", listMember(2), `false`, true},
		{"switch string true", listMember(2), `"true"`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fp, r, pool := newSigningFixture(t)
			if c.sw != "" {
				setHistorySwitch(t, pool, c.sw)
			}
			fp.setServe(docWithList(key, c.extra))
			actor := fp.srv.URL + "/users/alice"
			before := tokenPos(t, pool)
			got, p, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
			if err != nil || !got.PublicKey.Equal(key) || got.Lifetime != rowLifetime(t, pool, actor) {
				t.Fatalf("key=%v pending=%v err=%v", got.PublicKey.Equal(key), p != nil, err)
			}
			if c.adoptOnly {
				wantAdoptionOnly(t, p, actor, key, got.Lifetime, 2)
			} else if p != nil {
				t.Fatalf("a malformed or absent list was captured: %+v", p)
			}
			if after := tokenPos(t, pool); after != before {
				t.Fatalf("a token was allocated: %d -> %d", before, after)
			}
			noLedger(t, pool, actor)
		})
	}
}

// wantAdoptionOnly checks a list captured without a token (ADR 0105 O4):
// bound to the actor and the pin it was read with, token 0, the parsed
// entries current first.
func wantAdoptionOnly(t *testing.T, p *inbox.PendingKeyList, actor string, pin ed25519.PublicKey, lifetime int64, versions ...int32) {
	t.Helper()
	if p == nil || p.Token != 0 || p.ActorURI != actor || !bytes.Equal(p.Capture.SigningKey, pin) || p.Capture.Lifetime != lifetime ||
		p.Capture.ReceivedAt.IsZero() || len(p.Entries) != len(versions) {
		t.Fatalf("want an adoption-only list for %s, got %+v", actor, p)
	}
	for i, v := range versions {
		if p.Entries[i].Version != v || len(p.Entries[i].PublicKey) != 32 {
			t.Fatalf("entry %d: %+v, want version %d", i, p.Entries[i], v)
		}
	}
}

// An unreadable switch or a failed token allocation keeps the list for
// adoption only (token 0, never recorded); a cancellation drops it.
func TestSigningKeyWithList_UnreadableSwitchTokenFailureAndCancellationDropOnlyTheList(t *testing.T) {
	key, _, _ := ed25519.GenerateKey(rand.Reader)

	t.Run("unreadable switch", func(t *testing.T) {
		fp, r, pool := newSigningFixture(t)
		setHistorySwitch(t, pool, `true`)
		// The test role may be a superuser, which privileges do not stop:
		// hide the table instead, so the switch read fails (42P01).
		if _, err := pool.Exec(context.Background(), `ALTER TABLE system_config RENAME TO system_config_r1078_hidden`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := pool.Exec(context.Background(), `ALTER TABLE system_config_r1078_hidden RENAME TO system_config`); err != nil {
				t.Errorf("restore: %v", err)
			}
		})
		fp.setServe(docWithList(key, listMember(2)))
		actor := fp.srv.URL + "/users/alice"
		before := tokenPos(t, pool)
		got, p, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
		if err != nil || !got.PublicKey.Equal(key) {
			t.Fatalf("key=%v pending=%v err=%v", got.PublicKey.Equal(key), p != nil, err)
		}
		// The list is kept for adoption only: no token, so never recorded.
		wantAdoptionOnly(t, p, actor, key, got.Lifetime, 2)
		// A signing-only caller never reads the switch.
		other := fp.srv.URL + "/users/bob"
		if got, err := r.SigningKey(context.Background(), fp.peer, other); err != nil || !got.PublicKey.Equal(key) {
			t.Fatalf("SigningKey with the switch unreadable: %v", err)
		}
		if after := tokenPos(t, pool); after != before {
			t.Fatalf("a token was allocated: %d -> %d", before, after)
		}
		noLedger(t, pool, actor)
	})

	t.Run("token allocation fails", func(t *testing.T) {
		fp, r, pool := newSigningFixture(t)
		setHistorySwitch(t, pool, `true`)
		var cur int64
		if err := pool.QueryRow(context.Background(), `SELECT nextval('federation_remote_encryption_key_list_token_seq')`).Scan(&cur); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(context.Background(), fmt.Sprintf(`ALTER SEQUENCE federation_remote_encryption_key_list_token_seq MAXVALUE %d`, cur)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := pool.Exec(context.Background(), `ALTER SEQUENCE federation_remote_encryption_key_list_token_seq NO MAXVALUE`); err != nil {
				t.Errorf("restore: %v", err)
			}
		})
		fp.setServe(docWithList(key, listMember(2)))
		actor := fp.srv.URL + "/users/alice"
		got, p, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
		if err != nil || !got.PublicKey.Equal(key) || got.Lifetime != rowLifetime(t, pool, actor) {
			t.Fatalf("key=%v pending=%v err=%v", got.PublicKey.Equal(key), p != nil, err)
		}
		// The list is kept for adoption only: no token, so never recorded.
		wantAdoptionOnly(t, p, actor, key, got.Lifetime, 2)
		if after := tokenPos(t, pool); after != cur {
			t.Fatalf("token position %d, want %d", after, cur)
		}
		noLedger(t, pool, actor)
	})

	t.Run("cancelled during capture", func(t *testing.T) {
		fp, r, pool := newSigningFixture(t)
		setHistorySwitch(t, pool, `true`)
		fp.setServe(docWithList(key, listMember(2)))
		actor := fp.srv.URL + "/users/alice"
		// Hold the switch table so the capture's read waits until the
		// request context ends, after the key is pinned.
		lockTx, err := pool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lockTx.Rollback(context.Background()) }()
		if _, err := lockTx.Exec(context.Background(), `LOCK TABLE system_config IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		before := tokenPos(t, pool)
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		got, p, err := r.SigningKeyWithList(ctx, fp.peer, actor)
		if err != nil || p != nil || !got.PublicKey.Equal(key) {
			t.Fatalf("key=%v pending=%v err=%v", got.PublicKey.Equal(key), p != nil, err)
		}
		if ctx.Err() == nil {
			t.Fatal("the capture finished before the context ended; the lock did not hold it")
		}
		_ = lockTx.Rollback(context.Background())
		if after := tokenPos(t, pool); after != before {
			t.Fatalf("a token was allocated: %d -> %d", before, after)
		}
		if got.Lifetime != rowLifetime(t, pool, actor) {
			t.Fatal("the pin was not kept")
		}
		noLedger(t, pool, actor)
	})
}

// cancelAtTracer is a pgx query tracer for the deterministic cancellation
// regressions. Under a context armed by armCancelAt, it records the sqlc
// name of every query started, and cancels that context when the named
// query completes without error: pgx calls TraceQueryEnd from the row's
// Close, after the real Scan succeeded and the connection stopped watching
// the context, so the generated method still returns its value and nil.
// Queries under any other context pass through untouched.
type cancelAtTracer struct{}

type cancelArm struct {
	name   string
	cancel context.CancelFunc
	mu     sync.Mutex
	fired  int
	seen   []string
}

type cancelArmKey struct{}

type traceSQLKey struct{}

func armCancelAt(name string) (context.Context, *cancelArm) {
	ctx, cancel := context.WithCancel(context.Background())
	a := &cancelArm{name: name, cancel: cancel}
	return context.WithValue(ctx, cancelArmKey{}, a), a
}

func (a *cancelArm) result() (int, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fired, append([]string(nil), a.seen...)
}

func (cancelAtTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if a, ok := ctx.Value(cancelArmKey{}).(*cancelArm); ok {
		a.mu.Lock()
		a.seen = append(a.seen, sqlcName(d.SQL))
		a.mu.Unlock()
	}
	return context.WithValue(ctx, traceSQLKey{}, d.SQL)
}

func (cancelAtTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	a, ok := ctx.Value(cancelArmKey{}).(*cancelArm)
	sql, _ := ctx.Value(traceSQLKey{}).(string)
	if !ok || d.Err != nil || sqlcName(sql) != a.name {
		return
	}
	a.mu.Lock()
	a.fired++
	a.mu.Unlock()
	a.cancel()
}

// sqlcName is the query name from a generated statement's "-- name: X"
// header, or "" for any other SQL.
func sqlcName(sql string) string {
	rest, ok := strings.CutPrefix(sql, "-- name: ")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, " ")
	return name
}

// tracedPool opens the test database like openPool, with cancelAtTracer.
func tracedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	base := openPool(t)
	cfg := base.Config()
	base.Close()
	cfg.ConnConfig.Tracer = cancelAtTracer{}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A cancellation that lands as a query of the first-contact path completes
// successfully keeps the key, the lifetime and the nil error, and drops
// only the list: after the pin no optional query starts, after the switch
// read no token is allocated, and after a successful token query the
// validated list is still dropped (that token is an unused sequence value).
func TestSigningKeyWithList_CancelledAsAQueryCompletesDropsOnlyTheList(t *testing.T) {
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	first := []string{"GetRemoteActorSigningKey", "GetRemoteActorSigningKey", "PinRemoteActorSigningKey"}
	for _, tc := range []struct {
		at     string
		seen   []string
		tokens int64
	}{
		{"PinRemoteActorSigningKey", first, 0},
		{"GetKeyHistorySwitch", append(append([]string(nil), first...), "GetKeyHistorySwitch"), 0},
		{"AllocateKeyListToken", append(append([]string(nil), first...), "GetKeyHistorySwitch", "AllocateKeyListToken"), 1},
	} {
		t.Run("after "+tc.at, func(t *testing.T) {
			fp, r, pool := newSigningFixtureOn(t, tracedPool(t))
			setHistorySwitch(t, pool, `true`)
			fp.setServe(docWithList(key, listMember(4, 2)))
			actor := fp.srv.URL + "/users/alice"
			before := tokenPos(t, pool)
			ctx, arm := armCancelAt(tc.at)
			got, p, err := r.SigningKeyWithList(ctx, fp.peer, actor)
			fired, seen := arm.result()
			if fired != 1 || ctx.Err() == nil {
				t.Fatalf("cancel fired %d times at %s (ctx err %v); queries %v", fired, tc.at, ctx.Err(), seen)
			}
			if strings.Join(seen, ",") != strings.Join(tc.seen, ",") {
				t.Fatalf("queries under the request context: %v, want %v", seen, tc.seen)
			}
			if err != nil || p != nil || !got.PublicKey.Equal(key) {
				t.Fatalf("key=%v pending=%v err=%v", got.PublicKey.Equal(key), p != nil, err)
			}
			lt := rowLifetime(t, pool, actor)
			if got.Lifetime != lt {
				t.Fatalf("lifetime %d, row %d", got.Lifetime, lt)
			}
			if after := tokenPos(t, pool); after != before+tc.tokens {
				t.Fatalf("tokens %d -> %d, want +%d", before, after, tc.tokens)
			}
			noLedger(t, pool, actor)
			plain, err := r.SigningKey(context.Background(), fp.peer, actor)
			if err != nil || !plain.PublicKey.Equal(key) || plain.Lifetime != lt {
				t.Fatalf("pin after the cancelled capture: %v", err)
			}
			if n := fp.fetches.Load(); n != 1 {
				t.Fatalf("fetches %d, want 1", n)
			}
		})
	}
}

func TestSigningKeyWithList_ConcurrentWinner(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("same bytes %v", same), func(t *testing.T) {
			fp, r, pool := newSigningFixture(t)
			setHistorySwitch(t, pool, `true`)
			ours, _, _ := ed25519.GenerateKey(rand.Reader)
			winner := ours
			if !same {
				winner, _, _ = ed25519.GenerateKey(rand.Reader)
			}
			actor := fp.srv.URL + "/users/alice"
			fp.setServe(func(w http.ResponseWriter, req *http.Request, actorURI string) {
				// Another process pins first, while our fetch is in flight.
				if _, err := pool.Exec(context.Background(), `
					INSERT INTO federation_remote_actors (actor_uri, peer_id, signing_public_key, signing_key_id, signing_key_pinned_at)
					VALUES ($1, $2, $3, $4, NOW())`, actorURI, fp.peer.ID, []byte(winner), actorURI+"#main-key"); err != nil {
					t.Errorf("winner pin: %v", err)
				}
				docWithList(ours, listMember(4, 2))(w, req, actorURI)
			})
			before := tokenPos(t, pool)
			got, p, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
			lt := rowLifetime(t, pool, actor)
			if err != nil || !got.PublicKey.Equal(winner) || got.Lifetime != lt {
				t.Fatalf("signing result: winner=%v lifetime %d (row %d) err=%v", got.PublicKey.Equal(winner), got.Lifetime, lt, err)
			}
			if same {
				if p == nil || p.Capture.Lifetime != lt || !ed25519.PublicKey(p.Capture.SigningKey).Equal(winner) || tokenPos(t, pool) != before+1 {
					t.Fatalf("same-bytes winner: pending=%v", p)
				}
			} else if p != nil || tokenPos(t, pool) != before {
				t.Fatalf("different-key winner kept a list or a token: pending=%v", p != nil)
			}
			noLedger(t, pool, actor)
		})
	}
}

func TestSigningKeyWithList_RePinCapturesTheNewLifetime(t *testing.T) {
	fp, r, pool := newSigningFixture(t)
	setHistorySwitch(t, pool, `true`)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp.setServe(docWithList(key, listMember(2)))
	actor := fp.srv.URL + "/users/alice"
	_, p1, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
	if err != nil || p1 == nil {
		t.Fatalf("first contact: pending=%v err=%v", p1 != nil, err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE federation_remote_actors
		SET signing_public_key = NULL, signing_key_id = NULL, signing_key_pinned_at = NULL WHERE actor_uri = $1`, actor); err != nil {
		t.Fatal(err)
	}
	got, p2, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
	if err != nil || p2 == nil {
		t.Fatalf("re-pin: pending=%v err=%v", p2 != nil, err)
	}
	lt := rowLifetime(t, pool, actor)
	if got.Lifetime != lt || p2.Capture.Lifetime != lt || lt == p1.Capture.Lifetime || p2.Token <= p1.Token {
		t.Fatalf("re-pin capture: lifetime %d (row %d, first %d) tokens %d then %d", p2.Capture.Lifetime, lt, p1.Capture.Lifetime, p1.Token, p2.Token)
	}
	if n := fp.fetches.Load(); n != 2 {
		t.Fatalf("fetches %d, want 2", n)
	}
	noLedger(t, pool, actor)
}

func TestSigningKeyWithList_OnlyTheFetchingCallerHoldsTheList(t *testing.T) {
	fp, r, pool := newSigningFixture(t)
	setHistorySwitch(t, pool, `true`)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	started := make(chan struct{}, 1)
	gate := make(chan struct{})
	fp.setServe(func(w http.ResponseWriter, req *http.Request, actorURI string) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		docWithList(key, listMember(2, 1))(w, req, actorURI)
	})
	actor := fp.srv.URL + "/users/alice"
	before := tokenPos(t, pool)
	const n = 8
	var wg sync.WaitGroup
	var ready sync.WaitGroup
	results := make([]*inbox.PendingKeyList, n)
	keys := make([]inbox.VerifiedActorKey, n)
	errs := make([]error, n)
	ready.Add(n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ready.Done()
			keys[i], results[i], errs[i] = r.SigningKeyWithList(context.Background(), fp.peer, actor)
		}(i)
	}
	ready.Wait()
	<-started
	time.Sleep(100 * time.Millisecond) // let the other callers join the flight
	close(gate)
	wg.Wait()
	holders := 0
	lt := rowLifetime(t, pool, actor)
	for i := 0; i < n; i++ {
		if errs[i] != nil || !keys[i].PublicKey.Equal(key) || keys[i].Lifetime != lt {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if results[i] != nil {
			holders++
		}
	}
	if holders != 1 {
		t.Fatalf("%d callers hold a pending list, want exactly 1 (the fetcher)", holders)
	}
	if f := fp.fetches.Load(); f != 1 {
		t.Fatalf("fetches %d, want 1", f)
	}
	if after := tokenPos(t, pool); after != before+1 {
		t.Fatalf("tokens %d -> %d, want one", before, after)
	}
	noLedger(t, pool, actor)
}

func TestSigningKeyWithList_SigningOnlyLeaderCapturesNothing(t *testing.T) {
	fp, r, pool := newSigningFixture(t)
	setHistorySwitch(t, pool, `true`)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	started := make(chan struct{}, 1)
	gate := make(chan struct{})
	fp.setServe(func(w http.ResponseWriter, req *http.Request, actorURI string) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		docWithList(key, listMember(2))(w, req, actorURI)
	})
	actor := fp.srv.URL + "/users/alice"
	before := tokenPos(t, pool)
	// A signing-only caller (as CAS) leads the flight.
	leaderDone := make(chan error, 1)
	go func() {
		got, err := r.SigningKey(context.Background(), fp.peer, actor)
		if err == nil && !got.PublicKey.Equal(key) {
			err = errors.New("wrong key")
		}
		leaderDone <- err
	}()
	<-started
	const n = 4
	var wg sync.WaitGroup
	results := make([]*inbox.PendingKeyList, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i], errs[i] = r.SigningKeyWithList(context.Background(), fp.peer, actor)
		}(i)
	}
	time.Sleep(100 * time.Millisecond) // let the opt-in callers join the flight
	close(gate)
	wg.Wait()
	if err := <-leaderDone; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if errs[i] != nil || results[i] != nil {
			t.Fatalf("opt-in waiter %d: pending=%v err=%v", i, results[i] != nil, errs[i])
		}
	}
	if f := fp.fetches.Load(); f != 1 {
		t.Fatalf("fetches %d, want 1", f)
	}
	if after := tokenPos(t, pool); after != before {
		t.Fatalf("a token was allocated: %d -> %d", before, after)
	}
	noLedger(t, pool, actor)
}

func TestSigningKeyWithList_ErrorsAreSigningKeys(t *testing.T) {
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	for _, c := range []struct {
		name    string
		serve   func(w http.ResponseWriter, r *http.Request, actorURI string)
		unknown bool
	}{
		{"404", func(w http.ResponseWriter, r *http.Request, _ string) { http.NotFound(w, r) }, true},
		{"not JSON", func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = w.Write([]byte("<html>")) }, true},
		{"id mismatch with a list", func(w http.ResponseWriter, r *http.Request, actorURI string) {
			docWithList(key, listMember(2))(w, r, actorURI+"x")
		}, true},
		{"500", func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusInternalServerError) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fp, r, pool := newSigningFixture(t)
			setHistorySwitch(t, pool, `true`)
			fp.setServe(c.serve)
			actor := fp.srv.URL + "/users/alice"
			before := tokenPos(t, pool)
			got, p, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
			if err == nil || p != nil || got.PublicKey != nil || got.Lifetime != 0 || errors.Is(err, inbox.ErrActorUnknown) != c.unknown {
				t.Fatalf("key=%v pending=%v err=%v", got.PublicKey != nil, p != nil, err)
			}
			_, plainErr := r.SigningKey(context.Background(), fp.peer, actor)
			if errors.Is(plainErr, inbox.ErrActorUnknown) != c.unknown {
				t.Fatalf("SigningKey error class differs: %v vs %v", plainErr, err)
			}
			if after := tokenPos(t, pool); after != before {
				t.Fatalf("a token was allocated: %d -> %d", before, after)
			}
			noLedger(t, pool, actor)
		})
	}
	// Pinned to another peer: unknown for both, no list.
	fp, r, pool := newSigningFixture(t)
	setHistorySwitch(t, pool, `true`)
	fp.setServe(docWithList(key, listMember(2)))
	actor := fp.srv.URL + "/users/alice"
	if _, err := r.SigningKey(context.Background(), fp.peer, actor); err != nil {
		t.Fatal(err)
	}
	other := fp.peer
	other.ID = uuid.New()
	if _, p, err := r.SigningKeyWithList(context.Background(), other, actor); !errors.Is(err, inbox.ErrActorUnknown) || p != nil {
		t.Fatalf("other peer: pending=%v err=%v", p != nil, err)
	}
}
