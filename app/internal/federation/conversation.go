// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Profile conversation-1 (#1608, spec v1 §16.8, ADR 0108; a proposed
// draft, not frozen, advertised by this private review candidate through
// peer.CapConversation1 and by no published build). This file holds the wire pieces both sides
// share: the token, the two members, the strict post snapshot, the
// receiver's member checks and the logical digest of a delivery.
//
// The receiver implements, between peers that negotiated both
// conversation-1 and share-lifecycle-1: the bootstrap aa:Share of a post
// carrying aa:post (no aa:audience); a Create of a comment or reply on
// that post, and an Update or a Delete of such a comment, carrying
// aa:audience; an Update of the post (a revision) carrying aa:post and
// aa:audience and no object_type; a Delete of the post (its
// retraction) carrying aa:audience only; and a Like of the post carrying
// aa:audience, with an Undo of such a Like (object_type "Like") carrying
// aa:audience.

package federation

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// ProfileConversation1 is the conversation-1 profile token. It is in
	// effect only together with share-lifecycle-1 (§16.8).
	ProfileConversation1 = "conversation-1"

	// MemberPost is the post snapshot on a bootstrap aa:Share of a post
	// and on an Update of the post (a revision).
	MemberPost = "aa:post"
	// MemberAudience names the aa:Share a conversation delivery is sent
	// under. The bootstrap aa:Share carries none.
	MemberAudience = "aa:audience"

	// PostSnapshotTitleMaxRunes and PostSnapshotDescriptionMaxRunes bound
	// the snapshot (§16.8).
	PostSnapshotTitleMaxRunes       = 500
	PostSnapshotDescriptionMaxRunes = 10000

	// InboxStatusConversationInvalid and InboxStatusAudienceRefused are
	// the two reasons §12.1 proposes for this profile.
	InboxStatusConversationInvalid InboxStatus = "conversation_invalid"
	InboxStatusAudienceRefused     InboxStatus = "audience_refused"
)

var (
	// ErrConversationInvalid: a conversation-1 member, activity or
	// identity does not match §16.8, or a repeated id carries different
	// logical content.
	ErrConversationInvalid = errors.New("federation: conversation_invalid")
	// ErrAudienceRefused: aa:audience names no admitted aa:Share of the
	// sending peer for the post, or a grant that is not live or does not
	// cover the activity.
	ErrAudienceRefused = errors.New("federation: audience_refused")
)

// ConversationInEffect reports whether conversation-1 is in effect with a
// peer: it and share-lifecycle-1 are both in the stored intersection.
func ConversationInEffect(negotiated func(token string) bool) bool {
	return negotiated != nil && negotiated(ProfileConversation1) && negotiated(ProfileShareLifecycle1)
}

// PostSnapshot is the aa:post member (§16.8). Every key is required and
// no other is allowed.
type PostSnapshot struct {
	ID              string `json:"id"`
	AttributedTo    string `json:"attributedTo"`
	Published       string `json:"published"`
	Updated         string `json:"updated"`
	Title           string `json:"title"`
	Description     string `json:"description"`
	Sensitivity     string `json:"sensitivity"`
	CommentsEnabled bool   `json:"commentsEnabled"`
}

var (
	postPathRE     = regexp.MustCompile(`^/posts/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	activityPathRE = regexp.MustCompile(`^/activities/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	actorPathRE    = regexp.MustCompile(`^/users/[^/?#]+$`)
	snapshotKeys   = []string{"id", "attributedTo", "published", "updated", "title", "description", "sensitivity", "commentsEnabled"}
)

// conversationURI reports whether s is an absolute https URI on origin
// whose path matches re, with no user info, query or fragment.
func conversationURI(s, origin string, re *regexp.Regexp) bool {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	return originOf(s) == origin && origin != "" && re.MatchString(u.EscapedPath())
}

// IsPostURI reports whether s is a post object URI (§8.2) on origin.
func IsPostURI(s, origin string) bool { return conversationURI(s, origin, postPathRE) }

// IsActivityURIOn reports whether s is an activity URI (§8.1) on origin.
func IsActivityURIOn(s, origin string) bool { return conversationURI(s, origin, activityPathRE) }

func snapshotTime(s string) (time.Time, bool) {
	if !strings.HasSuffix(s, "Z") {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
}

// ParsePostSnapshot parses and checks an aa:post member for a post object
// on the sender origin: exactly the eight keys, the id equal to object,
// the author on the same origin, UTC timestamps in order, bounded text,
// a known sensitivity. Any failure is ErrConversationInvalid.
func ParsePostSnapshot(raw json.RawMessage, object, origin string) (PostSnapshot, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil || keys == nil {
		return PostSnapshot{}, fmt.Errorf("%w: %s is not an object", ErrConversationInvalid, MemberPost)
	}
	if len(keys) != len(snapshotKeys) {
		return PostSnapshot{}, fmt.Errorf("%w: %s must have exactly %d keys", ErrConversationInvalid, MemberPost, len(snapshotKeys))
	}
	for _, k := range snapshotKeys {
		v, ok := keys[k]
		if !ok {
			return PostSnapshot{}, fmt.Errorf("%w: %s lacks %s", ErrConversationInvalid, MemberPost, k)
		}
		// The exact JSON type, never null: Go's decoder would read a null
		// into a zero string or false.
		t := bytes.TrimSpace(v)
		if k == "commentsEnabled" {
			if !bytes.Equal(t, []byte("true")) && !bytes.Equal(t, []byte("false")) {
				return PostSnapshot{}, fmt.Errorf("%w: %s %s must be a boolean", ErrConversationInvalid, MemberPost, k)
			}
		} else if len(t) == 0 || t[0] != '"' {
			return PostSnapshot{}, fmt.Errorf("%w: %s %s must be a string", ErrConversationInvalid, MemberPost, k)
		}
	}
	var s PostSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return PostSnapshot{}, fmt.Errorf("%w: %s: %v", ErrConversationInvalid, MemberPost, err)
	}
	if s.ID != object || !IsPostURI(s.ID, origin) {
		return PostSnapshot{}, fmt.Errorf("%w: %s id must be the envelope object, a post on the sender origin", ErrConversationInvalid, MemberPost)
	}
	if !conversationURI(s.AttributedTo, origin, actorPathRE) {
		return PostSnapshot{}, fmt.Errorf("%w: %s attributedTo must be an actor on the sender origin", ErrConversationInvalid, MemberPost)
	}
	pub, ok1 := snapshotTime(s.Published)
	upd, ok2 := snapshotTime(s.Updated)
	if !ok1 || !ok2 || upd.Before(pub) {
		return PostSnapshot{}, fmt.Errorf("%w: %s timestamps must be UTC and updated not before published", ErrConversationInvalid, MemberPost)
	}
	if !utf8.ValidString(s.Title) || utf8.RuneCountInString(s.Title) > PostSnapshotTitleMaxRunes ||
		!utf8.ValidString(s.Description) || utf8.RuneCountInString(s.Description) > PostSnapshotDescriptionMaxRunes {
		return PostSnapshot{}, fmt.Errorf("%w: %s title or description out of bounds", ErrConversationInvalid, MemberPost)
	}
	if s.Sensitivity != "public" && s.Sensitivity != "team" {
		return PostSnapshot{}, fmt.Errorf("%w: %s sensitivity must be public or team", ErrConversationInvalid, MemberPost)
	}
	return s, nil
}

// PostRevisionCaptureKey is the local record key of a post revision's
// captured snapshot (#1608, §16.8): the aa:post an author's edit of their
// own published public post of public tier would carry, taken in the
// transaction that recorded the edit (posts UpdatePost) and never
// rebuilt from the post afterwards. It is local only, never projected by
// itself: the delivery worker copies it into aa:post for one recipient
// under its exact route, and WireMembers sends that copy only when it is
// byte for byte the capture.
const PostRevisionCaptureKey = "post_revision_capture"

// PostRevisionCapture returns the captured snapshot a post Update's local
// record holds (PostRevisionCaptureKey), exactly as recorded, and ok when
// it is a valid public snapshot (ParsePostSnapshot on its own id's origin,
// sensitivity public). A record without one, or with one that is not
// valid, is not a revision (ok false): it stays a local record.
func PostRevisionCapture(payload []byte) (json.RawMessage, PostSnapshot, bool) {
	var local map[string]json.RawMessage
	if len(bytes.TrimSpace(payload)) == 0 || json.Unmarshal(payload, &local) != nil {
		return nil, PostSnapshot{}, false
	}
	raw, ok := local[PostRevisionCaptureKey]
	if !ok {
		return nil, PostSnapshot{}, false
	}
	var head struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &head) != nil {
		return nil, PostSnapshot{}, false
	}
	snap, err := ParsePostSnapshot(raw, head.ID, originOf(head.ID))
	if err != nil || snap.Sensitivity != "public" {
		return nil, PostSnapshot{}, false
	}
	return raw, snap, true
}

// LocalLikeIDKey is the local record key of a Like by a user of this
// instance of a post of this instance (#1608, §16.8): the id of the likes
// row its emission inserted, in the same transaction, so the Like is bound
// to exactly that like and an Unlike to exactly its Like. It is local
// only, never projected: a Like that carries it is the one a
// conversation-1 route may send, with the post itself as its object
// (WireObject), and a duplicate like request inserts no row and records no
// Like.
const LocalLikeIDKey = "like_id"

// PostRetractionKey is the local record key of a retraction of a post
// (#1608, §16.8): the exact association its author's earlier snapshot was
// delivered under, one per Delete activity (a peer holding two grants of
// the post gets two Deletes with their own ids). It is recorded with the
// post's deletion or unpublication (posts), only for an association with
// durable evidence that its snapshot was delivered or may have been
// (outbox, federation_conversation_snapshot_deliveries), and is never
// projected by itself: the delivery worker builds aa:audience from the
// route the dispatcher wrote for it.
const PostRetractionKey = "post_retraction"

// PostRetractionRoute is the association a retraction of a post is sent
// under: the peer, the share row and that share's aa:Share id.
type PostRetractionRoute struct {
	PeerID   string `json:"peer_id"`
	ShareID  string `json:"share_id"`
	Audience string `json:"audience"`
}

// ParsePostRetractionRoute returns the route a Delete of a post's local
// record holds (PostRetractionKey), and ok when it names a peer and a
// share by uuid and an absolute https aa:Share id. A record without one,
// such as the v1 Delete of a post (object_type "aa:Post"), stays local.
func ParsePostRetractionRoute(payload []byte) (PostRetractionRoute, bool) {
	var local map[string]json.RawMessage
	if len(bytes.TrimSpace(payload)) == 0 || json.Unmarshal(payload, &local) != nil {
		return PostRetractionRoute{}, false
	}
	raw, ok := local[PostRetractionKey]
	if !ok {
		return PostRetractionRoute{}, false
	}
	var r PostRetractionRoute
	if json.Unmarshal(raw, &r) != nil || !uuidRE.MatchString(r.PeerID) || !uuidRE.MatchString(r.ShareID) || !absoluteHTTPS(r.Audience) {
		return PostRetractionRoute{}, false
	}
	if _, objectType := local[MemberObjectType]; objectType {
		return PostRetractionRoute{}, false
	}
	return r, true
}

// PostRevisionRouteKey is the local record key of a revision of a post
// sent under one named (user-bound) association (#1608, §16.8): an edit
// that captures a revision records the peer-wide revision as before and,
// beside it, one more Update per live named share of the post whose
// snapshot was delivered, or may have been, under it, each with its own id
// and this route (the peer, the share row and that share's aa:Share id).
// The same record names the share (share_id), so the dispatcher resolves
// exactly that share's peer and named recipient. Like PostRetractionKey it
// is never projected: the delivery worker builds aa:audience from the
// route the dispatcher wrote, after checking it is this one.
const PostRevisionRouteKey = "post_revision_route"

// ParsePostRevisionRoute returns the named route a post Update's local
// record holds (PostRevisionRouteKey), and ok when it names a peer and a
// share by uuid and an absolute https aa:Share id, and the record's
// share_id names the same share. A record without one is a peer-wide
// revision (or no revision).
func ParsePostRevisionRoute(payload []byte) (PostRetractionRoute, bool) {
	var local map[string]json.RawMessage
	if len(bytes.TrimSpace(payload)) == 0 || json.Unmarshal(payload, &local) != nil {
		return PostRetractionRoute{}, false
	}
	raw, ok := local[PostRevisionRouteKey]
	if !ok {
		return PostRetractionRoute{}, false
	}
	var r PostRetractionRoute
	var shareID string
	if json.Unmarshal(raw, &r) != nil || !uuidRE.MatchString(r.PeerID) || !uuidRE.MatchString(r.ShareID) || !absoluteHTTPS(r.Audience) ||
		json.Unmarshal(local["share_id"], &shareID) != nil || shareID != r.ShareID {
		return PostRetractionRoute{}, false
	}
	return r, true
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// validateConversationShare checks aa:post on an aa:Share (§16.8): the
// profile in effect, a post share on the sender's origin, no aa:audience
// on the bootstrap, and a valid snapshot naming the share's object.
func validateConversationShare(env *Envelope, mc MemberContext) error {
	if !ConversationInEffect(mc.Negotiated) {
		return fmt.Errorf("%w: %s needs %s and %s", ErrProfileNotNegotiated, MemberPost, ProfileConversation1, ProfileShareLifecycle1)
	}
	if _, ok := env.Extra[MemberAudience]; ok {
		return fmt.Errorf("%w: a bootstrap aa:Share carries no %s", ErrConversationInvalid, MemberAudience)
	}
	kind, err := memberString(env.Extra[MemberObjectKind], MemberObjectKind)
	if err != nil || kind != string(ShareObjectKindPost) {
		return fmt.Errorf("%w: %s is only on a post share", ErrConversationInvalid, MemberPost)
	}
	origin := originOf(env.Actor)
	if !IsPostURI(env.Object, origin) {
		return fmt.Errorf("%w: the shared post must be a post on the sender origin", ErrConversationInvalid)
	}
	_, err = ParsePostSnapshot(env.Extra[MemberPost], env.Object, origin)
	return err
}

// validateConversationCreate checks a comment Create carrying
// aa:audience (§16.8): the profile in effect, the object a post on the
// sender's origin, aa:audience and any inReplyTo activity URIs on the
// sender's origin. The comment members themselves were checked by
// validateCommentCreate.
func validateConversationCreate(env *Envelope, mc MemberContext) error {
	if !ConversationInEffect(mc.Negotiated) {
		return fmt.Errorf("%w: %s needs %s and %s", ErrProfileNotNegotiated, MemberAudience, ProfileConversation1, ProfileShareLifecycle1)
	}
	origin := originOf(env.Actor)
	if !conversationURI(env.Actor, origin, actorPathRE) || !IsActivityURIOn(env.ID, origin) {
		return fmt.Errorf("%w: actor and id must be on the sender origin", ErrConversationInvalid)
	}
	audience, err := memberString(env.Extra[MemberAudience], MemberAudience)
	if err != nil || !IsActivityURIOn(audience, origin) || audience == env.ID {
		return fmt.Errorf("%w: %s must be an aa:Share activity URI on the sender origin", ErrConversationInvalid, MemberAudience)
	}
	if !IsPostURI(env.Object, origin) {
		return fmt.Errorf("%w: the commented post must be a post on the sender origin", ErrConversationInvalid)
	}
	if raw, ok := env.Extra[MemberInReplyTo]; ok {
		parent, err := memberString(raw, MemberInReplyTo)
		if err != nil || !IsActivityURIOn(parent, origin) || parent == env.ID {
			return fmt.Errorf("%w: %s must be a Create activity URI on the sender origin", ErrConversationInvalid, MemberInReplyTo)
		}
	}
	return nil
}

// validateConversationFollowUp checks an Update or a Delete of a comment,
// or an Undo of a Like, carrying aa:audience (§16.8): the profile in
// effect, actor, id and object (the comment's Create id, or the Like's id)
// on the sender's origin, and aa:audience an activity URI on the sender's
// origin other than the activity's own id or its object. The members the
// base rule defines (object_type "Note" or "Like", the object an activity
// of the actor's origin, an edit's content) were checked by the §7.5.4 or
// §7.5.5 rule before this.
func validateConversationFollowUp(env *Envelope, mc MemberContext) error {
	if !ConversationInEffect(mc.Negotiated) {
		return fmt.Errorf("%w: %s needs %s and %s", ErrProfileNotNegotiated, MemberAudience, ProfileConversation1, ProfileShareLifecycle1)
	}
	origin := originOf(env.Actor)
	if !conversationURI(env.Actor, origin, actorPathRE) || !IsActivityURIOn(env.ID, origin) || !IsActivityURIOn(env.Object, origin) {
		return fmt.Errorf("%w: actor, id and the activity it names must be on the sender origin", ErrConversationInvalid)
	}
	audience, err := memberString(env.Extra[MemberAudience], MemberAudience)
	if err != nil || !IsActivityURIOn(audience, origin) || audience == env.ID || audience == env.Object {
		return fmt.Errorf("%w: %s must be an aa:Share activity URI on the sender origin", ErrConversationInvalid, MemberAudience)
	}
	return nil
}

// validateConversationLike checks a Like carrying aa:audience (§16.8): the
// profile in effect, actor and id on the sender's origin, aa:audience an
// activity URI on the sender's origin other than the activity's own id,
// and the object a post on the sender's origin: a peer likes, under this
// profile, only the post it shared. A Like carries no other member.
func validateConversationLike(env *Envelope, mc MemberContext) error {
	if !ConversationInEffect(mc.Negotiated) {
		return fmt.Errorf("%w: a Like with %s needs %s and %s", ErrProfileNotNegotiated, MemberAudience, ProfileConversation1, ProfileShareLifecycle1)
	}
	origin := originOf(env.Actor)
	if !conversationURI(env.Actor, origin, actorPathRE) || !IsActivityURIOn(env.ID, origin) {
		return fmt.Errorf("%w: actor and id must be on the sender origin", ErrConversationInvalid)
	}
	audience, err := memberString(env.Extra[MemberAudience], MemberAudience)
	if err != nil || !IsActivityURIOn(audience, origin) || audience == env.ID {
		return fmt.Errorf("%w: %s must be an aa:Share activity URI on the sender origin", ErrConversationInvalid, MemberAudience)
	}
	if !IsPostURI(env.Object, origin) {
		return fmt.Errorf("%w: the liked post must be a post on the sender origin", ErrConversationInvalid)
	}
	return nil
}

// validateConversationPostRevision checks an Update of a post carrying
// aa:post (§16.8, a revision): the profile in effect, no object_type,
// actor and id on the sender's origin, aa:audience an activity URI on the
// sender's origin other than the activity's own id, the object a post on
// the sender's origin, and a valid snapshot naming that object. The
// revision must be signed by the author its snapshot names (#1608): the
// draft does not say which actor of the origin may revise a post, and
// this receiver admits only its author, the one actor a retraction of the
// post is accepted from.
func validateConversationPostRevision(env *Envelope, mc MemberContext) error {
	if !ConversationInEffect(mc.Negotiated) {
		return fmt.Errorf("%w: %s needs %s and %s", ErrProfileNotNegotiated, MemberPost, ProfileConversation1, ProfileShareLifecycle1)
	}
	if _, ok := env.Extra[MemberObjectType]; ok {
		return fmt.Errorf("%w: a revision of a post carries no %s", ErrConversationInvalid, MemberObjectType)
	}
	origin := originOf(env.Actor)
	if !conversationURI(env.Actor, origin, actorPathRE) || !IsActivityURIOn(env.ID, origin) {
		return fmt.Errorf("%w: actor and id must be on the sender origin", ErrConversationInvalid)
	}
	raw, ok := env.Extra[MemberAudience]
	if !ok {
		return fmt.Errorf("%w: a revision of a post requires %s", ErrConversationInvalid, MemberAudience)
	}
	audience, err := memberString(raw, MemberAudience)
	if err != nil || !IsActivityURIOn(audience, origin) || audience == env.ID {
		return fmt.Errorf("%w: %s must be an aa:Share activity URI on the sender origin", ErrConversationInvalid, MemberAudience)
	}
	if !IsPostURI(env.Object, origin) {
		return fmt.Errorf("%w: the revised post must be a post on the sender origin", ErrConversationInvalid)
	}
	snap, err := ParsePostSnapshot(env.Extra[MemberPost], env.Object, origin)
	if err != nil {
		return err
	}
	if snap.AttributedTo != env.Actor {
		return fmt.Errorf("%w: a revision of a post must be signed by the author its %s names", ErrConversationInvalid, MemberPost)
	}
	return nil
}

// validateConversationPostRetraction checks a Delete of a post carrying
// aa:audience (§16.8, a retraction of the post): the profile in effect,
// actor and id on the sender's origin, aa:audience an activity URI on the
// sender's origin other than the activity's own id, and the object a post
// on the sender's origin. It carries no content: no object_type (it would
// not be classified as this activity), no aa:post, content or inReplyTo.
// Which actor may retract is decided at admission and again at dispatch,
// against the author the receiver recorded for that grant's snapshot
// (or, before any snapshot, the actor a tombstone is keyed to), never
// against the peer alone.
func validateConversationPostRetraction(env *Envelope, mc MemberContext) error {
	if !ConversationInEffect(mc.Negotiated) {
		return fmt.Errorf("%w: a Delete of a post with %s needs %s and %s", ErrProfileNotNegotiated, MemberAudience, ProfileConversation1, ProfileShareLifecycle1)
	}
	for _, k := range []string{MemberPost, MemberContent, MemberInReplyTo} {
		if _, ok := env.Extra[k]; ok {
			return fmt.Errorf("%w: a Delete of a post carries no %s", ErrConversationInvalid, k)
		}
	}
	origin := originOf(env.Actor)
	if !conversationURI(env.Actor, origin, actorPathRE) || !IsActivityURIOn(env.ID, origin) {
		return fmt.Errorf("%w: actor and id must be on the sender origin", ErrConversationInvalid)
	}
	audience, err := memberString(env.Extra[MemberAudience], MemberAudience)
	if err != nil || !IsActivityURIOn(audience, origin) || audience == env.ID {
		return fmt.Errorf("%w: %s must be an aa:Share activity URI on the sender origin", ErrConversationInvalid, MemberAudience)
	}
	if !IsPostURI(env.Object, origin) {
		return fmt.Errorf("%w: the retracted post must be a post on the sender origin", ErrConversationInvalid)
	}
	return nil
}

// BootstrapSnapshotAuthor returns the author named by the aa:post of a
// stored bootstrap aa:Share (its durable envelope, as authenticated at
// receipt): the aa:Share whose id is grantURI, of the post objectURI,
// carrying a snapshot that ParsePostSnapshot accepts on the sender's
// origin. It is "" for any other envelope, one without aa:post (a share
// made before the profile) or one whose snapshot does not parse. The
// author is only ever the snapshot's attributedTo, never the grantor or
// the peer.
func BootstrapSnapshotAuthor(envelopeJSON []byte, grantURI, objectURI string) string {
	env, err := Unmarshal(envelopeJSON)
	if err != nil || env.Type != ActivityAAShare || env.ID != grantURI || env.Object != objectURI {
		return ""
	}
	raw, ok := env.Extra[MemberPost]
	if !ok {
		return ""
	}
	snap, err := ParsePostSnapshot(raw, env.Object, originOf(env.Actor))
	if err != nil {
		return ""
	}
	return snap.AttributedTo
}

// ConversationAudience returns a delivery's aa:audience, or "" when it
// carries none.
func ConversationAudience(env *Envelope) string {
	raw, ok := env.Extra[MemberAudience]
	if !ok {
		return ""
	}
	s, err := memberString(raw, MemberAudience)
	if err != nil {
		return ""
	}
	return s
}

// IsBootstrapShare reports whether env is a conversation-1 bootstrap: an
// aa:Share carrying aa:post.
func IsBootstrapShare(env *Envelope) bool {
	_, ok := env.Extra[MemberPost]
	return env.Type == ActivityAAShare && ok
}

// IsConversationActivity reports whether env is an activity of this
// profile that the receiver applies: a bootstrap aa:Share, a conversation
// Create, an edit or retraction of such a comment, a revision of the post,
// a retraction of the post, a conversation Like or an Undo of one. A
// repeat of one is verified in full and compared (§16.8 Repeated id).
func IsConversationActivity(env *Envelope) bool {
	return IsBootstrapShare(env) || IsConversationCreate(env) || IsConversationCommentFollowUp(env) ||
		IsConversationPostRevision(env) || IsConversationPostRetraction(env) ||
		IsConversationLike(env) || IsConversationLikeUndo(env)
}

// IsConversationLike reports whether env is a conversation-1 Like: a Like
// carrying aa:audience. Its object is the post on the sender's origin,
// never a local object (a Like without aa:audience is the base §7.5.4
// Like of a local object).
func IsConversationLike(env *Envelope) bool {
	_, ok := env.Extra[MemberAudience]
	return env.Type == ActivityLike && ok
}

// IsConversationLikeUndo reports whether env is a conversation-1 Undo of a
// Like: an Undo carrying aa:audience (its object_type is "Like", the only
// Undo a receiver applies). Its object is the Like's id.
func IsConversationLikeUndo(env *Envelope) bool {
	_, ok := env.Extra[MemberAudience]
	return env.Type == ActivityUndo && ok
}

// IsConversationPostRetraction reports whether env is a conversation-1
// retraction of a post: a Delete carrying aa:audience, with no object_type
// (a comment's Delete names "Note") and no aa:tombstone (an asset's
// withdrawal, archival-1). Its object is the post.
func IsConversationPostRetraction(env *Envelope) bool {
	if env.Type != ActivityDelete {
		return false
	}
	_, audience := env.Extra[MemberAudience]
	_, objectType := env.Extra[MemberObjectType]
	_, tombstone := env.Extra[MemberArchivalTombstone]
	return audience && !objectType && !tombstone
}

// IsConversationPostRevision reports whether env is a conversation-1
// revision of a post: an Update carrying aa:post. Its object is the post.
func IsConversationPostRevision(env *Envelope) bool {
	_, ok := env.Extra[MemberPost]
	return env.Type == ActivityUpdate && ok
}

// IsConversationCommentFollowUp reports whether env is a conversation-1
// edit or retraction of a comment: an Update or a Delete with
// object_type "Note" carrying aa:audience. Its object is the comment's
// Create id.
func IsConversationCommentFollowUp(env *Envelope) bool {
	if env.Type != ActivityUpdate && env.Type != ActivityDelete {
		return false
	}
	if _, ok := env.Extra[MemberAudience]; !ok {
		return false
	}
	raw, ok := env.Extra[MemberObjectType]
	if !ok {
		return false
	}
	ot, err := memberString(raw, MemberObjectType)
	return err == nil && ot == CommentObjectType
}

// IsConversationCreate reports whether env is a conversation-1 comment
// Create (a Create carrying aa:audience).
func IsConversationCreate(env *Envelope) bool {
	_, ok := env.Extra[MemberAudience]
	return env.Type == ActivityCreate && ok
}

// ConversationLogicalDigest is the §16.8 logical digest of a delivery:
// SHA-256, lowercase hex, over the RFC 8785 form of the envelope as
// authenticated after any decryption, with exactly aa:audience and
// signature removed. An envelope still carrying its encryption block
// has no logical form yet and is refused.
func ConversationLogicalDigest(env *Envelope) (string, error) {
	if env.Encryption != nil || env.Encrypted != nil {
		return "", fmt.Errorf("%w: the logical digest is taken after decryption", ErrConversationInvalid)
	}
	clone := *env
	clone.Signature = nil
	clone.Extra = make(map[string]json.RawMessage, len(env.Extra))
	for k, v := range env.Extra {
		if k != MemberAudience {
			clone.Extra[k] = v
		}
	}
	raw, err := clone.Marshal()
	if err != nil {
		return "", err
	}
	canonical, err := Canonicalize(raw)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}
