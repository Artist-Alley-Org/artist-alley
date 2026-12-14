// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// conversation-1 sender, first slice (#1608, spec v1 §16.8, ADR 0108; the
// profile is not advertised). Two paths only:
//
//   - The bootstrap: an aa:Share of a post, already addressed by its share
//     row, gains aa:post when it is built for a peer that negotiated
//     conversation-1 and share-lifecycle-1, the share is live, peer-wide
//     and at view scope or above (the snapshot's scope in §16.8, so a
//     view-only share carries its own snapshot), and the post is public,
//     published and not deleted. Otherwise the aa:Share is sent exactly as
//     before.
//   - A comment or reply authored here on a post of this instance is
//     addressed to the exact live share rows of that post that qualify
//     (conversationRecipients), one per peer, and gains aa:audience (the
//     share's aa:Share id) and, for a reply, the parent's Create id when
//     the delivery worker builds it (ConversationMembers).
//
// Next slice: an edit (Update) or a retraction (Delete) of such a comment,
// by its own author, goes to exactly the peers and grants its Create was
// routed under (conversationFollowUpRecipients) and gains the same
// aa:audience when it is built (ConversationMembers). An edit adds content,
// so it is sent only while that grant is still live at comment scope and
// the post still passes the target decision; a retraction is sent under
// the recorded grant with no check of the grant or the post.
//
// A revision of a post (an author's captured edit, post_revision.go) goes
// to one qualifying peer-wide view-or-above share per peer and gains
// aa:post (the capture) and aa:audience when it is built.
//
// A retraction of a post (its deletion or unpublication, post_retraction.go)
// goes to exactly the associations its snapshot was delivered, or may
// have been delivered, under (post_snapshot_delivery.go), one Delete per
// association, and gains aa:audience only.
//
// A Like by a user of this instance of a post of this instance, bound to
// the like its emission inserted (federation.LocalLikeIDKey), is addressed
// like a comment (conversationLikeRecipients) and gains aa:audience when
// it is built; its Undo goes to exactly the peers and grants that Like
// was routed under (conversationFollowUpRecipients) and gains the same
// aa:audience, after that Like reached the peer.
//
// Named and encrypted conversation deliveries are not in this slice.

package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// ConversationRoute is what a conversation-1 recipient row is sent under:
// the exact share row and its aa:Share id (aa:audience), and, for a
// reply, the Create that delivered the parent to that peer.
type ConversationRoute struct {
	ShareID        uuid.UUID
	AudienceURI    string
	ParentActivity string
}

// postPublishedSQL is visibility.postPublishedExpr for alias p: the one
// rule that decides publication (ADR 0091), fail-closed on a NULL state.
const postPublishedSQL = `p.state_id = (SELECT id FROM workflow_states WHERE domain = 'post' AND code = 'published')`

// SetConversationSensitivity wires the lookup the conversation branch uses
// for the commented post's tier (production: the same objectSensitivity
// the dispatcher uses). Nil refuses every conversation recipient.
func (r *Resolver) SetConversationSensitivity(fn SensitivityLookup) { r.conversationSensitivity = fn }

// rowQuerier is a transaction's read surface: the dispatcher's batch
// transaction satisfies it.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// conversationTarget is the commented post, bound from the database.
type conversationTarget struct {
	postID   uuid.UUID
	parentID *uuid.UUID
	// snapshotAuthor, set for a Like (the post's author), limits the
	// share rows to associations whose snapshot of the post may reach
	// the peer (likeAssociationQualifies).
	snapshotAuthor int64
}

// conversationPost binds a comment Create to its post from the comments
// row, never from the payload: a live comment on a post, by the activity's
// author. ok is false for anything else.
func conversationPost(ctx context.Context, q rowQuerier, commentID uuid.UUID, authorRef int64) (conversationTarget, bool, error) {
	if authorRef <= 0 {
		return conversationTarget{}, false, nil
	}
	var t conversationTarget
	err := q.QueryRow(ctx, `SELECT c.target_id, c.parent_id FROM comments c
		 WHERE c.id = $1 AND c.target_kind = 'post' AND c.deleted_at IS NULL AND c.author_user_ref = $2`,
		commentID, authorRef).Scan(&t.postID, &t.parentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return conversationTarget{}, false, nil
	}
	return t, err == nil, err
}

// conversationPostEligible is the target decision for new content at
// resolution and at send (§16.8 Sender): the post exists, is not deleted,
// is published, is public, has comments enabled (for a comment or reply;
// a Like does not need them), and its tier is public.
func (r *Resolver) conversationPostEligible(ctx context.Context, q rowQuerier, postID uuid.UUID, needComments bool) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM posts p
		 WHERE p.id = $1 AND p.deleted_at IS NULL AND p.visibility = 'public' AND (p.comments_enabled OR NOT $2) AND `+postPublishedSQL+`)`,
		postID, needComments).Scan(&ok)
	if err != nil || !ok {
		return false, err
	}
	if r.conversationSensitivity == nil {
		return false, nil
	}
	sen, err := r.conversationSensitivity(ctx, "post", postID)
	if err != nil {
		return false, err
	}
	return sen == SensitivityPublic, nil
}

// isLocalCommentTarget reports whether a comment Create targets an object
// of this instance: its target is on the author's own origin.
func isLocalCommentTarget(in Input) bool {
	origin := federation.OriginOf(in.AuthorURI)
	return origin != "" && federation.OriginOf(in.TargetURI) == origin
}

// conversationRecipients addresses a comment or reply authored here on a
// local post (§16.8 Sender): one recipient per peer, from the earliest
// live share row of the post that is peer-wide, at comment scope or above,
// on an enabled and connected peer with conversation-1 and
// share-lifecycle-1. A reply goes to a peer only when its parent was
// queued to that peer under the same share. Nothing else is addressed: a
// post that is not public, published, open to comments and of public tier
// has no recipient, exactly as a comment on a local post had none before.
func (r *Resolver) conversationRecipients(ctx context.Context, in Input) (Result, error) {
	tx, isTx := in.Tx.(rowQuerier)
	if !isTx || in.TargetID == (uuid.UUID{}) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	target, ok, err := conversationPost(ctx, tx, in.TargetID, in.AuthorRef)
	if err != nil {
		return Result{}, fmt.Errorf("conversation: bind comment: %w", err)
	}
	if !ok {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	// The wire target must be exactly this post on this instance.
	if !strings.HasSuffix(in.TargetURI, "/posts/"+target.postID.String()) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	eligible, err := r.conversationPostEligible(ctx, tx, target.postID, true)
	if err != nil {
		return Result{}, fmt.Errorf("conversation: post decision: %w", err)
	}
	if !eligible {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	return r.conversationShareRecipients(ctx, tx, in, target)
}

// conversationLikeRecipients addresses a Like by a user of this instance
// of a post of this instance (§16.8 Sender) like a comment, from the same
// share rows: one recipient per peer, from the earliest live share row of
// the post that is peer-wide, at comment scope or above, on an enabled and
// connected peer with conversation-1 and share-lifecycle-1, whose
// association's snapshot of the post may reach that peer
// (likeAssociationQualifies): the receiver applies a Like only against a
// snapshot it accepted under exactly that association. The like row the
// Like is bound to (Input.LikeID, from its local record) must still be
// this actor's like of this post: a like withdrawn before dispatch is not
// announced, and a later like of the same post (a new row) never
// qualifies an earlier Like. The post must be public, published, not
// deleted and of public tier (comments need not be on). Addressing is
// decided once, at dispatch; an attempt of a routed Like is not
// addressed again.
func (r *Resolver) conversationLikeRecipients(ctx context.Context, in Input) (Result, error) {
	tx, isTx := in.Tx.(rowQuerier)
	if !isTx || in.AuthorRef <= 0 || in.LikeID == (uuid.UUID{}) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	if !strings.HasSuffix(in.ObjectURI, "/posts/"+in.TargetID.String()) {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	var liked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM likes
		 WHERE id = $3 AND target_kind = 'post' AND target_id = $1 AND user_ref = $2)`,
		in.TargetID, in.AuthorRef, in.LikeID).Scan(&liked); err != nil {
		return Result{}, fmt.Errorf("conversation: bind like: %w", err)
	}
	if !liked {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	eligible, err := r.conversationPostEligible(ctx, tx, in.TargetID, false)
	if err != nil {
		return Result{}, fmt.Errorf("conversation: post decision: %w", err)
	}
	if !eligible {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	var author int64
	if err := tx.QueryRow(ctx, `SELECT author_user_ref FROM posts WHERE id = $1`, in.TargetID).Scan(&author); err != nil {
		return Result{}, fmt.Errorf("conversation: post author: %w", err)
	}
	return r.conversationShareRecipients(ctx, tx, in, conversationTarget{postID: in.TargetID, snapshotAuthor: author})
}

// likeAssociationQualifies reports whether a Like may be addressed under
// one association (peer, aa:Share id) of the post by its author: a
// snapshot of the post delivered under it, or one whose attempt is still
// being retried (the delivered and in-flight states of snapshotEvidence,
// the same predicates), or its aa:Share to that peer still queued with no
// attempt reserved yet (its first attempt decides whether it carries the
// snapshot). A share-only aa:Share, acknowledged or not, with no snapshot
// delivery under the association does not qualify, nor does a snapshot
// that was refused or is no longer retried. Both are read in one
// statement, so from one snapshot of the database: the delivery worker
// reserving the aa:Share's first attempt, or acknowledging it, moves the
// association from the second state to the first and never through a
// state that reads as neither. The Like is checked again at send
// (ConversationSource.like).
func likeAssociationQualifies(ctx context.Context, q rowQuerier, peerID uuid.UUID, audience string, shareActivity, postID uuid.UUID, author int64) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_conversation_snapshot_deliveries d
		      WHERE d.peer_id = $1 AND d.audience_activity_uri = $2 AND d.post_id = $3 AND d.author_user_ref = $4
		        AND d.carried_snapshot
		        AND (d.delivered_at IS NOT NULL
		             OR (d.unconfirmed_attempts > 0 AND EXISTS (SELECT 1 FROM federation_outbox o
		                  WHERE o.activity_id = d.activity_id AND o.peer_id = d.peer_id AND o.status = 'queued'))))
		    OR (EXISTS (SELECT 1 FROM federation_outbox o
		          WHERE o.activity_id = $5 AND o.peer_id = $1 AND o.status = 'queued')
		        AND NOT EXISTS (SELECT 1 FROM federation_conversation_snapshot_deliveries d
		          WHERE d.activity_id = $5 AND d.peer_id = $1))`,
		peerID, audience, postID, author, shareActivity).Scan(&ok)
	return ok, err
}

// conversationShareRecipients is the share-row addressing of a comment
// or reply (conversationRecipients) and of a Like
// (conversationLikeRecipients) once the target decision passed.
func (r *Resolver) conversationShareRecipients(ctx context.Context, tx rowQuerier, in Input, target conversationTarget) (Result, error) {
	var parentActivityID *uuid.UUID
	var parentURI string
	if target.parentID != nil {
		var id uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id, activity_uri FROM activities
			 WHERE activity_type = 'Create' AND object_kind = 'comment' AND object_local_id = $1
			 ORDER BY published_at, id LIMIT 1`, target.parentID.String()).Scan(&id, &parentURI)
		if errors.Is(err, pgx.ErrNoRows) {
			return Result{Skipped: SkippedRecipientSetEmpty}, nil
		}
		if err != nil {
			return Result{}, fmt.Errorf("conversation: parent: %w", err)
		}
		parentActivityID = &id
	}
	// Every candidate share row in order; the first one per peer is used
	// (for a Like, the first whose association qualifies).
	rows, err := tx.Query(ctx, `SELECT s.id, s.peer_id, a.activity_uri, a.id, s.scope,
		       p.encryption_policy, ARRAY(SELECT jsonb_array_elements_text(p.capabilities))
		  FROM federation_shares s
		  JOIN federation_peers p ON p.id = s.peer_id
		  JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.object_kind = 'post' AND s.object_id = $1
		   AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		   AND s.target_user_url IS NULL
		   AND s.scope IN ('comment', 'annotate', 'remix')
		   AND p.enabled = TRUE AND p.status = 'connected'
		 ORDER BY s.peer_id, s.granted_at, s.id`, target.postID)
	if err != nil {
		return Result{}, fmt.Errorf("conversation: shares: %w", err)
	}
	type candidate struct {
		rec           Recipient
		route         ConversationRoute
		shareActivity uuid.UUID
		caps          []string
	}
	var all []candidate
	for rows.Next() {
		var c candidate
		var scope, enc string
		if err := rows.Scan(&c.route.ShareID, &c.rec.PeerID, &c.route.AudienceURI, &c.shareActivity, &scope, &enc, &c.caps); err != nil {
			rows.Close()
			return Result{}, err
		}
		c.rec.Scope, c.rec.EncryptionTier = scope, enc
		all = append(all, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Result{}, err
	}
	var cands []candidate
	chosen := map[uuid.UUID]bool{}
	for _, c := range all {
		if chosen[c.rec.PeerID] {
			continue
		}
		if target.snapshotAuthor > 0 {
			ok, err := likeAssociationQualifies(ctx, tx, c.rec.PeerID, c.route.AudienceURI, c.shareActivity, target.postID, target.snapshotAuthor)
			if err != nil {
				return Result{}, fmt.Errorf("conversation: snapshot evidence: %w", err)
			}
			if !ok {
				continue
			}
		}
		chosen[c.rec.PeerID] = true
		cands = append(cands, c)
	}
	var out []Recipient
	for _, c := range cands {
		if !federation.ConversationInEffect(func(t string) bool { return containsString(c.caps, t) }) {
			if r.emissionSkippedForPeer != nil {
				r.emissionSkippedForPeer(ctx, c.rec.PeerID, SkippedProfileNotNegotiated, in.Verb)
			}
			continue
		}
		if parentActivityID != nil {
			var under bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_conversation_deliveries
				 WHERE activity_id = $1 AND peer_id = $2 AND share_id = $3)`,
				*parentActivityID, c.rec.PeerID, c.route.ShareID).Scan(&under); err != nil {
				return Result{}, err
			}
			if !under {
				continue
			}
			c.route.ParentActivity = parentURI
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

// conversationFollowUpRecipients addresses an Update or a Delete of a
// comment whose Create this author's instance routed under conversation-1,
// or an Undo of a Like it routed so (§16.8 Sender): one recipient per peer
// that original was routed to, under
// exactly the share it was routed under (never another grant of the post),
// on a peer still enabled and connected. An edit adds content, so it also
// needs that share still live, peer-wide and at comment scope or above, the
// peer's profiles, and the comment still live on a post that passes the
// target decision; a recipient that fails any of these is left out. A
// retraction (a Delete of a comment, an Undo of a Like) needs none of
// these: it goes under the recorded grant also when that grant has ended
// or was downgraded, never to a successor grant or another peer. routed is
// false for anything that is not such a follow-up: it then takes the v1
// path, unchanged.
func (r *Resolver) conversationFollowUpRecipients(ctx context.Context, in Input) (Result, bool, error) {
	edit := in.Verb == string(federation.ActivityUpdate)
	priorType, priorKind := string(federation.ActivityCreate), "comment"
	switch {
	case in.Verb == string(federation.ActivityUndo) && in.PriorType == string(federation.ActivityLike):
		priorType, priorKind = string(federation.ActivityLike), "post"
	case (!edit && in.Verb != string(federation.ActivityDelete)) || in.TargetKind != "comment" ||
		in.PriorType != string(federation.ActivityCreate):
		return Result{}, false, nil
	}
	if in.PriorActivityURI == "" || in.AuthorURI == "" {
		return Result{}, false, nil
	}
	var q rowQuerier = r.pool
	if tx, ok := in.Tx.(rowQuerier); ok {
		q = tx
	}
	rows, err := q.Query(ctx, `SELECT d.peer_id, d.share_id, d.audience_activity_uri, p.encryption_policy,
		       p.enabled AND p.status = 'connected', ARRAY(SELECT jsonb_array_elements_text(p.capabilities)),
		       s.object_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND s.target_user_url IS NULL AND s.scope IN ('comment', 'annotate', 'remix')
		  FROM activities a
		  JOIN federation_conversation_deliveries d ON d.activity_id = a.id
		  JOIN federation_peers p ON p.id = d.peer_id
		  JOIN federation_shares s ON s.id = d.share_id
		 WHERE a.activity_uri = $1 AND a.activity_type = $3 AND a.object_kind = $4
		   AND a.source = 'local' AND a.actor_uri = $2
		   AND EXISTS (SELECT 1 FROM federation_outbox o WHERE o.activity_id = a.id AND o.peer_id = d.peer_id
		               AND o.status IN ('queued', 'sent', 'failed'))
		 ORDER BY d.peer_id`, in.PriorActivityURI, in.AuthorURI, priorType, priorKind)
	if err != nil {
		return Result{}, true, fmt.Errorf("conversation: follow-up routes: %w", err)
	}
	type route struct {
		rec      Recipient
		conv     ConversationRoute
		usable   bool
		caps     []string
		postID   uuid.UUID
		liveEdit bool
	}
	var routes []route
	for rows.Next() {
		var rt route
		var enc string
		if err := rows.Scan(&rt.rec.PeerID, &rt.conv.ShareID, &rt.conv.AudienceURI, &enc, &rt.usable, &rt.caps,
			&rt.postID, &rt.liveEdit); err != nil {
			rows.Close()
			return Result{}, true, err
		}
		rt.rec.EncryptionTier = enc
		routes = append(routes, rt)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Result{}, true, err
	}
	if len(routes) == 0 {
		return Result{}, false, nil // not a conversation-1 comment: the v1 path
	}
	var out []Recipient
	for _, rt := range routes {
		if !rt.usable {
			continue
		}
		if edit {
			if !rt.liveEdit || !federation.ConversationInEffect(func(t string) bool { return containsString(rt.caps, t) }) {
				continue
			}
			target, ok, err := conversationPost(ctx, q, in.TargetID, in.AuthorRef)
			if err != nil {
				return Result{}, true, fmt.Errorf("conversation: bind edited comment: %w", err)
			}
			if !ok || target.postID != rt.postID {
				continue
			}
			eligible, err := r.conversationPostEligible(ctx, q, target.postID, true)
			if err != nil {
				return Result{}, true, fmt.Errorf("conversation: post decision: %w", err)
			}
			if !eligible {
				continue
			}
		}
		c := rt.conv
		rt.rec.Conversation = &c
		rt.rec.Sensitivity = SensitivityPublic
		out = append(out, rt.rec)
	}
	if len(out) == 0 {
		return Result{Skipped: SkippedRecipientSetEmpty}, true, nil
	}
	return Result{Recipients: out}, true, nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ConversationSource builds the conversation-1 members of one delivery
// when the worker sends it, from the database, never from what was queued:
// the bootstrap aa:post on an aa:Share of a post, aa:audience (with a
// reply's parent Create id) on a comment Create routed by
// conversationRecipients, and on a revision of a post its captured aa:post
// and aa:audience. It checks the share, the peer's profiles and
// the post again at send.
type ConversationSource struct {
	Pool        Pooler
	Sensitivity SensitivityLookup
}

// Pooler is the read surface ConversationSource needs.
type Pooler interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Members returns payload with the conversation-1 members this delivery
// carries, or payload unchanged when it carries none. A delivery that can
// no longer be sent is federation.ErrNotFederated (refused for good); one
// whose grant or parent has not reached the peer yet is
// federation.ErrWaitingForDelivery.
func (s ConversationSource) Members(ctx context.Context, activityID, peerID uuid.UUID, t federation.ActivityType, objectKind, objectURI string, payload []byte) ([]byte, error) {
	switch {
	case t == federation.ActivityAAShare && objectKind == "post":
		return s.bootstrap(ctx, peerID, objectURI, payload)
	case t == federation.ActivityCreate && objectKind == "comment":
		return s.comment(ctx, activityID, peerID, payload)
	case (t == federation.ActivityUpdate || t == federation.ActivityDelete) && objectKind == "comment":
		return s.followUp(ctx, activityID, peerID, t == federation.ActivityUpdate, payload)
	case t == federation.ActivityUpdate && objectKind == "post":
		return s.postRevision(ctx, activityID, peerID, objectURI, payload)
	case t == federation.ActivityDelete && objectKind == "post":
		return s.postRetraction(ctx, activityID, peerID, objectURI, payload)
	case t == federation.ActivityLike && objectKind == "post":
		return s.like(ctx, activityID, peerID, payload)
	case t == federation.ActivityUndo && objectKind == "activity":
		return s.likeUndo(ctx, activityID, peerID, objectURI, payload)
	}
	return payload, nil
}

func (s ConversationSource) peerHasConversation(ctx context.Context, peerID uuid.UUID) (bool, error) {
	var caps []string
	if err := s.Pool.QueryRow(ctx, `SELECT ARRAY(SELECT jsonb_array_elements_text(capabilities))
		 FROM federation_peers WHERE id = $1 AND enabled = TRUE AND status = 'connected'`, peerID).Scan(&caps); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return federation.ConversationInEffect(func(t string) bool { return containsString(caps, t) }), nil
}

// postEligible is the target decision at send: as
// Resolver.conversationPostEligible, comments enabled only when needComments.
func (s ConversationSource) postEligible(ctx context.Context, postID uuid.UUID, needComments bool) (bool, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM posts p
		 WHERE p.id = $1 AND p.deleted_at IS NULL AND p.visibility = 'public' AND (p.comments_enabled OR NOT $2) AND `+postPublishedSQL+`)`,
		postID, needComments).Scan(&ok); err != nil || !ok {
		return false, err
	}
	if s.Sensitivity == nil {
		return false, nil
	}
	sen, err := s.Sensitivity(ctx, "post", postID)
	if err != nil {
		return false, err
	}
	return sen == SensitivityPublic, nil
}

// bootstrap adds aa:post to an aa:Share of a post when the share is live,
// peer-wide and at view scope or above (§16.8: the snapshot needs view;
// conversation content still needs comment, conversationRecipients), the
// peer negotiated both profiles, and the post passes the target decision.
// A successor share carries its own snapshot too: an earlier grant of the
// tuple may have been sent without one. Otherwise the share is sent as
// before, with no snapshot.
func (s ConversationSource) bootstrap(ctx context.Context, peerID uuid.UUID, baseObject string, payload []byte) ([]byte, error) {
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return payload, nil
	}
	var shareID uuid.UUID
	if raw, ok := local["share_id"]; !ok || json.Unmarshal(raw, &shareID) != nil {
		return payload, nil
	}
	has, err := s.peerHasConversation(ctx, peerID)
	if err != nil || !has {
		return payload, err
	}
	var postID uuid.UUID
	var live bool
	var scope string
	err = s.Pool.QueryRow(ctx, `SELECT s.object_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND s.target_user_url IS NULL, s.scope
		  FROM federation_shares s WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
		shareID, peerID).Scan(&postID, &live, &scope)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!live || !federation.ShareScope(scope).Covers(federation.ShareScopeView))) {
		return payload, nil
	}
	if err != nil {
		return nil, err
	}
	ok, err := s.postEligible(ctx, postID, true)
	if err != nil || !ok {
		return payload, err
	}
	var title, description, username string
	var commentsEnabled bool
	var published, updated time.Time
	err = s.Pool.QueryRow(ctx, `SELECT p.title, p.description, p.comments_enabled, p.posted_at, p.updated_at, u.username
		  FROM posts p JOIN "user" u ON u.ref = p.author_user_ref WHERE p.id = $1`, postID).
		Scan(&title, &description, &commentsEnabled, &published, &updated, &username)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(baseObject, "/posts/"+postID.String()) {
		return nil, fmt.Errorf("%w: aa:Share object does not name its share's post", federation.ErrNotFederated)
	}
	if utf8.RuneCountInString(title) > federation.PostSnapshotTitleMaxRunes ||
		utf8.RuneCountInString(description) > federation.PostSnapshotDescriptionMaxRunes {
		// §16.8: a snapshot out of bounds is not sent. The share itself
		// still is, without one.
		return payload, nil
	}
	origin := federation.OriginOf(baseObject)
	pub := published.UTC()
	upd := updated.UTC()
	if upd.Before(pub) {
		upd = pub
	}
	snap := federation.PostSnapshot{
		ID: baseObject, AttributedTo: origin + "/users/" + username,
		Published: pub.Format(time.RFC3339Nano), Updated: upd.Format(time.RFC3339Nano),
		Title: title, Description: description, Sensitivity: "public", CommentsEnabled: commentsEnabled,
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	local[federation.MemberPost] = raw
	return json.Marshal(local)
}

// comment adds aa:audience, and for a reply the parent's Create id, to a
// comment Create routed under a share, after checking at send that the
// share is still live and of comment scope, the peer still has both
// profiles, the post still passes the target decision, and the share's
// aa:Share (and a reply's parent) was delivered to this peer.
func (s ConversationSource) comment(ctx context.Context, activityID, peerID uuid.UUID, payload []byte) ([]byte, error) {
	var shareID uuid.UUID
	var audience string
	var parent *string
	err := s.Pool.QueryRow(ctx, `SELECT share_id, audience_activity_uri, parent_activity_uri
		  FROM federation_conversation_deliveries WHERE activity_id = $1 AND peer_id = $2`,
		activityID, peerID).Scan(&shareID, &audience, &parent)
	if errors.Is(err, pgx.ErrNoRows) {
		return payload, nil // an owner-directed v1 comment: unchanged
	}
	if err != nil {
		return nil, err
	}
	has, err := s.peerHasConversation(ctx, peerID)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, fmt.Errorf("%w: %w: conversation-1 is no longer negotiated", federation.ErrNotFederated, federation.ErrProfileNotNegotiated)
	}
	var postID uuid.UUID
	var live bool
	var shareActivity uuid.UUID
	err = s.Pool.QueryRow(ctx, `SELECT s.object_id, s.granted_activity_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND s.target_user_url IS NULL AND s.scope IN ('comment', 'annotate', 'remix')
		  FROM federation_shares s WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
		shareID, peerID).Scan(&postID, &shareActivity, &live)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return nil, fmt.Errorf("%w: the share this comment was routed under is no longer live at comment scope", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	ok, err := s.postEligible(ctx, postID, true)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the commented post no longer passes the target decision", federation.ErrNotFederated)
	}
	// §16.8 Sender prerequisite: the share's aa:Share row to this peer is
	// sent, which the worker records only for a stored receipt.
	if err := s.deliveredTo(ctx, shareActivity, peerID, "the grant's aa:Share"); err != nil {
		return nil, err
	}
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return nil, fmt.Errorf("%w: comment payload: %v", federation.ErrNotFederated, err)
	}
	delete(local, "in_reply_to_uri")
	if parent != nil {
		var parentID uuid.UUID
		if err := s.Pool.QueryRow(ctx, `SELECT id FROM activities WHERE activity_uri = $1`, *parent).Scan(&parentID); err != nil {
			return nil, fmt.Errorf("%w: reply parent: %v", federation.ErrNotFederated, err)
		}
		if err := s.deliveredTo(ctx, parentID, peerID, "the reply's parent"); err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(*parent)
		local["in_reply_to_uri"] = raw
	}
	raw, _ := json.Marshal(audience)
	local[federation.MemberAudience] = raw
	return json.Marshal(local)
}

// followUp adds aa:audience to an edit or a retraction of a comment routed
// by conversationFollowUpRecipients, the same aa:Share id its Create was
// sent under. Both are sent only after that Create reached the peer. An
// edit is checked again at send like new content: the share still live,
// peer-wide and at comment scope, both profiles, the post still passing
// the target decision, and the comment still live, by its author, on that
// post. A retraction is sent under the recorded grant with no check of the
// grant, the post or the comment, which its own author just removed.
func (s ConversationSource) followUp(ctx context.Context, activityID, peerID uuid.UUID, edit bool, payload []byte) ([]byte, error) {
	var shareID uuid.UUID
	var audience string
	err := s.Pool.QueryRow(ctx, `SELECT share_id, audience_activity_uri
		  FROM federation_conversation_deliveries WHERE activity_id = $1 AND peer_id = $2`,
		activityID, peerID).Scan(&shareID, &audience)
	if errors.Is(err, pgx.ErrNoRows) {
		return payload, nil // an owner-directed v1 follow-up: unchanged
	}
	if err != nil {
		return nil, err
	}
	has, err := s.peerHasConversation(ctx, peerID)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, fmt.Errorf("%w: %w: conversation-1 is no longer negotiated", federation.ErrNotFederated, federation.ErrProfileNotNegotiated)
	}
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return nil, fmt.Errorf("%w: comment follow-up payload: %v", federation.ErrNotFederated, err)
	}
	createURI := federation.CommentCreateURI(payload)
	if createURI == "" {
		return nil, fmt.Errorf("%w: the follow-up names no comment Create", federation.ErrNotFederated)
	}
	var createID uuid.UUID
	if err := s.Pool.QueryRow(ctx, `SELECT id FROM activities WHERE activity_uri = $1 AND activity_type = 'Create'`,
		createURI).Scan(&createID); err != nil {
		return nil, fmt.Errorf("%w: the comment's Create: %v", federation.ErrNotFederated, err)
	}
	if edit {
		var postID uuid.UUID
		var live bool
		err = s.Pool.QueryRow(ctx, `SELECT s.object_id,
			       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
			       AND s.target_user_url IS NULL AND s.scope IN ('comment', 'annotate', 'remix')
			  FROM federation_shares s WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
			shareID, peerID).Scan(&postID, &live)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
			return nil, fmt.Errorf("%w: the share this comment was routed under is no longer live at comment scope", federation.ErrNotFederated)
		}
		if err != nil {
			return nil, err
		}
		ok, err := s.postEligible(ctx, postID, true)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: the commented post no longer passes the target decision", federation.ErrNotFederated)
		}
		// The edit's comment, bound again from the database as at
		// resolution: still live, by the edit's own author, on this share's
		// post. An edit queued before its comment was removed sends no new
		// text; the comment's retraction still goes out.
		var bound bool
		if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM activities a
			 JOIN comments c ON c.id::text = a.object_local_id
			 WHERE a.id = $1 AND a.object_kind = 'comment' AND c.deleted_at IS NULL
			   AND c.target_kind = 'post' AND c.target_id = $2 AND c.author_user_ref = a.actor_user_ref)`,
			activityID, postID).Scan(&bound); err != nil {
			return nil, err
		}
		if !bound {
			return nil, fmt.Errorf("%w: the edited comment is no longer a live comment of its author on this post", federation.ErrNotFederated)
		}
	}
	// The follow-up names the Create: it is sent only after that Create
	// reached this peer.
	if err := s.deliveredTo(ctx, createID, peerID, "the comment's Create"); err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(audience)
	local[federation.MemberAudience] = raw
	return json.Marshal(local)
}

// like adds aa:audience to a Like of a post of this instance routed by
// conversationLikeRecipients, after checking at send what a comment is
// checked for: the share still live, peer-wide and at comment scope, the
// peer still has both profiles, the post still passes the target decision
// (comments need not be on), the share's aa:Share was delivered to this
// peer; and that the Like is bound to its local like (LocalLikeIDKey), so
// an uncertain identity is never sent. Then the post's snapshot under the
// route's association (snapshotEvidence, the recorded snapshot
// deliveries, bootstrap or revision): sent once one was acknowledged,
// waiting while an attempt carrying it is still being retried, and refused
// for good when none was delivered (a share-only aa:Share, a refused
// snapshot) or the only one is no longer retried, since the receiver
// applies a Like only against a snapshot it accepted. A Like of a post of
// this instance with no route is never sent; an owner-directed Like
// (target_uri) is unchanged.
func (s ConversationSource) like(ctx context.Context, activityID, peerID uuid.UUID, payload []byte) ([]byte, error) {
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return nil, fmt.Errorf("%w: Like payload: %v", federation.ErrNotFederated, err)
	}
	var shareID uuid.UUID
	var audience string
	err := s.Pool.QueryRow(ctx, `SELECT share_id, audience_activity_uri
		  FROM federation_conversation_deliveries WHERE activity_id = $1 AND peer_id = $2`,
		activityID, peerID).Scan(&shareID, &audience)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, owner := local["target_uri"]; owner {
			return payload, nil // an owner-directed v1 Like: unchanged
		}
		return nil, fmt.Errorf("%w: a Like of a post of this instance is sent only under its conversation-1 route", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	var likeID string
	if raw, ok := local[federation.LocalLikeIDKey]; !ok || json.Unmarshal(raw, &likeID) != nil || uuid.Validate(likeID) != nil {
		return nil, fmt.Errorf("%w: the Like is not bound to its local like", federation.ErrNotFederated)
	}
	has, err := s.peerHasConversation(ctx, peerID)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, fmt.Errorf("%w: %w: conversation-1 is no longer negotiated", federation.ErrNotFederated, federation.ErrProfileNotNegotiated)
	}
	var postID, shareActivity uuid.UUID
	var live bool
	err = s.Pool.QueryRow(ctx, `SELECT s.object_id, s.granted_activity_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND s.target_user_url IS NULL AND s.scope IN ('comment', 'annotate', 'remix')
		  FROM federation_shares s WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
		shareID, peerID).Scan(&postID, &shareActivity, &live)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return nil, fmt.Errorf("%w: the share this Like was routed under is no longer live at comment scope", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	// The Like names exactly the share's post, by its local id.
	var bound bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM activities
		 WHERE id = $1 AND activity_type = 'Like' AND object_kind = 'post' AND object_local_id = $2::text AND source = 'local')`,
		activityID, postID.String()).Scan(&bound); err != nil {
		return nil, err
	}
	if !bound {
		return nil, fmt.Errorf("%w: the Like does not name its share's post", federation.ErrNotFederated)
	}
	ok, err := s.postEligible(ctx, postID, false)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the liked post no longer passes the target decision", federation.ErrNotFederated)
	}
	// §16.8 Sender prerequisite: the share's aa:Share was recorded sent.
	if err := s.deliveredTo(ctx, shareActivity, peerID, "the grant's aa:Share"); err != nil {
		return nil, err
	}
	var author int64
	if err := s.Pool.QueryRow(ctx, `SELECT author_user_ref FROM posts WHERE id = $1`, postID).Scan(&author); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: the liked post is gone", federation.ErrNotFederated)
		}
		return nil, err
	}
	switch ev, err := snapshotEvidence(ctx, s.Pool, peerID, audience, postID, author); {
	case err != nil:
		return nil, err
	case ev == evidenceInFlight:
		return nil, fmt.Errorf("%w: the post's snapshot under this association is still being delivered", federation.ErrWaitingForDelivery)
	case ev != evidenceDelivered:
		return nil, fmt.Errorf("%w: no snapshot of the post was acknowledged under this association", federation.ErrNotFederated)
	}
	raw, _ := json.Marshal(audience)
	local[federation.MemberAudience] = raw
	return json.Marshal(local)
}

// likeUndo adds aa:audience to an Undo of a Like routed by
// conversationFollowUpRecipients: the same aa:Share id that Like was sent
// under, and only after that Like reached this peer (it waits while the
// Like is queued, and is refused once the Like failed or was never
// queued). Like any retraction it is sent under the recorded grant with no
// check of the grant or the post, so the Undo of a Like the peer accepted
// still goes after that grant ended or was downgraded. An Undo with no
// route (an owner-directed v1 Undo) is unchanged.
func (s ConversationSource) likeUndo(ctx context.Context, activityID, peerID uuid.UUID, likeURI string, payload []byte) ([]byte, error) {
	var audience string
	err := s.Pool.QueryRow(ctx, `SELECT audience_activity_uri
		  FROM federation_conversation_deliveries WHERE activity_id = $1 AND peer_id = $2`,
		activityID, peerID).Scan(&audience)
	if errors.Is(err, pgx.ErrNoRows) {
		return payload, nil // an owner-directed v1 Undo: unchanged
	}
	if err != nil {
		return nil, err
	}
	has, err := s.peerHasConversation(ctx, peerID)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, fmt.Errorf("%w: %w: conversation-1 is no longer negotiated", federation.ErrNotFederated, federation.ErrProfileNotNegotiated)
	}
	// The Like it names: routed to this peer under exactly this audience.
	var likeID uuid.UUID
	err = s.Pool.QueryRow(ctx, `SELECT a.id FROM activities a
		  JOIN federation_conversation_deliveries d ON d.activity_id = a.id AND d.peer_id = $2
		 WHERE a.activity_uri = $1 AND a.activity_type = 'Like' AND a.source = 'local' AND d.audience_activity_uri = $3`,
		likeURI, peerID, audience).Scan(&likeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: the Undo names no Like routed to this peer under its audience", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	if err := s.deliveredTo(ctx, likeID, peerID, "the Like"); err != nil {
		return nil, err
	}
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return nil, fmt.Errorf("%w: Undo payload: %v", federation.ErrNotFederated, err)
	}
	raw, _ := json.Marshal(audience)
	local[federation.MemberAudience] = raw
	return json.Marshal(local)
}

// deliveredTo: the activity's outbox row to the peer is sent (proceed),
// still queued (wait, no attempt counted), or anything else (refused).
func (s ConversationSource) deliveredTo(ctx context.Context, activityID, peerID uuid.UUID, what string) error {
	var status string
	err := s.Pool.QueryRow(ctx, `SELECT status FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2
		 ORDER BY (status = 'sent') DESC LIMIT 1`, activityID, peerID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s was never queued to this peer", federation.ErrNotFederated, what)
	}
	if err != nil {
		return err
	}
	switch status {
	case "sent":
		return nil
	case "queued":
		return fmt.Errorf("%w: %s is not yet delivered", federation.ErrWaitingForDelivery, what)
	}
	return fmt.Errorf("%w: %s was not delivered (%s)", federation.ErrNotFederated, what, status)
}
