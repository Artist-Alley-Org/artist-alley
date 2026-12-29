// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 first slice of the proposed profile conversation-1 (spec v1 §16.8,
// ADR 0108), on two production servers.
//
// TestTwoStack_ConversationFirstSlice: A's author uploads an image,
// creates an asset and a public, published post through A's real API,
// and grants it to B peer-wide at comment scope through A's admin share
// API. A comment and a reply are made through A's real comment API. A's
// outbox sends the bootstrap aa:Share with aa:post, then the comment and
// the reply with aa:audience, each only after the one it depends on was
// stored by B. B's dispatch is reordered so the comment and the reply are
// tried before the grant is applied: they wait durably, without counting
// an attempt, and apply once it is. B's signed-in user reads the post and
// the conversation through B's received-post API (no-store; an anonymous
// caller gets 401). A second, ordinary (non-admin) user of B, with an API
// token of their own, reads the same post and conversation under the same
// peer-wide grant, byte for byte. A replayed comment or bootstrap aa:Share
// changes nothing, a replay with other content is refused, a revoke hides
// everything, and a view-scope regrant (a successor at a lower scope)
// shows the post again without the conversation. While the post is
// hidden, a grant of the same post to one named user of B does not show
// it to another user of B: their answer is the same generic 404 as for an
// id that does not exist, with no part of the post in it.
//
// TestTwoStack_ConversationReplyWaitsForParent: B's inbox front holds a
// parent comment's delivery after answering A, so A sends the reply first.
// B admits the reply and it waits for its parent in its database, with no
// attempt counted; the parent's late arrival applies both, both with B's
// workers running and across a real restart (a fresh server on the same
// database, storage and URL). A reply whose parent never
// arrives is refused once its wait has passed 24 hours from receipt, and a
// reply waiting when its grant is revoked is refused at once.
//
// TestTwoStack_ConversationQuietWithoutProfile: a pairing that did not
// negotiate conversation-1 (a peer that does not advertise it, standing
// for builds before #1608's review candidate) sends the same share with
// no aa:post, queues the same comment to nobody, and B holds no received
// post. Test-only, labelled where installed: the CONTROLLED FIXTURE that
// suppresses the token for that handshake.
//
// Both instances advertise the reference capability set as it is, so the
// normal handshake negotiates conversation-1 and share-lifecycle-1; no
// test-only advertisement is installed.
package twostack_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

// conversationPNG is a small opaque PNG with random pixels, so two uploads
// never deduplicate.
func conversationPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	noise := make([]byte, 8*8*3)
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		img.Set(i%8, i/8, color.RGBA{noise[3*i], noise[3*i+1], noise[3*i+2], 0xff})
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// publicPostOnA uploads an image, creates its asset and a public,
// published post holding it, all through A's real API as A's admin.
func publicPostOnA(t *testing.T, c *cluster) uuid.UUID {
	t.Helper()
	body := conversationPNG(t)
	req, _ := http.NewRequest(http.MethodPost, c.a.url+"/api/v1/storage/objects", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.a.token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Content-Type", "image/png")
	req.Header.Set("X-Original-Filename", "harbour.png")
	resp, err := (&http.Client{Transport: c.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var up struct {
		Hash    string `json:"hash"`
		Receipt string `json:"upload_receipt"`
	}
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &up) != nil || up.Receipt == "" {
		t.Fatalf("upload: %d %s", resp.StatusCode, raw)
	}
	var asset struct {
		ID uuid.UUID `json:"id"`
	}
	if st := c.api(c.a, http.MethodPost, "/assets", map[string]any{"title": "Harbour", "asset_type": 1,
		"file_hash": up.Hash, "upload_receipt": up.Receipt, "file_extension": "png"}, &asset); st != http.StatusCreated {
		t.Fatalf("create asset: %d", st)
	}
	var post struct {
		ID uuid.UUID `json:"id"`
	}
	if st := c.api(c.a, http.MethodPost, "/posts", map[string]any{"title": "Harbour at dusk", "description": "Lighting pass.",
		"visibility": "public", "draft": false, "comments_enabled": true,
		"members": []map[string]any{{"asset_id": asset.ID}}}, &post); st != http.StatusCreated {
		t.Fatalf("create post: %d", st)
	}
	return post.ID
}

func shareOnA(t *testing.T, c *cluster, post, peerBonA uuid.UUID, scope string) uuid.UUID {
	t.Helper()
	var out struct {
		ID uuid.UUID `json:"id"`
	}
	if st := c.api(c.a, http.MethodPost, "/admin/federation/shares",
		map[string]any{"object_kind": "post", "object_id": post, "peer_id": peerBonA, "scope": scope}, &out); st != http.StatusCreated {
		t.Fatalf("share %s: %d", scope, st)
	}
	return out.ID
}

// commentOnA comments (or replies, with parent) through A's real comment
// API and returns the comment id and its Create activity URI.
func commentOnA(t *testing.T, c *cluster, post uuid.UUID, parent *uuid.UUID, text string) (uuid.UUID, string) {
	t.Helper()
	body := map[string]any{"body": text}
	if parent != nil {
		body["parent_id"] = *parent
	}
	var out struct {
		ID uuid.UUID `json:"id"`
	}
	if st := c.api(c.a, http.MethodPost, "/posts/"+post.String()+"/comments", body, &out); st != http.StatusCreated {
		t.Fatalf("comment: %d", st)
	}
	var create string
	if err := c.a.pool.QueryRow(context.Background(), `SELECT activity_uri FROM activities
		 WHERE activity_type = 'Create' AND object_kind = 'comment' AND object_local_id = $1`, out.ID.String()).Scan(&create); err != nil {
		t.Fatal(err)
	}
	return out.ID, create
}

// kickOutboxA wakes A's delivery worker through the channel its LISTEN
// loop serves, as a new outbox row would, so a requeued row is sent now
// rather than on the worker's 30-second tick.
func kickOutboxA(c *cluster) {
	_, _ = c.a.pool.Exec(context.Background(), `SELECT pg_notify('federation_outbox_pending', '')`)
}

// outboxOnA waits for A's outbox row of activity to reach want.
func outboxOnA(t *testing.T, c *cluster, activity, want string) string {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	var st, lastErr string
	for time.Now().Before(deadline) {
		err := c.a.pool.QueryRow(context.Background(), `SELECT o.status, o.last_error FROM federation_outbox o
			 JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, activity).Scan(&st, &lastErr)
		if err == nil && st == want {
			return lastErr
		}
		// TEST-ONLY clock advance: a row waiting for the delivery it
		// depends on is rechecked by the worker after 5 minutes
		// (waitingRecheck); once that delivery is sent, bring the recheck
		// forward instead of waiting it out.
		if err == nil && st == "queued" && strings.Contains(lastErr, "waiting for another delivery") {
			_, _ = c.a.pool.Exec(context.Background(), `UPDATE federation_outbox o SET next_attempt_at = NOW()
				 FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1 AND o.status = 'queued'`, activity)
			kickOutboxA(c)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("A's outbox row for %s is %q (%s), want %q", activity, st, lastErr, want)
	return ""
}

type receivedPost struct {
	ID    uuid.UUID `json:"id"`
	Title string    `json:"title"`
}

type receivedDetail struct {
	Post                receivedPost `json:"post"`
	ConversationVisible bool         `json:"conversation_visible"`
	Comments            []struct {
		ActivityURI string  `json:"activity_uri"`
		Content     string  `json:"content"`
		InReplyTo   *string `json:"in_reply_to"`
	} `json:"comments"`
}

func listOnB(t *testing.T, c *cluster) []receivedPost {
	t.Helper()
	var out struct {
		Items []receivedPost `json:"items"`
	}
	if st := c.api(c.b, http.MethodGet, "/federation/received-posts", nil, &out); st != http.StatusOK {
		t.Fatalf("list on B: %d", st)
	}
	return out.Items
}

func detailOnB(t *testing.T, c *cluster, id uuid.UUID) (int, receivedDetail) {
	t.Helper()
	var out receivedDetail
	st := c.api(c.b, http.MethodGet, "/federation/received-posts/"+id.String(), nil, &out)
	return st, out
}

// readerOnB adds an ordinary, approved user of B, with no capability
// grant, and an API token of their own, as the harness does for each
// instance's admin; it returns the user's actor URI and token.
func readerOnB(t *testing.T, c *cluster, name string) (uri, token string) {
	t.Helper()
	username := name + "-" + uuid.NewString()[:6]
	var ref int64
	if err := c.b.pool.QueryRow(context.Background(),
		`INSERT INTO "user" (username, fullname, approved) VALUES ($1, $2, 1) RETURNING ref`, username, name).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	tok, err := auth.NewAPIToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.b.pool.Exec(context.Background(),
		`INSERT INTO api_tokens (user_ref, name, token_hash) VALUES ($1, 'twostack reader', $2)`, ref, auth.HashAPIToken(tok)); err != nil {
		t.Fatal(err)
	}
	return c.b.url + "/users/" + username, tok
}

// getOnBAs is one GET of B's API with token: status, exact body and
// Cache-Control.
func getOnBAs(t *testing.T, c *cluster, token, path string) (int, []byte, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.b.url+"/api/v1"+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Transport: c.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, resp.Header.Get("Cache-Control")
}

// eventually retries cond for up to 90 seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

// conversationNegotiated asserts what the normal handshake stored on both
// instances from the reference capability set, with no test-only
// advertisement installed: conversation-1 and share-lifecycle-1, each
// exactly once, so the profile is in effect between them.
func conversationNegotiated(t *testing.T, c *cluster) {
	t.Helper()
	once := func(caps []string, tok string) bool {
		n := 0
		for _, c := range caps {
			if c == tok {
				n++
			}
		}
		return n == 1
	}
	if known := strs(peer.KnownCapabilities); !once(known, federation.ProfileConversation1) || !once(known, federation.ProfileShareLifecycle1) {
		t.Fatalf("the reference capability set %v does not hold conversation-1 and share-lifecycle-1 once each", known)
	}
	for _, side := range []struct{ in, other *instance }{{c.a, c.b}, {c.b, c.a}} {
		caps := c.capabilities(side.in, side.other)
		if !once(caps, federation.ProfileConversation1) || !once(caps, federation.ProfileShareLifecycle1) ||
			!federation.ConversationInEffect(func(tok string) bool { return slices.Contains(caps, tok) }) {
			t.Fatalf("%s did not negotiate conversation-1 and share-lifecycle-1 with %s: %v", side.in.name, side.other.name, caps)
		}
	}
}

func TestTwoStack_ConversationFirstSlice(t *testing.T) {
	// The reference capability set as it is: the normal handshake
	// negotiates conversation-1 and share-lifecycle-1 on both sides.
	c := newCluster(t)
	conversationNegotiated(t, c)
	ctx := context.Background()
	peerBonA, peerAonB := c.peerID(c.a, c.b), c.peerID(c.b, c.a)
	// Only A's workers run at first: B stores what arrives and applies
	// nothing, so its dispatch order can be reversed below.
	c.runWorkers(c.a)

	post := publicPostOnA(t, c)
	postURI := c.a.url + "/posts/" + post.String()
	shareID := shareOnA(t, c, post, peerBonA, "comment")
	var shareActivity string
	if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1`, shareID).Scan(&shareActivity); err != nil {
		t.Fatal(err)
	}
	commentID, create1 := commentOnA(t, c, post, nil, "Nice lighting.")
	_, create2 := commentOnA(t, c, post, &commentID, "Agreed, the rim light works.")

	t.Run("each delivery waits for the stored receipt it depends on", func(t *testing.T) {
		outboxOnA(t, c, shareActivity, "sent")
		outboxOnA(t, c, create1, "sent")
		outboxOnA(t, c, create2, "sent")
		var env []byte
		if err := c.b.pool.QueryRow(ctx, `SELECT envelope_json FROM federation_inbox WHERE activity_uri = $1`, shareActivity).Scan(&env); err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		_ = json.Unmarshal(env, &m)
		if _, ok := m[federation.MemberPost]; !ok {
			t.Fatalf("the bootstrap aa:Share carries no aa:post: %s", env)
		}
		if _, ok := m[federation.MemberAudience]; ok {
			t.Fatal("the bootstrap aa:Share carries aa:audience")
		}
		for _, a := range []string{create1, create2} {
			var audience string
			if err := c.b.pool.QueryRow(ctx, `SELECT envelope_json->>'aa:audience' FROM federation_inbox WHERE activity_uri = $1`, a).Scan(&audience); err != nil || audience != shareActivity {
				t.Fatalf("%s aa:audience %q (%v), want %s", a, audience, err, shareActivity)
			}
		}
		var reply string
		if err := c.b.pool.QueryRow(ctx, `SELECT envelope_json->>'inReplyTo' FROM federation_inbox WHERE activity_uri = $1`, create2).Scan(&reply); err != nil || reply != create1 {
			t.Fatalf("reply inReplyTo %q (%v), want the parent's Create %s", reply, err, create1)
		}
	})

	t.Run("reordered dispatch waits for the admitted grant, then applies", func(t *testing.T) {
		// The grant's aa:Share is dispatched last: the comment and the
		// reply are tried first, wait, and apply once it is.
		if _, err := c.b.pool.Exec(ctx, `UPDATE federation_inbox SET received_at = NOW() + INTERVAL '1 second'
			 WHERE activity_uri = $1`, shareActivity); err != nil {
			t.Fatal(err)
		}
		c.runWorkers(c.b)
		eventually(t, "B applies the grant, the snapshot, the comment and the reply, and marks both processed", func() bool {
			if !processedOnB(t, c, create1) || !processedOnB(t, c, create2) {
				return false
			}
			n := c.countRows(c.b, `SELECT count(*) FROM federation_received_post_comments WHERE peer_id = $1`, peerAonB)
			return n == 2
		})
		// Waiting counted no attempt: each row was dispatched to completion
		// exactly once, and no wait is left.
		for _, a := range []string{create1, create2} {
			var attempts int
			var status string
			if err := c.b.pool.QueryRow(ctx, `SELECT status, dispatch_attempts FROM federation_inbox WHERE activity_uri = $1`, a).Scan(&status, &attempts); err != nil ||
				status != "processed" || attempts != 1 {
				t.Fatalf("%s: %s after %d attempts (%v), want processed after 1", a, status, attempts, err)
			}
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_conversation_waits WHERE peer_id = $1`, peerAonB); n != 0 {
			t.Fatalf("%d conversation waits left after every dependency applied", n)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM posts WHERE title = 'Harbour at dusk'`); n != 0 {
			t.Fatalf("B ingested the received post into its local posts table (%d rows)", n)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM comments`); n != 0 {
			t.Fatalf("B ingested received comments into its local comments table (%d rows)", n)
		}
	})

	var received uuid.UUID
	t.Run("a signed-in user of B reads the post and the conversation", func(t *testing.T) {
		items := listOnB(t, c)
		if len(items) != 1 || items[0].Title != "Harbour at dusk" {
			t.Fatalf("B lists %+v", items)
		}
		received = items[0].ID
		st, d := detailOnB(t, c, received)
		if st != http.StatusOK || !d.ConversationVisible || len(d.Comments) != 2 {
			t.Fatalf("detail %d %+v", st, d)
		}
		if d.Comments[0].ActivityURI != create1 || d.Comments[1].ActivityURI != create2 ||
			d.Comments[1].InReplyTo == nil || *d.Comments[1].InReplyTo != create1 {
			t.Fatalf("conversation %+v", d.Comments)
		}
		var object string
		if err := c.b.pool.QueryRow(ctx, `SELECT object_uri FROM federation_received_posts WHERE id = $1`, received).Scan(&object); err != nil || object != postURI {
			t.Fatalf("received object %q (%v), want %s", object, err, postURI)
		}
		// Anonymous: 401, no-store.
		resp, err := (&http.Client{Transport: c.tr, Timeout: 30 * time.Second}).Get(c.b.url + "/api/v1/federation/received-posts/" + received.String())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("anonymous detail: %d %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
		}

		// A second, ordinary user of B, signed in with a token of their
		// own, reads the same post and conversation under the same
		// peer-wide grant: the same list and the same detail, byte for byte.
		_, readerToken := readerOnB(t, c, "reader")
		for _, path := range []string{"/federation/received-posts", "/federation/received-posts/" + received.String()} {
			adminSt, adminRaw, _ := getOnBAs(t, c, c.b.token, path)
			st, raw, cc := getOnBAs(t, c, readerToken, path)
			if st != http.StatusOK || adminSt != http.StatusOK || cc != "no-store" || !bytes.Equal(raw, adminRaw) {
				t.Fatalf("second reader %s: %d %q %s; the admin read %d %s", path, st, cc, raw, adminSt, adminRaw)
			}
		}
		var rd receivedDetail
		_, raw, _ := getOnBAs(t, c, readerToken, "/federation/received-posts/"+received.String())
		if json.Unmarshal(raw, &rd) != nil || rd.Post.ID != received || !rd.ConversationVisible || len(rd.Comments) != 2 ||
			rd.Comments[0].ActivityURI != create1 || rd.Comments[1].ActivityURI != create2 {
			t.Fatalf("second reader's detail: %s", raw)
		}
	})

	t.Run("a replay changes nothing; a replay with other content is refused", func(t *testing.T) {
		rows := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1`, peerAonB)
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET status = 'queued', next_attempt_at = NOW(), attempts = 0
			 FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1`, create1); err != nil {
			t.Fatal(err)
		}
		kickOutboxA(c)
		outboxOnA(t, c, create1, "sent")
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1`, peerAonB); n != rows {
			t.Fatalf("a replay added inbox rows: %d -> %d", rows, n)
		}
		// The bootstrap aa:Share too: verified in full, the same digest and
		// audience, answered as a replay; nothing changes.
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET status = 'queued', next_attempt_at = NOW(), attempts = 0
			 FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1`, shareActivity); err != nil {
			t.Fatal(err)
		}
		kickOutboxA(c)
		outboxOnA(t, c, shareActivity, "sent")
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1`, peerAonB); n != rows {
			t.Fatalf("a bootstrap replay added inbox rows: %d -> %d", rows, n)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_received_posts WHERE peer_id = $1`, peerAonB); n != 1 {
			t.Fatalf("a bootstrap replay changed the received posts: %d rows", n)
		}
		// The same id with other content: A's record is altered under the
		// test, and its real delivery path sends it again.
		if _, err := c.a.pool.Exec(ctx, `UPDATE activities SET payload = jsonb_set(payload, '{content}', '"Altered."')
			 WHERE activity_uri = $1`, create1); err != nil {
			t.Fatal(err)
		}
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET status = 'queued', next_attempt_at = NOW(), attempts = 0
			 FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1`, create1); err != nil {
			t.Fatal(err)
		}
		kickOutboxA(c)
		lastErr := outboxOnA(t, c, create1, "failed")
		if !bytes.Contains([]byte(lastErr), []byte("400")) && !bytes.Contains([]byte(lastErr), []byte("conversation_invalid")) {
			t.Fatalf("the altered replay was not refused as conversation_invalid: %q", lastErr)
		}
		_, d := detailOnB(t, c, received)
		if len(d.Comments) != 2 || d.Comments[0].Content != "Nice lighting." {
			t.Fatalf("a refused replay changed the conversation: %+v", d.Comments)
		}
	})

	t.Run("a revoke hides everything; a view regrant shows the post without the conversation", func(t *testing.T) {
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+shareID.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke: %d", st)
		}
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 AND state <> 'live'`,
				peerAonB, shareActivity) == 1
		})
		if items := listOnB(t, c); len(items) != 0 {
			t.Fatalf("B still lists %+v after the revoke", items)
		}
		if st, _ := detailOnB(t, c, received); st != http.StatusNotFound {
			t.Fatalf("detail after the revoke: %d", st)
		}

		// While the post is hidden, A grants it at comment scope to one
		// named user of B only (an actor-specific grant, through A's admin
		// API). Another user of B, outside that grant, still cannot read
		// it: the same generic 404 as for an id that does not exist, with
		// nothing of the post in the answer, and an empty list.
		namedURI, _ := readerOnB(t, c, "named")
		_, outsiderToken := readerOnB(t, c, "outsider")
		var named struct {
			ID uuid.UUID `json:"id"`
		}
		if st := c.api(c.a, http.MethodPost, "/admin/federation/shares", map[string]any{"object_kind": "post", "object_id": post,
			"peer_id": peerBonA, "scope": "comment", "target_user_url": namedURI}, &named); st != http.StatusCreated {
			t.Fatalf("named share: %d", st)
		}
		eventually(t, "B applies the grant to the named user", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND state = 'live'
				AND target_user_uri = $2 AND object_uri = $3`, peerAonB, namedURI, postURI) == 1
		})
		st, raw, cc := getOnBAs(t, c, outsiderToken, "/federation/received-posts/"+received.String())
		missingSt, missingRaw, missingCC := getOnBAs(t, c, outsiderToken, "/federation/received-posts/"+uuid.NewString())
		if st != http.StatusNotFound || cc != "no-store" || missingSt != http.StatusNotFound || missingCC != "no-store" || !bytes.Equal(raw, missingRaw) {
			t.Fatalf("outsider: %d %q %s; an unknown id: %d %q %s", st, cc, raw, missingSt, missingCC, missingRaw)
		}
		if strings.TrimSpace(string(raw)) != `{"error":"received post not found"}` {
			t.Fatalf("outsider's 404 body: %s", raw)
		}
		for _, leak := range []string{"Harbour", "Lighting", "Nice lighting", received.String(), post.String(), c.a.url, namedURI, shareActivity} {
			if strings.Contains(string(raw), leak) {
				t.Fatalf("the outsider's 404 carries %q: %s", leak, raw)
			}
		}
		if st, raw, cc := getOnBAs(t, c, outsiderToken, "/federation/received-posts"); st != http.StatusOK || cc != "no-store" ||
			strings.TrimSpace(string(raw)) != `{"items":[]}` {
			t.Fatalf("outsider's list: %d %q %s", st, cc, raw)
		}

		// The view regrant supersedes the revoked comment grant and carries
		// its own snapshot (the view-scope bootstrap). Once that exact
		// snapshot is stored, the list shows the post once, as the current
		// grant's own snapshot, with no conversation; the earlier record
		// stays readable by its id, through the same view grant.
		regrant := shareOnA(t, c, post, peerBonA, "view")
		var regrantActivity string
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
			 WHERE s.id = $1 AND s.scope = 'view' AND s.target_user_url IS NULL`, regrant).Scan(&regrantActivity); err != nil {
			t.Fatal(err)
		}
		var current uuid.UUID
		eventually(t, "B stores the view regrant's own snapshot", func() bool {
			return c.b.pool.QueryRow(ctx, `SELECT rp.id FROM federation_received_posts rp
				 JOIN federation_inbound_grants g ON g.peer_id = rp.peer_id AND g.grant_activity_uri = rp.grant_activity_uri
				 WHERE rp.peer_id = $1 AND rp.grant_activity_uri = $2 AND g.state = 'live' AND g.scope = 'view'
				   AND g.supersedes_activity_uri = $3`, peerAonB, regrantActivity, shareActivity).Scan(&current) == nil
		})
		if current == received {
			t.Fatalf("the view regrant's snapshot is the original record %s", received)
		}
		var listed []uuid.UUID
		for _, it := range listOnB(t, c) {
			if it.ID == current || it.ID == received {
				listed = append(listed, it.ID)
			}
		}
		if len(listed) != 1 || listed[0] != current {
			t.Fatalf("B lists %v for the post, want only the current grant's own snapshot %s (not the original %s)", listed, current, received)
		}
		for _, id := range []uuid.UUID{current, received} {
			st, d := detailOnB(t, c, id)
			if st != http.StatusOK || d.ConversationVisible || len(d.Comments) != 0 {
				t.Fatalf("after the view regrant, %s: %d %+v", id, st, d)
			}
		}
	})
}

// heldDelivery is one inbox request B's front answered without passing it
// on, kept byte for byte.
type heldDelivery struct {
	path, host string
	header     http.Header
	body       []byte
}

// parentFront answers 202 for, and keeps, a singleton delivery whose body
// carries one of its markers (so the sender records it as sent and moves
// on); every other request is forwarded with its exact bytes. A batched
// marked delivery is forwarded and recorded as an error.
type parentFront struct {
	mu      sync.Mutex
	markers []string
	held    map[string]heldDelivery
	errs    []string
}

func (f *parentFront) hold(marker string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markers = append(f.markers, marker)
}

func (f *parentFront) serve(w http.ResponseWriter, r *http.Request, h http.Handler) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "unreadable", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	for _, m := range f.markers {
		if !bytes.Contains(body, []byte(m)) {
			continue
		}
		if r.URL.Path != "/federation/inbox" {
			f.errs = append(f.errs, "the delivery carrying "+m+" was batched")
			break
		}
		f.held[m] = heldDelivery{path: r.URL.Path, host: r.Host, header: r.Header.Clone(), body: body}
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		return
	}
	f.mu.Unlock()
	forward(w, r, h, body)
}

func (f *parentFront) heldFor(marker string) (heldDelivery, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.held[marker]
	return d, ok
}

// release hands the held delivery, unaltered, to in's application, as its
// late arrival, and returns the status in answers.
func (f *parentFront) release(t *testing.T, in *instance, marker string) int {
	t.Helper()
	d, ok := f.heldFor(marker)
	if !ok {
		t.Fatalf("no delivery held for %q", marker)
	}
	req := httptest.NewRequest(http.MethodPost, d.path, bytes.NewReader(d.body))
	req.Header = d.header.Clone()
	req.Host = d.host
	rec := httptest.NewRecorder()
	(*in.handler.Load()).ServeHTTP(rec, req)
	return rec.Code
}

// inboxRowOnB is B's inbox row of activity: status, reason, attempts and
// last note.
func inboxRowOnB(t *testing.T, c *cluster, activity string) (status, reason string, attempts int, note string) {
	t.Helper()
	var r *string
	if err := c.b.pool.QueryRow(context.Background(), `SELECT status, reject_reason, dispatch_attempts, COALESCE(last_error, '')
		 FROM federation_inbox WHERE activity_uri = $1`, activity).Scan(&status, &r, &attempts, &note); err != nil {
		t.Fatalf("B's inbox row of %s: %v", activity, err)
	}
	if r != nil {
		reason = *r
	}
	return status, reason, attempts, note
}

// processedOnB reports whether B has finished dispatching activity. B
// commits what an activity applies before it marks the inbox row
// processed, so a stored comment does not mean its row is settled yet.
// Until then the row is pending with no attempt counted; any other state
// (a refusal, a counted failure, a second dispatch) fails t at once.
func processedOnB(t *testing.T, c *cluster, activity string) bool {
	t.Helper()
	st, reason, attempts, note := inboxRowOnB(t, c, activity)
	if st == "pending" && attempts == 0 {
		return false
	}
	if st != "processed" || attempts != 1 {
		t.Fatalf("%s: %s %q after %d attempts (%q), want processed after 1", activity, st, reason, attempts, note)
	}
	return true
}

func TestTwoStack_ConversationReplyWaitsForParent(t *testing.T) {
	// The reference capability set as it is: the normal handshake
	// negotiates conversation-1 and share-lifecycle-1 on both sides.
	c := newCluster(t)
	conversationNegotiated(t, c)
	ctx := context.Background()
	peerBonA, peerAonB := c.peerID(c.a, c.b), c.peerID(c.b, c.a)
	front := &parentFront{held: map[string]heldDelivery{}}
	c.b.setInboxFront(front.serve)
	t.Cleanup(func() { c.b.setInboxFront(nil) })
	c.runWorkers(c.a)
	bw := c.start(c.b)
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		// What B recorded, for the failure report.
		rows, err := c.b.pool.Query(context.Background(), `SELECT i.activity_type, i.activity_uri, i.status, COALESCE(i.reject_reason, ''),
			    i.dispatch_attempts, COALESCE(i.last_error, ''), COALESCE(w.reason, ''), COALESCE(w.not_before::text, '')
			 FROM federation_inbox i LEFT JOIN federation_conversation_waits w ON w.inbox_id = i.id
			 WHERE i.peer_id = $1 ORDER BY i.received_at`, peerAonB)
		if err != nil {
			t.Logf("dump: %v", err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var typ, uri, st, reason, note, wr, nb string
			var n int
			_ = rows.Scan(&typ, &uri, &st, &reason, &n, &note, &wr, &nb)
			t.Logf("B inbox: %s %s %s %q attempts=%d note=%q wait=%s %s", typ, uri, st, reason, n, note, wr, nb)
		}
	})

	post := publicPostOnA(t, c)
	shareID := shareOnA(t, c, post, peerBonA, "comment")
	var shareActivity string
	if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1`, shareID).Scan(&shareActivity); err != nil {
		t.Fatal(err)
	}
	outboxOnA(t, c, shareActivity, "sent")
	eventually(t, "B applies the grant and its snapshot", func() bool { return len(listOnB(t, c)) == 1 })
	received := listOnB(t, c)[0].ID

	// heldParent comments on A with a marker B's front holds, and returns
	// the comment and its Create once A has recorded the delivery as sent.
	heldParent := func(text string) (uuid.UUID, string) {
		front.hold(text)
		id, create := commentOnA(t, c, post, nil, text)
		outboxOnA(t, c, create, "sent")
		if _, ok := front.heldFor(text); !ok {
			t.Fatalf("B's front did not hold %q", text)
		}
		return id, create
	}
	// waitingReply replies on A and waits until B has admitted the reply
	// and parked it for its parent. B records the wait and then, in a
	// separate write, the inbox row's note, so both are waited for. The
	// parent is held throughout: a reply that leaves pending, counts an
	// attempt or notes anything else fails at once. t is the running
	// test's or subtest's own.
	waitingReply := func(t *testing.T, parent uuid.UUID, parentCreate, text string) string {
		_, create := commentOnA(t, c, post, &parent, text)
		outboxOnA(t, c, create, "sent")
		eventually(t, "B parks the reply for its parent, with its wait and its note", func() bool {
			st, reason, attempts, note := inboxRowOnB(t, c, create)
			if st != "pending" || attempts != 0 || (note != "" && !strings.HasPrefix(note, "awaiting_parent: "+parentCreate)) {
				t.Fatalf("the reply while its parent is held: %s %q, %d attempts, %q", st, reason, attempts, note)
			}
			return note != "" && c.countRows(c.b, `SELECT count(*) FROM federation_conversation_waits w JOIN federation_inbox i ON i.id = w.inbox_id
				 WHERE i.activity_uri = $1 AND w.reason = 'awaiting_parent' AND w.waiting_for = $2 AND w.grant_activity_uri = $3`,
				create, parentCreate, shareActivity) == 1
		})
		st, _, attempts, note := inboxRowOnB(t, c, create)
		if st != "pending" || attempts != 0 || !strings.HasPrefix(note, "awaiting_parent: "+parentCreate) {
			t.Fatalf("the waiting reply: %s, %d attempts, %q", st, attempts, note)
		}
		return create
	}

	t.Run("a reply received before its parent waits durably and applies on the parent's arrival", func(t *testing.T) {
		text := "Parent held " + uuid.NewString()
		parentID, parentCreate := heldParent(text)
		reply := waitingReply(t, parentID, parentCreate, "Reply sent first.")
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, parentCreate); n != 0 {
			t.Fatal("B received the parent before the reply")
		}
		if _, d := detailOnB(t, c, received); len(d.Comments) != 0 {
			t.Fatalf("a waiting reply is readable: %+v", d.Comments)
		}
		// The wait is held only in B's database: the inbox row stays
		// pending with no attempt counted, and its wait row says when the
		// dispatcher may look again.
		var notBefore, expires time.Time
		if err := c.b.pool.QueryRow(ctx, `SELECT w.not_before, w.expires_at FROM federation_conversation_waits w
			 JOIN federation_inbox i ON i.id = w.inbox_id WHERE i.activity_uri = $1`, reply).Scan(&notBefore, &expires); err != nil {
			t.Fatal(err)
		}
		if !notBefore.After(time.Now()) || expires.Sub(notBefore) < 23*time.Hour {
			t.Fatalf("the wait: look again at %s, refuse after %s", notBefore, expires)
		}
		if code := front.release(t, c.b, text); code != http.StatusAccepted {
			t.Fatalf("the parent's late delivery: %d, want 202", code)
		}
		eventually(t, "the parent and then the reply apply, and B marks both processed", func() bool {
			if !processedOnB(t, c, parentCreate) || !processedOnB(t, c, reply) {
				return false
			}
			_, d := detailOnB(t, c, received)
			return len(d.Comments) == 2
		})
		_, d := detailOnB(t, c, received)
		if d.Comments[0].ActivityURI != parentCreate || d.Comments[1].ActivityURI != reply ||
			d.Comments[1].InReplyTo == nil || *d.Comments[1].InReplyTo != parentCreate {
			t.Fatalf("conversation %+v", d.Comments)
		}
		if st, _, attempts, _ := inboxRowOnB(t, c, reply); st != "processed" || attempts != 1 {
			t.Fatalf("the reply: %s after %d attempts, want processed after 1", st, attempts)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_conversation_waits WHERE peer_id = $1`, peerAonB); n != 0 {
			t.Fatalf("%d waits left", n)
		}
	})

	// A real restart between receipt and dispatch (the twostack rebuild
	// pattern): with a reply parked, B's workers stop and B is replaced by
	// a fresh server on the same database, storage root, URL and identity.
	// The parent's delivery is received by that server and queued before
	// its workers run; their first passes apply the parent and then the
	// reply, from the database alone.
	{
		text := "Parent across a restart " + uuid.NewString()
		parentID, parentCreate := heldParent(text)
		reply := waitingReply(t, parentID, parentCreate, "Reply parked across a restart.")
		bw.stop()
		c.rebuild(c.b)
		if code := front.release(t, c.b, text); code != http.StatusAccepted {
			t.Fatalf("the parent's delivery to the fresh server: %d, want 202", code)
		}
		if st, _, attempts, _ := inboxRowOnB(t, c, parentCreate); st != "pending" || attempts != 0 {
			t.Fatalf("the parent before the restarted workers run: %s after %d attempts, want queued", st, attempts)
		}
		if st, _, attempts, _ := inboxRowOnB(t, c, reply); st != "pending" || attempts != 0 {
			t.Fatalf("the parked reply before the restarted workers run: %s after %d attempts", st, attempts)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_conversation_waits w JOIN federation_inbox i ON i.id = w.inbox_id
			 WHERE i.activity_uri = $1 AND w.waiting_for = $2`, reply, parentCreate); n != 1 {
			t.Fatalf("the reply's wait did not survive the restart (%d rows)", n)
		}
		bw = c.start(c.b)
		eventually(t, "the restarted B applies the parent, then the reply, and marks both processed", func() bool {
			return processedOnB(t, c, parentCreate) && processedOnB(t, c, reply) &&
				c.countRows(c.b, `SELECT count(*) FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2`,
					peerAonB, reply) == 1
		})
		var parent *string
		var grant string
		var post uuid.UUID
		if err := c.b.pool.QueryRow(ctx, `SELECT parent_activity_uri, grant_activity_uri, received_post_id FROM federation_received_post_comments
			 WHERE peer_id = $1 AND activity_uri = $2`, peerAonB, reply).Scan(&parent, &grant, &post); err != nil {
			t.Fatal(err)
		}
		if parent == nil || *parent != parentCreate || grant != shareActivity || post != received {
			t.Fatalf("the restarted reply is bound to parent %v, grant %s, post %s", parent, grant, post)
		}
		for _, a := range []string{parentCreate, reply} {
			if st, _, attempts, _ := inboxRowOnB(t, c, a); st != "processed" || attempts != 1 {
				t.Fatalf("%s after the restart: %s after %d attempts, want processed after 1", a, st, attempts)
			}
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_conversation_waits WHERE peer_id = $1`, peerAonB); n != 0 {
			t.Fatalf("%d waits left after the restart", n)
		}
	}

	t.Run("a wait past 24 hours from receipt is refused", func(t *testing.T) {
		parentID, parentCreate := heldParent("Parent never sent " + uuid.NewString())
		reply := waitingReply(t, parentID, parentCreate, "Reply whose parent never comes.")
		// TEST-ONLY clock: the reply was received 25 hours ago; its wait is
		// looked at again now.
		if _, err := c.b.pool.Exec(ctx, `UPDATE federation_inbox SET received_at = now() - interval '25 hours' WHERE activity_uri = $1`, reply); err != nil {
			t.Fatal(err)
		}
		if _, err := c.b.pool.Exec(ctx, `UPDATE federation_conversation_waits SET not_before = now() WHERE peer_id = $1`, peerAonB); err != nil {
			t.Fatal(err)
		}
		_, _ = c.b.pool.Exec(ctx, `SELECT pg_notify('federation_inbox_pending', '')`)
		eventually(t, "B refuses the expired wait", func() bool {
			st, _, _, _ := inboxRowOnB(t, c, reply)
			return st == "rejected"
		})
		if _, reason, _, _ := inboxRowOnB(t, c, reply); reason != string(federation.InboxStatusConversationInvalid) {
			t.Fatalf("the expired wait was refused as %q", reason)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_received_post_comments WHERE activity_uri = $1`, reply); n != 0 {
			t.Fatal("the expired reply was stored")
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_conversation_waits WHERE peer_id = $1`, peerAonB); n != 0 {
			t.Fatalf("%d waits left after the expiry", n)
		}
	})

	t.Run("a revoke refuses a waiting reply, and the parent arriving afterwards", func(t *testing.T) {
		text := "Parent after revoke " + uuid.NewString()
		parentID, parentCreate := heldParent(text)
		reply := waitingReply(t, parentID, parentCreate, "Reply waiting at the revoke.")
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+shareID.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke: %d", st)
		}
		eventually(t, "B ends the grant and refuses the waiting reply", func() bool {
			st, _, _, _ := inboxRowOnB(t, c, reply)
			return st == "rejected"
		})
		if _, reason, _, _ := inboxRowOnB(t, c, reply); reason != string(federation.InboxStatusAudienceRefused) {
			t.Fatalf("the waiting reply was refused as %q", reason)
		}
		if code := front.release(t, c.b, text); code != http.StatusUnprocessableEntity {
			t.Fatalf("the parent arriving after the revoke: %d, want 422 audience_refused", code)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_received_post_comments WHERE activity_uri = ANY($1)`, []string{reply, parentCreate}); n != 0 {
			t.Fatal("a comment was stored after the revoke")
		}
		if items := listOnB(t, c); len(items) != 0 {
			t.Fatalf("B still lists %+v after the revoke", items)
		}
	})
	front.mu.Lock()
	defer front.mu.Unlock()
	if len(front.errs) != 0 {
		t.Fatalf("front: %v", front.errs)
	}
}

func TestTwoStack_ConversationQuietWithoutProfile(t *testing.T) {
	// CONTROLLED FIXTURE (TEST-ONLY): the reference set advertises
	// conversation-1, so it is suppressed on both instances for the real
	// handshake only, and restored once the intersection is stored. From
	// then on only the stored intersection decides.
	prev := append(peer.CapabilitySet(nil), peer.KnownCapabilities...)
	var without peer.CapabilitySet
	for _, k := range prev {
		if k != peer.CapConversation1 {
			without = append(without, k)
		}
	}
	if len(without) != len(prev)-1 {
		t.Fatalf("conversation-1 is not in the reference capability set exactly once: %v", prev)
	}
	peer.KnownCapabilities = without
	t.Cleanup(func() { peer.KnownCapabilities = prev })
	c := newCluster(t)
	peer.KnownCapabilities = prev
	for _, side := range []struct{ in, other *instance }{{c.a, c.b}, {c.b, c.a}} {
		caps := c.capabilities(side.in, side.other)
		if slices.Contains(caps, federation.ProfileConversation1) || !slices.Contains(caps, federation.ProfileShareLifecycle1) ||
			federation.ConversationInEffect(func(tok string) bool { return slices.Contains(caps, tok) }) {
			t.Fatalf("%s stored %v with %s: want share-lifecycle-1 without conversation-1", side.in.name, caps, side.other.name)
		}
	}
	ctx := context.Background()
	peerBonA, peerAonB := c.peerID(c.a, c.b), c.peerID(c.b, c.a)
	c.runWorkers(c.a)
	c.runWorkers(c.b)
	post := publicPostOnA(t, c)
	shareID := shareOnA(t, c, post, peerBonA, "comment")
	var shareActivity string
	if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1`, shareID).Scan(&shareActivity); err != nil {
		t.Fatal(err)
	}
	_, create := commentOnA(t, c, post, nil, "Nice lighting.")
	outboxOnA(t, c, shareActivity, "sent")
	var hasPost bool
	if err := c.b.pool.QueryRow(ctx, `SELECT envelope_json ? 'aa:post' FROM federation_inbox WHERE activity_uri = $1`, shareActivity).Scan(&hasPost); err != nil || hasPost {
		t.Fatalf("without conversation-1 the aa:Share carried aa:post (%v)", err)
	}
	eventually(t, "A's dispatcher settles the comment", func() bool {
		return c.countRows(c.a, `SELECT count(*) FROM activities a JOIN federation_dispatch_work w ON w.activity_id = a.id
			 WHERE a.activity_uri = $1`, create) == 0
	})
	if n := c.countRows(c.a, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
		 WHERE a.activity_uri = $1`, create); n != 0 {
		t.Fatalf("without conversation-1 the comment was queued (%d rows)", n)
	}
	if n := c.countRows(c.b, `SELECT count(*) FROM federation_received_posts WHERE peer_id = $1`, peerAonB); n != 0 {
		t.Fatalf("B holds %d received posts without conversation-1", n)
	}
}
