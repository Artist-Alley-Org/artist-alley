// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The exact dependency of a reply or an edit (#1608, spec v1 §16.8
// Dispatch, migrations 00125 and 00128; the profile is not advertised).
//
// A reply's parent and an edit's original are a conversation Create of the
// same peer that must be applied under the reply's or edit's own grant, on
// that grant's received post. One logical comment may be delivered under
// several grants: its first delivery (the inbox row and its receipt) and a
// secondary claim per further grant. Its row in
// federation_received_post_comments exists from the first delivery that
// applied, under whichever grant that was, so a row with no association
// under this grant does not say whether this grant's own delivery of that
// Create is still to be applied.
//
// storedCreate answers that from what receipt stored, for exactly this
// peer, this grant and this post: the first delivery when it named this
// grant (its receipt, or for a row stored before 00125 its stored
// envelope's aa:audience), else this grant's claim. The first delivery's
// status is never read for another grant's claim, and nothing under
// another grant is ever read as this grant's.
//
// A named comment is stored sealed (00129): its grant is inside the
// ciphertext. For a reply's parent it is read, never opened, through its
// authenticated logical identity (the grant of its first delivery) and the
// receipt under exactly this grant, which must carry that identity's digest
// and name exactly the account this locked grant is bound to
// (receiptBinds, the rule deliveryBinding applies). Its outer, signed
// object must be this post. Then the first delivery's status when this
// grant is the identity's first grant, else this grant's own claim. A
// sealed row with no identity (stored before 00129) gains nothing: it keeps
// the earlier rule.
//
// A reply's parent is read in one statement (parentUnder): whether the
// logical comment exists, its association under this grant and received
// post, and this grant's delivery of it, all in one snapshot. Its apply
// commits the association before its delivery is recorded processed (the
// dispatcher and the claim step both record the outcome after the
// receiver's transaction commits), so that snapshot never shows a
// processed delivery without the association it wrote: a parent applied
// concurrently is read either associated (the reply is stored) or still
// pending (the reply waits and is woken by that apply), never as processed
// without an association. No lock is taken on the parent, so no lock
// order between a reply and its parent arises.

package receivedposts

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// createState is what this peer's stored Create of one id is under one
// exact grant and post.
type createState int

const (
	// createNotStored: this peer stored no Create with this id.
	createNotStored createState = iota
	// createPending: its delivery under exactly this grant is stored and
	// not decided yet.
	createPending
	// createProcessed: that delivery was applied.
	createProcessed
	// createRefused: that delivery was rejected or failed for good.
	createRefused
	// createOtherGrant: a conversation Create of this post with this id is
	// stored, but was never delivered under this grant.
	createOtherGrant
	// createUnrelated: what is stored with this id is not a conversation
	// Create of this post.
	createUnrelated
	// createUnreadable: the stored row's grant cannot be read (sealed with
	// no logical identity, a sealed row read for an edit, or an envelope
	// that does not parse); the caller keeps its earlier rule.
	createUnreadable
)

// storedCreate is what this peer stored for one Create id, as read in one
// statement: its inbox row (none when found is false), that row's receipt
// under its own aa:audience, its claim under the grant asked about, and for
// a sealed comment its logical identity and its receipt under that grant.
type storedCreate struct {
	found        bool
	status       string
	actor        string
	envelope     []byte
	sealed       bool
	receiptGrant *string
	claimStatus  *string
	// identityGrant: a sealed comment's logical identity (00129), the grant
	// of its first delivery; nil when the row has none.
	identityGrant *string
	// grantReceipt: the row has a receipt under exactly the grant asked
	// about, carrying the identity's digest; grantRecipient is the account
	// that receipt names (nil: none).
	grantReceipt   bool
	grantRecipient *int64
	// sealedBound is set by parentUnder only: that receipt binds to the
	// locked grant (receiptBinds). A storedCreate read without it (an
	// edit's original) keeps a sealed row unreadable.
	sealedRead, sealedBound bool
}

// The columns and joins of a storedCreate read: $1 peer, $2 the Create id,
// $3 the grant. i is the inbox row (LEFT JOINed by parentUnder).
const (
	storedCreateColumns = `i.id IS NOT NULL, COALESCE(i.status, ''), COALESCE(i.actor_uri, ''), i.envelope_json,
		        COALESCE(i.was_encrypted OR i.envelope_json ? 'encryption' OR i.envelope_json ? 'encrypted'
		          OR EXISTS (SELECT 1 FROM federation_inbox_sealed_post_evidence e WHERE e.inbox_id = i.id), FALSE),
		        r.grant_activity_uri, c.status,
		        ci.first_grant_activity_uri, COALESCE(rg.logical_digest = ci.logical_digest, FALSE), rg.recipient_user_ref`
	storedCreateJoins = `LEFT JOIN federation_inbox_conversation_receipts r ON r.inbox_id = i.id AND r.grant_activity_uri = i.envelope_json->>'aa:audience'
		 LEFT JOIN federation_inbox_conversation_claims c ON c.inbox_id = i.id AND c.grant_activity_uri = $3
		 LEFT JOIN federation_inbox_conversation_identities ci ON ci.inbox_id = i.id
		 LEFT JOIN federation_inbox_conversation_receipts rg ON rg.inbox_id = i.id AND rg.grant_activity_uri = $3`
)

func (s *storedCreate) scanArgs() []any {
	return []any{&s.found, &s.status, &s.actor, &s.envelope, &s.sealed, &s.receiptGrant, &s.claimStatus,
		&s.identityGrant, &s.grantReceipt, &s.grantRecipient}
}

// createUnder reads, inside tx, what this peer stored for the Create
// createURI with its claim under grant.
func createUnder(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, createURI, grant string) (storedCreate, error) {
	var s storedCreate
	err := tx.QueryRow(ctx, `SELECT `+storedCreateColumns+`
		 FROM federation_inbox i `+storedCreateJoins+`
		 WHERE i.peer_id = $1 AND i.activity_uri = $2 AND i.activity_type = 'Create'`,
		peerID, createURI, grant).Scan(s.scanArgs()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedCreate{}, nil
	}
	return s, err
}

// createUnderGrant is createUnder for an edit's original under the locked
// grant g (#1608, 00130). Under a grant bound to one user, a sealed original
// is read, never opened, as a reply's parent is (sealedUnder): through its
// logical identity and its receipt under exactly this grant, which must
// carry that identity's digest and bind to g's account (receiptBinds).
// Under any other grant it is createUnder, unchanged.
func createUnderGrant(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, createURI, grant string, g grantRow) (storedCreate, error) {
	s, err := createUnder(ctx, tx, peerID, createURI, grant)
	if err != nil || g.target == nil {
		return s, err
	}
	s.sealedRead = true
	s.sealedBound = s.grantReceipt && receiptBinds(g, true, s.grantRecipient)
	return s, nil
}

// parentReading is a reply's parent as read in one statement.
type parentReading struct {
	// rooted: the logical comment exists (applied under some grant).
	rooted bool
	// associated: it is associated with this grant's received post under
	// exactly this grant.
	associated bool
	create     storedCreate
}

// parentUnder reads, inside tx and in one statement, the reply's parent
// parentURI for the grant g (locked by the caller) and its received post
// postID: whether the logical comment exists, its exact association, and
// this grant's delivery of it, a sealed one through its identity and its
// receipt under this grant.
func parentUnder(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, parentURI, grant string, g grantRow, postID uuid.UUID) (parentReading, error) {
	var p parentReading
	err := tx.QueryRow(ctx, `SELECT
		    EXISTS (SELECT 1 FROM federation_received_post_comments rc WHERE rc.peer_id = $1 AND rc.activity_uri = $2),
		    EXISTS (SELECT 1 FROM federation_received_post_comments rc
		             JOIN federation_received_comment_associations a ON a.comment_id = rc.id
		             WHERE rc.peer_id = $1 AND rc.activity_uri = $2 AND a.received_post_id = $4 AND a.grant_activity_uri = $3),
		    `+storedCreateColumns+`
		 FROM (VALUES (1)) AS one (x)
		 LEFT JOIN federation_inbox i ON i.peer_id = $1 AND i.activity_uri = $2 AND i.activity_type = 'Create'
		 `+storedCreateJoins,
		peerID, parentURI, grant, postID).Scan(append([]any{&p.rooted, &p.associated}, p.create.scanArgs()...)...)
	p.create.sealedRead = true
	p.create.sealedBound = p.create.grantReceipt && receiptBinds(g, true, p.create.grantRecipient)
	return p, err
}

// under is what s is under exactly grant and the post objectURI.
func (s storedCreate) under(grant, objectURI string) createState {
	if !s.found {
		return createNotStored
	}
	if s.sealed {
		return s.sealedUnder(grant, objectURI)
	}
	env, err := federation.Unmarshal(s.envelope)
	if err != nil {
		return createUnreadable
	}
	if !federation.IsConversationCreate(env) || env.Object != objectURI {
		return createUnrelated
	}
	// The first delivery's grant: its receipt (00125), else, for a row
	// stored before it, the aa:audience of its stored, authenticated
	// envelope.
	first := federation.ConversationAudience(env)
	if s.receiptGrant != nil {
		first = *s.receiptGrant
	}
	switch {
	case first == grant:
		return createStatus(s.status)
	case s.claimStatus != nil:
		return createStatus(*s.claimStatus)
	}
	return createOtherGrant
}

// sealedUnder is a sealed stored Create under exactly grant and the post
// objectURI, read for a reply's parent only and never opened: by its
// logical identity (00129) and its receipt under this grant, bound to the
// locked grant's account. Nothing under another grant authorises or delays
// it: without this grant's own bound receipt it was never delivered under
// this grant.
func (s storedCreate) sealedUnder(grant, objectURI string) createState {
	if !s.sealedRead || s.identityGrant == nil {
		return createUnreadable
	}
	env, err := federation.Unmarshal(s.envelope)
	if err != nil || env.Type != federation.ActivityCreate || env.Encryption == nil {
		return createUnreadable
	}
	// The outer object is signed with the envelope: the post it comments on.
	if env.Object != objectURI {
		return createUnrelated
	}
	switch {
	case !s.sealedBound:
		return createOtherGrant
	case *s.identityGrant == grant:
		return createStatus(s.status)
	case s.claimStatus != nil:
		return createStatus(*s.claimStatus)
	}
	return createOtherGrant
}

// createStatus maps a stored inbox or claim status.
func createStatus(status string) createState {
	switch status {
	case "processed":
		return createProcessed
	case "rejected", "failed":
		return createRefused
	}
	return createPending
}

// dependencyDecision decides a reply (wait awaiting_parent) or an edit
// (wait awaiting_original, actor the edit's signer) whose dependency
// createURI, stored as s, is not associated under exactly grant and its
// received post of objectURI. rooted reports whether the logical comment
// exists (applied under another grant).
//
//   - The dependency's delivery under exactly this grant is pending: wait
//     for it (bounded as every wait; its apply wakes this grant's waits).
//   - It was rejected or failed: refused.
//   - It was processed yet left no usable association: refused (fail
//     closed). For a reply this is read in the same snapshot as the
//     association (parentUnder), so it is never a concurrent apply.
//   - A known Create of another actor (for an edit), or one that is not a
//     conversation Create of this post: refused.
//   - With the logical comment present, anything else (never delivered
//     under this grant, nothing usable stored) is a dependency under
//     another grant or post: refused.
//   - With no logical comment yet, a dependency not stored, or not
//     delivered under this grant yet, may still arrive under it: wait, as
//     before. A row whose grant cannot be read keeps the earlier rule (its
//     status: refused once rejected or failed, otherwise wait).
//
// A sealed parent with its logical identity is decided the same way, from
// its delivery under exactly this grant (sealedUnder).
func dependencyDecision(s storedCreate, createURI, grant, objectURI, wait string, actor *string, rooted bool) inbox.ConversationDecision {
	what := "the reply's parent"
	if actor != nil {
		what = "the edited comment"
	}
	st := s.under(grant, objectURI)
	if actor != nil && st != createNotStored && st != createUnreadable && s.actor != *actor {
		return refused(federation.InboxStatusConversationInvalid, "the follow-up names a comment of another actor, grant or post")
	}
	switch st {
	case createPending:
		return waiting(wait, createURI)
	case createRefused:
		return refused(federation.InboxStatusConversationInvalid, what+" was refused")
	case createProcessed:
		return refused(federation.InboxStatusConversationInvalid, what+" was applied under this grant but is not associated with its received post")
	case createUnrelated:
		return refused(federation.InboxStatusConversationInvalid, what+" is not a comment on this post")
	}
	if rooted {
		if actor != nil {
			return refused(federation.InboxStatusConversationInvalid, "the follow-up names a comment of another actor, grant or post")
		}
		return refused(federation.InboxStatusConversationInvalid, "the reply's parent is under another post or grant")
	}
	if st == createUnreadable && (s.status == "rejected" || s.status == "failed") {
		return refused(federation.InboxStatusConversationInvalid, what+" was refused")
	}
	return waiting(wait, createURI)
}
