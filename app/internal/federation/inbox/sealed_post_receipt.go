// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Sealed post-record receipt (#1608 prerequisite, spec v1 §16.8, ADR 0108;
// the profile is not advertised).
//
// A sealed (per-recipient encrypted) envelope keeps its members in the
// ciphertext, so the receipt stages that read members in clear never see
// a conversation post record inside it. For the three post records only
// (an aa:Share of a post, a revision of a post, a retraction of a post),
// from a peer that negotiated conversation-1, recognised from the clear
// verb and the clear origin-owned post URI, receipt now opens the envelope
// with the dispatcher's authenticated open (sealedOpener, decrypt.go) and
// admits it on its logical members, by the same member validation,
// admission and repeated-id rules a plaintext delivery meets, plus one
// defensive check: a named grant, applied or pending, must name the local
// account the envelope was opened for, and a pending aa:Share whose
// recipient is not established (sealed without receipt evidence, or
// unreadable) admits nothing. A repeat of an admitted one is decided by
// its stored receipt facts before any condition of a first receipt.
//
// The inbox row keeps the envelope exactly as received, still sealed. The
// derived facts later decisions need and cannot read from the sealed
// bytes are kept in federation_inbox_sealed_post_evidence (00123), written
// in the same transaction as the row: the logical digest, the audience,
// the recipient account and, for a share, its snapshot author and route.
// No content is copied.
//
// Everything else keeps its path: any other sealed envelope, and a
// candidate whose open is refused for good (decided at dispatch with its
// decrypt_failed or invalid_member audit, as before), are stored sealed
// and decided at dispatch. A candidate whose open fails on a temporary key
// or account lookup is not stored, so the sender retries.
//
// At dispatch, a sealed revision or retraction applies only with the
// evidence its receipt wrote, matching the opened envelope again (digest,
// audience, recipient, and the named-grant check); without it, it is
// refused (conversation_invalid). A sealed aa:Share whose aa:post has no
// matching evidence applies its grant as before and stores no snapshot.
//
// A comment Create on a post of the actor's origin is the fourth record
// (#1608, migration 00129): a grant bound to one local account takes a
// comment only sealed to that account, and a peer-wide grant only in clear.
// Its first delivery stores, beside its evidence, the comment's logical
// identity (its digest and first grant, no recipient, no content) and its
// receipt under its grant with the account it was opened for. The same
// logical comment sealed to another named account under that account's
// grant is a secondary claim (conversation_claim.go), compared with that
// identity, never with the first account's evidence or key, so removing
// the first account leaves every other grant's claim decidable.
//
// An edit (Update) or a retraction (Delete) of such a comment, sealed to the
// account of its own named grant, is a fifth and sixth record (00130):
// recognised from the clear verb and the clear object, the comment's Create
// id on the actor's origin, and only when that Create is not stored here
// without authentic conversation evidence (an owner-directed comment keeps
// its follow-ups' path; one first received in clear under a peer-wide grant
// is a conversation original, sealedFollowUpCandidate). Opened with the
// same authenticated open, it is a
// follow-up only by its logical members (IsConversationCommentFollowUp),
// admitted on its grant like a first receipt, and stored with its own
// logical identity and its receipt under its grant naming its account, so
// another named grant's claim of it is decided through that identity.

package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// The kinds of sealed post-record evidence (00123).
const (
	evidenceShare      = "share"
	evidenceRevision   = "revision"
	evidenceRetraction = "retraction"
	evidenceComment    = "comment" // a named sealed comment Create (00129)
	// A named sealed edit (Update) and retraction (Delete) of such a
	// comment (00130).
	evidenceCommentEdit       = "comment_edit"
	evidenceCommentRetraction = "comment_retraction"
	// A named sealed conversation Like of the post and its Undo (00131).
	evidenceLike     = "like"
	evidenceLikeUndo = "like_undo"
)

// namedConversationKind reports whether kind is a named sealed
// conversation activity of its own: a comment's Create (00129), an edit or
// a retraction of it (00130), or a Like of the post or its Undo (00131).
// Each records a logical identity and its receipt under its grant.
func namedConversationKind(kind string) bool {
	switch kind {
	case evidenceComment, evidenceCommentEdit, evidenceCommentRetraction, evidenceLike, evidenceLikeUndo:
		return true
	}
	return false
}

// identityKindFor is the logical identity kind of a named sealed
// conversation activity of type t: the kind its receipt recorded, so a
// stored identity is never read as another activity.
func identityKindFor(t federation.ActivityType) string {
	switch t {
	case federation.ActivityCreate:
		return evidenceComment
	case federation.ActivityUpdate:
		return evidenceCommentEdit
	case federation.ActivityDelete:
		return evidenceCommentRetraction
	case federation.ActivityLike:
		return evidenceLike
	case federation.ActivityUndo:
		return evidenceLikeUndo
	}
	return ""
}

// errSealedOpenUnavailable: a sealed post-record candidate could not be
// opened right now (a temporary key or account lookup failure). Nothing
// is stored; the caller answers so the sender retries.
var errSealedOpenUnavailable = errors.New("inbox: sealed post record cannot be opened now")

// errStoredUnreadable: the stored row of a repeated id cannot be read as
// an envelope (terminal for the repeat, never a lookup failure).
var errStoredUnreadable = errors.New("the stored delivery cannot be read")

// SetSealedPostOpener wires the authenticated open the receipt stages use
// for a sealed post record of conversation-1 (#1608): the dispatcher's own
// resolvers and the receiver's base URL. senderKeyTemporary reports whether
// a senderEncKey error is a temporary lookup failure (answered so the
// sender retries) rather than a definite miss (stored and refused at
// dispatch, as before); nil treats every such error as a definite miss.
// Unwired, every sealed envelope is stored as before and only dispatch
// opens it.
func (h *Handler) SetSealedPostOpener(recipientUserRef RecipientUserRefFunc, senderEncKey SenderEncKeyFunc, senderKeyTemporary func(error) bool,
	rawPool *pgxpool.Pool, localBaseURL func(ctx context.Context) string) {
	h.sealed = &sealedOpener{recipientUserRef: recipientUserRef, senderEncKey: senderEncKey, rawPool: rawPool, localBaseURL: localBaseURL}
	h.sealedSenderKeyTemporary = senderKeyTemporary
}

// temporaryOpenFailure is the lookup error behind an open failure that may
// succeed on a retry: the recipient key read (logErr), the recipient
// resolver failing other than with no such account, or a sender key lookup
// failure the wiring calls temporary. nil for a definite refusal.
func (h *Handler) temporaryOpenFailure(f *openFailure) error {
	switch {
	case f.logErr != nil:
		return f.logErr
	case f.recipientErr != nil && !errors.Is(f.recipientErr, pgx.ErrNoRows):
		return f.recipientErr
	case f.senderErr != nil && h.sealedSenderKeyTemporary != nil && h.sealedSenderKeyTemporary(f.senderErr):
		return f.senderErr
	}
	return nil
}

// sealedPostEvidence is one row of federation_inbox_sealed_post_evidence.
type sealedPostEvidence struct {
	kind         string
	digest       string
	audience     string // a revision's or retraction's aa:audience; "" for a share
	recipientRef int64
	hasSnapshot  bool   // a share carried aa:post
	author       string // that snapshot's attributedTo; "" without one
	scope        string // a share's scope
	targetUser   string // a share's target_user; "" when peer-wide
}

// sealedPostReceipt is a sealed post record opened and admitted at
// receipt: its logical view (members restored, no encryption block) and
// the evidence stored with its row. repeat marks an identical repeat of an
// activity already admitted and stored: answered as a replay, nothing
// stored.
type sealedPostReceipt struct {
	logical  *federation.Envelope
	evidence sealedPostEvidence
	repeat   bool
}

// isSealedPostCandidate reports whether a still-sealed envelope can only
// be read as a conversation post record, a comment on a post or a Like of
// it: an aa:Share, Update, Delete, Create or Like whose clear object is a
// post URI on the actor's own origin, from a peer with conversation-1 in
// effect. A comment on, or a Like of, a local post (a base §7.5.4 Like or
// §7.5.5 Create) names a local object and is never a candidate.
func isSealedPostCandidate(env *federation.Envelope, caps []string) bool {
	if env.Encryption == nil {
		return false
	}
	switch env.Type {
	case federation.ActivityAAShare, federation.ActivityUpdate, federation.ActivityDelete, federation.ActivityCreate, federation.ActivityLike:
	default:
		return false
	}
	if !federation.ConversationInEffect(func(t string) bool { return slices.Contains(caps, t) }) {
		return false
	}
	return federation.IsPostURI(env.Object, federation.OriginOf(env.Actor))
}

// stringMember is env's member k as a string, or "".
func stringMember(env *federation.Envelope, k string) string {
	var v string
	if raw, ok := env.Extra[k]; ok && json.Unmarshal(raw, &v) == nil {
		return v
	}
	return ""
}

// sealedFollowUpCandidate reports whether a still-sealed envelope can only
// be read as a follow-up of a named sealed original: an edit or a
// retraction of a named sealed comment (00130), an Update or a Delete whose
// clear object is the comment's Create id (§7.5.5), or an Undo of a named
// sealed Like (00131), an Undo whose clear object is the Like's id
// (§7.5.4); from a peer with conversation-1 in effect, the object an
// activity id on the actor's own origin. It is not one when this peer's
// original of that id is stored here with no authentic conversation
// evidence (an owner-directed v1 comment or Like): its follow-ups keep their
// existing path exactly. An original stored as a named sealed original of
// its kind (its logical identity), with a conversation receipt (00125: its
// first delivery in clear under a peer-wide grant, or any verified secondary
// claim, a named sealed one included), or applied as a received
// conversation comment or Like, is a conversation original: a follow-up of
// it sealed to a named grant's account takes this receipt path for that
// grant, also when the original was first received in clear (#1608 C3).
// Only what was stored for authenticated deliveries is read, never the new
// envelope's clear members. An original not stored yet leaves it a
// candidate (an early retraction or Undo, or an edit waiting for its
// original); the opened members decide (receiveSealedPost).
func (h *Handler) sealedFollowUpCandidate(ctx context.Context, peer PeerInfo, env *federation.Envelope) (bool, error) {
	if env.Encryption == nil {
		return false, nil
	}
	var originalType, originalKind string
	switch env.Type {
	case federation.ActivityUpdate, federation.ActivityDelete:
		originalType, originalKind = string(federation.ActivityCreate), evidenceComment
	case federation.ActivityUndo:
		originalType, originalKind = string(federation.ActivityLike), evidenceLike
	default:
		return false, nil
	}
	if !federation.ConversationInEffect(func(t string) bool { return slices.Contains(peer.Capabilities, t) }) {
		return false, nil
	}
	if !federation.IsActivityURIOn(env.Object, federation.OriginOf(env.Actor)) {
		return false, nil
	}
	var other bool
	err := h.pool.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_inbox i
		 WHERE i.peer_id = $1 AND i.activity_uri = $2 AND i.activity_type = $3
		   AND NOT EXISTS (SELECT 1 FROM federation_inbox_conversation_identities d WHERE d.inbox_id = i.id AND d.kind = $4)
		   AND NOT EXISTS (SELECT 1 FROM federation_inbox_conversation_receipts r WHERE r.inbox_id = i.id)
		   AND NOT ($3 = 'Like' AND EXISTS (SELECT 1 FROM federation_received_conversation_likes l
		        WHERE l.peer_id = i.peer_id AND l.activity_uri = i.activity_uri))
		   AND NOT ($3 = 'Create' AND EXISTS (SELECT 1 FROM federation_received_post_comments c
		        WHERE c.peer_id = i.peer_id AND c.activity_uri = i.activity_uri)))`,
		peer.ID, env.Object, originalType, originalKind).Scan(&other)
	return !other, err
}

// sealedOpening is a sealed post-record candidate's authenticated open at
// receipt (openSealedPost): the opened envelope, nil when the envelope is
// not a candidate this stage admits or its open is refused for good (it is
// stored sealed and decided at dispatch, as before), or err
// (errSealedOpenUnavailable) when the open failed on a temporary key or
// account lookup.
type sealedOpening struct {
	opened *openedEnvelope
	err    error
}

// openSealedPost opens a sealed post-record candidate with the
// dispatcher's authenticated open: the receipt's key and account lookups,
// some of which may reach the network, made before any storage lock.
func (h *Handler) openSealedPost(ctx context.Context, peer PeerInfo, env *federation.Envelope) sealedOpening {
	if h.sealed == nil {
		return sealedOpening{}
	}
	if !isSealedPostCandidate(env, peer.Capabilities) {
		followUp, err := h.sealedFollowUpCandidate(ctx, peer, env)
		if err != nil {
			h.logErr(ctx, "inbox.sealed_post.follow_up_lookup", err)
			return sealedOpening{err: errSealedOpenUnavailable}
		}
		if !followUp {
			return sealedOpening{}
		}
	}
	opened, fail := h.sealed.open(ctx, env)
	if fail != nil {
		if err := h.temporaryOpenFailure(fail); err != nil {
			h.logErr(ctx, "inbox.sealed_post.open_unavailable", err)
			return sealedOpening{err: errSealedOpenUnavailable}
		}
		// Refused for good: stored sealed and refused at dispatch with
		// the same reason and audit as before, never admitted here.
		return sealedOpening{}
	}
	return sealedOpening{opened: &opened}
}

// receiveSealedPost admits a sealed post-record candidate opened at
// receipt (openSealedPost), for PostInbox and PostInboxBatch alike. It
// returns:
//
//   - nil, nil, nil: not a sealed post record this stage admits; the
//     envelope continues on its existing path (stored sealed, decided at
//     dispatch);
//   - a receipt: admitted; the caller stores the row and its evidence in
//     one transaction (storeReceipt); or, with repeat set, an identical
//     repeat of a stored admitted activity, answered as a replay;
//   - a rejection: refused, terminal, or unavailable when its status is
//     error, exactly as the plaintext admission answers;
//   - an error: transient; nothing is stored and the sender retries.
//
// o is the envelope's open (openSealedPost), made before, so no key lookup
// runs here: a bounded batch opens every envelope before it takes the
// peer's admission lock (batch_pending.go).
func (h *Handler) receiveSealedPost(ctx context.Context, peer PeerInfo, env *federation.Envelope, o sealedOpening) (*sealedPostReceipt, *rejection, error) {
	if o.err != nil {
		return nil, nil, o.err
	}
	if o.opened == nil {
		return nil, nil, nil
	}
	opened := *o.opened
	logical := *env
	logical.Extra = opened.extra
	if logical.Extra == nil {
		logical.Extra = map[string]json.RawMessage{}
	}
	logical.Encryption = nil
	var kind string
	switch {
	case env.Type == federation.ActivityAAShare:
		if stringMember(&logical, federation.MemberObjectKind) != string(federation.ShareObjectKindPost) {
			// Not a share of a post: decided at dispatch as before.
			return nil, nil, nil
		}
		kind = evidenceShare
	case federation.IsConversationPostRevision(&logical):
		kind = evidenceRevision
	case federation.IsConversationPostRetraction(&logical):
		kind = evidenceRetraction
	case federation.IsConversationCreate(&logical):
		// A comment, or a reply, on the post the clear object names.
		kind = evidenceComment
	case federation.IsConversationCommentFollowUp(&logical):
		// An edit or a retraction of the comment whose Create the clear
		// object names (00130).
		kind = evidenceCommentEdit
		if logical.Type == federation.ActivityDelete {
			kind = evidenceCommentRetraction
		}
	case federation.IsConversationLike(&logical):
		// A Like of the post the clear object names (00131).
		kind = evidenceLike
	case federation.IsConversationLikeUndo(&logical):
		// An Undo of the Like whose id the clear object names (00131).
		kind = evidenceLikeUndo
	default:
		// Not a post record of the profile: decided at dispatch as before.
		return nil, nil, nil
	}
	// The logical members against their v1 schema and the negotiated
	// profiles, as dispatch checks them after decryption.
	if err := federation.ValidateMembers(&logical, h.memberContext(ctx, peer)); err != nil {
		rej := memberRejection(err)
		return nil, &rej, nil
	}
	digest, err := federation.ConversationLogicalDigest(&logical)
	if err != nil {
		return nil, convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest, err.Error()), nil
	}
	ev := sealedPostEvidence{kind: kind, digest: digest, recipientRef: opened.recipientRef}
	if kind == evidenceShare {
		ev.scope, ev.targetUser = stringMember(&logical, federation.MemberScope), stringMember(&logical, federation.MemberTargetUser)
		if ev.scope == "" {
			return nil, convReject(federation.InboxStatusInvalidMember, http.StatusBadRequest, "a sealed aa:Share without a scope"), nil
		}
		if raw, ok := logical.Extra[federation.MemberPost]; ok {
			snap, err := federation.ParsePostSnapshot(raw, logical.Object, federation.OriginOf(logical.Actor))
			if err != nil {
				return nil, convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest, err.Error()), nil
			}
			ev.hasSnapshot, ev.author = true, snap.AttributedTo
		}
	} else {
		ev.audience = federation.ConversationAudience(&logical)
	}
	// A repeat of an activity of this profile already admitted and stored
	// is decided by its durable receipt facts (peer, logical digest,
	// audience, authenticated recipient) before any condition of a first
	// receipt: an identical repeat is a replay whatever its grant became
	// since (ended, expired, rescoped), a conflicting one is refused, and
	// nothing replaces the stored facts. Any other repeat keeps its own
	// path (stage 7, or the insert's uniqueness conflict on a race).
	//
	// A comment repeated under another grant (repeatSecondGrant) is that
	// grant's own claim: it is admitted below on its own grant like a first
	// receipt, and its insert then meets the stored id, where intake stores
	// the claim (repeatedDelivery).
	if federation.IsConversationActivity(&logical) {
		if found, rej := h.priorRepeat(ctx, peer.ID, &logical, &ev.recipientRef); rej != nil {
			if !namedConversationKind(kind) || rej.repeat != repeatSecondGrant {
				return nil, rej, nil
			}
		} else if found {
			return &sealedPostReceipt{logical: &logical, evidence: ev, repeat: true}, nil, nil
		}
	}
	if kind != evidenceShare {
		if rej := h.admitConversation(ctx, peer.ID, &logical, true); rej != nil {
			return nil, rej, nil
		}
	}
	if rej := h.sealedRecipientRefusal(ctx, peer.ID, kind, &logical, opened); rej != nil {
		return nil, rej, nil
	}
	return &sealedPostReceipt{logical: &logical, evidence: ev}, nil, nil
}

// sealedRecipientRefusal is the recipient check of a sealed post record or
// comment: a named association is never reached through another local
// account's envelope. A share's target_user, when present, must be the
// account it was opened for. A revision's or retraction's grant, when
// applied and bound to a user, must be bound to that account; when still
// pending, its admitted aa:Share's target_user, if any, must name it. A
// comment's grant must be bound to that account, applied or pending: a
// peer-wide grant takes a comment only in clear.
func (h *Handler) sealedRecipientRefusal(ctx context.Context, peerID uuid.UUID, kind string, logical *federation.Envelope, opened openedEnvelope) *rejection {
	refuse := func(msg string) *rejection {
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity, msg)
	}
	unavailable := convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	if kind == evidenceShare {
		if t := stringMember(logical, federation.MemberTargetUser); t != "" && t != opened.recipientActor {
			return refuse("the sealed aa:Share names another recipient than the account it is sealed to")
		}
		return nil
	}
	audience := federation.ConversationAudience(logical)
	var target *string
	var recipient *int64
	err := h.pool.db.QueryRow(ctx, `SELECT target_user_uri, recipient_user_ref FROM federation_inbound_grants
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, peerID, audience).Scan(&target, &recipient)
	switch {
	case err == nil:
		if target != nil && (recipient == nil || *recipient != opened.recipientRef) {
			return refuse("the grant aa:audience names is bound to another account than the one this delivery is sealed to")
		}
		if namedConversationKind(kind) && target == nil {
			return refuse("a named sealed delivery needs a grant bound to the account it is sealed to")
		}
		return nil
	case !errors.Is(err, pgx.ErrNoRows):
		return unavailable
	}
	t, known, err := admittedShareTarget(ctx, h.pool.db, peerID, audience)
	if err != nil {
		return unavailable
	}
	if !known {
		// The pending grant's recipient is not established: a sealed
		// aa:Share without receipt evidence, or one that cannot be read.
		return refuse("aa:audience names no admitted aa:Share of this peer for this post")
	}
	if t != "" && t != opened.recipientActor {
		return refuse("the pending aa:Share aa:audience names another account than the one this delivery is sealed to")
	}
	if namedConversationKind(kind) && t == "" {
		return refuse("a named sealed delivery needs a grant bound to the account it is sealed to")
	}
	return nil
}

// admittedShareTarget is the target_user of this peer's admitted aa:Share
// activityURI ("" when peer-wide), read from its stored envelope when in
// clear and from its receipt evidence when sealed. known is false when
// that recipient is not established: no such aa:Share, a sealed one
// without receipt evidence, or a stored envelope that cannot be read. A
// lookup failure is an error.
func admittedShareTarget(ctx context.Context, q DBTX, peerID uuid.UUID, activityURI string) (target string, known bool, err error) {
	var envelope []byte
	var sealed, evidence bool
	var t *string
	err = q.QueryRow(ctx, `SELECT i.envelope_json, i.envelope_json ? 'encryption', e.inbox_id IS NOT NULL, e.share_target_user_uri
		 FROM federation_inbox i
		 LEFT JOIN federation_inbox_sealed_post_evidence e ON e.inbox_id = i.id AND e.kind = 'share'
		 WHERE i.peer_id = $1 AND i.activity_uri = $2 AND i.activity_type = 'aa:Share' AND i.status <> 'rejected'`,
		peerID, activityURI).Scan(&envelope, &sealed, &evidence, &t)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if sealed {
		if !evidence {
			return "", false, nil
		}
		if t != nil {
			return *t, true, nil
		}
		return "", true, nil
	}
	share, uerr := federation.Unmarshal(envelope)
	if uerr != nil {
		return "", false, nil
	}
	return stringMember(share, federation.MemberTargetUser), true, nil
}

// receiptAdmission is the conversation-1 admission of one delivery at
// receipt, shared by PostInbox and PostInboxBatch: a sealed post record is
// opened and admitted on its logical members (receiveSealedPost); a
// plaintext conversation activity is admitted as before
// (admitConversation). o is the envelope's sealed open (openSealedPost),
// made before. A nil receipt with no rejection and no error means the
// delivery continues on its existing path.
func (h *Handler) receiptAdmission(ctx context.Context, peer PeerInfo, env *federation.Envelope, o sealedOpening) (*sealedPostReceipt, *rejection, error) {
	if sealed, rej, err := h.receiveSealedPost(ctx, peer, env, o); sealed != nil || rej != nil || err != nil {
		return sealed, rej, err
	}
	if federation.IsConversationCreate(env) || federation.IsConversationCommentFollowUp(env) ||
		federation.IsConversationPostRevision(env) || federation.IsConversationPostRetraction(env) ||
		federation.IsConversationLike(env) || federation.IsConversationLikeUndo(env) {
		if rej := h.admitConversation(ctx, peer.ID, env, false); rej != nil {
			return nil, rej, nil
		}
	}
	return nil, nil, nil
}

// storeReceipt inserts the inbox row, and for an admitted sealed post
// record its evidence in the same transaction: both or neither. A
// duplicate activity id is the insert's unique violation, with nothing
// stored, so a repeat never replaces the evidence of the first.
//
// plain is the receipt of a newly stored plaintext conversation activity
// (conversation_receipt.go, 00125), written in the same transaction too.
//
// When ctx reserves a pending slot (conversation_pending.go) and the row is
// dependent conversation work, the peer's admission lock is taken before
// the insert and the pending bound is checked in the same transaction,
// after the row and its receipt or evidence are written: over the bound,
// it is ErrPendingBound and nothing is stored (the row's worker wake, sent
// on commit, is never sent). A duplicate id fails the insert first, so a
// replay never meets the bound. Inside a bounded batch (h bound to its
// transaction) every write is a savepoint, so a duplicate id never aborts
// the batch's transaction.
func (h *Handler) storeReceipt(ctx context.Context, params InsertInboxParams, sealed *sealedPostReceipt, plain *conversationReceipt) (FederationInbox, error) {
	_, reserving := pendingReservation(ctx)
	reserve := reserving && dependentReceipt(params.ActivityType, params.EnvelopeJson, sealed, plain)
	if sealed == nil && plain == nil && !reserve && !h.boundTx() {
		return h.pool.InsertInbox(ctx, params)
	}
	peerID := uuid.UUID(params.PeerID.Bytes)
	var row FederationInbox
	err := h.inWriteTx(ctx, func(tx pgx.Tx) error {
		// The peer's admission lock comes before the insert, in the one
		// order every bounded writer uses (conversation_pending.go).
		if reserve {
			if err := lockPeerAdmission(ctx, tx, peerID); err != nil {
				return err
			}
		}
		var err error
		if row, err = h.pool.WithTx(tx).InsertInbox(ctx, params); err != nil {
			return err
		}
		if err := insertReceiptEvidence(ctx, tx, row.ID, sealed, plain); err != nil {
			return err
		}
		if reserve {
			return checkPendingBound(ctx, tx, peerID)
		}
		return nil
	})
	return row, err
}

// insertReceiptEvidence writes, inside tx, what a newly stored row's
// receipt records: a plaintext conversation activity's receipt (00125), or
// an admitted sealed post record's evidence (00123); nothing for neither. A
// sealed comment, or an edit or a retraction of it, also records its
// logical identity (its own kind) and its receipt under its grant with the
// account it was opened for (00129, 00130).
func insertReceiptEvidence(ctx context.Context, tx pgx.Tx, inboxID pgtype.UUID, sealed *sealedPostReceipt, plain *conversationReceipt) error {
	if sealed == nil {
		if plain == nil {
			return nil
		}
		return insertConversationReceipt(ctx, tx, inboxID, plain)
	}
	ev := sealed.evidence
	var audience, author, scope, target *string
	var hasSnapshot *bool
	if ev.kind == evidenceShare {
		hasSnapshot, scope = &ev.hasSnapshot, &ev.scope
		if ev.author != "" {
			author = &ev.author
		}
		if ev.targetUser != "" {
			target = &ev.targetUser
		}
	} else {
		audience = &ev.audience
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_inbox_sealed_post_evidence
		 (inbox_id, kind, logical_digest, audience_activity_uri, recipient_user_ref,
		  share_has_snapshot, snapshot_author_uri, share_scope, share_target_user_uri)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		inboxID, ev.kind, ev.digest, audience, ev.recipientRef, hasSnapshot, author, scope, target); err != nil {
		return err
	}
	if !namedConversationKind(ev.kind) {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_inbox_conversation_identities
		 (inbox_id, kind, logical_digest, first_grant_activity_uri) VALUES ($1, $2, $3, $4)`,
		inboxID, ev.kind, ev.digest, ev.audience); err != nil {
		return err
	}
	return insertConversationReceipt(ctx, tx, inboxID, sealed.receipt())
}

// receipt is a named sealed comment's, or its follow-up's, receipt under
// its own grant: the logical digest and the account it was opened for
// (00125, 00129, 00130).
func (r *sealedPostReceipt) receipt() *conversationReceipt {
	recipient := r.evidence.recipientRef
	return &conversationReceipt{grant: r.evidence.audience, digest: r.evidence.digest, recipient: &recipient}
}

// repeatFor is what a duplicate activity id is compared as: the logical
// view and recipient of an admitted sealed post record, or the envelope as
// received (no recipient).
func repeatFor(env *federation.Envelope, sealed *sealedPostReceipt) (*federation.Envelope, *int64) {
	if sealed != nil {
		return sealed.logical, &sealed.evidence.recipientRef
	}
	return env, nil
}

// storedLogical is what the stored row of activityURI shows the
// repeated-id comparison: its peer, and whether it is an activity of this
// profile with its logical digest, audience and sealed recipient. A sealed
// comment is read through its logical identity (00129): its first grant and
// digest, and the account its first receipt under that grant names (nil
// once that account and its receipt are gone, so no repeat under that
// grant matches again). Another sealed row is read through its receipt
// evidence; a sealed row without either is not an activity of this
// profile.
type storedLogical struct {
	peerID       uuid.UUID
	conversation bool
	digest       string
	audience     string
	recipient    *int64
}

func (h *Handler) readStoredLogical(ctx context.Context, activityURI string) (storedLogical, error) {
	var s storedLogical
	var envelope []byte
	var sealed bool
	var kind, digest, audience *string
	var hasSnapshot *bool
	var receiptGrant, receiptDigest *string
	var identityDigest, identityGrant *string
	var firstRecipient *int64
	// A plaintext row's receipt (00125) is read under the row's own
	// aa:audience, the grant its first delivery named; a sealed comment's
	// under the first grant its identity records.
	err := h.pool.db.QueryRow(ctx, `SELECT i.peer_id, i.envelope_json, i.envelope_json ? 'encryption',
		        e.kind, e.logical_digest, e.audience_activity_uri, e.recipient_user_ref, e.share_has_snapshot,
		        r.grant_activity_uri, r.logical_digest,
		        d.logical_digest, d.first_grant_activity_uri, fr.recipient_user_ref
		 FROM federation_inbox i
		 LEFT JOIN federation_inbox_sealed_post_evidence e ON e.inbox_id = i.id
		 LEFT JOIN federation_inbox_conversation_receipts r ON r.inbox_id = i.id AND r.grant_activity_uri = i.envelope_json->>'aa:audience'
		 LEFT JOIN federation_inbox_conversation_identities d ON d.inbox_id = i.id
		 LEFT JOIN federation_inbox_conversation_receipts fr ON fr.inbox_id = i.id AND fr.grant_activity_uri = d.first_grant_activity_uri
		 WHERE i.activity_uri = $1`, activityURI).Scan(&s.peerID, &envelope, &sealed, &kind, &digest, &audience, &s.recipient, &hasSnapshot,
		&receiptGrant, &receiptDigest, &identityDigest, &identityGrant, &firstRecipient)
	if err != nil {
		return storedLogical{}, err
	}
	if sealed && identityDigest != nil && identityGrant != nil {
		s.conversation, s.digest, s.audience, s.recipient = true, *identityDigest, *identityGrant, firstRecipient
		return s, nil
	}
	if sealed {
		if kind == nil || digest == nil {
			s.recipient = nil
			return s, nil
		}
		s.conversation = *kind != evidenceShare || (hasSnapshot != nil && *hasSnapshot)
		s.digest = *digest
		if audience != nil {
			s.audience = *audience
		}
		return s, nil
	}
	if receiptGrant != nil && receiptDigest != nil {
		// The first delivery's receipt: written only for an activity of
		// this profile, with the digest computed when it was admitted.
		s.conversation, s.digest, s.audience = true, *receiptDigest, *receiptGrant
		return s, nil
	}
	// Stored before 00125: compared from its stored envelope, as before.
	senv, err := federation.Unmarshal(envelope)
	if err != nil {
		return storedLogical{}, fmt.Errorf("%w: %v", errStoredUnreadable, err)
	}
	s.conversation = federation.IsConversationActivity(senv)
	if s.conversation {
		if s.digest, err = federation.ConversationLogicalDigest(senv); err != nil {
			return storedLogical{}, fmt.Errorf("%w: it has no logical form: %v", errStoredUnreadable, err)
		}
	}
	s.audience = federation.ConversationAudience(senv)
	return s, nil
}

// sealedPostAtDispatch decides, after decryption and member validation, a
// sealed delivery of a conversation post record against the evidence its
// receipt wrote. recipientRef is the account the dispatcher opened it for.
//
//   - A revision or a retraction of a post needs its evidence: the same
//     kind, the logical digest of the envelope opened now, the same
//     aa:audience and recipient, and, when its grant is applied and bound
//     to a user, that user. Otherwise it is refused (decided true,
//     conversation_invalid), and nothing of it applies.
//   - An aa:Share of a post carrying aa:post needs evidence of a share with
//     a snapshot, the same digest and recipient; otherwise its aa:post is
//     dropped from env, so the grant applies as before and no snapshot is
//     stored.
//   - A comment Create needs its logical identity (00129) and its receipt
//     under its first grant: the digest of the envelope opened now, the
//     same aa:audience, and the account it was opened for; when its grant
//     is applied, a grant bound to exactly that account. Otherwise it is
//     refused (decided true, conversation_invalid). A sealed comment stored
//     without that identity is never read as one.
//   - An edit or a retraction of a named sealed comment (00130), and a
//     named sealed Like or its Undo (00131), are decided as a comment
//     Create is, through its own logical identity, which must be of its own
//     kind (an identity is never read as another activity).
//   - Anything else is left to its handler (decided false).
//
// A lookup failure is decided as OutcomeFailed, retried like any other.
func (d *Dispatcher) sealedPostAtDispatch(ctx context.Context, row FederationInbox, env *federation.Envelope, peerID uuid.UUID, recipientRef int64) (decided bool, outcome DispatchOutcome, reason federation.InboxStatus, err error) {
	if namedSealedActivity(env) {
		return d.sealedNamedAtDispatch(ctx, row, env, peerID, recipientRef)
	}
	revision, retraction := federation.IsConversationPostRevision(env), federation.IsConversationPostRetraction(env)
	share := env.Type == federation.ActivityAAShare && federation.IsBootstrapShare(env) &&
		federation.IsPostURI(env.Object, federation.OriginOf(env.Actor))
	if !revision && !retraction && !share {
		return false, 0, "", nil
	}
	var kind, digest string
	var audience *string
	var recipient int64
	var hasSnapshot *bool
	qerr := d.pool.db.QueryRow(ctx, `SELECT kind, logical_digest, audience_activity_uri, recipient_user_ref, share_has_snapshot
		 FROM federation_inbox_sealed_post_evidence WHERE inbox_id = $1`, row.ID).Scan(&kind, &digest, &audience, &recipient, &hasSnapshot)
	found := qerr == nil
	if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
		return true, OutcomeFailed, "", fmt.Errorf("sealed post evidence: %w", qerr)
	}
	now, derr := federation.ConversationLogicalDigest(env)
	matches := found && derr == nil && digest == now && recipient == recipientRef
	if share {
		if !matches || kind != evidenceShare || hasSnapshot == nil || !*hasSnapshot {
			delete(env.Extra, federation.MemberPost)
		}
		return false, 0, "", nil
	}
	want := evidenceRevision
	if retraction {
		want = evidenceRetraction
	}
	matches = matches && kind == want && audience != nil && *audience == federation.ConversationAudience(env)
	if matches {
		var target *string
		var bound *int64
		gerr := d.pool.db.QueryRow(ctx, `SELECT target_user_uri, recipient_user_ref FROM federation_inbound_grants
			 WHERE peer_id = $1 AND grant_activity_uri = $2`, peerID, *audience).Scan(&target, &bound)
		switch {
		case gerr == nil:
			matches = target == nil || (bound != nil && *bound == recipientRef)
		case !errors.Is(gerr, pgx.ErrNoRows):
			return true, OutcomeFailed, "", fmt.Errorf("sealed post grant: %w", gerr)
		}
	}
	if matches {
		return false, 0, "", nil
	}
	_, _ = d.pool.db.Exec(ctx, `DELETE FROM federation_conversation_waits WHERE inbox_id = $1`, row.ID)
	return true, OutcomeRejected, federation.InboxStatusConversationInvalid,
		fmt.Errorf("%w: a sealed conversation delivery is applied only with the matching evidence of its authenticated receipt", federation.ErrConversationInvalid)
}

// sealedNamedAtDispatch is sealedPostAtDispatch for a named sealed
// conversation activity (namedSealedActivity: a comment Create, edit or
// retraction, or a Like or its Undo): decided false (left to its handler) only when
// its stored logical identity (of its own kind), its receipt under its
// first grant and the grant itself agree with the envelope opened now and
// the account it was opened for. A retraction's or an Undo's grant may
// have ended since; it is still bound to that account.
func (d *Dispatcher) sealedNamedAtDispatch(ctx context.Context, row FederationInbox, env *federation.Envelope, peerID uuid.UUID, recipientRef int64) (decided bool, outcome DispatchOutcome, reason federation.InboxStatus, err error) {
	audience := federation.ConversationAudience(env)
	var digest, firstGrant, kind string
	var recipient *int64
	qerr := d.pool.db.QueryRow(ctx, `SELECT d.logical_digest, d.first_grant_activity_uri, d.kind, r.recipient_user_ref
		 FROM federation_inbox_conversation_identities d
		 LEFT JOIN federation_inbox_conversation_receipts r ON r.inbox_id = d.inbox_id AND r.grant_activity_uri = d.first_grant_activity_uri
		 WHERE d.inbox_id = $1`, row.ID).Scan(&digest, &firstGrant, &kind, &recipient)
	if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
		return true, OutcomeFailed, "", fmt.Errorf("sealed named identity: %w", qerr)
	}
	now, derr := federation.ConversationLogicalDigest(env)
	matches := qerr == nil && derr == nil && digest == now && firstGrant == audience && recipient != nil && *recipient == recipientRef &&
		kind == identityKindFor(env.Type)
	if matches {
		var target *string
		var bound *int64
		gerr := d.pool.db.QueryRow(ctx, `SELECT target_user_uri, recipient_user_ref FROM federation_inbound_grants
			 WHERE peer_id = $1 AND grant_activity_uri = $2`, peerID, audience).Scan(&target, &bound)
		switch {
		case gerr == nil:
			// Applied: bound to exactly this account. Not applied yet: its
			// aa:Share was bound at receipt; the receiver waits for it and
			// checks the binding again under the grant's lock.
			matches = target != nil && bound != nil && *bound == recipientRef
		case !errors.Is(gerr, pgx.ErrNoRows):
			return true, OutcomeFailed, "", fmt.Errorf("sealed named grant: %w", gerr)
		}
	}
	if matches {
		return false, 0, "", nil
	}
	_, _ = d.pool.db.Exec(ctx, `DELETE FROM federation_conversation_waits WHERE inbox_id = $1`, row.ID)
	return true, OutcomeRejected, federation.InboxStatusConversationInvalid,
		fmt.Errorf("%w: a named sealed delivery is applied only with the matching identity and receipt of its authenticated delivery, under a grant bound to the account it is sealed to", federation.ErrConversationInvalid)
}
