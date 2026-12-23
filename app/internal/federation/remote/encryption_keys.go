// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Phase 1.22.I-c — remote-actor encryption-key cache + helpers.
//
// The federation_remote_actors table grew three nullable columns
// in migration 00001 holding the X25519 public key a remote actor
// advertises in their envelope's aa:encryptionPublicKey block.
// This file is the in-process surface for reading + writing that
// data: a small Handler with an LRU cache layered over the sqlc
// queries.
//
// # Responsibilities
//
//   - Cache hit on the read hot-path (I-e outbox encryption).
//   - Distinguish "actor doesn't exist" (ErrNoActor) from "actor
//     exists but advertised no key" (ErrNoEncryptionKey) so the
//     sender-refusal flow (I-g) can fire the right reason.
//   - Detect "this inbound key is actually new" vs "this inbound
//     key is a refresh" so the audit event (I-c-3 wiring)
//     doesn't fire on every single envelope from a stable peer.
//
// # Not in this commit
//
//   - The outbox does not yet emit aa:encryptionPublicKey in
//     env.Extra (I-c-3).
//   - The inbox dispatcher does not yet call SetEncryptionKey
//     (I-c-3).
//   - The sender refusal flow does not yet consult this surface
//     (I-g).

package remote

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// cacheDomainRemoteEncryptionKey is the cache.Registry domain
// for the per-actor encryption-key LRU. Cross-process NOTIFY
// broadcasts arrive on this channel so federated replicas drop
// their copy in lockstep when one of them writes.
const cacheDomainRemoteEncryptionKey = "remote_actor.encryption_key.x25519"

// encryptionKeyCacheSize bounds the LRU. 5,000 actors is well
// above what a typical pre-MVP instance sees; the cap exists so
// a pathological inbound storm (every-activity-from-a-new-actor)
// can't grow memory unboundedly. Eviction just means the next
// read for the evicted actor refetches from Postgres + repopulates.
const encryptionKeyCacheSize = 5_000

// RemoteEncryptionKey is the cached snapshot of an actor's
// advertised X25519 public key. Held by-value in the LRU; the
// 32-byte key array means zero allocs on Get.
//
// All fields are pre-validated at write time (migration 00001's
// atomic CHECK + Handler.SetEncryptionKey's 32-byte assertion),
// so consumers (I-e outbox encryption) can treat them as canonical.
type RemoteEncryptionKey struct {
	Key       [32]byte
	Version   int32
	UpdatedAt time.Time
}

// Sentinel errors callers may distinguish on. The two no-key
// states are different — "actor doesn't exist" means we never
// federated with them, "no encryption key" means the peer is on
// a pre-I-c build (or hasn't generated keys yet) — and the
// sender refusal flow (I-g) fires different reasons accordingly.
var (
	// ErrNoActor — the actor URI has no row in federation_remote_actors.
	ErrNoActor = errors.New("remote: actor not known locally")

	// ErrNoEncryptionKey — the actor row exists but the
	// encryption_public_key column is NULL (peer is pre-I-c, or
	// hasn't shipped a key yet).
	ErrNoEncryptionKey = errors.New("remote: actor has no advertised encryption key")

	// ErrEncryptionKeyMalformed — the inbound key isn't 32 bytes.
	// The migration's CHECK constraint would reject this at the
	// DB boundary too; we surface it as a typed error here so the
	// inbox dispatcher can log it as "malformed inbound key"
	// rather than as a generic write failure.
	ErrEncryptionKeyMalformed = errors.New("remote: encryption public key must be exactly 32 bytes")

	// ErrEncryptionKeyVersionConflict: the inbound key carries the
	// version already stored for this actor but different bytes.
	// The stored pair is kept. The message is fixed and never
	// includes key bytes, so callers can log it as is.
	ErrEncryptionKeyVersionConflict = errors.New("remote: encryption public key differs from the stored key at the same version")
)

// Handler owns the read + write surface for remote-actor
// encryption-key state. Boot constructs one + wires it into the
// inbox dispatcher's RemoteActorUpserter (1.22.I-c-3) so every
// inbound activity with an aa:encryptionPublicKey block lands
// here, and into the outbox dispatcher's recipient lookup
// (1.22.I-e) so envelope encryption can resolve the recipient's
// key.
//
// Construct via NewHandler. cacheReg may be nil for tests; the
// Handler degrades to a "cache always misses" mode that still
// works against the DB.
type Handler struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
	q      *Queries

	encryptionKeys *cache.Cache[RemoteEncryptionKey]

	// wrapTx, when set, wraps SetEncryptionKey's transaction. It is a test
	// seam for deterministic fault injection and is nil in production.
	wrapTx func(pgx.Tx) pgx.Tx
}

// NewHandler wires the package.
func NewHandler(pool *pgxpool.Pool, logger *slog.Logger, cacheReg *cache.Registry) *Handler {
	h := &Handler{pool: pool, logger: logger, q: New(pool)}
	if cacheReg != nil {
		h.encryptionKeys = cache.Register[RemoteEncryptionKey](
			cacheReg, cacheDomainRemoteEncryptionKey, encryptionKeyCacheSize,
		)
	}
	return h
}

// GetEncryptionKey returns the actor's current X25519 public key.
// Cache hit path: zero DB calls. Cache miss path: one query (warm
// case) or two (cold case where we need to distinguish missing
// actor from missing key).
//
// Returns:
//
//   - (key, nil) when the actor has an advertised key
//   - (zero, ErrNoEncryptionKey) when the actor is known but has
//     no key (pre-I-c peer)
//   - (zero, ErrNoActor) when the actor URI isn't in the local
//     table at all
//   - (zero, err) on any other DB failure
//
// Neither no-key state is cached — the next inbound activity
// from this actor may populate the column, and a sentinel cache
// entry would mask the update. The atomic CHECK + the Set path's
// Invalidate together make positive entries safe to cache.
func (h *Handler) GetEncryptionKey(ctx context.Context, actorURI string) (RemoteEncryptionKey, error) {
	if h.encryptionKeys != nil {
		if v, ok := h.encryptionKeys.Get(actorURI); ok {
			return v, nil
		}
	}

	row, err := h.q.GetRemoteActorEncryptionKey(ctx, actorURI)
	if err == nil {
		// The query filters WHERE encryption_public_key IS NOT
		// NULL, so the returned bytes + version pointer are
		// guaranteed non-NULL — but the generated types still
		// expose them as nullable. Pin shape at the boundary.
		if len(row.EncryptionPublicKey) != 32 || row.EncryptionPublicKeyVersion == nil {
			return RemoteEncryptionKey{}, ErrEncryptionKeyMalformed
		}
		var out RemoteEncryptionKey
		copy(out.Key[:], row.EncryptionPublicKey)
		out.Version = *row.EncryptionPublicKeyVersion
		if row.EncryptionPublicKeyUpdatedAt.Valid {
			out.UpdatedAt = row.EncryptionPublicKeyUpdatedAt.Time
		}
		if h.encryptionKeys != nil {
			h.encryptionKeys.Add(actorURI, out)
		}
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return RemoteEncryptionKey{}, err
	}

	// pgx.ErrNoRows on the key query could mean either "no actor"
	// or "actor exists but key is NULL". Disambiguate with a
	// follow-up. This second query only runs on the cold-miss
	// no-key path — the steady-state cache hit + warm-miss
	// fast-path both bypass it.
	if _, gErr := h.q.GetRemoteActor(ctx, actorURI); gErr != nil {
		if errors.Is(gErr, pgx.ErrNoRows) {
			return RemoteEncryptionKey{}, ErrNoActor
		}
		return RemoteEncryptionKey{}, gErr
	}
	return RemoteEncryptionKey{}, ErrNoEncryptionKey
}

// SetEncryptionKey records a fresh inbound key on an existing
// remote-actor row. The actor row must already exist — boot
// wires this Handler downstream of UpsertRemoteActor so the
// inbox dispatcher does the display-info upsert (which creates
// the row) before this runs.
//
// The stored version only moves forward (#1581). Inline
// advertisements can arrive out of order, so the write decision is
// made from the actor row itself, read under a row lock in the same
// transaction as the write, never from the LRU. Concurrent writers
// for one actor therefore decide one after another, each against the
// latest committed version.
//
// Returns:
//
//   - changed=true       on a first-time set or a higher version.
//     The row is written and prevVersion is the
//     version it replaced (0 on a first-time set).
//     Caller emits federation.remote_actor.key_updated.
//   - changed=false      when the inbound (key, version) match the
//     stored pair exactly: refresh-only. The DB
//     row's updated_at still moves forward per the
//     column's docs.
//   - changed=false      when the inbound version is lower than the
//     stored one (a late delivery). Nothing is
//     written; prevVersion is the stored version.
//   - ErrEncryptionKeyVersionConflict when the inbound version equals
//     the stored one but the bytes differ. Nothing
//     is written; prevVersion is the stored version.
//   - ErrEncryptionKeyMalformed when len(key) != 32 or version < 1 at
//     the in-process boundary, before reaching the DB.
//   - ErrNoActor         when no row matched actor_uri (UpsertRemoteActor
//     wasn't called).
//
// After a successful commit the cache entry is Invalidated (broadcast
// across peers) so the next read picks up the fresh value; only the
// branches that run the current-key statement invalidate, as before.
//
// obs is the envelope's stored stage 10b capture, or nil. With a capture
// the inline observation writer (#1581, ADR 0105 proposed; see
// key_history_writer.go) runs inside a savepoint of this transaction,
// after the current-key decision and before the current-key write, and
// reports in ledger. It never changes the current-key decision, the return
// values above or the cache. The lower-version and conflict branches
// commit only when the ledger ran; otherwise they end before commit, as
// before. If the ledger's savepoint cannot be created or rolled back, the
// error is returned (ledger.Outcome savepoint_failed or rollback_failed)
// and nothing is written, committed or invalidated. ledger.Commit makes
// the commit outcome explicit, including an unknown one; a failed commit
// returns the underlying error (joined with ErrEncryptionKeyVersionConflict
// when the current key was refused) and invalidates nothing.
func (h *Handler) SetEncryptionKey(ctx context.Context, actorURI string, key []byte, version int32, obs *inbox.VerifiedKeySnapshot) (changed bool, prevVersion int32, ledger LedgerResult, err error) {
	if len(key) != 32 {
		return false, 0, ledger, ErrEncryptionKeyMalformed
	}
	if version < 1 {
		return false, 0, ledger, ErrEncryptionKeyMalformed
	}

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return false, 0, ledger, err
	}
	if h.wrapTx != nil {
		tx = h.wrapTx(tx)
	}
	// No-op once the transaction has committed.
	defer func() { _ = tx.Rollback(ctx) }()
	q := h.q.WithTx(tx)

	stored, err := q.LockRemoteActorEncryptionKey(ctx, actorURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, ledger, ErrNoActor
	}
	if err != nil {
		return false, 0, ledger, err
	}

	// The current-key decision, exactly as before: write (first set,
	// higher version or same-pair refresh), drop a lower version, or
	// refuse a same-version conflict. effective is the current version
	// after this decision.
	var refusal error
	write := true
	effective := version
	// NULL key columns mean a first-time set, which is a change.
	hadPrev := stored.EncryptionPublicKey != nil
	if hadPrev {
		// The atomic CHECK keeps the stored pair well formed; pin
		// the shape at the boundary as GetEncryptionKey does.
		if len(stored.EncryptionPublicKey) != 32 || stored.EncryptionPublicKeyVersion == nil {
			return false, 0, ledger, ErrEncryptionKeyMalformed
		}
		prevVersion = *stored.EncryptionPublicKeyVersion
		switch {
		case version < prevVersion:
			write, effective = false, prevVersion
		case version == prevVersion &&
			// Constant-time on the 32-byte key bytes (no information
			// leak via timing on which byte differed).
			subtle.ConstantTimeCompare(stored.EncryptionPublicKey, key) != 1:
			write, effective, refusal = false, prevVersion, ErrEncryptionKeyVersionConflict
		}
	}

	if obs != nil {
		if ledger, err = recordObservation(ctx, tx, actorURI, key, version, effective, stored, obs); err != nil {
			// The savepoint could not be created or rolled back: write,
			// commit and invalidate nothing; the deferred rollback ends
			// the transaction (on a dead connection pgx closes it).
			return false, 0, ledger, err
		}
	}

	if !write {
		if !ledger.Ran {
			// As before: nothing to write, the transaction ends here.
			return false, prevVersion, ledger, refusal
		}
		// Only the ledger wrote: commit it.
		cerr := tx.Commit(ctx)
		ledger.Commit = classifyCommit(cerr)
		if cerr != nil {
			ledger.CommitErrorClass = ledgerErrorClass(cerr)
			if refusal != nil {
				// Keep the refused current key distinguishable from the
				// failed commit of the ledger's work.
				return false, 0, ledger, errors.Join(refusal, cerr)
			}
			return false, 0, ledger, cerr
		}
		return false, prevVersion, ledger, refusal
	}

	rowCount, err := q.SetRemoteActorEncryptionKey(ctx, SetRemoteActorEncryptionKeyParams{
		ActorUri:                   actorURI,
		EncryptionPublicKey:        key,
		EncryptionPublicKeyVersion: &version,
	})
	if err != nil {
		return false, 0, ledger, err
	}
	if rowCount == 0 {
		return false, 0, ledger, ErrNoActor
	}
	cerr := tx.Commit(ctx)
	if obs != nil {
		ledger.Commit = classifyCommit(cerr)
		if cerr != nil {
			ledger.CommitErrorClass = ledgerErrorClass(cerr)
		}
	}
	if cerr != nil {
		// Rolled back or unknown: invalidate nothing.
		return false, 0, ledger, cerr
	}

	if h.encryptionKeys != nil {
		// Invalidate broadcasts across peers; the next read on any
		// node sees the fresh value. We don't pre-populate the cache
		// with the new value here because the read after a write is
		// rare, and invalidating only after the commit means no
		// reader can cache a value that was rolled back.
		_ = h.encryptionKeys.Invalidate(ctx, actorURI)
	}

	if hadPrev && version == prevVersion {
		return false, prevVersion, ledger, nil
	}
	return true, prevVersion, ledger, nil
}

// CountMissingEncryptionKey returns the number of remote-actor
// rows still on NULL encryption_public_key. Operator-facing
// observability for the admin federation surface; backed by the
// partial index so it's cheap regardless of total actor count.
func (h *Handler) CountMissingEncryptionKey(ctx context.Context) (int64, error) {
	return h.q.CountRemoteActorsMissingEncryptionKey(ctx)
}
