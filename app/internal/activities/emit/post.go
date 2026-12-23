// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package emit

import (
	"encoding/json"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// PostVisibility mirrors the post visibility column shipped in
// Phase 1.13. Drives the activity addressing — public posts CC
// followers, private posts go to no one (federation outbox
// won't deliver), followers-only posts CC just the followers
// collection.
type PostVisibility string

const (
	PostVisibilityPublic    PostVisibility = "public"
	PostVisibilityFollowers PostVisibility = "followers"
	PostVisibilityPrivate   PostVisibility = "private"
)

// CreatePost builds the Emission for a Create activity wrapping
// an aa:Post object per ADR 0043 §"Custom Object Types". The
// post itself becomes the Create's object; addressing flows from
// the post's visibility.
//
// No notification — the post author posting their own post
// doesn't notify themselves. Followers' "new post from someone
// you follow" notification is a future Phase 1.13.K consideration;
// for now Create just records.
func CreatePost(actor ActorContext, post PostRef, visibility PostVisibility) Emission {
	actorRef := actor.UserRef
	objectURI := actor.ObjectURI(activities.ObjectKindPost, post.ID)
	em := Emission{
		Activity: activities.Input{
			Type:         federation.ActivityCreate,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     actor.URI(),
			Object: &activities.ObjectRef{
				URI:     objectURI,
				Kind:    activities.ObjectKindPost,
				LocalID: post.ID,
			},
			Payload: map[string]any{
				"object_type": "aa:Post",
				"title":       post.Title,
				"visibility":  string(visibility),
			},
		},
	}
	// Followers-collection addressing requires §8 to be wired (the
	// followers collection URL). Until that lands, we leave To/CC
	// empty for non-public posts and the federation outbox
	// dispatcher consults federation_shares — which is the
	// authoritative gate per ADR 0043 anyway.
	if visibility == PostVisibilityPublic {
		em.Activity.CC = []string{actor.URI() + "/followers"}
	} else if visibility == PostVisibilityFollowers {
		em.Activity.To = []string{actor.URI() + "/followers"}
	}
	return em
}

// PostRevision is what an author's edit of their own published, public
// post of public tier captured for conversation-1 (#1608, spec v1 §16.8):
// the post as the edit's own UPDATE left it, read in that transaction.
// The caller decides eligibility (the editor is the author, the post is
// published and public, its tier read in the same transaction is
// public); UpdatePost only shapes it.
type PostRevision struct {
	Published       time.Time
	Updated         time.Time
	Title           string
	Description     string
	CommentsEnabled bool
}

// UpdatePost builds the Emission for an Update activity per AP
// §6.3 / §7.3. The full post is the activity's object (S2S
// Update is total replacement per spec); the payload carries the
// post id for fast local lookup.
//
// With a revision (#1608), the payload also records the captured
// snapshot under federation.PostRevisionCaptureKey: the exact aa:post a
// revision of this post carries, its id this activity's object and its
// attributedTo this activity's actor, fixed now and never rebuilt. A
// revision the snapshot rules refuse (a title or a description out of
// bounds) is not recorded, and the Update stays the local record it was.
//
// No notification — passive updates don't ping anyone.
func UpdatePost(actor ActorContext, post PostRef, visibility PostVisibility, revision *PostRevision) Emission {
	actorRef := actor.UserRef
	objectURI := actor.ObjectURI(activities.ObjectKindPost, post.ID)
	em := Emission{
		Activity: activities.Input{
			Type:         federation.ActivityUpdate,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     actor.URI(),
			Object: &activities.ObjectRef{
				URI:     objectURI,
				Kind:    activities.ObjectKindPost,
				LocalID: post.ID,
			},
			Payload: map[string]any{
				"object_type": "aa:Post",
				"title":       post.Title,
				"visibility":  string(visibility),
			},
		},
	}
	if capture, ok := postRevisionCapture(actor.URI(), objectURI, revision); ok {
		em.Activity.Payload[federation.PostRevisionCaptureKey] = capture
	}
	return em
}

// NamedPostRevision builds the revision of one named (user-bound)
// association of the post (#1608, spec v1 §16.8): the UpdatePost record
// of the same edit, with its own id, that also holds route (the peer, the
// share row and its aa:Share id, federation.PostRevisionRouteKey) and its
// share_id, so it is resolved to exactly that peer and named recipient.
// ok is false when the edit captured no revision: nothing is recorded.
func NamedPostRevision(actor ActorContext, post PostRef, visibility PostVisibility, revision *PostRevision,
	route federation.PostRetractionRoute) (Emission, bool) {
	em := UpdatePost(actor, post, visibility, revision)
	if _, ok := em.Activity.Payload[federation.PostRevisionCaptureKey]; !ok {
		return Emission{}, false
	}
	em.Activity.Payload[federation.PostRevisionRouteKey] = map[string]any{
		"peer_id":  route.PeerID,
		"share_id": route.ShareID,
		"audience": route.Audience,
	}
	em.Activity.Payload["share_id"] = route.ShareID
	return em, true
}

// postRevisionCapture shapes a revision as the aa:post snapshot of
// objectURI by actorURI, public, its updated time never before its
// published time (as the bootstrap snapshot), and checks it against the
// snapshot rules. ok is false for no revision or one they refuse.
func postRevisionCapture(actorURI, objectURI string, r *PostRevision) (json.RawMessage, bool) {
	if r == nil {
		return nil, false
	}
	pub, upd := r.Published.UTC(), r.Updated.UTC()
	if upd.Before(pub) {
		upd = pub
	}
	raw, err := json.Marshal(federation.PostSnapshot{
		ID: objectURI, AttributedTo: actorURI,
		Published: pub.Format(time.RFC3339Nano), Updated: upd.Format(time.RFC3339Nano),
		Title: r.Title, Description: r.Description, Sensitivity: "public", CommentsEnabled: r.CommentsEnabled,
	})
	if err != nil {
		return nil, false
	}
	if _, err := federation.ParsePostSnapshot(raw, objectURI, federation.OriginOf(objectURI)); err != nil {
		return nil, false
	}
	return raw, true
}

// DeletePost builds the Emission for a Delete activity per AP
// §6.4 / §7.4. Receivers replace the local object with a Tombstone
// (404 → 410 Gone). Payload carries the local post id so the
// federation outbox + admin audit can answer "what was deleted"
// without needing the (now-tombstoned) object.
//
// No notification.
func DeletePost(actor ActorContext, postID, postTitle string) Emission {
	actorRef := actor.UserRef
	objectURI := actor.ObjectURI(activities.ObjectKindPost, postID)
	return Emission{
		Activity: activities.Input{
			Type:         federation.ActivityDelete,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     actor.URI(),
			Object: &activities.ObjectRef{
				URI:     objectURI,
				Kind:    activities.ObjectKindPost,
				LocalID: postID,
			},
			Payload: map[string]any{
				"object_type": "aa:Post",
				"title":       postTitle, // last-known for audit
			},
		},
	}
}

// RetractPost builds the Emission for a retraction of a post under one
// association (#1608, spec v1 §16.8): a Delete of the post by its author
// (author is the post's author, whoever performed the deletion or
// unpublication on this instance: the snapshot a peer holds names that
// author, and a peer accepts a retraction only from it), carrying route,
// the exact peer, share and aa:Share id its snapshot was delivered under,
// in the local record (federation.PostRetractionKey). On the wire it
// carries aa:audience only, built by the delivery worker: no object_type
// and no content. The v1 Delete of the post (DeletePost) is recorded as
// before, beside it, and stays local.
//
// No notification.
func RetractPost(author ActorContext, postID string, route federation.PostRetractionRoute) Emission {
	actorRef := author.UserRef
	return Emission{
		Activity: activities.Input{
			Type:         federation.ActivityDelete,
			ActivityURI:  author.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     author.URI(),
			Object: &activities.ObjectRef{
				URI:     author.ObjectURI(activities.ObjectKindPost, postID),
				Kind:    activities.ObjectKindPost,
				LocalID: postID,
			},
			Payload: map[string]any{
				federation.PostRetractionKey: map[string]any{
					"peer_id":  route.PeerID,
					"share_id": route.ShareID,
					"audience": route.Audience,
				},
			},
		},
	}
}
