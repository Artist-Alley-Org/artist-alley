// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The write boundary of a secondary conversation claim (#1608, spec v1
// §16.8 Repeated id, ADR 0108 "Repeated deliveries of one activity";
// migration 00128; the profile is not advertised).
//
// A stored conversation activity (one federation_inbox row per id, its
// first delivery and that delivery's receipt, 00125) may be delivered
// again, verified in full, under another exact grant. That delivery is a
// secondary claim: one receipt under its own grant, with the logical
// digest, and one claim row with its own verified envelope and
// verification metadata, written together or not at all. Nothing of the
// first claim (its receipt, status, wait or verification) is copied to it,
// and the inbox row is never changed.
//
// Intake calls it (conversation_claim_intake.go) after the delivery was
// authenticated and its own grant admitted at receipt, for a plaintext
// comment Create, its edit or retraction, a plaintext conversation Like or
// its Undo, and a named sealed comment Create (00129); the dispatcher's
// claim step applies what it stores.
//
// A sealed claim keeps its envelope exactly as received, still sealed, and
// its receipt names the account it was opened for; its logical view (the
// opened members) gives the digest and the grant, and is never stored. The
// stored activity it claims is compared through its own first delivery: a
// plaintext row's envelope and receipt, or a sealed comment's logical
// identity (00129), never another account's evidence or key, so it stays
// decidable after the first delivery's account and evidence are gone. A
// sealed row without that identity is never claimed.

package inbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// SecondaryClaimOutcome is what StoreSecondaryClaim did.
type SecondaryClaimOutcome int

const (
	// SecondaryClaimStored: the claim's receipt and claim row were stored.
	SecondaryClaimStored SecondaryClaimOutcome = iota + 1
	// SecondaryClaimRepeated: this exact claim (same grant, same logical
	// digest) was stored already; nothing was written, and its outcome is
	// as it was.
	SecondaryClaimRepeated
)

// The refusals of StoreSecondaryClaim. Each writes nothing.
var (
	// ErrSecondaryClaimNoPrimary: no activity with this id is stored for
	// this peer (none at all, or one another peer delivered, which is
	// absent to this peer's claim), so this is not a claim.
	ErrSecondaryClaimNoPrimary = errors.New("inbox: no stored activity for this claim")
	// ErrSecondaryClaimFirstGrant: the delivery names the grant of the
	// stored activity's first delivery, whose repeat is that delivery's
	// replay, never a secondary claim.
	ErrSecondaryClaimFirstGrant = errors.New("inbox: the claim names the first delivery's own grant")
	// ErrSecondaryClaimMismatch: the delivery is not a further delivery of
	// the stored activity: another type or actor, other logical content, or
	// a stored activity that is sealed (by its stored flag, its payload or
	// its sealed receipt) or not a plaintext conversation activity.
	ErrSecondaryClaimMismatch = errors.New("inbox: the claim does not match the stored activity")
	// ErrSecondaryClaimInconsistent: the stored evidence does not resolve
	// consistently (an unreadable first delivery, a first receipt that
	// disagrees with it, a receipt with no claim, or a claim that disagrees
	// with its receipt). It is never read as a successful claim.
	ErrSecondaryClaimInconsistent = errors.New("inbox: the stored claim evidence is inconsistent")
)

// SecondaryClaim is one verified delivery of a stored activity under
// another grant: its envelope bytes as received and verified, the
// authenticated peer it arrived from, and the HTTP signature key id and
// actor key it verified under (stored as on the inbox row; the key is
// checked again by the table, 00128). sealed is set for a named sealed
// comment opened and admitted at receipt: its logical view and the account
// it was opened for.
type SecondaryClaim struct {
	PeerID     uuid.UUID
	Envelope   []byte
	HTTPSigKey string
	Key        VerifiedActorKey
	sealed     *sealedPostReceipt
}

// StoreSecondaryClaim stores c, in one short READ COMMITTED transaction (a
// savepoint inside a bounded batch) that holds the stored activity's inbox
// row, so concurrent writers of the same claim are
// serialized and exactly one stores it.
//
// The row is read by this peer's id and the activity id together, so a
// row another peer delivered is absent here. The stored activity must be
// plaintext by every record of it (was_encrypted false, no encryption
// member, no sealed receipt), of the same type and actor, a plaintext
// conversation activity, and have the same logical digest: its
// first receipt's when it has one (00125), else, for a row stored before
// it, its stored envelope's, which must also agree with that receipt when
// both exist. c must name another grant than the first delivery. A claim
// already stored under that grant with the same digest is
// SecondaryClaimRepeated, whatever its outcome since; anything else stored
// under that grant is ErrSecondaryClaimInconsistent. Otherwise the receipt
// and then the claim row are inserted, both or neither.
func (h *Handler) StoreSecondaryClaim(ctx context.Context, c SecondaryClaim) (SecondaryClaimOutcome, error) {
	env, err := federation.Unmarshal(c.Envelope)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrSecondaryClaimMismatch, err)
	}
	var receipt *conversationReceipt
	switch {
	case c.sealed != nil:
		// A named sealed comment, an edit or a retraction of it (00130), or
		// a named sealed Like or its Undo (00131): compared through its
		// logical view, and stored as received.
		if env.Encryption == nil || !namedConversationKind(c.sealed.evidence.kind) || c.sealed.repeat {
			return 0, fmt.Errorf("%w: not a named sealed conversation activity", ErrSecondaryClaimMismatch)
		}
		env, receipt = c.sealed.logical, c.sealed.receipt()
	default:
		receipt = conversationReceiptFor(env, nil)
		if receipt == nil || env.Encrypted != nil {
			return 0, fmt.Errorf("%w: not a plaintext conversation activity with aa:audience", ErrSecondaryClaimMismatch)
		}
	}
	var outcome SecondaryClaimOutcome
	err = h.inWriteTx(ctx, func(tx pgx.Tx) error {
		var err error
		outcome, err = storeSecondaryClaim(ctx, tx, c, env, receipt)
		return err
	})
	if err != nil {
		return 0, err
	}
	return outcome, nil
}

func storeSecondaryClaim(ctx context.Context, tx pgx.Tx, c SecondaryClaim, env *federation.Envelope, r *conversationReceipt) (SecondaryClaimOutcome, error) {
	// A reserving writer takes the peer's admission lock first, before the
	// stored row's lock below, in the one order every bounded writer uses
	// (conversation_pending.go).
	if _, reserving := pendingReservation(ctx); reserving {
		if err := lockPeerAdmission(ctx, tx, c.PeerID); err != nil {
			return 0, err
		}
	}
	var inboxID uuid.UUID
	var activityType, actor string
	var stored []byte
	var sealed bool
	var identityDigest, identityGrant, identityKind *string
	// The stored flag is authoritative: a row decrypted at dispatch is
	// sealed even when its stored JSON looks plaintext and its sealed
	// receipt is absent (a legacy or partly retained row). A sealed row is
	// claimed only through its logical identity (00129).
	err := tx.QueryRow(ctx, `SELECT i.id, i.activity_type, i.actor_uri, i.envelope_json,
		        i.was_encrypted OR i.envelope_json ? 'encryption' OR i.envelope_json ? 'encrypted'
		          OR EXISTS (SELECT 1 FROM federation_inbox_sealed_post_evidence e WHERE e.inbox_id = i.id)
		          OR d.inbox_id IS NOT NULL,
		        d.logical_digest, d.first_grant_activity_uri, d.kind
		 FROM federation_inbox i
		 LEFT JOIN federation_inbox_conversation_identities d ON d.inbox_id = i.id
		 WHERE i.peer_id = $1 AND i.activity_uri = $2 FOR NO KEY UPDATE OF i`, c.PeerID, env.ID).
		Scan(&inboxID, &activityType, &actor, &stored, &sealed, &identityDigest, &identityGrant, &identityKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrSecondaryClaimNoPrimary
	}
	if err != nil {
		return 0, err
	}
	switch {
	case sealed && identityDigest == nil:
		return 0, fmt.Errorf("%w: the stored activity is sealed without a logical identity", ErrSecondaryClaimMismatch)
	case activityType != string(env.Type) || actor != env.Actor:
		return 0, fmt.Errorf("%w: another activity type or actor", ErrSecondaryClaimMismatch)
	}
	var first conversationReceipt
	if sealed {
		// A named sealed comment, edit or retraction, or a named sealed
		// Like or its Undo: its identity, which outlives the account and
		// evidence of its first delivery, of exactly this activity's kind
		// (00130, 00131).
		first = conversationReceipt{grant: *identityGrant, digest: *identityDigest}
		if !namedSealedActivity(env) || identityKind == nil || *identityKind != identityKindFor(env.Type) {
			return 0, fmt.Errorf("%w: only an activity of its own kind claims a named sealed activity", ErrSecondaryClaimMismatch)
		}
	} else if first, err = firstClaim(ctx, tx, inboxID, stored); err != nil {
		return 0, err
	}
	if first.digest != r.digest {
		return 0, fmt.Errorf("%w: other logical content", ErrSecondaryClaimMismatch)
	}
	if r.grant == first.grant {
		return 0, ErrSecondaryClaimFirstGrant
	}
	// What is stored under this grant already. A repeat is this exact
	// claim only with the same digest and the same representation: in
	// clear, or sealed to the same account.
	var digest string
	var claimed []byte
	var recipient *int64
	err = tx.QueryRow(ctx, `SELECT r.logical_digest, c.envelope_json, r.recipient_user_ref
		 FROM federation_inbox_conversation_receipts r
		 LEFT JOIN federation_inbox_conversation_claims c ON c.inbox_id = r.inbox_id AND c.grant_activity_uri = r.grant_activity_uri
		 WHERE r.inbox_id = $1 AND r.grant_activity_uri = $2`, inboxID, r.grant).Scan(&digest, &claimed, &recipient)
	switch {
	case err == nil:
		if (recipient == nil) != (r.recipient == nil) || (recipient != nil && *recipient != *r.recipient) {
			return 0, fmt.Errorf("%w: the claim under this grant is of another recipient or representation", ErrSecondaryClaimMismatch)
		}
		if digest != r.digest || claimed == nil {
			return 0, fmt.Errorf("%w: the receipt under this grant has no matching claim", ErrSecondaryClaimInconsistent)
		}
		if recipient == nil {
			if d, err := storedDigest(claimed); err != nil || d != digest {
				return 0, fmt.Errorf("%w: the claim under this grant disagrees with its receipt", ErrSecondaryClaimInconsistent)
			}
		}
		// A sealed claim's envelope is opened again at its dispatch, and
		// checked there against this receipt.
		return SecondaryClaimRepeated, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return 0, err
	}
	id := pgtype.UUID{Bytes: inboxID, Valid: true}
	if err := insertConversationReceipt(ctx, tx, id, r); err != nil {
		return 0, fmt.Errorf("store secondary claim receipt: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_inbox_conversation_claims
		 (inbox_id, grant_activity_uri, envelope_json, http_sig_key, verified_key_lifetime, verified_signing_key)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		inboxID, r.grant, c.Envelope, c.HTTPSigKey, c.Key.Lifetime, []byte(c.Key.PublicKey)); err != nil {
		return 0, fmt.Errorf("store secondary claim: %w", err)
	}
	// A new claim is dependent work: when ctx reserves (PostInbox), the
	// peer's pending bound, in this transaction (conversation_pending.go).
	// Over it, ErrPendingBound rolls the receipt and claim back, and the
	// wake below is never sent. An exact repeat returned above, untouched.
	if err := checkPendingBound(ctx, tx, c.PeerID); err != nil {
		return 0, err
	}
	// The dispatcher's own wake (the inbox row's trigger, LISTEN
	// federation_inbox_pending), sent when this transaction commits and
	// never if it does not: the stored claim is taken on its next pass.
	if _, err := tx.Exec(ctx, `SELECT pg_notify('federation_inbox_pending', $1::text)`, inboxID.String()); err != nil {
		return 0, fmt.Errorf("store secondary claim wake: %w", err)
	}
	return SecondaryClaimStored, nil
}

// firstClaim resolves the stored activity's first delivery: its grant
// (the stored envelope's aa:audience) and its logical digest, from its
// receipt when there is one (00125), else from the stored envelope as the
// repeated-id comparison reads a row stored before 00125. A first delivery
// that is not a plaintext conversation activity, or whose receipt
// disagrees with its envelope, does not resolve.
func firstClaim(ctx context.Context, tx pgx.Tx, inboxID uuid.UUID, stored []byte) (conversationReceipt, error) {
	senv, err := federation.Unmarshal(stored)
	if err != nil {
		return conversationReceipt{}, fmt.Errorf("%w: the first delivery cannot be read: %v", ErrSecondaryClaimInconsistent, err)
	}
	first := conversationReceiptFor(senv, nil)
	if first == nil {
		return conversationReceipt{}, fmt.Errorf("%w: the stored activity is not a plaintext conversation activity", ErrSecondaryClaimMismatch)
	}
	var digest string
	err = tx.QueryRow(ctx, `SELECT logical_digest FROM federation_inbox_conversation_receipts
		 WHERE inbox_id = $1 AND grant_activity_uri = $2`, inboxID, first.grant).Scan(&digest)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return *first, nil // stored before 00125
	case err != nil:
		return conversationReceipt{}, err
	case digest != first.digest:
		return conversationReceipt{}, fmt.Errorf("%w: the first receipt disagrees with the first delivery", ErrSecondaryClaimInconsistent)
	}
	return *first, nil
}

// storedDigest is the logical digest of a stored claim's envelope.
func storedDigest(envelope []byte) (string, error) {
	env, err := federation.Unmarshal(bytes.TrimSpace(envelope))
	if err != nil {
		return "", err
	}
	return federation.ConversationLogicalDigest(env)
}
