// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// conversation-1 sender, retraction of a post (#1608, spec v1 §16.8,
// ADR 0108; the profile is not advertised). Deleting or unpublishing a
// post (posts) records, in the same transaction and after its write, one
// Delete of the post by its author per association its snapshot was
// delivered, or may have been delivered, under (PostRetractionRoutes,
// post_snapshot_delivery.go), each carrying that association in its local
// record (federation.PostRetractionKey). Associations of a peer holding
// two grants of the post get two Deletes, with their own ids.
//
//   - Resolution (postRetractionRecipients): exactly the association the
//     record names, while the evidence for it still holds, the share row
//     it names is the post's share of that aa:Share id to that peer, and
//     the peer is enabled, connected and has both profiles. No check of
//     the grant (it may have ended) or of the post.
//   - Send (ConversationSource.postRetraction): the same again with the
//     route the dispatcher wrote, and the §16.8 sender prerequisite: the
//     exact aa:Share the route names was recorded sent to this peer. The
//     Delete waits, uncounted, while that aa:Share is queued, or while the
//     only snapshot evidence is an unconfirmed attempt whose delivery is
//     still being retried; it is refused for good, with that reason, once
//     the aa:Share failed or was never queued, no evidence remains (every
//     attempt that carried the snapshot was refused unstored) or the peer
//     lost the profile. An aa:Share recorded sent is never evidence of a
//     snapshot by itself. It carries aa:audience only: no object_type, no
//     content, and nothing of the post.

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

// isPostRetraction reports whether the resolver input is a routed
// retraction of a post (federation.Federated admitted it only so).
func isPostRetraction(in Input) bool {
	return in.Verb == string(federation.ActivityDelete) && in.TargetKind == "post" && in.PostRetraction != nil
}

// postRetractionRecipients addresses a retraction of a local post to the
// one association its record names (see the file comment). Anything that
// does not hold has no recipient.
func (r *Resolver) postRetractionRecipients(ctx context.Context, in Input) (Result, error) {
	tx, isTx := in.Tx.(rowQuerier)
	route := in.PostRetraction
	if !isTx || route == nil || in.TargetID == (uuid.UUID{}) || in.AuthorRef <= 0 || in.AuthorURI == "" {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	peerID, err1 := uuid.Parse(route.PeerID)
	shareID, err2 := uuid.Parse(route.ShareID)
	if err1 != nil || err2 != nil || !strings.HasSuffix(in.ObjectURI, "/posts/"+in.TargetID.String()) ||
		federation.OriginOf(in.ObjectURI) == "" || federation.OriginOf(in.ObjectURI) != federation.OriginOf(in.AuthorURI) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	ev, err := snapshotEvidence(ctx, tx, peerID, route.Audience, in.TargetID, in.AuthorRef)
	if err != nil {
		return Result{}, fmt.Errorf("post retraction: evidence: %w", err)
	}
	if ev == evidenceNone {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	var scope, enc, target string
	var enabled, connected bool
	var caps []string
	err = tx.QueryRow(ctx, `SELECT s.scope, p.encryption_policy, p.enabled, p.status = 'connected',
		       ARRAY(SELECT jsonb_array_elements_text(p.capabilities)), COALESCE(s.target_user_url, '')
		  FROM federation_shares s
		  JOIN federation_peers p ON p.id = s.peer_id
		  JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post' AND s.object_id = $3 AND a.activity_uri = $4`,
		shareID, peerID, in.TargetID, route.Audience).Scan(&scope, &enc, &enabled, &connected, &caps, &target)
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	if err != nil {
		return Result{}, fmt.Errorf("post retraction: share: %w", err)
	}
	if !enabled || !connected {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	if !federation.ConversationInEffect(func(t string) bool { return containsString(caps, t) }) {
		if r.emissionSkippedForPeer != nil {
			r.emissionSkippedForPeer(ctx, peerID, SkippedProfileNotNegotiated, in.Verb)
		}
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	// A named association's retraction goes to the share's named
	// recipient, as its snapshot did ("" for a peer-wide share).
	return Result{Recipients: []Recipient{{
		PeerID: peerID, TargetUserURL: target, Scope: scope, EncryptionTier: enc, Sensitivity: SensitivityPublic,
		Conversation: &ConversationRoute{ShareID: shareID, AudienceURI: route.Audience},
	}}}, nil
}

// postRetraction adds aa:audience (its route's aa:Share id) to a
// retraction of a post for its one recipient, after checking again at
// send: the record is a local Delete of a post whose route names exactly
// this peer, share and aa:Share id, the dispatcher's route agrees, the
// peer is enabled and connected with both profiles, and the evidence of
// that association still holds. It waits (federation.ErrWaitingForDelivery,
// no attempt counted) while the only evidence is an unconfirmed attempt
// whose delivery is still retried, and is refused for good
// (federation.ErrNotFederated) otherwise. Never a check of the grant or
// the post.
func (s ConversationSource) postRetraction(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipientActor, objectURI string, payload []byte) ([]byte, error) {
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return nil, fmt.Errorf("%w: post retraction payload: %v", federation.ErrNotFederated, err)
	}
	for _, k := range []string{federation.MemberAudience, federation.MemberPost, federation.MemberObjectType} {
		if _, ok := local[k]; ok {
			return nil, fmt.Errorf("%w: post retraction: the local record holds %s", federation.ErrNotFederated, k)
		}
	}
	route, ok := federation.ParsePostRetractionRoute(payload)
	if !ok || route.PeerID != peerID.String() {
		return nil, fmt.Errorf("%w: a retraction of a post is sent only to the association it names", federation.ErrNotFederated)
	}
	shareID, audience, _, err := s.deliveryRoute(ctx, activityID, peerID, outboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: a retraction of a post is sent only under its route", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	if shareID.String() != route.ShareID || audience != route.Audience {
		return nil, fmt.Errorf("%w: the route of a retraction of a post is not the association it names", federation.ErrNotFederated)
	}
	var authorRef *int64
	var postLocalID *string
	err = s.Pool.QueryRow(ctx, `SELECT actor_user_ref, object_local_id FROM activities
		 WHERE id = $1 AND activity_type = 'Delete' AND object_kind = 'post' AND source = 'local'`,
		activityID).Scan(&authorRef, &postLocalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: post retraction activity: not a local Delete of a post", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, fmt.Errorf("post retraction activity: %w", err)
	}
	postID, perr := uuid.Parse(derefString(postLocalID))
	if perr != nil || authorRef == nil || !strings.HasSuffix(objectURI, "/posts/"+postID.String()) {
		return nil, fmt.Errorf("%w: a retraction of a post must name its own post and author", federation.ErrNotFederated)
	}
	has, err := s.peerHasConversation(ctx, peerID)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, fmt.Errorf("%w: %w: conversation-1 is no longer negotiated, or the peer is not enabled and connected",
			federation.ErrNotFederated, federation.ErrProfileNotNegotiated)
	}
	// §16.8 Sender prerequisite: the exact named aa:Share's delivery to
	// this peer was recorded sent (202 or 200, or a batch entry accepted or
	// replayed). While it is queued the retraction waits; once it failed,
	// was refused or was never queued, the retraction is never sent.
	var shareActivity uuid.UUID
	var target string
	err = s.Pool.QueryRow(ctx, `SELECT s.granted_activity_id, COALESCE(s.target_user_url, '') FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1 AND s.peer_id = $2 AND a.activity_uri = $3`, shareID, peerID, audience).Scan(&shareActivity, &target)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: the share row of the aa:Share a retraction of a post names is gone", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	// The delivery row's own recipient is the association's: its named
	// user (also once that grant ended), or the peer as a whole.
	if recipientActor != target {
		return nil, fmt.Errorf("%w: a retraction of a post is sent only to its association's own recipient", federation.ErrNotFederated)
	}
	if err := s.deliveredTo(ctx, shareActivity, peerID, "the aa:Share this retraction of a post names"); err != nil {
		return nil, fmt.Errorf("%w (§16.8 sender prerequisite: a retraction of a post is sent only after its aa:Share was recorded sent to the peer)", err)
	}
	switch ev, err := snapshotEvidence(ctx, s.Pool, peerID, audience, postID, *authorRef); {
	case err != nil:
		return nil, err
	case ev == evidenceInFlight:
		return nil, fmt.Errorf("%w: the snapshot this retracts is still being delivered", federation.ErrWaitingForDelivery)
	case ev == evidenceNone:
		return nil, fmt.Errorf("%w: no snapshot of the post was delivered under this association", federation.ErrNotFederated)
	}
	raw, _ := json.Marshal(audience)
	local[federation.MemberAudience] = raw
	return json.Marshal(local)
}
