// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581 (ADR 0105, accepted), milestones 3b and 4: the bounded
// stale-lifetime sweep of the remote encryption key ledger, its observation
// rows and its list state.
//
// An observation row and a list-state row each name the actor lifetime they
// were recorded under. When the actor row's lifetime changes (a peer move, a
// pin change or clear), earlier rows become invisible to every reader at
// once; this sweep removes them physically from both tables, off the hot
// path, for actors no writer has touched since. Both deletions run in the
// same statement over the same locked actor chunk, so they share one
// snapshot and one commit. It deletes nothing else: rows of the actor's
// current lifetime in either table and rows written after a statement's
// snapshot are left alone.
//
// # Switch
//
// The shared history switch (system_config
// federation.remote_actors.key_history_enabled) is read once per tick,
// under its own deadline (StatementTimeout, from the run context, covering
// the pool acquire and the read). Only the JSON value true enables the
// sweep. An absent row or any other value disables it. A failed or
// timed-out lookup skips that tick: no chunk starts, nothing is deleted and
// the cursor stays. Nothing here ever writes the switch.
//
// # Ticks, chunks and passes
//
// A tick runs at boot and then every Interval (1 h). It processes at most
// MaxChunks chunks of at most ChunkActors actors each (20 x 250). Each
// chunk is one transaction:
//
//  1. a transaction-scoped try advisory lock on one fixed key, so only
//     one chunk runs at a time across every process. A busy lock ends the
//     tick; there is no wait and no spin;
//  2. a bounded server-side statement timeout for that transaction only
//     (the client deadline ChunkBackstop backs up the whole chunk, longer
//     so the server limit fires first and the pooled connection survives;
//     the rollback of an unfinished chunk gets its own cleanup deadline);
//  3. the actor table locked first (parent before ledger, matching the
//     writer and the 00111 down);
//  4. one statement (SweepStaleKeyObservations) over the actor_uri keyset.
//
// The keyset cursor lives in memory and advances only after a confirmed
// commit. A timeout, error, busy lock or cancellation leaves it, and a
// later tick retries the same chunk; deletes are idempotent. A chunk with
// fewer actors than asked for completes the pass: the cursor wraps to the
// start for the next tick, never within the same tick. A timeout halves
// the chunk size for later chunks (down to one actor); it returns to
// ChunkActors after a pass completes without one.
//
// Logs carry counts, fixed reasons and at most a SQLSTATE or an error
// class: never an actor, a key or a raw database, driver or transport
// error text. The error itself is kept in the returned result.
package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// KeyHistorySwitchKey is the system_config key of the shared history
// switch. Only the JSON value true turns history on.
const KeyHistorySwitchKey = "federation.remote_actors.key_history_enabled"

// keyHistorySweepLock is the try advisory lock taken by every chunk:
// hashtextextended(name, space), the house form, with the issue number as
// the space.
const keyHistorySweepLock = `SELECT pg_try_advisory_xact_lock(hashtextextended('federation remote key history sweep', 1581))`

// KeyHistorySweepConfig bounds the sweep. Zero values take the defaults.
type KeyHistorySweepConfig struct {
	// Interval between ticks after the boot tick. Default 1 h.
	Interval time.Duration
	// ChunkActors is the most actors one chunk statement selects.
	// Default 250.
	ChunkActors int32
	// MaxChunks is the most chunks one tick runs. Default 20.
	MaxChunks int
	// StatementTimeout is the server-side statement_timeout of each chunk
	// transaction, and also the client deadline of the per-tick switch
	// lookup and of the cleanup rollback of an unfinished chunk.
	// Default 5 s.
	StatementTimeout time.Duration
	// ChunkBackstop is the client deadline of each chunk, longer than
	// StatementTimeout. Default 10 s.
	ChunkBackstop time.Duration
}

// DefaultKeyHistorySweepConfig returns the production bounds.
func DefaultKeyHistorySweepConfig() KeyHistorySweepConfig {
	return KeyHistorySweepConfig{
		Interval:         time.Hour,
		ChunkActors:      250,
		MaxChunks:        20,
		StatementTimeout: 5 * time.Second,
		ChunkBackstop:    10 * time.Second,
	}
}

// KeyHistorySweepOutcome is how one tick ended.
type KeyHistorySweepOutcome string

const (
	// KeyHistorySweepDisabled: the switch is absent or not JSON true.
	KeyHistorySweepDisabled KeyHistorySweepOutcome = "disabled"
	// KeyHistorySweepLookupError: the switch could not be read; the tick
	// was skipped.
	KeyHistorySweepLookupError KeyHistorySweepOutcome = "lookup_error"
	// KeyHistorySweepBusy: another process held the sweep lock before
	// this tick committed any chunk.
	KeyHistorySweepBusy KeyHistorySweepOutcome = "busy"
	// KeyHistorySweepSwept: at least one chunk committed, or the tick
	// stopped after committed chunks.
	KeyHistorySweepSwept KeyHistorySweepOutcome = "swept"
	// KeyHistorySweepChunkError: the first chunk failed (timeout,
	// cancellation, lost connection or failed commit); nothing advanced.
	KeyHistorySweepChunkError KeyHistorySweepOutcome = "chunk_error"
)

// KeyHistorySweepResult is one tick's counts. It never names an actor.
type KeyHistorySweepResult struct {
	Outcome KeyHistorySweepOutcome
	// Chunks is the number of committed chunks.
	Chunks int
	// Actors is the number of actors the committed chunks selected.
	Actors int64
	// Deleted is the number of stale observation rows deleted.
	Deleted int64
	// ListsDeleted is the number of stale list-state rows deleted; a count
	// only.
	ListsDeleted int64
	// PassComplete reports that this tick reached the end of the keyspace.
	PassComplete bool
	// Busy reports that the tick stopped at a busy lock.
	Busy bool
	// Timeouts counts chunks ended by the server statement timeout.
	Timeouts int
	// Err is the error that stopped the tick, if any.
	Err error
}

// KeyHistorySweeper is the background goroutine. Construct with
// NewKeyHistorySweeper; call Run in a goroutine; cancel the context to
// stop.
type KeyHistorySweeper struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
	cfg    KeyHistorySweepConfig

	mu sync.Mutex // serialises ticks of this process and guards the state below
	// cursor is the last actor_uri of the last committed chunk of the
	// current pass; "" starts a pass.
	cursor string
	// chunk is the current chunk size (halved after a timeout).
	chunk int32
	// passTimedOut records a timeout in the current pass.
	passTimedOut bool
}

// NewKeyHistorySweeper builds a sweeper. logger may be nil.
func NewKeyHistorySweeper(pool *pgxpool.Pool, logger *slog.Logger, cfg KeyHistorySweepConfig) *KeyHistorySweeper {
	def := DefaultKeyHistorySweepConfig()
	if cfg.Interval <= 0 {
		cfg.Interval = def.Interval
	}
	if cfg.ChunkActors <= 0 {
		cfg.ChunkActors = def.ChunkActors
	}
	if cfg.MaxChunks <= 0 {
		cfg.MaxChunks = def.MaxChunks
	}
	if cfg.StatementTimeout <= 0 {
		cfg.StatementTimeout = def.StatementTimeout
	}
	if cfg.ChunkBackstop <= cfg.StatementTimeout {
		cfg.ChunkBackstop = cfg.StatementTimeout + 5*time.Second
	}
	return &KeyHistorySweeper{pool: pool, logger: logger, cfg: cfg, chunk: cfg.ChunkActors}
}

// Run sweeps once at boot, then every Interval, until ctx is cancelled.
func (s *KeyHistorySweeper) Run(ctx context.Context) {
	s.SweepOnce(ctx)
	t := time.NewTicker(s.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.SweepOnce(ctx)
		}
	}
}

// SweepOnce runs one tick and returns its counts.
func (s *KeyHistorySweeper) SweepOnce(ctx context.Context) KeyHistorySweepResult {
	s.mu.Lock()
	defer s.mu.Unlock()

	on, err := s.enabled(ctx)
	if err != nil {
		s.warn(ctx, "switch_lookup_failed", err)
		return KeyHistorySweepResult{Outcome: KeyHistorySweepLookupError, Err: err}
	}
	if !on {
		return KeyHistorySweepResult{Outcome: KeyHistorySweepDisabled}
	}

	var res KeyHistorySweepResult
	for i := 0; i < s.cfg.MaxChunks; i++ {
		row, busy, err := s.sweepChunk(ctx, s.cursor, s.chunk)
		if busy {
			res.Busy = true
			break
		}
		if err != nil {
			res.Err = err
			if isStatementTimeout(err) {
				res.Timeouts++
				s.passTimedOut = true
				if s.chunk > 1 {
					s.chunk /= 2
				}
				s.warn(ctx, "chunk_statement_timeout", err)
			} else {
				s.warn(ctx, "chunk_failed", err)
			}
			break
		}
		// Committed: only now does the cursor move.
		res.Chunks++
		res.Actors += row.Actors
		res.Deleted += row.Deleted
		res.ListsDeleted += row.DeletedLists
		if row.Actors < int64(s.chunk) {
			// End of the keyspace: the pass is complete. The next tick
			// starts a new pass; this one does not wrap.
			res.PassComplete = true
			s.cursor = ""
			if !s.passTimedOut {
				s.chunk = s.cfg.ChunkActors
			}
			s.passTimedOut = false
			break
		}
		s.cursor = row.LastActor
	}

	switch {
	case res.Chunks > 0:
		res.Outcome = KeyHistorySweepSwept
	case res.Busy:
		res.Outcome = KeyHistorySweepBusy
	case res.Err != nil:
		res.Outcome = KeyHistorySweepChunkError
	default:
		res.Outcome = KeyHistorySweepSwept
	}
	if s.logger != nil && (res.Deleted > 0 || res.ListsDeleted > 0 || res.Timeouts > 0) {
		s.logger.LogAttrs(ctx, slog.LevelInfo, "remote.key_history_sweep.tick",
			slog.Int("chunks", res.Chunks),
			slog.Int64("actors", res.Actors),
			slog.Int64("deleted", res.Deleted),
			slog.Int64("lists_deleted", res.ListsDeleted),
			slog.Bool("pass_complete", res.PassComplete),
			slog.Int("timeouts", res.Timeouts),
		)
	}
	return res
}

// enabled reads the history switch under its own deadline. Only the JSON
// value true is on; an absent row is off; any read failure, including the
// deadline (which also covers waiting for a pool connection), is returned.
func (s *KeyHistorySweeper) enabled(ctx context.Context) (bool, error) {
	lctx, cancel := context.WithTimeout(ctx, s.cfg.StatementTimeout)
	defer cancel()
	raw, err := New(s.pool).GetKeyHistorySwitch(lctx, KeyHistorySwitchKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false, nil
	}
	b, ok := v.(bool)
	return ok && b, nil
}

// sweepChunk runs one chunk transaction. busy reports that the sweep lock
// was held elsewhere; nothing was done.
func (s *KeyHistorySweeper) sweepChunk(ctx context.Context, after string, n int32) (row SweepStaleKeyObservationsRow, busy bool, err error) {
	cctx, cancel := context.WithTimeout(ctx, s.cfg.ChunkBackstop)
	defer cancel()
	tx, err := s.pool.Begin(cctx)
	if err != nil {
		return row, false, err
	}
	// No-op after a commit; otherwise the transaction ends here. The
	// rollback must still run after the chunk's context is cancelled, so it
	// gets its own finite cleanup deadline instead.
	defer func() {
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.StatementTimeout)
		defer rcancel()
		_ = tx.Rollback(rctx)
	}()

	var got bool
	if err := tx.QueryRow(cctx, keyHistorySweepLock).Scan(&got); err != nil {
		return row, false, err
	}
	if !got {
		return row, true, nil
	}
	if _, err := tx.Exec(cctx, `SELECT set_config('statement_timeout', $1, true)`,
		fmt.Sprintf("%dms", s.cfg.StatementTimeout.Milliseconds())); err != nil {
		return row, false, err
	}
	// Parent before ledger: the actor table first.
	if _, err := tx.Exec(cctx, `LOCK TABLE federation_remote_actors IN ACCESS SHARE MODE`); err != nil {
		return row, false, err
	}
	row, err = New(s.pool).WithTx(tx).SweepStaleKeyObservations(cctx, SweepStaleKeyObservationsParams{
		AfterActor: after, ChunkActors: n,
	})
	if err != nil {
		return row, false, err
	}
	if err := tx.Commit(cctx); err != nil {
		return SweepStaleKeyObservationsRow{}, false, err
	}
	return row, false, nil
}

// isStatementTimeout reports a server statement_timeout cancellation
// (SQLSTATE 57014, query_canceled).
func isStatementTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "57014"
}

// warn logs a fixed reason with the error's SQLSTATE, or else its class.
// The raw error text is never logged: database, driver and transport
// messages can carry statement detail.
func (s *KeyHistorySweeper) warn(ctx context.Context, reason string, err error) {
	if s.logger == nil {
		return
	}
	attrs := []slog.Attr{slog.String("reason", reason)}
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr):
		attrs = append(attrs, slog.String("sqlstate", pgErr.Code))
	case errors.Is(err, context.DeadlineExceeded):
		attrs = append(attrs, slog.String("error_class", "deadline"))
	case errors.Is(err, context.Canceled):
		attrs = append(attrs, slog.String("error_class", "canceled"))
	default:
		attrs = append(attrs, slog.String("error_class", "other"))
	}
	s.logger.LogAttrs(ctx, slog.LevelWarn, "remote.key_history_sweep.error", attrs...)
}
