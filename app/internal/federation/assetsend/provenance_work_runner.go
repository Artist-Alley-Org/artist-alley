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
	runProvenanceLoop(ctx, provenancePacing{burst: r.Burst, idle: r.Idle, yield: r.Yield, backoff: r.Backoff}, "provenance_work",
		r.Origin, r.Logger, func(ctx context.Context, origin string) (bool, error) {
			w := r.Work
			w.BaseURL = origin
			out, worked, err := w.RunOnce(ctx)
			if err == nil && worked && r.Logger != nil {
				r.Logger.LogAttrs(ctx, slog.LevelInfo, "provenance_work.decided", slog.String("transfer_event_id", out.EventID.String()),
					slog.String("state", out.State), slog.String("reason", out.Reason))
			}
			return worked, err
		})
}

// provenancePacing is a provenance runner's pacing; zero values mean the
// defaults above.
type provenancePacing struct {
	burst                int
	idle, yield, backoff time.Duration
}

// runProvenanceLoop is the loop of the provenance runners (the
// ProvenanceWorkRunner header): once decides one row with the origin read
// just before it; events are logged under prefix.
func runProvenanceLoop(ctx context.Context, p provenancePacing, prefix string, originOf func(context.Context) string, logger *slog.Logger,
	once func(ctx context.Context, origin string) (worked bool, err error)) {
	log := func(level slog.Level, event string) {
		if logger != nil {
			logger.LogAttrs(ctx, level, prefix+"."+event)
		}
	}
	burst := orInt(p.burst, DefaultProvenanceWorkBurst)
	idle := orDuration(p.idle, DefaultProvenanceWorkIdle)
	yield := orDuration(p.yield, DefaultProvenanceWorkYield)
	base := orDuration(p.backoff, DefaultProvenanceWorkBackoff)
	backoff := base
	originOK := true
	for {
		wait := yield
		for i := 0; i < burst; i++ {
			origin := ""
			if originOf != nil {
				origin = originOf(ctx)
			}
			if !validOrigin(origin) {
				if originOK {
					log(slog.LevelWarn, "origin_unavailable")
				}
				originOK = false
				wait = base
				break
			}
			if !originOK {
				log(slog.LevelInfo, "origin_available")
				originOK = true
			}
			worked, err := once(ctx, origin)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log(slog.LevelWarn, "failed")
				wait = backoff
				backoff = min(backoff*2, maxMetadataWorkBackoff)
				break
			}
			backoff = base
			if !worked {
				wait = idle
				break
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

// FixityWorkRunner decides fixity obligations locally (#1776): the
// provenance runner's loop (runProvenanceLoop) around FixityWork.RunOnce,
// started under the server's lifecycle, logging "fixity_work.*" events and
// each decision (the check and peer ids, state and reason, all closed or
// opaque values), never an error's text.
type FixityWorkRunner struct {
	Work   FixityWork
	Origin func(ctx context.Context) string
	Logger *slog.Logger

	Burst   int
	Idle    time.Duration
	Yield   time.Duration
	Backoff time.Duration
}

// Run decides rows until ctx ends.
func (r *FixityWorkRunner) Run(ctx context.Context) {
	runProvenanceLoop(ctx, provenancePacing{burst: r.Burst, idle: r.Idle, yield: r.Yield, backoff: r.Backoff}, "fixity_work",
		r.Origin, r.Logger, func(ctx context.Context, origin string) (bool, error) {
			w := r.Work
			w.BaseURL = origin
			out, worked, err := w.RunOnce(ctx)
			if err == nil && worked && r.Logger != nil {
				r.Logger.LogAttrs(ctx, slog.LevelInfo, "fixity_work.decided", slog.String("fixity_event_id", out.EventID.String()),
					slog.String("peer_id", out.PeerID.String()), slog.String("state", out.State), slog.String("reason", out.Reason))
			}
			return worked, err
		})
}
