// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package emit

import (
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// CommentRef is the typed reference an emit helper needs about a
// comment. Handlers build this from their existing comment-row
// state. The parent fields are zero when the comment is top-level.
type CommentRef struct {
	ID              string // UUID stringified
	PostID          string
	PostTitle       string
	PostAuthorRef   int64
	PostAuthorURI   string
	ParentID        string // empty for top-level
	ParentAuthorRef int64
	ParentAuthorURI string
	Body            string
	Depth           int32 // 0 for top-level, 1+ for replies

	// TargetURI is the commented object's canonical URI on its own
	// origin, the wire `object` of the federated Create (spec v1
	// §7.5.5, #1604). Empty means the local post (PostID on this
	// instance), whose comments have no other instance to go to.
	TargetURI string
	// ParentURI is the parent comment's identity on the wire, for a
	// reply: a comment URI on the target's origin, or the Create
	// activity id of a comment that was itself federated. Empty for a
	// reply means the local parent comment (ParentID on this instance).
	ParentURI string

	// ReceivedAssetID, when set, makes this a top-level comment on a
	// received asset (#1608): the local received record (the commented
	// asset is TargetURI, on its origin, and PostAuthorURI is the record's
	// verified announcing actor). Its payload names that record
	// (ReceivedAssetIDKey) and the asset kind (TargetObjectKindKey) in
	// place of target_post_id and target_post_title, so the post-only
	// lists of a user's own comments never select it; it has no local
	// inReplyTo and no parent, and fires no notification (the asset's
	// owner is on another instance). PostID, PostTitle, PostAuthorRef and
	// the parent fields are ignored.
	ReceivedAssetID string
}

// The local payload keys of a comment on a received asset (#1608). They
// are routing and record metadata only: federation.WireMembers never
// projects them onto the wire, so a receiver sees an ordinary v1 comment
// Create of the asset's URI.
const (
	// ReceivedAssetIDKey names the local received asset record.
	ReceivedAssetIDKey = "target_received_asset_id"
	// TargetObjectKindKey names the kind of the commented object on its
	// origin, "asset"; the outbox reads it to hold the comment to the
	// received-asset rules (a direct asset grant at comment scope, a
	// canonical recipient). A comment on a post has none.
	TargetObjectKindKey = "target_object_kind"
)

// Excerpt returns the first 120 chars of the comment body,
// suitable for the inbox-card render. Centralised here so the
// notification payload + the activity payload agree on what
// "excerpt" means.
func (c CommentRef) Excerpt() string {
	if len(c.Body) <= 120 {
		return c.Body
	}
	return c.Body[:120]
}

// CreateComment builds the Emission for a Create activity wrapping
// a Note with inReplyTo per AP §3 / §B. The Note's `inReplyTo`
// field points at the parent (post for top-level, comment for
// replies); per AP §7.1.2 receivers may forward the activity to
// the parent's audience.
//
// Two notifications fire:
//  1. comment_on_my_post to the post author (always).
//  2. reply_to_my_comment to the parent comment's author (only
//     when this is a reply AND the parent author is different
//     from the post author — the writer's notifier guards on
//     actor != recipient but doesn't dedup across notifications).
func CreateComment(actor ActorContext, comment CommentRef) Emission {
	if comment.ReceivedAssetID != "" {
		return createReceivedAssetComment(actor, comment)
	}
	actorRef := actor.UserRef
	commentObjectURI := actor.ObjectURI(activities.ObjectKindComment, comment.ID)
	postObjectURI := actor.ObjectURI(activities.ObjectKindPost, comment.PostID)

	// inReplyTo is the parent — the post for top-level, the
	// parent comment for replies. It stays in the LOCAL record as
	// before; the wire uses target_uri and in_reply_to_uri (#1604).
	inReplyTo := postObjectURI
	if comment.ParentID != "" {
		inReplyTo = actor.ObjectURI(activities.ObjectKindComment, comment.ParentID)
	}
	// The wire target and parent (spec v1 §7.5.5): `object` is the
	// commented object on its origin, `inReplyTo` only the parent
	// comment of a reply. Explicit, never guessed from a title or host.
	targetURI := comment.TargetURI
	if targetURI == "" {
		targetURI = postObjectURI
	}
	parentURI := comment.ParentURI
	if parentURI == "" && comment.ParentID != "" {
		parentURI = actor.ObjectURI(activities.ObjectKindComment, comment.ParentID)
	}

	em := Emission{
		Activity: activities.Input{
			Type:         federation.ActivityCreate,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     actor.URI(),
			Object: &activities.ObjectRef{
				URI:     commentObjectURI,
				Kind:    activities.ObjectKindComment,
				LocalID: comment.ID,
			},
			To: []string{comment.PostAuthorURI},
			Payload: map[string]any{
				"object_type":       "Note",
				"inReplyTo":         inReplyTo,
				"content":           comment.Body,
				"comment_depth":     comment.Depth + 1, // 1-indexed for human readability
				"target_post_id":    comment.PostID,
				"target_post_title": comment.PostTitle,
				"target_uri":        targetURI,
			},
		},
		Notifications: []NotificationFanout{{
			Recipient:  comment.PostAuthorRef,
			Verb:       "comment_on_my_post",
			TargetKind: "post",
			TargetID:   comment.PostID,
			Payload: map[string]any{
				"post_title":    comment.PostTitle,
				"excerpt":       comment.Excerpt(),
				"comment_id":    comment.ID,
				"comment_depth": comment.Depth + 1,
			},
		}},
	}

	if parentURI != "" {
		em.Activity.Payload["in_reply_to_uri"] = parentURI
	}

	// Reply to a comment whose author is NOT the post author?
	// Fire a second notification for the parent's author. Self-
	// reply dedup happens at the writer's notifier (actor !=
	// recipient gate).
	if comment.ParentID != "" && comment.ParentAuthorRef != 0 && comment.ParentAuthorRef != comment.PostAuthorRef {
		em.Activity.CC = []string{comment.ParentAuthorURI}
		em.Notifications = append(em.Notifications, NotificationFanout{
			Recipient:  comment.ParentAuthorRef,
			Verb:       "reply_to_my_comment",
			TargetKind: "comment",
			TargetID:   comment.ParentID,
			Payload: map[string]any{
				"post_title":    comment.PostTitle,
				"excerpt":       comment.Excerpt(),
				"comment_id":    comment.ID,
				"comment_depth": comment.Depth + 1,
			},
		})
	}
	return em
}

// createReceivedAssetComment is CreateComment for a top-level comment on a
// received asset (comment.ReceivedAssetID set): the comment Create of
// comment.TargetURI, to comment.PostAuthorURI, with object_type, content
// and target_uri as for any comment, the record and kind keys, and nothing
// that names a post, a parent or a notification.
func createReceivedAssetComment(actor ActorContext, comment CommentRef) Emission {
	actorRef := actor.UserRef
	return Emission{
		Activity: activities.Input{
			Type:         federation.ActivityCreate,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     actor.URI(),
			Object: &activities.ObjectRef{
				URI:     actor.ObjectURI(activities.ObjectKindComment, comment.ID),
				Kind:    activities.ObjectKindComment,
				LocalID: comment.ID,
			},
			To: []string{comment.PostAuthorURI},
			Payload: map[string]any{
				"object_type":       "Note",
				"content":           comment.Body,
				"comment_depth":     1,
				"target_uri":        comment.TargetURI,
				ReceivedAssetIDKey:  comment.ReceivedAssetID,
				TargetObjectKindKey: string(activities.ObjectKindAsset),
			},
		},
	}
}

// UpdateComment builds the Emission for an Update of a comment (#1572):
// its author's edit, carrying the new text. Like DeleteComment,
// createActivityURI and to are set only when the editor is the
// comment's own local author and the comment's Create is on record; the
// Update is then federated to exactly where that Create went, naming it
// by that id. published is the edit's time, which the caller keeps
// strictly increasing per comment (spec v1 §7.5.5: receivers order edits
// by it). With createActivityURI empty the Update stays a local record.
//
// No notification: an edit is silent, and @-mentions in the new text do
// not notify.
func UpdateComment(actor ActorContext, commentID, postID, createActivityURI string, to []string, body string, published time.Time) Emission {
	actorRef := actor.UserRef
	commentObjectURI := actor.ObjectURI(activities.ObjectKindComment, commentID)
	payload := map[string]any{
		"object_type":    "Note",
		"content":        body,
		"target_post_id": postID,
	}
	if createActivityURI != "" {
		payload["create_activity_uri"] = createActivityURI
	}
	return Emission{
		Activity: activities.Input{
			Type:         federation.ActivityUpdate,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     actor.URI(),
			Object: &activities.ObjectRef{
				URI:     commentObjectURI,
				Kind:    activities.ObjectKindComment,
				LocalID: commentID,
			},
			To:        to,
			Payload:   payload,
			Published: published,
		},
	}
}

// DeleteComment builds the Emission for a Delete activity per AP
// §6.4. Same Tombstone semantics as DeletePost.
//
// createActivityURI and to are set only when the actor deleting the
// comment is its own local author (#1572): the id of the Create that
// federated it, and that Create's `to` (the commented object's author, the
// actor an encrypted Delete is sealed to). The Delete is then federated to
// exactly where that Create went, naming it by that id. With them empty
// (a moderator deleting someone else's comment, a comment with no Create
// on record) the Delete stays a local record, never sent under an actor
// who did not write the comment.
//
// No notification — comment deletes are silent.
func DeleteComment(actor ActorContext, commentID, postID, createActivityURI string, to []string) Emission {
	actorRef := actor.UserRef
	commentObjectURI := actor.ObjectURI(activities.ObjectKindComment, commentID)
	payload := map[string]any{
		"object_type":    "Note",
		"target_post_id": postID,
	}
	if createActivityURI != "" {
		payload["create_activity_uri"] = createActivityURI
	}
	return Emission{
		Activity: activities.Input{
			Type:         federation.ActivityDelete,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     actor.URI(),
			Object: &activities.ObjectRef{
				URI:     commentObjectURI,
				Kind:    activities.ObjectKindComment,
				LocalID: commentID,
			},
			To:      to,
			Payload: payload,
		},
	}
}

// DeleteReceivedAssetComment builds the Emission for the retraction of a
// top-level comment on a received asset (#1608): DeleteComment for the
// comment's local identity, naming its Create (createActivityURI) and
// addressed to that Create's recorded `to`, with the local received asset
// record (ReceivedAssetIDKey) in place of a post id. It never names a post:
// no target_post_id is recorded, empty or otherwise. The outbox sends it
// where its Create went (priorRecipients); on the wire it is the v1
// Delete of that Create (object_type "Note", object the Create's id).
func DeleteReceivedAssetComment(actor ActorContext, commentID, receivedAssetID, createActivityURI string, to []string) Emission {
	em := DeleteComment(actor, commentID, "", createActivityURI, to)
	delete(em.Activity.Payload, "target_post_id")
	em.Activity.Payload[ReceivedAssetIDKey] = receivedAssetID
	return em
}

// UpdateReceivedAssetComment builds the Emission for its author's edit of a
// top-level comment on a received asset (#1608): UpdateComment for the
// comment's local identity, naming its Create (createActivityURI),
// addressed to that Create's recorded `to`, with the new text and a
// published time the caller keeps strictly increasing per comment, and the
// local received asset record (ReceivedAssetIDKey) in place of a post id:
// no target_post_id is recorded. The caller adds the routing keys the
// Create carried (target_peer_id, target_uri, TargetObjectKindKey), so the
// outbox rechecks the asset's grant before it goes where the Create went.
// On the wire it is the v1 Update of that Create (object_type "Note" and
// content, object the Create's id).
func UpdateReceivedAssetComment(actor ActorContext, commentID, receivedAssetID, createActivityURI string, to []string, body string, published time.Time) Emission {
	em := UpdateComment(actor, commentID, "", createActivityURI, to, body, published)
	delete(em.Activity.Payload, "target_post_id")
	em.Activity.Payload[ReceivedAssetIDKey] = receivedAssetID
	return em
}
