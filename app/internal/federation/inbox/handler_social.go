// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// REAL per-verb handlers for Like, Undo of a Like (#1572) and
// Create(Note as comment) per the §5.5 Q1 lock-in. Every other verb is
// rejected as unsupported_activity (registry.go, #1569). Phase
// 1.22.D-a-4-dispatch.
//
// # Authority before any write (#1570)
//
// The SocialPoster authorises each write inside the transaction that
// makes it (boot wires shares.Registry.AuthorizeInboundWrite): the verb
// and target kind are supported, the target exists and is not deleted,
// and a live share of this instance admits this peer's actor at the
// verb's scope (Like: view; comment: comment). It answers with the
// typed ErrUnknownObject or ErrUnsharedObject, which become the row's
// unknown_object / unshared_object reject reasons; any other error is a
// retryable failure and never a write. The sender's answer was given at
// receipt (202, or the stored row's 200 for a duplicate) and does not
// depend on any of this, so no outcome tells an unauthorised peer
// whether a private target exists. The actor cache is refreshed only
// after an authorised write, and notifications fire only after its
// commit.
//
// # Cross-package contract
//
// SocialPoster is the small interface the social package
// implements + this dispatcher consumes. Keeps the import edge
// one-directional (social does not import federation/inbox) so
// the existing notifications cycle (notifications imports
// social) is unaffected.

package inbox

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// SocialPoster is the contract the dispatch handlers use to
// reach back into the social package. Boot wires the methods
// to social.Handler equivalents.
type SocialPoster interface {
	// InsertRemoteLike persists an inbound Like from a remote
	// actor on a local target. Idempotent via the partial
	// UNIQUE index — a retried delivery lands as no-op.
	// Returns true when a new row was inserted, false on
	// idempotent no-op. Also fires the local notification
	// for the post author (when the target is a post) — the
	// existing emitter handles the remote-actor display path.
	//
	// activityURI is the Like's signed id: the Like is bound to it
	// (#1572), so a later Undo naming it retracts exactly this Like.
	InsertRemoteLike(ctx context.Context, targetKind string, targetID uuid.UUID, peerID uuid.UUID, actorURI, activityURI string) (inserted bool, err error)

	// UndoRemoteLike applies an inbound Undo of a Like (#1572): it
	// retracts the Like with the same peer, actor and id, or stores a
	// tombstone when there is none. It needs no share. Any error is
	// retryable; it never refuses.
	UndoRemoteLike(ctx context.Context, in RemoteUndoLikeInput) (removed bool, err error)

	// DeleteRemoteComment applies an inbound Delete of a comment
	// (#1572): it soft-deletes the comment with the same peer, actor and
	// Create id, or stores a tombstone when there is none. It needs no
	// share. Any error is retryable; it never refuses.
	DeleteRemoteComment(ctx context.Context, in RemoteDeleteCommentInput) (deleted bool, err error)

	// UpdateRemoteComment applies an inbound edit of a comment (#1572):
	// the comment with the same peer, actor and Create id takes the new
	// content when this edit is newer than the one it shows, a deleted
	// comment is never edited, and an edit whose Create has not arrived
	// is kept for it. The edit needs a live share at comment scope, so it
	// may answer ErrUnknownObject or ErrUnsharedObject; any other error is
	// retryable.
	UpdateRemoteComment(ctx context.Context, in RemoteUpdateCommentInput) (applied bool, err error)

	// InsertRemoteComment persists an inbound Create(Note) from
	// a remote actor on a local target. Idempotent via
	// activity_uri UNIQUE — a retried delivery returns the
	// existing row's ID without firing the notification a
	// second time.
	InsertRemoteComment(ctx context.Context, in RemoteCommentInput) (commentID uuid.UUID, alreadyExisted bool, err error)
}

// RemoteUndoLikeInput is the typed argument of UndoRemoteLike: the
// Undo's authenticated peer and actor, the Like id it names (its
// object, on the actor's origin) and its own id.
type RemoteUndoLikeInput struct {
	PeerID          uuid.UUID
	ActorURI        string
	LikeActivityURI string
	UndoActivityURI string
}

// RemoteDeleteCommentInput is the typed argument of DeleteRemoteComment:
// the Delete's authenticated peer and actor, the comment's Create id it
// names (its object, on the actor's origin) and its own id.
type RemoteDeleteCommentInput struct {
	PeerID            uuid.UUID
	ActorURI          string
	CreateActivityURI string
	DeleteActivityURI string
}

// RemoteUpdateCommentInput is the typed argument of UpdateRemoteComment:
// the Update's authenticated peer and actor, the comment's Create id it
// names (its object), its own id, the new content and its signed
// published time (the order key, spec v1 §7.5.5).
type RemoteUpdateCommentInput struct {
	PeerID            uuid.UUID
	ActorURI          string
	CreateActivityURI string
	UpdateActivityURI string
	Content           string
	Published         time.Time
}

// RemoteCommentInput is the typed argument shape for an inbound
// comment. The dispatcher extracts these from the envelope payload
// and the SocialPoster does the domain write.
type RemoteCommentInput struct {
	TargetKind string
	TargetID   uuid.UUID
	ParentID   *uuid.UUID // nil = top-level (or ParentActivityURI)
	// ParentActivityURI names the parent by the Create activity id of a
	// comment that was itself federated (spec v1 §7.5.5, #1604); the
	// write finds it among this target's comments by activity_uri.
	ParentActivityURI string
	PeerID            uuid.UUID
	ActorURI          string
	ActivityURI       string
	Body              string
}

// EncryptionKeyInline is the parsed aa:encryptionPublicKey block
// from an inbound envelope's Extra map. Nil at the upsert
// boundary when the envelope didn't carry the block (pre-1.22.I-c
// peer, or a system-generated activity without an attributable
// user). Validated at parse time — PublicKey is always 32 bytes
// when non-nil; Version is always >= 1.
type EncryptionKeyInline struct {
	PublicKey []byte
	Version   int32
	// Verified is the actor key stage 10b verified the envelope
	// under, as the inbox row stored it at receipt (#1581, ADR 0105,
	// proposed). Nil when the row has no complete, valid stored pair.
	// It is carried to the upserter beside the parsed key and nothing
	// reads it yet.
	Verified *VerifiedKeySnapshot
}

// VerifiedKeySnapshot is the stored stage 10b capture of one inbox
// row (00112), copied as it was persisted: never derived from the
// envelope, a later lookup or the current time.
type VerifiedKeySnapshot struct {
	// SigningKey is the pinned Ed25519 public key (32 octets) the
	// envelope's signature verified under.
	SigningKey []byte
	// Lifetime is the federation_remote_actors.key_lifetime of the
	// actor row that key was read from; at least 1.
	Lifetime int64
	// PeerID is the peer that delivered the envelope.
	PeerID uuid.UUID
	// ReceivedAt is the inbox row's receipt time.
	ReceivedAt time.Time
}

// verifiedKeySnapshot copies the stored capture of row, or returns
// nil when there is none to carry: both columns NULL (rows stored
// before 00112, by an older binary, or recorded as unsupported), a
// pair that is incomplete or out of shape, or a row whose peer or
// receipt time is missing or is not the dispatching peer.
func verifiedKeySnapshot(row FederationInbox, peerID uuid.UUID) *VerifiedKeySnapshot {
	if row.VerifiedKeyLifetime == nil || *row.VerifiedKeyLifetime < 1 ||
		len(row.VerifiedSigningKey) != ed25519.PublicKeySize ||
		!row.PeerID.Valid || uuid.UUID(row.PeerID.Bytes) != peerID ||
		!row.ReceivedAt.Valid {
		return nil
	}
	return &VerifiedKeySnapshot{
		SigningKey: bytes.Clone(row.VerifiedSigningKey),
		Lifetime:   *row.VerifiedKeyLifetime,
		PeerID:     peerID,
		ReceivedAt: row.ReceivedAt.Time,
	}
}

// RemoteActorUpserter is the contract for the remote-actor
// display cache + encryption-key store. Boot wires it to
// federation/remote's Upserter, which composes the display-info
// upsert with federation/remote.Handler.SetEncryptionKey when
// EncKey is non-nil. The dispatch handlers call it on every
// inbound activity so display fields refresh + the latest
// advertised key lands in federation_remote_actors.
type RemoteActorUpserter interface {
	Upsert(ctx context.Context,
		actorURI string,
		peerID uuid.UUID,
		displayName, avatarURL string,
		encKey *EncryptionKeyInline,
	) error
}

// SetRegistry replaces the per-verb handler map. Used at boot
// AFTER construction so handlers that need a back-reference to
// the dispatcher (LikeHandler, CommentHandler) can be built
// against the constructed instance.
func (d *Dispatcher) SetRegistry(reg map[federation.ActivityType]HandlerFn) {
	d.registry = reg
}

// SetSocialPoster wires the social-side contract. nil-safe:
// when not wired, Like + Comment handlers return OutcomeFailed
// with a clear error so misconfiguration is loud.
func (d *Dispatcher) SetSocialPoster(s SocialPoster) {
	d.social = s
}

// SetRemoteActorUpserter wires the actor-cache contract.
// nil-safe: when not wired, handlers skip the upsert (display
// info falls back to the actor_uri itself in the UI).
func (d *Dispatcher) SetRemoteActorUpserter(u RemoteActorUpserter) {
	d.actorCache = u
}

// LikeHandler is the inbound-Like handler per §5.5 Q1. Takes the
// target object from the inbox row's pre-extracted
// object_kind/object_id, has the SocialPoster authorise and insert
// the Like row scoped to the sending peer + actor in one transaction,
// then refreshes the remote-actor display row.
//
// Idempotency: the social-side INSERT uses ON CONFLICT DO
// NOTHING via the partial UNIQUE likes_remote_uniq_idx — a
// retried delivery lands as no-op.
//
// Returns OutcomeRejected with unknown_object if the inbox row
// didn't classify a target object (rare — the inbox already
// host-checked + URL-shaped it).
//
// A Like carrying aa:audience is a conversation-1 Like (#1608, spec v1
// §16.8): the peer's like of the post it shared, never of a local object.
// It is handed to the conversation receiver before anything here reads a
// local target, and never reaches the SocialPoster, the local likes or
// their notifications.
func LikeHandler(d *Dispatcher) HandlerFn {
	return func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, peerURL string, row FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		if federation.IsConversationLike(env) {
			return d.conversationComment(ctx, env, peerID, row)
		}
		if d.social == nil {
			return OutcomeFailed, "", uuid.UUID{}, errors.New("LikeHandler: SocialPoster not wired")
		}
		if !row.ObjectID.Valid || row.ObjectKind == nil {
			return OutcomeRejected, federation.InboxStatusUnknownObject, uuid.UUID{},
				errors.New("Like activity missing object reference")
		}
		targetID := uuid.UUID(row.ObjectID.Bytes)
		_, err := d.social.InsertRemoteLike(ctx, *row.ObjectKind, targetID, peerID, env.Actor, env.ID)
		if outcome, reason, ok := writeRefusal(err); ok {
			return outcome, reason, uuid.UUID{}, err
		}
		// Authorised and written: now refresh the remote-actor
		// display cache (best-effort).
		d.upsertActorBestEffort(ctx, env, peerID, row)
		return OutcomeProcessed, "", uuid.UUID{}, nil
	}
}

// UndoHandler is the inbound handler for an Undo of a Like (#1572, spec
// v1 §7.5.4). ValidateMembers admitted it as exactly that: object_type
// "Like" and an object that is an activity URI on the actor's own
// origin, checked at receipt and again here after decryption; every
// other Undo is unsupported_activity and never reaches this handler.
//
// The object is the Like's id on the SENDER, never a local object, so
// the row carries no object reference. The retraction is bound to the
// row's authenticated peer and the envelope's verified actor: it
// matches only that actor's own Like with that id, needs no live share
// (it withdraws the actor's earlier contribution, §7.1), and is
// processed the same way whether or not the Like exists, was already
// undone or belongs to someone else. A database error is retryable.
//
// An Undo carrying aa:audience undoes a conversation-1 Like (#1608, spec
// v1 §16.8): it is handed to the conversation receiver, which applies it to
// that Like's exact grant association only, and never reaches the
// SocialPoster or a local Like.
func UndoHandler(d *Dispatcher) HandlerFn {
	return func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, peerURL string, row FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		if federation.IsConversationLikeUndo(env) {
			return d.conversationComment(ctx, env, peerID, row)
		}
		if d.social == nil {
			return OutcomeFailed, "", uuid.UUID{}, errors.New("UndoHandler: SocialPoster not wired")
		}
		if env.Object == "" || env.Actor == "" || env.ID == "" {
			return OutcomeRejected, federation.InboxStatusInvalidMember, uuid.UUID{},
				errors.New("Undo activity missing object, actor or id")
		}
		if _, err := d.social.UndoRemoteLike(ctx, RemoteUndoLikeInput{
			PeerID:          peerID,
			ActorURI:        env.Actor,
			LikeActivityURI: env.Object,
			UndoActivityURI: env.ID,
		}); err != nil {
			return OutcomeFailed, "", uuid.UUID{}, err
		}
		d.upsertActorBestEffort(ctx, env, peerID, row)
		return OutcomeProcessed, "", uuid.UUID{}, nil
	}
}

// DeleteHandler is the inbound handler for a Delete of a comment (#1572,
// spec v1 §7.5.5). ValidateMembers admitted it as exactly that:
// object_type "Note" and an object that is the comment's Create id on
// the actor's own origin, checked at receipt and again after decryption;
// every other Delete is unsupported_activity and never reaches this
// handler.
//
// Like an Undo, it names the sender's own activity, carries no local
// object reference, and is bound to the row's authenticated peer and
// the envelope's verified actor: it deletes only that actor's comment
// delivered by that Create, needs no live share (§7.1), and is processed
// the same way whether or not the comment exists, was already deleted or
// belongs to someone else. A database error is retryable.
//
// A Delete carrying aa:tombstone is not a comment's: it is an origin's
// withdrawal of an asset (#1575, spec v1 §17.3), handed to the asset
// receiver (handler_asset.go) only when it arrived in plaintext: a sealed
// one has one recipient and the received asset is peer-wide, so it is
// refused unsupported_activity. A Delete carrying aa:audience is a
// conversation-1 retraction (#1608, spec v1 §16.8), handed to the
// conversation receiver: of a comment with object_type "Note", of the
// post with none.
func DeleteHandler(d *Dispatcher) HandlerFn {
	return func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, peerURL string, row FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		if isAssetWithdrawal(env) {
			return d.assetWithdrawal(ctx, env, peerID, row)
		}
		// #1608, §16.8: the retraction of a conversation comment, applied
		// to that comment's grant association only, never locally.
		if federation.IsConversationCommentFollowUp(env) {
			return d.conversationComment(ctx, env, peerID, row)
		}
		// #1608, §16.8: the retraction of a post a peer shared under
		// conversation-1, applied to the received post of exactly the grant
		// its aa:audience names, never locally.
		if federation.IsConversationPostRetraction(env) {
			return d.conversationComment(ctx, env, peerID, row)
		}
		if d.social == nil {
			return OutcomeFailed, "", uuid.UUID{}, errors.New("DeleteHandler: SocialPoster not wired")
		}
		if env.Object == "" || env.Actor == "" || env.ID == "" {
			return OutcomeRejected, federation.InboxStatusInvalidMember, uuid.UUID{},
				errors.New("Delete activity missing object, actor or id")
		}
		if _, err := d.social.DeleteRemoteComment(ctx, RemoteDeleteCommentInput{
			PeerID:            peerID,
			ActorURI:          env.Actor,
			CreateActivityURI: env.Object,
			DeleteActivityURI: env.ID,
		}); err != nil {
			return OutcomeFailed, "", uuid.UUID{}, err
		}
		d.upsertActorBestEffort(ctx, env, peerID, row)
		return OutcomeProcessed, "", uuid.UUID{}, nil
	}
}

// UpdateHandler is the inbound handler for an edit of a comment (#1572,
// spec v1 §7.5.5). ValidateMembers admitted it as exactly that:
// object_type "Note", the comment's Create id on the actor's own origin
// and a valid content, checked at receipt and again after decryption;
// every other Update is unsupported_activity and never reaches this
// handler, except an Update carrying aa:asset: an origin's Update of its
// asset's flags (#1575, spec v1 §17.2.8, with aa:metadata under
// asset-metadata-1), handed to the asset receiver (handler_asset.go) only
// when it arrived in plaintext (a sealed one is refused
// unsupported_activity, as for an asset withdrawal), and an Update
// carrying aa:post: a revision of a
// post under conversation-1 (#1608, spec v1 §16.8), handed to the
// conversation receiver.
//
// Bound like a Delete to the row's authenticated peer and the envelope's
// verified actor, it edits only that actor's comment delivered by that
// Create. Unlike a retraction it adds content, so it needs a live share
// at comment scope (unknown_object / unshared_object otherwise), checked
// in the write transaction. Edits are ordered by the signed published
// time: an older or repeated one is processed and changes nothing. A
// database error is retryable.
func UpdateHandler(d *Dispatcher) HandlerFn {
	return func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, peerURL string, row FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		if isAssetFlagUpdate(env) {
			return d.assetFlagUpdate(ctx, env, peerID, row)
		}
		// #1608, §16.8: the edit of a conversation comment, or a revision
		// of a post, applied to its grant association only, never locally.
		if federation.IsConversationCommentFollowUp(env) || federation.IsConversationPostRevision(env) {
			return d.conversationComment(ctx, env, peerID, row)
		}
		if d.social == nil {
			return OutcomeFailed, "", uuid.UUID{}, errors.New("UpdateHandler: SocialPoster not wired")
		}
		if env.Object == "" || env.Actor == "" || env.ID == "" || env.Published.IsZero() {
			return OutcomeRejected, federation.InboxStatusInvalidMember, uuid.UUID{},
				errors.New("Update activity missing object, actor, id or published")
		}
		var content string
		if raw, ok := env.Extra[federation.MemberContent]; !ok || json.Unmarshal(raw, &content) != nil || strings.TrimSpace(content) == "" {
			return OutcomeRejected, federation.InboxStatusInvalidMember, uuid.UUID{},
				errors.New("Update activity missing content")
		}
		_, err := d.social.UpdateRemoteComment(ctx, RemoteUpdateCommentInput{
			PeerID:            peerID,
			ActorURI:          env.Actor,
			CreateActivityURI: env.Object,
			UpdateActivityURI: env.ID,
			Content:           content,
			Published:         env.Published,
		})
		if outcome, reason, ok := writeRefusal(err); ok {
			return outcome, reason, uuid.UUID{}, err
		}
		d.upsertActorBestEffort(ctx, env, peerID, row)
		return OutcomeProcessed, "", uuid.UUID{}, nil
	}
}

// CommentHandler is the inbound-Comment handler. Handles
// Create(Note) where the Note's `inReplyTo` carries the local
// target object URL.
//
// Idempotency: the social-side INSERT uses ON CONFLICT (on
// activity_uri) DO NOTHING — a retried delivery returns the
// existing row's ID + alreadyExisted=true so we don't fire the
// notification twice.
//
// A Create carrying aa:asset is not a comment: it is an origin's Create of
// its own asset (#1574, spec v1 §17.1), handed to the asset receiver
// (handler_asset.go) as a version announcement that keeps its type.
func CommentHandler(d *Dispatcher) HandlerFn {
	return func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, peerURL string, row FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		if federation.IsAssetCreate(env) {
			return d.assetCreate(ctx, env, peerID, row)
		}
		// #1608, §16.8: a comment on a post of the sender's origin, under
		// conversation-1, is applied to a received post, never locally.
		if federation.IsConversationCreate(env) {
			return d.conversationComment(ctx, env, peerID, row)
		}
		if d.social == nil {
			return OutcomeFailed, "", uuid.UUID{}, errors.New("CommentHandler: SocialPoster not wired")
		}
		// Extract the Note payload from the envelope.
		body, parentURI, err := extractCommentPayload(env)
		if err != nil {
			return OutcomeRejected, federation.InboxStatusInvalidMember, uuid.UUID{}, err
		}
		// Target object must already be classified by the inbox
		// (object_kind + object_id non-null).
		if !row.ObjectID.Valid || row.ObjectKind == nil {
			return OutcomeRejected, federation.InboxStatusUnknownObject, uuid.UUID{},
				errors.New("Comment activity missing target object")
		}

		// inReplyTo names the parent comment (spec v1 §7.5.5, #1604):
		// a comment of THIS instance (<origin>/comments/<uuid>), the
		// Create id of a comment of this instance that its conversation
		// delivered to this peer (<origin>/activities/<uuid>, #1608), or
		// the Create activity id of a comment that was federated to it.
		// Either way the write checks it is a live comment on the same
		// target. Absent, or equal to the target (what senders before
		// #1604 sent for a top-level comment), is a top-level comment.
		// Anything else is refused, never dropped to top level: a reply
		// is never re-parented as a side effect of a missing parent.
		var parentID *uuid.UUID
		var parentActivity string
		if parentURI != "" && parentURI != env.Object {
			if federation.OriginOf(parentURI) == d.localOrigin(ctx) && d.localOrigin(ctx) != "" {
				id, status, err := d.localCommentID(ctx, parentURI, *row.ObjectKind, uuid.UUID(row.ObjectID.Bytes), peerID, env.Actor)
				if err != nil {
					if status == "" {
						return OutcomeFailed, "", uuid.UUID{}, err
					}
					return OutcomeRejected, status, uuid.UUID{}, err
				}
				parentID = &id
			} else if d.localOrigin(ctx) == "" {
				return OutcomeFailed, "", uuid.UUID{}, errors.New("inbox: the local base URL is not wired; cannot resolve inReplyTo")
			} else {
				parentActivity = parentURI
			}
		}

		input := RemoteCommentInput{
			TargetKind:        *row.ObjectKind,
			TargetID:          uuid.UUID(row.ObjectID.Bytes),
			ParentID:          parentID,
			ParentActivityURI: parentActivity,
			PeerID:            peerID,
			ActorURI:          env.Actor,
			ActivityURI:       env.ID,
			Body:              body,
		}
		_, _, err = d.social.InsertRemoteComment(ctx, input)
		if outcome, reason, ok := writeRefusal(err); ok {
			return outcome, reason, uuid.UUID{}, err
		}
		d.upsertActorBestEffort(ctx, env, peerID, row)
		return OutcomeProcessed, "", uuid.UUID{}, nil
	}
}

// --- helpers -----------------------------------------------------------

// upsertActorBestEffort refreshes the remote-actor display row +
// optionally the encryption-key columns. Failures log + swallow —
// the dispatch decision shouldn't hinge on a display-cache write.
//
// Phase 1.22.I-c — also parses the aa:encryptionPublicKey block
// out of env.Extra (when present) so federation_remote_actors
// gains the recipient key I-e/I-f need.
//
// row is the persisted inbox row being dispatched. When a parsed
// key goes to the upserter, it carries the row's stored stage 10b
// capture (#1581); the capture never changes what is written.
func (d *Dispatcher) upsertActorBestEffort(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, row FederationInbox) {
	if d.actorCache == nil || env.Actor == "" {
		return
	}
	// No display name or avatar: v1 defines no hint members for them
	// (#1580); a remote actor's name and icon come from its actor
	// document (#1526).
	encKey := extractEncryptionKey(env, d.logger)
	if encKey != nil {
		encKey.Verified = verifiedKeySnapshot(row, peerID)
	}
	if err := d.actorCache.Upsert(ctx, env.Actor, peerID, "", "", encKey); err != nil && d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.actor_upsert.error",
			slog.String("err", err.Error()),
		)
	}
}

// extractEncryptionKey pulls the optional aa:encryptionPublicKey
// block out of env.Extra. Returns nil if the field is absent OR
// malformed (with a logged warning); a malformed block does NOT
// block dispatch — the activity still flows, the receiver just
// can't encrypt back to the sender until the next envelope
// carries a clean key.
//
// Expected shape (per vocab.go):
//
//	"aa:encryptionPublicKey": {
//	  "type": "aa:X25519PublicKey",
//	  "publicKeyBase64": "<44 chars, 32-byte key>",
//	  "version": 1
//	}
func extractEncryptionKey(env *federation.Envelope, logger *slog.Logger) *EncryptionKeyInline {
	raw, ok := env.Extra[federation.PropEncryptionPublicKey]
	if !ok {
		return nil
	}
	var block struct {
		Type            string `json:"type"`
		PublicKeyBase64 string `json:"publicKeyBase64"`
		Version         int32  `json:"version"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		if logger != nil {
			logger.LogAttrs(context.Background(), slog.LevelWarn, "inbox.encryption_key.parse_error",
				slog.String("actor", env.Actor),
				slog.String("err", err.Error()),
			)
		}
		return nil
	}
	if block.Type != "" && block.Type != federation.TypeX25519PublicKey {
		// Unknown algorithm token; defer to the future when we
		// dispatch on it. For v1 we just skip + log so the
		// inbound activity isn't blocked by a forward-compat
		// hiccup.
		if logger != nil {
			logger.LogAttrs(context.Background(), slog.LevelInfo, "inbox.encryption_key.unknown_type",
				slog.String("actor", env.Actor),
				slog.String("type", block.Type),
			)
		}
		return nil
	}
	if block.Version < 1 {
		return nil
	}
	keyBytes, err := base64.StdEncoding.DecodeString(block.PublicKeyBase64)
	if err != nil || len(keyBytes) != 32 {
		if logger != nil {
			logger.LogAttrs(context.Background(), slog.LevelWarn, "inbox.encryption_key.malformed",
				slog.String("actor", env.Actor),
				slog.Int("len", len(keyBytes)),
			)
		}
		return nil
	}
	return &EncryptionKeyInline{PublicKey: keyBytes, Version: block.Version}
}

// extractCommentPayload reads a comment Create's content and optional
// inReplyTo (spec v1 §7.5, #1580). ValidateMembers has already
// checked both, before the envelope was stored and again after any
// decryption; the error here is defence in depth.
func extractCommentPayload(env *federation.Envelope) (body, parentURI string, err error) {
	if raw, ok := env.Extra[federation.MemberContent]; ok {
		if err := json.Unmarshal(raw, &body); err != nil {
			return "", "", err
		}
	}
	if raw, ok := env.Extra[federation.MemberInReplyTo]; ok {
		if err := json.Unmarshal(raw, &parentURI); err != nil {
			return "", "", err
		}
	}
	if strings.TrimSpace(body) == "" {
		return "", "", errors.New("comment payload missing content")
	}
	return body, parentURI, nil
}

// localCommentID resolves an inReplyTo URI to a comment id on this
// instance: <local origin>/comments/<uuid>, or <local origin>/activities/
// <uuid>, the Create id of a comment of this instance delivered to this
// peer (deliveredCommentCreate). Another origin or shape is
// invalid_member; an unknown local origin is a retryable failure (fail
// closed, never guessed). targetKind and targetID are the reply's
// classified target, peerID its authenticated sender and actor its
// authenticated actor.
func (d *Dispatcher) localCommentID(ctx context.Context, uri, targetKind string, targetID, peerID uuid.UUID, actor string) (uuid.UUID, federation.InboxStatus, error) {
	local := d.localOrigin(ctx)
	if local == "" {
		return uuid.UUID{}, "", errors.New("inbox: the local base URL is not wired; cannot resolve inReplyTo")
	}
	u, err := url.Parse(uri)
	if err != nil || federation.OriginOf(uri) != local || u.RawQuery != "" || u.Fragment != "" {
		return uuid.UUID{}, federation.InboxStatusInvalidMember, fmt.Errorf("%w: inReplyTo is not a comment on this instance", federation.ErrInvalidMember)
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) != 2 || (segs[0] != "comments" && segs[0] != "activities") {
		return uuid.UUID{}, federation.InboxStatusInvalidMember, fmt.Errorf("%w: inReplyTo is not a comment on this instance", federation.ErrInvalidMember)
	}
	id, err := uuid.Parse(segs[1])
	if err != nil {
		return uuid.UUID{}, federation.InboxStatusInvalidMember, fmt.Errorf("%w: inReplyTo is not a comment id", federation.ErrInvalidMember)
	}
	if segs[0] == "activities" {
		return d.deliveredCommentCreate(ctx, uri, targetKind, targetID, peerID, actor)
	}
	return id, "", nil
}

// deliveredCommentCreate resolves createURI, a Create id of this instance
// named as a reply's parent, to the comment it created (#1608). A receiving
// studio shows a conversation comment by the Create id this instance
// delivered it under, so a reply from there names that id. It is resolved
// only when all of this holds, read in one statement:
//
//   - createURI is exactly the id of a local Create of a comment, and that
//     comment is a live comment of this instance (its author is the
//     Create's local actor) on exactly the reply's target;
//   - this instance stored a conversation delivery of that Create to the
//     authenticated peer, linked to its own outbox row under that same
//     share, of the reply's target, whose recipient is the share's own:
//     the peer as a whole for a peer-wide share, or, for a share naming a
//     user, exactly the reply's authenticated actor.
//
// Anything else is refused (unknown_object) and nothing is guessed: no
// similar URI, another peer or actor, a delivery under a share of another
// object, a route 00124 could not link, or a local non-comment Create. Of
// several matching deliveries a sent one decides. One still queued is a
// retryable failure (no status): the peer can hold the comment before this
// instance records the delivery as sent. Any other state (failed,
// cancelled, refused) is refused. The write then checks again, atomically
// with the share's authorisation, that the comment is live on the target.
func (d *Dispatcher) deliveredCommentCreate(ctx context.Context, createURI, targetKind string, targetID, peerID uuid.UUID, actor string) (uuid.UUID, federation.InboxStatus, error) {
	var commentID uuid.UUID
	var status *string
	err := d.pool.db.QueryRow(ctx, `SELECT c.id,
		       (SELECT o.status FROM federation_conversation_deliveries dl
		          JOIN federation_outbox o ON o.id = dl.outbox_id
		          JOIN federation_shares s ON s.id = dl.share_id
		         WHERE dl.activity_id = a.id AND dl.peer_id = $4
		           AND o.activity_id = a.id AND o.peer_id = $4 AND o.conversation_share_id = dl.share_id
		           AND s.object_kind = $2 AND s.object_id = $3
		           AND o.target_user_url IS NOT DISTINCT FROM s.target_user_url
		           AND (o.target_user_url IS NULL OR o.target_user_url = $5)
		         ORDER BY (o.status = 'sent') DESC, (o.status = 'queued') DESC
		         LIMIT 1)
		  FROM activities a
		  JOIN comments c ON c.id::text = a.object_local_id
		 WHERE a.activity_uri = $1 AND a.source = 'local' AND a.activity_type = 'Create' AND a.object_kind = 'comment'
		   AND c.target_kind = $2 AND c.target_id = $3 AND c.deleted_at IS NULL
		   AND c.author_user_ref IS NOT NULL AND c.author_user_ref = a.actor_user_ref`,
		createURI, targetKind, targetID, peerID, actor).Scan(&commentID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.UUID{}, federation.InboxStatusUnknownObject,
			fmt.Errorf("%w: inReplyTo is not the Create of a live comment of this instance on the target", ErrUnknownObject)
	}
	if err != nil {
		return uuid.UUID{}, "", fmt.Errorf("inbox: resolve inReplyTo: %w", err)
	}
	switch {
	case status == nil:
		return uuid.UUID{}, federation.InboxStatusUnknownObject,
			fmt.Errorf("%w: inReplyTo was never delivered to this peer for this recipient", ErrUnknownObject)
	case *status == "sent":
		return commentID, "", nil
	case *status == "queued":
		return uuid.UUID{}, "", errors.New("inbox: inReplyTo is queued to this peer and not yet recorded as sent")
	}
	return uuid.UUID{}, federation.InboxStatusUnknownObject,
		fmt.Errorf("%w: inReplyTo was not delivered to this peer (%s)", ErrUnknownObject, *status)
}

// writeRefusal maps a SocialPoster error to the dispatch outcome: nil is
// not a refusal (ok=false); ErrUnknownObject and ErrUnsharedObject are
// terminal rejections; anything else (a database error, an unwired
// authorizer) is a retryable failure. None of them wrote anything.
func writeRefusal(err error) (DispatchOutcome, federation.InboxStatus, bool) {
	switch {
	case err == nil:
		return 0, "", false
	case errors.Is(err, ErrUnknownObject):
		return OutcomeRejected, federation.InboxStatusUnknownObject, true
	case errors.Is(err, ErrUnsharedObject):
		return OutcomeRejected, federation.InboxStatusUnsharedObject, true
	}
	return OutcomeFailed, "", true
}
