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

// #1520: a directory with no listings answers GET /v1/listing with the
// empty entries array (spec §3), never null, and signs exactly those
// bytes: the transmitted signature verifies over [] against the
// fixture's trusted operator key, not a key read from the response.
func TestGetListing_EmptyIsASignedEmptyArray(t *testing.T) {
	srv, cfg := newServerForTest(t)
	resp, err := http.Get(srv.URL + "/v1/listing")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("listing: got %d: %s", resp.StatusCode, raw)
	}
	var body struct {
		Directory struct {
			Signature string `json:"signature"`
		} `json:"directory"`
		Entries json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if string(body.Entries) != "[]" {
		t.Fatalf("entries: got %s, want the empty array []", body.Entries)
	}
	canonical, err := federation.Canonicalize(body.Entries)
	if err != nil {
		t.Fatal(err)
	}
	if string(canonical) != "[]" {
		t.Fatalf("canonical entries: got %s, want []", canonical)
	}
	sig, err := base64.StdEncoding.DecodeString(body.Directory.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(cfg.signingKey.Public().(ed25519.PublicKey), canonical, sig) {
		t.Fatal("the empty listing's signature does not verify over [] against the operator key")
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
		{http.MethodGet, "/join", http.StatusOK},
		{http.MethodHead, "/join", http.StatusOK},
		{http.MethodPost, "/join", http.StatusMethodNotAllowed},
		{http.MethodGet, "/join/", http.StatusNotFound},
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

// The pages' look (#1520) is served by this binary alone: each asset has
// its exact type and bytes, and the pages load no other origin's resource
// and run only the directory's own theme script.
func TestRoot_PageAssetsAreSelfHosted(t *testing.T) {
	srv, _ := newServerForTest(t)
	body := rootCount(t, srv)
	join := getPage(t, srv, "/join")
	// The font's license stays downloadable at its URL, byte for byte,
	// though no page links it (the pages carry no font attribution).
	for _, tc := range []struct {
		path, file, contentType string
		used                    bool
	}{
		{"/assets/artist-alley.svg", "public_assets/artist-alley.svg", "image/svg+xml", true},
		{"/assets/limelight.woff2", "public_assets/limelight.woff2", "font/woff2", true},
		{"/assets/Limelight-OFL.txt", "public_assets/Limelight-OFL.txt", "text/plain; charset=utf-8", false},
		{"/assets/directory.css", "public_assets/directory.css", "text/css; charset=utf-8", true},
		{"/assets/directory-theme.js", "public_assets/directory-theme.js", "text/javascript; charset=utf-8", true},
	} {
		if strings.Contains(body, tc.path) != tc.used || strings.Contains(join, tc.path) != tc.used {
			t.Errorf("%s: used by the pages %v, want %v", tc.path, strings.Contains(body, tc.path) || strings.Contains(join, tc.path), tc.used)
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
	for _, page := range []string{body, join} {
		scripts := regexp.MustCompile(`(?i)<script[^>]*>`).FindAllString(page, -1)
		if len(scripts) != 1 || scripts[0] != `<script src="/assets/directory-theme.js">` ||
			!strings.Contains(page, `<script src="/assets/directory-theme.js"></script>`) {
			t.Fatalf("a page runs another script than the directory's own theme script: %q", scripts)
		}
		// Off this origin, the pages only link (never load): the project's
		// GitHub repository and license, and its site and documentation.
		// No resource is loaded from anywhere else. (The listed servers'
		// own addresses are checked in TestRoot_ListsServersAsCards; this
		// store has none.)
		for _, m := range regexp.MustCompile(`(?i)(src|href|url)\s*[=(]\s*["']?((https?:)?//[^"' )>]*)`).FindAllStringSubmatch(page, -1) {
			if strings.ToLower(m[1]) != "href" || !(strings.HasPrefix(m[2], "https://github.com/Artist-Alley-Org/artist-alley") || strings.HasPrefix(m[2], "https://artist-alley.org/")) {
				t.Fatalf("a page names another origin: %s", m[0])
			}
		}
	}
	if !strings.Contains(body, `href="/v1/listing"`) {
		t.Fatalf("page does not link the signed listing:\n%s", body)
	}
}

// getPage is GET path's HTML body, which must be served as HTML.
func getPage(t *testing.T, srv *httptest.Server, path string) string {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("GET %s: status %d, Content-Type %q", path, resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	return string(body)
}

// The two public pages share one header, footer and stylesheet (#1520): the
// brand lock-up links the directory home, the navigation links the listed
// servers, the guide and the federation docs, the footer has the marketing
// footer's structure (the brand column and three groups: Directory,
// Federation, Project) with the directory's own routes and the project's
// site, docs, repository and license, and no font attribution remains.
func TestPublicPages_SharedChromeAndDocsLinks(t *testing.T) {
	srv, _ := newServerForTest(t)
	home, join := rootCount(t, srv), getPage(t, srv, "/join")
	chrome := func(page string) string {
		h := regexp.MustCompile(`(?s)<header class="site-header">.*?</header>`).FindString(page)
		f := regexp.MustCompile(`(?s)<footer class="site-footer">.*?</footer>`).FindString(page)
		return h + f
	}
	if chrome(home) == "" || strings.ReplaceAll(chrome(home), ` aria-current="page"`, "") != strings.ReplaceAll(chrome(join), ` aria-current="page"`, "") {
		t.Fatal("the two pages do not share one header and footer")
	}
	for name, page := range map[string]string{"/": home, "/join": join} {
		for _, want := range []string{
			`<a class="brand" href="/" aria-label="Directory home">`,
			`<a href="/join"`, `>Add your server</a>`,
			`<a href="/#servers">Servers</a>`,
			`<a href="https://artist-alley.org/docs/archivepub/#directories" rel="noopener">Docs</a>`,
			`<button type="button" class="theme-toggle" data-theme-toggle aria-label="Dark mode" aria-pressed="false" title="Switch to dark mode">`,
			`<link rel="stylesheet" href="/assets/directory.css">`,
		} {
			if !strings.Contains(page, want) {
				t.Errorf("%s: missing %s", name, want)
			}
		}
		footer := regexp.MustCompile(`(?s)<footer class="site-footer">.*?</footer>`).FindString(page)
		groups := regexp.MustCompile(`(?s)<nav class="footer-col" aria-label="([^"]+)">\s*<h2>([^<]+)</h2>(.*?)</nav>`).FindAllStringSubmatch(footer, -1)
		got := map[string][]string{}
		var order []string
		for _, g := range groups {
			if g[1] != g[2] {
				t.Errorf("%s: footer group %q is labelled %q", name, g[2], g[1])
			}
			order = append(order, g[2])
			for _, a := range regexp.MustCompile(`<a href="([^"]+)"[^>]*>([^<]+)</a>`).FindAllStringSubmatch(g[3], -1) {
				got[g[2]] = append(got[g[2]], a[1]+" "+a[2])
			}
		}
		want := map[string][]string{
			"Directory":  {"/ Directory home", "/#servers Listed servers", "/join Add your server"},
			"Federation": {"/v1/listing Signed listing", "/v1/operator Operator identity"},
			"Project": {"https://artist-alley.org/ Artist Alley",
				"https://artist-alley.org/docs/archivepub/ Federation docs",
				"https://github.com/Artist-Alley-Org/artist-alley GitHub",
				"https://github.com/Artist-Alley-Org/artist-alley/blob/dev/LICENSE License (AGPL-3.0)"},
		}
		if strings.Join(order, ",") != "Directory,Federation,Project" || fmt.Sprint(got) != fmt.Sprint(want) ||
			!strings.Contains(footer, `<div class="footer-brand">`) {
			t.Errorf("%s: the footer is the brand and %v with %v, want Directory, Federation, Project with %v", name, order, got, want)
		}
		for _, gone := range []string{"Wordmark set in Limelight", "Limelight", "OFL", "Open Font License", "Font license", "this site is not"} {
			if strings.Contains(pageText(page), gone) {
				t.Errorf("%s: still says %q", name, gone)
			}
		}
		if !strings.HasPrefix(page, "<!doctype html>") {
			t.Errorf("%s: does not start with the doctype", name)
		}
	}
	if !strings.Contains(home, `<a class="btn btn-ghost" href="/join">Add your server</a>`) ||
		!strings.Contains(home, `<a class="btn" href="#servers">Browse servers</a>`) {
		t.Error("the home page does not link the server list and the guide")
	}
	if !strings.Contains(join, `<a href="/join" aria-current="page">Add your server</a>`) {
		t.Error("the guide is not marked current in the navigation")
	}
}

// GET /join is the read-only guide an instance administrator follows
// (#1520): it names this directory by its configured operator URL and
// fingerprint, never by the request's Host header, quotes the admin pages'
// own labels in their order, and submits nothing.
func TestJoin_GuideUsesTheConfiguredIdentity(t *testing.T) {
	srv, cfg := newServerForTest(t)
	op := cfg.store.GetOperator()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/join", nil)
	req.Host = "attacker.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	page := string(b)
	if resp.StatusCode != http.StatusOK || strings.Contains(page, "attacker.example") {
		t.Fatalf("GET /join with another Host: %d", resp.StatusCode)
	}
	if !strings.Contains(page, `<code class="copy">https://test-dir.example</code>`) ||
		!strings.Contains(page, `<code class="copy">`+op.Fingerprint+`</code>`) {
		t.Fatalf("the guide does not show the configured URL and fingerprint:\n%s", page)
	}
	if strings.Contains(page, `href="https://test-dir.example`) {
		t.Fatal("the guide links the operator URL instead of showing it")
	}
	if strings.Count(page, "<h1") != 1 || !strings.Contains(page, "<h1>Add your server</h1>") ||
		!strings.Contains(page, "<title>Add your server · Test Directory</title>") {
		t.Fatalf("the guide's heading or title:\n%s", page)
	}
	if regexp.MustCompile(`(?i)<form|<input|method=`).MatchString(page) {
		t.Fatal("the guide submits something")
	}
	text := pageText(page)
	steps := []string{
		"System → Site → Base URL", "Admin → Federation → Directories", "Subscribe to directory", "Subscribe",
		"Fingerprint", "Publish here", "Display name (shown in the directory)", "Request DNS challenge",
		"Add this DNS-TXT record", "name:", "value:", "Register listing", "expires:", "Re-issue challenge",
		"shows Listed once registration succeeds", "find your server's URL in this directory's signed listing",
		"Poll now and then Browse",
		"One server can be listed in more than one directory.", "repeat Publish here and the DNS challenge on each directory's row",
		"if two challenges use the same TXT record name, add each issued value as its own TXT record under that name, without replacing the others",
		"What is public", "do not publish your server",
	}
	at := 0
	for _, s := range steps {
		i := strings.Index(text[at:], s)
		if i < 0 {
			t.Fatalf("the guide does not say %q after position %d:\n%s", s, at, text)
		}
		at += i
	}
	// No promise about the count: a registration (or a refresh of one) is
	// not said to change it.
	if strings.Contains(text, "goes up") || regexp.MustCompile(`(?i)\bcount\b`).MatchString(text) {
		t.Errorf("the guide promises something about the listing count:\n%s", text)
	}
	// Another configured identity is shown as configured.
	op.OperatorURL, op.Fingerprint = "https://other-dir.example", "SHA256:other"
	if err := cfg.store.SetOperator(op); err != nil {
		t.Fatal(err)
	}
	if page := getPage(t, srv, "/join"); !strings.Contains(page, "https://other-dir.example") || !strings.Contains(page, "SHA256:other") {
		t.Fatal("the guide does not follow the configured identity")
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
	if err := publicPages.ExecuteTemplate(&b, "public_page.html", publicPageData{Name: "Test Directory", Count: 1234567, Page: "home"}); err != nil {
		t.Fatal(err)
	}
	wantCount(t, b.String(), 1234567)
}

// #1520: the home page lists the servers as readable cards, most recently
// verified first. Every value is the listing administrator's own text, so it
// is escaped; a server is linked only by an absolute http(s) address, and
// the link carries rel="noopener nofollow ugc".
func TestRoot_ListsServersAsCards(t *testing.T) {
	srv, cfg := newServerForTest(t)
	now := time.Now().UTC()
	for _, l := range []store.Listing{
		{InstanceURL: "https://older.example", DisplayName: "Older studio", VerifiedAt: now.Add(-48 * time.Hour), VerifiedVia: "dns-txt"},
		{InstanceURL: "https://studio.example", DisplayName: `<b>Studio</b> & "Co"`, Region: "EU", Description: `Concept <script>x()</script> art`,
			Tags: []string{"games", "<i>tag</i>"}, VerifiedAt: now, VerifiedVia: "dns-txt"},
		{InstanceURL: "javascript:alert(1)", DisplayName: "Odd address", VerifiedAt: now.Add(-72 * time.Hour), VerifiedVia: "dns-txt"},
	} {
		if err := cfg.store.UpsertListing(l); err != nil {
			t.Fatal(err)
		}
	}
	body := rootCount(t, srv)
	wantCount(t, body, 3)
	section := regexp.MustCompile(`(?s)<section class="servers" id="servers".*?</section>`).FindString(body)
	if section == "" {
		t.Fatalf("no server list:\n%s", body)
	}
	if n := strings.Count(section, `<li class="server-card">`); n != 3 {
		t.Fatalf("%d cards, want 3:\n%s", n, section)
	}
	names := regexp.MustCompile(`<h3 class="server-name">([^<]*)</h3>`).FindAllStringSubmatch(section, -1)
	if len(names) != 3 || names[0][1] != "&lt;b&gt;Studio&lt;/b&gt; &amp; &#34;Co&#34;" || names[1][1] != "Older studio" || names[2][1] != "Odd address" {
		t.Fatalf("names, newest first and escaped: %q", names)
	}
	for _, raw := range []string{"<b>Studio</b>", "<script>x()</script>", "<i>tag</i>"} {
		if strings.Contains(section, raw) {
			t.Errorf("unescaped listing text %q", raw)
		}
	}
	for _, want := range []string{
		`<a href="https://studio.example" rel="noopener nofollow ugc">studio.example</a>`,
		`<p class="server-desc">Concept &lt;script&gt;x()&lt;/script&gt; art</p>`,
		`<span>EU</span>`, `<li>games</li>`, `<li>&lt;i&gt;tag&lt;/i&gt;</li>`,
		`<p class="server-url">javascript:alert(1)</p>`,
	} {
		if !strings.Contains(section, want) {
			t.Errorf("server list is missing %s", want)
		}
	}
	if strings.Contains(section, `href="javascript:`) {
		t.Error("a non-http(s) address is linked")
	}
	if !regexp.MustCompile(`Verified <time datetime="\d{4}-\d\d-\d\dT[^"]+Z">\d{1,2} [A-Z][a-z]+ \d{4}</time>`).MatchString(section) {
		t.Errorf("no verified date:\n%s", section)
	}
	// Off this origin the list links only the servers' own addresses.
	for _, m := range regexp.MustCompile(`(?i)(src|href)\s*=\s*"((https?:)?//[^"]*)"`).FindAllStringSubmatch(section, -1) {
		if m[1] != "href" || (m[2] != "https://studio.example" && m[2] != "https://older.example") {
			t.Errorf("the server list names another origin: %s", m[0])
		}
	}
	if strings.Contains(section, "servers-more") || strings.Contains(section, "servers-empty") {
		t.Errorf("a full list says it is partial or empty:\n%s", section)
	}
}

func TestRoot_NoServersInvitesAListing(t *testing.T) {
	srv, _ := newServerForTest(t)
	body := rootCount(t, srv)
	if !strings.Contains(body, `<p class="servers-empty">No servers are listed yet. <a href="/join">Add yours</a>.</p>`) ||
		strings.Contains(body, `class="server-card"`) {
		t.Fatalf("empty directory page:\n%s", body)
	}
}

// Past homeServerLimit listings the page shows that many cards, says so, and
// points to the signed listing; the count stays the full total.
func TestRoot_CapsTheCardsAndSaysSo(t *testing.T) {
	srv, cfg := newServerForTest(t)
	seedListings(t, cfg.store, homeServerLimit+1)
	body := rootCount(t, srv)
	wantCount(t, body, homeServerLimit+1)
	if n := strings.Count(body, `<li class="server-card">`); n != homeServerLimit {
		t.Fatalf("%d cards, want %d", n, homeServerLimit)
	}
	want := fmt.Sprintf(`Showing the %d most recently verified of %s servers. The <a href="/v1/listing">signed listing</a> has every entry.`, homeServerLimit, groupDigits(homeServerLimit+1))
	if !strings.Contains(body, want) {
		t.Fatalf("no partial-list note %q:\n%s", want, body)
	}
}
