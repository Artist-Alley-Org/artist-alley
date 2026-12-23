// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: the inbox.rejected log line both inbox endpoints write for a
// size, rate, signature or peer-state refusal. Each test asserts the
// answer on the wire is unchanged, byte for byte where it is fixed, and
// that the log carries only the endpoint, a stable reason, the status
// and bounded metadata: never the body, the Signature header, the
// refusal text, or a peer that has not passed HTTP signature
// verification.

package inbox_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/httpsig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// logSink is a slog JSON handler's output, safe for concurrent writes.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *logSink) raw() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// refusals returns every inbox.rejected record, decoded.
func (s *logSink) refusals(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(s.raw()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if rec["msg"] == "inbox.rejected" {
			out = append(out, rec)
		}
	}
	return out
}

// only returns the single inbox.rejected record, failing otherwise.
func (s *logSink) only(t *testing.T) map[string]any {
	t.Helper()
	recs := s.refusals(t)
	if len(recs) != 1 {
		t.Fatalf("inbox.rejected records: got %d want 1; log=%s", len(recs), s.raw())
	}
	return recs[0]
}

// refusalFields is the complete set of fields an inbox.rejected record
// may carry, besides slog's own time, level and msg.
var refusalFields = map[string]bool{
	"endpoint": true, "ops_reason": true, "status": true, "reason": true,
	"limit_bytes": true, "retry_after_seconds": true, "peer_id": true, "max_envelopes": true,
	// #73: the refusal of a blocked peer says why locally.
	"local_reason": true,
}

// wantRefusal checks one record: exactly these fields, with these values.
func wantRefusal(t *testing.T, rec map[string]any, want map[string]any) {
	t.Helper()
	for k := range rec {
		if k == "time" || k == "level" || k == "msg" {
			continue
		}
		if !refusalFields[k] {
			t.Errorf("unexpected log field %q=%v", k, rec[k])
		}
		if _, ok := want[k]; !ok {
			t.Errorf("log field %q=%v present, not expected", k, rec[k])
		}
	}
	if rec["level"] != "WARN" {
		t.Errorf("level: got %v want WARN", rec["level"])
	}
	for k, v := range want {
		got, ok := rec[k]
		if !ok {
			t.Errorf("log field %q missing (want %v)", k, v)
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(jsonValue(t, v)) {
			t.Errorf("log field %q: got %v want %v", k, got, v)
		}
	}
}

// jsonValue is v as a JSON log record decodes it (numbers are float64).
func jsonValue(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// inboxRows is how many inbox rows the fixture's peer has.
func (fx *fixture) inboxRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := fx.pool.QueryRow(t.Context(), `SELECT count(*) FROM federation_inbox WHERE peer_id = $1`, fx.peerID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// loggedHandler rebuilds the fixture's handler with a capturing logger,
// the given peer state and rate limiter (nil: the default).
func (fx *fixture) loggedHandler(enabled, connected bool, limiter *inbox.PeerRateLimiter) *logSink {
	sink := &logSink{}
	fx.handler = inbox.NewHandler(inbox.HandlerDeps{
		Pool: fx.q,
		Lookup: &staticPeerLookup{
			peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID,
			pubKey: fx.peerPub, enabled: enabled, connected: connected,
		},
		Limiter:     limiter,
		Logger:      slog.New(slog.NewJSONHandler(sink, &slog.HandlerOptions{Level: slog.LevelDebug})),
		RejectAudit: fx.rejects.audit,
	})
	fx.handler.SetActorKeyResolver(fx.actorKeys)
	return sink
}

// auditCount is how many refusals the audit hook has recorded.
func (fx *fixture) auditCount() int {
	fx.rejects.mu.Lock()
	defer fx.rejects.mu.Unlock()
	return len(fx.rejects.entries)
}

// wantWire checks status, Content-Type and the exact body bytes.
func wantWire(t *testing.T, rr *httptest.ResponseRecorder, status int, contentType, body string) {
	t.Helper()
	if rr.Code != status {
		t.Errorf("status: got %d want %d", rr.Code, status)
	}
	if got := rr.Header().Get("Content-Type"); got != contentType {
		t.Errorf("Content-Type: got %q want %q", got, contentType)
	}
	if got := rr.Body.String(); got != body {
		t.Errorf("body: got %q want %q", got, body)
	}
}

// notLogged fails if any of the given strings appears in the log.
func notLogged(t *testing.T, sink *logSink, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(sink.raw(), s) {
			t.Errorf("log contains %q", s)
		}
	}
}

// signatureValue is the signature="..." parameter of a signed request.
func signatureValue(t *testing.T, req *http.Request) string {
	t.Helper()
	h := req.Header.Get("Signature")
	_, after, ok := strings.Cut(h, `signature="`)
	if !ok {
		t.Fatalf("no signature parameter in %q", h)
	}
	v, _, _ := strings.Cut(after, `"`)
	return v
}

// --- singleton endpoint ------------------------------------------------

func TestPostInbox_RefusalLog_PayloadTooLarge(t *testing.T) {
	fx := newFixture(t)
	sink := fx.loggedHandler(true, true, nil)
	marker := "BODYMARKER" + randHex(8)
	body := []byte(marker + strings.Repeat("x", inbox.MaxBodyBytes))
	req := fx.newSignedRequest(body)

	rr := httptest.NewRecorder()
	fx.handler.PostInbox(rr, req)

	wantWire(t, rr, http.StatusRequestEntityTooLarge, "application/json",
		`{"error":"envelope larger than 2MB; use CAS URIs for content","reason":"invalid_context"}`)
	wantRefusal(t, sink.only(t), map[string]any{
		"endpoint": "inbox", "ops_reason": "payload_too_large", "reason": "invalid_context",
		"status": 413, "limit_bytes": inbox.MaxBodyBytes,
	})
	notLogged(t, sink, marker, signatureValue(t, req), fx.peerID.String(), "2MB")
	if n := fx.auditCount(); n != 0 {
		t.Errorf("audit records: got %d want 0 (no peer is known at stage 1)", n)
	}
}

func TestPostInbox_RefusalLog_RateLimited(t *testing.T) {
	fx := newFixture(t)
	sink := fx.loggedHandler(true, true, inbox.NewPeerRateLimiter(2, 2))
	for i := 0; i < 2; i++ {
		rr := httptest.NewRecorder()
		fx.handler.PostInbox(rr, fx.newSignedRequest(fx.newPlaintextEnvelope()))
		if rr.Code != http.StatusAccepted {
			t.Fatalf("warmup %d: status=%d body=%s", i, rr.Code, rr.Body.String())
		}
	}
	audits := fx.auditCount()
	req := fx.newSignedRequest(fx.newPlaintextEnvelope())
	rr := httptest.NewRecorder()
	fx.handler.PostInbox(rr, req)

	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status: got %d want 429", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type: got %q", ct)
	}
	var wire map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &wire); err != nil || len(wire) != 2 ||
		wire["reason"] != "error" || !strings.HasPrefix(wire["error"], "rate limit exceeded; retry after ") {
		t.Errorf("body: %s", rr.Body.String())
	}
	ra := rr.Header().Get("Retry-After")
	retry, err := strconv.Atoi(ra)
	if err != nil {
		t.Fatalf("Retry-After %q: %v", ra, err)
	}
	wantRefusal(t, sink.only(t), map[string]any{
		"endpoint": "inbox", "ops_reason": "rate_limited", "reason": "error",
		"status": 429, "retry_after_seconds": retry, "peer_id": fx.peerID.String(),
	})
	notLogged(t, sink, signatureValue(t, req), "rate limit exceeded")
	if n := fx.auditCount(); n != audits {
		t.Errorf("audit records: got %d want %d (a 429 is not audited)", n, audits)
	}
}

// A refusal before signature verification names no peer, even one the
// presented keyId resolves to; the audit hook is unchanged.
func TestPostInbox_RefusalLog_SignatureAndPeerState(t *testing.T) {
	t.Run("sig_invalid", func(t *testing.T) {
		fx := newFixture(t)
		sink := fx.loggedHandler(true, true, nil)
		req := fx.newSignedRequest(fx.newPlaintextEnvelope())
		sig := req.Header.Get("Signature")
		before, _, _ := strings.Cut(sig, `signature="`)
		forged := strings.Repeat("A", 86) + "=="
		req.Header.Set("Signature", before+`signature="`+forged+`"`)

		rr := httptest.NewRecorder()
		fx.handler.PostInbox(rr, req)
		wantWire(t, rr, http.StatusUnauthorized, "application/json",
			`{"error":"httpsig: signature does not verify","reason":"sig_invalid"}`)
		wantRefusal(t, sink.only(t), map[string]any{
			"endpoint": "inbox", "ops_reason": "sig_invalid", "reason": "sig_invalid", "status": 401,
		})
		notLogged(t, sink, forged, fx.peerID.String(), fx.peerKeyID, "does not verify")
		if last := fx.rejects.last(); last == nil || last.reason != federation.InboxStatusSigInvalid {
			t.Errorf("audit: got %+v want sig_invalid", last)
		}
	})
	t.Run("sig_malformed", func(t *testing.T) {
		fx := newFixture(t)
		sink := fx.loggedHandler(true, true, nil)
		req := fx.newSignedRequest(fx.newPlaintextEnvelope())
		marker := "HDRMARKER" + randHex(8)
		req.Header.Set("Signature", `keyId="`+fx.peerKeyID+`",`+marker)

		rr := httptest.NewRecorder()
		fx.handler.PostInbox(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("status: got %d want 400", rr.Code)
		}
		assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusSigMalformed)
		if !strings.Contains(rr.Body.String(), marker) {
			t.Errorf("wire body no longer quotes the header fragment: %s", rr.Body.String())
		}
		wantRefusal(t, sink.only(t), map[string]any{
			"endpoint": "inbox", "ops_reason": "sig_malformed", "reason": "sig_malformed", "status": 400,
		})
		notLogged(t, sink, marker, fx.peerKeyID)
	})
	t.Run("peer_disabled", func(t *testing.T) {
		fx := newFixture(t)
		sink := fx.loggedHandler(false, true, nil)
		rr := httptest.NewRecorder()
		fx.handler.PostInbox(rr, fx.newSignedRequest(fx.newPlaintextEnvelope()))
		wantWire(t, rr, http.StatusForbidden, "application/json",
			`{"error":"peer disabled","reason":"peer_disabled"}`)
		wantRefusal(t, sink.only(t), map[string]any{
			"endpoint": "inbox", "ops_reason": "peer_disabled", "reason": "peer_disabled", "status": 403,
		})
		notLogged(t, sink, fx.peerID.String())
		if last := fx.rejects.last(); last == nil || last.reason != federation.InboxStatusPeerDisabled {
			t.Errorf("audit: got %+v want peer_disabled", last)
		}
	})
}

// --- batch endpoint ----------------------------------------------------

func TestPostInboxBatch_RefusalLog_PayloadTooLarge(t *testing.T) {
	fx := newFixture(t)
	sink := fx.loggedHandler(true, true, nil)
	marker := "BODYMARKER" + randHex(8)
	body := []byte(marker + strings.Repeat("x", inbox.MaxBatchBodyBytes))
	req, err := http.NewRequest(http.MethodPost, "https://local.example/federation/inbox/batch", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Host", "local.example")
	if err := httpsig.SignAndAttach(req, body, fx.peerKeyID, fx.peerPriv); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	fx.handler.PostInboxBatch(rr, req)

	wantWire(t, rr, http.StatusRequestEntityTooLarge, "text/plain; charset=utf-8", "batch body exceeds 1MB\n")
	wantRefusal(t, sink.only(t), map[string]any{
		"endpoint": "inbox_batch", "ops_reason": "payload_too_large", "status": 413, "limit_bytes": inbox.MaxBatchBodyBytes,
	})
	notLogged(t, sink, marker, signatureValue(t, req), fx.peerID.String())
}

func TestPostInboxBatch_RefusalLog_RateLimited(t *testing.T) {
	fx := newFixture(t)
	sink := fx.loggedHandler(true, true, inbox.NewPeerRateLimiter(2, 2))
	for i := 0; i < 2; i++ {
		rr := httptest.NewRecorder()
		fx.handler.PostInboxBatch(rr, fx.newSignedBatchRequest())
		if rr.Code != http.StatusOK {
			t.Fatalf("warmup %d: status=%d body=%s", i, rr.Code, rr.Body.String())
		}
	}
	req := fx.newSignedBatchRequest()
	rr := httptest.NewRecorder()
	fx.handler.PostInboxBatch(rr, req)

	wantWire(t, rr, http.StatusTooManyRequests, "text/plain; charset=utf-8", "rate limit exceeded\n")
	ra := rr.Header().Get("Retry-After")
	retry, err := strconv.Atoi(ra)
	if err != nil {
		t.Fatalf("Retry-After %q: %v", ra, err)
	}
	wantRefusal(t, sink.only(t), map[string]any{
		"endpoint": "inbox_batch", "ops_reason": "rate_limited", "status": 429,
		"retry_after_seconds": retry, "peer_id": fx.peerID.String(),
	})
	notLogged(t, sink, signatureValue(t, req))
}

// The batch endpoint's signature, peer-state and body refusals: the same
// wire answers as before, and a labelled log line naming no peer before
// signature verification. None of them is audited (unchanged).
func TestPostInboxBatch_RefusalLog_SignaturePeerAndBody(t *testing.T) {
	cases := []struct {
		name      string
		enabled   bool
		connected bool
		mutate    func(fx *fixture, req *http.Request) (secret string)
		status    int
		ctype     string
		body      string
		want      map[string]any
	}{
		{
			name: "unsigned", enabled: true, connected: true,
			mutate: func(_ *fixture, req *http.Request) string { req.Header.Del("Signature"); return "" },
			status: http.StatusUnauthorized, ctype: "application/json",
			body: `{"error":"httpsig: missing Signature header"}` + "\n",
			want: map[string]any{"endpoint": "inbox_batch", "ops_reason": "unsigned", "status": 401},
		},
		{
			name: "sig_malformed", enabled: true, connected: true,
			mutate: func(fx *fixture, req *http.Request) string {
				m := "HDRMARKER" + randHex(8)
				req.Header.Set("Signature", `keyId="`+fx.peerKeyID+`",`+m)
				return m
			},
			status: http.StatusBadRequest, ctype: "application/json",
			want: map[string]any{"endpoint": "inbox_batch", "ops_reason": "sig_malformed", "status": 400},
		},
		{
			name: "unknown_peer", enabled: true, connected: true,
			mutate: func(fx *fixture, req *http.Request) string {
				req.Header.Set("Signature", strings.Replace(req.Header.Get("Signature"), fx.peerKeyID, fx.peerKeyID+"-bogus", 1))
				return fx.peerKeyID
			},
			status: http.StatusUnauthorized, ctype: "application/json",
			body: `{"error":"keyId does not resolve to any known peer"}` + "\n",
			want: map[string]any{"endpoint": "inbox_batch", "ops_reason": "unknown_peer", "status": 401},
		},
		{
			name: "peer_disabled", enabled: false, connected: true,
			mutate: func(*fixture, *http.Request) string { return "" },
			status: http.StatusForbidden, ctype: "application/json",
			body: `{"error":"peer disabled or not connected"}` + "\n",
			want: map[string]any{"endpoint": "inbox_batch", "ops_reason": "peer_disabled", "status": 403},
		},
		{
			name: "peer_not_connected", enabled: true, connected: false,
			mutate: func(*fixture, *http.Request) string { return "" },
			status: http.StatusForbidden, ctype: "application/json",
			body: `{"error":"peer disabled or not connected"}` + "\n",
			want: map[string]any{"endpoint": "inbox_batch", "ops_reason": "peer_disabled", "status": 403},
		},
		{
			name: "sig_invalid", enabled: true, connected: true,
			mutate: func(_ *fixture, req *http.Request) string {
				before, _, _ := strings.Cut(req.Header.Get("Signature"), `signature="`)
				forged := strings.Repeat("A", 86) + "=="
				req.Header.Set("Signature", before+`signature="`+forged+`"`)
				return forged
			},
			status: http.StatusUnauthorized, ctype: "application/json",
			body: `{"error":"httpsig: signature does not verify"}` + "\n",
			want: map[string]any{"endpoint": "inbox_batch", "ops_reason": "sig_invalid", "status": 401},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			sink := fx.loggedHandler(tc.enabled, tc.connected, nil)
			req := fx.newSignedBatchRequest(fx.newPlaintextEnvelope())
			sigVal := signatureValue(t, req)
			secret := tc.mutate(fx, req)
			rr := httptest.NewRecorder()
			fx.handler.PostInboxBatch(rr, req)
			if tc.body != "" {
				wantWire(t, rr, tc.status, tc.ctype, tc.body)
			} else if rr.Code != tc.status || rr.Header().Get("Content-Type") != tc.ctype {
				t.Errorf("wire: %d %q %s", rr.Code, rr.Header().Get("Content-Type"), rr.Body.String())
			}
			wantRefusal(t, sink.only(t), tc.want)
			notLogged(t, sink, secret, sigVal, fx.peerID.String(), "httpsig:", "keyId")
			if n := fx.auditCount(); n != 0 {
				t.Errorf("audit records: got %d want 0", n)
			}
			if n := fx.inboxRows(t); n != 0 {
				t.Errorf("inbox rows: got %d want 0", n)
			}
		})
	}
}

// A signed batch whose body is not a batch, or holds too many envelopes.
func TestPostInboxBatch_RefusalLog_MalformedAndOversizedBatch(t *testing.T) {
	signed := func(fx *fixture, body []byte) *http.Request {
		req, err := http.NewRequest(http.MethodPost, "https://local.example/federation/inbox/batch", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Host", "local.example")
		if err := httpsig.SignAndAttach(req, body, fx.peerKeyID, fx.peerPriv); err != nil {
			t.Fatal(err)
		}
		return req
	}
	t.Run("malformed_batch", func(t *testing.T) {
		fx := newFixture(t)
		sink := fx.loggedHandler(true, true, nil)
		marker := "BODYMARKER" + randHex(8)
		// Unterminated: a syntax error, whose text names no Go type.
		body := []byte(`{"envelopes":["` + marker + `"`)
		var probe struct {
			Envelopes []json.RawMessage `json:"envelopes"`
		}
		perr := json.Unmarshal(body, &probe)
		if perr == nil {
			t.Fatal("probe body unexpectedly parses")
		}
		rr := httptest.NewRecorder()
		fx.handler.PostInboxBatch(rr, signed(fx, body))
		wantWire(t, rr, http.StatusBadRequest, "text/plain; charset=utf-8", "malformed batch body: "+perr.Error()+"\n")
		wantRefusal(t, sink.only(t), map[string]any{"endpoint": "inbox_batch", "ops_reason": "malformed_batch", "status": 400})
		notLogged(t, sink, marker)
	})
	t.Run("batch_too_large", func(t *testing.T) {
		fx := newFixture(t)
		sink := fx.loggedHandler(true, true, nil)
		raws := make([]json.RawMessage, inbox.MaxBatchSize+1)
		for i := range raws {
			raws[i] = json.RawMessage(`{}`)
		}
		body, _ := json.Marshal(map[string]any{"envelopes": raws})
		rr := httptest.NewRecorder()
		fx.handler.PostInboxBatch(rr, signed(fx, body))
		wantWire(t, rr, http.StatusBadRequest, "text/plain; charset=utf-8",
			fmt.Sprintf("batch size %d exceeds cap %d\n", inbox.MaxBatchSize+1, inbox.MaxBatchSize))
		wantRefusal(t, sink.only(t), map[string]any{
			"endpoint": "inbox_batch", "ops_reason": "batch_too_large", "status": 400, "max_envelopes": inbox.MaxBatchSize,
		})
	})
}
