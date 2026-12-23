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
// A comment or reply authored here on a post of this instance is also
// addressed to each live named (user-bound) share of that post at comment
// scope or above, on an enabled and connected peer with both profiles
// (namedConversationRecipients): one delivery row per named share, to exactly
// that share's user, under that share's own route (00124), the same
// activity id and logical content as every other delivery of it. A named
// reply goes under a named share only when its parent was routed under
// exactly that share to exactly that user. At send, a named route is
// checked again against its own share and user, the post, the comment
// itself and the profiles, waits for that share's own aa:Share to that
// user (and a reply's parent under that share and user), and is sealed to
// that user or not sent at all (the delivery worker's sealRequired).
//
// The author's edit (Update) or retraction (Delete) of such a comment goes
// under each named route its Create was sent under, to exactly the user
// that Create's own row was addressed to, while that user is still the
// share's named, canonical recipient (conversationFollowUpRecipients). An
// edit also needs the share live at comment scope, the profiles, and the
// comment still live on a post that passes the target decision; a
// retraction goes under the recorded route also after the share ended or
// was downgraded. At send each is checked again against its own share and
// user, waits for that Create's own row under that share to that user
// (deliveredUnder), and is sealed to that user or not sent at all.
//
// A Like by a user of this instance of such a post is also addressed to
// each live named share whose own association's snapshot qualifies
// (namedConversationRecipients), to that share's user, sealed to that user
// or not sent; its Undo goes under each named route that Like was sent
// under, to exactly the user that Like's own row was addressed to, also
// after the share ended or was downgraded, never under a later grant. At
// send each waits for its own prerequisite under exactly its share and
// user: the Like for that share's aa:Share to that user and its snapshot
// under that association, the Undo for that Like's own row.

package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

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
	// A comment, a reply or a Like also goes to each named share (#1608).
	named, err := r.namedConversationRecipients(ctx, tx, in, target, parentActivityID, parentURI)
	if err != nil {
		return Result{}, err
	}
	out = append(out, named...)
	if len(out) == 0 {
		return Result{Skipped: SkippedRecipientSetEmpty}, nil
	}
	return Result{Recipients: out}, nil
}

// namedConversationRecipients addresses a comment, a reply or a Like
// authored here on a local post (its target decision passed) to each live
// named share of that post at comment scope or above (a named view grant
// takes no conversation content), on an enabled, connected peer with
// conversation-1 and share-lifecycle-1: one recipient per share, the
// share's own named user (its canonical actor on that peer's origin,
// otherwise none), under that share's own route. Each named share is its
// own grant, so it is never folded into another: not into the peer-wide
// choice and not into another named share of the same peer or user. A
// reply goes under a share only when its parent was routed under exactly
// that share to exactly that user; a parent routed to the same peer under
// another grant never stands in for it. A Like (target.snapshotAuthor set)
// goes under a share only when that share's own association qualifies
// (likeAssociationQualifies: a snapshot of the post delivered, or in
// flight, under exactly that share's aa:Share id), so a share-only
// association never stands for an accepted snapshot.
func (r *Resolver) namedConversationRecipients(ctx context.Context, tx rowQuerier, in Input, target conversationTarget, parentActivityID *uuid.UUID, parentURI string) ([]Recipient, error) {
	postID := target.postID
	rows, err := tx.Query(ctx, `SELECT s.id, s.peer_id, a.activity_uri, a.id, s.scope, s.target_user_url, p.instance_url,
		       p.encryption_policy, ARRAY(SELECT jsonb_array_elements_text(p.capabilities))
		  FROM federation_shares s
		  JOIN federation_peers p ON p.id = s.peer_id
		  JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.object_kind = 'post' AND s.object_id = $1
		   AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		   AND s.target_user_url IS NOT NULL
		   AND s.scope IN ('comment', 'annotate', 'remix')
		   AND p.enabled = TRUE AND p.status = 'connected'
		 ORDER BY s.peer_id, s.granted_at, s.id`, postID)
	if err != nil {
		return nil, fmt.Errorf("conversation: named shares: %w", err)
	}
	type candidate struct {
		rec           Recipient
		route         ConversationRoute
		shareActivity uuid.UUID
		instance      string
		caps          []string
	}
	var all []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.route.ShareID, &c.rec.PeerID, &c.route.AudienceURI, &c.shareActivity, &c.rec.Scope, &c.rec.TargetUserURL,
			&c.instance, &c.rec.EncryptionTier, &c.caps); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []Recipient
	for _, c := range all {
		if !federation.ConversationInEffect(func(t string) bool { return containsString(c.caps, t) }) {
			if r.emissionSkippedForPeer != nil {
				r.emissionSkippedForPeer(ctx, c.rec.PeerID, SkippedProfileNotNegotiated, in.Verb)
			}
			continue
		}
		if !namedActorOf(c.rec.TargetUserURL, c.instance) {
			continue
		}
		if target.snapshotAuthor > 0 {
			ok, err := likeAssociationQualifies(ctx, tx, c.rec.PeerID, c.route.AudienceURI, c.shareActivity, postID, target.snapshotAuthor)
			if err != nil {
				return nil, fmt.Errorf("conversation: named snapshot evidence: %w", err)
			}
			if !ok {
				continue
			}
		}
		if parentActivityID != nil {
			var under bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_conversation_deliveries d
				 JOIN federation_outbox o ON o.id = d.outbox_id
				 WHERE d.activity_id = $1 AND d.peer_id = $2 AND d.share_id = $3
				   AND o.conversation_share_id = $3 AND o.target_user_url = $4)`,
				*parentActivityID, c.rec.PeerID, c.route.ShareID, c.rec.TargetUserURL).Scan(&under); err != nil {
				return nil, err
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
	return out, nil
}

// namedActorOf reports whether actor is a canonical actor URI (an https
// /users/<name> path with no user info, query or fragment) on the origin of
// the peer instance instanceURL: the only recipient a named share may name.
func namedActorOf(actor, instanceURL string) bool {
	u, err := url.Parse(actor)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	origin := federation.OriginOf(instanceURL)
	name, ok := strings.CutPrefix(u.EscapedPath(), "/users/")
	return origin != "" && federation.OriginOf(actor) == origin && ok && name != "" && !strings.ContainsAny(name, "/?#")
}

// conversationFollowUpRecipients addresses an Update or a Delete of a
// comment whose Create this author's instance routed under conversation-1,
// or an Undo of a Like it routed so (§16.8 Sender): one recipient per route
// that original was routed under, under exactly the share it was routed
// under (never another grant of the post), on a peer still enabled and
// connected. A peer-wide route goes to the peer as a whole. A named route
// (#1608, a share bound to one user) goes to exactly the user the Create's
// own row under that share was addressed to, only while that user is still
// the share's named user and a canonical actor of the peer's origin: never
// another user's row, and never the share's current user when it differs.
// An edit adds content, so it also needs that share still live at comment
// scope or above, the peer's profiles, and the comment still live on a
// post that passes the target decision; a recipient that fails any of these
// is left out. A retraction (a Delete of a comment, an Undo of a Like)
// needs none of these: it goes under the recorded grant also when that
// grant has ended or was downgraded, never to a successor grant or another
// peer. A Like's Undo goes under its Like's named routes the same way (#1608,
// 00131). routed is false for anything that is not such a follow-up: it then
// takes the v1 path, unchanged.
func (r *Resolver) conversationFollowUpRecipients(ctx context.Context, in Input) (Result, bool, error) {
	edit := in.Verb == string(federation.ActivityUpdate)
	undo := in.Verb == string(federation.ActivityUndo)
	priorType, priorKind := string(federation.ActivityCreate), "comment"
	switch {
	case undo && in.PriorType == string(federation.ActivityLike):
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
		       p.instance_url, s.object_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND s.scope IN ('comment', 'annotate', 'remix'),
		       s.target_user_url,
		       (SELECT o.target_user_url FROM federation_outbox o WHERE o.id = d.outbox_id AND o.conversation_share_id = d.share_id)
		  FROM activities a
		  JOIN federation_conversation_deliveries d ON d.activity_id = a.id
		  JOIN federation_peers p ON p.id = d.peer_id
		  JOIN federation_shares s ON s.id = d.share_id
		 WHERE a.activity_uri = $1 AND a.activity_type = $3 AND a.object_kind = $4
		   AND a.source = 'local' AND a.actor_uri = $2
		   AND EXISTS (SELECT 1 FROM federation_outbox o
		               WHERE (o.id = d.outbox_id OR (d.outbox_id IS NULL AND o.activity_id = a.id AND o.peer_id = d.peer_id
		                      AND o.conversation_share_id IS NULL))
		                 AND o.status IN ('queued', 'sent', 'failed'))
		 ORDER BY d.peer_id, s.target_user_url NULLS FIRST, d.share_id`, in.PriorActivityURI, in.AuthorURI, priorType, priorKind)
	if err != nil {
		return Result{}, true, fmt.Errorf("conversation: follow-up routes: %w", err)
	}
	type route struct {
		rec         Recipient
		conv        ConversationRoute
		usable      bool
		caps        []string
		instance    string
		postID      uuid.UUID
		liveEdit    bool
		shareTarget *string // the share's named user; nil for a peer-wide share
		recorded    *string // the user the Create's own row under this share was addressed to
	}
	var routes []route
	for rows.Next() {
		var rt route
		var enc string
		if err := rows.Scan(&rt.rec.PeerID, &rt.conv.ShareID, &rt.conv.AudienceURI, &enc, &rt.usable, &rt.caps,
			&rt.instance, &rt.postID, &rt.liveEdit, &rt.shareTarget, &rt.recorded); err != nil {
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
		if rt.shareTarget != nil {
			// A named route: exactly the user the original's own row under
			// this share was addressed to (a comment's Create, or a Like),
			// still the share's named user and a canonical actor of this
			// peer.
			if rt.recorded == nil || *rt.recorded != *rt.shareTarget || !namedActorOf(*rt.recorded, rt.instance) {
				continue
			}
			rt.rec.TargetUserURL = *rt.recorded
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
// federation.ErrWaitingForDelivery. recipientActor is the delivery row's
// own recipient ("" for the peer as a whole): a post's snapshot, revision
// and retraction are built only for the exact recipient of their share.
//
// outboxID is the delivery row's id (zero when built for no row): every
// conversation-1 route is read for exactly that row (deliveryRoute).
func (s ConversationSource) Members(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipientActor string, t federation.ActivityType, objectKind, objectURI string, payload []byte) ([]byte, error) {
	switch {
	case t == federation.ActivityAAShare && objectKind == "post":
		return s.bootstrap(ctx, activityID, peerID, recipientActor, objectURI, payload)
	case t == federation.ActivityCreate && objectKind == "comment":
		return s.comment(ctx, activityID, peerID, outboxID, recipientActor, payload)
	case (t == federation.ActivityUpdate || t == federation.ActivityDelete) && objectKind == "comment":
		return s.followUp(ctx, activityID, peerID, outboxID, recipientActor, t == federation.ActivityUpdate, payload)
	case t == federation.ActivityUpdate && objectKind == "post":
		return s.postRevision(ctx, activityID, peerID, outboxID, recipientActor, objectURI, payload)
	case t == federation.ActivityDelete && objectKind == "post":
		return s.postRetraction(ctx, activityID, peerID, outboxID, recipientActor, objectURI, payload)
	case t == federation.ActivityLike && objectKind == "post":
		return s.like(ctx, activityID, peerID, outboxID, recipientActor, payload)
	case t == federation.ActivityUndo && objectKind == "activity":
		return s.likeUndo(ctx, activityID, peerID, outboxID, recipientActor, objectURI, payload)
	}
	return payload, nil
}

// deliveryRoute is the conversation-1 route of one delivery row (#1608,
// 00124): the share, its aa:Share id (aa:audience) and the parent the row
// was queued under. A row that names its share (conversation_share_id) is
// read only through the route linked to it, which must name the same
// share (otherwise federation.ErrNotFederated: it is never sent under
// another association). A row that names none (a v1 row, or one queued
// before 00124 whose route could not be linked), or no row (outboxID
// zero), reads the activity's one unlinked route to the peer, as before:
// pgx.ErrNoRows when there is none (the caller's v1 branch), and
// federation.ErrNotFederated when there are several.
func (s ConversationSource) deliveryRoute(ctx context.Context, activityID, peerID, outboxID uuid.UUID) (shareID uuid.UUID, audience string, parent *string, err error) {
	if outboxID != (uuid.UUID{}) {
		var marked, linked pgtype.UUID
		var linkedAudience *string
		err = s.Pool.QueryRow(ctx, `SELECT o.conversation_share_id, d.share_id, d.audience_activity_uri, d.parent_activity_uri
			  FROM federation_outbox o LEFT JOIN federation_conversation_deliveries d ON d.outbox_id = o.id
			 WHERE o.id = $1 AND o.activity_id = $2 AND o.peer_id = $3`, outboxID, activityID, peerID).
			Scan(&marked, &linked, &linkedAudience, &parent)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return uuid.UUID{}, "", nil, fmt.Errorf("%w: the delivery row is not this activity's to this peer", federation.ErrNotFederated)
		case err != nil:
			return uuid.UUID{}, "", nil, err
		case marked.Valid || linked.Valid:
			if !marked.Valid || !linked.Valid || marked.Bytes != linked.Bytes || linkedAudience == nil {
				return uuid.UUID{}, "", nil, fmt.Errorf("%w: a conversation row is sent only under the route of its own share", federation.ErrNotFederated)
			}
			return uuid.UUID(linked.Bytes), *linkedAudience, parent, nil
		}
		parent = nil
	}
	var n int
	var share pgtype.UUID
	var aud *string
	err = s.Pool.QueryRow(ctx, `SELECT count(*), (array_agg(share_id))[1], (array_agg(audience_activity_uri))[1], (array_agg(parent_activity_uri))[1]
		  FROM federation_conversation_deliveries WHERE activity_id = $1 AND peer_id = $2 AND outbox_id IS NULL`,
		activityID, peerID).Scan(&n, &share, &aud, &parent)
	switch {
	case err != nil:
		return uuid.UUID{}, "", nil, err
	case n == 0:
		return uuid.UUID{}, "", nil, pgx.ErrNoRows
	case n > 1 || !share.Valid || aud == nil:
		return uuid.UUID{}, "", nil, fmt.Errorf("%w: several unlinked routes of this activity to this peer", federation.ErrNotFederated)
	}
	return uuid.UUID(share.Bytes), *aud, parent, nil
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

// bootstrap adds aa:post to an aa:Share of a post when the share is live
// and at view scope or above (§16.8: the snapshot needs view;
// conversation content still needs comment, conversationRecipients), the
// peer negotiated both profiles, and the post passes the target decision.
// A peer-wide share's delivery is to the peer as a whole and its post
// must allow comments, as before. A named (user-bound) share's snapshot is
// built only for its own aa:Share activity, delivered to exactly its named
// user (recipientActor, the row's own recipient), and needs no comments:
// the snapshot depends on the live view grant alone (#1608 named view).
// A successor share carries its own snapshot too: an earlier grant of the
// tuple may have been sent without one. Otherwise the share is sent as
// before, with no snapshot.
func (s ConversationSource) bootstrap(ctx context.Context, activityID, peerID uuid.UUID, recipientActor, baseObject string, payload []byte) ([]byte, error) {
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
	var postID, grantActivity uuid.UUID
	var live bool
	var scope string
	var target *string
	err = s.Pool.QueryRow(ctx, `SELECT s.object_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW()), s.scope, s.target_user_url, s.granted_activity_id
		  FROM federation_shares s WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
		shareID, peerID).Scan(&postID, &live, &scope, &target, &grantActivity)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!live || !federation.ShareScope(scope).Covers(federation.ShareScopeView))) {
		return payload, nil
	}
	if err != nil {
		return nil, err
	}
	named := target != nil
	if named && (*target == "" || recipientActor != *target || grantActivity != activityID) {
		// Not this named share's own aa:Share to its own user: no snapshot.
		return payload, nil
	}
	if !named && recipientActor != "" {
		return payload, nil
	}
	ok, err := s.postEligible(ctx, postID, !named)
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
//
// A named route (its share names a user) is checked again exactly: the
// route is this row's own (linked to it, 00124), the share is still live,
// named, of this post at comment scope or above, and names exactly this
// row's recipient, a canonical actor of this peer; the comment is still a
// live comment of the activity's author on that post; and the prerequisites
// are that share's own aa:Share row to that user and, for a reply, the
// parent's row under exactly that share to that user (deliveredUnder),
// never another grant's or the peer's. The worker seals it to that user or
// does not send it (sealRequired).
func (s ConversationSource) comment(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipientActor string, payload []byte) ([]byte, error) {
	shareID, audience, parent, err := s.deliveryRoute(ctx, activityID, peerID, outboxID)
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
	var target *string
	var instance string
	err = s.Pool.QueryRow(ctx, `SELECT s.object_id, s.granted_activity_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND s.scope IN ('comment', 'annotate', 'remix'),
		       s.target_user_url, p.instance_url
		  FROM federation_shares s JOIN federation_peers p ON p.id = s.peer_id
		 WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
		shareID, peerID).Scan(&postID, &shareActivity, &live, &target, &instance)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return nil, fmt.Errorf("%w: the share this comment was routed under is no longer live at comment scope", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	named := target != nil
	if named {
		if outboxID == (uuid.UUID{}) || *target != recipientActor || !namedActorOf(*target, instance) {
			return nil, fmt.Errorf("%w: a named comment is sent only to its own share's user under its own route", federation.ErrNotFederated)
		}
		var bound bool
		if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM activities a
			 JOIN comments c ON c.id::text = a.object_local_id
			 WHERE a.id = $1 AND a.object_kind = 'comment' AND a.source = 'local' AND c.deleted_at IS NULL
			   AND c.target_kind = 'post' AND c.target_id = $2 AND c.author_user_ref = a.actor_user_ref)`,
			activityID, postID).Scan(&bound); err != nil {
			return nil, err
		}
		if !bound {
			return nil, fmt.Errorf("%w: the comment is no longer a live comment of its author on the named share's post", federation.ErrNotFederated)
		}
	}
	ok, err := s.postEligible(ctx, postID, true)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the commented post no longer passes the target decision", federation.ErrNotFederated)
	}
	// §16.8 Sender prerequisite: the share's aa:Share row to this peer is
	// sent, which the worker records only for a stored receipt; for a named
	// share, its own row to its own user.
	if named {
		err = s.deliveredUnder(ctx, shareActivity, peerID, *target, nil, "the named grant's aa:Share")
	} else {
		err = s.deliveredTo(ctx, shareActivity, peerID, "the grant's aa:Share")
	}
	if err != nil {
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
		if named {
			err = s.deliveredUnder(ctx, parentID, peerID, *target, &shareID, "the reply's parent under this named grant")
		} else {
			err = s.deliveredTo(ctx, parentID, peerID, "the reply's parent")
		}
		if err != nil {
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
// sent under. Both are sent only after that Create reached the peer under
// the same grant: a peer-wide follow-up after the Create's row to the peer
// as a whole under exactly that share (or, for a route queued before 00124
// and never linked, the Create's one unlinked row, only while that route is
// its single unlinked route to the peer), a named one after the Create's
// own row under exactly that share to exactly that user (deliveredUnder),
// so each route waits on its own. An edit is checked again at send like new content: the share still
// live at comment scope, both profiles, the post still passing the target
// decision, and the comment still live, by its author, on that post. A
// retraction is sent under the recorded grant with no check of the grant's
// life or scope, the post or the comment, which its own author just
// removed.
//
// A named route (its share names a user, #1608) is checked again exactly,
// edit and retraction alike: the route is this row's own, and the share
// still names exactly this row's recipient, a canonical actor of this
// peer. The worker seals it to that user or does not send it
// (sealRequired). A row addressed to one user under a share that names
// none is never sent.
func (s ConversationSource) followUp(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipientActor string, edit bool, payload []byte) ([]byte, error) {
	shareID, audience, _, err := s.deliveryRoute(ctx, activityID, peerID, outboxID)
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
	var postID uuid.UUID
	var live bool
	var target *string
	var instance string
	err = s.Pool.QueryRow(ctx, `SELECT s.object_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND s.scope IN ('comment', 'annotate', 'remix'),
		       s.target_user_url, p.instance_url
		  FROM federation_shares s JOIN federation_peers p ON p.id = s.peer_id
		 WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
		shareID, peerID).Scan(&postID, &live, &target, &instance)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	named := found && target != nil
	switch {
	case named:
		if outboxID == (uuid.UUID{}) || *target != recipientActor || !namedActorOf(*target, instance) {
			return nil, fmt.Errorf("%w: a named follow-up is sent only to its own share's user under its own route", federation.ErrNotFederated)
		}
	case recipientActor != "":
		return nil, fmt.Errorf("%w: a follow-up addressed to one user is sent only under that user's named share", federation.ErrNotFederated)
	}
	if edit {
		if !found || !live {
			return nil, fmt.Errorf("%w: the share this comment was routed under is no longer live at comment scope", federation.ErrNotFederated)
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
	// reached this peer under the same grant, never through another
	// route's row (another grant's, peer-wide or named, also when both are
	// addressed to the peer as a whole).
	if named {
		err = s.deliveredUnder(ctx, createID, peerID, *target, &shareID, "the comment's Create under this named grant")
	} else {
		// A peer-wide route: the Create's own route under exactly this
		// share. A linked route (00124) waits for the Create's row to the
		// peer as a whole under that share. A route queued before 00124 and
		// never linked waits for the Create's one unlinked row to the peer as
		// a whole, only while it is the Create's single unlinked route to
		// this peer; with several, no unlinked row can be told to be this
		// grant's, and the follow-up is refused.
		var linked bool
		var unlinked int
		err = s.Pool.QueryRow(ctx, `SELECT d.outbox_id IS NOT NULL,
			       (SELECT count(*) FROM federation_conversation_deliveries u
			         WHERE u.activity_id = d.activity_id AND u.peer_id = d.peer_id AND u.outbox_id IS NULL)
			  FROM federation_conversation_deliveries d
			 WHERE d.activity_id = $1 AND d.peer_id = $2 AND d.share_id = $3`, createID, peerID, shareID).Scan(&linked, &unlinked)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			err = fmt.Errorf("%w: the comment's Create was never routed under this grant to this peer", federation.ErrNotFederated)
		case err != nil:
		case linked:
			err = s.deliveredUnder(ctx, createID, peerID, "", &shareID, "the comment's Create under this grant")
		case unlinked != 1:
			err = fmt.Errorf("%w: the comment's Create has several unlinked routes to this peer", federation.ErrNotFederated)
		default:
			var status string
			err = s.Pool.QueryRow(ctx, `SELECT o.status FROM federation_outbox o
				 WHERE o.activity_id = $1 AND o.peer_id = $2 AND o.target_user_url IS NULL AND o.conversation_share_id IS NULL
				   AND NOT EXISTS (SELECT 1 FROM federation_conversation_deliveries d WHERE d.outbox_id = o.id)`,
				createID, peerID).Scan(&status)
			err = deliveryState(err, status, "the comment's Create under this grant")
		}
	}
	if err != nil {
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
//
// A named route (its share names a user, #1608) is checked again exactly:
// the route is this row's own, the share is still live at comment scope or
// above and names exactly this row's recipient, a canonical actor of this
// peer; its prerequisites are that share's own aa:Share row to that user
// (deliveredUnder) and the snapshot under exactly that association. The
// worker seals it to that user or does not send it (sealRequired). A row
// addressed to one user under a share that names none is never sent.
func (s ConversationSource) like(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipientActor string, payload []byte) ([]byte, error) {
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return nil, fmt.Errorf("%w: Like payload: %v", federation.ErrNotFederated, err)
	}
	shareID, audience, _, err := s.deliveryRoute(ctx, activityID, peerID, outboxID)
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
	var target *string
	var instance string
	err = s.Pool.QueryRow(ctx, `SELECT s.object_id, s.granted_activity_id,
		       s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		       AND s.scope IN ('comment', 'annotate', 'remix'),
		       s.target_user_url, p.instance_url
		  FROM federation_shares s JOIN federation_peers p ON p.id = s.peer_id
		 WHERE s.id = $1 AND s.peer_id = $2 AND s.object_kind = 'post'`,
		shareID, peerID).Scan(&postID, &shareActivity, &live, &target, &instance)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return nil, fmt.Errorf("%w: the share this Like was routed under is no longer live at comment scope", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	named := target != nil
	switch {
	case named:
		if outboxID == (uuid.UUID{}) || *target != recipientActor || !namedActorOf(*target, instance) {
			return nil, fmt.Errorf("%w: a named Like is sent only to its own share's user under its own route", federation.ErrNotFederated)
		}
	case recipientActor != "":
		return nil, fmt.Errorf("%w: a Like addressed to one user is sent only under that user's named share", federation.ErrNotFederated)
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
	// §16.8 Sender prerequisite: the share's aa:Share was recorded sent; for
	// a named share, its own row to its own user.
	if named {
		err = s.deliveredUnder(ctx, shareActivity, peerID, *target, nil, "the named grant's aa:Share")
	} else {
		err = s.deliveredTo(ctx, shareActivity, peerID, "the grant's aa:Share")
	}
	if err != nil {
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
// under, and only after that Like reached this peer under the same grant
// (it waits while the Like's row is queued, and is refused once that row
// failed or was never queued). Like any retraction it is sent under the
// recorded grant with no check of the grant's life or scope or the post, so
// the Undo of a Like the peer accepted still goes after that grant ended or
// was downgraded. An Undo with no route (an owner-directed v1 Undo) is
// unchanged.
//
// The prerequisite is the Like's own route under exactly this share
// (#1608): for a named route (its share names a user), the Like's row under
// that share to exactly this row's recipient, who must still be the
// share's named user, a canonical actor of this peer (the worker seals the
// Undo to that user or does not send it); for a peer-wide route, the Like's
// row to the peer as a whole under that share (deliveredUnder), or, for a
// route queued before 00124 and never linked, the Like's one unlinked row,
// only while that route is the Like's single unlinked route to this peer.
// Another grant's row, peer-wide or named, never stands in.
func (s ConversationSource) likeUndo(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipientActor, likeURI string, payload []byte) ([]byte, error) {
	shareID, audience, _, err := s.deliveryRoute(ctx, activityID, peerID, outboxID)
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
	// The Like it names: routed to this peer under exactly this share.
	var likeID uuid.UUID
	var linked bool
	err = s.Pool.QueryRow(ctx, `SELECT a.id, d.outbox_id IS NOT NULL FROM activities a
		  JOIN federation_conversation_deliveries d ON d.activity_id = a.id AND d.peer_id = $2
		 WHERE a.activity_uri = $1 AND a.activity_type = 'Like' AND a.source = 'local'
		   AND d.audience_activity_uri = $3 AND d.share_id = $4`,
		likeURI, peerID, audience, shareID).Scan(&likeID, &linked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: the Undo names no Like routed to this peer under its grant", federation.ErrNotFederated)
	}
	if err != nil {
		return nil, err
	}
	var target *string
	var instance string
	err = s.Pool.QueryRow(ctx, `SELECT s.target_user_url, p.instance_url
		  FROM federation_shares s JOIN federation_peers p ON p.id = s.peer_id
		 WHERE s.id = $1 AND s.peer_id = $2`, shareID, peerID).Scan(&target, &instance)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	named := found && target != nil
	switch {
	case named:
		if outboxID == (uuid.UUID{}) || *target != recipientActor || !namedActorOf(*target, instance) {
			return nil, fmt.Errorf("%w: a named Undo is sent only to its own share's user under its own route", federation.ErrNotFederated)
		}
		err = s.deliveredUnder(ctx, likeID, peerID, *target, &shareID, "the Like under this named grant")
	case recipientActor != "":
		return nil, fmt.Errorf("%w: an Undo addressed to one user is sent only under that user's named share", federation.ErrNotFederated)
	case linked:
		err = s.deliveredUnder(ctx, likeID, peerID, "", &shareID, "the Like under this grant")
	default:
		var unlinked int
		if err = s.Pool.QueryRow(ctx, `SELECT count(*) FROM federation_conversation_deliveries
			 WHERE activity_id = $1 AND peer_id = $2 AND outbox_id IS NULL`, likeID, peerID).Scan(&unlinked); err != nil {
			return nil, err
		}
		if unlinked != 1 {
			return nil, fmt.Errorf("%w: the Like has several unlinked routes to this peer", federation.ErrNotFederated)
		}
		var status string
		err = s.Pool.QueryRow(ctx, `SELECT o.status FROM federation_outbox o
			 WHERE o.activity_id = $1 AND o.peer_id = $2 AND o.target_user_url IS NULL AND o.conversation_share_id IS NULL
			   AND NOT EXISTS (SELECT 1 FROM federation_conversation_deliveries d WHERE d.outbox_id = o.id)`,
			likeID, peerID).Scan(&status)
		err = deliveryState(err, status, "the Like under this grant")
	}
	if err != nil {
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
	return deliveryState(err, status, what)
}

// deliveredUnder is deliveredTo for exactly one delivery: the activity's
// outbox row to the peer addressed to exactly recipient ("" the peer as a
// whole, a row addressed to no user) and, when share is set, queued under
// exactly that share with its route linked to it (00124). No other row of
// the activity to the peer (another grant's, another user's, the peer's as
// a whole for a user, a user's for the peer) is read.
func (s ConversationSource) deliveredUnder(ctx context.Context, activityID, peerID uuid.UUID, recipient string, share *uuid.UUID, what string) error {
	var shareArg pgtype.UUID
	if share != nil {
		shareArg = pgtype.UUID{Bytes: *share, Valid: true}
	}
	var status string
	err := s.Pool.QueryRow(ctx, `SELECT o.status FROM federation_outbox o
		 WHERE o.activity_id = $1 AND o.peer_id = $2 AND o.target_user_url IS NOT DISTINCT FROM NULLIF($3, '')
		   AND ($4::uuid IS NULL OR (o.conversation_share_id = $4 AND EXISTS (SELECT 1 FROM federation_conversation_deliveries d
		        WHERE d.outbox_id = o.id AND d.share_id = $4)))
		 ORDER BY (o.status = 'sent') DESC LIMIT 1`, activityID, peerID, recipient, shareArg).Scan(&status)
	return deliveryState(err, status, what)
}

// deliveryState maps one prerequisite row's read: sent proceeds, queued
// waits (no attempt counted), none or anything else refuses.
func deliveryState(err error, status, what string) error {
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
