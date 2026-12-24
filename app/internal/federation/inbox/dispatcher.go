// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Dispatch worker per the 1.22.D design proposal §2.4.
// Phase 1.22.D-a-4-dispatch.
//
// # Lifecycle
//
// Started in Server.Run alongside the directory poller +
// shares sweeper. Single goroutine; ticks every N seconds
// (default 5). Per tick:
//
//   1. ListPendingInbox(BatchSize) — partial index keeps the
//      working set bounded.
//   2. For each row: resolve the per-verb handler from the
//      registry; invoke it; transition the row to
//      processed / rejected / failed.
//   3. Errors are logged + audited; one bad row does NOT
//      block the rest of the batch.
//
// # Handler contract
//
// HandlerFn takes (ctx, env, peerID, peerURL, row) and returns
// (correlationActivityID, DispatchOutcome, error).
//
// Outcomes:
//   - OutcomeProcessed   — domain write succeeded; row → processed
//   - OutcomeRejected    — domain refused (typed reason); row → rejected
//   - OutcomeFailed      — transient error; row stays pending until
//                          attempts cap hit then terminal-fail
//
// # Applied and unsupported verbs (#1569)
//
// Real handlers ship for `Like` and `Create` mapped to comments
// (handler_social.go); registry.go is the list. A row whose verb
// has no registered handler is rejected with
// reject_reason=unsupported_activity: never processed, never
// retried, envelope_json left in place for diagnosis. The receive
// path already refuses those verbs (see Applies), so this branch
// catches rows that were pending before an upgrade, rows an
// operator re-queued, and a registry wired without a handler.

package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
)

// DispatchOutcome is the typed result of a per-verb handler.
type DispatchOutcome int

const (
	// OutcomeProcessed — a real domain handler applied the
	// activity: its domain write committed, or the same effect was
	// already present (an idempotent re-delivery, e.g. a Like the
	// likes table already holds). The inbox row transitions to
	// status='processed'. A handler MUST NOT return this for an
	// activity it did not apply; that is OutcomeRejected with
	// unsupported_activity or another §12.1 reason (#1569).
	OutcomeProcessed DispatchOutcome = iota

	// OutcomeRejected — handler refused with a typed §12.1
	// reason (e.g. unshared_object from the gate, unknown_object
	// from a missing local row, sig_invalid from a 1.22.I-era
	// crypto failure). Row → rejected; no retry.
	OutcomeRejected

	// OutcomeFailed — transient error. Row stays pending until
	// dispatch_attempts exceeds MaxAttempts; then it terminal-
	// fails and waits for the admin re-queue button.
	OutcomeFailed
	// OutcomeDeferred — a conversation-1 activity waiting for its exact
	// in-profile dependency (#1608). The row stays pending without
	// counting an attempt; its federation_conversation_waits row bounds
	// the wait and says when to look again.
	OutcomeDeferred
)

// HandlerFn is the contract every per-verb handler implements.
type HandlerFn func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, peerURL string, row FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error)

// SenderEncKeyFunc returns the sender actor's current encryption
// public key (32 bytes) + version number — the values needed for
// nacl/box.Open. Phase 1.22.I-f; wired by boot to
// federation/remote.Handler.GetEncryptionKey. Nil-safe: when
// unwired, encrypted envelopes get rejected with reason
// "sender_key_missing". The key is used only when its version
// equals the envelope's sender_key_version; otherwise the envelope
// is rejected with reason "sender_key_version_unavailable" (#1581).
type SenderEncKeyFunc func(ctx context.Context, actorURI string) (pubBytes []byte, version int32, err error)

// RecipientUserRefFunc returns the user_ref of the one local account
// whose stored username equals username exactly (no case folding), or
// an error when there is none. The dispatcher passes the username that
// the envelope's canonical recipient_key_id names (ADR 0105 O5b,
// #1581) and feeds the user_ref to [DecryptForUser], which opens the
// envelope with that user's key at the version the envelope names.
// Phase 1.22.I-f; wired by boot to an exact lookup on "user".username.
// Nil-safe: when unwired, encrypted envelopes get rejected with
// reason "recipient_unresolvable".
type RecipientUserRefFunc func(ctx context.Context, username string) (int64, error)

// DispatcherConfig controls the worker's cadence + batch.
type DispatcherConfig struct {
	// Interval is the ticker-backstop period. The primary
	// wake signal is LISTEN/NOTIFY on federation_inbox INSERT
	// (per migration 00001); the ticker catches missed
	// notifications under load. Default 30s per the design
	// proposal §3.1 "correctness backstop only" pattern.
	Interval time.Duration

	// BatchSize per tick. Default 100 — matches the §5.5 Q2
	// "1,200 processings/min" envelope target.
	BatchSize int32

	// MaxAttempts before a transient failure terminal-fails.
	// Default 5 per §5.5 Q3 backoff schedule.
	MaxAttempts int32
}

// DefaultDispatcherConfig returns the boot defaults.
//
// Interval = 30s matches the gold-standard correctness-backstop
// pattern locked in by 1.22.D-b-6 G1. The actual responsiveness
// comes from LISTEN/NOTIFY on federation_inbox INSERT;
// production p99 end-to-end is sub-1s in the happy path.
func DefaultDispatcherConfig() DispatcherConfig {
	return DispatcherConfig{
		Interval:    30 * time.Second,
		BatchSize:   100,
		MaxAttempts: 5,
	}
}

// Dispatcher pulls pending federation_inbox rows + invokes the
// per-verb handler. Single goroutine per process; runs alongside
// the directory poller + shares sweeper.
type Dispatcher struct {
	cfg      DispatcherConfig
	pool     *Queries
	rawPool  *pgxpool.Pool // for the LISTEN goroutine — needs Acquire
	registry map[federation.ActivityType]HandlerFn
	logger   *slog.Logger

	// PeerLookupForDispatch is the read-time peer info the
	// handler needs (URL + enabled). Boot wires it to
	// inboxPeerLookupFor — same shape as the inbox-side lookup
	// but called with a known peer_id.
	lookupPeer func(ctx context.Context, peerID uuid.UUID) (PeerInfo, error)

	// social + actorCache are the cross-package contracts the
	// REAL Like + Comment handlers need. Boot wires both via
	// SetSocialPoster + SetRemoteActorUpserter. nil-safe:
	// handlers return OutcomeFailed with a clear error if
	// unwired (loud misconfiguration).
	social     SocialPoster
	actorCache RemoteActorUpserter

	// 1.22.I-f stage-4 decrypt-branch hooks. All nil-safe; when
	// any is unwired AND a row arrives encrypted, the dispatcher
	// rejects with reject_reason=decrypt_failed + audits with
	// reason=sender_key_missing / recipient_unresolvable / etc.
	// Plaintext rows are unaffected.
	//
	// rawPool is reused for the receiver-key lookup (DecryptForUser
	// needs a *pgxpool.Pool to construct the userkeys.Queries).
	// Test fixtures that exercise the decrypt branch MUST call
	// SetRawPool — there's no fallback. Plaintext-only tests
	// don't need it.
	senderEncKey     SenderEncKeyFunc
	recipientUserRef RecipientUserRefFunc
	audit            *audit.Recorder

	// 1.22.I-h receiver-side encryption policy gate. nil-safe:
	// pass-through when unwired (test fixtures + pre-I-h boots).
	// See policy_gate.go for the gate contract; SetSensitivityLookup
	// is the boot-wiring hook.
	sensitivityLookup SensitivityLookup

	// #1571 inbound grants: the record aa:Share / aa:Unshare apply to,
	// and this instance's base URL for the dispatch-time member check.
	// See handler_share.go.
	inboundGrants *inboundgrants.Store
	localBaseURL  func(ctx context.Context) string

	// #1574: the asset receiver aa:AssetVersion is scheduled on. See
	// handler_asset.go.
	assetScheduler AssetScheduler
	// conversation applies conversation-1 activities (#1608). nil refuses them.
	conversation ConversationReceiver
	// assetWithdrawer applies asset Deletes with aa:tombstone (#1575).
	assetWithdrawer AssetWithdrawer
	// assetFlagUpdater applies asset Updates with aa:asset (#1575).
	assetFlagUpdater AssetFlagUpdater
	// assetFields: this receiver applies asset-fields-1 (#1776,
	// SetAssetFieldsApplied).
	assetFields bool
	// assetProvenance keeps aa:Provenance events as peer claims (#1577).
	// See handler_provenance.go.
	assetProvenance AssetProvenanceReceiver
	// annotations keeps aa:Annotation on local canvases (#1578). See
	// handler_annotation.go.
	annotations AnnotationReceiver

	// wake is signalled by the LISTEN goroutine on every
	// federation_inbox_pending notification. Buffered=1 so the
	// LISTEN never blocks; main loop drains extras before
	// re-entering the scan to coalesce bursts. Per 1.22.D-b-6
	// G1: end-to-end p99 sub-1s is the contract; LISTEN is the
	// primary signal, ticker is correctness backstop only.
	wake chan struct{}

	mu      sync.Mutex
	running bool
}

// NewDispatcher wires the worker.
func NewDispatcher(
	cfg DispatcherConfig,
	pool *Queries,
	lookupPeer func(ctx context.Context, peerID uuid.UUID) (PeerInfo, error),
	registry map[federation.ActivityType]HandlerFn,
	logger *slog.Logger,
) *Dispatcher {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.BatchSize <= 0 || cfg.BatchSize > 5000 {
		cfg.BatchSize = 100
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 5
	}
	if registry == nil {
		registry = map[federation.ActivityType]HandlerFn{}
	}
	return &Dispatcher{
		cfg:        cfg,
		pool:       pool,
		registry:   registry,
		logger:     logger,
		lookupPeer: lookupPeer,
		wake:       make(chan struct{}, 1),
	}
}

// SetRawPool wires the underlying pgxpool.Pool so the dispatcher
// can run a LISTEN goroutine on federation_inbox_pending. nil-
// safe: when not wired, the dispatcher falls back to ticker-only
// (the cfg.Interval cadence). Production wires this at boot;
// tests that use RunOnce directly can skip it.
//
// Per 1.22.D-b-6 G1: LISTEN/NOTIFY is the load-bearing signal
// for sub-1s end-to-end latency; ticker is correctness backstop
// only at 30s default.
func (d *Dispatcher) SetRawPool(p *pgxpool.Pool) { d.rawPool = p }

// SetSenderEncKey wires the sender-pubkey lookup the stage-4
// decrypt branch needs. Call once at boot AFTER the remote actor
// cache is constructed. Idempotent; passing nil disables
// decryption (encrypted envelopes get rejected with reason
// "sender_key_missing"). Phase 1.22.I-f.
func (d *Dispatcher) SetSenderEncKey(f SenderEncKeyFunc) { d.senderEncKey = f }

// SetRecipientUserRef wires the exact username → local user_ref
// resolver for the recipient key selection. Call once at boot. Idempotent; passing nil
// disables decryption (encrypted envelopes get rejected with
// reason "recipient_unresolvable"). Phase 1.22.I-f.
func (d *Dispatcher) SetRecipientUserRef(f RecipientUserRefFunc) { d.recipientUserRef = f }

// SetAudit wires the audit recorder for
// federation.inbox.decrypted + federation.inbox.decrypt_failed.
// nil-safe (the decrypt path works without audit, just with no
// observability). Phase 1.22.I-f.
func (d *Dispatcher) SetAudit(rec *audit.Recorder) { d.audit = rec }

// Run blocks until ctx is cancelled. Safe to call once per
// process; subsequent calls log + return.
func (d *Dispatcher) Run(ctx context.Context) {
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		if d.logger != nil {
			d.logger.Warn("inbox.dispatcher: Run called more than once")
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
		d.logger.LogAttrs(ctx, slog.LevelInfo, "inbox.dispatcher.start",
			slog.Duration("interval", d.cfg.Interval),
			slog.Int("batch_size", int(d.cfg.BatchSize)),
			slog.Bool("listen_enabled", d.rawPool != nil),
		)
	}

	// LISTEN goroutine — primary wake signal per 1.22.D-b-6
	// G1. Survives connection blips via the inner reconnect
	// loop. nil-safe: when rawPool isn't wired we fall back to
	// ticker-only.
	if d.rawPool != nil {
		go d.listenLoop(ctx)
	}

	// Run once at startup so rows that landed during downtime
	// don't wait a full interval (or a NOTIFY).
	d.RunOnce(ctx)

	t := time.NewTicker(d.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.RunOnce(ctx)
		case <-d.wake:
			// Coalesce: drain any extra signals piled up while
			// we were running the previous scan. Matches the
			// outbox dispatcher's pattern.
			drainInboxWake(d.wake)
			d.RunOnce(ctx)
		}
	}
}

// listenLoop arms LISTEN federation_inbox_pending on a dedicated
// connection. On notify, signals d.wake. Survives connection
// blips via the outer reconnect loop. Per 1.22.D-b-6 G1: this
// is the load-bearing latency primitive — without LISTEN, the
// ticker (30s default) sets the worst-case latency.
func (d *Dispatcher) listenLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if err := d.listenOnce(ctx); err != nil && d.logger != nil {
			d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.listen.error",
				slog.String("err", err.Error()),
			)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (d *Dispatcher) listenOnce(ctx context.Context) error {
	conn, err := d.rawPool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN federation_inbox_pending"); err != nil {
		return err
	}
	for {
		if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
			return err
		}
		select {
		case d.wake <- struct{}{}:
		default: // already pending; coalesce
		}
	}
}

func drainInboxWake(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// RunOnce processes a single batch of pending rows. Exported so
// tests can drive deterministically.
func (d *Dispatcher) RunOnce(ctx context.Context) (processed, rejected, failed int) {
	rows, err := d.pool.ListPendingInbox(ctx, d.cfg.BatchSize)
	if err != nil && d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.list.error",
			slog.String("err", err.Error()),
		)
	}
	for i := range rows {
		row := rows[i]
		switch d.dispatchOne(ctx, row, true) {
		case OutcomeProcessed:
			processed++
		case OutcomeRejected:
			rejected++
		case OutcomeFailed:
			failed++
		case OutcomeDeferred:
			// waiting for a dependency: not a failure, not progress
		}
	}
	// #1608: then a bounded batch of stored secondary conversation claims,
	// each on its own state (conversation_claim_runtime.go), also when
	// there is no primary work; the primary batch always goes first.
	p, r, f := d.runConversationClaims(ctx)
	processed, rejected, failed = processed+p, rejected+r, failed+f
	if d.logger != nil && (processed+rejected+failed) > 0 {
		d.logger.LogAttrs(ctx, slog.LevelInfo, "inbox.dispatcher.tick",
			slog.Int("processed", processed),
			slog.Int("rejected", rejected),
			slog.Int("failed", failed),
		)
	}
	return processed, rejected, failed
}

// DispatchRow is the test-friendly exported wrapper around
// [dispatchOne]. Integration tests use this to bypass the
// LISTEN/NOTIFY + ListPendingInbox loop so a concurrent
// dispatcher sharing the same DB (e.g., the live app container
// during scripts/test.sh) can't race the row to a different
// terminal state. Production code MUST use [Run] / [RunOnce];
// this helper exists ONLY for the Phase 1.22.I-f decrypt
// integration tests + any future test that needs the same
// isolation guarantee.
//
// The row is processed as if [RunOnce] had picked it up: verb
// lookup (unsupported → rejected), peer lookup, encryption policy
// gate, stage-4 decrypt branch, verb handler invocation, mark-as-
// processed / mark-as-rejected.
//
// #73: it takes the same dispatch claim. Its fixtures may store a row
// under another status so a live dispatcher leaves it alone, so the row's
// status is not required to be pending here; only a row a block retired
// (rejected, peer_disabled) is never dispatched again, and a blocked
// peer's row is refused, as in [RunOnce].
func (d *Dispatcher) DispatchRow(ctx context.Context, row FederationInbox) DispatchOutcome {
	return d.dispatchOne(ctx, row, false)
}

// dispatchOne processes a single row. Returns the outcome so
// the batch loop can tally.
func (d *Dispatcher) dispatchOne(ctx context.Context, row FederationInbox, listed bool) DispatchOutcome {
	// #73: claim the row and read its committed state before anything,
	// and keep the claim until the row's outcome is written.
	release, claimed, proceed := d.claimRow(ctx, row, listed)
	if !proceed {
		return claimed
	}
	defer release()

	// Parse the captured envelope JSON. If it doesn't parse,
	// something's deeply wrong (the inbox-side stage 8 already
	// validated). Terminal-fail.
	env, err := federation.Unmarshal(row.EnvelopeJson)
	if err != nil {
		d.markFailed(ctx, row, "envelope re-parse failed: "+err.Error())
		return OutcomeFailed
	}

	// Find handler FIRST (#1569). Apply RevokeShare → Unshare
	// normalization per §12.5 #3 before lookup. A verb this
	// release does not apply is rejected as unsupported before
	// any peer, policy or decrypt work, so its reason is always
	// unsupported_activity and never a side effect of a later stage.
	verb := normalizeVerb(federation.ActivityType(row.ActivityType))
	handler, ok := d.registry[verb]
	if !ok {
		// No real handler: this release does not apply the verb.
		// Reject it as unsupported (#1569) — never processed, and
		// terminal, so it is not retried. envelope_json stays on
		// the row for diagnosis. An empty registry rejects every
		// verb; there is no "accept anything" default.
		if d.logger != nil {
			d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.unsupported_activity",
				slog.String("activity_type", row.ActivityType),
				slog.String("inbox_id", uuid.UUID(row.ID.Bytes).String()),
			)
		}
		if _, err := d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
			ID:           row.ID,
			RejectReason: ptrTo(string(federation.InboxStatusUnsupportedActivity)),
			LastError:    UnsupportedActivityMessage(row.ActivityType),
		}); err != nil {
			d.markFailed(ctx, row, "mark unsupported: "+err.Error())
			return OutcomeFailed
		}
		return OutcomeRejected
	}

	// Resolve peer (for handler context).
	peerID := uuid.UUID(row.PeerID.Bytes)
	peer, err := d.lookupPeer(ctx, peerID)
	if err != nil {
		d.markFailed(ctx, row, "peer lookup: "+err.Error())
		return OutcomeFailed
	}

	// #73: a peer blocked after the claim (its block skipped this claimed
	// row): the row is still not applied, refused as peer_disabled with the
	// local reason, before any decryption or receiver call. Only a block
	// does this: a paused peer's admitted rows are applied as before.
	if peer.Blocked {
		return d.rejectBlocked(ctx, row)
	}

	// §16.3: an archival-only verb (federation.ArchivalGated) stored while
	// the peer had archival-1 is refused with profile_not_negotiated once
	// its CURRENT stored intersection lacks the profile: terminal, before
	// any decryption, scheduling, fetch or receiver call.
	if federation.ArchivalGated(verb) && !slices.Contains(peer.Capabilities, federation.ProfileArchival1) {
		if _, err := d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
			ID:           row.ID,
			RejectReason: ptrTo(string(federation.InboxStatusProfileNotNegotiated)),
			LastError:    row.ActivityType + " is an archival-1 activity; the peer no longer has archival-1",
		}); err != nil {
			d.markFailed(ctx, row, "mark profile not negotiated: "+err.Error())
			return OutcomeFailed
		}
		return OutcomeRejected
	}

	// A profile-gated verb (#1571: aa:Share / aa:Unshare need
	// share-lifecycle-1) is unsupported for a peer whose CURRENT stored
	// intersection lacks the profile, even if a row was stored while it
	// had it: never applied, terminal. So is an archival-only verb whose
	// peer has archival-1 but not original-transfer-1.
	if !profileAllows(verb, peer.Capabilities) {
		if _, err := d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
			ID:           row.ID,
			RejectReason: ptrTo(string(federation.InboxStatusUnsupportedActivity)),
			LastError:    UnsupportedActivityMessage(row.ActivityType),
		}); err != nil {
			d.markFailed(ctx, row, "mark unsupported: "+err.Error())
			return OutcomeFailed
		}
		return OutcomeRejected
	}

	// Phase 1.22.I-h stage 3.5: receiver-side encryption policy
	// gate. Catches plaintext envelopes whose target object's
	// sensitivity tier mandates encryption. Defense in depth:
	// I-g's sender-side refusal is the primary enforcement;
	// this gate refuses to accept what a misbehaving sender
	// should never have sent. Pass-through when the gate isn't
	// wired (test fixtures) OR when the envelope already
	// arrived encrypted (the I-f decrypt stage below handles
	// the cryptographic side).
	if env.Encryption == nil {
		if err := d.checkInboundEncryptionPolicy(ctx, row); err != nil {
			if errors.Is(err, ErrEncryptionRequired) {
				d.markRejectedEncryptionRequired(ctx, row, env, peerID)
				return OutcomeRejected
			}
			// Non-sentinel error (DB hiccup in the lookup) —
			// fail the row so the next dispatch tick retries.
			d.markFailed(ctx, row, "encryption policy gate: "+err.Error())
			return OutcomeFailed
		}
	}

	// Phase 1.22.I-f stage 4: per-recipient decryption. When the
	// envelope arrived encrypted, unwrap + open it with the
	// recipient's key at the version the envelope names: the
	// current key, or a retained key still inside its grace window
	// after a rotation (#1581). Restoration of env.Extra makes the
	// rest of the pipeline (verb dispatch, handler, MarkInbox*)
	// indifferent to whether this envelope started encrypted.
	var wasEncrypted bool
	var decryptedWithKeyVersion *int32
	var openedFor int64
	if env.Encryption != nil {
		wasEncrypted = true
		decryptedVer, recipientRef, ok := d.tryDecryptInbound(ctx, row, env, peerID)
		if !ok {
			return OutcomeRejected
		}
		decryptedWithKeyVersion = &decryptedVer
		openedFor = recipientRef
	}

	// Invoke the handler.
	// #1580: the members against the activity's v1 schema, after
	// decryption so a sealed payload is checked like a plaintext one
	// (the handler stage 10a saw only its clear members). A refusal
	// marks the row rejected and applies nothing.
	applies := func(t federation.ActivityType) bool {
		_, ok := d.registry[normalizeVerb(t)]
		return ok && profileAllows(t, peer.Capabilities)
	}
	mc := MemberContext(peer.Capabilities, applies, d.localOrigin(ctx))
	mc.AssetFields = d.assetFields
	if err := federation.ValidateMembers(env, mc); err != nil {
		status, _ := MemberReason(err)
		if _, merr := d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
			ID:           row.ID,
			RejectReason: ptrTo(string(status)),
			LastError:    err.Error(),
		}); merr != nil {
			d.markFailed(ctx, row, "mark member rejection: "+merr.Error())
			return OutcomeFailed
		}
		return OutcomeRejected
	}

	// #73: the inbound policy for the peer, on the validated material
	// after any decryption and before any handler applies it
	// (peer_moderation.go). The peer's committed state is read by the
	// lookup above; the refusal is terminal and nothing is applied.
	if status := inboundPolicyRefusal(peer, env); status != "" {
		if _, merr := d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
			ID:           row.ID,
			RejectReason: ptrTo(string(status)),
			LastError:    policyMessage(status),
		}); merr != nil {
			d.markFailed(ctx, row, "mark policy refusal: "+merr.Error())
			return OutcomeFailed
		}
		return OutcomeRejected
	}

	// #1608: a successful authenticated open is passed on explicitly. The
	// handler's row says it arrived sealed (the column itself is written
	// only when the row is marked processed), and a sealed conversation
	// post record is decided against the evidence its receipt stored
	// (sealedPostAtDispatch) before any handler applies it.
	var (
		outcome       DispatchOutcome
		reason        federation.InboxStatus
		correlationID uuid.UUID
	)
	decided := false
	if wasEncrypted {
		row.WasEncrypted = true
		decided, outcome, reason, err = d.sealedPostAtDispatch(ctx, row, env, peerID, openedFor)
	}
	if !decided {
		outcome, reason, correlationID, err = handler(ctx, env, peerID, peer.InstanceURL, row)
	}
	switch outcome {
	case OutcomeProcessed:
		corr := pgtype.UUID{}
		if correlationID != (uuid.UUID{}) {
			corr = pgtype.UUID{Bytes: correlationID, Valid: true}
		}
		_, perr := d.pool.MarkInboxProcessed(ctx, MarkInboxProcessedParams{
			ID:                      row.ID,
			CorrelationActivityID:   corr,
			WasEncrypted:            wasEncrypted,
			DecryptedWithKeyVersion: decryptedWithKeyVersion,
		})
		if perr != nil {
			d.markFailed(ctx, row, "mark processed: "+perr.Error())
			return OutcomeFailed
		}
		return OutcomeProcessed

	case OutcomeRejected:
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		_, _ = d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
			ID:           row.ID,
			RejectReason: ptrTo(string(reason)),
			LastError:    errMsg,
		})
		return OutcomeRejected

	case OutcomeDeferred:
		// The handler recorded the wait; only the row's note changes.
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		_, _ = d.pool.db.Exec(ctx, `UPDATE federation_inbox SET last_error = $2, last_attempt_at = now(), updated_at = now()
			 WHERE id = $1 AND status = 'pending'`, row.ID, msg)
		return OutcomeDeferred
	default: // OutcomeFailed
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		// If attempts have hit the cap, terminal-fail.
		if row.DispatchAttempts+1 >= d.cfg.MaxAttempts {
			d.markFailed(ctx, row, errMsg)
		} else {
			_, _ = d.pool.MarkInboxAttemptFailed(ctx, MarkInboxAttemptFailedParams{
				ID:        row.ID,
				LastError: errMsg,
			})
		}
		return OutcomeFailed
	}
}

// encryptionKeyIDSuffix is the fragment the reference sender appends to
// an actor URI to name that actor's encryption key (outbox delivery:
// sender_key_id = env.Actor + "#encryption-key", recipient_key_id =
// the target user's actor URI + "#encryption-key").
const encryptionKeyIDSuffix = "#encryption-key"

// localActorPath is the path an actor document is served at below this
// instance's base URL: <base>/users/<username> (http/actor_document.go).
const localActorPath = "/users/"

// localRecipientUsername returns the username a recipient key id names
// when, and only when, the id is literally this instance's canonical
// encryption key id for that username (ADR 0105 O5b, #1581): base (the
// configured base URL with its trailing slashes trimmed, as the actor
// document is generated), then "/users/", then the username, then
// "#encryption-key". The username must be a valid actor segment, the
// same check the actor document applies, so it holds no slash, query,
// fragment or percent-escape. Nothing in the id is normalized: case,
// port, path and every other byte must already be exactly right.
func localRecipientUsername(base, keyID string) (string, bool) {
	prefix := base + localActorPath
	if base == "" || len(keyID) <= len(prefix)+len(encryptionKeyIDSuffix) ||
		!strings.HasPrefix(keyID, prefix) || !strings.HasSuffix(keyID, encryptionKeyIDSuffix) {
		return "", false
	}
	username := keyID[len(prefix) : len(keyID)-len(encryptionKeyIDSuffix)]
	if !ValidActorSegment(username) {
		return "", false
	}
	return username, true
}

// tryDecryptInbound runs the stage-4 decrypt branch. On success,
// repopulates env.Extra with the decrypted JSON object + returns
// (decryptedWithKeyVersion, the recipient account ref it was opened
// for, true). On failure, marks the row rejected with
// reject_reason=decrypt_failed + fires the
// federation.inbox.decrypt_failed audit + returns (0, 0, false).
//
// # Why this method, not a sequence inlined in dispatchOne
//
// Encrypted-envelope handling has distinct failure modes
// (recipient key id mismatch, recipient unresolvable, sender key id
// mismatch, sender key missing,
// sender key version unavailable, recipient key version unavailable,
// no key opened)
// and each maps to a different
// audit `reason` string + the same reject row. Pulling the orchestration out keeps dispatchOne's
// control flow readable.
//
// # Why decryption happens AFTER the peer lookup
//
// The audit row carries peerID metadata + the markRejected* paths
// need peer context for the operator dashboard. The dispatcher
// already has peer in scope by the time we get here; failing
// fast on peer-lookup is the sole reason that stage runs first.
//
// # Why env.Extra is restored from the plaintext
//
// The outbox-side EncryptActivityPayload sealed `json.Marshal(env.Extra)`
// (delivery.go §5–7). The receiver restoring env.Extra from the
// plaintext gives every downstream verb handler the same view it
// would have on a plaintext envelope — they don't need to know
// whether the row arrived encrypted. wasEncrypted is captured for
// the audit + the row's was_encrypted column; the handler stays
// indifferent.
func (d *Dispatcher) tryDecryptInbound(
	ctx context.Context,
	row FederationInbox,
	env *federation.Envelope,
	peerID uuid.UUID,
) (decryptedWithKeyVersion int32, recipientRef int64, ok bool) {
	block := env.Encryption

	// Steps 1 to 4 (the recipient key, the sender key id and version, the
	// open with exactly the declared recipient key version, and the
	// logical members) are the shared authenticated open (sealedOpener,
	// decrypt.go), which writes nothing. Each refusal is applied here as
	// before: a decrypt_failed row and audit with the same reason, key
	// version and row text, or invalid_member for a sealed payload that
	// repeats a member name.
	opened, fail := sealedOpener{
		recipientUserRef: d.recipientUserRef,
		senderEncKey:     d.senderEncKey,
		rawPool:          d.rawPool,
		localBaseURL:     d.localBaseURL,
	}.open(ctx, env)
	if fail != nil {
		if fail.invalidMember {
			_, _ = d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
				ID:           row.ID,
				RejectReason: ptrTo(string(federation.InboxStatusInvalidMember)),
				LastError:    fail.lastErr,
			})
			return 0, 0, false
		}
		if fail.logErr != nil && d.logger != nil {
			d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.recipient_key_lookup",
				slog.String("activity_id", env.ID),
				slog.String("err", fail.logErr.Error()),
			)
		}
		d.markRejectedDecryptFailed(ctx, row, env, peerID, block,
			fail.reason, fail.keyVersion, fail.lastErr)
		return 0, 0, false
	}

	// Restore env.Extra from the opened payload so every downstream verb
	// handler sees the same view it would on a plaintext envelope; only an
	// authenticated open installs members.
	env.Extra = opened.extra
	env.Encryption = nil // handlers don't need to re-check

	// 5. Audit happy-path.
	if d.audit != nil {
		d.audit.FederationInboxDecrypted(
			ctx, nil,
			peerID.String(),
			string(env.Type),
			env.ID,
			block.SenderKeyVersion,
			opened.keyVersion,
			opened.attempts,
		)
	}

	return opened.keyVersion, opened.recipientRef, true
}

// markRejectedDecryptFailed transitions the inbox row to
// status=rejected with reject_reason=decrypt_failed + fires the
// federation.inbox.decrypt_failed audit. Both writes are
// best-effort; the dispatcher can't recover from a DB failure on
// the rejection path either.
func (d *Dispatcher) markRejectedDecryptFailed(
	ctx context.Context,
	row FederationInbox,
	env *federation.Envelope,
	peerID uuid.UUID,
	block *federation.EncryptionBlock,
	reason string,
	recipientKeyVersionAttempted int32,
	lastErr string,
) {
	rejectReason := string(federation.InboxStatusDecryptFailed)
	_, _ = d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
		ID:           row.ID,
		RejectReason: &rejectReason,
		LastError:    lastErr,
	})
	if d.audit != nil {
		var senderKeyVersion int32
		if block != nil {
			senderKeyVersion = block.SenderKeyVersion
		}
		d.audit.FederationInboxDecryptFailed(
			ctx, nil,
			peerID.String(),
			string(env.Type),
			env.ID,
			reason,
			senderKeyVersion,
			recipientKeyVersionAttempted,
		)
	}
	if d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.decrypt_failed",
			slog.String("inbox_id", uuid.UUID(row.ID.Bytes).String()),
			slog.String("activity_id", env.ID),
			slog.String("reason", reason),
			slog.String("err", lastErr),
		)
	}
}

// markRejectedEncryptionRequired transitions the inbox row to
// status=rejected with reject_reason=encryption_required + fires
// the federation.inbox.encryption_required_rejected audit. Fires
// when the receiver-side policy gate (1.22.I-h) catches a
// plaintext envelope targeting an object whose sensitivity tier
// mandates encryption.
//
// Mirrors markRejectedDecryptFailed shape; distinct reject_reason
// + audit event so operators grepping the audit feed can
// distinguish "sender ignored the I-g refusal policy" from
// "decrypt branch failed for any reason."
func (d *Dispatcher) markRejectedEncryptionRequired(
	ctx context.Context,
	row FederationInbox,
	env *federation.Envelope,
	peerID uuid.UUID,
) {
	rejectReason := string(federation.InboxStatusEncryptionRequired)
	_, _ = d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
		ID:           row.ID,
		RejectReason: &rejectReason,
		LastError:    "receiver-side policy gate: plaintext envelope but target requires encryption",
	})
	if d.audit != nil {
		var objectKind string
		if row.ObjectKind != nil {
			objectKind = *row.ObjectKind
		}
		d.audit.FederationInboxEncryptionRequiredRejected(
			ctx, nil,
			peerID.String(),
			string(env.Type),
			env.ID,
			objectKind,
		)
	}
	if d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.encryption_required_rejected",
			slog.String("inbox_id", uuid.UUID(row.ID.Bytes).String()),
			slog.String("activity_id", env.ID),
			slog.String("sender_actor", env.Actor),
		)
	}
}

// blockedReason is the local last_error of a stored row of a blocked peer
// that was never applied (the block's own retirement writes the same).
const blockedReason = "peer blocked: an activity admitted before the block was not applied"

// claimRow is the dispatch boundary of a persistent block (#73). It begins
// a transaction that holds the row's dispatch lock (LockInboxDispatch) and
// reads, after taking it, the row's committed status and its peer's block
// (GetInboxDispatchState). The transaction holds no row lock and writes
// nothing; release ends it, after the row's outcome is written.
//
//   - Lock held elsewhere (another dispatcher, or a block retiring the
//     row): deferred, nothing written; a later tick reads it again.
//   - The row is no longer pending (a block retired it, or another
//     dispatcher settled it): deferred, nothing written, so a retired row
//     is never applied nor rejected twice, also when it was listed before
//     the block. For a row not listed by RunOnce (listed false, the
//     DispatchRow test path) only a row a block retired (rejected,
//     peer_disabled) counts as settled.
//   - Its peer is blocked: rejected once, with the local blocked reason.
//   - Otherwise the dispatch begins (proceed). A block that commits while
//     it runs skips this row: its dispatch already began, and it finishes.
func (d *Dispatcher) claimRow(ctx context.Context, row FederationInbox, listed bool) (release func(), outcome DispatchOutcome, proceed bool) {
	settled := func(st GetInboxDispatchStateRow) bool {
		if listed {
			return st.Status != "pending"
		}
		return st.Status == "rejected" && st.RejectReason != nil && *st.RejectReason == string(federation.InboxStatusPeerDisabled)
	}
	beginner, ok := d.pool.db.(interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	})
	if !ok {
		// Not a pool (a caller's transaction): no claim to take, but the
		// committed state is still read.
		st, err := d.pool.GetInboxDispatchState(ctx, row.ID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, OutcomeDeferred, false
		case err != nil:
			return nil, OutcomeFailed, false
		case settled(st):
			return nil, OutcomeDeferred, false
		case st.Blocked:
			return nil, d.rejectBlocked(ctx, row), false
		}
		return func() {}, 0, true
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		d.logClaimRow(ctx, row, "begin", err)
		return nil, OutcomeFailed, false
	}
	release = func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }
	q := d.pool.WithTx(tx)
	held, err := q.LockInboxDispatch(ctx, row.ID)
	if err != nil {
		release()
		d.logClaimRow(ctx, row, "lock", err)
		return nil, OutcomeFailed, false
	}
	if !held {
		release()
		return nil, OutcomeDeferred, false
	}
	st, err := q.GetInboxDispatchState(ctx, row.ID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		release()
		return nil, OutcomeDeferred, false
	case err != nil:
		release()
		d.logClaimRow(ctx, row, "read", err)
		return nil, OutcomeFailed, false
	case settled(st):
		release()
		return nil, OutcomeDeferred, false
	case st.Blocked:
		out := d.rejectBlocked(ctx, row)
		release()
		return nil, out, false
	}
	return release, 0, true
}

// rejectBlocked records a pending row of a blocked peer as rejected,
// peer_disabled with the local blocked reason, never applied (#73).
func (d *Dispatcher) rejectBlocked(ctx context.Context, row FederationInbox) DispatchOutcome {
	if _, err := d.pool.MarkInboxRejected(ctx, MarkInboxRejectedParams{
		ID:           row.ID,
		RejectReason: ptrTo(string(federation.InboxStatusPeerDisabled)),
		LastError:    blockedReason,
	}); err != nil {
		d.markFailed(ctx, row, "mark peer blocked: "+err.Error())
		return OutcomeFailed
	}
	if d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelInfo, "inbox.dispatcher.peer_blocked",
			slog.String("inbox_id", uuid.UUID(row.ID.Bytes).String()),
			slog.String("peer_id", uuid.UUID(row.PeerID.Bytes).String()),
		)
	}
	return OutcomeRejected
}

func (d *Dispatcher) logClaimRow(ctx context.Context, row FederationInbox, stage string, err error) {
	if d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.claim.error",
			slog.String("inbox_id", uuid.UUID(row.ID.Bytes).String()),
			slog.String("stage", stage),
			slog.String("err", err.Error()),
		)
	}
}

func (d *Dispatcher) markFailed(ctx context.Context, row FederationInbox, msg string) {
	_, _ = d.pool.MarkInboxFailedTerminal(ctx, MarkInboxFailedTerminalParams{
		ID:        row.ID,
		LastError: msg,
	})
	if d.logger != nil {
		d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.terminal_failed",
			slog.String("inbox_id", uuid.UUID(row.ID.Bytes).String()),
			slog.String("err", msg),
		)
	}
}

// Errors a per-verb handler may surface. These map back to
// §12.1 reject reasons at the dispatch layer; the handler
// returns OutcomeRejected with the typed reason + an optional
// error for the audit message.
var (
	ErrUnsharedObject = errors.New("inbox: object not shared with sender")
	ErrInvalidPayload = errors.New("inbox: envelope payload not valid for verb")
)

func ptrTo[T any](v T) *T { return &v }

// keep encoding/json import live for handler files that
// might unmarshal payloads in the same package.
var _ = json.Unmarshal
