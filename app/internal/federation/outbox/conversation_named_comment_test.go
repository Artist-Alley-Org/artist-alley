// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8: the sender of a named comment Create (a comment or
// reply by a user of this instance on a post of this instance, under a
// share bound to one user of a peer), through the production dispatcher,
// resolver, member source and delivery worker against fake peers (retrFx),
// with the worker's per-recipient encryption hooks wired as boot wires
// them. Skips without AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

// namedFx is retrFx with the author's encryption key, per-peer e2e
// support and per-actor recipient keys the worker reads at send.
type namedFx struct {
	*retrFx
	senderPub []byte
	mu        sync.Mutex
	e2e       map[uuid.UUID]bool
	pub, priv map[string][]byte
}

func newNamedFx(t *testing.T) *namedFx {
	t.Helper()
	f := &namedFx{retrFx: newRetrFx(t), e2e: map[uuid.UUID]bool{}, pub: map[string][]byte{}, priv: map[string][]byte{}}
	f.senderPub = seedSenderKeypair(t, context.Background(), f.pool, f.ref)
	f.worker.SetPeerSupportsE2E(func(_ context.Context, id uuid.UUID) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.e2e[id]
	})
	f.worker.SetRecipientEncKey(func(_ context.Context, actor string) ([]byte, int32, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if k, ok := f.pub[actor]; ok {
			return k, 1, nil
		}
		return nil, 0, outbox.ErrTestRecipientKeyMissing
	})
	t.Cleanup(func() {
		for _, p := range f.posts {
			_, _ = f.pool.Exec(context.Background(), `DELETE FROM comments WHERE target_id = $1`, p)
		}
	})
	return f
}

// e2ePeer is a peer with caps that supports e2e.
func (f *namedFx) e2ePeer(caps []string) *fakePeer {
	p := f.peer(caps)
	f.mu.Lock()
	f.e2e[p.id] = true
	f.mu.Unlock()
	return p
}

// user is a user of peer p with an encryption key the worker can read.
func (f *namedFx) user(p *fakePeer, name string) string {
	actor := p.url + "/users/" + name + "-" + randHex(3)
	pub, priv := freshRecipientKeypair(f.t)
	f.mu.Lock()
	f.pub[actor], f.priv[actor] = pub, priv
	f.mu.Unlock()
	return actor
}

// dropKey makes actor's key unavailable to the worker.
func (f *namedFx) dropKey(actor string) {
	f.mu.Lock()
	delete(f.pub, actor)
	f.mu.Unlock()
}

// namedGrant commits a share of post to p bound to target at scope and its
// aa:Share, as the grant handler does, and queues it.
func (f *namedFx) namedGrant(post uuid.UUID, p *fakePeer, target, scope string) share {
	f.t.Helper()
	g := share{id: uuid.New()}
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	em := emit.Share(emit.ActorContext{UserRef: f.ref, Username: f.name, BaseURL: dispatcherTestBase}, emit.ShareRef{
		ShareID: g.id, ObjectKind: federation.ShareObjectKindPost, ObjectID: post, PeerURL: p.url, TargetUserURL: target,
		Scope: federation.ShareScope(scope),
	})
	g.activityURI = em.Activity.ActivityURI
	rec, err := f.w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		f.t.Fatal(err)
	}
	g.activity = rec.ID
	if _, err := tx.Exec(ctx, `INSERT INTO federation_shares (id, grantor_user_ref, object_kind, object_id, peer_id, target_user_url,
		    scope, granted_activity_id) VALUES ($1, $2, 'post', $3, $4, $5, $6, $7)`, g.id, f.ref, post, p.id, target, scope, rec.ID); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.drain()
	return g
}

// localComment is a comment of this instance and its Create.
type localComment struct {
	id, root uuid.UUID
	depth    int32
	activity uuid.UUID
	uri      string
}

// comment records author's comment (a reply when parent is set) on post
// with body, as the comment handler does (the comment row and its Create
// in one transaction), and dispatches it.
func (f *namedFx) comment(author int64, authorName string, post uuid.UUID, parent *localComment, body string) localComment {
	f.t.Helper()
	c := localComment{id: uuid.New()}
	c.root = c.id
	ref := emit.CommentRef{ID: c.id.String(), PostID: post.String(), PostTitle: "Harbour", PostAuthorRef: f.ref, PostAuthorURI: f.actor, Body: body}
	var parentID *uuid.UUID
	if parent != nil {
		c.root, c.depth, parentID = parent.root, parent.depth+1, &parent.id
		ref.ParentID, ref.Depth = parent.id.String(), c.depth
	}
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO comments (id, target_kind, target_id, parent_id, root_id, depth, author_user_ref, body)
		 VALUES ($1, 'post', $2, $3, $4, $5, $6, $7)`, c.id, post, parentID, c.root, c.depth, author, body); err != nil {
		f.t.Fatal(err)
	}
	em := emit.CreateComment(emit.ActorContext{UserRef: author, Username: authorName, BaseURL: dispatcherTestBase}, ref)
	c.uri = em.Activity.ActivityURI
	rec, err := f.w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		f.t.Fatal(err)
	}
	c.activity = rec.ID
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.drain()
	return c
}

// row is one outbox row of an activity to a peer.
type row struct {
	id                       uuid.UUID
	status, lastErr, refused string
	sensitivity              string
	encrypted                bool
	share                    *uuid.UUID
}

// rows are the outbox rows of activity to p, by recipient ("" the peer).
func (f *namedFx) rows(activity uuid.UUID, p *fakePeer) map[string]row {
	f.t.Helper()
	r, err := f.pool.Query(context.Background(), `SELECT id, COALESCE(target_user_url, ''), status, COALESCE(last_error, ''),
		       COALESCE(refused_reason, ''), COALESCE(sensitivity, ''), was_encrypted, conversation_share_id
		  FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`, activity, p.id)
	if err != nil {
		f.t.Fatal(err)
	}
	defer r.Close()
	out := map[string]row{}
	for r.Next() {
		var x row
		var to string
		if err := r.Scan(&x.id, &to, &x.status, &x.lastErr, &x.refused, &x.sensitivity, &x.encrypted, &x.share); err != nil {
			f.t.Fatal(err)
		}
		out[to] = x
	}
	return out
}

// wantRecipients wants activity's rows to p addressed to exactly want.
func (f *namedFx) wantRecipients(what string, activity uuid.UUID, p *fakePeer, want ...string) map[string]row {
	f.t.Helper()
	got := f.rows(activity, p)
	if len(got) != len(want) {
		f.t.Fatalf("%s: rows to %v, want %v", what, keys(got), want)
	}
	for _, w := range want {
		if _, ok := got[w]; !ok {
			f.t.Fatalf("%s: rows to %v, want %v", what, keys(got), want)
		}
	}
	return got
}

func keys(m map[string]row) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// opened is a sealed envelope p received, opened with recipient's key.
type opened struct {
	recipientKey string
	ciphertext   string
	members      map[string]json.RawMessage
}

// sealedTo is every envelope with id activityURI (a comment's Create,
// Update or Delete) p received sealed, by the recipient its encryption
// block names, opened with that recipient's key; and the plaintext ones.
func (f *namedFx) sealedTo(p *fakePeer, activityURI string) (map[string]opened, []map[string]json.RawMessage) {
	f.t.Helper()
	sealed := map[string]opened{}
	var plain []map[string]json.RawMessage
	for _, raw := range envelopes(p, activityURI) {
		if _, ok := raw["encryption"]; !ok {
			plain = append(plain, raw)
			continue
		}
		b, _ := json.Marshal(raw)
		env, err := federation.Unmarshal(b)
		if err != nil || env.Encryption == nil {
			f.t.Fatalf("a sealed envelope does not parse: %v", err)
		}
		actor := strings.TrimSuffix(env.Encryption.RecipientKeyID, "#encryption-key")
		f.mu.Lock()
		priv := f.priv[actor]
		f.mu.Unlock()
		pt, err := federation.DecryptActivityPayload(env.Encryption.Ciphertext, env.Encryption.Nonce, priv, f.senderPub)
		if err != nil {
			f.t.Fatalf("the envelope sealed to %s does not open with its key: %v", actor, err)
		}
		o := opened{recipientKey: env.Encryption.RecipientKeyID, ciphertext: string(env.Encryption.Ciphertext), members: map[string]json.RawMessage{}}
		if err := json.Unmarshal(pt, &o.members); err != nil {
			f.t.Fatal(err)
		}
		if _, dup := sealed[actor]; dup {
			f.t.Fatalf("%s received %s twice", actor, activityURI)
		}
		sealed[actor] = o
		if typ := str(raw, "type"); (typ != "Create" && typ != "Update" && typ != "Delete") || str(raw, "object") == "" || str(raw, "id") != activityURI {
			f.t.Fatalf("the sealed envelope's clear members: %v", raw)
		}
		for _, k := range []string{federation.MemberAudience, federation.MemberContent, federation.MemberInReplyTo} {
			if _, ok := raw[k]; ok {
				f.t.Fatalf("a sealed envelope carries %s in clear", k)
			}
		}
	}
	return sealed, plain
}

// deliverAll delivers until nothing queued is left to p for activity or n
// rounds passed, making waiting rows due between rounds.
func (f *namedFx) deliverAll(n int) {
	for i := 0; i < n; i++ {
		f.due()
		f.deliver()
	}
}

// One comment and one reply on a post with two named comment shares of one
// peer (alice, bob), a named view share of that peer (carol) and a
// peer-wide comment share: the peer-wide delivery is unchanged (one row to
// the peer as a whole, in clear, under the first peer-wide share), and each
// named share gets its own row to exactly its own user under its own route,
// sealed to that user (its own key opens it, nobody else's) carrying that
// share's aa:Share id, the same id and content, the row's tier left public.
// The view share gets nothing. The reply carries its parent's Create id
// under each grant.
func TestNamedComment_EachNamedShareItsOwnSealedRoute(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	wide := f.grant(f.ref, f.name, post, p, "comment")
	alice, bob, carol := f.user(p, "alice"), f.user(p, "bob"), f.user(p, "carol")
	ga := f.namedGrant(post, p, alice, "comment")
	gb := f.namedGrant(post, p, bob, "remix")
	f.namedGrant(post, p, carol, "view")
	f.deliverAll(2)

	c := f.comment(f.ref, f.name, post, nil, "Named hello.")
	rows := f.wantRecipients("the comment", c.activity, p, "", alice, bob)
	if *rows[""].share != wide.id || *rows[alice].share != ga.id || *rows[bob].share != gb.id {
		t.Fatalf("the rows' shares: %+v", rows)
	}
	f.deliverAll(2)
	rows = f.rows(c.activity, p)
	for to, r := range rows {
		if r.status != "sent" || r.sensitivity != "public" || r.encrypted != (to != "") {
			t.Fatalf("the row to %q: %+v", to, r)
		}
	}
	sealed, plain := f.sealedTo(p, c.uri)
	if len(plain) != 1 || str(plain[0], federation.MemberAudience) != wide.activityURI || str(plain[0], federation.MemberContent) != "Named hello." {
		t.Fatalf("the peer-wide delivery: %v", plain)
	}
	if len(sealed) != 2 || sealed[alice].ciphertext == sealed[bob].ciphertext {
		t.Fatalf("the sealed deliveries: %d", len(sealed))
	}
	for actor, aud := range map[string]string{alice: ga.activityURI, bob: gb.activityURI} {
		m := sealed[actor].members
		if str(m, federation.MemberAudience) != aud || str(m, federation.MemberContent) != "Named hello." {
			t.Fatalf("sealed to %s: audience %q content %q", actor, str(m, federation.MemberAudience), str(m, federation.MemberContent))
		}
	}

	r := f.comment(f.ref, f.name, post, &c, "Named reply.")
	f.wantRecipients("the reply", r.activity, p, "", alice, bob)
	f.deliverAll(3)
	sealed, plain = f.sealedTo(p, r.uri)
	if len(plain) != 1 || str(plain[0], federation.MemberInReplyTo) != c.uri || len(sealed) != 2 {
		t.Fatalf("the reply: %d plain, %d sealed", len(plain), len(sealed))
	}
	for actor, aud := range map[string]string{alice: ga.activityURI, bob: gb.activityURI} {
		m := sealed[actor].members
		if str(m, federation.MemberAudience) != aud || str(m, federation.MemberInReplyTo) != c.uri {
			t.Fatalf("the reply sealed to %s: %v", actor, m)
		}
	}
}

// A named reply waits for its parent's delivery under exactly its own
// grant and user: bob's reply waits while bob's parent row is queued, even
// though alice's (another grant of the same peer) and the peer-wide row
// were sent, and goes once bob's parent is sent. A reply whose parent was
// never routed under a grant (the grant came later) is not addressed under
// it. A named comment waits for its own grant's aa:Share to its user, not
// another grant's.
func TestNamedComment_PrerequisitesAreTheExactGrantsOwn(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	f.grant(f.ref, f.name, post, p, "comment")
	alice, bob := f.user(p, "alice"), f.user(p, "bob")
	f.namedGrant(post, p, alice, "comment")
	f.namedGrant(post, p, bob, "comment")
	f.deliverAll(2)

	c := f.comment(f.ref, f.name, post, nil, "Parent.")
	hold := f.rows(c.activity, p)[bob]
	f.exec(`UPDATE federation_outbox SET next_attempt_at = now() + interval '1 hour' WHERE id = $1`, hold.id)
	f.deliver()
	f.deliver()
	if got := f.rows(c.activity, p); got[alice].status != "sent" || got[""].status != "sent" || got[bob].status != "queued" {
		t.Fatalf("the parent: %+v", got)
	}
	r := f.comment(f.ref, f.name, post, &c, "Reply.")
	f.wantRecipients("the reply", r.activity, p, "", alice, bob)
	f.deliver()
	got := f.rows(r.activity, p)
	if got[alice].status != "sent" || got[""].status != "sent" {
		t.Fatalf("the reply to alice and the peer: %+v", got)
	}
	if got[bob].status != "queued" || !strings.Contains(got[bob].lastErr, "the reply's parent under this named grant is not yet delivered") {
		t.Fatalf("bob's reply while bob's parent is queued: %+v", got[bob])
	}
	if sealed, _ := f.sealedTo(p, r.uri); len(sealed) != 1 {
		t.Fatalf("the peer received %d sealed replies while bob's parent was queued", len(sealed))
	}
	f.deliverAll(3)
	if got := f.rows(r.activity, p); got[bob].status != "sent" {
		t.Fatalf("bob's reply after bob's parent: %+v", got[bob])
	}

	// A grant made after the parent: the reply is not routed under it.
	dave := f.user(p, "dave")
	f.namedGrant(post, p, dave, "comment")
	f.deliverAll(2)
	r2 := f.comment(f.ref, f.name, post, &c, "Reply again.")
	f.wantRecipients("a reply under a grant newer than its parent", r2.activity, p, "", alice, bob)

	// A named comment waits for its own grant's aa:Share to its user.
	eve := f.user(p, "eve")
	ge := f.namedGrant(post, p, eve, "comment")
	f.exec(`UPDATE federation_outbox SET next_attempt_at = now() + interval '1 hour' WHERE activity_id = $1`, ge.activity)
	c2 := f.comment(f.ref, f.name, post, nil, "Before eve's share.")
	f.deliver()
	got = f.rows(c2.activity, p)
	if got[eve].status != "queued" || !strings.Contains(got[eve].lastErr, "the named grant's aa:Share is not yet delivered") {
		t.Fatalf("eve's comment before eve's aa:Share: %+v", got[eve])
	}
	if got[alice].status != "sent" || got[dave].status != "sent" {
		t.Fatalf("the other named rows: %+v", got)
	}
	f.deliverAll(3)
	if got := f.rows(c2.activity, p); got[eve].status != "sent" {
		t.Fatalf("eve's comment after eve's aa:Share: %+v", got[eve])
	}
}

// A named comment is sealed to its user or not sent, whatever the post's
// tier (public here): a peer without e2e, a user whose key the worker
// cannot read, or an author with no key of their own (the seal fails), and
// the row is refused for good with nothing POSTed for it, its tier still
// public. The peer-wide delivery of the same comment is unchanged and goes
// in clear. Both the single (one row to the peer) and the batch (several)
// paths are covered.
func TestNamedComment_NeverInPlaintext(t *testing.T) {
	f := newNamedFx(t)
	post := f.post(f.ref, true)

	// No e2e: a single row, refused.
	plain := f.peer(bothProfiles)
	fred := plain.url + "/users/fred"
	f.namedGrant(post, plain, fred, "comment")
	f.deliverAll(2)
	c := f.comment(f.ref, f.name, post, nil, "Not to fred in clear.")
	f.deliverAll(2)
	if r := f.rows(c.activity, plain)[fred]; r.status != "refused" || r.refused != string(outbox.RefuseReasonEncryptionRequiredButUnavailable) || r.sensitivity != "public" {
		t.Fatalf("a named row to a peer without e2e: %+v", r)
	}
	if n := len(envelopes(plain, c.uri)); n != 0 {
		t.Fatalf("the peer without e2e received the named comment %d times", n)
	}

	// e2e, one user's key unreadable, in a batch with the peer-wide row and
	// another user's row.
	p := f.e2ePeer(bothProfiles)
	f.grant(f.ref, f.name, post, p, "comment")
	alice, bob := f.user(p, "alice"), f.user(p, "bob")
	f.namedGrant(post, p, alice, "comment")
	f.namedGrant(post, p, bob, "comment")
	f.deliverAll(2)
	f.dropKey(bob)
	c2 := f.comment(f.ref, f.name, post, nil, "Not to bob in clear.")
	f.deliverAll(2)
	rows := f.rows(c2.activity, p)
	if rows[bob].status != "refused" || rows[alice].status != "sent" || rows[""].status != "sent" || rows[""].encrypted {
		t.Fatalf("bob's key unreadable: %+v", rows)
	}
	sealed, clear := f.sealedTo(p, c2.uri)
	if len(sealed) != 1 || sealed[alice].members == nil || len(clear) != 1 {
		t.Fatalf("bob's key unreadable: %d sealed, %d clear", len(sealed), len(clear))
	}

	// An author with no key: the seal fails, the named row is refused.
	other, otherName := f.retrFx.user("retr-nokey")
	c3 := f.comment(other, otherName, post, nil, "No key to seal with.")
	f.deliverAll(2)
	rows = f.rows(c3.activity, p)
	if rows[alice].status != "refused" || rows[""].status != "sent" {
		t.Fatalf("an author with no key: %+v", rows)
	}
	if sealed, clear := f.sealedTo(p, c3.uri); len(sealed) != 0 || len(clear) != 1 {
		t.Fatalf("an author with no key: %d sealed, %d clear", len(sealed), len(clear))
	}
}

// At send a named row is checked again against its own share and user:
// scope downgraded to view, revoked, the peer's profile gone, the share
// made to name another user, or the comment deleted before it was sent:
// refused for good, nothing POSTed.
func TestNamedComment_RecheckedAtSend(t *testing.T) {
	f := newNamedFx(t)
	for _, k := range []struct {
		what   string
		change func(g share, p *fakePeer, c localComment)
	}{
		{"scope downgraded to view", func(g share, _ *fakePeer, _ localComment) {
			f.exec(`UPDATE federation_shares SET scope = 'view' WHERE id = $1`, g.id)
		}},
		{"revoked", func(g share, _ *fakePeer, _ localComment) {
			f.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, g.id)
		}},
		{"the profile is gone", func(_ share, p *fakePeer, _ localComment) {
			f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, p.id, `["`+federation.ProfileShareLifecycle1+`"]`)
		}},
		{"the share names another user", func(g share, p *fakePeer, _ localComment) {
			f.exec(`UPDATE federation_shares SET target_user_url = $2 WHERE id = $1`, g.id, p.url+"/users/mallory")
		}},
		{"the comment was deleted", func(_ share, _ *fakePeer, c localComment) {
			f.exec(`UPDATE comments SET deleted_at = now() WHERE id = $1`, c.id)
		}},
	} {
		p := f.e2ePeer(bothProfiles)
		post := f.post(f.ref, true)
		alice := f.user(p, "alice")
		g := f.namedGrant(post, p, alice, "comment")
		f.deliverAll(2)
		c := f.comment(f.ref, f.name, post, nil, "Checked again: "+k.what)
		f.wantRecipients(k.what, c.activity, p, alice)
		k.change(g, p, c)
		f.deliverAll(2)
		if r := f.rows(c.activity, p)[alice]; r.status == "sent" || r.status == "queued" {
			t.Fatalf("%s: the named row is %+v", k.what, r)
		}
		if n := len(envelopes(p, c.uri)); n != 0 {
			t.Fatalf("%s: the peer received the comment %d times", k.what, n)
		}
	}
}

// Not addressed under a named share: a named view share, a peer without
// conversation-1 (audited as for a peer-wide share), or a share naming a
// user of another origin. (A named route's edit and retraction:
// conversation_named_comment_followup_test.go.)
func TestNamedComment_NotAddressed(t *testing.T) {
	f := newNamedFx(t)
	post := f.post(f.ref, true)
	p := f.e2ePeer(bothProfiles)
	q := f.e2ePeer([]string{federation.ProfileShareLifecycle1})
	view, other, noProfile := f.user(p, "view"), "https://elsewhere.example/users/zed", f.user(q, "qq")
	f.namedGrant(post, p, view, "view")
	f.namedGrant(post, p, other, "comment")
	f.namedGrant(post, q, noProfile, "comment")
	f.deliverAll(2)
	c := f.comment(f.ref, f.name, post, nil, "To no named user.")
	if n := f.outboxRows(c.activity); n != 0 {
		t.Fatalf("addressed to %d rows: %v %v", n, keys(f.rows(c.activity, p)), keys(f.rows(c.activity, q)))
	}
	for _, typ := range []string{"Update", "Delete"} {
		if n := f.outboxRows(f.followUp(typ, c)); n != 0 {
			t.Fatalf("a %s of a comment addressed to no named user: %d rows", typ, n)
		}
	}
}

// followUp records the author's edit (Update) or deletion (Delete) of c,
// as the comment handler does, and dispatches it.
func (f *namedFx) followUp(typ string, c localComment) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var post uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT target_id FROM comments WHERE id = $1`, c.id).Scan(&post); err != nil {
		f.t.Fatal(err)
	}
	actor := emit.ActorContext{UserRef: f.ref, Username: f.name, BaseURL: dispatcherTestBase}
	var em emit.Emission
	if typ == "Update" {
		if _, err := tx.Exec(ctx, `UPDATE comments SET body = 'Edited.', edited_at = now() WHERE id = $1`, c.id); err != nil {
			f.t.Fatal(err)
		}
		em = emit.UpdateComment(actor, c.id.String(), post.String(), c.uri, []string{f.actor}, "Edited.", time.Now())
	} else {
		em = emit.DeleteComment(actor, c.id.String(), post.String(), c.uri, []string{f.actor})
	}
	rec, err := f.w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.drain()
	return rec.ID
}
