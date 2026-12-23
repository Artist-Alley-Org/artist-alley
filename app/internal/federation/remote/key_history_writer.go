// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581 (ADR 0105, accepted), milestone 3b: the inline observation writer.
//
// It runs inside SetEncryptionKey's transaction, after the actor row is
// locked and the current-key decision is made, and only for an envelope
// whose inbox row carries the stored stage 10b capture. Everything it does
// (the history switch read included) happens inside one savepoint:
//
//  1. read the shared history switch; only the JSON value true goes on;
//  2. require the locked row's lifetime, pinned signing key and peer to
//     equal the capture; otherwise run no ledger statement;
//  3. delete the actor's rows of every earlier lifetime (atomic cleanup),
//     observations and list state alike (ADR 0105, milestone 4);
//  4. record the observation: a repeat moves last_observed_at forward; the
//     same version with different bytes is a conflict and changes nothing;
//     a new version is inserted, under the 64-row cap.
//
// At the cap the candidates are the retained rows plus the incoming one,
// minus the protected rows: the row of the effective current version after
// this transaction's own current-key decision, and the rows of the latest
// applied list (last_listed_at set, delisted_at NULL; none until a list
// writer exists). They are ranked delisted first, then inline-only rows
// never listed, then the rest, lowest version first within each group. If
// the incoming row ranks first it is skipped; otherwise the first-ranked
// row is deleted and the incoming row inserted. No timestamp orders
// anything. The current lifetime's list state is never touched; only list
// state of earlier lifetimes is removed, by the cleanup in step 3.
//
// Failures: any ledger error, the switch read included, is rolled back to
// the savepoint; only after that rollback is confirmed does the caller go
// on with the current-key path exactly as today (outcome rolled_back). If
// the savepoint cannot be created (savepoint_failed) or rolled back
// (rollback_failed), nothing is confirmed: the error is returned and the
// caller writes, commits and invalidates nothing. A commit is reported
// rolled back only on a genuine server rollback; every other commit error
// is unknown. Results carry fixed outcomes and classes only: never key
// bytes, raw database or transport text, or row detail.
package remote

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// keyHistoryCap is the most observations retained per actor (ADR 0105, O3).
const keyHistoryCap = 64

// LedgerOutcome is what the inline writer did with one observation.
type LedgerOutcome string

const (
	// LedgerNone: the envelope had no stored capture; nothing ran.
	LedgerNone LedgerOutcome = ""
	// LedgerDisabled: the history switch is absent or not JSON true.
	LedgerDisabled LedgerOutcome = "disabled"
	// LedgerBindingMismatch: the locked row's lifetime, pin or peer differs
	// from the capture; no ledger statement ran.
	LedgerBindingMismatch LedgerOutcome = "binding_mismatch"
	// LedgerInserted: a new observation row was inserted.
	LedgerInserted LedgerOutcome = "inserted"
	// LedgerRepeat: the same version with the same bytes was already held.
	LedgerRepeat LedgerOutcome = "repeat"
	// LedgerConflict: the same version is held with different bytes; the
	// first bytes are kept.
	LedgerConflict LedgerOutcome = "conflict"
	// LedgerSkippedAtCap: at the cap, the incoming row ranked first.
	LedgerSkippedAtCap LedgerOutcome = "skipped_at_cap"
	// LedgerRolledBack: a ledger error was rolled back to the savepoint
	// and the rollback was confirmed; the current-key path went on as today.
	LedgerRolledBack LedgerOutcome = "rolled_back"
	// LedgerSavepointFailed: the savepoint could not be created. No ledger
	// statement ran and nothing is confirmed about the transaction; the
	// error is returned and nothing is written or committed.
	LedgerSavepointFailed LedgerOutcome = "savepoint_failed"
	// LedgerRollbackFailed: a ledger error happened and the rollback to the
	// savepoint failed, so the rollback is unconfirmed; the error is
	// returned and nothing is written or committed.
	LedgerRollbackFailed LedgerOutcome = "rollback_failed"
)

// LedgerCommit is the confirmed state of the transaction's commit.
type LedgerCommit string

const (
	// CommitNotAttempted: the transaction ended without a commit.
	CommitNotAttempted LedgerCommit = ""
	// CommitConfirmed: the commit succeeded.
	CommitConfirmed LedgerCommit = "committed"
	// CommitRolledBack: the server rolled the transaction back: pgx's
	// rollback result for an aborted transaction, an integrity rejection
	// (SQLSTATE class 23, as from a deferred constraint) or a transaction
	// rollback (class 40 except 40003). Nothing was persisted.
	CommitRolledBack LedgerCommit = "rolled_back"
	// CommitUnknown: any other commit error: a lost connection, a
	// cancellation, 40003 (statement completion unknown) or any other
	// server error. Nothing about what was persisted is claimed.
	CommitUnknown LedgerCommit = "unknown"
)

// LedgerResult reports the inline writer's part of one SetEncryptionKey
// call. It never carries key bytes or raw error text.
type LedgerResult struct {
	Outcome LedgerOutcome
	// Ran reports that the switch was on and the binding matched, so the
	// ledger statements ran and their savepoint was released.
	Ran bool
	// Cleaned counts observation rows of earlier lifetimes deleted for this
	// actor.
	Cleaned int64
	// CleanedLists counts list-state rows of earlier lifetimes deleted for
	// this actor; a count only.
	CleanedLists int64
	// Pruned reports that the cap deleted one retained row.
	Pruned bool
	// Commit is the transaction's commit state.
	Commit LedgerCommit
	// ErrorClass is a SQLSTATE or a fixed class for a ledger or savepoint
	// error ("" otherwise).
	ErrorClass string
	// CommitErrorClass is a SQLSTATE or a fixed class for a failed commit
	// ("" otherwise).
	CommitErrorClass string
}

// failure returns a fixed reason and class when the call failed in the
// ledger's own steps or at a commit that carried them, or "" when the
// returned error (if any) comes from the current-key path as before. The
// caller logs these in place of the error text.
func (l LedgerResult) failure() (reason, class string) {
	switch {
	case l.Outcome == LedgerSavepointFailed:
		return "key_history_savepoint_failed", l.ErrorClass
	case l.Outcome == LedgerRollbackFailed:
		return "key_history_rollback_failed", l.ErrorClass
	case l.Commit == CommitRolledBack:
		return "commit_rolled_back", l.CommitErrorClass
	case l.Commit == CommitUnknown:
		return "commit_unknown", l.CommitErrorClass
	}
	return "", ""
}

// classifyCommit maps a commit error to its state. Only a genuine server
// rollback counts as rolled back; a received PostgreSQL error is not by
// itself proof of one, and neither is the connection state.
func classifyCommit(err error) LedgerCommit {
	if err == nil {
		return CommitConfirmed
	}
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		return CommitRolledBack
	}
	if code, ok := sqlState(err); ok {
		switch {
		case code[:2] == "23":
			// Integrity rejection at commit (deferred constraint): the
			// transaction is aborted before its commit record.
			return CommitRolledBack
		case code[:2] == "40" && code != "40003":
			// Transaction rollback (serialization failure, deadlock);
			// 40003 is statement completion unknown.
			return CommitRolledBack
		}
	}
	return CommitUnknown
}

// sqlState returns the SQLSTATE of a PostgreSQL error when it is well
// formed (five upper-case letters or digits).
func sqlState(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || len(pgErr.Code) != 5 {
		return "", false
	}
	for _, c := range pgErr.Code {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return "", false
		}
	}
	return pgErr.Code, true
}

// ledgerErrorClass is the SQLSTATE of a PostgreSQL error, or a fixed class.
// It never carries error text.
func ledgerErrorClass(err error) string {
	var netErr net.Error
	if code, ok := sqlState(err); ok {
		return code
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &netErr), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "transport"
	default:
		return "other"
	}
}

// historyEnabled reports whether a raw switch value is the JSON value true.
func historyEnabled(raw []byte) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

// recordObservation runs the ledger part inside a savepoint of tx. effective
// is the current version after this transaction's own current-key decision.
// A nil error means the ledger work was released or its rollback to the
// savepoint was confirmed, so the caller may go on. A non-nil error
// (outcome savepoint_failed or rollback_failed) wraps the underlying
// errors; the transaction must not be used further.
func recordObservation(ctx context.Context, tx pgx.Tx, actorURI string, key []byte, version, effective int32,
	locked LockRemoteActorEncryptionKeyRow, obs *inbox.VerifiedKeySnapshot) (LedgerResult, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return LedgerResult{Outcome: LedgerSavepointFailed, ErrorClass: ledgerErrorClass(err)},
			fmt.Errorf("remote: key history: savepoint: %w", err)
	}
	res, werr := ledgerWork(ctx, sp, actorURI, key, version, effective, locked, obs)
	if werr == nil {
		werr = sp.Commit(ctx) // releases the savepoint
	}
	if werr == nil {
		return res, nil
	}
	if rerr := sp.Rollback(ctx); rerr != nil {
		return LedgerResult{Outcome: LedgerRollbackFailed, ErrorClass: ledgerErrorClass(werr)},
			fmt.Errorf("remote: key history: savepoint rollback failed: %w", errors.Join(werr, rerr))
	}
	return LedgerResult{Outcome: LedgerRolledBack, ErrorClass: ledgerErrorClass(werr)}, nil
}

// ledgerWork is the ledger part proper; every statement runs on sp.
func ledgerWork(ctx context.Context, sp pgx.Tx, actorURI string, key []byte, version, effective int32,
	locked LockRemoteActorEncryptionKeyRow, obs *inbox.VerifiedKeySnapshot) (LedgerResult, error) {
	q := New(sp)
	raw, err := q.GetKeyHistorySwitch(ctx, KeyHistorySwitchKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return LedgerResult{Outcome: LedgerDisabled}, nil
	}
	if err != nil {
		return LedgerResult{}, err
	}
	if !historyEnabled(raw) {
		return LedgerResult{Outcome: LedgerDisabled}, nil
	}
	if !bindingMatches(locked, obs) {
		return LedgerResult{Outcome: LedgerBindingMismatch}, nil
	}

	res := LedgerResult{Ran: true}
	lifetime := locked.KeyLifetime
	if res.Cleaned, err = q.DeleteEarlierLifetimeKeyObservations(ctx, DeleteEarlierLifetimeKeyObservationsParams{
		ActorUri: actorURI, KeyLifetime: lifetime,
	}); err != nil {
		return LedgerResult{}, err
	}
	if res.CleanedLists, err = q.DeleteEarlierLifetimeKeyLists(ctx, DeleteEarlierLifetimeKeyListsParams{
		ActorUri: actorURI, KeyLifetime: lifetime,
	}); err != nil {
		return LedgerResult{}, err
	}
	rows, err := q.ListLifetimeKeyObservations(ctx, ListLifetimeKeyObservationsParams{ActorUri: actorURI, KeyLifetime: lifetime})
	if err != nil {
		return LedgerResult{}, err
	}
	observedAt := pgtype.Timestamptz{Time: obs.ReceivedAt, Valid: true}
	for _, r := range rows {
		if r.Version != version {
			continue
		}
		if subtle.ConstantTimeCompare(r.PublicKey, key) != 1 {
			res.Outcome = LedgerConflict
			return res, nil
		}
		if _, err := q.TouchKeyObservation(ctx, TouchKeyObservationParams{
			ObservedAt: observedAt, ActorUri: actorURI, KeyLifetime: lifetime, Version: version,
		}); err != nil {
			return LedgerResult{}, err
		}
		res.Outcome = LedgerRepeat
		return res, nil
	}
	if len(rows) >= keyHistoryCap {
		victim, skip := pruneCandidate(rows, version, effective)
		if skip {
			res.Outcome = LedgerSkippedAtCap
			return res, nil
		}
		if _, err := q.DeleteKeyObservation(ctx, DeleteKeyObservationParams{
			ActorUri: actorURI, KeyLifetime: lifetime, Version: victim,
		}); err != nil {
			return LedgerResult{}, err
		}
		res.Pruned = true
	}
	if err := q.InsertInlineKeyObservation(ctx, InsertInlineKeyObservationParams{
		ActorUri: actorURI, KeyLifetime: lifetime, PeerID: pgtype.UUID{Bytes: obs.PeerID, Valid: true},
		Version: version, PublicKey: bytes.Clone(key), ObservedAt: observedAt,
	}); err != nil {
		return LedgerResult{}, err
	}
	res.Outcome = LedgerInserted
	return res, nil
}

// bindingMatches requires the locked row's lifetime, pinned signing key and
// peer to equal the envelope's stored capture.
func bindingMatches(locked LockRemoteActorEncryptionKeyRow, obs *inbox.VerifiedKeySnapshot) bool {
	return locked.KeyLifetime == obs.Lifetime &&
		len(locked.SigningPublicKey) == len(obs.SigningKey) &&
		subtle.ConstantTimeCompare(locked.SigningPublicKey, obs.SigningKey) == 1 &&
		locked.PeerID.Valid && locked.PeerID.Bytes == obs.PeerID
}

// pruneCandidate ranks the cap's candidates: the retained rows plus the
// incoming version, minus the protected ones (the effective current version
// and the rows of the latest applied list). It returns the version to
// delete, or skip when the incoming row ranks first (or, defensively, when
// no retained row is a candidate).
func pruneCandidate(rows []ListLifetimeKeyObservationsRow, incoming, effective int32) (victim int32, skip bool) {
	type cand struct {
		group    int
		version  int32
		incoming bool
	}
	var cs []cand
	for _, r := range rows {
		listed := r.LastListedAt.Valid && !r.DelistedAt.Valid
		if r.Version == effective || listed {
			continue // protected
		}
		g := 2
		switch {
		case r.DelistedAt.Valid:
			g = 0
		case r.FirstSource == "inline" && !r.LastListedAt.Valid:
			g = 1
		}
		cs = append(cs, cand{group: g, version: r.Version})
	}
	if incoming != effective {
		// An inline observation is inline-only and never listed.
		cs = append(cs, cand{group: 1, version: incoming, incoming: true})
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].group != cs[j].group {
			return cs[i].group < cs[j].group
		}
		return cs[i].version < cs[j].version
	})
	if len(cs) == 0 || cs[0].incoming {
		return 0, true
	}
	return cs[0].version, false
}
