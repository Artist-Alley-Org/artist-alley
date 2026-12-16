// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package assetsend_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetsend"
)

// #1577: the runner passes over a row whose recording keeps failing, records
// the younger row behind it, and logs only closed reasons and internal ids,
// never an error's text or a payload.
func TestProvenanceWorkRunner_PassesOverAFailingRow(t *testing.T) {
	f := newFx(t)
	a := f.newAsset("public", true)
	older := f.transfer(a, f.provenanceReady(a))
	b := f.newAsset("public", true)
	younger := f.transfer(b, f.provenanceReady(b))
	f.first(older, 10)
	f.first(younger, 9)

	logs := &syncBuffer{}
	w := f.provenanceWork()
	w.Recorder = failingFor(older, f.owner)
	r := &assetsend.ProvenanceWorkRunner{Work: w, Origin: func(context.Context) string { return base },
		Logger: slog.New(slog.NewTextHandler(logs, nil)), Idle: 20 * time.Millisecond, Yield: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the younger row is recorded", 30*time.Second, func() bool { return f.work(younger).state == "recorded" })
	if w := f.work(older); w.state != "pending" || w.attempts < 1 || w.lastReason != assetsend.ProvenanceRecordFailed {
		t.Fatalf("the failing row: %+v", w)
	}
	out := logs.String()
	if !strings.Contains(out, "provenance_work.decided") || !strings.Contains(out, "transfer_event_id="+older.String()) ||
		!strings.Contains(out, "reason="+assetsend.ProvenanceRecordFailed) || !strings.Contains(out, "transfer_event_id="+younger.String()) {
		t.Fatalf("logs: %s", out)
	}
	for _, private := range []string{"the recording failed", a.hash, b.hash, "users/"} {
		if strings.Contains(out, private) {
			t.Fatalf("logs name %q: %s", private, out)
		}
	}
}
