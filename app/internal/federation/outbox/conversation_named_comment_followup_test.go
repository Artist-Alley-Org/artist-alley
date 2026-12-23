// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8: the sender of a named comment's edit (Update) and
// retraction (Delete), through the production dispatcher, resolver, member
// source and delivery worker against fake peers (namedFx, as boot wires the
// worker's per-recipient encryption hooks). Each follow-up goes under each
// named route its Create was sent under, to exactly the user that Create's
// row was addressed to, sealed to that user or not sent. Skips without
// AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

// uriOf is activity's id.
func (f *namedFx) uriOf(activity uuid.UUID) string {
	f.t.Helper()
	var uri string
	if err := f.pool.QueryRow(context.Background(), `SELECT activity_uri FROM activities WHERE id = $1`, activity).Scan(&uri); err != nil {
		f.t.Fatal(err)
	}
	return uri
}

// rowsUnder is the number of activity's rows to p addressed to recipient
// under share.
func (f *namedFx) rowsUnder(activity uuid.UUID, p *fakePeer, recipient string, share uuid.UUID) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_outbox
		 WHERE activity_id = $1 AND peer_id = $2 AND target_user_url = $3 AND conversation_share_id = $4`,
		activity, p.id, recipient, share).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// An edit and a retraction of a comment sent peer-wide and under two named
// shares of one peer (alice, bob; a named view share for carol gets
// nothing): one row per route, the peer-wide one in clear to the peer as a
// whole, each named one to exactly its own user under its own share,
// sealed to that user (only that user's key opens it) with its own share's
// aa:Share id, the same id, object and content; nothing of the content or
// the audience in clear. The rows' tier stays public.
func TestNamedFollowUp_EachNamedRouteItsOwnSealedEditAndRetraction(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	wide := f.grant(f.ref, f.name, post, p, "comment")
	alice, bob, carol := f.user(p, "alice"), f.user(p, "bob"), f.user(p, "carol")
	ga := f.namedGrant(post, p, alice, "comment")
	gb := f.namedGrant(post, p, bob, "remix")
	f.namedGrant(post, p, carol, "view")
	f.deliverAll(2)
	c := f.comment(f.ref, f.name, post, nil, "Before the edit.")
	f.deliverAll(2)

	for _, typ := range []string{"Update", "Delete"} {
		id := f.followUp(typ, c)
		uri := f.uriOf(id)
		rows := f.wantRecipients(typ, id, p, "", alice, bob)
		if *rows[""].share != wide.id || *rows[alice].share != ga.id || *rows[bob].share != gb.id {
			t.Fatalf("%s: the rows' shares: %+v", typ, rows)
		}
		f.deliverAll(2)
		for to, r := range f.rows(id, p) {
			if r.status != "sent" || r.sensitivity != "public" || r.encrypted != (to != "") {
				t.Fatalf("%s: the row to %q: %+v", typ, to, r)
			}
		}
		sealed, plain := f.sealedTo(p, uri)
		if len(plain) != 1 || str(plain[0], federation.MemberAudience) != wide.activityURI || str(plain[0], "object") != c.uri {
			t.Fatalf("%s: the peer-wide delivery: %v", typ, plain)
		}
		if len(sealed) != 2 || sealed[alice].ciphertext == sealed[bob].ciphertext {
			t.Fatalf("%s: %d sealed deliveries", typ, len(sealed))
		}
		for actor, aud := range map[string]string{alice: ga.activityURI, bob: gb.activityURI} {
			m := sealed[actor].members
			if str(m, federation.MemberAudience) != aud || str(m, federation.MemberObjectType) != "Note" {
				t.Fatalf("%s sealed to %s: %v", typ, actor, m)
			}
			if typ == "Update" && str(m, federation.MemberContent) != "Edited." {
				t.Fatalf("the edit sealed to %s: content %q", actor, str(m, federation.MemberContent))
			}
		}
		for _, raw := range envelopes(p, uri) {
			if _, sealedOne := raw["encryption"]; sealedOne && str(raw, "object") != c.uri {
				t.Fatalf("%s: a sealed envelope's clear object %q", typ, str(raw, "object"))
			}
		}
	}
}

// Each route waits for the Create's own row under that route: bob's edit
// waits while bob's Create row is queued although alice's and the
// peer-wide rows were sent, and goes once bob's Create is sent; the
// peer-wide edit waits while the peer-wide Create row is queued although
// both named rows were sent. No route's row stands in for another's.
func TestNamedFollowUp_EachRouteWaitsForItsOwnCreate(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	f.grant(f.ref, f.name, post, p, "comment")
	alice, bob := f.user(p, "alice"), f.user(p, "bob")
	f.namedGrant(post, p, alice, "comment")
	f.namedGrant(post, p, bob, "comment")
	f.deliverAll(2)

	for _, hold := range []string{bob, ""} {
		c := f.comment(f.ref, f.name, post, nil, "Held for "+hold)
		f.exec(`UPDATE federation_outbox SET next_attempt_at = now() + interval '1 hour' WHERE id = $1`, f.rows(c.activity, p)[hold].id)
		f.deliver()
		e := f.followUp("Update", c)
		f.deliver()
		got := f.rows(e, p)
		want := "the comment's Create under this named grant is not yet delivered"
		if hold == "" {
			want = "the comment's Create under this grant is not yet delivered"
		}
		if got[hold].status != "queued" || !strings.Contains(got[hold].lastErr, want) {
			t.Fatalf("the edit to %q while its Create row is queued: %+v", hold, got[hold])
		}
		for to, r := range got {
			if to != hold && r.status != "sent" {
				t.Fatalf("the edit to %q while %q's Create is held: %+v", to, hold, r)
			}
		}
		f.deliverAll(3)
		if got := f.rows(e, p); got[hold].status != "sent" {
			t.Fatalf("the edit to %q after its Create: %+v", hold, got[hold])
		}
	}
}

// After alice's grant ends (revoked, expired) or is downgraded to view: an
// edit is not routed to alice at all, and one queued before is refused at
// send with nothing POSTed; a retraction still goes under alice's recorded
// route to alice, sealed. Bob's and the peer-wide routes are unaffected.
func TestNamedFollowUp_AfterTheGrantEnds(t *testing.T) {
	f := newNamedFx(t)
	for _, k := range []struct{ what, sql string }{
		{"revoked", `UPDATE federation_shares SET revoked_at = now() WHERE id = $1`},
		{"expired", `UPDATE federation_shares SET expires_at = now() - interval '1 second' WHERE id = $1`},
		{"downgraded to view", `UPDATE federation_shares SET scope = 'view' WHERE id = $1`},
	} {
		p := f.e2ePeer(bothProfiles)
		post := f.post(f.ref, true)
		f.grant(f.ref, f.name, post, p, "comment")
		alice, bob := f.user(p, "alice"), f.user(p, "bob")
		ga := f.namedGrant(post, p, alice, "comment")
		f.namedGrant(post, p, bob, "comment")
		f.deliverAll(2)
		c := f.comment(f.ref, f.name, post, nil, "Ends: "+k.what)
		f.deliverAll(2)

		queued := f.followUp("Update", c)
		f.wantRecipients(k.what+": the edit before", queued, p, "", alice, bob)
		f.exec(k.sql, ga.id)
		f.deliverAll(2)
		if r := f.rows(queued, p)[alice]; r.status == "sent" || r.status == "queued" {
			t.Fatalf("%s: the edit queued before, to alice: %+v", k.what, r)
		}
		if sealed, _ := f.sealedTo(p, f.uriOf(queued)); sealed[alice].members != nil {
			t.Fatalf("%s: alice received the edit", k.what)
		}
		after := f.followUp("Update", c)
		f.wantRecipients(k.what+": the edit after", after, p, "", bob)

		d := f.followUp("Delete", c)
		rows := f.wantRecipients(k.what+": the retraction", d, p, "", alice, bob)
		if *rows[alice].share != ga.id {
			t.Fatalf("%s: the retraction to alice under %v, want %v", k.what, *rows[alice].share, ga.id)
		}
		f.deliverAll(2)
		sealed, _ := f.sealedTo(p, f.uriOf(d))
		if f.rows(d, p)[alice].status != "sent" || str(sealed[alice].members, federation.MemberAudience) != ga.activityURI {
			t.Fatalf("%s: the retraction to alice: %+v %v", k.what, f.rows(d, p)[alice], sealed[alice].members)
		}
	}
}

// Never another user or another grant: after alice's grant is revoked and
// replaced by a new grant for her of the same post, an edit goes nowhere and
// a retraction goes under her original grant only (one row, none under the
// replacement). A share made to name mallory after the Create goes to
// neither alice nor mallory, and a row queued before is refused at send
// with nothing POSTed.
func TestNamedFollowUp_OnlyTheCreatesOwnUserAndGrant(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	alice := f.user(p, "alice")
	ga := f.namedGrant(post, p, alice, "comment")
	f.deliverAll(2)
	c := f.comment(f.ref, f.name, post, nil, "Alice's.")
	f.deliverAll(2)
	f.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, ga.id)
	ga2 := f.namedGrant(post, p, alice, "comment")
	f.deliverAll(2)
	if id := f.followUp("Update", c); f.outboxRows(id) != 0 {
		t.Fatalf("an edit after alice's grant was replaced: %d rows", f.outboxRows(id))
	}
	d := f.followUp("Delete", c)
	if f.outboxRows(d) != 1 || f.rowsUnder(d, p, alice, ga.id) != 1 || f.rowsUnder(d, p, alice, ga2.id) != 0 {
		t.Fatalf("a retraction after alice's grant was replaced: %d rows", f.outboxRows(d))
	}
	f.deliverAll(2)
	if sealed, _ := f.sealedTo(p, f.uriOf(d)); str(sealed[alice].members, federation.MemberAudience) != ga.activityURI {
		t.Fatalf("the retraction's audience: %v", sealed[alice].members)
	}

	post2 := f.post(f.ref, true)
	gm := f.namedGrant(post2, p, alice, "comment")
	f.deliverAll(2)
	c2 := f.comment(f.ref, f.name, post2, nil, "Alice's again.")
	f.deliverAll(2)
	queued := f.followUp("Delete", c2)
	mallory := p.url + "/users/mallory"
	f.exec(`UPDATE federation_shares SET target_user_url = $2 WHERE id = $1`, gm.id, mallory)
	f.deliverAll(2)
	if r := f.rows(queued, p)[alice]; r.status == "sent" || r.status == "queued" {
		t.Fatalf("a retraction queued before the share named mallory: %+v", r)
	}
	if n := len(envelopes(p, f.uriOf(queued))); n != 0 {
		t.Fatalf("the peer received the retraction %d times", n)
	}
	for _, typ := range []string{"Update", "Delete"} {
		id := f.followUp(typ, c2)
		if n := f.outboxRows(id); n != 0 {
			t.Fatalf("%s after the share named mallory: %d rows %v", typ, n, keys(f.rows(id, p)))
		}
	}
}

// A named edit or retraction is sealed to its user or not sent: on a peer
// without e2e (a single row) and for a user whose key the worker cannot
// read (in a batch with the peer-wide row and another user's row), the row
// is refused for good with nothing POSTed for it, its tier still public;
// the other routes are unchanged.
func TestNamedFollowUp_NeverInPlaintext(t *testing.T) {
	f := newNamedFx(t)
	post := f.post(f.ref, true)

	// The Create went sealed while the peer supported e2e; then it no
	// longer does.
	plain := f.e2ePeer(bothProfiles)
	fred := f.user(plain, "fred")
	f.namedGrant(post, plain, fred, "comment")
	f.deliverAll(2)
	c := f.comment(f.ref, f.name, post, nil, "Fred's.")
	f.deliverAll(2)
	if r := f.rows(c.activity, plain)[fred]; r.status != "sent" {
		t.Fatalf("fred's Create: %+v", r)
	}
	f.mu.Lock()
	f.e2e[plain.id] = false
	f.mu.Unlock()
	for _, typ := range []string{"Update", "Delete"} {
		id := f.followUp(typ, c)
		f.wantRecipients(typ+" to fred", id, plain, fred)
		f.deliverAll(2)
		if r := f.rows(id, plain)[fred]; r.status != "refused" || r.refused != string(outbox.RefuseReasonEncryptionRequiredButUnavailable) || r.sensitivity != "public" {
			t.Fatalf("a named %s to a peer without e2e: %+v", typ, r)
		}
		if n := len(envelopes(plain, f.uriOf(id))); n != 0 {
			t.Fatalf("the peer without e2e received the named %s %d times", typ, n)
		}
	}

	p := f.e2ePeer(bothProfiles)
	f.grant(f.ref, f.name, post, p, "comment")
	alice, bob := f.user(p, "alice"), f.user(p, "bob")
	f.namedGrant(post, p, alice, "comment")
	f.namedGrant(post, p, bob, "comment")
	f.deliverAll(2)
	c2 := f.comment(f.ref, f.name, post, nil, "Before bob's key goes.")
	f.deliverAll(2)
	f.dropKey(bob)
	for _, typ := range []string{"Update", "Delete"} {
		id := f.followUp(typ, c2)
		f.deliverAll(2)
		rows := f.rows(id, p)
		if rows[bob].status != "refused" || rows[bob].refused != string(outbox.RefuseReasonEncryptionRequiredButUnavailable) ||
			rows[alice].status != "sent" || rows[""].status != "sent" || rows[""].encrypted {
			t.Fatalf("a named %s with bob's key unreadable: %+v", typ, rows)
		}
		sealed, clear := f.sealedTo(p, f.uriOf(id))
		if len(sealed) != 1 || sealed[alice].members == nil || len(clear) != 1 {
			t.Fatalf("a named %s with bob's key unreadable: %d sealed, %d clear", typ, len(sealed), len(clear))
		}
	}
}

// wideRow is activity's row to p as a whole under share.
func (f *namedFx) wideRow(activity uuid.UUID, p *fakePeer, share uuid.UUID) row {
	f.t.Helper()
	var x row
	if err := f.pool.QueryRow(context.Background(), `SELECT id, status, COALESCE(last_error, ''), COALESCE(refused_reason, ''),
		       COALESCE(sensitivity, ''), was_encrypted, conversation_share_id
		  FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2 AND target_user_url IS NULL AND conversation_share_id = $3`,
		activity, p.id, share).Scan(&x.id, &x.status, &x.lastErr, &x.refused, &x.sensitivity, &x.encrypted, &x.share); err != nil {
		f.t.Fatalf("%s's row to the peer under %s: %v", activity, share, err)
	}
	return x
}

// addWideRoute queues activity to p as a whole once more, under the
// peer-wide share g, with its route linked to that row (00124 allows one
// row per share), held until made due. It returns the row.
func (f *namedFx) addWideRoute(activity uuid.UUID, p *fakePeer, g share) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_outbox (activity_id, peer_id, status, next_attempt_at, sensitivity, conversation_share_id)
		 VALUES ($1, $2, 'queued', now() + interval '1 hour', 'public', $3) RETURNING id`, activity, p.id, g.id).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO federation_conversation_deliveries (activity_id, peer_id, share_id, audience_activity_uri, outbox_id)
		 VALUES ($1, $2, $3, $4, $5)`, activity, p.id, g.id, g.activityURI, id)
	return id
}

// One comment routed to one peer under two peer-wide grants (the first
// the resolver chose, and a second route 00124 allows): the edit or
// retraction is queued once per grant, and each waits for the Create's row
// under its own grant. With the first sent and the second held, the first
// follow-up goes and the second waits, although both are addressed to the
// peer as a whole; once the second Create is sent, the second follow-up
// goes, each in clear with its own grant's aa:audience.
func TestPeerWideFollowUp_EachGrantWaitsForItsOwnCreate(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	w1 := f.grant(f.ref, f.name, post, p, "comment")
	other, otherName := f.retrFx.user("retr-wide2")
	w2 := f.grant(other, otherName, post, p, "comment")
	f.deliverAll(2)
	for _, typ := range []string{"Update", "Delete"} {
		c := f.comment(f.ref, f.name, post, nil, "Under two grants: "+typ)
		f.wideRow(c.activity, p, w1.id)
		second := f.addWideRoute(c.activity, p, w2)
		f.deliver()
		if a, b := f.wideRow(c.activity, p, w1.id), f.wideRow(c.activity, p, w2.id); a.status != "sent" || b.status != "queued" {
			t.Fatalf("%s: the two Create rows: %+v %+v", typ, a, b)
		}
		id := f.followUp(typ, c)
		if n := f.outboxRows(id); n != 2 {
			t.Fatalf("%s: %d rows; want one per grant", typ, n)
		}
		f.deliver()
		r1, r2 := f.wideRow(id, p, w1.id), f.wideRow(id, p, w2.id)
		if r1.status != "sent" || r2.status != "queued" || !strings.Contains(r2.lastErr, "the comment's Create under this grant is not yet delivered") {
			t.Fatalf("%s while the second grant's Create is queued: %+v %+v", typ, r1, r2)
		}
		f.exec(`UPDATE federation_outbox SET next_attempt_at = now() WHERE id = $1`, second)
		f.deliverAll(3)
		if r := f.wideRow(c.activity, p, w2.id); r.status != "sent" {
			t.Fatalf("%s: the second grant's Create: %+v", typ, r)
		}
		if r := f.wideRow(id, p, w2.id); r.status != "sent" {
			t.Fatalf("%s after the second grant's Create: %+v", typ, r)
		}
		got := map[string]int{}
		for _, env := range envelopes(p, f.uriOf(id)) {
			if _, sealed := env["encryption"]; sealed {
				t.Fatalf("%s: a peer-wide follow-up was sealed", typ)
			}
			got[str(env, federation.MemberAudience)]++
		}
		if len(got) != 2 || got[w1.activityURI] != 1 || got[w2.activityURI] != 1 {
			t.Fatalf("%s: the follow-ups' audiences: %v", typ, got)
		}
	}
}

// A route queued before 00124 and never linked (the Create's row names no
// share and no route names the row): the edit waits for that one unlinked
// row to the peer as a whole and goes once it is sent. With a second
// unlinked route of the same Create to the peer, the unlinked row cannot be
// told to be either grant's: both grants' retractions are refused, and
// nothing is sent.
func TestPeerWideFollowUp_UnlinkedLegacyRoute(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	w1 := f.grant(f.ref, f.name, post, p, "comment")
	other, otherName := f.retrFx.user("retr-legacy2")
	w2 := f.grant(other, otherName, post, p, "comment")
	f.deliverAll(2)
	c := f.comment(f.ref, f.name, post, nil, "Queued before 00124.")
	f.exec(`UPDATE federation_conversation_deliveries SET outbox_id = NULL WHERE activity_id = $1`, c.activity)
	f.exec(`UPDATE federation_outbox SET conversation_share_id = NULL, next_attempt_at = now() + interval '1 hour'
		 WHERE activity_id = $1 AND peer_id = $2`, c.activity, p.id)

	e := f.followUp("Update", c)
	f.deliver()
	if r := f.wideRow(e, p, w1.id); r.status != "queued" || !strings.Contains(r.lastErr, "the comment's Create under this grant is not yet delivered") {
		t.Fatalf("the edit while the unlinked Create is queued: %+v", r)
	}
	f.deliverAll(3)
	if r := f.wideRow(e, p, w1.id); r.status != "sent" {
		t.Fatalf("the edit after the unlinked Create: %+v", r)
	}
	if envs := envelopes(p, f.uriOf(e)); len(envs) != 1 || str(envs[0], federation.MemberAudience) != w1.activityURI {
		t.Fatalf("the edit on the wire: %v", envs)
	}

	f.exec(`INSERT INTO federation_conversation_deliveries (activity_id, peer_id, share_id, audience_activity_uri)
		 VALUES ($1, $2, $3, $4)`, c.activity, p.id, w2.id, w2.activityURI)
	d := f.followUp("Delete", c)
	if n := f.outboxRows(d); n != 2 {
		t.Fatalf("the retraction with two unlinked routes: %d rows", n)
	}
	f.deliverAll(3)
	for _, g := range []share{w1, w2} {
		if r := f.wideRow(d, p, g.id); r.status == "sent" || r.status == "queued" || !strings.Contains(r.lastErr, "several unlinked routes") {
			t.Fatalf("the retraction under %s with two unlinked routes: %+v", g.id, r)
		}
	}
	if n := len(envelopes(p, f.uriOf(d))); n != 0 {
		t.Fatalf("the peer received the ambiguous retraction %d times", n)
	}
}
