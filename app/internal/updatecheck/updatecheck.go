// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package updatecheck is the opt-in release update check (#1518, ADR
// 0107): at most once per UTC day for the whole install, it sends the
// running release version, and nothing else, to a receiver and keeps a
// validated "latest release" answer for the admin notice.
//
// This package is the backend foundation only. It has no production
// endpoint and nothing starts it: the receiver, the production
// lifecycle wiring, the admin notice and dismissal, and the setup and
// admin settings are later slices. Callers supply the endpoint and the
// HTTP transport, which is how the tests point it at loopback servers.
//
// Guarantees, each pinned by a test:
//   - AA_UPDATE_CHECK locked off (config.UpdateCheckLocked): New refuses
//     to construct a Checker, so nothing can send.
//   - Only a stable release build (`vX.Y.Z`) can construct a Checker;
//     dev, edge, CI and prerelease builds cannot.
//   - Consent is the stored admin setting, off unless an admin turned it
//     on; it is re-read on every attempt, so an opt-out takes effect
//     without a restart.
//   - Before any network work an attempt claims the UTC day for the
//     whole install, atomically and gated on consent. A failed attempt
//     keeps the claim, so there is no same-day retry, across nodes or
//     restarts. An attempt sends only if its claimed day is still the
//     current UTC day at the send decision, and its answer is stored
//     only while that day is still the stored claim.
//   - The request is a POST whose body is exactly {"version":"vX.Y.Z"},
//     with only Content-Type and the framing HTTP requires: no query,
//     cookies, User-Agent, Accept-Encoding, install ID or other data.
//   - Redirects are refused, the deadline and the answer size are
//     bounded, and the answer is parsed strictly. Only a validated
//     release version and a safe https release-notes URL are stored;
//     nothing from an unchecked answer reaches the state or the logs.
//   - Failures are silent: a debug log line naming the failure class,
//     no stored change and no user-visible effect.
package updatecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
)

const (
	// DefaultTimeout bounds one attempt's network exchange.
	DefaultTimeout = 10 * time.Second
	// DefaultInterval is how often Run asks whether today's attempt is
	// due. The day claim, not this interval, limits sending to once a
	// day; the interval only decides how soon after midnight UTC (or
	// after an admin turns the check on) the attempt happens.
	DefaultInterval = time.Hour
	// maxResponseBytes caps the receiver's answer.
	maxResponseBytes = 4096
	// maxNotesURLLen caps the release-notes URL kept for the notice.
	maxNotesURLLen = 512
)

// Construction errors. New returns these instead of a Checker, so a
// locked or non-release install has nothing that could send.
var (
	ErrLocked     = errors.New("updatecheck: locked off by AA_UPDATE_CHECK")
	ErrNotRelease = errors.New("updatecheck: build is not a released version")
	ErrEndpoint   = errors.New("updatecheck: endpoint must be an absolute https URL without credentials, query or fragment")
	ErrNoStore    = errors.New("updatecheck: a store is required")
)

// errRedirect is returned by the client's redirect policy.
var errRedirect = errors.New("updatecheck: redirect refused")

// Store is the persistence the check needs. *sysconfig.Store
// implements it; see sysconfig/updatecheck.go for the guarantees.
type Store interface {
	// UpdateCheckEnabled reports the admin's stored consent; absent or
	// malformed consent is false.
	UpdateCheckEnabled(ctx context.Context) (bool, error)
	// ClaimUpdateCheckDay returns true for exactly one caller per UTC
	// day across the install, and only while consent is on.
	ClaimUpdateCheckDay(ctx context.Context, day time.Time) (bool, error)
	// RecordUpdateCheckResult merges a validated answer into the state,
	// but only while claimDay is still the stored claim and consent is
	// on; otherwise it returns sysconfig.ErrUpdateCheckNotRecorded.
	RecordUpdateCheckResult(ctx context.Context, claimDay time.Time, latestVersion, releaseNotesURL string, checkedAt time.Time) error
}

// Options configures a Checker.
type Options struct {
	// Locked is config.UpdateCheckLocked (AA_UPDATE_CHECK).
	Locked bool
	// Version is the running build's version (main.Version).
	Version string
	// Endpoint is the receiver URL. It must be https.
	Endpoint string
	// Transport carries the request. Nil uses a copy of
	// http.DefaultTransport. An *http.Transport is copied and its
	// compression disabled, so no Accept-Encoding header is sent.
	Transport http.RoundTripper
	// Store holds consent and state.
	Store Store
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Interval is Run's cadence; zero means DefaultInterval.
	Interval time.Duration
	// Timeout bounds one attempt; zero means DefaultTimeout.
	Timeout time.Duration
	// Logger receives debug lines only; nil discards them.
	Logger *slog.Logger
}

// Outcome is what one attempt did.
type Outcome int

const (
	// OutcomeNoConsent: consent is off; nothing was claimed or sent.
	OutcomeNoConsent Outcome = iota + 1
	// OutcomeAlreadyAttempted: today was already claimed (by this or
	// another node, before or after a restart), or consent was
	// withdrawn as the claim ran; nothing was sent.
	OutcomeAlreadyAttempted
	// OutcomeOptedOut: consent was withdrawn after the claim and before
	// sending; the claim stands and nothing was sent.
	OutcomeOptedOut
	// OutcomeDayChanged: the UTC day ended between the claim and the
	// send decision; the old day's claim stands, nothing was sent, and
	// the new day is left to the next attempt's own claim.
	OutcomeDayChanged
	// OutcomeFailed: the request was sent (or attempted) and failed or
	// was answered badly; nothing was stored and the claim stands.
	OutcomeFailed
	// OutcomeNotRecorded: a valid answer arrived after consent was
	// withdrawn, or after a later day had been claimed, and was
	// discarded.
	OutcomeNotRecorded
	// OutcomeChecked: a valid answer was stored.
	OutcomeChecked
)

func (o Outcome) String() string {
	switch o {
	case OutcomeNoConsent:
		return "no_consent"
	case OutcomeAlreadyAttempted:
		return "already_attempted"
	case OutcomeOptedOut:
		return "opted_out"
	case OutcomeDayChanged:
		return "day_changed"
	case OutcomeFailed:
		return "failed"
	case OutcomeNotRecorded:
		return "not_recorded"
	case OutcomeChecked:
		return "checked"
	}
	return "unknown"
}

// Checker performs update check attempts. Construct one with New.
type Checker struct {
	version  string
	endpoint string
	client   *http.Client
	store    Store
	now      func() time.Time
	interval time.Duration
	timeout  time.Duration
	logger   *slog.Logger
}

// New validates the options and returns a Checker, or ErrLocked,
// ErrNotRelease, ErrEndpoint or ErrNoStore. The lock is checked first,
// so a locked install never gets as far as reading anything else.
func New(o Options) (*Checker, error) {
	if o.Locked {
		return nil, ErrLocked
	}
	if _, ok := ParseRelease(o.Version); !ok {
		return nil, ErrNotRelease
	}
	if !validEndpoint(o.Endpoint) {
		return nil, ErrEndpoint
	}
	if o.Store == nil {
		return nil, ErrNoStore
	}
	return newChecker(o), nil
}

// newChecker builds a Checker without New's validation. Only tests in
// this package call it directly, to capture plaintext wire bytes.
func newChecker(o Options) *Checker {
	c := &Checker{
		version:  o.Version,
		endpoint: o.Endpoint,
		client:   buildClient(o.Transport, nonZero(o.Timeout, DefaultTimeout)),
		store:    o.Store,
		now:      o.Now,
		interval: nonZero(o.Interval, DefaultInterval),
		timeout:  nonZero(o.Timeout, DefaultTimeout),
		logger:   o.Logger,
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.logger == nil {
		c.logger = slog.New(slog.DiscardHandler)
	}
	return c
}

func nonZero(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func validEndpoint(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return u.Scheme == "https" && u.Host != "" && u.Opaque == "" && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// buildClient returns a client with no cookie jar, a total deadline,
// redirects refused and, for an *http.Transport, compression disabled
// so the transport adds no Accept-Encoding header.
func buildClient(rt http.RoundTripper, timeout time.Duration) *http.Client {
	if rt == nil {
		rt = http.DefaultTransport
	}
	if t, ok := rt.(*http.Transport); ok {
		t = t.Clone()
		t.DisableCompression = true
		rt = t
	}
	return &http.Client{
		Transport: rt,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirect
		},
	}
}

// Run attempts once immediately and then every interval until ctx is
// cancelled. Errors and outcomes are logged at debug level only.
func (c *Checker) Run(ctx context.Context) {
	for {
		out, err := c.Attempt(ctx)
		if err != nil {
			if ctx.Err() == nil {
				c.logger.LogAttrs(ctx, slog.LevelDebug, "updatecheck.attempt_error",
					slog.String("class", "store"))
			}
		} else {
			c.logger.LogAttrs(ctx, slog.LevelDebug, "updatecheck.attempt",
				slog.String("outcome", out.String()))
		}
		t := time.NewTimer(c.interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// utcDay is the UTC calendar day a claim covers, in the stored form.
func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

// Attempt makes one attempt now: check consent, claim today, re-check
// consent, re-check that today is still the claimed UTC day, send, and
// store a validated answer against the claimed day. It is the explicit
// entry point tests drive with an injected clock. A non-nil error means
// the store failed; network and answer failures are OutcomeFailed with
// a nil error.
//
// The claim day is captured once. If the clock has moved past it by the
// send decision, nothing is sent: the stale claim must not stand in for
// the new day, which another worker may already own; the next attempt
// makes its own atomic claim for it. The claim is never released, and
// the answer is recorded only while this attempt's day is still the
// stored claim, so a delayed answer cannot overwrite a newer day.
func (c *Checker) Attempt(ctx context.Context) (Outcome, error) {
	on, err := c.store.UpdateCheckEnabled(ctx)
	if err != nil {
		return 0, err
	}
	if !on {
		return OutcomeNoConsent, nil
	}
	claimed := c.now()
	won, err := c.store.ClaimUpdateCheckDay(ctx, claimed)
	if err != nil {
		return 0, err
	}
	if !won {
		return OutcomeAlreadyAttempted, nil
	}
	// The claim already required consent; this narrows the window in
	// which an opt-out could land between the claim and the request.
	on, err = c.store.UpdateCheckEnabled(ctx)
	if err != nil {
		return 0, err
	}
	if !on {
		return OutcomeOptedOut, nil
	}
	if utcDay(c.now()) != utcDay(claimed) {
		return OutcomeDayChanged, nil
	}

	latest, notesURL, class := c.fetch(ctx)
	if class != "" {
		c.logger.LogAttrs(ctx, slog.LevelDebug, "updatecheck.attempt_failed",
			slog.String("class", class))
		return OutcomeFailed, nil
	}
	if err := c.store.RecordUpdateCheckResult(ctx, claimed, latest, notesURL, c.now()); err != nil {
		if errors.Is(err, sysconfig.ErrUpdateCheckNotRecorded) {
			return OutcomeNotRecorded, nil
		}
		return 0, err
	}
	return OutcomeChecked, nil
}

// request is the whole request body.
type request struct {
	Version string `json:"version"`
}

// answer is the whole accepted response body.
type answer struct {
	LatestVersion   *string `json:"latest_version"`
	ReleaseNotesURL *string `json:"release_notes_url"`
}

// fetch performs the exchange. It returns the validated latest version
// and release-notes URL, or a non-empty failure class. The class is the
// only thing about a failure that reaches the logs.
func (c *Checker) fetch(ctx context.Context) (latest, notesURL, class string) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	body, err := json.Marshal(request{Version: c.version})
	if err != nil {
		return "", "", "request"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", "", "request"
	}
	req.Header.Set("Content-Type", "application/json")
	// An explicitly empty User-Agent makes net/http send none at all.
	req.Header.Set("User-Agent", "")

	resp, err := c.client.Do(req)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		switch {
		case errors.Is(err, errRedirect):
			return "", "", "redirect"
		case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
			return "", "", "timeout"
		default:
			return "", "", "transport"
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", "status"
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return "", "", "content_type"
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			return "", "", "timeout"
		}
		return "", "", "read"
	}
	if len(data) > maxResponseBytes {
		return "", "", "too_large"
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var a answer
	if err := dec.Decode(&a); err != nil {
		return "", "", "decode"
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", "", "decode" // trailing data after the object
	}
	if a.LatestVersion == nil || a.ReleaseNotesURL == nil {
		return "", "", "decode"
	}
	rel, ok := ParseRelease(*a.LatestVersion)
	if !ok {
		return "", "", "version"
	}
	u, ok := safeNotesURL(*a.ReleaseNotesURL)
	if !ok {
		return "", "", "notes_url"
	}
	return rel.String(), u, ""
}

func isTimeout(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// releasesPath is the only GitHub path prefix a release-notes link may
// use.
const releasesPath = "/Artist-Alley-Org/artist-alley/releases/"

// safeNotesURL accepts only an https link to the project's GitHub
// releases or the project site, with no credentials, port, query,
// fragment or dot segments, and returns its canonical form.
func safeNotesURL(s string) (string, bool) {
	if s == "" || len(s) > maxNotesURLLen {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	if u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Port() != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", false
	}
	if !strings.HasPrefix(u.Path, "/") || strings.Contains(u.Path, "..") ||
		strings.Contains(u.Path, `\`) || (u.RawPath != "" && u.RawPath != u.Path) {
		return "", false
	}
	switch u.Host {
	case "github.com":
		if !strings.HasPrefix(u.Path, releasesPath) || len(u.Path) == len(releasesPath) {
			return "", false
		}
	case "artist-alley.org", "www.artist-alley.org":
	default:
		return "", false
	}
	return u.String(), true
}
