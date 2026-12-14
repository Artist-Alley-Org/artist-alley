// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// postTombstone is the retraction recorded for one grant's post before
// that grant had a received post (federation_received_post_retractions):
// the Delete's id, or nil when there is none for this peer, grant, post
// and actor. Only a snapshot whose author is that actor is suppressed by
// it; a tombstone from another actor never touches the author's snapshot.
func postTombstone(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, grantURI, objectURI, actor string) (*string, error) {
	var deleteURI string
	err := tx.QueryRow(ctx, `SELECT delete_activity_uri FROM federation_received_post_retractions
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3 AND actor_uri = $4`,
		peerID, grantURI, objectURI, actor).Scan(&deleteURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &deleteURI, nil
}

// bootstrapAuthor is the author named by the aa:post of this peer's
// admitted bootstrap aa:Share grantURI of objectURI, read from its stored
// envelope with federation.BootstrapSnapshotAuthor: known as soon as that
// aa:Share is stored, before its grant is applied or its snapshot is. ""
// when that aa:Share carries no snapshot (a grant made before the
// profile), was refused, or is not stored.
func bootstrapAuthor(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, grantURI, objectURI string) (string, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT envelope_json FROM federation_inbox
		 WHERE peer_id = $1 AND activity_uri = $2 AND activity_type = 'aa:Share' AND status <> 'rejected'`,
		peerID, grantURI).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return federation.BootstrapSnapshotAuthor(raw, grantURI, objectURI), nil
}

// lockAudienceGrant is the exact grant aa:audience names, as one dispatch
// decides it: the grant (lockGrant, FOR SHARE) when it is applied, and
// otherwise the state of its admitted aa:Share, both read under the
// per-peer lock every grant apply holds (inboundgrants.LockPeerTx), with
// the grant read again under that lock. A grant ApplyShare is committing
// meanwhile is then seen as applied, never as missing with its aa:Share
// already processed, so an admitted delivery is never refused for a grant
// that exists. The per-peer lock is taken only when the grant is not
// applied: an applied grant is decided from its locked row alone, as
// before, and no other peer is locked. shareState is the aa:Share's inbox
// status ("" when this peer never stored it) when applied is false.
//
// Lock order: the caller holds the peer row FOR SHARE and no grant row;
// every holder of the per-peer lock (ApplyShare, ApplyUnshare, the asset
// ingest and metadata paths) takes it before any peer or grant row lock,
// and takes those only FOR SHARE or on its own grant rows, so no cycle
// arises; the snapshot identity and the received post or comment rows
// come after, as for every writer of a received post.
func lockAudienceGrant(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, audience string) (g grantRow, applied bool, shareState string, err error) {
	g, applied, err = lockGrant(ctx, tx, peerID, audience)
	if err != nil || applied {
		return g, applied, "", err
	}
	if err := inboundgrants.LockPeerTx(ctx, tx, peerID); err != nil {
		return grantRow{}, false, "", err
	}
	g, applied, err = lockGrant(ctx, tx, peerID, audience)
	if err != nil || applied {
		return g, applied, "", err
	}
	shareState, err = inboxState(ctx, tx, peerID, audience, string(federation.ActivityAAShare))
	return grantRow{}, false, shareState, err
}

// pendingShareObject is the object of this peer's admitted aa:Share
// activityURI while it is still pending, with its scope and whether it is
// a post shared peer-wide (no target_user). ok is false when no such
// aa:Share is pending.
func pendingShareObject(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, activityURI string) (object string, scope federation.ShareScope, peerWidePost, ok bool, err error) {
	var sc string
	err = tx.QueryRow(ctx, `SELECT COALESCE(envelope_json->>'object', ''), COALESCE(envelope_json->>$6::text, ''),
	        COALESCE(envelope_json->>$3::text, '') = $4::text AND NOT envelope_json ? $5::text
		 FROM federation_inbox
		 WHERE peer_id = $1 AND activity_uri = $2 AND activity_type = 'aa:Share' AND status = 'pending'`,
		peerID, activityURI, federation.MemberObjectKind, string(federation.ShareObjectKindPost),
		federation.MemberTargetUser, federation.MemberScope).Scan(&object, &sc, &peerWidePost)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, false, nil
	}
	return object, federation.ShareScope(sc), peerWidePost, err == nil, err
}

// ApplyPostRetraction decides and applies a retraction of a post (a
// Delete carrying aa:audience and no object_type, §16.8) in one
// transaction, against the received post of exactly the grant its
// aa:audience names. It never waits (§16.8 Dispatch).
//
// Every decision is made here, under the transaction's locks, in the
// order every writer of a received post takes them: the peer (enabled,
// connected, both profiles), the exact grant (lockAudienceGrant: when it
// is not applied, read again under the per-peer lock every grant apply
// holds, with its aa:Share), the grant's snapshot identity (the advisory
// lock the bootstrap and every revision take), then that grant's
// received post FOR UPDATE. A grant applied concurrently is therefore
// seen as applied, and a share applied concurrently never makes a valid
// retraction look like one naming nothing. A bootstrap or a revision
// racing it is either committed before it, and retracted by it, or sees
// its tombstone.
//
//   - The grant must be a peer-wide grant of this very post; a grant bound
//     to one user, of another object, or naming no applied grant and no
//     pending aa:Share of this peer for this post, is refused with
//     audience_refused.
//   - With a received post under that grant, the retraction must be
//     signed by the author that record names (conversation_invalid
//     otherwise, and the record is untouched). It then removes that
//     record's snapshot for this association only: the title and
//     description are cleared and the record is marked retracted, so it is
//     never read again, nor its conversation, and no bootstrap or revision
//     brings it back. The record keeps its id, peer, grant, post and
//     author. This holds also under a grant that has since ended (§16.8
//     Retraction: the snapshot this receiver accepted under that grant,
//     from its author). A repeated retraction changes nothing.
//   - With no received post yet, under a live grant at view scope or above
//     or while the exact admitted aa:Share is still pending, it is
//     recorded as a tombstone for that peer, grant, post and actor, and a
//     snapshot that arrives later under that grant from that author is
//     stored already retracted. When that admitted aa:Share carries a
//     snapshot, its author is known already (bootstrapAuthor), and only
//     that author's retraction is recorded; another actor's is refused
//     (conversation_invalid). Under a grant that is no longer live, there
//     is nothing this receiver accepted to retract: refused with
//     audience_refused.
//
// It never touches another grant's record, a local post or the comments
// themselves; the conversation of a retracted record is hidden by the read
// rule (authorizedSQL), and waits under that grant are refused when they
// are looked at again.
func (s Service) ApplyPostRetraction(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	var dec inbox.ConversationDecision
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		dec, err = s.applyPostRetraction(ctx, tx, peerID, env)
		return err
	})
	return dec, err
}

func (s Service) applyPostRetraction(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	// 1. The peer: enabled and connected, with both profiles.
	if dec, err := lockPeerLive(ctx, tx, peerID); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		return *dec, nil
	}
	// 2. The exact grant aa:audience names, of this very post, peer-wide;
	// its absence and the pending aa:Share are decided together under the
	// per-peer lock (lockAudienceGrant).
	audience := federation.ConversationAudience(env)
	g, applied, _, err := lockAudienceGrant(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if applied {
		if g.kind != string(federation.ShareObjectKindPost) || g.objectURI != env.Object {
			return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is for another object"), nil
		}
		if g.target != nil {
			return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is bound to one user, outside this slice"), nil
		}
	} else {
		// Not applied: only the exact admitted aa:Share, still pending, of
		// this post, peer-wide. A Delete does not wait for it.
		object, _, peerWidePost, pending, err := pendingShareObject(ctx, tx, peerID, audience)
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		if !pending {
			return refused(federation.InboxStatusAudienceRefused, "aa:audience names no applied grant and no pending aa:Share of this peer"), nil
		}
		if object != env.Object || !peerWidePost {
			return refused(federation.InboxStatusAudienceRefused, "the pending aa:Share aa:audience names is not a peer-wide share of this post"), nil
		}
	}
	// 3. The grant's received post, under the snapshot identity lock.
	if err := lockSnapshotIdentity(ctx, tx, peerID, audience); err != nil {
		return inbox.ConversationDecision{}, err
	}
	cur, found, err := lockStoredSnapshot(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if found {
		if cur.objectURI != env.Object {
			return refused(federation.InboxStatusAudienceRefused, "the grant's received post is of another post"), nil
		}
		if cur.author != env.Actor {
			return refused(federation.InboxStatusConversationInvalid, "a retraction of a post must be signed by the author its received post records"), nil
		}
		if cur.retracted {
			return inbox.ConversationDecision{Applied: true}, nil // final already
		}
		if _, err := tx.Exec(ctx, `UPDATE federation_received_posts
			 SET title = '', description = '', retracted_at = now(), retracted_activity_uri = $2
			 WHERE id = $1 AND retracted_at IS NULL`, cur.id, env.ID); err != nil {
			return inbox.ConversationDecision{}, fmt.Errorf("apply received post retraction: %w", err)
		}
		return inbox.ConversationDecision{Applied: true, SnapshotWritten: true}, nil
	}
	// No received post yet: a tombstone, only where a snapshot can still
	// arrive (a pending aa:Share, or a live grant at view scope or above).
	if applied && (!g.live || !g.scope.Covers(federation.ShareScopeView)) {
		return refused(federation.InboxStatusAudienceRefused,
			"under a grant that is not live, a retraction of a post removes only a snapshot this receiver accepted"), nil
	}
	// The admitted bootstrap's snapshot names its author before it is
	// stored: only that author retracts it.
	author, err := bootstrapAuthor(ctx, tx, peerID, audience, env.Object)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if author != "" && author != env.Actor {
		return refused(federation.InboxStatusConversationInvalid,
			"a retraction of a post must be signed by the author its grant's bootstrap snapshot names"), nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_received_post_retractions
		 (peer_id, grant_activity_uri, object_uri, actor_uri, delete_activity_uri)
		 VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
		peerID, audience, env.Object, env.Actor, env.ID); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("record received post tombstone: %w", err)
	}
	return inbox.ConversationDecision{Applied: true}, nil
}
