// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package assetsend

import (
	"context"
	"log/slog"
	"time"
)

// The provenance runner's pacing defaults (ProvenanceWorkRunner).
const (
	DefaultProvenanceWorkBurst   = 16
	DefaultProvenanceWorkIdle    = 2 * time.Second
	DefaultProvenanceWorkYield   = 250 * time.Millisecond
	DefaultProvenanceWorkBackoff = time.Second
)

// ProvenanceWorkRunner decides provenance obligations locally (#1577): a
// cancellation-aware loop around ProvenanceWork.RunOnce, started under the
// server's lifecycle, like MetadataWorkRunner. It polls.
//
//   - It tries at once on start, then decides at most Burst rows, yields
//     Yield after a full burst, and waits Idle once no row is due.
//   - The origin is read before every row; while it is not an absolute
//     http(s) URL nothing is decided (rows stay pending), retried after
//     Backoff.
//   - A failed row keeps nothing and is retried after a backoff that
//     starts at Backoff and doubles to a minute, reset by a success.
//   - It logs constant events and the decision (state and reason, both
//     closed sets, and the event id), never an error's text.
type ProvenanceWorkRunner struct {
	// Work is the processor; its BaseURL is replaced by Origin's.
	Work   ProvenanceWork
	Origin func(ctx context.Context) string
	Logger *slog.Logger

	// Zero values mean the defaults above.
	Burst   int
	Idle    time.Duration
	Yield   time.Duration
	Backoff time.Duration
}

// Run decides obligations until ctx ends.
func (r *ProvenanceWorkRunner) Run(ctx context.Context) {
	burst := orInt(r.Burst, DefaultProvenanceWorkBurst)
	idle := orDuration(r.Idle, DefaultProvenanceWorkIdle)
	yield := orDuration(r.Yield, DefaultProvenanceWorkYield)
	base := orDuration(r.Backoff, DefaultProvenanceWorkBackoff)
	backoff := base
	originOK := true
	for {
		wait := yield
		for i := 0; i < burst; i++ {
			origin := ""
			if r.Origin != nil {
				origin = r.Origin(ctx)
			}
			if !validOrigin(origin) {
				if originOK {
					r.log(ctx, slog.LevelWarn, "provenance_work.origin_unavailable")
				}
				originOK = false
				wait = base
				break
			}
			if !originOK {
				r.log(ctx, slog.LevelInfo, "provenance_work.origin_available")
				originOK = true
			}
			w := r.Work
			w.BaseURL = origin
			out, worked, err := w.RunOnce(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				r.log(ctx, slog.LevelWarn, "provenance_work.failed")
				wait = backoff
				backoff = min(backoff*2, maxMetadataWorkBackoff)
				break
			}
			backoff = base
			if !worked {
				wait = idle
				break
			}
			if r.Logger != nil {
				r.Logger.LogAttrs(ctx, slog.LevelInfo, "provenance_work.decided", slog.String("transfer_event_id", out.EventID.String()),
					slog.String("state", out.State), slog.String("reason", out.Reason))
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (r *ProvenanceWorkRunner) log(ctx context.Context, level slog.Level, event string) {
	if r.Logger != nil {
		r.Logger.LogAttrs(ctx, level, event)
	}
}
