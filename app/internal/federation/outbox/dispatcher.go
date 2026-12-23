// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Outbox dispatcher per the 1.22.D design proposal §3.1 (Option
// B locked-in). Phase 1.22.D-b-3.
//
// # Architecture
//
// The dispatcher is the bridge between the activities ledger
// (source of truth per ADR 0044) and the federation_outbox
// (per-recipient queue). It runs as a single goroutine in
// Server.Run, blocking on LISTEN/NOTIFY for sub-100ms latency
// with a 30s ticker as correctness backstop.
//
// # Per signal/tick
//
//   1. In ONE transaction, claim up to BatchSize pending
//      federation_dispatch_work rows (#1577, migration 00101), oldest
//      activity first, FOR UPDATE SKIP LOCKED. A trigger writes one such
//      row per local activity in the activity's own transaction, so a
//      late-committing activity is pending whatever its created_at.
//   2. For each claimed activity:
//      - Resolve recipients via outbox.Resolver.
//      - If Skipped: emit federation.emission.skipped audit
//        (pool-bound, outside the transaction); continue. An
//        aa:Share skipped because its share's peer lacks
//        share-lifecycle-1 is also recorded in
//        federation_share_dispatch_unsupported, inside the
//        transaction (#1583, migration 00115).
//      - If Recipients: INSERT one federation_outbox row per
//        recipient via ON CONFLICT DO NOTHING (refinement 4).
//   3. Acknowledge (delete) every claimed work row, move the progress
//      cursor forward only, and commit: the outbox INSERTs, the
//      acknowledgements and the cursor commit together, so a failure
//      leaves the batch pending and a crash mid-batch resumes cleanly
//      (refinement 2).
//
// # LISTEN/NOTIFY shape
//
// The Postgres trigger from migration 00001 fires
// pg_notify('federation_dispatch_pending', NEW.id::text) on
// every activities INSERT. The dispatcher's LISTEN goroutine
// just wakes the main loop; the main loop claims pending work
// (not the notification payload) so missed/duplicate signals
// don't matter for correctness — they only affect latency.

package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// DispatcherConfig controls the worker's cadence + batch size.
type DispatcherConfig struct {
	// TickInterval is the ticker-backstop period. Default 30s
	// per design §3.1 — LISTEN/NOTIFY catches 99%; the ticker
	// catches the 1% (connection blip, dropped event).
	TickInterval time.Duration

	// BatchSize per scan. Default 100.
	BatchSize int32
}

// DefaultDispatcherConfig returns the boot defaults.
func DefaultDispatcherConfig() DispatcherConfig {
	return DispatcherConfig{
		TickInterval: 30 * time.Second,
		BatchSize:    100,
	}
}

// SkippedAuditFn is the cross-package hook to audit emission
// refusals. Boot wires it to audit.Recorder.EmissionSkipped.
type SkippedAuditFn func(ctx context.Context, activityID, activityType, objectKind, objectID, visibility, sensitivity, reason string)

// SensitivityLookup resolves the sensitivity tier for an
// activity's target object. Boot wires it to a per-kind lookup
// (http.outboxSensitivityLookup: an asset's own tier, a post's
// strictest attached asset). A kind it cannot resolve returns an
// error or ""; the dispatcher then uses [SensitivityUnresolved],
// which refuses unencrypted delivery (#1525).
type SensitivityLookup func(ctx context.Context, objectKind string, objectID uuid.UUID) (Sensitivity, error)

// VisibilityLookup resolves the visibility tier for an
// activity's target object. Same shape as SensitivityLookup;
// posts have visibility, comments inherit from their parent
// post, etc.
type VisibilityLookup func(ctx context.Context, objectKind string, objectID uuid.UUID) (Visibility, error)

// Dispatcher fans out activities into federation_outbox rows.
type Dispatcher struct {
	cfg                DispatcherConfig
	pool               *pgxpool.Pool
	q                  *Queries
	resolver           *Resolver
	logger             *slog.Logger
	auditSkipped       SkippedAuditFn
	resolveVisibility  VisibilityLookup
	resolveSensitivity SensitivityLookup

	// wake is signalled by the LISTEN goroutine whenever a NOTIFY
	// arrives. The main loop drains it before re-entering the
	// scan to coalesce bursts (1 NOTIFY + 1 tick should run
	// the scan ONCE, not twice).
	wake chan struct{}

	mu      sync.Mutex
	running bool
}

// NewDispatcher constructs the dispatcher. Resolver, audit hook,
// + the two lookups are required for production; tests can pass
// nils for the optional ones (audit becomes a no-op; sensitivity
// defaults to SensitivityUnresolved, which requires encryption;
// visibility defaults to VisibilityPrivate so missing-lookup
// activities don't federate).
func NewDispatcher(
	cfg DispatcherConfig,
	pool *pgxpool.Pool,
	resolver *Resolver,
	logger *slog.Logger,
) *Dispatcher {
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = 30 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	return &Dispatcher{
		cfg:      cfg,
		pool:     pool,
		q:        New(pool),
		resolver: resolver,
		logger:   logger,
		wake:     make(chan struct{}, 1),
	}
}

// SetSkippedAudit installs the cross-package audit hook for
// emission refusals. nil-safe (becomes a no-op).
func (d *Dispatcher) SetSkippedAudit(fn SkippedAuditFn) { d.auditSkipped = fn }

// SetVisibilityLookup installs the per-object visibility
// resolver. nil-safe (defaults to private = local-only).
func (d *Dispatcher) SetVisibilityLookup(fn VisibilityLookup) { d.resolveVisibility = fn }

// SetSensitivityLookup installs the per-object sensitivity
// resolver. nil-safe: with no lookup every activity is treated as
// [SensitivityUnresolved], so nothing federates in plaintext
// unless a lookup says its tier allows it (#1525).
func (d *Dispatcher) SetSensitivityLookup(fn SensitivityLookup) { d.resolveSensitivity = fn }

// Run blocks until ctx is cancelled. Safe to call once per
// process; subsequent calls log + return.
func (d *Dispatcher) Run(ctx context.Context) {
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		if d.logger != nil {
			d.logger.Warn("outbox.dispatcher: Run called more than once")
		}
		return
	}
	d.running = true
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.running = false
		d.mu.Unlock()
	}()

	if d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelInfo, "outbox.dispatcher.start",
			slog.Duration("tick_interval", d.cfg.TickInterval),
			slog.Int("batch_size", int(d.cfg.BatchSize)),
		)
	}

	// LISTEN goroutine: arms LISTEN federation_dispatch_pending,
	// signals wake on every notification. Survives connection
	// blips via the connect-retry inner loop.
	go d.listenLoop(ctx)

	// Drain at boot so rows landed during downtime don't wait
	// for the first tick or notify.
	d.RunOnce(ctx)

	t := time.NewTicker(d.cfg.TickInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.RunOnce(ctx)
		case <-d.wake:
			// Coalesce: drain any extra signals piled up
			// while we were running the previous scan.
			drainWake(d.wake)
			d.RunOnce(ctx)
		}
	}
}

// RunOnce processes a single batch. Exported so tests can drive
// deterministically.
func (d *Dispatcher) RunOnce(ctx context.Context) (processed, skipped, enqueued int) {
	// One transaction claims the batch, writes its outbox rows,
	// acknowledges its work and moves the progress cursor (#1577). What is
	// pending is the federation_dispatch_work rows (migration 00101), not a
	// position: a local activity that committed late is claimed however its
	// created_at sorts. If anything in the batch fails the WHOLE batch rolls
	// back and its work stays pending for the next scan; the outbox INSERT
	// is idempotent, so the retry writes each row once.
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		d.logErr(ctx, "outbox.dispatcher.tx_begin.error", err)
		return 0, 0, 0
	}
	defer tx.Rollback(ctx)
	qtx := d.q.WithTx(tx)

	rows, err := qtx.ClaimDispatchWork(ctx, d.cfg.BatchSize)
	if err != nil {
		d.logErr(ctx, "outbox.dispatcher.claim.error", err)
		return 0, 0, 0
	}
	if len(rows) == 0 {
		return 0, 0, 0
	}

	var lastID pgtype.UUID
	ids := make([]pgtype.UUID, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].ID)
	}
	for i := range rows {
		row := rows[i]
		lastID = row.ID
		processed++

		// #1580: an activity v1 does not federate is never enqueued,
		// whatever its audience; it stays a local record. Audited so
		// "why didn't this federate?" has an answer.
		objectKind := ""
		if row.ObjectKind != nil {
			objectKind = *row.ObjectKind
		}
		if !federation.Federated(federation.ActivityType(row.ActivityType), objectKind, row.Payload) {
			skipped++
			if d.auditSkipped != nil {
				objectID := ""
				if row.ObjectLocalID != nil {
					objectID = *row.ObjectLocalID
				}
				d.auditSkipped(ctx, uuid.UUID(row.ID.Bytes).String(), row.ActivityType,
					objectKind, objectID, "", "", string(SkippedActivityNotFederated))
			}
			continue
		}

		// Resolve visibility + sensitivity. Both fail closed:
		// with no lookup, a lookup error or an empty answer,
		// visibility is private (local only) and sensitivity is
		// SensitivityUnresolved (encryption required, so the
		// delivery worker encrypts or refuses, never sends
		// plaintext). Before #1525 the sensitivity fallback was
		// public, and production wired no lookup at all, so every
		// activity went out at the public tier.
		var (
			vis Visibility
			sen Sensitivity
		)
		if d.resolveVisibility != nil && row.ObjectKind != nil && row.ObjectLocalID != nil {
			id, err := uuid.Parse(*row.ObjectLocalID)
			if err == nil {
				if v, err := d.resolveVisibility(ctx, *row.ObjectKind, id); err == nil {
					vis = v
				}
			}
		}
		if vis == "" {
			vis = VisibilityPrivate
		}
		if d.resolveSensitivity != nil && row.ObjectKind != nil && row.ObjectLocalID != nil {
			id, err := uuid.Parse(*row.ObjectLocalID)
			if err == nil {
				s, err := d.resolveSensitivity(ctx, *row.ObjectKind, id)
				if err == nil {
					sen = s
				} else if d.logger != nil {
					d.logger.LogAttrs(ctx, slog.LevelWarn, "outbox.dispatcher.sensitivity.unresolved",
						slog.String("object_kind", *row.ObjectKind),
						slog.String("object_id", *row.ObjectLocalID),
						slog.String("err", err.Error()))
				}
			}
		}
		if sen == "" {
			sen = SensitivityUnresolved
		}

		// Build resolver input. AuthorRef can be NULL on the
		// activity row (federation from a remote peer); local-
		// origin rows always have it set.
		var authorRef int64
		if row.ActorUserRef != nil {
			authorRef = *row.ActorUserRef
		}

		var targetID uuid.UUID
		if row.ObjectLocalID != nil {
			if id, err := uuid.Parse(*row.ObjectLocalID); err == nil {
				targetID = id
			}
		}
		var targetKind string
		if row.ObjectKind != nil {
			targetKind = *row.ObjectKind
		}

		// A share activity names its share row (#1571); the resolver
		// addresses it to that share's peer only.
		// A comment Create or a Like of another instance's object names
		// its target (and a Like its owning peer), #1604 / #1611.
		// A local Like of a post of this instance names the like row it
		// is bound to (#1608).
		// A comment Create on a received asset, and its author's edit
		// (Update), names the commented object's kind (#1608,
		// emit.TargetObjectKindKey), a local key.
		var shareID, targetPeerID, likeID uuid.UUID
		var targetURI, targetObjectKind string
		if len(row.Payload) > 0 {
			var p struct {
				ShareID          string `json:"share_id"`
				TargetURI        string `json:"target_uri"`
				TargetPeerID     string `json:"target_peer_id"`
				LikeID           string `json:"like_id"`            // federation.LocalLikeIDKey
				TargetObjectKind string `json:"target_object_kind"` // emit.TargetObjectKindKey
			}
			if json.Unmarshal(row.Payload, &p) == nil {
				shareID, _ = uuid.Parse(p.ShareID)
				targetURI = p.TargetURI
				targetPeerID, _ = uuid.Parse(p.TargetPeerID)
				switch federation.ActivityType(row.ActivityType) {
				case federation.ActivityCreate, federation.ActivityUpdate:
					if targetKind == "comment" {
						targetObjectKind = p.TargetObjectKind
					}
				}
				if federation.ActivityType(row.ActivityType) == federation.ActivityLike {
					likeID, _ = uuid.Parse(p.LikeID)
				}
			}
		}
		// A follow-up names the earlier activity it refers to and that
		// activity's type (#1572): an Undo by its object and payload
		// target_type, a Delete or an Update of a comment by its
		// create_activity_uri.
		var priorURI, priorType string
		switch federation.ActivityType(row.ActivityType) {
		case federation.ActivityUndo:
			if row.ObjectUri != nil {
				priorURI = *row.ObjectUri
			}
			priorType = federation.UndoneType(row.Payload)
		case federation.ActivityDelete, federation.ActivityUpdate:
			priorURI = federation.CommentCreateURI(row.Payload)
			priorType = string(federation.ActivityCreate)
		}
		// #1578: a revision or a withdrawal of a canvas annotation names its
		// create (its recorded aa:annotationChange). A record whose change
		// does not parse names no create (the zero change), so it is not
		// addressed at all.
		var annotationChange *federation.ArchivalAnnotationChange
		if federation.ActivityType(row.ActivityType) == federation.ActivityAAAnnotation {
			c, present, err := federation.LocalAnnotationChange(row.Payload, row.ActorUri, row.ActivityUri)
			if present && err != nil {
				c = federation.ArchivalAnnotationChange{}
			}
			if present {
				annotationChange = &c
			}
		}
		// A comment Create or a Like is addressed to the target's
		// instance, and to the actor it is for there (its `to`).
		var recipientActor string
		if len(row.ToUris) > 0 {
			var to []string
			if json.Unmarshal(row.ToUris, &to) == nil && len(to) > 0 {
				recipientActor = to[0]
			}
		}

		var objectURI string
		if row.ObjectUri != nil {
			objectURI = *row.ObjectUri
		}
		// #1608: a retraction of a post names its one association.
		var postRetraction *federation.PostRetractionRoute
		if federation.ActivityType(row.ActivityType) == federation.ActivityDelete && targetKind == "post" {
			if route, ok := federation.ParsePostRetractionRoute(row.Payload); ok {
				postRetraction = &route
			}
		}

		result, err := d.resolver.Resolve(ctx, Input{
			Verb:             row.ActivityType,
			TargetKind:       targetKind,
			TargetID:         targetID,
			ObjectURI:        objectURI,
			ShareID:          shareID,
			TargetURI:        targetURI,
			TargetPeerID:     targetPeerID,
			TargetObjectKind: targetObjectKind,
			RecipientActor:   recipientActor,
			PriorActivityURI: priorURI,
			PriorType:        priorType,
			AnnotationChange: annotationChange,
			PostRetraction:   postRetraction,
			LikeID:           likeID,
			Tx:               tx,
			AuthorRef:        authorRef,
			AuthorURI:        row.ActorUri,
			Visibility:       vis,
			Sensitivity:      sen,
		})
		if err != nil {
			d.logErr(ctx, "outbox.dispatcher.resolve.error", err)
			// Tx rollback on resolve error — entire batch
			// retries next scan.
			return 0, 0, 0
		}

		if result.Skipped != "" {
			skipped++
			// #1583: an aa:Share its share's exact peer cannot take
			// (no share-lifecycle-1) is recorded durably, in this
			// transaction, with the acknowledgement below: the admin share
			// list reports it as unsupported. Only the grant activity
			// itself, for that share's peer and recipient (the query
			// checks the binding); an aa:Unshare or any other skip stays
			// audit-only. A failure rolls the batch back like an outbox
			// insert does.
			if result.Skipped == SkippedProfileNotNegotiated && result.Unsupported != nil &&
				federation.ActivityType(row.ActivityType) == federation.ActivityAAShare {
				var target *string
				if result.Unsupported.TargetUserURL != "" {
					u := result.Unsupported.TargetUserURL
					target = &u
				}
				if _, err := qtx.RecordShareDispatchUnsupported(ctx, RecordShareDispatchUnsupportedParams{
					ShareID:       pgtype.UUID{Bytes: shareID, Valid: true},
					ActivityID:    row.ID,
					PeerID:        pgtype.UUID{Bytes: result.Unsupported.PeerID, Valid: true},
					TargetUserUrl: target,
				}); err != nil {
					d.logErr(ctx, "outbox.dispatcher.unsupported_record.error", err)
					return 0, 0, 0
				}
			}
			if d.auditSkipped != nil {
				objectIDStr := ""
				if row.ObjectLocalID != nil {
					objectIDStr = *row.ObjectLocalID
				}
				objectKindStr := ""
				if row.ObjectKind != nil {
					objectKindStr = *row.ObjectKind
				}
				// audit is pool-bound; OK to call outside the
				// tx (the dispatcher's tx is the
				// outbox-insert + cursor-advance unit, not
				// the audit unit).
				d.auditSkipped(ctx,
					uuid.UUID(row.ID.Bytes).String(),
					row.ActivityType,
					objectKindStr,
					objectIDStr,
					string(vis),
					string(sen),
					string(result.Skipped),
				)
			}
			continue
		}

		// Phase 1.22.I-g: denormalize sensitivity onto every outbox
		// row at INSERT time so the delivery Worker can consult
		// outbox.ChoosePathFor without re-touching the activities
		// table. sen is never empty here (the fallback above), so
		// every row the dispatcher writes carries its tier; the
		// Worker treats a NULL tier (rows written some other way)
		// as unresolved too (#1525).
		s := string(sen)
		sensitivityPtr := &s

		// Insert one outbox row per recipient.
		for _, rec := range result.Recipients {
			rowSensitivity := sensitivityPtr
			if rec.Conversation != nil {
				// #1608: the commented post's tier, decided by the
				// resolver; the comment row has no tier of its own.
				st := string(rec.Sensitivity)
				rowSensitivity = &st
			} else if rec.Sensitivity != "" {
				// A tier the recipient must be sent at no less strictly
				// than (an Undo keeps its Like's tier, #1572).
				st := string(stricterSensitivity(sen, rec.Sensitivity))
				rowSensitivity = &st
			}
			if err := EnqueueRecipient(ctx, qtx, tx, row.ID, rec, rowSensitivity); err != nil {
				d.logErr(ctx, "outbox.dispatcher.insert.error", err)
				return 0, 0, 0
			}
			enqueued++
		}
	}

	// Every claimed activity has been handled: its outbox rows are
	// written, or its skip decided (and audited, outside this
	// transaction). Acknowledge all of them in the same transaction, so a
	// skip is decided once and a crash before the commit leaves the whole
	// batch pending. The rows are locked by this transaction, so each must
	// still be there.
	acked, err := qtx.AckDispatchWork(ctx, ids)
	if err != nil {
		d.logErr(ctx, "outbox.dispatcher.ack.error", err)
		return 0, 0, 0
	}
	if acked != int64(len(ids)) {
		d.logErr(ctx, "outbox.dispatcher.ack.error",
			fmt.Errorf("acknowledged %d of %d claimed work rows", acked, len(ids)))
		return 0, 0, 0
	}

	// Progress only: the cursor moves forward to the batch's newest
	// activity (rows come oldest first) in the same transaction, and never
	// back (AdvanceDispatchCursor guards it).
	if err := qtx.AdvanceDispatchCursor(ctx, lastID); err != nil {
		d.logErr(ctx, "outbox.dispatcher.cursor_advance.error", err)
		return 0, 0, 0
	}

	if err := tx.Commit(ctx); err != nil {
		d.logErr(ctx, "outbox.dispatcher.tx_commit.error", err)
		return 0, 0, 0
	}

	if d.logger != nil && processed > 0 {
		d.logger.LogAttrs(ctx, slog.LevelInfo, "outbox.dispatcher.tick",
			slog.Int("processed", processed),
			slog.Int("skipped", skipped),
			slog.Int("enqueued", enqueued),
		)
	}
	return processed, skipped, enqueued
}

// listenLoop arms LISTEN federation_dispatch_pending on a
// dedicated connection. On notify, signals d.wake. Survives
// connection blips via the outer for loop.
func (d *Dispatcher) listenLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if err := d.listenOnce(ctx); err != nil && d.logger != nil {
			d.logger.LogAttrs(ctx, slog.LevelWarn, "outbox.dispatcher.listen.error",
				slog.String("err", err.Error()),
			)
		}
		// Backoff before reconnect to avoid hot-looping a
		// broken DB.
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (d *Dispatcher) listenOnce(ctx context.Context) error {
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "LISTEN federation_dispatch_pending"); err != nil {
		return fmt.Errorf("LISTEN: %w", err)
	}
	for {
		_, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		// Non-blocking signal. wake is buffered=1 so this is
		// always a fast send.
		select {
		case d.wake <- struct{}{}:
		default:
			// Already pending — coalesce.
		}
	}
}

func drainWake(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func (d *Dispatcher) logErr(ctx context.Context, msg string, err error) {
	if d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelError, msg, slog.String("err", err.Error()))
	}
}

// EnqueueRecipient writes one recipient's outbox row of activityID inside
// the dispatcher's transaction (q bound to tx) and, for a conversation-1
// recipient (#1608, 00124), the route of exactly that row: the row names
// its share (conversation_share_id), so one activity may be queued to one
// peer under several shares, even to one recipient URI, each its own row
// with its own attempts and status; the route is linked to that row
// (outbox_id). Every other row keeps the one-row dedup per (activity,
// peer[, target_user_url]). Both inserts are idempotent: a retried batch
// adds nothing and never rebinds a route to another row.
//
// A recipient peer that is blocked (#73) gets no row: the peer is
// share-locked and rechecked here, in the dispatcher's transaction, so
// recipients resolved before a block committed add nothing after it, and
// a block that comes later waits for this transaction, then retires what
// it queued.
func EnqueueRecipient(ctx context.Context, q *Queries, tx pgx.Tx, activityID pgtype.UUID, rec Recipient, sensitivity *string) error {
	var target *string
	if rec.TargetUserURL != "" {
		u := rec.TargetUserURL
		target = &u
	}
	var share pgtype.UUID
	if rec.Conversation != nil {
		share = pgtype.UUID{Bytes: rec.Conversation.ShareID, Valid: true}
	}
	peer := pgtype.UUID{Bytes: rec.PeerID, Valid: true}
	blocked, err := q.LockPeerForEnqueue(ctx, peer)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("recipient peer: %w", err)
	}
	if blocked {
		return nil
	}
	// pgx.ErrNoRows on conflict (RETURNING + DO NOTHING) is the
	// idempotent no-op signal, not an error.
	if _, err := q.InsertOutboxRow(ctx, InsertOutboxRowParams{
		ActivityID:          activityID,
		PeerID:              peer,
		TargetUserUrl:       target,
		Sensitivity:         sensitivity,
		ConversationShareID: share,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("outbox row: %w", err)
	}
	if rec.Conversation == nil {
		return nil
	}
	var parent *string
	if rec.Conversation.ParentActivity != "" {
		p := rec.Conversation.ParentActivity
		parent = &p
	}
	if _, err := tx.Exec(ctx, `INSERT INTO federation_conversation_deliveries
		 (activity_id, peer_id, share_id, audience_activity_uri, parent_activity_uri, outbox_id)
		 SELECT $1, $2, $3, $4, $5, o.id FROM federation_outbox o
		  WHERE o.activity_id = $1 AND o.peer_id = $2 AND o.conversation_share_id = $3
		 ON CONFLICT (activity_id, peer_id, share_id) DO NOTHING`,
		activityID, peer, share, rec.Conversation.AudienceURI, parent); err != nil {
		return fmt.Errorf("conversation route: %w", err)
	}
	return nil
}
