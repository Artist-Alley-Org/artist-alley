// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Per-grant conversation receipt evidence (#1608, spec v1 §16.8, ADR 0108
// "Repeated deliveries of one activity"; migration 00125; the profile is
// not advertised).
//
// A plaintext conversation comment Create, its Update or Delete, a
// conversation Like and its Undo, once authenticated and admitted at
// receipt (by PostInbox or PostInboxBatch alike), are stored with one
// receipt: the exact grant the signed delivery named (its aa:audience) and
// the logical digest the repeated-id comparison uses. The receipt is
// written in the same transaction as the inbox row (storeReceipt), so a
// refused, failed or duplicate delivery writes none, and the inbox row
// stays the one row per activity id.
//
// The repeated-id comparison reads the receipt of the stored row under its
// own aa:audience (readStoredLogical); a row stored before 00125 has none
// and is compared from its stored envelope, as before. A second grant's
// verified claim of a stored activity is stored at receipt by intake
// (conversation_claim_intake.go) through StoreSecondaryClaim
// (conversation_claim.go, 00128) with its own receipt, the same way, and
// the dispatcher applies it (conversation_claim_runtime.go).
//
// A sealed delivery's receipt also names the local account it was opened
// for (00129): a named sealed comment's first delivery
// (sealed_post_receipt.go) and each further named grant's claim. NULL is a
// plaintext delivery, as every receipt stored before 00129.

package inbox

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// conversationReceipt is the receipt evidence of one delivery: the grant it
// was delivered under, its logical digest and, for a sealed delivery, the
// account it was opened for (nil: plaintext).
type conversationReceipt struct {
	grant     string
	digest    string
	recipient *int64
}

// conversationReceiptFor is the receipt a newly stored delivery records:
// nil for a sealed post record (its own evidence, sealed_post_receipt.go),
// for anything sealed, and for anything but a plaintext comment Create,
// its Update or Delete, a conversation Like or its Undo. A delivery whose
// logical form cannot be digested records none and is stored as before.
func conversationReceiptFor(env *federation.Envelope, sealed *sealedPostReceipt) *conversationReceipt {
	if sealed != nil || env.Encryption != nil {
		return nil
	}
	if !federation.IsConversationCreate(env) && !federation.IsConversationCommentFollowUp(env) &&
		!federation.IsConversationLike(env) && !federation.IsConversationLikeUndo(env) {
		return nil
	}
	grant := federation.ConversationAudience(env)
	if grant == "" {
		return nil
	}
	digest, err := federation.ConversationLogicalDigest(env)
	if err != nil {
		return nil
	}
	return &conversationReceipt{grant: grant, digest: digest}
}

// insertConversationReceipt writes r for the inbox row inboxID inside tx.
func insertConversationReceipt(ctx context.Context, tx pgx.Tx, inboxID pgtype.UUID, r *conversationReceipt) error {
	_, err := tx.Exec(ctx, `INSERT INTO federation_inbox_conversation_receipts (inbox_id, grant_activity_uri, logical_digest, recipient_user_ref)
		 VALUES ($1, $2, $3, $4)`, uuid.UUID(inboxID.Bytes), r.grant, r.digest, r.recipient)
	return err
}
