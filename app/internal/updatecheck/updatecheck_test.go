// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package updatecheck

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
)

const (
	testVersion = "v0.12.0"
	testNotes   = "https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.13.0"
	validAnswer = `{"latest_version":"v0.13.0","release_notes_url":"` + testNotes + `"}`
)

// fakeStore models the sysconfig contract in memory: consent gates the
// claim, the claim wins once per UTC day, and a result is recorded only
// while consent is on and its claim day is still the stored claim. The database implementation of the same
// contract is proved in sysconfig/updatecheck_test.go and
// integration_test.go; this fake only drives the checker's own logic.
type fakeStore struct {
	mu         sync.Mutex
	enabled    bool
	day        string
	latest     string
	notes      string
	claims     int
	records    int
	afterClaim func()
}

func (f *fakeStore) setEnabled(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enabled = on
}

func (f *fakeStore) UpdateCheckEnabled(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled, nil
}

func (f *fakeStore) ClaimUpdateCheckDay(_ context.Context, day time.Time) (bool, error) {
	f.mu.Lock()
	f.claims++
	d := day.UTC().Format("2006-01-02")
	won := f.enabled && f.day < d
	if won {
		f.day = d
	}
	hook := f.afterClaim
	f.mu.Unlock()
	if won && hook != nil {
		hook()
	}
	return won, nil
}

func (f *fakeStore) RecordUpdateCheckResult(_ context.Context, claimDay time.Time, latest, notes string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.enabled || f.day != claimDay.UTC().Format("2006-01-02") {
		return sysconfig.ErrUpdateCheckNotRecorded
	}
	f.latest, f.notes = latest, notes
	f.records++
	return nil
}

// storeView is a lock-free copy of a fakeStore's fields for assertions.
type storeView struct {
	enabled         bool
	day             string
	latest, notes   string
	claims, records int
}

func (f *fakeStore) snapshot() storeView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return storeView{enabled: f.enabled, day: f.day, latest: f.latest, notes: f.notes, claims: f.claims, records: f.records}
}

// captured is everything the receiver could observe about one request.
type captured struct {
	method, path, rawQuery, proto, host string
	header                              http.Header
	cookies                             int
	contentLength                       int64
	transferEncoding                    []string
	body                                []byte
}

// receiver is a loopback TLS test receiver that records every request
// and answers with the handler under test.
type receiver struct {
	*httptest.Server
	hits     atomic.Int64
	mu       sync.Mutex
	requests []captured
}

func newReceiver(t *testing.T, answer http.HandlerFunc) *receiver {
	t.Helper()
	r := &receiver{}
	r.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.requests = append(r.requests, captured{
			method: req.Method, path: req.URL.Path, rawQuery: req.URL.RawQuery,
			proto: req.Proto, host: req.Host, header: req.Header.Clone(),
			cookies: len(req.Cookies()), contentLength: req.ContentLength,
			transferEncoding: req.TransferEncoding, body: body,
		})
		r.mu.Unlock()
		r.hits.Add(1)
		answer(w, req)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) endpoint() string { return r.URL + "/v1/check" }

func jsonAnswer(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

// fixedClock is an injected clock the tests advance by hand.
type fixedClock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *fixedClock {
	return &fixedClock{now: time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)}
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestChecker(t *testing.T, r *receiver, st Store, clk *fixedClock, logger *slog.Logger) *Checker {
	t.Helper()
	c, err := New(Options{
		Version:   testVersion,
		Endpoint:  r.endpoint(),
		Transport: r.Client().Transport,
		Store:     st,
		Now:       clk.Now,
		Timeout:   2 * time.Second,
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func debugLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

// --- construction: lock, release-only, endpoint --------------------------

func TestNew_LockedRefusesEvenWithConsent(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	c, err := New(Options{Locked: true, Version: testVersion, Endpoint: r.endpoint(),
		Transport: r.Client().Transport, Store: st})
	if !errors.Is(err, ErrLocked) || c != nil {
		t.Fatalf("New(Locked) = %v, %v; want nil, ErrLocked", c, err)
	}
	// The lock is checked before anything else is validated.
	if _, err := New(Options{Locked: true, Version: "dev", Endpoint: "nonsense"}); !errors.Is(err, ErrLocked) {
		t.Fatalf("New(Locked, invalid rest) = %v; want ErrLocked", err)
	}
	if got := r.hits.Load(); got != 0 {
		t.Fatalf("receiver saw %d requests; want 0", got)
	}
	if s := st.snapshot(); s.claims != 0 {
		t.Fatalf("store saw %d claims; want 0", s.claims)
	}
}

func TestNew_OnlyReleaseBuildsCheck(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	for _, v := range []string{
		"dev", "", "edge-ea83a61decac", "8841b68d088c223385f4da8bc0d7ec7b3d21dbd6",
		"v0.12.0-rc.1", "0.12.0", "v0.12", "v01.2.3", "v0.12.0+build", "V0.12.0", " v0.12.0",
	} {
		if _, err := New(Options{Version: v, Endpoint: r.endpoint(), Store: &fakeStore{enabled: true}}); !errors.Is(err, ErrNotRelease) {
			t.Errorf("New(Version=%q) = %v; want ErrNotRelease", v, err)
		}
	}
	if _, err := New(Options{Version: testVersion, Endpoint: r.endpoint(), Store: &fakeStore{}}); err != nil {
		t.Fatalf("New(%q) = %v; want nil", testVersion, err)
	}
	if got := r.hits.Load(); got != 0 {
		t.Fatalf("receiver saw %d requests; want 0", got)
	}
}

func TestNew_EndpointAndStoreRequired(t *testing.T) {
	for _, e := range []string{
		"", "http://updates.example/v1/check", "https://user:pw@updates.example/v1/check",
		"https://updates.example/v1/check?x=1", "https://updates.example/v1/check?",
		"https://updates.example/v1/check#f", "/v1/check", "https:opaque",
	} {
		if _, err := New(Options{Version: testVersion, Endpoint: e, Store: &fakeStore{}}); !errors.Is(err, ErrEndpoint) {
			t.Errorf("New(Endpoint=%q) = %v; want ErrEndpoint", e, err)
		}
	}
	if _, err := New(Options{Version: testVersion, Endpoint: "https://updates.example/v1/check"}); !errors.Is(err, ErrNoStore) {
		t.Fatalf("New(no store) = %v; want ErrNoStore", err)
	}
}

// --- default off -----------------------------------------------------------

func TestAttempt_DefaultOffSendsNothing(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{} // consent absent
	clk := newClock()
	c := newTestChecker(t, r, st, clk, nil)
	for day := 0; day < 3; day++ {
		out, err := c.Attempt(t.Context())
		if err != nil || out != OutcomeNoConsent {
			t.Fatalf("day %d: Attempt = %v, %v; want no_consent", day, out, err)
		}
		clk.advance(24 * time.Hour)
	}
	if got := r.hits.Load(); got != 0 {
		t.Fatalf("receiver saw %d requests; want 0", got)
	}
	if s := st.snapshot(); s.claims != 0 || s.day != "" {
		t.Fatalf("store = %+v; want no claim", s)
	}
}

// --- request contents ------------------------------------------------------

func TestAttempt_RequestIsExactlyTheVersion(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	c := newTestChecker(t, r, st, newClock(), nil)
	if out, err := c.Attempt(t.Context()); err != nil || out != OutcomeChecked {
		t.Fatalf("Attempt = %v, %v; want checked", out, err)
	}
	if len(r.requests) != 1 {
		t.Fatalf("receiver saw %d requests; want 1", len(r.requests))
	}
	got := r.requests[0]
	wantBody := `{"version":"v0.12.0"}`
	if got.method != http.MethodPost || got.path != "/v1/check" || got.rawQuery != "" || got.proto != "HTTP/1.1" {
		t.Fatalf("request line = %s %s ?%q %s", got.method, got.path, got.rawQuery, got.proto)
	}
	if string(got.body) != wantBody {
		t.Fatalf("body = %q; want %q", got.body, wantBody)
	}
	if got.contentLength != int64(len(wantBody)) || got.transferEncoding != nil {
		t.Fatalf("framing = length %d, transfer-encoding %v", got.contentLength, got.transferEncoding)
	}
	if got.cookies != 0 {
		t.Fatalf("cookies = %d; want 0", got.cookies)
	}
	if got.host != strings.TrimPrefix(r.URL, "https://") {
		t.Fatalf("Host = %q", got.host)
	}
	// net/http moves Host out of the header map; every other header the
	// client sent is here.
	var keys []string
	for k := range got.header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "Content-Length,Content-Type" ||
		got.header.Get("Content-Type") != "application/json" ||
		got.header.Get("Content-Length") != strconv.Itoa(len(wantBody)) {
		t.Fatalf("headers = %v; want only Content-Length and Content-Type: application/json", got.header)
	}
}

// TestAttempt_WireBytesCarryNoOtherHeader reads the raw request from a
// plaintext loopback socket, below net/http's parsing, through the same
// default transport path a production Checker uses. Only the
// constructor's https rule is bypassed (newChecker), because TLS would
// hide the bytes.
func TestAttempt_WireBytesCarryNoOtherHeader(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	raw := make(chan []byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			raw <- nil
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(conn)
		var head bytes.Buffer
		n := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				raw <- nil
				return
			}
			head.WriteString(line)
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				n, _ = strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
			}
			if line == "\r\n" {
				break
			}
		}
		if n < 0 {
			raw <- nil
			return
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(br, body); err != nil {
			raw <- nil
			return
		}
		raw <- append(head.Bytes(), body...)
		fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(validAnswer), validAnswer)
	}()

	st := &fakeStore{enabled: true}
	c := newChecker(Options{
		Version:  testVersion,
		Endpoint: "http://" + ln.Addr().String() + "/v1/check",
		Store:    st,
		Now:      newClock().Now,
		Timeout:  5 * time.Second,
	})
	if out, err := c.Attempt(t.Context()); err != nil || out != OutcomeChecked {
		t.Fatalf("Attempt = %v, %v; want checked", out, err)
	}
	got := <-raw
	if got == nil {
		t.Fatal("no request captured")
	}
	head, body, _ := strings.Cut(string(got), "\r\n\r\n")
	lines := strings.Split(head, "\r\n")
	if lines[0] != "POST /v1/check HTTP/1.1" {
		t.Fatalf("request line = %q", lines[0])
	}
	hdr := append([]string(nil), lines[1:]...)
	sort.Strings(hdr)
	want := []string{
		"Content-Length: 21",
		"Content-Type: application/json",
		"Host: " + ln.Addr().String(),
	}
	if strings.Join(hdr, "\n") != strings.Join(want, "\n") {
		t.Fatalf("header lines =\n%s\nwant exactly\n%s", strings.Join(hdr, "\n"), strings.Join(want, "\n"))
	}
	if body != `{"version":"v0.12.0"}` {
		t.Fatalf("body = %q", body)
	}
}

// --- answers, failures and same-day suppression ----------------------------

func TestAttempt_ValidAnswerIsStoredCanonically(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	c := newTestChecker(t, r, st, newClock(), nil)
	if out, err := c.Attempt(t.Context()); err != nil || out != OutcomeChecked {
		t.Fatalf("Attempt = %v, %v", out, err)
	}
	s := st.snapshot()
	if s.latest != "v0.13.0" || s.notes != testNotes || s.records != 1 {
		t.Fatalf("store = %+v", s)
	}
	if !UpdateAvailable(testVersion, s.latest) {
		t.Fatal("UpdateAvailable(v0.12.0, v0.13.0) = false")
	}
}

func TestAttempt_FailuresAreSilentAndKeepTheDay(t *testing.T) {
	answerWith := func(v, u string) http.HandlerFunc {
		return jsonAnswer(`{"latest_version":"` + v + `","release_notes_url":"` + u + `"}`)
	}
	cases := []struct {
		name    string
		handler http.HandlerFunc
		class   string
	}{
		{"server error", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "LEAK", http.StatusInternalServerError)
		}, "status"},
		{"redirect is refused", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere?LEAK=1", http.StatusFound)
		}, "redirect"},
		{"wrong content type", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, validAnswer)
		}, "content_type"},
		{"oversized answer", jsonAnswer(`{"latest_version":"v0.13.0","release_notes_url":"` + strings.Repeat("LEAK", 1200) + `"}`), "too_large"},
		{"unknown field", jsonAnswer(`{"latest_version":"v0.13.0","release_notes_url":"` + testNotes + `","extra":"LEAK"}`), "decode"},
		{"trailing data", jsonAnswer(validAnswer + `{"LEAK":1}`), "decode"},
		{"missing field", jsonAnswer(`{"latest_version":"v0.13.0"}`), "decode"},
		{"not an object", jsonAnswer(`"LEAK"`), "decode"},
		{"null", jsonAnswer(`null`), "decode"},
		{"non-release version", answerWith("LEAK-0.13", testNotes), "version"},
		{"prerelease version", answerWith("v0.13.0-rc.1", testNotes), "version"},
		{"unprefixed version", answerWith("0.13.0", testNotes), "version"},
		{"http notes URL", answerWith("v0.13.0", "http://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.13.0"), "notes_url"},
		{"foreign notes host", answerWith("v0.13.0", "https://LEAK.example/releases"), "notes_url"},
		{"notes URL credentials", answerWith("v0.13.0", "https://u:p@github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.13.0"), "notes_url"},
		{"notes URL dot segments", answerWith("v0.13.0", "https://github.com/Artist-Alley-Org/artist-alley/releases/../../LEAK"), "notes_url"},
		{"notes URL port", answerWith("v0.13.0", "https://github.com:8443/Artist-Alley-Org/artist-alley/releases/tag/v0.13.0"), "notes_url"},
		{"notes URL script", answerWith("v0.13.0", "javascript:LEAK"), "notes_url"},
		{"slow receiver", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}, "timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var elsewhere atomic.Int64
			r := newReceiver(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/elsewhere" {
					elsewhere.Add(1)
					return
				}
				tc.handler(w, req)
			})
			st := &fakeStore{enabled: true}
			logger, logs := debugLogger()
			c, err := New(Options{Version: testVersion, Endpoint: r.endpoint(),
				Transport: r.Client().Transport, Store: st, Now: newClock().Now,
				Timeout: 300 * time.Millisecond, Logger: logger})
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.Attempt(t.Context())
			if err != nil || out != OutcomeFailed {
				t.Fatalf("Attempt = %v, %v; want failed", out, err)
			}
			s := st.snapshot()
			if s.records != 0 || s.latest != "" || s.notes != "" {
				t.Fatalf("a failed answer reached the store: %+v", s)
			}
			if s.day != "2026-12-06" {
				t.Fatalf("claim not kept: day %q", s.day)
			}
			// No same-day retry.
			if out, err := c.Attempt(t.Context()); err != nil || out != OutcomeAlreadyAttempted {
				t.Fatalf("second Attempt = %v, %v; want already_attempted", out, err)
			}
			if got := r.hits.Load() - elsewhere.Load(); got != 1 {
				t.Fatalf("receiver saw %d requests; want 1", got)
			}
			if elsewhere.Load() != 0 {
				t.Fatal("the redirect was followed")
			}
			if !strings.Contains(logs.String(), "class="+tc.class) {
				t.Fatalf("log = %q; want class=%s", logs.String(), tc.class)
			}
			if strings.Contains(logs.String(), "LEAK") {
				t.Fatalf("unchecked payload reached the log: %q", logs.String())
			}
		})
	}
}

func TestAttempt_UnreachableReceiverIsSilent(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens here now
	st := &fakeStore{enabled: true}
	logger, logs := debugLogger()
	c, err := New(Options{Version: testVersion, Endpoint: "https://" + addr + "/v1/check",
		Store: st, Now: newClock().Now, Timeout: time.Second, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := c.Attempt(t.Context()); err != nil || out != OutcomeFailed {
		t.Fatalf("Attempt = %v, %v; want failed", out, err)
	}
	if out, _ := c.Attempt(t.Context()); out != OutcomeAlreadyAttempted {
		t.Fatalf("second Attempt = %v; want already_attempted", out)
	}
	if !strings.Contains(logs.String(), "class=transport") || !strings.Contains(logs.String(), "level=DEBUG") {
		t.Fatalf("log = %q", logs.String())
	}
	if strings.Contains(logs.String(), "level=INFO") || strings.Contains(logs.String(), "level=WARN") || strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("a failure logged above debug: %q", logs.String())
	}
}

func TestAttempt_OncePerUTCDay(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	clk := newClock()
	c := newTestChecker(t, r, st, clk, nil)
	if out, _ := c.Attempt(t.Context()); out != OutcomeChecked {
		t.Fatalf("first = %v", out)
	}
	clk.advance(14 * time.Hour) // 23:30 UTC, same day
	if out, _ := c.Attempt(t.Context()); out != OutcomeAlreadyAttempted {
		t.Fatalf("same day = %v", out)
	}
	clk.advance(time.Hour) // 00:30 UTC, next day
	if out, _ := c.Attempt(t.Context()); out != OutcomeChecked {
		t.Fatalf("next day = %v", out)
	}
	if got := r.hits.Load(); got != 2 {
		t.Fatalf("receiver saw %d requests; want 2", got)
	}
}

// --- live opt-out ------------------------------------------------------------

func TestAttempt_OptOutTakesEffectWithoutRestart(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	clk := newClock()
	c := newTestChecker(t, r, st, clk, nil)
	if out, _ := c.Attempt(t.Context()); out != OutcomeChecked {
		t.Fatalf("first = %v", out)
	}
	st.setEnabled(false)
	clk.advance(24 * time.Hour)
	if out, _ := c.Attempt(t.Context()); out != OutcomeNoConsent {
		t.Fatalf("after opt-out = %v; want no_consent", out)
	}
	if got := r.hits.Load(); got != 1 {
		t.Fatalf("receiver saw %d requests; want 1", got)
	}
}

func TestAttempt_OptOutAfterClaimSendsNothing(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	st.afterClaim = func() { st.setEnabled(false) }
	c := newTestChecker(t, r, st, newClock(), nil)
	if out, err := c.Attempt(t.Context()); err != nil || out != OutcomeOptedOut {
		t.Fatalf("Attempt = %v, %v; want opted_out", out, err)
	}
	if got := r.hits.Load(); got != 0 {
		t.Fatalf("receiver saw %d requests; want 0", got)
	}
	if s := st.snapshot(); s.day != "2026-12-06" {
		t.Fatalf("claim not kept: %+v", s)
	}
}

func TestAttempt_OptOutDuringRequestDiscardsTheAnswer(t *testing.T) {
	st := &fakeStore{enabled: true}
	r := newReceiver(t, func(w http.ResponseWriter, req *http.Request) {
		st.setEnabled(false)
		jsonAnswer(validAnswer)(w, req)
	})
	c := newTestChecker(t, r, st, newClock(), nil)
	if out, err := c.Attempt(t.Context()); err != nil || out != OutcomeNotRecorded {
		t.Fatalf("Attempt = %v, %v; want not_recorded", out, err)
	}
	if s := st.snapshot(); s.latest != "" || s.records != 0 {
		t.Fatalf("answer stored after opt-out: %+v", s)
	}
}

// --- UTC day ownership ------------------------------------------------------

// TestAttempt_RolloverAfterClaimDefersToTheNewDaysOwner: worker A claims
// 2026-12-06 one instant before midnight; the clock passes midnight
// before A's send decision, and worker B claims and checks 2026-12-07 in
// that gap. A must not send on its stale claim, so the receiver sees
// exactly B's request and the state is B's.
func TestAttempt_RolloverAfterClaimDefersToTheNewDaysOwner(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	clk := &fixedClock{now: time.Date(2026, 12, 6, 23, 59, 59, 900_000_000, time.UTC)}
	a := newTestChecker(t, r, st, clk, nil)
	b := newTestChecker(t, r, st, clk, nil)

	var bOut Outcome
	var bErr error
	// The hook fires on every winning claim, including B's own, so it
	// runs B only on its first call (a sync.Once would deadlock here,
	// because B's claim re-enters it).
	var fired atomic.Bool
	st.afterClaim = func() {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		clk.advance(200 * time.Millisecond) // 2026-12-07T00:00:00.1Z
		bOut, bErr = b.Attempt(t.Context())
	}
	aOut, aErr := a.Attempt(t.Context())
	if aErr != nil || aOut != OutcomeDayChanged {
		t.Fatalf("worker A = %v, %v; want day_changed", aOut, aErr)
	}
	if bErr != nil || bOut != OutcomeChecked {
		t.Fatalf("worker B = %v, %v; want checked", bOut, bErr)
	}
	if got := r.hits.Load(); got != 1 {
		t.Fatalf("receiver saw %d requests; want exactly B's 1", got)
	}
	if s := st.snapshot(); s.day != "2026-12-07" || s.records != 1 {
		t.Fatalf("state = %+v; want B's 2026-12-07 claim and one record", s)
	}
	// The new day stays B's: A's next attempt the same day sends nothing.
	if out, _ := a.Attempt(t.Context()); out != OutcomeAlreadyAttempted {
		t.Fatalf("worker A retry = %v; want already_attempted", out)
	}
}

// TestAttempt_RolloverWithoutAnotherWorkerDefersToNextAttempt: the same
// rollover with nobody else running. A sends nothing on its stale claim;
// its next attempt claims the new day afresh and sends once.
func TestAttempt_RolloverWithoutAnotherWorkerDefersToNextAttempt(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	clk := &fixedClock{now: time.Date(2026, 12, 6, 23, 59, 59, 900_000_000, time.UTC)}
	a := newTestChecker(t, r, st, clk, nil)
	var fired atomic.Bool
	st.afterClaim = func() {
		if fired.CompareAndSwap(false, true) {
			clk.advance(200 * time.Millisecond)
		}
	}
	if out, err := a.Attempt(t.Context()); err != nil || out != OutcomeDayChanged {
		t.Fatalf("first = %v, %v; want day_changed", out, err)
	}
	if s := st.snapshot(); s.day != "2026-12-06" {
		t.Fatalf("stale claim released or moved: %+v", s)
	}
	if out, err := a.Attempt(t.Context()); err != nil || out != OutcomeChecked {
		t.Fatalf("next = %v, %v; want checked", out, err)
	}
	if got := r.hits.Load(); got != 1 {
		t.Fatalf("receiver saw %d requests; want 1", got)
	}
}

// TestAttempt_DelayedPriorDayAnswerIsDiscarded: worker A claims and sends
// on 2026-12-06, and its answer is held at the receiver. The clock passes
// midnight and worker B claims, sends and records 2026-12-07 with a
// newer answer. When A's old answer finally arrives it must not
// overwrite B's state.
//
// Teardown never stalls on the held response: the handler also returns
// when its request ends, and a cleanup registered after the receiver's
// own (so it runs first) releases it on every exit, including a failed
// assertion on worker B. Every wait is bounded, and worker A finishing
// before its request reaches the receiver is reported as such.
func TestAttempt_DelayedPriorDayAnswerIsDiscarded(t *testing.T) {
	const (
		newer = `{"latest_version":"v0.14.0","release_notes_url":"https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.14.0"}`
		limit = 10 * time.Second
	)
	arrivedA := make(chan struct{})
	releaseA := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	var n atomic.Int64
	r := newReceiver(t, func(w http.ResponseWriter, req *http.Request) {
		if n.Add(1) == 1 {
			close(arrivedA)
			select {
			case <-releaseA:
			case <-req.Context().Done():
				return
			}
			jsonAnswer(validAnswer)(w, req) // v0.13.0, the prior day's answer
			return
		}
		jsonAnswer(newer)(w, req)
	})
	t.Cleanup(release) // runs before the receiver's Close

	st := &fakeStore{enabled: true}
	clk := &fixedClock{now: time.Date(2026, 12, 6, 23, 59, 59, 0, time.UTC)}
	a := newTestChecker(t, r, st, clk, nil)
	b := newTestChecker(t, r, st, clk, nil)

	type result struct {
		out Outcome
		err error
	}
	aDone := make(chan result, 1)
	go func() {
		out, err := a.Attempt(t.Context())
		aDone <- result{out, err}
	}()
	select {
	case <-arrivedA:
	case ra := <-aDone:
		t.Fatalf("worker A finished before its request reached the receiver: %v, %v", ra.out, ra.err)
	case <-time.After(limit):
		t.Fatalf("worker A's request did not reach the receiver within %v", limit)
	}

	clk.advance(2 * time.Second) // 2026-12-07T00:00:01Z
	if out, err := b.Attempt(t.Context()); err != nil || out != OutcomeChecked {
		t.Fatalf("worker B = %v, %v; want checked", out, err)
	}
	// B's answer is recorded while A's is still held.
	if s := st.snapshot(); s.day != "2026-12-07" || s.latest != "v0.14.0" || s.records != 1 {
		t.Fatalf("state while A is held = %+v; want B's 2026-12-07 answer v0.14.0", s)
	}

	release()
	var ra result
	select {
	case ra = <-aDone:
	case <-time.After(limit):
		t.Fatalf("worker A did not finish within %v of its answer being released", limit)
	}
	if ra.err != nil || ra.out != OutcomeNotRecorded {
		t.Fatalf("worker A = %v, %v; want not_recorded", ra.out, ra.err)
	}
	s := st.snapshot()
	if s.day != "2026-12-07" || s.latest != "v0.14.0" || s.records != 1 {
		t.Fatalf("state = %+v; want B's 2026-12-07 answer v0.14.0 only", s)
	}
}

// --- Run ---------------------------------------------------------------------

func TestRun_StopsWhenCancelled(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	c := newTestChecker(t, r, &fakeStore{}, newClock(), nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestRun_RepeatedTicksSendOncePerDay(t *testing.T) {
	r := newReceiver(t, jsonAnswer(validAnswer))
	st := &fakeStore{enabled: true}
	c, err := New(Options{Version: testVersion, Endpoint: r.endpoint(), Transport: r.Client().Transport,
		Store: st, Now: newClock().Now, Interval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if s := st.snapshot(); s.claims >= 20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not tick")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if got := r.hits.Load(); got != 1 {
		t.Fatalf("receiver saw %d requests over repeated ticks; want 1", got)
	}
}

// --- versions and URLs ---------------------------------------------------------

func TestReleaseParsingAndComparison(t *testing.T) {
	for _, s := range []string{"v0.0.0", "v0.12.0", "v1.2.3", "v10.20.30", "v999999999.0.0"} {
		r, ok := ParseRelease(s)
		if !ok || r.String() != s {
			t.Errorf("ParseRelease(%q) = %v, %v", s, r, ok)
		}
	}
	for _, s := range []string{"v1000000000.0.0", "v1.2", "v1.2.3.4", "v-1.2.3", "v1.02.3", "1.2.3", "v1.2.3\n"} {
		if _, ok := ParseRelease(s); ok {
			t.Errorf("ParseRelease(%q) accepted", s)
		}
	}
	cases := []struct {
		current, latest string
		want            bool
	}{
		{"v0.12.0", "v0.13.0", true},
		{"v0.9.9", "v0.10.0", true}, // numeric, not lexical
		{"v0.99.99", "v1.0.0", true},
		{"v0.12.0", "v0.12.1", true},
		{"v0.12.0", "v0.12.0", false},
		{"v0.13.0", "v0.12.9", false},
		{"v0.12.0", "garbage", false},
		{"dev", "v9.9.9", false},
	}
	for _, tc := range cases {
		if got := UpdateAvailable(tc.current, tc.latest); got != tc.want {
			t.Errorf("UpdateAvailable(%q, %q) = %v; want %v", tc.current, tc.latest, got, tc.want)
		}
	}
}

func TestSafeNotesURL(t *testing.T) {
	ok := []string{
		testNotes,
		"https://artist-alley.org/releases/v0.13.0",
		"https://www.artist-alley.org/docs/release-notes/v0.13.0/",
	}
	for _, s := range ok {
		if got, good := safeNotesURL(s); !good || got != s {
			t.Errorf("safeNotesURL(%q) = %q, %v", s, got, good)
		}
	}
	bad := []string{
		"", "https://github.com/Artist-Alley-Org/artist-alley/releases/",
		"https://github.com/other/repo/releases/tag/v1.0.0",
		"https://github.com/Artist-Alley-Org/artist-alley/issues/1",
		"https://evil.artist-alley.org.example/x", "https://ARTIST-ALLEY.org/x",
		"https://artist-alley.org/x?y=1", "https://artist-alley.org/x#y",
		"https://artist-alley.org/%2e%2e/x", "https://artist-alley.org/a/../b",
		"//artist-alley.org/x", "ftp://artist-alley.org/x",
		"https://artist-alley.org/" + strings.Repeat("a", maxNotesURLLen),
	}
	for _, s := range bad {
		if got, good := safeNotesURL(s); good {
			t.Errorf("safeNotesURL(%q) accepted as %q", s, got)
		}
	}
}
