// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8: the resolver's decision whether a Like's
// association qualifies is read from one consistent state while the
// delivery worker moves the grant's aa:Share from queued and unattempted
// to its snapshot reserved or acknowledged. Both states qualify, so the
// Like keeps its recipient whichever one the decision reads. The
// transition is placed deterministically: the resolver reads through the
// dispatcher's transaction boundary (Input.Tx), and right after its first
// read of the snapshot deliveries completes, the real delivery worker
// runs once against the fake peer. Skips without AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

// transitionTx is the resolver's read boundary (Input.Tx) over one
// transaction. After the first read of federation_conversation_snapshot_deliveries
// has been scanned, it runs hook once, in other transactions, before the
// resolver's next statement.
type transitionTx struct {
	tx    pgx.Tx
	hook  func()
	fired bool
	reads int
}

func (w *transitionTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return w.tx.Query(ctx, sql, args...)
}

func (w *transitionTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := w.tx.QueryRow(ctx, sql, args...)
	if !strings.Contains(sql, "federation_conversation_snapshot_deliveries") {
		return row
	}
	w.reads++
	return afterScan{row: row, after: func() {
		if !w.fired && w.hook != nil {
			w.fired = true
			w.hook()
		}
	}}
}

type afterScan struct {
	row   pgx.Row
	after func()
}

func (r afterScan) Scan(dest ...any) error {
	err := r.row.Scan(dest...)
	r.after()
	return err
}

// The grant's aa:Share is queued and unattempted when the Like is
// resolved. Whether the delivery worker reserves its first attempt (the
// peer answers 503: the snapshot is being retried) or reserves and
// acknowledges it (202) before the decision or between the resolver's
// reads, the Like is addressed to that peer under that grant. The same
// one-statement decision still addresses no one under an aa:Share
// acknowledged share-only (comments off), or one whose snapshot attempt is
// unconfirmed and no longer retried (its row ended, as exhausted retries
// end it).
func TestConversationLike_ResolutionAcrossTheFirstAttempt(t *testing.T) {
	for _, c := range []struct {
		name      string
		comments  bool
		answer    int
		when      string // "never", "before" or "between": when the worker runs once
		end       bool   // end the aa:Share's row after that run (retries exhausted)
		shape     string // the aa:Share's recorded shape after the decision
		status    string // and its outbox row
		addressed bool
	}{
		{"unattempted, no transition", true, http.StatusAccepted, "never", false, "", "queued", true},
		{"acknowledged before the decision", true, http.StatusAccepted, "before", false, "snapshot", "sent", true},
		{"acknowledged between the reads", true, http.StatusAccepted, "between", false, "snapshot", "sent", true},
		{"reserved and retried between the reads", true, http.StatusServiceUnavailable, "between", false, "snapshot", "queued", true},
		{"acknowledged share-only", false, http.StatusAccepted, "before", false, "share-only", "sent", false},
		{"unconfirmed and no longer retried", true, http.StatusServiceUnavailable, "before", true, "snapshot", "failed", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRetrFx(t)
			p := f.peer(bothProfiles)
			answer := c.answer
			p.answerAll(func(map[string]json.RawMessage) int { return answer })
			post := f.post(f.ref, c.comments)
			g := f.grant(f.ref, f.name, post, p, "comment")
			if f.status(g.activity, p) != "queued" || f.shape(g.activity, p) != "" {
				t.Fatalf("the grant's aa:Share before the Like: %s, %q; want queued, unattempted", f.status(g.activity, p), f.shape(g.activity, p))
			}
			liker, likerName := f.user("retr-liker")
			l := f.recordLike(liker, likerName, post)
			if c.when == "before" {
				f.deliver()
			}
			if c.end {
				f.exec(`UPDATE federation_outbox SET status = 'failed' WHERE activity_id = $1 AND peer_id = $2`, g.activity, p.id)
			}

			ctx := context.Background()
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			reads := &transitionTx{tx: tx}
			if c.when == "between" {
				reads.hook = f.deliver
			}
			resolver := outbox.NewResolver(f.pool, f.reg, func(context.Context) bool { return true })
			resolver.SetConversationSensitivity(f.tier)
			res, err := resolver.Resolve(ctx, outbox.Input{
				Verb:        string(federation.ActivityLike),
				TargetKind:  "post",
				TargetID:    post,
				ObjectURI:   postURI(post),
				LikeID:      l.likeID,
				Tx:          reads,
				AuthorRef:   liker,
				AuthorURI:   dispatcherTestBase + "/users/" + likerName,
				Visibility:  outbox.VisibilityPublic,
				Sensitivity: outbox.SensitivityPublic,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("snapshot delivery reads by the decision: %d", reads.reads)

			// The transition happened where the case put it.
			if c.when == "between" && !reads.fired {
				t.Fatal("the decision read no snapshot deliveries; the transition never ran between its reads")
			}
			if f.shape(g.activity, p) != c.shape || f.status(g.activity, p) != c.status {
				t.Fatalf("the grant's aa:Share after the decision: %s, %q; want %s, %q", f.status(g.activity, p), f.shape(g.activity, p), c.status, c.shape)
			}
			if !c.addressed {
				if len(res.Recipients) != 0 {
					t.Fatalf("the Like resolved to %+v; want no recipient", res.Recipients)
				}
				return
			}
			if res.Skipped != "" || len(res.Recipients) != 1 || res.Recipients[0].PeerID != p.id ||
				res.Recipients[0].Conversation == nil || res.Recipients[0].Conversation.AudienceURI != g.activityURI {
				t.Fatalf("the Like resolved to %+v (skipped %q); want the one peer under the grant", res.Recipients, res.Skipped)
			}
		})
	}
}
