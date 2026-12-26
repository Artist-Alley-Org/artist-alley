// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package policies

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Runner defaults.
const (
	DefaultIdle       = 5 * time.Second
	DefaultBackoff    = time.Second
	maxBackoff        = time.Minute
	DefaultSweepEvery = time.Hour
	burst             = 32
)

// Runner runs the processor under the server's lifecycle (#1791): pages
// until the ledger has no due row, then waits Idle or until Wake (the
// admin API wakes it after a policy write, so a new policy's first page
// does not wait for the next poll); a failed page backs off, doubling up to
// a minute. It also runs Sweep at start and every SweepEvery (the share
// sweeper's cadence, ADR 0111 section 2). It logs only constant events:
// "policy_work.page_failed", "policy_work.sweep_failed",
// "policy_work.origin_unavailable".
type Runner struct {
	Processor  *Processor
	Origin     func(ctx context.Context) string
	Logger     *slog.Logger
	Idle       time.Duration
	Backoff    time.Duration
	SweepEvery time.Duration

	wake chan struct{}
}

// NewRunner wires a runner with the defaults.
func NewRunner(p *Processor, origin func(ctx context.Context) string, logger *slog.Logger) *Runner {
	return &Runner{Processor: p, Origin: origin, Logger: logger, wake: make(chan struct{}, 1)}
}

// Wake asks the runner to look at the ledger now. Never blocks.
func (r *Runner) Wake() {
	if r == nil || r.wake == nil {
		return
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Runner) log(ctx context.Context, level slog.Level, event string) {
	if r.Logger != nil {
		r.Logger.LogAttrs(ctx, level, event)
	}
}

func validOrigin(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// Run processes work until ctx ends.
func (r *Runner) Run(ctx context.Context) {
	idle := r.Idle
	if idle <= 0 {
		idle = DefaultIdle
	}
	base := r.Backoff
	if base <= 0 {
		base = DefaultBackoff
	}
	every := r.SweepEvery
	if every <= 0 {
		every = DefaultSweepEvery
	}
	backoff := base
	nextSweep := time.Now()
	for {
		wait := idle
		if r.Origin != nil && !validOrigin(r.Origin(ctx)) {
			// No base URL yet (first run before setup): activities could
			// not be minted.
			r.log(ctx, slog.LevelWarn, "policy_work.origin_unavailable")
			wait = base
		} else {
			if !time.Now().Before(nextSweep) {
				if _, err := r.Processor.Sweep(ctx); err != nil && ctx.Err() == nil {
					r.log(ctx, slog.LevelWarn, "policy_work.sweep_failed")
				}
				nextSweep = time.Now().Add(every)
			}
			for i := 0; i < burst; i++ {
				worked, err := r.Processor.RunOnce(ctx)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					r.log(ctx, slog.LevelWarn, "policy_work.page_failed")
					wait = backoff
					backoff = min(backoff*2, maxBackoff)
					break
				}
				backoff = base
				if !worked {
					// A paced or due row waits no longer than its time.
					if d, ok := r.Processor.NextDue(ctx); ok && d < wait {
						wait = d
					}
					break
				}
				if i == burst-1 {
					wait = 0
				}
			}
		}
		if untilSweep := time.Until(nextSweep); untilSweep < wait {
			wait = max(untilSweep, 0)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-r.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

// Sweep checks every live policy's conditions now (ADR 0111 section 2:
// the creator's authority has no trigger, so it is checked here at the
// share sweeper's cadence and on every page) and records each suspension
// or resumption it finds, queueing a full pass of each such policy: a
// suspended policy's shares are withdrawn, a resumed one's objects granted
// again. It returns how many changes it recorded.
func (p *Processor) Sweep(ctx context.Context) (int, error) {
	rows, err := p.Pool.Query(ctx, `SELECT DISTINCT peer_id FROM federation_share_policies
		WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now()) ORDER BY peer_id`)
	if err != nil {
		return 0, fmt.Errorf("policies: sweep: %w", err)
	}
	peers, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, fmt.Errorf("policies: sweep: %w", err)
	}
	total := 0
	for _, peer := range peers {
		n, err := p.Notice(ctx, peer, nil, true)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// NextDue is how long until the earliest row that is not due yet becomes
// due (a paced page, or a policy's expiry); ok=false when there is none.
func (p *Processor) NextDue(ctx context.Context) (time.Duration, bool) {
	var ms *float64
	if err := p.Pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM min(not_before) - now()) * 1000
		FROM federation_policy_work WHERE not_before > now()`).Scan(&ms); err != nil || ms == nil {
		return 0, false
	}
	return time.Duration(*ms * float64(time.Millisecond)), true
}
