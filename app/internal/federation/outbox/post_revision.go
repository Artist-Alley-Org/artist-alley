// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// conversation-1 sender, post revisions (#1608, spec v1 §16.8, ADR 0108;
// the profile is not advertised). An author's edit of their own
// published, public post of public tier records an Update whose local
// record holds the captured snapshot (federation.PostRevisionCaptureKey,
// posts UpdatePost). Only such a record federates (federation.Federated).
//
//   - Resolution (postRevisionRecipients): one recipient per peer, from
//     the earliest live, peer-wide share row of that post at view scope or
//     above on an enabled, connected peer with conversation-1 and
//     share-lifecycle-1, while the post is still the author's, live,
//     published, public and of public tier. The route is the existing one
//     per activity and peer (federation_conversation_deliveries), so a
//     peer holding two live peer-wide grants of the post (two grantors)
//     gets the revision under one of them only: the receiver revises the
//     received post of exactly that grant. Revising every grant's record
//     needs one route per grant and stays gated. A named (user-bound)
//     grant is never addressed by that revision.
//   - Named associations (namedPostRevisionRecipient): the same edit
//     records one more Update per live named share whose snapshot was
//     delivered, or may have been, under it (NamedPostRevisionRoutes),
//     each with its route and share_id in the local record. Such an
//     Update resolves to exactly that share's peer and named recipient
//     (target_user_url), so the existing per-(activity, peer) route and
//     ledgers keep their keys, and its row is encrypted to that recipient
//     as the existing per-recipient policy decides.
//   - Send (ConversationSource.postRevision): every condition is checked
//     again, with the exact routed share, and the share's aa:Share must
//     have reached the peer. The aa:post sent is the capture, byte for
//     byte, never rebuilt from the post; the envelope's id and published
//     time are the activity's own on every attempt.
//
// Comments need not be enabled: a revision can carry commentsEnabled
// false.

package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// postRevisionPostSQL is the post decision for a revision, at resolution
// and at send: the post exists, is not deleted, is published, is public,
// and is still the activity author's. Its tier is checked separately
// (public only). Unlike a comment's target decision it does not need
// comments enabled.
const postRevisionPostSQL = `SELECT EXISTS (SELECT 1 FROM posts p
	 WHERE p.id = $1 AND p.author_user_ref = $2 AND p.deleted_at IS NULL AND p.visibility = 'public' AND ` + postPublishedSQL + `)`

// revisionPostEligible applies the post decision and the public tier.
func revisionPostEligible(ctx context.Context, q Pooler, tier SensitivityLookup, postID uuid.UUID, authorRef int64) (bool, error) {
	if authorRef <= 0 || tier == nil {
		return false, nil
	}
	var ok bool
	if err := q.QueryRow(ctx, postRevisionPostSQL, postID, authorRef).Scan(&ok); err != nil || !ok {
		return false, err
	}
	sen, err := tier(ctx, "post", postID)
	if err != nil {
		return false, err
	}
	return sen == SensitivityPublic, nil
}

// isPostRevision reports whether the resolver input is an Update of a
// post. federation.Federated admitted it only with a valid capture.
func isPostRevision(in Input) bool {
	return in.Verb == string(federation.ActivityUpdate) && in.TargetKind == "post"
}

// postRevisionRecipients addresses a captured revision of a local post
// (see the file comment). Anything that does not qualify has no
// recipient, as an Update of a post had none before.
func (r *Resolver) postRevisionRecipients(ctx context.Context, in Input) (Result, error) {
	tx, isTx := in.Tx.(rowQuerier)
	if !isTx || in.TargetID == (uuid.UUID{}) || in.AuthorURI == "" {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	// The activity's object is exactly this post, on its author's origin.
	if !strings.HasSuffix(in.ObjectURI, "/posts/"+in.TargetID.String()) ||
		federation.OriginOf(in.ObjectURI) == "" || federation.OriginOf(in.ObjectURI) != federation.OriginOf(in.AuthorURI) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	eligible, err := revisionPostEligible(ctx, tx, r.conversationSensitivity, in.TargetID, in.AuthorRef)
	if err != nil {
		return Result{}, fmt.Errorf("post revision: post decision: %w", err)
	}
	if !eligible {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	if in.ShareID != (uuid.UUID{}) {
		return r.namedPostRevisionRecipient(ctx, tx, in)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (s.peer_id) s.id, s.peer_id, a.activity_uri, s.scope,
		       p.encryption_policy, ARRAY(SELECT jsonb_array_elements_text(p.capabilities))
		  FROM federation_shares s
		  JOIN federation_peers p ON p.id = s.peer_id
		  JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.object_kind = 'post' AND s.object_id = $1
		   AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		   AND s.target_user_url IS NULL
		   AND s.scope IN ('view', 'comment', 'annotate', 'remix')
		   AND p.enabled = TRUE AND p.status = 'connected'
		 ORDER BY s.peer_id, s.granted_at, s.id`, in.TargetID)
	if err != nil {
		return Result{}, fmt.Errorf("post revision: shares: %w", err)
	}
	type candidate struct {
		rec   Recipient
		route ConversationRoute
		caps  []string
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		var scope, enc string
		if err := rows.Scan(&c.route.ShareID, &c.rec.PeerID, &c.route.AudienceURI, &scope, &enc, &c.caps); err != nil {
			rows.Close()
			return Result{}, err
		}
		c.rec.Scope, c.rec.EncryptionTier = scope, enc
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Result{}, err
	}
	var out []Recipient
	for _, c := range cands {
		if !federation.ConversationInEffect(func(t string) bool { return containsString(c.caps, t) }) {
			// A peer without the profile hears nothing of the revision,
			// as before (audited per peer).
			if r.emissionSkippedForPeer != nil {
				r.emissionSkippedForPeer(ctx, c.rec.PeerID, SkippedProfileNotNegotiated, in.Verb)
			}
			continue
		}
		route := c.route
		c.rec.Conversation = &route
		c.rec.Sensitivity = SensitivityPublic
		out = append(out, c.rec)
	}
	if len(out) == 0 {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	return Result{Recipients: out}, nil
}

// namedPostRevisionRecipient addresses the revision of one named
// association (its record names the share): the share must be a live
// named share of this post at view scope or above on an enabled,
// connected peer with both profiles, with the evidence that the
// association's snapshot was delivered or may have been. The recipient is
// that peer and the share's named user, routed under that share.
func (r *Resolver) namedPostRevisionRecipient(ctx context.Context, tx rowQuerier, in Input) (Result, error) {
	var peerID uuid.UUID
	var audience, target, scope, enc string
	var caps []string
	err := tx.QueryRow(ctx, `SELECT s.peer_id, a.activity_uri, s.target_user_url, s.scope, p.encryption_policy,
		       ARRAY(SELECT jsonb_array_elements_text(p.capabilities))
		  FROM federation_shares s
		  JOIN federation_peers p ON p.id = s.peer_id
		  JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1 AND s.object_kind = 'post' AND s.object_id = $2 AND s.target_user_url IS NOT NULL
		   AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		   AND s.scope IN ('view', 'comment', 'annotate', 'remix')
		   AND p.enabled = TRUE AND p.status = 'connected'`, in.ShareID, in.TargetID).
		Scan(&peerID, &audience, &target, &scope, &enc, &caps)
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	if err != nil {
		return Result{}, fmt.Errorf("post revision: named share: %w", err)
	}
	if !federation.ConversationInEffect(func(t string) bool { return containsString(caps, t) }) {
		if r.emissionSkippedForPeer != nil {
			r.emissionSkippedForPeer(ctx, peerID, SkippedProfileNotNegotiated, in.Verb)
		}
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	ev, err := snapshotEvidence(ctx, tx, peerID, audience, in.TargetID, in.AuthorRef)
	if err != nil {
		return Result{}, fmt.Errorf("post revision: named evidence: %w", err)
	}
	if ev == evidenceNone {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	return Result{Recipients: []Recipient{{
		PeerID: peerID, TargetUserURL: target, Scope: scope, EncryptionTier: enc, Sensitivity: SensitivityPublic,
		Conversation: &ConversationRoute{ShareID: in.ShareID, AudienceURI: audience},
	}}}, nil
}

// postRevision adds aa:post (the capture, as recorded) and aa:audience
// (its route's aa:Share id) to a revision for one recipient, after
// checking again at send: the record is a local revision whose capture
// names this activity's own object and actor, the peer still has both
// profiles, the routed share is still live, peer-wide, of this post and
// at view scope or above, the post is still the author's, live,
// published, public and of public tier, and the share's aa:Share reached
// the peer (otherwise the revision waits, without counting an attempt).
// Anything else refuses the delivery for good (federation.ErrNotFederated):
// nothing is redirected to another grant or rebuilt from the post.
func (s ConversationSource) postRevision(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipientActor, objectURI string, payload []byte) ([]byte, error) {
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return nil, fmt.Errorf("%w: post revision payload: %v", federation.ErrNotFederated, err)
	}
	for _, k := range []string{federation.MemberPost, federation.MemberAudience} {
		if _, ok := local[k]; ok {
			return nil, fmt.Errorf("%w: post revision: the local record holds a wire member (%s)", federation.ErrNotFederated, k)
		}
	}
	capture, snap, ok := federation.PostRevisionCapture(payload)
	if !ok {
		return nil, fmt.Errorf("%w: post revision: no valid capture", federation.ErrNotFederated)
	}
	shareID, audience, _, err := s.deliveryRoute(ctx, activityID, peerID, outboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: a post revision is sent only under its route", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	// A named association's revision is sent only under the route its
	// record names, to that share's named recipient; a peer-wide one only
	// under a peer-wide share.
	named, isNamed := federation.ParsePostRevisionRoute(payload)
	if _, hasRoute := local[federation.PostRevisionRouteKey]; hasRoute && !isNamed {
		return nil, fmt.Errorf("%w: post revision: an unreadable named route", federation.ErrNotFederated)
	}
	if isNamed && (named.PeerID != peerID.String() || named.ShareID != shareID.String() || named.Audience != audience) {
		return nil, fmt.Errorf("%w: the route of a named revision is not the association it names", federation.ErrNotFederated)
	}
	var authorRef *int64
	var actorURI string
	var postLocalID *string
	err = s.Pool.QueryRow(ctx, `SELECT actor_user_ref, actor_uri, object_local_id FROM activities
		 WHERE id = $1 AND activity_type = 'Update' AND object_kind = 'post' AND source = 'local'`,
		activityID).Scan(&authorRef, &actorURI, &postLocalID)
	if errors.Is(err, pgx.ErrNoRows) {
		// No local Update of a post with this id: not a revision, for good.
		return nil, fmt.Errorf("%w: post revision activity: not a local Update of a post", federation.ErrNotFederated)
	}
	if err != nil {
		// A database or context failure decides nothing: the worker
		// retries the same stored capture later.
		return nil, fmt.Errorf("post revision activity: %w", err)
	}
	postID, perr := uuid.Parse(derefString(postLocalID))
	if perr != nil || authorRef == nil || snap.ID != objectURI || snap.AttributedTo != actorURI ||
		!strings.HasSuffix(objectURI, "/posts/"+postID.String()) {
		return nil, fmt.Errorf("%w: the capture does not name this revision's own post and author", federation.ErrNotFederated)
	}
	has, err := s.peerHasConversation(ctx, peerID)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, fmt.Errorf("%w: %w: conversation-1 is no longer negotiated", federation.ErrNotFederated, federation.ErrProfileNotNegotiated)
	}
	var sharePost, shareActivity uuid.UUID
	var live bool
	var target *string
	err = s.Pool.QueryRow(ctx, `SELECT s.object_id, s.granted_activity_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND (s.target_user_url IS NOT NULL) = $4 AND s.scope IN ('view', 'comment', 'annotate', 'remix')
		       AND a.activity_uri = $3, s.target_user_url
		  FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
		shareID, peerID, audience, isNamed).Scan(&sharePost, &shareActivity, &live, &target)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!live || sharePost != postID)) {
		return nil, fmt.Errorf("%w: the share this revision was routed under is no longer a live grant of the post of its kind", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	// The delivery row's own recipient is the routed share's: its named
	// user for a named revision, the peer as a whole for a peer-wide one.
	if recipientActor != derefString(target) || (isNamed && recipientActor == "") {
		return nil, fmt.Errorf("%w: a post revision is sent only to its routed share's own recipient", federation.ErrNotFederated)
	}
	if isNamed {
		// The association's snapshot was delivered, or may have been.
		ev, err := snapshotEvidence(ctx, s.Pool, peerID, audience, postID, *authorRef)
		if err != nil {
			return nil, err
		}
		if ev == evidenceNone {
			return nil, fmt.Errorf("%w: no snapshot of the named association was delivered", federation.ErrNotFederated)
		}
	}
	eligible, err := revisionPostEligible(ctx, s.Pool, s.Sensitivity, postID, *authorRef)
	if err != nil {
		return nil, err
	}
	if !eligible {
		return nil, fmt.Errorf("%w: the revised post is no longer its author's live, published, public post of public tier", federation.ErrNotFederated)
	}
	// §16.8 Sender prerequisite: the share's aa:Share row to this peer is
	// sent, which the worker records only for a stored receipt.
	if err := s.deliveredTo(ctx, shareActivity, peerID, "the grant's aa:Share"); err != nil {
		return nil, err
	}
	local[federation.MemberPost] = capture
	raw, _ := json.Marshal(audience)
	local[federation.MemberAudience] = raw
	return json.Marshal(local)
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
