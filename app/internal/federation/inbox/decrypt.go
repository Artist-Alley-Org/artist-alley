// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Phase 1.22.I-f receiver-side decryption helper, with exact
// recipient-key version selection since #1581.
//
// I-e shipped the sender side: the dispatcher seals env.Extra
// against the recipient's key + emits an envelope with the
// encryption block populated, naming the recipient key version it
// sealed to (recipient_key_version). The inbox dispatcher opens that
// block with exactly that version of the local recipient's key: the
// current key in the common case, or a retained key while it is
// still inside its grace window after a rotation (an envelope that
// was in flight when the recipient rotated). No other version is
// tried in its place.
//
// Not covered here: the sender's key. The dispatcher still passes
// the sender actor's one cached encryption key; selecting a sender
// key by sender_key_version, keeping sender-key history and checking
// the key-id fields are separate #1581 work.
//
// # Scope
//
// This file ships the key-selection + decrypt primitive.
// Dispatcher.dispatchOne's stage 4 calls [DecryptForUser] between
// envelope re-parse + per-verb handler invocation.
//
// # Why DecryptForUser is package-level + not a method
//
// The helper has two collaborators: a `*pgxpool.Pool` (for the
// userkeys sqlc query) and the federation.DecryptActivityPayload
// primitive. Neither belongs to the Dispatcher's identity. A
// package-level function tests easily without standing up a
// Dispatcher; integration tests in commit 2 cover the
// orchestration end-to-end.

package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/userkeys"
)

// DecryptResult is what [DecryptForUser] returns on success.
// Captures which receiver-key version opened the ciphertext +
// how many keys were tried.
//
// DecryptedWithKeyVersion + AttemptCount are observability for
// the inbox row's `decrypted_with_key_version` column +
// `federation.inbox.decrypted` audit event. With exact version
// selection (#1581) exactly one key is tried, so AttemptCount is
// always 1; a retained-key decrypt shows as DecryptedWithKeyVersion
// below the recipient's current version.
type DecryptResult struct {
	Plaintext               []byte
	DecryptedWithKeyVersion int32
	AttemptCount            int
}

// ErrSenderKeyMissing is returned when the caller's sender-pubkey
// argument is empty. Distinct from
// [federation.ErrEncryptionDecryptFailed] (which collapses all
// "tried + failed" paths) so the dispatcher can route this
// specific case to the right audit reason — pre-I-c peer that
// never advertised an encryption key.
var ErrSenderKeyMissing = errors.New("inbox: sender encryption key not available")

// ErrNoReceiverKey is returned when the recipient user has no
// current + no retained keys. Post-I-b invariant says every
// user has a current key; this surfaces a defensive failure
// rather than a misleading "wrong key" rejection.
var ErrNoReceiverKey = errors.New("inbox: recipient has no current or retained keys")

// ErrRecipientKeyVersionUnavailable is returned when the recipient
// has keys, but the version the envelope names is neither the
// current key nor a retained key still inside its grace window: it
// was never issued, or its retention has ended (#1581). The message
// is fixed and carries no key material or query detail.
var ErrRecipientKeyVersionUnavailable = errors.New("inbox: recipient key version not available for decryption")

// DecryptForUser opens an encrypted envelope with exactly one local
// key: the recipient user's key at recipientKeyVersion, the version
// the envelope's encryption block names (#1581). The
// [userkeys.Queries.GetUserKeyForDecrypt] query returns it only if
// it is the current key or a retained key whose retained_until is
// still in the future, checked at read time. No other version is
// tried in its place, and no other user's key is ever read.
//
// After the attempt (success OR failure), the unwrapped private
// key bytes are zeroed so a later goroutine can't read them off
// the stack via reflection or unsafe. The deferred zero runs even
// if the function returns early via panic.
//
// Returns [ErrSenderKeyMissing] if senderPub is empty,
// [ErrRecipientKeyVersionUnavailable] if the named version is not
// available while the recipient has another eligible key,
// [ErrNoReceiverKey] if the recipient has no current + no retained
// keys at all, and [federation.ErrEncryptionDecryptFailed] if the
// selected key does not open the ciphertext. A DB error propagates
// as a wrapped error.
func DecryptForUser(
	ctx context.Context,
	pool *pgxpool.Pool,
	recipientUserRef int64,
	recipientKeyVersion int32,
	senderPub, nonce, ciphertext []byte,
) (*DecryptResult, error) {
	if len(senderPub) == 0 {
		return nil, ErrSenderKeyMissing
	}

	q := userkeys.New(pool)
	if recipientKeyVersion < 1 {
		// §6.6 versions are integers >= 1; nothing to look up.
		return nil, unavailableOrNoKeys(ctx, q, recipientUserRef)
	}
	row, err := q.GetUserKeyForDecrypt(ctx, userkeys.GetUserKeyForDecryptParams{
		UserRef: recipientUserRef,
		Version: recipientKeyVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, unavailableOrNoKeys(ctx, q, recipientUserRef)
	}
	if err != nil {
		return nil, fmt.Errorf("recipient key lookup: %w", err)
	}

	plaintext, ok := tryOne(row.PrivateKeyEnc, senderPub, nonce, ciphertext)
	if !ok {
		return nil, federation.ErrEncryptionDecryptFailed
	}
	return &DecryptResult{
		Plaintext:               plaintext,
		DecryptedWithKeyVersion: row.Version,
		AttemptCount:            1,
	}, nil
}

// unavailableOrNoKeys keeps the two "nothing to decrypt with" cases
// apart once the named version is not available: a recipient with no
// eligible key at all stays [ErrNoReceiverKey] (the defensive
// post-I-b case), otherwise the named version is the problem. It
// reads public keys only, never the wrapped private column.
func unavailableOrNoKeys(ctx context.Context, q *userkeys.Queries, recipientUserRef int64) error {
	keys, err := q.ListPublicKeysByUser(ctx, recipientUserRef)
	if err != nil {
		return fmt.Errorf("recipient key lookup: %w", err)
	}
	if len(keys) == 0 {
		return ErrNoReceiverKey
	}
	return ErrRecipientKeyVersionUnavailable
}

// tryOne unwraps a single wrapped private key + attempts decrypt.
// Returns (plaintext, true) on success, (nil, false) on any
// failure (unwrap error, decrypt auth tag mismatch). All failure
// modes collapse to false so the caller learns nothing about
// which specific stage failed.
//
// The unwrapped 32-byte scalar is zeroed via the defer before
// returning. nacl/box doesn't expose its internal copy lifetime
// + we can't reach inside it, but the caller's view of the
// secret has a known short lifetime.
func tryOne(wrappedPriv, senderPub, nonce, ciphertext []byte) ([]byte, bool) {
	priv, err := userkeys.Unwrap(wrappedPriv)
	if err != nil {
		return nil, false
	}
	privBytes := priv.Bytes()
	defer func() {
		for i := range privBytes {
			privBytes[i] = 0
		}
	}()

	plaintext, err := federation.DecryptActivityPayload(ciphertext, nonce, privBytes, senderPub)
	if err != nil {
		return nil, false
	}
	return plaintext, true
}

// sealedOpener opens a sealed envelope with this instance's established
// resolvers (#1608 prerequisite): the exact canonical recipient key id and
// its local account, the envelope actor's own sender key id at exactly the
// declared sender key version, and [DecryptForUser] at exactly the declared
// recipient key version. It writes nothing, audits nothing and does not
// change env: the caller decides what an outcome does to its row.
type sealedOpener struct {
	recipientUserRef RecipientUserRefFunc
	senderEncKey     SenderEncKeyFunc
	rawPool          *pgxpool.Pool
	localBaseURL     func(ctx context.Context) string
}

// openedEnvelope is the logical view of an authenticated open: the
// members the sender sealed (nil for an empty or null payload), the local
// account the sealed block was opened for (its user ref and canonical
// actor URI, <base>/users/<username>), and the key version and attempt
// count that opened it.
type openedEnvelope struct {
	extra          map[string]json.RawMessage
	recipientRef   int64
	recipientActor string
	keyVersion     int32
	attempts       int
}

// openFailure is why an open failed, in the order the checks run: the
// decrypt_failed reason and recipient key version for the audit, and the
// bounded row text. invalidMember marks a sealed payload that repeats a
// member name (invalid_member, not decrypt_failed). logErr is detail for
// the server log only (a recipient key lookup failure), never stored.
// recipientErr and senderErr are the recipient resolver's and the sender
// key lookup's own errors, for a caller that tells a temporary lookup
// failure from a definite miss (receipt, #1608); never stored.
type openFailure struct {
	reason        string
	keyVersion    int32
	lastErr       string
	invalidMember bool
	logErr        error
	recipientErr  error
	senderErr     error
}

// open authenticates and opens env's sealed block (env.Encryption must be
// set). On success it returns the logical members; nothing in env is
// trusted beyond what the checks below and the box open establish.
func (o sealedOpener) open(ctx context.Context, env *federation.Envelope) (openedEnvelope, *openFailure) {
	block := env.Encryption
	fail := func(reason string, version int32, lastErr string) (openedEnvelope, *openFailure) {
		return openedEnvelope{}, &openFailure{reason: reason, keyVersion: version, lastErr: lastErr}
	}

	// The opener must be wired with every resolver.
	if o.recipientUserRef == nil {
		return fail("recipient_unresolvable", 0, "dispatcher missing recipient user-ref resolver")
	}
	if o.senderEncKey == nil {
		return fail("sender_key_missing", 0, "dispatcher missing sender enc-key lookup")
	}
	if o.rawPool == nil {
		return fail("recipient_unresolvable", 0, "dispatcher missing raw pool for receiver-key walk")
	}
	base := ""
	if o.localBaseURL != nil {
		base = strings.TrimRight(o.localBaseURL(ctx), "/")
	}
	if base == "" {
		return fail("recipient_unresolvable", 0, "local base URL unavailable")
	}

	// 1. The local recipient key: the canonical key id of an existing
	// local account (localRecipientUsername, ADR 0105 O5b, #1581).
	username, ok := localRecipientUsername(base, block.RecipientKeyID)
	if !ok {
		return fail("recipient_key_id_mismatch", 0, "recipient key id mismatch")
	}
	recipientRef, err := o.recipientUserRef(ctx, username)
	if err != nil {
		out, f := fail("recipient_unresolvable", 0, "local recipient not resolved")
		f.recipientErr = err
		return out, f
	}

	// The envelope actor's own encryption key id, exactly (ADR 0105 O5a).
	if block.SenderKeyID != env.Actor+encryptionKeyIDSuffix {
		return fail("sender_key_id_mismatch", 0, "sender key id mismatch")
	}

	// 2. The sender's cached encryption key, eligible only at exactly the
	// declared sender key version (#1581).
	senderPub, senderVersion, err := o.senderEncKey(ctx, env.Actor)
	if err != nil || len(senderPub) == 0 {
		errStr := "sender key lookup failed"
		if err != nil {
			errStr = "sender key lookup: " + err.Error()
		}
		out, f := fail("sender_key_missing", 0, errStr)
		f.senderErr = err
		return out, f
	}
	if senderVersion < 1 || senderVersion != block.SenderKeyVersion {
		return fail("sender_key_version_unavailable", 0, "sender key version unavailable")
	}

	// 3. Open with exactly the recipient key version the block names.
	result, err := DecryptForUser(ctx, o.rawPool, recipientRef,
		block.RecipientKeyVersion,
		senderPub, []byte(block.Nonce), []byte(block.Ciphertext))
	if err != nil {
		f := &openFailure{reason: "no_key_worked", keyVersion: block.RecipientKeyVersion, lastErr: "decrypt: " + err.Error()}
		switch {
		case errors.Is(err, ErrNoReceiverKey):
			f.reason = "no_keys_walked"
		case errors.Is(err, ErrRecipientKeyVersionUnavailable):
			f.reason = "recipient_key_version_unavailable"
		case errors.Is(err, ErrSenderKeyMissing):
			f.reason = "sender_key_missing"
		case errors.Is(err, federation.ErrEncryptionDecryptFailed):
			f.reason = "no_key_worked"
		default:
			// A key lookup failure: the row keeps the bounded text, the
			// detail goes to the server log only.
			f.lastErr = "decrypt: recipient key lookup failed"
			f.logErr = err
		}
		return openedEnvelope{}, f
	}

	// 4. The logical members: a repeated member name is refused like one
	// in clear (#1580), before the map hides it; an empty or null payload
	// is no members.
	var restored map[string]json.RawMessage
	if len(result.Plaintext) > 0 && string(result.Plaintext) != "null" {
		if err := federation.CheckDuplicateMembers(result.Plaintext); err != nil {
			return openedEnvelope{}, &openFailure{lastErr: "sealed payload: " + err.Error(), invalidMember: true}
		}
		if err := json.Unmarshal(result.Plaintext, &restored); err != nil {
			return fail("no_key_worked", block.RecipientKeyVersion, "plaintext re-parse: "+err.Error())
		}
	}
	return openedEnvelope{extra: restored, recipientRef: recipientRef, recipientActor: base + localActorPath + username,
		keyVersion: result.DecryptedWithKeyVersion, attempts: result.AttemptCount}, nil
}
