// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Reference directory server HTTP tests. Cover the full
// challenge → register → list lifecycle plus signature
// verification on /v1/listing.

package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/cmd/aa-directory/internal/store"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// newServerForTest wires a serverConfig + httptest.Server with
// --dev-skip-dns enabled (real DNS lookups would make the test
// flaky + network-dependent).
func newServerForTest(t *testing.T) (*httptest.Server, *serverConfig) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := federation.GenerateActorKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pubPEM, _ := federation.PublicKeyToPEM(pub)
	if err := st.SetOperator(store.Operator{
		Name:         "Test Directory",
		OperatorURL:  "https://test-dir.example",
		SpecVersion:  "aa-directory/v1",
		PublicKeyPEM: string(pubPEM),
		Fingerprint:  federation.PublicKeyFingerprint(pub),
	}); err != nil {
		t.Fatal(err)
	}
	cfg := &serverConfig{
		store:        st,
		signingKey:   priv,
		operatorHost: "test-dir.example",
		challengeTTL: 1 * time.Hour,
		skipDNS:      true, // tests bypass real DNS
		bearerToken:  "test-bearer-token",
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	srv := httptest.NewServer(cfg.routes())
	t.Cleanup(srv.Close)
	return srv, cfg
}

func TestOperatorEndpoint_ReturnsConfiguredIdentity(t *testing.T) {
	srv, _ := newServerForTest(t)
	resp, err := http.Get(srv.URL + "/v1/operator")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status: got %d, want 200", resp.StatusCode)
	}
	var op store.Operator
	if err := json.NewDecoder(resp.Body).Decode(&op); err != nil {
		t.Fatal(err)
	}
	if op.Name != "Test Directory" {
		t.Errorf("name: got %q", op.Name)
	}
	if op.Fingerprint == "" {
		t.Error("fingerprint should be populated")
	}
}

func TestFullFlow_ChallengeRegisterList(t *testing.T) {
	srv, _ := newServerForTest(t)

	// 1. Mint an instance keypair (the would-be listing).
	pub, _, err := federation.GenerateActorKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pubPEM, _ := federation.PublicKeyToPEM(pub)

	// 2. POST /v1/challenge.
	chBody, _ := json.Marshal(map[string]string{"instance_url": "https://test-listing.example"})
	chResp, err := http.Post(srv.URL+"/v1/challenge", "application/json", bytes.NewReader(chBody))
	if err != nil {
		t.Fatal(err)
	}
	defer chResp.Body.Close()
	if chResp.StatusCode != 200 {
		raw, _ := io.ReadAll(chResp.Body)
		t.Fatalf("challenge: got %d: %s", chResp.StatusCode, raw)
	}
	var ch challengeResponse
	if err := json.NewDecoder(chResp.Body).Decode(&ch); err != nil {
		t.Fatal(err)
	}
	if ch.Token == "" {
		t.Fatal("token should be populated")
	}
	if ch.RecordName != "_artist-alley.test-listing.example" {
		t.Errorf("record_name: got %q", ch.RecordName)
	}

	// 3. POST /v1/register with the challenge token. DNS bypass is
	//    on so registration completes without a real DNS lookup.
	regReq := registerRequest{
		InstanceURL:          "https://test-listing.example",
		DisplayName:          "Test Listing",
		InstancePublicKeyPEM: string(pubPEM),
		Region:               "us-west",
		Description:          "Integration-test listing.",
		Tags:                 []string{"test"},
		DNSTXTToken:          ch.Token,
	}
	regBody, _ := json.Marshal(regReq)
	regResp, err := http.Post(srv.URL+"/v1/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatal(err)
	}
	defer regResp.Body.Close()
	if regResp.StatusCode != 201 {
		raw, _ := io.ReadAll(regResp.Body)
		t.Fatalf("register: got %d: %s", regResp.StatusCode, raw)
	}

	// 4. GET /v1/listing — should include our entry, signed.
	listResp, err := http.Get(srv.URL + "/v1/listing")
	if err != nil {
		t.Fatal(err)
	}
	defer listResp.Body.Close()
	if listResp.StatusCode != 200 {
		t.Fatalf("listing: got %d", listResp.StatusCode)
	}
	var listing listingResponse
	if err := json.NewDecoder(listResp.Body).Decode(&listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Entries) != 1 {
		t.Fatalf("expected 1 entry; got %d", len(listing.Entries))
	}
	if listing.Entries[0].InstanceURL != "https://test-listing.example" {
		t.Errorf("instance_url: got %q", listing.Entries[0].InstanceURL)
	}
	if listing.Entries[0].VerifiedVia != "dev-bypass" {
		t.Errorf("verified_via: got %q (expected dev-bypass since we ran with skipDNS)", listing.Entries[0].VerifiedVia)
	}

	// 5. Verify the signature using the operator pubkey from
	//    /v1/operator. This is what a real subscriber would do.
	opResp, err := http.Get(srv.URL + "/v1/operator")
	if err != nil {
		t.Fatal(err)
	}
	defer opResp.Body.Close()
	var op store.Operator
	if err := json.NewDecoder(opResp.Body).Decode(&op); err != nil {
		t.Fatal(err)
	}
	opPub, err := federation.PublicKeyFromPEM([]byte(op.PublicKeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := canonicalizeEntries(listing.Entries)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64.StdEncoding.DecodeString(listing.Directory.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(opPub, canonical, sig) {
		t.Error("listing signature did not verify against operator pubkey")
	}
}

func TestRegister_RejectsUnknownToken(t *testing.T) {
	srv, _ := newServerForTest(t)
	pub, _, _ := federation.GenerateActorKeyPair()
	pubPEM, _ := federation.PublicKeyToPEM(pub)
	body, _ := json.Marshal(registerRequest{
		InstanceURL:          "https://other.example",
		DisplayName:          "Other",
		InstancePublicKeyPEM: string(pubPEM),
		DNSTXTToken:          "never-issued-this-token",
	})
	resp, err := http.Post(srv.URL+"/v1/register", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
}

func TestRegister_TokenBoundToInstanceURL(t *testing.T) {
	srv, _ := newServerForTest(t)
	// Get a challenge for instance A.
	chBody, _ := json.Marshal(map[string]string{"instance_url": "https://instance-a.example"})
	chResp, _ := http.Post(srv.URL+"/v1/challenge", "application/json", bytes.NewReader(chBody))
	var ch challengeResponse
	_ = json.NewDecoder(chResp.Body).Decode(&ch)
	chResp.Body.Close()
	// Try to use it for instance B.
	pub, _, _ := federation.GenerateActorKeyPair()
	pubPEM, _ := federation.PublicKeyToPEM(pub)
	regBody, _ := json.Marshal(registerRequest{
		InstanceURL:          "https://instance-B-different.example",
		DisplayName:          "B",
		InstancePublicKeyPEM: string(pubPEM),
		DNSTXTToken:          ch.Token,
	})
	resp, err := http.Post(srv.URL+"/v1/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("expected 401 (token bound to different URL), got %d", resp.StatusCode)
	}
}

func TestDeleteListing_RequiresBearer(t *testing.T) {
	srv, _ := newServerForTest(t)
	// Try without auth.
	req, _ := http.NewRequest("DELETE", srv.URL+"/v1/listings/https%3A%2F%2Fanything.example", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("no-bearer: expected 401, got %d", resp.StatusCode)
	}
	// With wrong bearer.
	req.Header.Set("Authorization", "Bearer wrong")
	resp2, _ := http.DefaultClient.Do(req)
	resp2.Body.Close()
	if resp2.StatusCode != 401 {
		t.Errorf("wrong-bearer: expected 401, got %d", resp2.StatusCode)
	}
}

// canonicalizeEntries duplicates handler logic; lets the test
// verify signatures without importing the federation package's
// internal helpers more than once.
func canonicalizeEntries(entries []store.Listing) ([]byte, error) {
	raw, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	return federation.Canonicalize(raw)
}

func TestStore_Roundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.json")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertListing(store.Listing{
		InstanceURL: "https://round.example",
		DisplayName: "Round Trip",
		VerifiedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	// File should now exist + parse.
	st2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got := st2.ListListings(10)
	if len(got) != 1 || got[0].InstanceURL != "https://round.example" {
		t.Errorf("reload mismatch: %+v", got)
	}
	// Sanity check file is valid JSON on disk.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var any map[string]any
	if err := json.Unmarshal(raw, &any); err != nil {
		t.Errorf("on-disk file invalid JSON: %v", err)
	}
}

// rootCount fetches GET / and returns the page body, checking the status
// and the HTML content type.
func rootCount(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("GET /: Content-Type %q", ct)
	}
	return string(body)
}

// seedListings adds n listings straight through the store.
func seedListings(t *testing.T, st *store.Store, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := st.UpsertListing(store.Listing{
			InstanceURL: fmt.Sprintf("https://server-%d.example", i),
			DisplayName: fmt.Sprintf("Server %d", i),
			VerifiedAt:  time.Now().UTC(),
			VerifiedVia: "dns-txt",
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// pageText is the page's visible sentence text: tags removed and runs of
// whitespace collapsed, so a count reads the same whatever its markup.
func pageText(body string) string {
	return strings.Join(strings.Fields(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(body, " ")), " ")
}

// countHeading matches the page's statistic: the heading that names the
// exact total and its label.
var countHeading = regexp.MustCompile(`(?s)<h2 class="stat" id="count">(.*?)</h2>`)

func wantCount(t *testing.T, body string, n int) {
	t.Helper()
	want := fmt.Sprintf("%s listed servers", groupDigits(n))
	if n == 1 {
		want = "1 listed server"
	}
	m := countHeading.FindAllStringSubmatch(body, -1)
	if len(m) != 1 || pageText(m[0][1]) != want {
		t.Fatalf("page does not show exactly %q:\n%s", want, body)
	}
}

// #1520: the public root page shows how many servers are listed, and
// nothing else changes.
func TestRoot_ZeroListings(t *testing.T) {
	srv, _ := newServerForTest(t)
	body := rootCount(t, srv)
	wantCount(t, body, 0)
	if !strings.Contains(body, "<title>Test Directory</title>") || !strings.Contains(body, `href="/v1/listing"`) {
		t.Fatalf("page: %s", body)
	}
	// The directory's name is the one heading, named once on the page
	// besides the title and the description.
	if strings.Count(body, "<h1") != 1 || !strings.Contains(body, "<h1>Test Directory</h1>") || strings.Count(body, "Test Directory") != 3 {
		t.Fatalf("page does not name the directory once in a single h1:\n%s", body)
	}
}

func TestRoot_CountsMoreThanTheListingReadCap(t *testing.T) {
	srv, cfg := newServerForTest(t)
	seedListings(t, cfg.store, 501)
	wantCount(t, rootCount(t, srv), 501)
	// /v1/listing still caps a page at 500 entries.
	resp, err := http.Get(srv.URL + "/v1/listing?limit=1000")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var lr listingResponse
	if err := json.NewDecoder(resp.Body).Decode(&lr); err != nil {
		t.Fatal(err)
	}
	if len(lr.Entries) != 500 {
		t.Fatalf("listing page: %d entries, want the 500 cap", len(lr.Entries))
	}
}

func TestRoot_UpdatingAListingDoesNotCountItTwice(t *testing.T) {
	srv, cfg := newServerForTest(t)
	seedListings(t, cfg.store, 1)
	wantCount(t, rootCount(t, srv), 1)
	if err := cfg.store.UpsertListing(store.Listing{
		InstanceURL: "https://server-0.example", DisplayName: "Renamed", VerifiedAt: time.Now().UTC(), VerifiedVia: "dns-txt",
	}); err != nil {
		t.Fatal(err)
	}
	wantCount(t, rootCount(t, srv), 1)
}

func TestRoot_DeleteAndReopenShowTheSavedCount(t *testing.T) {
	_, base := newServerForTest(t)
	path := filepath.Join(t.TempDir(), "store.json")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := *base
	cfg.store = st
	srv := httptest.NewServer(cfg.routes())
	t.Cleanup(srv.Close)
	seedListings(t, cfg.store, 3)
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/listings/"+url.PathEscape("https://server-1.example"), nil)
	req.Header.Set("Authorization", "Bearer test-bearer-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: status %d", resp.StatusCode)
	}
	wantCount(t, rootCount(t, srv), 2)

	// A server opened on the same file shows the saved count.
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg2 := cfg
	cfg2.store = reopened
	srv2 := httptest.NewServer(cfg2.routes())
	t.Cleanup(srv2.Close)
	wantCount(t, rootCount(t, srv2), 2)
}

func TestRoot_OtherPathsAreUnchanged(t *testing.T) {
	srv, cfg := newServerForTest(t)
	seedListings(t, cfg.store, 2)
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/unknown", http.StatusNotFound},
		{http.MethodGet, "/index.html", http.StatusNotFound},
		{http.MethodGet, "/v1/", http.StatusNotFound},
		{http.MethodGet, "/v1/unknown", http.StatusNotFound},
		{http.MethodPost, "/", http.StatusMethodNotAllowed},
		{http.MethodHead, "/", http.StatusOK},
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodGet, "/v1/operator", http.StatusOK},
		{http.MethodDelete, "/v1/listings/" + url.PathEscape("https://server-0.example"), http.StatusUnauthorized},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	wantCount(t, rootCount(t, srv), 2)
}

// The page's look (#1520) is served by this binary alone: each asset has
// its exact type and bytes, and the page names no other origin and runs no
// script.
func TestRoot_PageAssetsAreSelfHosted(t *testing.T) {
	srv, _ := newServerForTest(t)
	body := rootCount(t, srv)
	for _, tc := range []struct{ path, file, contentType string }{
		{"/assets/artist-alley.svg", "public_assets/artist-alley.svg", "image/svg+xml"},
		{"/assets/limelight.woff2", "public_assets/limelight.woff2", "font/woff2"},
		{"/assets/Limelight-OFL.txt", "public_assets/Limelight-OFL.txt", "text/plain; charset=utf-8"},
	} {
		if !strings.Contains(body, tc.path) {
			t.Errorf("page does not use %s", tc.path)
		}
		want, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != tc.contentType ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" || !bytes.Equal(got, want) {
			t.Errorf("GET %s: status %d, type %q, nosniff %q, %d bytes (want %d)", tc.path, resp.StatusCode,
				resp.Header.Get("Content-Type"), resp.Header.Get("X-Content-Type-Options"), len(got), len(want))
		}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+tc.path, nil)
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status %d, want 405", tc.path, resp.StatusCode)
		}
	}
	resp, err := http.Get(srv.URL + "/assets/other.svg")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /assets/other.svg: status %d, want 404", resp.StatusCode)
	}
	if strings.Contains(strings.ToLower(body), "<script") || regexp.MustCompile(`(?i)(src|href|url)\s*[=(]\s*["']?(https?:)?//`).MatchString(body) {
		t.Fatalf("page loads a script or names another origin:\n%s", body)
	}
	if !strings.Contains(body, `href="/v1/listing"`) {
		t.Fatalf("page does not link the signed listing:\n%s", body)
	}
}

// The operator's configured name is shown escaped, as before.
func TestRoot_EscapesTheOperatorName(t *testing.T) {
	srv, cfg := newServerForTest(t)
	op := cfg.store.GetOperator()
	op.Name = `<b>"Alley" & Co</b>`
	if err := cfg.store.SetOperator(op); err != nil {
		t.Fatal(err)
	}
	body := rootCount(t, srv)
	if strings.Contains(body, "<b>") || !strings.Contains(body, "<title>&lt;b&gt;&#34;Alley&#34; &amp; Co&lt;/b&gt;</title>") ||
		!strings.Contains(body, "<h1>&lt;b&gt;&#34;Alley&#34; &amp; Co&lt;/b&gt;</h1>") {
		t.Fatalf("operator name not escaped:\n%s", body)
	}
}

// A large count is exact and grouped by thousands.
func TestRoot_LargeCountIsGrouped(t *testing.T) {
	for n, want := range map[int]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 12345: "12,345", 1234567: "1,234,567", -1000: "-1,000"} {
		if got := groupDigits(n); got != want {
			t.Errorf("groupDigits(%d) = %q, want %q", n, got, want)
		}
	}
	var b bytes.Buffer
	if err := rootPage.Execute(&b, struct {
		Name  string
		Count int
	}{"Test Directory", 1234567}); err != nil {
		t.Fatal(err)
	}
	wantCount(t, b.String(), 1234567)
}
