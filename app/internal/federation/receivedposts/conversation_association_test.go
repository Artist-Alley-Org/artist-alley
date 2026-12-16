// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 (migration 00126): the exact-grant association of a received
// conversation comment and Like with the received post they were applied
// under, written by the receiver when it applies them, and the read API's
// conversation and Like count shown through it. Skips without
// AA_DB_PASSWORD, like every receivedposts database test.

package receivedposts_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

type shownComment struct {
	ActivityURI string `json:"activity_uri"`
	Content     string `json:"content"`
}

// conversationShown is the read API's answer to caller for received post id: the
// comments it shows and its conversation Like count.
func (f *convFx) conversationShown(caller int64, id uuid.UUID) ([]shownComment, int) {
	f.t.Helper()
	h := &receivedposts.Handler{Service: f.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: caller})
	resp, err := h.GetReceivedPost(ctx, openapi.GetReceivedPostRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitGetReceivedPostResponse(w); err != nil || w.Code != http.StatusOK {
		f.t.Fatalf("read: %d %v", w.Code, err)
	}
	var out struct {
		Comments []shownComment `json:"comments"`
		Likes    *int           `json:"conversation_like_count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		f.t.Fatal(err)
	}
	likes := -1
	if out.Likes != nil {
		likes = *out.Likes
	}
	return out.Comments, likes
}

type commentAssoc struct {
	n        int
	content  string
	revision string
	deleted  bool
}

// commentAssocOf is the association of this peer's comment activity with
// the fixture's received post.
func (f *convFx) commentAssocOf(activity string) commentAssoc {
	f.t.Helper()
	return f.commentAssocAt(activity, f.receivedID(), f.grant)
}

// commentAssocAt is the association of this peer's comment activity with
// the received post post of grant.
func (f *convFx) commentAssocAt(activity string, post uuid.UUID, grant string) commentAssoc {
	f.t.Helper()
	var a commentAssoc
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*), COALESCE(max(a.content), ''), COALESCE(max(a.revision_activity_uri), ''),
		       COALESCE(bool_or(a.deleted_at IS NOT NULL), FALSE)
		  FROM federation_received_comment_associations a JOIN federation_received_post_comments c ON c.id = a.comment_id
		 WHERE c.peer_id = $1 AND c.activity_uri = $2 AND a.received_post_id = $3 AND a.grant_activity_uri = $4`,
		f.peerID, activity, post, grant).Scan(&a.n, &a.content, &a.revision, &a.deleted); err != nil {
		f.t.Fatal(err)
	}
	return a
}

// commentAssociations is how many associations this peer's comment
// activity has, with any received post.
func (f *convFx) commentAssociations(activity string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_comment_associations a
		  JOIN federation_received_post_comments c ON c.id = a.comment_id WHERE c.peer_id = $1 AND c.activity_uri = $2`,
		f.peerID, activity).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// receivedPostOf is the id of grant's own received post.
func (f *convFx) receivedPostOf(grant string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, grant).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// under is env, a conversation activity, delivered under grant: the same
// logical activity (the logical digest leaves aa:audience out).
func under(env *federation.Envelope, grant string) *federation.Envelope {
	c := *env
	c.Extra = make(map[string]json.RawMessage, len(env.Extra))
	for k, v := range env.Extra {
		c.Extra[k] = v
	}
	c.Extra[federation.MemberAudience], _ = json.Marshal(grant)
	return &c
}

// A comment applied under the fixture's grant is associated with that
// grant's received post, and the association follows its edit and its
// retraction; the read API shows the conversation through the
// associations only.
func TestConversationAssociation_FollowsTheAppliedComment(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	reader, id := f.commenter(), f.receivedID()
	c1, actor := f.created()
	if a := f.commentAssocOf(c1.ID); a.n != 1 || a.content != "Nice lighting." || a.revision != "" || a.deleted {
		t.Fatalf("association after the comment: %+v", a)
	}
	edit := f.followUp(c1.ID, actor, f.grant, "Better lighting.", c1.Published.Add(time.Second))
	if applied, refused, _ := f.apply(edit); !applied || refused != "" {
		t.Fatalf("edit: applied %v refused %s", applied, refused)
	}
	if a := f.commentAssocOf(c1.ID); a.n != 1 || a.content != "Better lighting." || a.revision != edit.ID || a.deleted {
		t.Fatalf("association after the edit: %+v", a)
	}
	c2, _ := f.created()
	if comments, _ := f.conversationShown(reader, id); len(comments) != 2 {
		t.Fatalf("shown %+v; want both comments", comments)
	}
	// A comment with no association is not shown: the read goes through
	// the associations.
	if _, err := f.pool.Exec(context.Background(), `DELETE FROM federation_received_comment_associations a USING federation_received_post_comments c
		 WHERE c.id = a.comment_id AND c.peer_id = $1 AND c.activity_uri = $2`, f.peerID, c2.ID); err != nil {
		t.Fatal(err)
	}
	comments, _ := f.conversationShown(reader, id)
	if len(comments) != 1 || comments[0].ActivityURI != c1.ID || comments[0].Content != "Better lighting." {
		t.Fatalf("shown %+v; want only the associated comment with its edit", comments)
	}
	del := f.followUp(c1.ID, actor, f.grant, "", c1.Published.Add(2*time.Second))
	if applied, refused, _ := f.apply(del); !applied || refused != "" {
		t.Fatalf("retraction: applied %v refused %s", applied, refused)
	}
	if a := f.commentAssocOf(c1.ID); a.n != 1 || a.content != "" || !a.deleted {
		t.Fatalf("association after the retraction: %+v", a)
	}
	if comments, _ := f.conversationShown(reader, id); len(comments) != 0 {
		t.Fatalf("shown %+v after the retraction", comments)
	}
}

// A conversation Like applied under the fixture's grant is associated
// with that grant's received post, and its Undo too; the read API's count
// follows the association.
func TestConversationAssociation_LikeAndUndo(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	reader, id := f.commenter(), f.receivedID()
	actor := f.origin + "/users/alice"
	like := f.likeOf(f.grant, f.post, actor)
	wantApplied(t, "Like", f.applyLike(like))
	assoc := func() (n int, undone bool) {
		t.Helper()
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*), COALESCE(bool_or(a.undone_at IS NOT NULL), FALSE)
			  FROM federation_received_conversation_like_associations a JOIN federation_received_conversation_likes l ON l.id = a.like_id
			 WHERE l.peer_id = $1 AND l.activity_uri = $2 AND a.received_post_id = $3 AND a.grant_activity_uri = $4`,
			f.peerID, like.ID, id, f.grant).Scan(&n, &undone); err != nil {
			t.Fatal(err)
		}
		return n, undone
	}
	if n, undone := assoc(); n != 1 || undone {
		t.Fatalf("Like association %d undone %v", n, undone)
	}
	if _, likes := f.conversationShown(reader, id); likes != 1 {
		t.Fatalf("count %d; want 1", likes)
	}
	wantApplied(t, "Undo", f.applyUndo(f.undoOf(like.ID, f.grant, actor)))
	if n, undone := assoc(); n != 1 || !undone {
		t.Fatalf("after the Undo: association %d undone %v", n, undone)
	}
	if _, likes := f.conversationShown(reader, id); likes != 0 {
		t.Fatalf("count %d after the Undo; want 0", likes)
	}
}

// The 00126 backfill, run as written in the migration on rows shaped as
// before it (no association), associates every comment and Like whose
// stored grant is exactly its received post's, with its current state and
// its receipt time; a comment whose stored grant matches no received post
// gets none; and running it again changes nothing.
func TestMigration00126_BackfillExactAssociations(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	ctx := context.Background()
	raw, err := os.ReadFile(filepath.Join("..", "..", "db", "migrations", "00126_federation_received_conversation_associations.sql"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	i, j := strings.Index(src, "-- backfill:begin"), strings.Index(src, "-- backfill:end")
	if i < 0 || j < i {
		t.Fatal("no backfill block in 00126")
	}
	backfill := src[i:j]
	c1, actor := f.created()
	edit := f.followUp(c1.ID, actor, f.grant, "Edited.", c1.Published.Add(time.Second))
	if applied, _, _ := f.apply(edit); !applied {
		t.Fatal("edit not applied")
	}
	c2, _ := f.created()
	del := f.followUp(c2.ID, actor, f.grant, "", c2.Published.Add(time.Second))
	if applied, _, _ := f.apply(del); !applied {
		t.Fatal("retraction not applied")
	}
	c3, _ := f.created()
	like := f.likeOf(f.grant, f.post, actor)
	wantApplied(t, "Like", f.applyLike(like))
	wantApplied(t, "Undo", f.applyUndo(f.undoOf(like.ID, f.grant, actor)))

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Before 00126: no association. c3's stored grant matches no received
	// post.
	for _, q := range []string{
		`DELETE FROM federation_received_comment_associations a USING federation_received_post_comments c WHERE c.id = a.comment_id AND c.peer_id = $1`,
		`DELETE FROM federation_received_conversation_like_associations a USING federation_received_conversation_likes l WHERE l.id = a.like_id AND l.peer_id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, f.peerID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE federation_received_post_comments SET grant_activity_uri = $3 WHERE peer_id = $1 AND activity_uri = $2`,
		f.peerID, c3.ID, f.origin+"/activities/"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		if _, err := tx.Exec(ctx, backfill); err != nil {
			t.Fatalf("backfill pass %d: %v", pass, err)
		}
		var exact, total int
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE a.received_post_id = c.received_post_id AND a.grant_activity_uri = c.grant_activity_uri
		          AND a.content = c.content AND a.revision_activity_uri IS NOT DISTINCT FROM c.revision_activity_uri
		          AND a.revision_published_seconds IS NOT DISTINCT FROM c.revision_published_seconds
		          AND a.revision_published_nanos IS NOT DISTINCT FROM c.revision_published_nanos
		          AND a.deleted_at IS NOT DISTINCT FROM c.deleted_at AND a.deleted_activity_uri IS NOT DISTINCT FROM c.deleted_activity_uri
		          AND a.created_at = c.received_at), count(*)
			  FROM federation_received_comment_associations a JOIN federation_received_post_comments c ON c.id = a.comment_id
			 WHERE c.peer_id = $1`, f.peerID).Scan(&exact, &total); err != nil {
			t.Fatal(err)
		}
		if exact != 2 || total != 2 {
			t.Fatalf("pass %d: %d comment associations, %d exact; want the two exact ones (c1 edited, c2 retracted)", pass, total, exact)
		}
		var none int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM federation_received_comment_associations a JOIN federation_received_post_comments c ON c.id = a.comment_id
			 WHERE c.peer_id = $1 AND c.activity_uri = $2`, f.peerID, c3.ID).Scan(&none); err != nil || none != 0 {
			t.Fatalf("pass %d: the unmatched comment has %d associations (%v)", pass, none, err)
		}
		var likeExact int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM federation_received_conversation_like_associations a JOIN federation_received_conversation_likes l ON l.id = a.like_id
			 WHERE l.peer_id = $1 AND l.activity_uri = $2 AND a.received_post_id = l.received_post_id AND a.grant_activity_uri = l.grant_activity_uri
			   AND a.undone_at IS NOT DISTINCT FROM l.undone_at AND a.undo_activity_uri IS NOT DISTINCT FROM l.undo_activity_uri AND a.created_at = l.received_at
			   AND a.undone_at IS NOT NULL`, f.peerID, like.ID).Scan(&likeExact); err != nil || likeExact != 1 {
			t.Fatalf("pass %d: %d exact undone Like associations (%v); want 1", pass, likeExact, err)
		}
	}
}

// A received comment and Like are owned by their peer, not by the first
// received post they were applied under (#1608, migration 00127). With a
// second structurally valid association of each (installed by the
// fixture: a second live peer-wide grant of the same post and its own
// received post), removing the first received post removes only its own
// associations: the comment and the Like stay, without a first post, and
// the second grant's reader still sees them through its own association.
// The receiver refuses, without error, a follow-up or a reply that names
// a comment whose first post is gone. Removing the peer removes the
// contributions and every association.
func TestContributionLifetime_FirstReceivedPostRemoved(t *testing.T) {
	f := newConvFx(t, "clock_timestamp() + interval '1 hour'")
	ctx := context.Background()
	reader, first := f.commenter(), f.receivedID()
	c, actor := f.created()
	like := f.likeOf(f.grant, f.post, actor)
	wantApplied(t, "Like", f.applyLike(like))

	g2 := f.origin + "/activities/" + uuid.NewString()
	f.exec(`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'post', $4, 'comment', 'live')`, f.peerID, g2, f.origin+"/users/bob", f.post)
	var second uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour', 'Lighting pass.', 'public', TRUE, now(), now(), 'fixture') RETURNING id`,
		f.peerID, g2, f.post, f.origin+"/users/alice").Scan(&second); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO federation_received_comment_associations (comment_id, received_post_id, grant_activity_uri, content)
		 SELECT id, $3, $4, content FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, c.ID, second, g2)
	f.exec(`INSERT INTO federation_received_conversation_like_associations (like_id, received_post_id, grant_activity_uri)
		 SELECT id, $3, $4 FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, like.ID, second, g2)

	counts := func() (comments, likes, commentAssocs, likeAssocs int, commentPointer, likePointer bool) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `SELECT
		      (SELECT count(*) FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2),
		      (SELECT count(*) FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $3),
		      (SELECT count(*) FROM federation_received_comment_associations a JOIN federation_received_post_comments x ON x.id = a.comment_id
		        WHERE x.peer_id = $1 AND x.activity_uri = $2),
		      (SELECT count(*) FROM federation_received_conversation_like_associations a JOIN federation_received_conversation_likes x ON x.id = a.like_id
		        WHERE x.peer_id = $1 AND x.activity_uri = $3),
		      COALESCE((SELECT received_post_id IS NOT NULL FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2), FALSE),
		      COALESCE((SELECT received_post_id IS NOT NULL FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $3), FALSE)`,
			f.peerID, c.ID, like.ID).Scan(&comments, &likes, &commentAssocs, &likeAssocs, &commentPointer, &likePointer); err != nil {
			t.Fatal(err)
		}
		return
	}
	if cm, lk, ca, la, cp, lp := counts(); cm != 1 || lk != 1 || ca != 2 || la != 2 || !cp || !lp {
		t.Fatalf("before: comments %d likes %d associations %d/%d pointers %v/%v", cm, lk, ca, la, cp, lp)
	}

	f.exec(`DELETE FROM federation_received_posts WHERE id = $1`, first)
	if cm, lk, ca, la, cp, lp := counts(); cm != 1 || lk != 1 || ca != 1 || la != 1 || cp || lp {
		t.Fatalf("after removing the first received post: comments %d likes %d associations %d/%d pointers %v/%v; want the contributions kept, one association each, no first post",
			cm, lk, ca, la, cp, lp)
	}
	comments, likes := f.conversationShown(reader, second)
	if len(comments) != 1 || comments[0].ActivityURI != c.ID || comments[0].Content != "Nice lighting." || likes != 1 {
		t.Fatalf("the second grant's reader sees %+v, count %d; want the comment and one Like through its association", comments, likes)
	}
	if code, _ := f.readable(reader, first); code != http.StatusNotFound {
		t.Fatalf("the removed received post reads %d", code)
	}

	// A follow-up naming the comment under the grant whose received post is
	// gone is refused, never an error: that association went with its post.
	edit := f.followUp(c.ID, actor, f.grant, "Edited.", c.Published.Add(time.Second))
	if dec, err := f.svc.ApplyCommentFollowUp(ctx, f.peerID, edit); err != nil || dec.Applied {
		t.Fatalf("follow-up under the removed post: %+v %v", dec, err)
	}
	// Under the second grant the comment keeps its association: a follow-up
	// and a reply resolve through it (#1608), and the comment's own row,
	// with no first post, mirrors nothing.
	edit2 := f.followUp(c.ID, actor, g2, "Edited under the second grant.", c.Published.Add(2*time.Second))
	wantApplied(t, "follow-up through the surviving association", f.decide(f.svc.ApplyCommentFollowUp, edit2))
	if a := f.commentAssocAt(c.ID, second, g2); a.n != 1 || a.content != "Edited under the second grant." || a.revision != edit2.ID {
		t.Fatalf("the surviving association after its edit: %+v", a)
	}
	if content, _, revision := f.row(c.ID); content != "Nice lighting." || revision != "" {
		t.Fatalf("the comment's own row changed with no first post: %q %q", content, revision)
	}
	reply := f.comment()
	reply.Published = c.Published.Add(10 * time.Second) // shown after its parent
	reply.Extra[federation.MemberAudience], _ = json.Marshal(g2)
	reply.Extra[federation.MemberInReplyTo], _ = json.Marshal(c.ID)
	wantApplied(t, "reply resolved through the surviving parent association", f.decide(f.svc.ApplyComment, reply))
	if comments, _ := f.conversationShown(reader, second); len(comments) != 2 || comments[0].Content != "Edited under the second grant." {
		t.Fatalf("the second grant's reader sees %+v; want the edited comment and its reply", comments)
	}

	// The peer owns the contributions: removing it removes them and every
	// association.
	f.exec(`DELETE FROM federation_peers WHERE id = $1`, f.peerID)
	if cm, lk, ca, la, _, _ := counts(); cm != 0 || lk != 0 || ca != 0 || la != 0 {
		t.Fatalf("after removing the peer: comments %d likes %d associations %d/%d", cm, lk, ca, la)
	}
}

// One logical comment, two exact grants (#1608, ADR 0108 "One activity,
// several audiences"): a peer-wide comment grant of the post and the
// successor that supersedes it in the same tuple (applied one after the
// other: two live grants of one tuple are refused). The same Create applied
// under each is one root with two associations; a repeated delivery never
// resets an association; an edit applies only to the association of its
// exact grant, only while that grant is live; the retraction of the
// original's association after its grant ended leaves the successor's; a
// reply resolves its parent only through the parent's association with its
// own grant's received post; and the successor's association survives the
// removal of the first received post.
func TestCommentAssociation_OriginalAndSuccessorGrants(t *testing.T) {
	f := newConvFx(t, "NULL")
	reader, original, originalPost := f.commenter(), f.grant, f.receivedID()
	actor := f.alice()
	c := f.comment()
	wantApplied(t, "Create under the original", f.decide(f.svc.ApplyComment, c))
	early := f.comment() // a parent applied under the original only
	wantApplied(t, "second Create under the original", f.decide(f.svc.ApplyComment, early))
	e1 := f.followUp(c.ID, actor, original, "Edited under the original.", c.Published.Add(time.Second))
	wantApplied(t, "edit under the original", f.decide(f.svc.ApplyCommentFollowUp, e1))
	// A repeated delivery after an edit keeps the edit.
	wantApplied(t, "repeated Create under the original", f.decide(f.svc.ApplyComment, c))
	if a := f.commentAssocAt(c.ID, originalPost, original); a.n != 1 || a.content != "Edited under the original." || a.revision != e1.ID || a.deleted {
		t.Fatalf("the original's association after a repeated Create: %+v", a)
	}

	// The original ends; its successor is live, with its own snapshot.
	next, _ := f.successor(original, "comment", false)
	f.storeBootstrap(next, f.post, actor, time.Now().UTC().Truncate(time.Second), "Harbour")
	nextPost := f.receivedPostOf(next)
	wantRefused(t, "Create under the ended original", f.decide(f.svc.ApplyComment, c), federation.InboxStatusAudienceRefused)
	wantApplied(t, "the same Create under the successor", f.decide(f.svc.ApplyComment, under(c, next)))
	if n := f.stored(c.ID); n != 1 {
		t.Fatalf("%d roots; want one logical comment", n)
	}
	if n := f.commentAssociations(c.ID); n != 2 {
		t.Fatalf("%d associations; want one per grant", n)
	}
	if a := f.commentAssocAt(c.ID, nextPost, next); a.n != 1 || a.content != "Nice lighting." || a.revision != "" || a.deleted {
		t.Fatalf("the successor's association: %+v; want the Create as delivered", a)
	}
	if a := f.commentAssocAt(c.ID, originalPost, original); a.content != "Edited under the original." || a.revision != e1.ID {
		t.Fatalf("the original's association changed: %+v", a)
	}
	// Another activity under the same id is never applied as this comment.
	other := under(c, next)
	other.Extra[federation.MemberContent], _ = json.Marshal("Not the same comment.")
	wantRefused(t, "a different Create under the same id", f.decide(f.svc.ApplyComment, other), federation.InboxStatusConversationInvalid)
	if n := f.commentAssociations(c.ID); n != 2 {
		t.Fatalf("%d associations after a different Create", n)
	}

	// An edit only while its exact grant is live, to its own association.
	wantRefused(t, "edit under the ended original", f.decide(f.svc.ApplyCommentFollowUp,
		f.followUp(c.ID, actor, original, "Late.", c.Published.Add(3*time.Second))), federation.InboxStatusAudienceRefused)
	e2 := f.followUp(c.ID, actor, next, "Edited under the successor.", c.Published.Add(2*time.Second))
	wantApplied(t, "edit under the successor", f.decide(f.svc.ApplyCommentFollowUp, e2))
	if a := f.commentAssocAt(c.ID, nextPost, next); a.content != "Edited under the successor." || a.revision != e2.ID {
		t.Fatalf("the successor's association after its edit: %+v", a)
	}
	if a := f.commentAssocAt(c.ID, originalPost, original); a.content != "Edited under the original." || a.revision != e1.ID {
		t.Fatalf("the successor's edit changed the original's association: %+v", a)
	}
	if content, deleted, revision := f.row(c.ID); content != "Edited under the original." || deleted || revision != e1.ID {
		t.Fatalf("the comment's own row %q %v %q; want its first association mirrored", content, deleted, revision)
	}
	wantApplied(t, "repeated Create under the successor after its edit", f.decide(f.svc.ApplyComment, under(c, next)))
	if a := f.commentAssocAt(c.ID, nextPost, next); a.content != "Edited under the successor." || a.revision != e2.ID {
		t.Fatalf("a repeated delivery reset the successor's association: %+v", a)
	}

	// The retraction of the original's association after its grant ended
	// leaves the successor's.
	wantApplied(t, "retraction under the ended original", f.decide(f.svc.ApplyCommentFollowUp,
		f.followUp(c.ID, actor, original, "", c.Published.Add(4*time.Second))))
	if a := f.commentAssocAt(c.ID, originalPost, original); a.content != "" || !a.deleted {
		t.Fatalf("the original's association after its retraction: %+v", a)
	}
	if _, deleted, _ := f.row(c.ID); !deleted {
		t.Fatal("the comment's own row does not mirror its first association's retraction")
	}
	if a := f.commentAssocAt(c.ID, nextPost, next); a.content != "Edited under the successor." || a.deleted {
		t.Fatalf("the original's retraction changed the successor's association: %+v", a)
	}

	// A reply resolves its parent through the parent's association with
	// its own grant's received post only.
	reply := under(f.comment(), next)
	reply.Published = c.Published.Add(10 * time.Second) // shown after its parent
	reply.Extra[federation.MemberInReplyTo], _ = json.Marshal(c.ID)
	wantApplied(t, "reply to the comment under the successor", f.decide(f.svc.ApplyComment, reply))
	orphan := under(f.comment(), next)
	orphan.Extra[federation.MemberInReplyTo], _ = json.Marshal(early.ID)
	wantRefused(t, "reply to a parent applied under the original only", f.decide(f.svc.ApplyComment, orphan), federation.InboxStatusConversationInvalid)
	if n := f.stored(orphan.ID); n != 0 {
		t.Fatal("a refused reply was stored")
	}
	if comments, _ := f.conversationShown(reader, nextPost); len(comments) != 2 || comments[0].Content != "Edited under the successor." || comments[1].ActivityURI != reply.ID {
		t.Fatalf("the successor's reader sees %+v; want the comment as edited under it and the reply", comments)
	}

	// The first received post goes: the successor's association survives,
	// and follow-ups resolve through it.
	f.exec(`DELETE FROM federation_received_posts WHERE id = $1`, originalPost)
	if n := f.commentAssociations(c.ID); n != 1 {
		t.Fatalf("%d associations after the first post went; want the successor's", n)
	}
	e3 := f.followUp(c.ID, actor, next, "Edited once more.", c.Published.Add(5*time.Second))
	wantApplied(t, "edit through the surviving association", f.decide(f.svc.ApplyCommentFollowUp, e3))
	wantApplied(t, "retraction through the surviving association", f.decide(f.svc.ApplyCommentFollowUp,
		f.followUp(c.ID, actor, next, "", c.Published.Add(6*time.Second))))
	// A repeated delivery after the retraction keeps it.
	wantApplied(t, "repeated Create under the successor after its retraction", f.decide(f.svc.ApplyComment, under(c, next)))
	if a := f.commentAssocAt(c.ID, nextPost, next); a.content != "" || !a.deleted {
		t.Fatalf("a repeated delivery reset the retracted association: %+v", a)
	}
	if comments, _ := f.conversationShown(reader, nextPost); len(comments) != 1 || comments[0].ActivityURI != reply.ID {
		t.Fatalf("after the retraction the successor's reader sees %+v; want the reply only", comments)
	}
}

// After a comment's first valid Create under the original grant, its
// actor's retraction under a further applied, live, peer-wide comment grant
// of the same post (here the successor) can arrive before that grant's own
// Create: it is that grant's early retraction, recorded for that grant
// only. The Create then applied under the successor is associated already
// retracted, and the original's association and the comment's own row are
// untouched. Refused, and recorded nowhere: another actor's retraction, an
// edit under the further grant before its Create, and a retraction under a
// grant of another post.
func TestCommentAssociation_EarlyRetractionUnderAFurtherGrant(t *testing.T) {
	f := newConvFx(t, "NULL")
	ctx := context.Background()
	reader, actor, original, originalPost := f.commenter(), f.alice(), f.grant, f.receivedID()
	c := f.comment()
	wantApplied(t, "Create under the original", f.decide(f.svc.ApplyComment, c))
	next, _ := f.successor(original, "comment", false)
	otherPost := f.origin + "/posts/" + uuid.NewString()
	other := f.origin + "/activities/" + uuid.NewString()
	f.grantFor(other, otherPost, "comment")
	tombstones := func(grant string) int {
		t.Helper()
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_post_comment_tombstones
			 WHERE peer_id = $1 AND original_activity_uri = $2 AND grant_activity_uri = $3`, f.peerID, c.ID, grant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	untouched := func(what string) {
		t.Helper()
		if a := f.commentAssocAt(c.ID, originalPost, original); a.n != 1 || a.content != "Nice lighting." || a.revision != "" || a.deleted {
			t.Fatalf("%s: the original's association %+v", what, a)
		}
		if content, deleted, revision := f.row(c.ID); content != "Nice lighting." || deleted || revision != "" {
			t.Fatalf("%s: the comment's own row %q %v %q", what, content, deleted, revision)
		}
	}

	wantRefused(t, "another actor's retraction under the successor", f.decide(f.svc.ApplyCommentFollowUp,
		f.followUp(c.ID, f.bob(), next, "", c.Published.Add(time.Second))), federation.InboxStatusConversationInvalid)
	wantRefused(t, "an edit under the successor before its Create", f.decide(f.svc.ApplyCommentFollowUp,
		f.followUp(c.ID, actor, next, "Edited.", c.Published.Add(time.Second))), federation.InboxStatusConversationInvalid)
	wantRefused(t, "a retraction under a grant of another post", f.decide(f.svc.ApplyCommentFollowUp,
		f.followUp(c.ID, actor, other, "", c.Published.Add(time.Second))), federation.InboxStatusConversationInvalid)
	if n, m := tombstones(next), tombstones(other); n != 0 || m != 0 {
		t.Fatalf("refusals recorded tombstones: successor %d, other post %d", n, m)
	}
	untouched("after the refusals")

	// The actor's retraction under the successor, before its snapshot and
	// its Create: that grant's early retraction.
	del := f.followUp(c.ID, actor, next, "", c.Published.Add(2*time.Second))
	wantApplied(t, "early retraction under the successor", f.decide(f.svc.ApplyCommentFollowUp, del))
	wantApplied(t, "the same retraction again", f.decide(f.svc.ApplyCommentFollowUp, del))
	if n := tombstones(next); n != 1 {
		t.Fatalf("%d tombstones under the successor; want 1", n)
	}
	if n := tombstones(original); n != 0 {
		t.Fatalf("%d tombstones under the original", n)
	}
	untouched("after the early retraction")

	f.storeBootstrap(next, f.post, actor, time.Now().UTC().Truncate(time.Second), "Harbour")
	nextPost := f.receivedPostOf(next)
	wantApplied(t, "the same Create under the successor", f.decide(f.svc.ApplyComment, under(c, next)))
	if a := f.commentAssocAt(c.ID, nextPost, next); a.n != 1 || a.content != "" || !a.deleted {
		t.Fatalf("the successor's association: %+v; want it retracted from the start", a)
	}
	if n, roots := f.commentAssociations(c.ID), f.stored(c.ID); n != 2 || roots != 1 {
		t.Fatalf("%d associations, %d roots; want 2 and 1", n, roots)
	}
	untouched("after the successor's Create")
	if comments, _ := f.conversationShown(reader, nextPost); len(comments) != 0 {
		t.Fatalf("the successor's reader sees %+v; want nothing", comments)
	}
}

// An association with a received post under another grant than that
// post's own is never taken for that grant's: a Create, an edit and a
// retraction under that grant are refused, nothing is stored, and the
// stored row is unchanged (fail closed). The mismatched row is installed
// by the fixture; the receiver never writes one.
func TestCommentAssociation_MismatchedAssociationFailsClosed(t *testing.T) {
	f := newConvFx(t, "NULL")
	actor, original := f.alice(), f.grant
	c := f.comment()
	wantApplied(t, "Create under the original", f.decide(f.svc.ApplyComment, c))
	next, _ := f.successor(original, "comment", false)
	f.storeBootstrap(next, f.post, actor, time.Now().UTC().Truncate(time.Second), "Harbour")
	nextPost := f.receivedPostOf(next)
	f.exec(`INSERT INTO federation_received_comment_associations (comment_id, received_post_id, grant_activity_uri, content)
		 SELECT id, $3, $4, 'Mismatched.' FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2`,
		f.peerID, c.ID, nextPost, original)
	wantRefused(t, "Create under the successor", f.decide(f.svc.ApplyComment, under(c, next)), federation.InboxStatusConversationInvalid)
	wantRefused(t, "edit under the successor", f.decide(f.svc.ApplyCommentFollowUp,
		f.followUp(c.ID, actor, next, "Edited.", c.Published.Add(time.Second))), federation.InboxStatusConversationInvalid)
	wantRefused(t, "retraction under the successor", f.decide(f.svc.ApplyCommentFollowUp,
		f.followUp(c.ID, actor, next, "", c.Published.Add(2*time.Second))), federation.InboxStatusConversationInvalid)
	if a := f.commentAssocAt(c.ID, nextPost, original); a.n != 1 || a.content != "Mismatched." || a.deleted {
		t.Fatalf("the mismatched row changed: %+v", a)
	}
	if a := f.commentAssocAt(c.ID, nextPost, next); a.n != 0 {
		t.Fatalf("a successor association was written: %+v", a)
	}
	var tomb int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_comment_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2`, f.peerID, c.ID).Scan(&tomb); err != nil || tomb != 0 {
		t.Fatalf("%d tombstones (%v)", tomb, err)
	}
}
