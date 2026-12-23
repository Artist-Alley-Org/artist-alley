// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581 (ADR 0105, accepted), milestone 4 S2: the document list writer.
//
// ApplyKeyList applies one authenticated aa:encryptionPublicKeys list (an
// actor document fetched at first contact, parsed by
// federation.ParseEncryptionPublicKeys, its signing key equal to the
// effective pin under O6a) to the observation ledger. Nothing calls it in
// production yet: the resolver capture and the inbox application are later
// slices. It runs in its own READ COMMITTED transaction:
//
//  1. lock the actor row (LockRemoteActorEncryptionKey), which serialises
//     it with every other list and observation writer of the actor;
//  2. read the shared history switch; only the JSON value true goes on;
//  3. require the locked row's lifetime, pinned signing key and peer to
//     equal the capture the list was verified under;
//  4. record the list token (ApplyKeyListState): 0 rows means a list with a
//     token at or above this one was applied already, so the list is stale
//     and the transaction is rolled back with nothing changed, earlier
//     lifetimes included;
//  5. delete the actor's observations and list state of every earlier
//     lifetime (atomic cleanup);
//  6. if any listed version is held with other bytes, roll everything back
//     (token, cleanup and all) and report a conflict;
//  7. otherwise apply the list transitions: re-list held versions, mark the
//     first omission of previously listed versions, and insert new versions
//     as actor_document rows under the 64-row cap; then commit.
//
// At the cap the protected rows are the locked row's current version and
// every version of this list; the others are ranked as the inline writer
// ranks them: delisted, then inline-only rows never listed, then the rest,
// lowest version first. The list's receipt time is metadata: it is written
// as given even when it is earlier than a previous list's, and it never
// orders anything.
//
// The current key, its version, the cache, the inline writer, the switch
// and token allocation are not touched. Failures: a disabled switch, an
// unknown actor, a binding mismatch, a stale token or a conflict end the
// transaction without a commit and report a fixed outcome. A failed
// statement (the switch read included) or a cancellation reports failed
// with a fixed class and returns the error; nothing is committed. A failed
// commit is classified as the inline writer's: rolled back only on a
// genuine server rollback, otherwise unknown. Results carry counts, fixed
// outcomes and classes only: never key bytes or raw error text.
package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// ErrKeyListInvalid: the application was refused before any statement ran
// because its input does not have the shape the parser and the capture
// guarantee.
var ErrKeyListInvalid = errors.New("remote: invalid key list application")

// errKeyListNoCandidate cannot happen (at most 33 rows are protected under
// a cap of 64); it rolls the transaction back rather than exceed the cap.
var errKeyListNoCandidate = errors.New("remote: key list cap has no prune candidate")

// KeyListApplication is one authenticated document list to apply.
type KeyListApplication struct {
	// ActorURI is the actor whose document carried the list.
	ActorURI string
	// Capture is the pin the list's document matched: SigningKey is that
	// pin, Lifetime the lifetime read with it, PeerID the peer that served
	// the document. ReceivedAt is the list's local receipt time.
	Capture inbox.VerifiedKeySnapshot
	// Token is the list token allocated for this list (AllocateKeyListToken).
	Token int64
	// Entries is the parsed list, current first, versions strictly
	// decreasing (federation.ParseEncryptionPublicKeys).
	Entries []federation.EncryptionPublicKeyEntry
}

// KeyListOutcome is what ApplyKeyList did with one list.
type KeyListOutcome string

const (
	// KeyListInvalid: the input was refused; no statement ran.
	KeyListInvalid KeyListOutcome = "invalid"
	// KeyListNoActor: the actor row does not exist.
	KeyListNoActor KeyListOutcome = "no_actor"
	// KeyListDisabled: the history switch is absent or not JSON true.
	KeyListDisabled KeyListOutcome = "disabled"
	// KeyListBindingMismatch: the locked row's lifetime, pin or peer differs
	// from the capture; no ledger statement ran.
	KeyListBindingMismatch KeyListOutcome = "binding_mismatch"
	// KeyListStale: a list with a token at or above this one was applied
	// for this lifetime; nothing changed.
	KeyListStale KeyListOutcome = "stale"
	// KeyListConflict: a listed version is held with other bytes; the whole
	// application was rolled back and nothing changed. The caller audits it
	// with a fixed reason and no key bytes.
	KeyListConflict KeyListOutcome = "conflict"
	// KeyListApplied: the transitions ran; Commit says whether they were
	// persisted.
	KeyListApplied KeyListOutcome = "applied"
	// KeyListFailed: a statement failed or the context ended before the
	// commit; nothing was committed.
	KeyListFailed KeyListOutcome = "failed"
)

// KeyListResult reports one ApplyKeyList call. It never carries key bytes
// or raw error text. The counts describe the transaction's statements and
// were persisted only when Commit is CommitConfirmed.
type KeyListResult struct {
	Outcome KeyListOutcome
	// Inserted counts new actor_document rows.
	Inserted int
	// Relisted counts held versions listed again.
	Relisted int
	// Delisted counts rows marked delisted by this list's omission.
	Delisted int64
	// Pruned counts rows the cap deleted.
	Pruned int
	// Cleaned and CleanedLists count observation and list-state rows of
	// earlier lifetimes deleted for this actor.
	Cleaned      int64
	CleanedLists int64
	// Commit is the transaction's commit state.
	Commit LedgerCommit
	// ErrorClass is a SQLSTATE or a fixed class for a failed statement
	// ("" otherwise).
	ErrorClass string
	// CommitErrorClass is a SQLSTATE or a fixed class for a failed commit
	// ("" otherwise).
	CommitErrorClass string
	// ConflictVersion is the first listed version held with other bytes
	// when Outcome is KeyListConflict (0 otherwise), for the caller's
	// fixed-reason audit.
	ConflictVersion int32
}

// validKeyListApplication checks the shape the parser and the capture
// promise, so a caller's mistake never reaches the ledger.
func validKeyListApplication(l KeyListApplication) bool {
	return l.Token >= 1 && validKeyListCapture(l)
}

// validKeyListCapture is validKeyListApplication without the token: the
// shape every captured list has, whether or not it may be recorded (a
// list captured with the history switch off has token 0 and serves only
// first-contact key adoption, key_document_adoption.go).
func validKeyListCapture(l KeyListApplication) bool {
	c := l.Capture
	if l.ActorURI == "" || l.Token < 0 || len(c.SigningKey) != ed25519.PublicKeySize || c.Lifetime < 1 || c.ReceivedAt.IsZero() {
		return false
	}
	if len(l.Entries) == 0 || len(l.Entries) > federation.MaxEncryptionPublicKeys {
		return false
	}
	for i, e := range l.Entries {
		if len(e.PublicKey) != federation.NaClBoxKeyLen || e.Version < 1 || (i > 0 && e.Version >= l.Entries[i-1].Version) {
			return false
		}
	}
	return true
}

// ApplyKeyList applies one document list (see the file comment). It
// returns an error, with a fixed outcome and class in the result, when the
// input is invalid, a statement fails, the context ends or the commit
// fails; the fixed outcomes disabled, no_actor, binding_mismatch, stale
// and conflict are not errors.
func (h *Handler) ApplyKeyList(ctx context.Context, l KeyListApplication) (res KeyListResult, err error) {
	if !validKeyListApplication(l) {
		return KeyListResult{Outcome: KeyListInvalid}, ErrKeyListInvalid
	}
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return KeyListResult{Outcome: KeyListFailed, ErrorClass: ledgerErrorClass(err)}, err
	}
	if h.wrapTx != nil {
		tx = h.wrapTx(tx)
	}
	// Ends every path that does not commit; a no-op after a commit.
	defer func() { _ = tx.Rollback(ctx) }()

	res, err = applyKeyList(ctx, New(tx), l)
	if err != nil {
		return KeyListResult{Outcome: KeyListFailed, ErrorClass: ledgerErrorClass(err)}, err
	}
	if res.Outcome != KeyListApplied {
		return res, nil
	}
	cerr := tx.Commit(ctx)
	res.Commit = classifyCommit(cerr)
	if cerr != nil {
		res.CommitErrorClass = ledgerErrorClass(cerr)
		return res, cerr
	}
	return res, nil
}

// applyKeyList runs steps 1 to 7 on q, inside the caller's transaction. A
// non-applied outcome is returned without an error; the caller then ends
// the transaction without a commit.
func applyKeyList(ctx context.Context, q *Queries, l KeyListApplication) (KeyListResult, error) {
	locked, err := q.LockRemoteActorEncryptionKey(ctx, l.ActorURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return KeyListResult{Outcome: KeyListNoActor}, nil
	}
	if err != nil {
		return KeyListResult{}, err
	}
	raw, err := q.GetKeyHistorySwitch(ctx, KeyHistorySwitchKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return KeyListResult{Outcome: KeyListDisabled}, nil
	}
	if err != nil {
		return KeyListResult{}, err
	}
	if !historyEnabled(raw) {
		return KeyListResult{Outcome: KeyListDisabled}, nil
	}
	if !bindingMatches(locked, &l.Capture) {
		return KeyListResult{Outcome: KeyListBindingMismatch}, nil
	}

	lifetime := locked.KeyLifetime
	peer := pgtype.UUID{Bytes: l.Capture.PeerID, Valid: true}
	at := pgtype.Timestamptz{Time: l.Capture.ReceivedAt, Valid: true}
	advanced, err := q.ApplyKeyListState(ctx, ApplyKeyListStateParams{
		ActorUri: l.ActorURI, KeyLifetime: lifetime, PeerID: peer, ListToken: l.Token, ReceivedAt: at,
	})
	if err != nil {
		return KeyListResult{}, err
	}
	if advanced == 0 {
		return KeyListResult{Outcome: KeyListStale}, nil
	}

	res := KeyListResult{Outcome: KeyListApplied}
	if res.Cleaned, err = q.DeleteEarlierLifetimeKeyObservations(ctx, DeleteEarlierLifetimeKeyObservationsParams{
		ActorUri: l.ActorURI, KeyLifetime: lifetime,
	}); err != nil {
		return KeyListResult{}, err
	}
	if res.CleanedLists, err = q.DeleteEarlierLifetimeKeyLists(ctx, DeleteEarlierLifetimeKeyListsParams{
		ActorUri: l.ActorURI, KeyLifetime: lifetime,
	}); err != nil {
		return KeyListResult{}, err
	}
	rows, err := q.ListLifetimeKeyObservations(ctx, ListLifetimeKeyObservationsParams{ActorUri: l.ActorURI, KeyLifetime: lifetime})
	if err != nil {
		return KeyListResult{}, err
	}
	held := make(map[int32][]byte, len(rows))
	for _, r := range rows {
		held[r.Version] = r.PublicKey
	}
	for _, e := range l.Entries {
		if k, ok := held[e.Version]; ok && subtle.ConstantTimeCompare(k, e.PublicKey) != 1 {
			// Same version, other bytes: the first bytes are kept and the
			// token, cleanup and every transition are rolled back.
			return KeyListResult{Outcome: KeyListConflict, ConflictVersion: e.Version}, nil
		}
	}

	// Listed: held versions are listed again.
	versions := make([]int32, 0, len(l.Entries))
	var fresh []federation.EncryptionPublicKeyEntry
	for _, e := range l.Entries {
		versions = append(versions, e.Version)
		if _, ok := held[e.Version]; !ok {
			fresh = append(fresh, e)
			continue
		}
		n, err := q.RelistKeyObservation(ctx, RelistKeyObservationParams{
			ReceivedAt: at, ActorUri: l.ActorURI, KeyLifetime: lifetime, Version: e.Version, PublicKey: e.PublicKey,
		})
		if err != nil {
			return KeyListResult{}, err
		}
		res.Relisted += int(n)
	}
	// Omitted: previously listed versions this list leaves out.
	if res.Delisted, err = q.DelistOmittedKeyObservations(ctx, DelistOmittedKeyObservationsParams{
		ReceivedAt: at, ActorUri: l.ActorURI, KeyLifetime: lifetime, ListedVersions: versions,
	}); err != nil {
		return KeyListResult{}, err
	}
	if len(fresh) == 0 {
		return res, nil
	}

	// New versions, under the cap. The rows are re-read so the prune sees
	// this list's re-listings and omissions; every listed version is then
	// protected (last_listed_at set, delisted_at NULL), as is the locked
	// current version.
	if rows, err = q.ListLifetimeKeyObservations(ctx, ListLifetimeKeyObservationsParams{ActorUri: l.ActorURI, KeyLifetime: lifetime}); err != nil {
		return KeyListResult{}, err
	}
	var effective int32
	if locked.EncryptionPublicKeyVersion != nil {
		effective = *locked.EncryptionPublicKeyVersion
	}
	listedAt := pgtype.Timestamptz{Time: l.Capture.ReceivedAt, Valid: true}
	for _, e := range fresh {
		if len(rows) >= keyHistoryCap {
			victim, ok := listPruneVictim(rows, effective)
			if !ok {
				return KeyListResult{}, errKeyListNoCandidate
			}
			if _, err := q.DeleteKeyObservation(ctx, DeleteKeyObservationParams{
				ActorUri: l.ActorURI, KeyLifetime: lifetime, Version: victim,
			}); err != nil {
				return KeyListResult{}, err
			}
			rows = withoutVersion(rows, victim)
			res.Pruned++
		}
		if err := q.InsertDocumentKeyObservation(ctx, InsertDocumentKeyObservationParams{
			ActorUri: l.ActorURI, KeyLifetime: lifetime, PeerID: peer, Version: e.Version,
			PublicKey: bytes.Clone(e.PublicKey), ReceivedAt: at,
		}); err != nil {
			return KeyListResult{}, err
		}
		rows = append(rows, ListLifetimeKeyObservationsRow{
			Version: e.Version, FirstSource: "actor_document", LastListedAt: listedAt,
		})
		res.Inserted++
	}
	return res, nil
}

// listPruneVictim is the cap's victim for a list insert: the inline
// writer's ranking (pruneCandidate) with no incoming candidate, because a
// listed version is itself protected. Passing the effective version as the
// incoming one adds none. ok is false only when no retained row is a
// candidate.
func listPruneVictim(rows []ListLifetimeKeyObservationsRow, effective int32) (int32, bool) {
	victim, skip := pruneCandidate(rows, effective, effective)
	return victim, !skip
}

// withoutVersion returns rows without the row of version v.
func withoutVersion(rows []ListLifetimeKeyObservationsRow, v int32) []ListLifetimeKeyObservationsRow {
	out := rows[:0]
	for _, r := range rows {
		if r.Version != v {
			out = append(out, r)
		}
	}
	return out
}
