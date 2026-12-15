// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1520 / #74: the operator's suggested directory.
//
// What must hold:
//   - the suggestion is local configuration: building the handler and
//     reading the directory list, however often, sends nothing to the
//     suggested directory (a counting local directory proves it);
//   - only an admin is offered it, and only while no subscription to that
//     URL exists, so a subscribed URL is never offered again as an action;
//   - the explicit subscribe is the ordinary subscription request: its
//     first request to the directory is /v1/operator, and it pins that
//     operator key; a later poll verifies the signed listing against it;
//   - subscribing creates no federation peer: pairing stays the per-peer
//     handshake;
//   - the suggestion must be an absolute https origin: a value with
//     credentials, a query, a fragment, a path or a malformed host or
//     port suggests nothing, while custom subscription URLs keep the
//     existing rule;
//   - an admin's custom-URL subscription is the same explicit request and
//     is the only contact with that other directory.

package directory_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/config"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/directory"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// requestCounter wraps a directory fixture's handler and records every
// request path it receives.
type requestCounter struct {
	mu    sync.Mutex
	paths []string
	next  http.Handler
}

func (c *requestCounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.paths = append(c.paths, r.URL.Path)
	c.mu.Unlock()
	c.next.ServeHTTP(w, r)
}

func (c *requestCounter) seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.paths...)
}

func TestSetSuggestedURL_NormalizesOrRejects(t *testing.T) {
	h := directory.NewAdminHandler(nil, nil)
	if err := h.SetSuggestedURL(""); err != nil {
		t.Fatalf("empty: %v, want nil (no suggestion)", err)
	}
	for _, bad := range []string{
		// Refused by the subscription rule itself.
		"http://directory.example",
		"https://directory.example/v1",
		"directory.example",
		"https://",
		"HTTPS://directory.example",
		// Pass the subscription rule's prefix and slash checks, but are
		// not an https origin.
		"https://user:secret@directory.example",
		"https://user@directory.example",
		"https://directory.example?ref=1",
		"https://directory.example?",
		"https://directory.example#top",
		"https://directory.example:",
		"https://directory.example:0",
		"https://directory.example:65536",
		"https://directory.example:https",
		"https://:443",
		"https://dir ectory.example",
		"https://dir_ectory.example",
		"https://-directory.example",
		"https://directory-.example",
		"https://directory..example",
		"https://[::1",
		"https://[not-an-ip]",
		"https://directory.example%2Fv1",
		"https://directory.example\\v1",
	} {
		if err := h.SetSuggestedURL(bad); !errors.Is(err, directory.ErrInvalidURL) {
			t.Errorf("SetSuggestedURL(%q) = %v, want ErrInvalidURL", bad, err)
		}
	}
	for _, good := range []string{
		"https://directory.example",
		"https://directory.example/",
		"  https://directory.example//  ",
		"https://directory.example:8443",
		"https://Directory.Example",
		"https://dir-1.example.org.",
		"https://192.0.2.10",
		"https://[2001:db8::1]:8443",
	} {
		if err := h.SetSuggestedURL(good); err != nil {
			t.Errorf("SetSuggestedURL(%q) = %v, want nil", good, err)
		}
	}
}

// TestSuggestedDirectory_ListShowsOnlyAValidOrigin proves an invalid
// setting never reaches the page: the list offers nothing for it, and a
// valid one is offered exactly as normalized.
func TestSuggestedDirectory_ListShowsOnlyAValidOrigin(t *testing.T) {
	pool := openPool(t)
	t.Cleanup(pool.Close)
	ctx := t.Context()
	admin := fixtureAdmin(t, ctx, pool)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := directory.NewRegistry(pool, logger, nil)
	adminCtx := auth.WithIdentity(ctx, &auth.Identity{UserRef: admin, Username: "admin", Capabilities: []string{"system.admin"}})

	cases := []struct{ raw, want string }{
		{"https://user:secret@directory.example", ""},
		{"https://directory.example?ref=1", ""},
		{"https://directory.example#top", ""},
		{"https://dir_ectory.example", ""},
		{"https://suggested-" + randHex(t, 4) + ".example:8443/", ""},
	}
	cases[len(cases)-1].want = strings.TrimSuffix(cases[len(cases)-1].raw, "/")
	for _, tc := range cases {
		h := directory.NewAdminHandler(reg, directory.NewClient(logger))
		_ = h.SetSuggestedURL(tc.raw)
		resp, err := h.ListFederationDirectories(adminCtx, openapi.ListFederationDirectoriesRequestObject{})
		if err != nil {
			t.Fatalf("%q: list: %v", tc.raw, err)
		}
		ok, isOK := resp.(openapi.ListFederationDirectories200JSONResponse)
		if !isOK {
			t.Fatalf("%q: list: %T, want 200", tc.raw, resp)
		}
		got := ""
		if ok.SuggestedDirectoryUrl != nil {
			got = *ok.SuggestedDirectoryUrl
		}
		if got != tc.want {
			t.Errorf("%q: suggested_directory_url = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestSuggestedDirectory_ZeroContactUntilAdminSubscribes(t *testing.T) {
	pool := openPool(t)
	t.Cleanup(pool.Close)
	ctx := t.Context()
	admin := fixtureAdmin(t, ctx, pool)

	entries := []map[string]any{{
		"instance_url":            "https://listed-" + randHex(t, 4) + ".example",
		"display_name":            "Listed",
		"instance_public_key_pem": freshPEM(t),
		"fingerprint":             "fingerL",
		"verified_at":             time.Now().UTC().Format(time.RFC3339Nano),
		"verified_via":            "dns-txt",
		"listing_id":              "L1",
	}}
	fake, fakeSrv := newFakeDirectoryServer(t, entries)
	// A second local server in front of the signed fixture counts every
	// request the suggested directory receives.
	counter := &requestCounter{next: fakeSrv.Config.Handler}
	srv := httptest.NewServer(counter)
	t.Cleanup(srv.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	regCache := cache.NewRegistry(pool, logger)
	defer regCache.Stop()
	reg := directory.NewRegistry(pool, logger, regCache)
	client := rewriteClient(t, logger, srv.URL)

	// What boot does (internal/http): load the configuration, here with
	// AA_FEDERATION_DIRECTORY_SUGGESTED_URL unset, build the handler and set
	// the configured suggestion: the official directory (#1520, #74), whose
	// every request reaches the counting local fixture above.
	t.Setenv("AA_SCRAMBLE_KEY", "test-only")
	t.Setenv("AA_FEDERATION_DIRECTORY_SUGGESTED_URL", "")
	if err := os.Unsetenv("AA_FEDERATION_DIRECTORY_SUGGESTED_URL"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	const want = "https://directory.artist-alley.org"
	if cfg.DirectorySuggestedURL != want {
		t.Fatalf("unset: suggested %q, want the official directory %q", cfg.DirectorySuggestedURL, want)
	}
	h := directory.NewAdminHandler(reg, client)
	if err := h.SetSuggestedURL(cfg.DirectorySuggestedURL); err != nil {
		t.Fatalf("SetSuggestedURL: %v", err)
	}

	adminCtx := auth.WithIdentity(ctx, &auth.Identity{UserRef: admin, Username: "admin", Capabilities: []string{"system.admin"}})
	readerCtx := auth.WithIdentity(ctx, &auth.Identity{UserRef: admin, Username: "reader", Capabilities: []string{"federation.read"}})

	list := func(c context.Context) openapi.FederationDirectoryList {
		t.Helper()
		resp, err := h.ListFederationDirectories(c, openapi.ListFederationDirectoriesRequestObject{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		ok, isOK := resp.(openapi.ListFederationDirectories200JSONResponse)
		if !isOK {
			t.Fatalf("list: %T, want 200", resp)
		}
		return openapi.FederationDirectoryList(ok)
	}

	// Opening and refreshing the page, many times over: the admin is
	// offered the suggestion, a reader is not, and nothing is sent.
	const reads = 5
	for i := 0; i < reads; i++ {
		got := list(adminCtx)
		if got.SuggestedDirectoryUrl == nil || *got.SuggestedDirectoryUrl != want {
			t.Fatalf("admin read %d: suggested_directory_url = %v, want %q", i, got.SuggestedDirectoryUrl, want)
		}
		if r := list(readerCtx); r.SuggestedDirectoryUrl != nil {
			t.Fatalf("reader read %d: suggested_directory_url = %q, want absent (admins only)", i, *r.SuggestedDirectoryUrl)
		}
	}
	if seen := counter.seen(); len(seen) != 0 {
		t.Fatalf("after boot and %d list reads the suggested directory got %d requests %v, want 0", 2*reads, len(seen), seen)
	}

	var peersBefore int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM federation_peers`).Scan(&peersBefore); err != nil {
		t.Fatal(err)
	}

	// The explicit admin action: the ordinary subscribe request.
	body := openapi.SubscribeFederationDirectoryJSONRequestBody{DirectoryUrl: want}
	resp, err := h.SubscribeFederationDirectory(adminCtx, openapi.SubscribeFederationDirectoryRequestObject{Body: &body})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	created, isCreated := resp.(openapi.SubscribeFederationDirectory201JSONResponse)
	if !isCreated {
		t.Fatalf("subscribe: %T, want 201", resp)
	}
	t.Cleanup(func() { _ = reg.Unsubscribe(context.Background(), uuid.UUID(created.Id)) })
	if created.DirectoryUrl != want {
		t.Fatalf("subscribed URL %q, want %q", created.DirectoryUrl, want)
	}
	if fp := federation.PublicKeyFingerprint(fake.pub); created.OperatorFingerprint != fp {
		t.Fatalf("pinned fingerprint %q, want the directory's %q", created.OperatorFingerprint, fp)
	}
	if seen := counter.seen(); len(seen) != 1 || seen[0] != "/v1/operator" {
		t.Fatalf("subscribe sent %v, want exactly [/v1/operator]", seen)
	}

	// Subscribed: the URL is listed and no longer offered as an action,
	// and reading still sends nothing.
	got := list(adminCtx)
	if got.SuggestedDirectoryUrl != nil {
		t.Fatalf("after subscribing: suggested_directory_url = %q, want absent", *got.SuggestedDirectoryUrl)
	}
	listed := false
	for _, d := range got.Items {
		if d.DirectoryUrl == want {
			listed = true
		}
	}
	if !listed {
		t.Fatalf("after subscribing: %q not in the list", want)
	}
	if seen := counter.seen(); len(seen) != 1 {
		t.Fatalf("after subscribing and reading: %d requests %v, want 1", len(seen), seen)
	}

	// The existing poll verifies the signed listing against the pinned key.
	pollResp, err := h.PollFederationDirectory(adminCtx, openapi.PollFederationDirectoryRequestObject{Id: created.Id})
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	polled, isPolled := pollResp.(openapi.PollFederationDirectory200JSONResponse)
	if !isPolled {
		t.Fatalf("poll: %T, want 200", pollResp)
	}
	if polled.Directory.LastPollStatus != openapi.FederationDirectoryLastPollStatus(directory.PollStatusOK) || polled.EntryCount != 1 {
		t.Fatalf("poll: status %q entries %d, want ok and 1", polled.Directory.LastPollStatus, polled.EntryCount)
	}

	// The other explicit path: an admin's custom-URL subscription is the
	// same request, and it is the first and only contact with that
	// directory. The suggestion stays withdrawn.
	custom := "https://custom-" + randHex(t, 4) + ".example"
	customBody := openapi.SubscribeFederationDirectoryJSONRequestBody{DirectoryUrl: custom + "/"}
	resp, err = h.SubscribeFederationDirectory(adminCtx, openapi.SubscribeFederationDirectoryRequestObject{Body: &customBody})
	if err != nil {
		t.Fatalf("custom subscribe: %v", err)
	}
	customCreated, isCreated := resp.(openapi.SubscribeFederationDirectory201JSONResponse)
	if !isCreated {
		t.Fatalf("custom subscribe: %T, want 201", resp)
	}
	t.Cleanup(func() { _ = reg.Unsubscribe(context.Background(), uuid.UUID(customCreated.Id)) })
	if customCreated.DirectoryUrl != custom {
		t.Fatalf("custom subscribed URL %q, want %q", customCreated.DirectoryUrl, custom)
	}
	if seen := counter.seen(); len(seen) != 3 || seen[2] != "/v1/operator" {
		t.Fatalf("after the custom subscribe: %v, want the poll's requests then exactly one more /v1/operator", seen)
	}
	if got := list(adminCtx); got.SuggestedDirectoryUrl != nil {
		t.Fatalf("after the custom subscribe: suggested_directory_url = %q, want absent", *got.SuggestedDirectoryUrl)
	}

	// No peer was created: the directory stays a discovery aid.
	var peersAfter int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM federation_peers`).Scan(&peersAfter); err != nil {
		t.Fatal(err)
	}
	if peersAfter != peersBefore {
		t.Fatalf("federation_peers %d -> %d: subscribing must not create a peer", peersBefore, peersAfter)
	}
}

func TestSuggestedDirectory_InvalidOrUnsetSuggestsNothing(t *testing.T) {
	pool := openPool(t)
	t.Cleanup(pool.Close)
	ctx := t.Context()
	admin := fixtureAdmin(t, ctx, pool)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := directory.NewRegistry(pool, logger, nil)
	adminCtx := auth.WithIdentity(ctx, &auth.Identity{UserRef: admin, Username: "admin", Capabilities: []string{"system.admin"}})

	for _, raw := range []string{"", "http://plain-http.example"} {
		h := directory.NewAdminHandler(reg, directory.NewClient(logger))
		_ = h.SetSuggestedURL(raw)
		resp, err := h.ListFederationDirectories(adminCtx, openapi.ListFederationDirectoriesRequestObject{})
		if err != nil {
			t.Fatalf("%q: list: %v", raw, err)
		}
		ok, isOK := resp.(openapi.ListFederationDirectories200JSONResponse)
		if !isOK {
			t.Fatalf("%q: list: %T, want 200", raw, resp)
		}
		if ok.SuggestedDirectoryUrl != nil {
			t.Fatalf("%q: suggested_directory_url = %q, want absent", raw, *ok.SuggestedDirectoryUrl)
		}
	}
}
