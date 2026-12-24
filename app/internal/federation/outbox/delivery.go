// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Delivery worker per the 1.22.D design proposal §3.3-§3.4.
// Phase 1.22.D-b-4.
//
// # Lifecycle
//
// Single goroutine; ticker-driven (default 5s). Per tick:
//
//   1. ListDueOutbox(BatchSize) — partial index keeps the
//      working set bounded.
//   2. Group by peer (HTTP/2 keep-alive friendliness).
//   3. For each row: rebuild envelope from activities ledger
//      → sign HTTP-Sig with instance Ed25519 key → POST to
//      peer's /federation/inbox.
//   4. 2xx → status='sent'; 4xx (non-retryable except 429) →
//      status='failed', last_error the status and, when the body
//      names a recognized §12.1 reason, that code (#73, never the
//      peer's message); 5xx / 429 / timeout → bump attempts +
//      schedule next_attempt_at per §3.4 backoff schedule.
//
// # Backoff schedule (§3.4)
//
// Attempt 1 → instant (queued at NOW())
// Attempt 2 → +30s
// Attempt 3 → +5min
// Attempt 4 → +1h
// Attempt 5 → +6h
// > 5      → status='failed'
//
// # HTTP/2 connection reuse
//
// MaxIdleConnsPerHost raised from default 2 → 10 so 100
// parallel POSTs to one peer share one TLS handshake (HPACK
// header compression amortises across the multiplexed stream).
//
// # Batching defers to b-5
//
// Per-peer batching via the new /federation/inbox/batch endpoint
// lands in 1.22.D-b-5. Until then, delivery is one POST per
// outbox row.

package outbox

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/httpsig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/userkeys"
)

// DeliveryConfig controls the worker's cadence + HTTP client.
type DeliveryConfig struct {
	// Interval is the ticker-backstop period. The primary wake
	// signal is LISTEN/NOTIFY on federation_outbox INSERT per
	// migration 00001; the ticker catches missed notifications
	// under load. Default 30s per 1.22.D-b-6 G1 — same
	// "correctness backstop only" pattern as the dispatchers.
	Interval time.Duration

	// BatchSize per tick. Default 100.
	BatchSize int32

	// RequestTimeout per POST. Default 10s per design §5.5 Q2.
	RequestTimeout time.Duration

	// MaxIdleConnsPerHost for the HTTP/2 transport. Default 10
	// so 100 parallel POSTs to one peer share one TLS handshake.
	MaxIdleConnsPerHost int
}

// DefaultDeliveryConfig returns the boot defaults.
//
// Interval = 30s matches the gold-standard correctness-backstop
// pattern locked in by 1.22.D-b-6 G1. The actual responsiveness
// comes from LISTEN/NOTIFY on federation_outbox INSERT;
// production p99 end-to-end is sub-1s in the happy path.
func DefaultDeliveryConfig() DeliveryConfig {
	return DeliveryConfig{
		Interval:            30 * time.Second,
		BatchSize:           100,
		RequestTimeout:      10 * time.Second,
		MaxIdleConnsPerHost: 10,
	}
}

// HTTPSigner is the contract the delivery worker uses to sign
// outbound POSTs. Boot wires it to a closure over
// identity.Identity that calls httpsig.SignAndAttach with the
// instance's Ed25519 key. Keeps the private key encapsulated
// in the identity package; no other code touches the raw key.
type HTTPSigner interface {
	Sign(req *http.Request, body []byte) error
	KeyID() string // returned for the federation_outbox.delivered_with_key_id audit column
}

// PeerInfo is the subset of peer.Peer the delivery worker
// needs. Boot wires it via a closure over peer.Registry.ByID
// (mirrors the inbox dispatcher's peerLookup pattern).
type PeerInfo struct {
	ID          uuid.UUID
	InstanceURL string
	Enabled     bool
	Connected   bool
	// Blocked is an administrator's block (#73). A blocked peer is never
	// Enabled, so the delivery gate already stops it; Blocked only gives
	// the stop its own local reason.
	Blocked bool
}

// undeliverableReason is the local last_error of a row whose peer may
// not receive it at delivery time: blocked (#73), or disabled or not
// connected.
func undeliverableReason(p PeerInfo) string {
	if p.Blocked {
		return "peer blocked at delivery time"
	}
	return "peer disabled or not connected at delivery time"
}

// PeerLookup resolves PeerInfo by id at delivery time.
type PeerLookup func(ctx context.Context, peerID uuid.UUID) (PeerInfo, error)

// PeerSupportsE2EFunc reports whether a peer has negotiated
// end-to-end encryption support. Phase 1.22.I-e; wired by boot
// to peer.Registry.ByID + Capabilities.SupportsE2E. Nil-safe.
type PeerSupportsE2EFunc func(ctx context.Context, peerID uuid.UUID) bool

// RecipientEncKeyFunc returns the recipient actor's current
// encryption public key (32 bytes) + version number for the
// EncryptionBlock.RecipientKeyVersion field. Phase 1.22.I-e;
// wired by boot to federation/remote.Handler.GetEncryptionKey.
// Returns a typed error when the cache miss can't be resolved;
// the dispatcher logs + falls through to plaintext.
type RecipientEncKeyFunc func(ctx context.Context, actorURI string) (pubBytes []byte, version int32, err error)

// Worker is the delivery worker.
type Worker struct {
	cfg        DeliveryConfig
	pool       *pgxpool.Pool
	q          *Queries
	signer     HTTPSigner
	lookupPeer PeerLookup
	http       *http.Client
	logger     *slog.Logger

	// 1.22.I-e per-recipient encryption hooks. All nil-safe.
	// When the capability or key hook is unwired nothing is
	// encrypted: public / team rows go in plaintext and rows whose
	// tier requires encryption are refused (ChoosePathFor).
	peerSupportsE2E PeerSupportsE2EFunc
	recipientEncKey RecipientEncKeyFunc
	audit           *audit.Recorder

	// actorSigningKey supplies the emitting actor's Ed25519 private
	// key (#1526). Required: with it unwired no envelope is signed,
	// so none is sent.
	actorSigningKey ActorSigningKeyFunc

	// currentSensitivity re-reads the object's tier just before
	// each POST (#1525); see effectiveSensitivity. nil-safe: when
	// unwired only the tier stamped at dispatch is used.
	currentSensitivity SensitivityLookup

	// assetVersionMember builds an aa:AssetVersion's aa:asset member at
	// send time (#1574). Unwired, no aa:AssetVersion is sent.
	assetVersionMember AssetVersionMemberFunc
	// assetFlagUpdateMember builds an asset Update's aa:asset member at
	// send time (#1575, assetsend.Source.FlagUpdateMember).
	assetFlagUpdateMember AssetVersionMemberFunc
	// assetWithdrawalMember builds an asset Delete's aa:tombstone member
	// at send time (#1575).
	assetWithdrawalMember AssetVersionMemberFunc
	// assetMetadataUpdateMembers builds a metadata Update's aa:asset and
	// aa:metadata at send time (#1577,
	// assetsend.Source.MetadataUpdateMembers). Unwired, no metadata
	// Update is sent.
	assetMetadataUpdateMembers AssetMetadataUpdateMembersFunc
	// assetFieldsUpdateMembers builds a fields Update's aa:asset and
	// aa:fields (#1776, assetsend.Source.FieldsUpdateMembers). Unwired, no
	// fields Update is sent.
	assetFieldsUpdateMembers AssetFieldsUpdateMembersFunc
	// assetProvenanceMember builds an aa:Provenance's aa:event at send time
	// from the origin's transfer event (#1577, assetsend.Source.
	// ProvenanceMember). Unwired, no aa:Provenance is sent.
	assetProvenanceMember AssetVersionMemberFunc
	// conversationMembers builds the conversation-1 members of one
	// delivery (#1608, §16.8). nil sends every activity as before.
	conversationMembers ConversationMembersFunc
	// canvasAnnotationCheck rechecks a canvas annotation before each
	// attempt (#1578, receivedassets.AnnotationSendCheck). Unwired, no
	// canvas annotation is sent.
	canvasAnnotationCheck CanvasAnnotationCheckFunc

	// wake is signalled by the LISTEN goroutine on every
	// federation_outbox_pending notification. Buffered=1 so the
	// LISTEN never blocks; main loop drains extras before
	// re-entering the scan to coalesce bursts. Per 1.22.D-b-6
	// G1: end-to-end p99 sub-1s is the contract; LISTEN is the
	// primary signal, ticker is correctness backstop only.
	wake chan struct{}

	mu      sync.Mutex
	running bool
}

// SetPeerSupportsE2E wires the per-recipient capability check.
// Call once at boot AFTER the peer registry is constructed.
// Idempotent; passing nil disables the encryption gate.
func (w *Worker) SetPeerSupportsE2E(f PeerSupportsE2EFunc) { w.peerSupportsE2E = f }

// SetRecipientEncKey wires the recipient pubkey lookup. Call
// once at boot. Idempotent; passing nil disables encryption
// (the gate would have to soft-fail anyway, so the cleaner
// thing is to skip the whole path).
func (w *Worker) SetRecipientEncKey(f RecipientEncKeyFunc) { w.recipientEncKey = f }

// ActorSigningKeyFunc returns the PEM-encoded Ed25519 private key
// to sign an envelope emitted by local user actorUserRef under
// actorURI (#1526). Boot wires it to the users package: it mints the
// key on first use and refuses an actorURI that is not the user's
// current actor URI. The Worker zeroes the returned bytes after
// signing.
type ActorSigningKeyFunc func(ctx context.Context, actorUserRef int64, actorURI string) (privPEM []byte, err error)

// ErrActorSigningUnavailable wraps every reason an envelope could not
// be signed. Such an envelope is never sent.
var ErrActorSigningUnavailable = errors.New("outbox: actor signing key unavailable")

// SetActorSigningKey wires the per-actor signing key source (#1526).
// Required in production; see ActorSigningKeyFunc.
func (w *Worker) SetActorSigningKey(f ActorSigningKeyFunc) { w.actorSigningKey = f }

// SetSensitivityLookup wires the delivery-time sensitivity
// recheck (#1525). Boot passes the same lookup the dispatcher
// stamps rows with. The Worker sends at the stricter of the
// stamped tier and the object's current tier, so a change made
// after dispatch can raise the protection of a queued row but
// never lower it. nil-safe (stamped tier only).
func (w *Worker) SetSensitivityLookup(f SensitivityLookup) { w.currentSensitivity = f }

// AssetVersionMemberFunc returns the aa:asset member of one
// aa:AssetVersion delivery of activity activityID to peerID, whose
// activity object is objectURI and local record payload (#1574). An error
// wrapping federation.ErrNotFederated refuses the delivery for good; one
// wrapping federation.ErrWaitingForDelivery defers it without counting an
// attempt; any other error retries it under the usual backoff. Boot wires
// assetsend.Source.Member.
type AssetVersionMemberFunc func(ctx context.Context, activityID, peerID uuid.UUID, objectURI string, payload []byte) (json.RawMessage, error)

// SetAssetVersionMember wires the aa:AssetVersion member source (#1574).
func (w *Worker) SetAssetVersionMember(f AssetVersionMemberFunc) { w.assetVersionMember = f }

// SetAssetWithdrawalMember wires the source of an asset Delete's
// aa:tombstone member (#1575), with the same contract as the aa:asset
// source. Boot wires assetsend.Source.Tombstone.
func (w *Worker) SetAssetWithdrawalMember(f AssetVersionMemberFunc) { w.assetWithdrawalMember = f }

// SetAssetFlagUpdateMember wires the source of an asset Update's aa:asset
// member (#1575), with the same contract as the aa:asset source. Boot
// wires assetsend.Source.FlagUpdateMember.
func (w *Worker) SetAssetFlagUpdateMember(f AssetVersionMemberFunc) { w.assetFlagUpdateMember = f }

// AssetMetadataUpdateMembersFunc returns the aa:asset and aa:metadata
// members of one metadata Update delivery (#1577), with the same inputs
// and error contract as AssetVersionMemberFunc. Boot wires
// assetsend.Source.MetadataUpdateMembers.
type AssetMetadataUpdateMembersFunc func(ctx context.Context, activityID, peerID uuid.UUID, objectURI string, payload []byte) (asset, metadata json.RawMessage, err error)

// SetAssetProvenanceMember wires the aa:Provenance aa:event source (#1577).
func (w *Worker) SetAssetProvenanceMember(f AssetVersionMemberFunc) { w.assetProvenanceMember = f }

// AssetFieldsUpdateMembersFunc returns the aa:asset and aa:fields members
// of one fields Update delivery to peerID, or the reason not to send it now
// (ErrNotReady) or ever (federation.ErrNotFederated). Production wires
// assetsend.Source.FieldsUpdateMembers.
type AssetFieldsUpdateMembersFunc func(ctx context.Context, activityID, peerID uuid.UUID, objectURI string, payload []byte) (asset, fields json.RawMessage, err error)

// SetAssetFieldsUpdateMembers wires the source of a fields Update's
// members (#1776).
func (w *Worker) SetAssetFieldsUpdateMembers(f AssetFieldsUpdateMembersFunc) {
	w.assetFieldsUpdateMembers = f
}

// SetAssetMetadataUpdateMembers wires the source of a metadata Update's
// members (#1577).
func (w *Worker) SetAssetMetadataUpdateMembers(f AssetMetadataUpdateMembersFunc) {
	w.assetMetadataUpdateMembers = f
}

// ConversationMembersFunc returns a delivery's payload with its
// conversation-1 members (#1608), or unchanged. Boot wires
// ConversationSource.Members.
//
// recipientActor is the outbox row's own recipient (its target_user_url,
// "" for the peer as a whole), passed by buildEnvelope for single and
// batch delivery alike: a named (user-bound) post record is built only for
// the exact recipient of the association it is sent under (#1608).
//
// outboxID is that row's id, so a conversation-1 route is read for exactly
// the row it is linked to (#1608, 00124): one activity may be queued to
// one peer under several shares.
type ConversationMembersFunc func(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipientActor string, t federation.ActivityType, objectKind, objectURI string, payload []byte) ([]byte, error)

// SetConversationMembers wires the conversation-1 member source (#1608).
func (w *Worker) SetConversationMembers(f ConversationMembersFunc) { w.conversationMembers = f }

// SetAudit wires the audit recorder for federation.emission.encrypted
// + federation.emission.skipped(reason=recipient_key_unfetchable).
// nil-safe (the gate works without audit, just with no observability).
func (w *Worker) SetAudit(rec *audit.Recorder) { w.audit = rec }

// ErrTestRecipientKeyMissing is a sentinel the integration test
// suite returns from its synthetic RecipientEncKey hook when
// modelling a cache miss. Not surfaced from production code
// paths; exported so tests in outbox_test can reference it.
var ErrTestRecipientKeyMissing = errors.New("outbox: recipient key not available (test sentinel)")

// NewWorker constructs the delivery worker. The HTTP client is
// built here with the HTTP/2 + connection-pool defaults so
// callers don't have to know the underlying transport details.
func NewWorker(
	cfg DeliveryConfig,
	pool *pgxpool.Pool,
	signer HTTPSigner,
	lookupPeer PeerLookup,
	logger *slog.Logger,
) *Worker {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 10 * time.Second
	}
	if cfg.MaxIdleConnsPerHost <= 0 {
		cfg.MaxIdleConnsPerHost = 10
	}
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: cfg.MaxIdleConnsPerHost,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &Worker{
		cfg:        cfg,
		pool:       pool,
		q:          New(pool),
		signer:     signer,
		lookupPeer: lookupPeer,
		http: &http.Client{
			Transport: transport,
			Timeout:   cfg.RequestTimeout,
		},
		logger: logger,
		wake:   make(chan struct{}, 1),
	}
}

// Run blocks until ctx is cancelled. Safe to call once per
// process; subsequent calls log + return.
func (w *Worker) Run(ctx context.Context) {
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		if w.logger != nil {
			w.logger.Warn("outbox.delivery: Run called more than once")
		}
		return
	}
	w.running = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.running = false
		w.mu.Unlock()
	}()

	if w.logger != nil {
		w.logger.LogAttrs(ctx, slog.LevelInfo, "outbox.delivery.start",
			slog.Duration("interval", w.cfg.Interval),
			slog.Int("batch_size", int(w.cfg.BatchSize)),
		)
	}

	// LISTEN goroutine — primary wake signal per 1.22.D-b-6 G1.
	// Survives connection blips via the inner reconnect loop.
	go w.listenLoop(ctx)

	// Drain at boot.
	w.RunOnce(ctx)

	t := time.NewTicker(w.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.RunOnce(ctx)
		case <-w.wake:
			drainDeliveryWake(w.wake)
			w.RunOnce(ctx)
		}
	}
}

// listenLoop arms LISTEN federation_outbox_pending on a
// dedicated connection. On notify, signals w.wake. Survives
// connection blips via the outer reconnect loop. Per
// 1.22.D-b-6 G1: this is the load-bearing latency primitive —
// without LISTEN, the ticker (30s default) sets the worst-
// case latency.
func (w *Worker) listenLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if err := w.listenOnce(ctx); err != nil && w.logger != nil {
			w.logger.LogAttrs(ctx, slog.LevelWarn, "outbox.delivery.listen.error",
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

func (w *Worker) listenOnce(ctx context.Context) error {
	conn, err := w.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN federation_outbox_pending"); err != nil {
		return err
	}
	for {
		if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
			return err
		}
		select {
		case w.wake <- struct{}{}:
		default: // already pending; coalesce
		}
	}
}

func drainDeliveryWake(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// RunOnce processes a single batch of due rows. Exported so
// tests can drive deterministically.
//
// Per-peer batching per spec §10.4 + design §3.10: rows are
// grouped by peer_id; per peer with >1 row we POST the batch to
// /federation/inbox/batch in one signed request. Solo activity →
// singleton POST to /federation/inbox (no batching overhead).
func (w *Worker) RunOnce(ctx context.Context) (sent, failed, deferred int) {
	rows, err := w.q.ListDueOutbox(ctx, w.cfg.BatchSize)
	if err != nil {
		w.logErr(ctx, "outbox.delivery.list.error", err)
		return 0, 0, 0
	}
	if len(rows) == 0 {
		return 0, 0, 0
	}

	// Group by peer for the batched-POST optimisation.
	byPeer := make(map[uuid.UUID][]FederationOutbox, 4)
	for i := range rows {
		pid := uuid.UUID(rows[i].PeerID.Bytes)
		byPeer[pid] = append(byPeer[pid], rows[i])
	}

	refused := 0
	// The outbox rows this round marked sent (#1574: releaseAnnouncements).
	var sentRows []pgtype.UUID
	for _, peerRows := range byPeer {
		if len(peerRows) == 1 {
			// Solo activity — singleton POST.
			switch w.deliverOne(ctx, peerRows[0]) {
			case deliveryOutcomeSent:
				sent++
				sentRows = append(sentRows, peerRows[0].ID)
			case deliveryOutcomeFailedTerminal:
				failed++
			case deliveryOutcomeFailedTransient:
				deferred++
			case deliveryOutcomeSettled:
				// Already settled before this acknowledgement: counted
				// by the attempt that settled it.
			case deliveryOutcomeRefused:
				// Phase 1.22.I-g policy refusal — already
				// audited + status='refused' on the row. Track
				// separately so the tick log distinguishes
				// "blocked by policy" from delivery failures;
				// not surfaced in the (sent, failed, deferred)
				// return for backwards-compat with the test
				// harness signature.
				refused++
			}
		} else {
			// Batched POST. The receiver returns 200 with per-
			// envelope status; we transition each row
			// individually based on its result.
			s, f, d := w.deliverBatched(ctx, peerRows, &sentRows)
			sent += s
			failed += f
			deferred += d
		}
	}

	if w.logger != nil {
		w.logger.LogAttrs(ctx, slog.LevelInfo, "outbox.delivery.tick",
			slog.Int("sent", sent),
			slog.Int("failed", failed),
			slog.Int("deferred", deferred),
			slog.Int("refused", refused),
		)
	}
	if len(sentRows) > 0 {
		w.releaseAnnouncements(ctx, sentRows)
	}
	return sent, failed, deferred
}

// releaseAnnouncements makes an aa:AssetVersion due now when the aa:Share
// it waits for (#1574, assetsend) is one of the outbox rows THIS round
// sent (sentRows): the share went to that peer just now. Its delivery,
// built while that aa:Share was still queued (they are often in the same
// batch), was held back only for it: Source.Member checks the share
// before anything else, so an announcement whose aa:Share was not sent
// yet cannot have been deferred for its version or a transfer. A
// deferral recorded after the aa:Share was sent (a draft version, a
// transient failure) is never touched: no other send, now or later,
// moves it. This only brings an attempt forward, it adds none.
//
// The same holds one step later for an asset's withdrawal (#1575): a
// Delete of an asset waits only while an announcement of that asset to
// that peer is queued (assetsend Source.Tombstone), and checks that before
// anything else, so it is released the same way when an announcement of
// that asset to that peer is sent.
func (w *Worker) releaseAnnouncements(ctx context.Context, sentRows []pgtype.UUID) {
	tag, err := w.pool.Exec(ctx, `
		UPDATE federation_outbox o SET next_attempt_at = now(), updated_at = now()
		  FROM activities a, federation_outbox s
		 WHERE s.id = ANY($1::uuid[]) AND s.status = 'sent'
		   AND o.status = 'queued' AND o.next_attempt_at > now() AND o.peer_id = s.peer_id
		   AND a.id = o.activity_id
		   AND ((a.activity_type = 'aa:AssetVersion' AND a.payload->>'share_activity_id' = s.activity_id::text)
		     OR (a.activity_type = 'Delete' AND a.object_kind = 'asset' AND EXISTS (
		         SELECT 1 FROM activities sa
		          WHERE sa.id = s.activity_id AND sa.activity_type = 'aa:AssetVersion'
		            AND sa.object_kind = 'asset' AND sa.object_local_id = a.object_local_id)))`, sentRows)
	if err != nil {
		w.logErr(ctx, "outbox.delivery.release_announcements.error", err)
		return
	}
	if tag.RowsAffected() > 0 {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

// deliverBatched POSTs N outbox rows for the SAME peer in one
// /federation/inbox/batch request. The receiver returns a
// per-envelope results array; we transition each row based on
// its individual status.
//
// Caps at 50 envelopes per batch per spec §10.4; if peerRows
// has more than 50 we split into multiple batched POSTs.
//
// #1608 (00124): one activity may have several rows to one peer (one per
// conversation share). The receiver answers a batch per activity id, so
// two rows of one activity never share a request: each is acknowledged by
// its own result (batchChunks).
func (w *Worker) deliverBatched(ctx context.Context, peerRows []FederationOutbox, sentRows *[]pgtype.UUID) (sent, failed, deferred int) {
	const batchCap = 50
	for _, chunk := range batchChunks(peerRows, batchCap) {
		s, f, d := w.deliverOneBatch(ctx, chunk, sentRows)
		sent += s
		failed += f
		deferred += d
	}
	return sent, failed, deferred
}

// batchChunks splits one peer's rows, in their queue order, into batches
// of at most limit rows in which no activity id repeats: a row whose
// activity is already in the current batch, or a full batch, starts the
// next one.
func batchChunks(rows []FederationOutbox, limit int) [][]FederationOutbox {
	var out [][]FederationOutbox
	var cur []FederationOutbox
	seen := map[[16]byte]bool{}
	for _, row := range rows {
		if len(cur) == limit || seen[row.ActivityID.Bytes] {
			out = append(out, cur)
			cur, seen = nil, map[[16]byte]bool{}
		}
		cur = append(cur, row)
		seen[row.ActivityID.Bytes] = true
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// deliverOneBatch POSTs a single batch of up to 50 outbox rows
// to /federation/inbox/batch on the shared peer.
func (w *Worker) deliverOneBatch(ctx context.Context, rows []FederationOutbox, sentRows *[]pgtype.UUID) (sent, failed, deferred int) {
	if len(rows) == 0 {
		return 0, 0, 0
	}
	peerID := uuid.UUID(rows[0].PeerID.Bytes)
	peer, err := w.lookupPeer(ctx, peerID)
	if err != nil {
		for _, row := range rows {
			w.markAttemptFailed(ctx, row, fmt.Errorf("peer lookup: %w", err))
			deferred++
		}
		return
	}
	if !peer.Enabled || !peer.Connected {
		for _, row := range rows {
			_, _ = w.q.MarkOutboxFailedTerminal(ctx, MarkOutboxFailedTerminalParams{
				ID:        row.ID,
				LastError: undeliverableReason(peer),
			})
			failed++
		}
		return
	}

	// Build the batch body. activity_uri → outbox row id so we
	// can look up the right row when the per-envelope result
	// arrives.
	envelopes := make([]json.RawMessage, 0, len(rows))
	uriToRow := make(map[string]FederationOutbox, len(rows))
	// #1608: the ids whose envelope, in this request, carries aa:post.
	uriProjected := make(map[string]bool, len(rows))
	for _, row := range rows {
		recipientActorURI := ""
		if row.TargetUserUrl != nil {
			recipientActorURI = *row.TargetUserUrl
		}
		env, projected, err := w.buildEnvelope(ctx,
			uuid.UUID(row.ActivityID.Bytes),
			uuid.UUID(row.ID.Bytes),
			uuid.UUID(row.PeerID.Bytes),
			recipientActorURI,
			row.Sensitivity,
		)
		if errors.Is(err, ErrEmissionRefused) {
			// Phase 1.22.I-g: tryEncryptFor already marked the
			// row refused + audited. Skip the per-row batch
			// without counting as deferred — refusal is a
			// successful decision, not a delivery failure.
			continue
		}
		if errors.Is(err, federation.ErrNotFederated) {
			w.markNotFederated(ctx, row, err)
			failed++
			continue
		}
		if errors.Is(err, federation.ErrWaitingForDelivery) {
			w.markWaiting(ctx, row, err)
			deferred++
			continue
		}
		if err != nil {
			w.markAttemptFailed(ctx, row, fmt.Errorf("rebuild envelope: %w", err))
			deferred++
			continue
		}
		// Envelope.Marshal (not json.Marshal) — Extra would be
		// dropped by reflection-based JSON; see deliverOne for
		// the longer note.
		b, err := env.Marshal()
		if err != nil {
			if projected {
				w.snapshotNotStored(ctx, row) // #1608: never sent
			}
			w.markAttemptFailed(ctx, row, fmt.Errorf("marshal envelope: %w", err))
			deferred++
			continue
		}
		envelopes = append(envelopes, b)
		uriToRow[env.ID] = row
		if projected {
			uriProjected[env.ID] = true
		}
	}
	if len(envelopes) == 0 {
		return
	}

	// #1608: the request below is never sent on these errors, so no
	// snapshot an envelope of it carries was stored.
	unsent := func() {
		for uri, row := range uriToRow {
			if uriProjected[uri] {
				w.snapshotNotStored(ctx, row)
			}
		}
	}
	batchBody, err := json.Marshal(map[string]any{"envelopes": envelopes})
	if err != nil {
		unsent()
		for _, row := range uriToRow {
			w.markAttemptFailed(ctx, row, fmt.Errorf("marshal batch: %w", err))
			deferred++
		}
		return
	}

	endpoint := strings.TrimRight(peer.InstanceURL, "/") + "/federation/inbox/batch"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(batchBody))
	if err != nil {
		unsent()
		for _, row := range uriToRow {
			w.markAttemptFailed(ctx, row, fmt.Errorf("build request: %w", err))
			deferred++
		}
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if err := w.signer.Sign(req, batchBody); err != nil {
		unsent()
		for _, row := range uriToRow {
			w.markAttemptFailed(ctx, row, fmt.Errorf("sign: %w", err))
			deferred++
		}
		return
	}

	resp, err := w.http.Do(req)
	if err != nil {
		for _, row := range uriToRow {
			w.markAttemptFailed(ctx, row, fmt.Errorf("POST %s: %w", endpoint, err))
			deferred++
		}
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	// Top-level HTTP failure → defer every row.
	if resp.StatusCode != 200 {
		errMsg := fmt.Sprintf("HTTP %d from %s", resp.StatusCode, endpoint)
		terminal := resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 429
		for uri, row := range uriToRow {
			// #1608: a whole batch refused with a 4xx (a 429 included:
			// no entry of it was stored) stored no snapshot it carried.
			if uriProjected[uri] && resp.StatusCode >= 400 && resp.StatusCode < 500 {
				w.snapshotNotStored(ctx, row)
			}
			if terminal {
				_, _ = w.q.MarkOutboxFailedTerminal(ctx, MarkOutboxFailedTerminalParams{
					ID:        row.ID,
					LastError: errMsg + " (batch endpoint rejected; non-retryable)",
				})
				failed++
			} else {
				w.markAttemptFailed(ctx, row, errors.New(errMsg))
				deferred++
			}
		}
		return
	}

	// Parse per-envelope results.
	var parsed struct {
		Results []struct {
			ActivityURI string `json:"activity_uri"`
			Status      string `json:"status"`
			Reason      string `json:"reason"`
		} `json:"results"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		// Receiver claimed 200 but body is malformed — treat as
		// transient (something broke between transports).
		for _, row := range uriToRow {
			w.markAttemptFailed(ctx, row, fmt.Errorf("parse batch response: %w", err))
			deferred++
		}
		return
	}

	// #1608: exactly one result per entry, correlated by its own id. An
	// entry answered more than once, or not at all, is not settled by this
	// answer: it is retried, and a snapshot it carried is neither affirmed
	// nor counted down. A result for an id this request did not carry is
	// ignored.
	byURI := make(map[string][]string, len(parsed.Results))
	reasons := make(map[string]string, len(parsed.Results))
	for _, res := range parsed.Results {
		if _, ok := uriToRow[res.ActivityURI]; !ok {
			continue
		}
		byURI[res.ActivityURI] = append(byURI[res.ActivityURI], res.Status)
		reasons[res.ActivityURI] = res.Reason
	}
	for uri, row := range uriToRow {
		statuses := byURI[uri]
		switch {
		case len(statuses) == 0:
			w.markAttemptFailed(ctx, row, errors.New("receiver omitted activity from batch response"))
			deferred++
			continue
		case len(statuses) > 1:
			w.markAttemptFailed(ctx, row, fmt.Errorf("receiver answered the activity %d times in one batch response (%v)", len(statuses), statuses))
			deferred++
			continue
		}
		switch statuses[0] {
		case "accepted", "replayed":
			// The row moves to sent, and a snapshot this entry carried is
			// marked delivered, in one transaction that locks the row; a
			// failed write leaves the row queued for another attempt.
			transitioned, err := w.markSent(ctx, row, uriProjected[uri])
			switch {
			case err != nil:
				w.logErr(ctx, "outbox.delivery.mark_sent.error", err)
				deferred++
			case transitioned:
				if sentRows != nil {
					*sentRows = append(*sentRows, row.ID)
				}
				sent++
			}
		case "rejected":
			if uriProjected[uri] {
				w.snapshotNotStored(ctx, row)
			}
			// Terminal — the receiver gave a typed §12.1 reason.
			// #73: kept only when it is a recognized code; anything else
			// the peer wrote there is never stored.
			lastErr := "receiver rejected: unrecognized reason"
			if code, ok := recognizedRefusal(reasons[uri]); ok {
				lastErr = "receiver rejected: " + string(code)
			}
			_, _ = w.q.MarkOutboxFailedTerminal(ctx, MarkOutboxFailedTerminalParams{
				ID:        row.ID,
				LastError: lastErr,
			})
			failed++
		default:
			w.markAttemptFailed(ctx, row, fmt.Errorf("unknown batch status %q", statuses[0]))
			deferred++
		}
	}
	return
}

type deliveryOutcome int

const (
	deliveryOutcomeSent deliveryOutcome = iota
	deliveryOutcomeFailedTransient
	deliveryOutcomeFailedTerminal

	// deliveryOutcomeSettled: #1608, the receiver acknowledged this
	// attempt, but the outbox row had already settled (sent by an earlier
	// attempt, or terminal) before it was recorded. The row is left as it
	// is: no second transition; a snapshot the attempt carried is still
	// recorded as delivered (markSent).
	deliveryOutcomeSettled

	// deliveryOutcomeRefused — Phase 1.22.I-g sender-refusal
	// policy decision. The row was NOT POSTed; tryEncryptFor
	// already marked it status='refused' + audited via
	// federation.emission.refused. Distinct from
	// FailedTerminal so per-peer tally counters can separate
	// policy refusals from delivery failures (different
	// operator-side diagnoses; admin dashboard pivots on the
	// two distinctly).
	deliveryOutcomeRefused
)

// deliverOne POSTs a single outbox row's envelope to the
// recipient peer. Outcome drives the state transition.
func (w *Worker) deliverOne(ctx context.Context, row FederationOutbox) deliveryOutcome {
	// Rebuild envelope from the activities row. Phase 1.22.I-e
	// folds in per-recipient encryption when the peer supports
	// it; arguments carry outbox + peer + recipient context the
	// encryption branch needs.
	recipientActorURI := ""
	if row.TargetUserUrl != nil {
		recipientActorURI = *row.TargetUserUrl
	}
	envelope, projected, err := w.buildEnvelope(ctx,
		uuid.UUID(row.ActivityID.Bytes),
		uuid.UUID(row.ID.Bytes),
		uuid.UUID(row.PeerID.Bytes),
		recipientActorURI,
		row.Sensitivity,
	)
	if errors.Is(err, ErrEmissionRefused) {
		// Phase 1.22.I-g: tryEncryptFor already marked the row
		// refused + audited. Return a distinct outcome so the
		// caller's tally separates refused from sent/failed/
		// deferred — refusal is a policy decision, not a
		// failure.
		return deliveryOutcomeRefused
	}
	if errors.Is(err, federation.ErrNotFederated) {
		w.markNotFederated(ctx, row, err)
		return deliveryOutcomeFailedTerminal
	}
	if errors.Is(err, federation.ErrWaitingForDelivery) {
		w.markWaiting(ctx, row, err)
		return deliveryOutcomeFailedTransient
	}
	if err != nil {
		w.markAttemptFailed(ctx, row, fmt.Errorf("rebuild envelope: %w", err))
		return deliveryOutcomeFailedTransient
	}

	// Resolve peer + check still connected.
	// #1608: nothing below this point and before the request is sent
	// reaches the peer, so a snapshot this attempt would have carried was
	// not stored by it.
	unsent := func() {
		if projected {
			w.snapshotNotStored(ctx, row)
		}
	}
	peer, err := w.lookupPeer(ctx, uuid.UUID(row.PeerID.Bytes))
	if err != nil {
		unsent()
		w.markAttemptFailed(ctx, row, fmt.Errorf("peer lookup: %w", err))
		return deliveryOutcomeFailedTransient
	}
	if !peer.Enabled || !peer.Connected {
		// Peer disabled or in defederation cascade — mark
		// cancelled so we don't burn retries.
		unsent()
		_, _ = w.q.MarkOutboxFailedTerminal(ctx, MarkOutboxFailedTerminalParams{
			ID:        row.ID,
			LastError: undeliverableReason(peer),
		})
		return deliveryOutcomeFailedTerminal
	}

	// Build the POST. Use Envelope.Marshal (not json.Marshal):
	// the Extra map carries `json:"-"` so the default Go
	// reflection serializer would drop it on the floor.
	// Envelope.Marshal expands Extra into top-level fields per
	// spec §3.1 so e.g. the activity-type payload + the
	// 1.22.I-c aa:encryptionPublicKey block actually reach the
	// peer.
	body, err := envelope.Marshal()
	if err != nil {
		unsent()
		w.markAttemptFailed(ctx, row, fmt.Errorf("marshal envelope: %w", err))
		return deliveryOutcomeFailedTransient
	}

	endpoint := strings.TrimRight(peer.InstanceURL, "/") + "/federation/inbox"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		unsent()
		w.markAttemptFailed(ctx, row, fmt.Errorf("build request: %w", err))
		return deliveryOutcomeFailedTransient
	}
	req.Header.Set("Content-Type", "application/activity+json")
	// httpsig.SignAndAttach sets Date + Digest + Host then
	// signs the canonical request line. Anchored on the
	// instance Ed25519 key via the injected signer.
	if err := w.signer.Sign(req, body); err != nil {
		unsent()
		w.markAttemptFailed(ctx, row, fmt.Errorf("sign: %w", err))
		return deliveryOutcomeFailedTransient
	}

	resp, err := w.http.Do(req)
	if err != nil {
		w.markAttemptFailed(ctx, row, fmt.Errorf("POST %s: %w", endpoint, err))
		return deliveryOutcomeFailedTransient
	}
	defer resp.Body.Close()
	// #73: a terminal refusal's stable reason, read from a bounded prefix
	// of its body before the drain ("" when it has none we recognize).
	var refusal federation.InboxStatus
	if terminalRefusal(resp.StatusCode) {
		refusal = refusalReason(resp.Body)
	}
	// Drain so the connection can be reused (HTTP/2
	// multiplexing benefits cap at server-side advertised
	// concurrency; reading the body is mandatory regardless).
	_, _ = io.Copy(io.Discard, resp.Body)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300 && !positiveAnswer(resp.StatusCode) && namedShare(envelope):
		// #1608: an aa:Share of a post is the named grant every
		// conversation-1 delivery depends on (§16.8 sender prerequisite),
		// recorded sent only on the answers that say it was stored: 202 or
		// 200. Any other success says nothing about storage: the row stays
		// queued and is retried (a repeat that was stored is answered 200),
		// and a snapshot it carried stays unconfirmed.
		w.markAttemptFailed(ctx, row, fmt.Errorf("HTTP %d from %s: not an answer that records an aa:Share of a post as stored (202 or 200)",
			resp.StatusCode, endpoint))
		return deliveryOutcomeFailedTransient

	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		// #1608: the row moves to sent, and a snapshot this attempt
		// carried is marked delivered only on this profile's positive
		// answers (202, 200), in one transaction that locks the row. A
		// failed write leaves the row queued for another attempt.
		transitioned, err := w.markSent(ctx, row, projected && positiveAnswer(resp.StatusCode))
		if err != nil {
			w.logErr(ctx, "outbox.delivery.mark_sent.error", err)
			return deliveryOutcomeFailedTransient
		}
		if !transitioned {
			return deliveryOutcomeSettled
		}
		return deliveryOutcomeSent

	case resp.StatusCode == 429:
		// Transient: retry per backoff. #1608: the receiver stored
		// nothing (its pending bound), so a snapshot this attempt
		// carried was not delivered by it.
		if projected {
			w.snapshotNotStored(ctx, row)
		}
		w.markAttemptFailed(ctx, row, fmt.Errorf("HTTP %d from %s", resp.StatusCode, endpoint))
		return deliveryOutcomeFailedTransient

	case resp.StatusCode >= 500:
		// Transient — retry per backoff.
		w.markAttemptFailed(ctx, row, fmt.Errorf("HTTP %d from %s", resp.StatusCode, endpoint))
		return deliveryOutcomeFailedTransient

	default:
		// 4xx (non-429): the inbox rejected with a typed reason.
		// Terminal — operator must investigate via admin UI.
		errMsg := fmt.Sprintf("HTTP %d from %s — non-retryable", resp.StatusCode, endpoint)
		// #73: with the receiver's stable reason when it gave a recognized
		// one; the status alone otherwise. Never its message or body.
		if refusal != "" {
			errMsg += " (reason " + string(refusal) + ")"
		}
		if projected && resp.StatusCode >= 400 && resp.StatusCode < 500 {
			// #1608: refused, so a snapshot it carried was not stored.
			w.snapshotNotStored(ctx, row)
		}
		_, _ = w.q.MarkOutboxFailedTerminal(ctx, MarkOutboxFailedTerminalParams{
			ID:        row.ID,
			LastError: errMsg,
		})
		return deliveryOutcomeFailedTerminal
	}
}

// maxRefusalBodyBytes bounds how much of a terminal refusal's body the
// sender reads for its reason (#73). A receiver's refusal is a small JSON
// object ({"error": ..., "reason": ...}); a longer body is not read for one.
const maxRefusalBodyBytes = 4 << 10

// terminalRefusal reports whether code ends a single delivery as a refusal:
// a 4xx other than 429, which is retried.
func terminalRefusal(code int) bool {
	return code >= 400 && code < 500 && code != http.StatusTooManyRequests
}

// refusalReason returns a terminal refusal's stable reason (#73): the
// body's JSON "reason", read from at most maxRefusalBodyBytes, when it is a
// string recognizedRefusal accepts. Anything else (no body, not JSON, not an
// object, no reason or one that is not a string, a longer body, an
// unrecognized code) is "", and the row keeps the status alone. The "error"
// message and the rest of the body are never kept: they are the peer's own
// words and may carry private details.
func refusalReason(body io.Reader) federation.InboxStatus {
	b, err := io.ReadAll(io.LimitReader(body, maxRefusalBodyBytes+1))
	if err != nil || len(b) > maxRefusalBodyBytes {
		return ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(b, &obj) != nil {
		return ""
	}
	var reason string
	if raw, ok := obj["reason"]; !ok || json.Unmarshal(raw, &reason) != nil {
		return ""
	}
	code, _ := recognizedRefusal(reason)
	return code
}

// recognizedRefusal reports whether reason is exactly a stable v1 refusal
// code: a rejection in federation.KnownInboxStatuses (§12.1), or one of the
// two conversation-1 reasons (§16.8), which that catalogue does not list. A
// receiver's reason is a diagnosis for the operator only: it decides nothing
// here and never makes a delivery applied.
func recognizedRefusal(reason string) (federation.InboxStatus, bool) {
	s := federation.InboxStatus(reason)
	if s.IsReject() || s == federation.InboxStatusConversationInvalid || s == federation.InboxStatusAudienceRefused {
		return s, true
	}
	return "", false
}

// markAttemptFailed bumps attempts + schedules next_attempt_at
// per the §3.4 backoff schedule OR terminal-fails when the
// 5-attempt cap is hit.
func (w *Worker) markAttemptFailed(ctx context.Context, row FederationOutbox, err error) {
	const maxAttempts = 5
	if row.Attempts+1 >= maxAttempts {
		_, _ = w.q.MarkOutboxFailedTerminal(ctx, MarkOutboxFailedTerminalParams{
			ID:        row.ID,
			LastError: err.Error(),
		})
		return
	}
	next := nextAttemptAt(row.Attempts + 1)
	_, _ = w.q.MarkOutboxAttemptFailed(ctx, MarkOutboxAttemptFailedParams{
		ID:            row.ID,
		NextAttemptAt: pgtype.Timestamptz{Time: next, Valid: true},
		LastError:     err.Error(),
	})
}

// waitingRecheck is how soon a row waiting for another delivery
// (markWaiting) is looked at again. A send of what it waits for brings it
// forward at once (releaseAnnouncements); this only bounds how long a
// row waits after what it waited for was given up.
const waitingRecheck = 5 * time.Minute

// markWaiting defers a row whose member waits for another delivery to the
// same peer (federation.ErrWaitingForDelivery, #1575) WITHOUT counting an
// attempt: nothing was tried, and the wait is bounded by that other
// delivery, which counts its own attempts under the same cap. Counting
// them here would let a slow announcement exhaust its withdrawal's
// attempts and drop the withdrawal for good.
func (w *Worker) markWaiting(ctx context.Context, row FederationOutbox, err error) {
	if _, xerr := w.pool.Exec(ctx, `UPDATE federation_outbox
		   SET next_attempt_at = now() + make_interval(secs => $2), last_error = $3, updated_at = now()
		 WHERE id = $1 AND status = 'queued'`, row.ID, waitingRecheck.Seconds(), err.Error()); xerr != nil {
		w.logErr(ctx, "outbox.delivery.mark_waiting.error", xerr)
	}
}

// nextAttemptAt returns the absolute time of the n-th attempt
// per the §3.4 backoff schedule. n is the 1-indexed attempt
// number (so n=2 is the first retry after the initial attempt).
func nextAttemptAt(n int16) time.Time {
	switch {
	case n <= 2:
		return time.Now().Add(30 * time.Second)
	case n == 3:
		return time.Now().Add(5 * time.Minute)
	case n == 4:
		return time.Now().Add(1 * time.Hour)
	default:
		return time.Now().Add(6 * time.Hour)
	}
}

// buildEnvelope reconstructs the v1 envelope JSON from an
// activities ledger row. The body is what we POST to the peer
// + what HTTP-Sig signs.
//
// Phase 1.22.I-c: the query LEFT JOINs federation_user_keys for
// the actor's current X25519 public key, and (when present)
// injects the aa:encryptionPublicKey block into env.Extra. The
// receiver's inbox actor-cache upsert harvests the key into
// federation_remote_actors so the future I-e outbox encryption +
// I-f inbox decryption have a known recipient key to dispatch
// against.
//
// Phase 1.22.I-e: the JOIN also surfaces the wrapped private key
// so [tryEncryptFor] can unwrap + seal env.Extra against the
// recipient's public key when the peer has negotiated e2e
// support. An activity without an actor_user_ref (system-
// generated) has no sender key, so it can never be encrypted:
// public / team rows go in plaintext and a tier that requires
// encryption is refused (#1525).
//
// #1525: the query also reads the activity's object so
// [effectiveSensitivity] can recheck the object's current tier
// before anything is POSTed. Both delivery paths (deliverOne and
// the batch path) build every envelope here before their POST.
func (w *Worker) buildEnvelope(ctx context.Context, activityID, outboxID, peerID uuid.UUID, recipientActorURI string, sensitivityFromRow *string) (*federation.Envelope, bool, error) {
	var (
		activityURI  string
		activityType string
		actorURI     string
		objectURI    *string
		toURIs       []byte
		ccURIs       []byte
		payload      []byte
		publishedAt  pgtype.Timestamptz
		actorUserRef *int64

		encKeyBytes      []byte      // 32 bytes if the actor has a current key, nil otherwise
		encKeyVersion    pgtype.Int4 // matches encKeyBytes — both Valid=false or both Valid=true
		encKeyPrivateEnc []byte      // master-key-wrapped private key bytes; nil when no key

		objectKind    *string
		objectLocalID *string
	)
	err := w.pool.QueryRow(ctx, `
		SELECT a.activity_uri, a.activity_type, a.actor_uri, a.object_uri,
		       a.to_uris, a.cc_uris, a.payload, a.published_at,
		       a.actor_user_ref,
		       fuk.public_key, fuk.version, fuk.private_key_enc,
		       a.object_kind, a.object_local_id
		  FROM activities a
		  LEFT JOIN federation_user_keys fuk
		    ON fuk.user_ref = a.actor_user_ref
		   AND fuk.is_current = TRUE
		 WHERE a.id = $1
	`, activityID).Scan(
		&activityURI, &activityType, &actorURI, &objectURI,
		&toURIs, &ccURIs, &payload, &publishedAt,
		&actorUserRef,
		&encKeyBytes, &encKeyVersion, &encKeyPrivateEnc,
		&objectKind, &objectLocalID,
	)
	if err != nil {
		return nil, false, err
	}

	env := &federation.Envelope{
		Context:   federation.ContextV1,
		Type:      federation.ActivityType(activityType),
		ID:        activityURI,
		Actor:     actorURI,
		Published: publishedAt.Time,
	}
	if objectURI != nil {
		env.Object = *objectURI
	}
	// #1604: a comment Create's wire object is the commented object on
	// its origin, not the comment's own local URI.
	{
		kind := ""
		if objectKind != nil {
			kind = *objectKind
		}
		obj, err := federation.WireObject(federation.ActivityType(activityType), kind, env.Object, payload)
		if err != nil {
			return nil, false, err
		}
		env.Object = obj
	}
	if len(toURIs) > 0 {
		_ = json.Unmarshal(toURIs, &env.To)
	}
	if len(ccURIs) > 0 {
		_ = json.Unmarshal(ccURIs, &env.CC)
	}

	// The per-actor signature is added last, by signEnvelope, once
	// the envelope is final (#1526). The activities.signature_*
	// columns are not used: a signature stored at record time could
	// not cover the per-recipient encryption block or inline key.

	// The activity's own members: the payload projected onto the v1
	// wire schema (#1580), never the payload as is. The local payload
	// is the audit record and can hold operator-only data (a share's
	// notes) and local ids; WireMembers keeps only the members spec
	// §7.5 defines, before encryption and signing, so neither the
	// plaintext envelope nor the sealed payload carries the rest. An
	// activity type v1 does not federate is refused here
	// (federation.ErrNotFederated), even if a row was queued for it.
	//
	// The projection is per recipient (#1571): profile members and
	// profile-gated types depend on what THIS peer negotiated, read from
	// its stored intersection now, never from what another recipient of
	// the same activity negotiated.
	var kind string
	if objectKind != nil {
		kind = *objectKind
	}
	var peerCaps []string
	if err := w.pool.QueryRow(ctx, `SELECT ARRAY(SELECT jsonb_array_elements_text(capabilities))
		FROM federation_peers WHERE id = $1`, peerID).Scan(&peerCaps); err != nil {
		return nil, false, fmt.Errorf("read recipient capabilities: %w", err)
	}
	isAssetVersion := federation.ActivityType(activityType) == federation.ActivityAAAssetVersion
	isAssetWithdrawal := federation.ActivityType(activityType) == federation.ActivityDelete && kind == "asset"
	isAssetFlagUpdate := federation.ActivityType(activityType) == federation.ActivityUpdate && kind == "asset"
	isAssetProvenance := federation.ActivityType(activityType) == federation.ActivityAAProvenance
	// #1578: a holder's canvas annotation is checked again now, before this
	// attempt and before any key lookup or wire payload (this row's recipient
	// the envelope's one recipient; then the record, its grant and its media
	// as authorised), and sent as recorded or refused for good; nothing is
	// rebuilt from the record. Both delivery paths build every envelope here.
	isCanvasAnnotation := federation.ActivityType(activityType) == federation.ActivityAAAnnotation
	if isCanvasAnnotation {
		if err := w.checkCanvasAnnotation(ctx, peerID, recipientActorURI, actorUserRef, env, payload); err != nil {
			return nil, false, err
		}
	}
	// #1577: a local record holding a metadata capture (any value, even
	// null or malformed) is a metadata Update. It is built by its own
	// source or refused; it never falls back to a flags-only Update.
	isMetadataUpdate := false
	isFieldsUpdate := false
	if isAssetFlagUpdate {
		local := map[string]json.RawMessage{}
		if len(payload) > 0 {
			if err := json.Unmarshal(payload, &local); err != nil {
				return nil, false, fmt.Errorf("%w: asset Update payload: %v", federation.ErrNotFederated, err)
			}
		}
		_, isMetadataUpdate = local[federation.MetadataCaptureKey]
		for _, k := range []string{federation.AssetVersionMemberKey, federation.AssetMetadataMemberKey,
			federation.MemberArchivalAsset, federation.MemberAssetMetadata} {
			if _, ok := local[k]; ok && isMetadataUpdate {
				return nil, false, fmt.Errorf("%w: metadata Update: the local record holds a built or wire member (%s)", federation.ErrNotFederated, k)
			}
		}
		// #1776: a local record holding a fields capture is a fields Update,
		// built by its own source or refused, never beside a metadata
		// capture (§19.1) and never downgraded to a flags-only Update.
		_, isFieldsUpdate = local[federation.FieldsCaptureKey]
		if isFieldsUpdate {
			if isMetadataUpdate {
				return nil, false, fmt.Errorf("%w: fields Update: the local record also holds a metadata capture", federation.ErrNotFederated)
			}
			for _, k := range []string{federation.AssetVersionMemberKey, federation.AssetFieldsMemberKey,
				federation.MemberArchivalAsset, federation.MemberAssetFields} {
				if _, ok := local[k]; ok {
					return nil, false, fmt.Errorf("%w: fields Update: the local record holds a built or wire member (%s)", federation.ErrNotFederated, k)
				}
			}
			if w.assetFieldsUpdateMembers == nil {
				return nil, false, fmt.Errorf("%w: fields Update: no member source wired", federation.ErrNotFederated)
			}
			asset, fields, err := w.assetFieldsUpdateMembers(ctx, activityID, peerID, env.Object, payload)
			if err != nil {
				return nil, false, err
			}
			local[federation.AssetVersionMemberKey] = asset
			local[federation.AssetFieldsMemberKey] = fields
			if payload, err = json.Marshal(local); err != nil {
				return nil, false, err
			}
			isAssetFlagUpdate = false
		}
		if isMetadataUpdate {
			if w.assetMetadataUpdateMembers == nil {
				return nil, false, fmt.Errorf("%w: metadata Update: no member source wired", federation.ErrNotFederated)
			}
			asset, metadata, err := w.assetMetadataUpdateMembers(ctx, activityID, peerID, env.Object, payload)
			if err != nil {
				return nil, false, err
			}
			local[federation.AssetVersionMemberKey] = asset
			local[federation.AssetMetadataMemberKey] = metadata
			if payload, err = json.Marshal(local); err != nil {
				return nil, false, err
			}
			isAssetFlagUpdate = false
		}
	}
	if isAssetProvenance {
		// #1577: the aa:event is built now from the origin's transfer
		// event, after every live check (assetsend.Source.ProvenanceMember),
		// for this one peer; the local record never holds it.
		if w.assetProvenanceMember == nil {
			return nil, false, fmt.Errorf("%w: aa:Provenance: no member source wired", federation.ErrNotFederated)
		}
		member, err := w.assetProvenanceMember(ctx, activityID, peerID, env.Object, payload)
		if err != nil {
			return nil, false, err
		}
		local := map[string]json.RawMessage{}
		if len(payload) > 0 {
			if err := json.Unmarshal(payload, &local); err != nil {
				return nil, false, fmt.Errorf("%w: aa:Provenance payload: %v", federation.ErrNotFederated, err)
			}
		}
		if _, ok := local[federation.ProvenanceEventMemberKey]; ok {
			return nil, false, fmt.Errorf("%w: aa:Provenance: the local record holds a built member", federation.ErrNotFederated)
		}
		local[federation.ProvenanceEventMemberKey] = member
		if payload, err = json.Marshal(local); err != nil {
			return nil, false, err
		}
	}
	if isAssetVersion || isAssetWithdrawal || isAssetFlagUpdate {
		// #1574: the aa:asset member is built now, from the version's
		// sealed rows, never stored with the activity; the source also
		// holds the announcement back until the grant's aa:Share reached
		// this peer, and refuses it once the grant is gone. #1575: an
		// asset's withdrawal, likewise, carries an aa:tombstone built now
		// from its last sealed version, held back until the peer's
		// announcement was delivered.
		source, key, what := w.assetVersionMember, federation.AssetVersionMemberKey, "aa:AssetVersion"
		switch {
		case isAssetWithdrawal:
			source, key, what = w.assetWithdrawalMember, federation.AssetTombstoneMemberKey, "asset Delete"
		case isAssetFlagUpdate:
			// #1575: an Update of the asset's flags, its aa:asset built
			// from what was recorded and the named version's sealed rows.
			source, what = w.assetFlagUpdateMember, "asset Update"
		}
		if source == nil {
			return nil, false, fmt.Errorf("%w: %s: no member source wired", federation.ErrNotFederated, what)
		}
		member, err := source(ctx, activityID, peerID, env.Object, payload)
		if err != nil {
			return nil, false, err
		}
		local := map[string]json.RawMessage{}
		if len(payload) > 0 {
			if err := json.Unmarshal(payload, &local); err != nil {
				return nil, false, fmt.Errorf("%w: %s payload: %v", federation.ErrNotFederated, what, err)
			}
		}
		local[key] = member
		if payload, err = json.Marshal(local); err != nil {
			return nil, false, err
		}
	}
	// #1608, §16.8: the conversation-1 members of this one delivery, built
	// now from the database (aa:post on a post's aa:Share, aa:audience on a
	// routed comment), or the payload unchanged.
	// A conversation comment's tier is its post's, rechecked below at send
	// against the post (a comment row has no tier of its own).
	tierKind, tierID := objectKind, objectLocalID
	// A routed retraction (a conversation-1 Delete of a comment) is sent
	// with no check of the post (§16.8): when the post no longer resolves
	// it keeps the tier recorded on its row, like an asset withdrawal.
	routedRetraction := false
	// #1608: a comment Create, or its edit (Update) or retraction (Delete),
	// or a conversation Like of the post or its Undo, queued under a named
	// share (its row's share, or the route linked to the row, names a user)
	// is sealed to that user or not sent: tryEncryptFor never takes its
	// plaintext path for it, whatever the post's tier. Read for this row
	// only; every other delivery keeps the tier policy unchanged.
	sealRequired := false
	conversationVerb := false
	switch federation.ActivityType(activityType) {
	case federation.ActivityCreate, federation.ActivityUpdate, federation.ActivityDelete:
		conversationVerb = kind == "comment"
	case federation.ActivityLike:
		conversationVerb = kind == "post"
	case federation.ActivityUndo:
		conversationVerb = kind == "activity"
	}
	if conversationVerb {
		named, err := w.namedConversationRoute(ctx, outboxID)
		if err != nil {
			return nil, false, err
		}
		if named && (w.conversationMembers == nil || recipientActorURI == "") {
			return nil, false, fmt.Errorf("%w: a named conversation delivery needs its conversation members and its own recipient", federation.ErrNotFederated)
		}
		sealRequired = named
	}
	if w.conversationMembers != nil {
		p, err := w.conversationMembers(ctx, activityID, peerID, outboxID, recipientActorURI, federation.ActivityType(activityType), kind, env.Object, payload)
		if err != nil {
			return nil, false, err
		}
		payload = p
		var routed struct {
			Audience string `json:"aa:audience"`
			PostID   string `json:"target_post_id"`
		}
		if json.Unmarshal(payload, &routed) == nil && routed.Audience != "" && routed.PostID != "" {
			postKind, postID := "post", routed.PostID
			tierKind, tierID = &postKind, &postID
			// #1608: the Undo of a conversation-1 Like is a retraction too.
			routedRetraction = federation.ActivityType(activityType) == federation.ActivityDelete ||
				federation.ActivityType(activityType) == federation.ActivityUndo
		}
		// #1608: a retraction of a post is sent at the tier recorded on
		// its row (public), with no check of the post (§16.8).
		if federation.ActivityType(activityType) == federation.ActivityDelete && kind == "post" {
			routedRetraction = true
		}
	}
	// #1608: an aa:Share of a post first sent without aa:post keeps that
	// shape on every later attempt of the same id (firstAttemptShareOnly).
	postShare := federation.ActivityType(activityType) == federation.ActivityAAShare && kind == "post"
	if postShare {
		shareOnly, err := w.firstAttemptShareOnly(ctx, activityID, peerID)
		if err != nil {
			return nil, false, err
		}
		if shareOnly {
			if payload, err = stripSnapshot(payload); err != nil {
				return nil, false, fmt.Errorf("%w: aa:Share payload: %v", federation.ErrNotFederated, err)
			}
		}
	}
	wire, err := federation.WireMembers(federation.ActivityType(activityType), kind, payload,
		func(token string) bool { return slices.Contains(peerCaps, token) })
	if err != nil {
		return nil, false, err
	}
	if len(wire) > 0 {
		env.Extra = wire
	}
	if (federation.ActivityType(activityType) == federation.ActivityUpdate || federation.ActivityType(activityType) == federation.ActivityDelete) && kind == "post" {
		// #1608: a revision or a retraction of a post passes the
		// receiver's own member checks (§16.8: actor, id, object,
		// aa:audience and, for a revision, the snapshot naming this
		// envelope's object and actor) on the plaintext envelope, before
		// anything is sealed or signed.
		if err := federation.ValidateMembers(env, federation.MemberContext{
			Negotiated: func(token string) bool { return slices.Contains(peerCaps, token) },
			Applied:    func(t federation.ActivityType) bool { return t == federation.ActivityType(activityType) },
		}); err != nil {
			return nil, false, fmt.Errorf("%w: %w", federation.ErrNotFederated, err)
		}
	}
	if isAssetVersion || isAssetWithdrawal || isAssetFlagUpdate || isMetadataUpdate || isFieldsUpdate || isAssetProvenance || isCanvasAnnotation {
		// The member names the envelope object and matches §17.2 (or
		// §17.3, or §17.4, or §17.5), as the receiver will check (§17.1).
		if err := federation.ValidateArchivalMembers(env, true); err != nil {
			return nil, false, fmt.Errorf("%w: %w", federation.ErrNotFederated, err)
		}
	}
	if isFieldsUpdate {
		// #1776: the placement a receiver applying asset-fields-1 checks
		// (§19.1 to §19.5), on the plaintext envelope with its real actor and
		// object, under the peer's stored profiles, before anything is
		// signed. AssetFields is set for this check only: it names the rules
		// to apply, and admits nothing: Negotiated is the peer's stored
		// intersection.
		// The Update has no recipient user, so it is sent in clear (§17.9).
		if err := federation.ValidateAssetFieldsMembers(env, federation.MemberContext{
			Negotiated:  func(token string) bool { return slices.Contains(peerCaps, token) },
			AssetFields: true,
		}); err != nil {
			return nil, false, fmt.Errorf("%w: %w", federation.ErrNotFederated, err)
		}
	}
	if isMetadataUpdate {
		// #1577: the placement a receiver checks (§18.1, §18.2), on the
		// plaintext envelope with its real actor and object, under the
		// peer's stored profiles, before anything is sealed or signed.
		if err := federation.ValidateAssetMetadataMembers(env, federation.MemberContext{
			Negotiated: func(token string) bool { return slices.Contains(peerCaps, token) },
		}); err != nil {
			return nil, false, fmt.Errorf("%w: %w", federation.ErrNotFederated, err)
		}
	}

	// Phase 1.22.I-c — advertise the actor's current encryption
	// public key inline so receivers can populate their
	// federation_remote_actors cache without a follow-up fetch.
	// Skipped when the activity has no actor_user_ref (system-
	// generated) or the user somehow has no current key (post-I-b
	// invariant violation; defensive).
	if len(encKeyBytes) == 32 && encKeyVersion.Valid && encKeyVersion.Int32 >= 1 {
		if env.Extra == nil {
			env.Extra = make(map[string]json.RawMessage, 1)
		}
		encKeyRaw, err := json.Marshal(map[string]any{
			"type":            federation.TypeX25519PublicKey,
			"publicKeyBase64": base64.StdEncoding.EncodeToString(encKeyBytes),
			"version":         encKeyVersion.Int32,
		})
		if err == nil {
			env.Extra[federation.PropEncryptionPublicKey] = encKeyRaw
		}
	}

	// Phase 1.22.I-e + I-g — per-recipient encryption + sender-
	// refusal policy. tryEncryptFor consults policy.ChoosePathFor
	// against the row's sensitivity tier (denormalized at INSERT
	// time per migration 00001) + the peer's e2e capability +
	// the recipient's pubkey availability. Three paths:
	//
	//   EmissionEncrypted — env mutates to encrypted shape; we
	//                       return env with Encryption populated.
	//   EmissionPlaintext — env unchanged; we return env as the
	//                       legacy 1.22.D shape.
	//   EmissionRefused   — env DOES NOT dispatch; we return
	//                       policy.ErrEmissionRefused so the
	//                       caller marks the row refused + audits.
	// #1608: whether this attempt, as built for this recipient before any
	// sealing, carries a post snapshot (aa:post); recorded right before it
	// is sent (recordSnapshotProjection, below).
	projected := carriesSnapshot(env)
	tier := w.effectiveSensitivity(ctx, sensitivityFromRow, isAssetWithdrawal || routedRetraction, tierKind, tierID)
	if err := w.tryEncryptFor(ctx, env, outboxID, peerID, recipientActorURI,
		tier, sealRequired, encKeyVersion, encKeyPrivateEnc); err != nil {
		return nil, false, err
	}
	// #1526: sign the FINAL envelope for this recipient, after any
	// encryption replaced its payload, so the signature covers the
	// ciphertext (spec §6.4) or the plaintext plus the inline
	// encryption key. Both delivery paths build every envelope here
	// before their POST; an envelope that cannot be signed is never
	// sent (the caller records a failed attempt).
	if err := w.signEnvelope(ctx, env, actorUserRef); err != nil {
		return nil, false, err
	}
	// #1608: the last step before the caller sends it. An attempt that
	// carries aa:post is recorded as such, durably, while the post is
	// still live, public and published (post_snapshot_delivery.go).
	if projected {
		if err := w.recordSnapshotProjection(ctx, activityID, peerID, federation.ActivityType(activityType), env, payload); err != nil {
			return nil, false, err
		}
	} else if postShare {
		if err := w.recordShareOnlyShape(ctx, activityID, peerID, env, payload); err != nil {
			return nil, false, err
		}
	}
	return env, projected, nil
}

// namedConversationRoute reports whether the delivery row outboxID (a
// comment's Create, Update or Delete, or a Like of a post or its Undo) was
// queued under a named share (#1608): the share the row names
// (conversation_share_id) or the share of the route linked to it names a
// user. A row of no share, or a zero id, is not.
func (w *Worker) namedConversationRoute(ctx context.Context, outboxID uuid.UUID) (bool, error) {
	if outboxID == (uuid.UUID{}) {
		return false, nil
	}
	var named bool
	err := w.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_outbox o
		  JOIN federation_shares s ON s.id = o.conversation_share_id
		     OR s.id IN (SELECT d.share_id FROM federation_conversation_deliveries d WHERE d.outbox_id = o.id)
		 WHERE o.id = $1 AND s.target_user_url IS NOT NULL)`, outboxID).Scan(&named)
	if err != nil {
		return false, fmt.Errorf("named comment route: %w", err)
	}
	return named, nil
}

// signEnvelope signs env with the emitting actor's Ed25519 key under
// the key id env.Actor + "#main-key" (spec §5.1-§5.3, erratum E1;
// #1526). It fails closed: no signing hook, an activity without a
// local actor, or a key that cannot be obtained all return an error,
// and the decrypted private key PEM is zeroed after use.
func (w *Worker) signEnvelope(ctx context.Context, env *federation.Envelope, actorUserRef *int64) error {
	if w.actorSigningKey == nil {
		return fmt.Errorf("%w: no signing hook wired", ErrActorSigningUnavailable)
	}
	if actorUserRef == nil {
		return fmt.Errorf("%w: activity has no local actor", ErrActorSigningUnavailable)
	}
	privPEM, err := w.actorSigningKey(ctx, *actorUserRef, env.Actor)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrActorSigningUnavailable, err)
	}
	defer func() {
		for i := range privPEM {
			privPEM[i] = 0
		}
	}()
	if err := env.Sign(privPEM, env.Actor+"#main-key"); err != nil {
		return fmt.Errorf("outbox: sign envelope: %w", err)
	}
	return nil
}

// sensitivityRank orders tiers by protection. unresolved and any
// unrecognised value rank with restricted: they require
// encryption, and only embargo is stricter.
func sensitivityRank(s Sensitivity) int {
	switch s {
	case SensitivityPublic:
		return 1
	case SensitivityTeam:
		return 2
	case SensitivityEmbargo:
		return 4
	default:
		return 3
	}
}

// stricterSensitivity returns whichever of a and b protects more,
// keeping a on a tie.
func stricterSensitivity(a, b Sensitivity) Sensitivity {
	if sensitivityRank(b) > sensitivityRank(a) {
		return b
	}
	return a
}

// effectiveSensitivity is the tier a delivery is sent at (#1525):
// the stricter of the tier stamped on the outbox row at dispatch
// and the object's tier now.
//
//   - A NULL or empty stamped tier is unresolved (requires
//     encryption). Before #1525 it was treated as public.
//   - With the recheck wired and the activity naming a local
//     object, the current tier is looked up. A lookup error, an
//     empty answer or an unparseable object id counts as
//     unresolved, so a failed recheck can only raise protection.
//   - The result never drops below the stamped tier: an asset
//     made public, or removed from the post, after dispatch does
//     not lower a queued restricted row.
//   - An asset's withdrawal (#1575, withdrawal) whose asset no
//     longer exists (the lookup answers pgx.ErrNoRows: the soft-
//     deleted asset was purged) keeps its stamped tier. The stamp
//     was read from the soft-deleted row at dispatch, and a purged
//     asset's tier can no longer change, so this lowers nothing;
//     without it, a withdrawal still queued at the purge would be
//     refused as unresolved and the peer would keep serving the
//     asset. A missing or empty stamp is still unresolved.
//
// This narrows the gap between dispatch and delivery to the
// moment before the POST. It is not retroactive revocation: a
// change committed while a POST is in flight, or after it, does
// not recall what the peer already received.
func (w *Worker) effectiveSensitivity(ctx context.Context, stamped *string, withdrawal bool, objectKind, objectLocalID *string) Sensitivity {
	tier := SensitivityUnresolved
	if stamped != nil && *stamped != "" {
		tier = Sensitivity(*stamped)
	}
	if w.currentSensitivity == nil || objectKind == nil || *objectKind == "" || objectLocalID == nil {
		return tier
	}
	id, err := uuid.Parse(*objectLocalID)
	if err != nil {
		return stricterSensitivity(tier, SensitivityUnresolved)
	}
	current, err := w.currentSensitivity(ctx, *objectKind, id)
	if withdrawal && errors.Is(err, pgx.ErrNoRows) && stamped != nil && *stamped != "" {
		return tier
	}
	if err != nil || current == "" {
		if err != nil && w.logger != nil {
			w.logger.LogAttrs(ctx, slog.LevelWarn, "outbox.delivery.sensitivity.unresolved",
				slog.String("object_kind", *objectKind),
				slog.String("object_id", *objectLocalID),
				slog.String("err", err.Error()))
		}
		current = SensitivityUnresolved
	}
	return stricterSensitivity(tier, current)
}

// tryEncryptFor applies the 1.22.I-g emission policy then, if
// the policy says encrypt, mutates env into its encrypted shape.
// Three returnable outcomes:
//
//   - (nil, EmissionEncrypted) — env now carries an
//     [federation.EncryptionBlock] in place of its Extra map; the
//     was_encrypted column flips to true + the
//     federation.emission.encrypted audit row fires.
//
//   - (nil, EmissionPlaintext) — env is unchanged; the caller
//     POSTs the legacy 1.22.D plaintext shape. Reachable only
//     for public + team tiers: when capability or key isn't
//     available, when the Worker hooks aren't wired, or when
//     sealing fails after the encrypted path was chosen.
//
//   - ([policy.ErrEmissionRefused], EmissionRefused) — the
//     share sensitivity tier mandated encryption (restricted,
//     embargo, unresolved or unknown) + the capability or key
//     wasn't there, or sealing failed (for example the author
//     has no keypair; #1525). The caller marks the row
//     refused + audits + does NOT POST. Refusal is terminal:
//     no retries, no backoff, no auto-recovery on capability
//     change.
//
// # Inputs the caller threads in
//
//   - outboxID                  — federation_outbox row ID;
//     used to mark was_encrypted or
//     refused on the right row.
//   - peerID                    — recipient peer's UUID; audit
//     metadata + capability lookup.
//   - recipientActorURI         — recipient's actor URI; remote-
//     actor encryption-key lookup +
//     EncryptionBlock.RecipientKeyID.
//   - tier:                     the delivery's effective tier
//     from [effectiveSensitivity]:
//     the stricter of the tier
//     stamped at dispatch and the
//     object's current tier (#1525).
//   - sealRequired:             a named comment Create, its
//     Update or Delete, or a named
//     Like or Undo (#1608,
//     namedConversationRoute): sealed to
//     its user or refused, as a tier
//     that requires encryption is,
//     whatever tier; the tier itself,
//     recorded and audited, is not
//     changed.
//   - senderKeyVersion +
//     senderPrivateEnc          — buildEnvelope's JOIN against
//     federation_user_keys; wrapped
//     private key gets unwrapped
//     here for box.Seal + zeroed
//     via the userkeys.Unwrap helper.
//
// # Why the path comes back as a value
//
// The buildEnvelope caller doesn't need the value (it only cares
// whether env got mutated), but deliverOne / deliverOneBatch
// downstream want to know which path was taken so they can
// decide between MarkOutboxSent + MarkOutboxRefused after
// network completion. Returning the path here means the
// decision is made once + flowed through.
//
// # Why audit happens inside this function, not at the call site
//
// The audit event corresponds 1:1 to the path choice. Putting
// the recorder call here keeps the (path, audit) pairing on a
// single screen — a future maintainer can confirm "every
// EmissionRefused fires emission.refused" without grepping the
// caller. Plaintext path is silent (no audit) by design — it's
// the 1.22.D legacy behaviour, observable via was_encrypted=false
// in the row.
func (w *Worker) tryEncryptFor(
	ctx context.Context,
	env *federation.Envelope,
	outboxID, peerID uuid.UUID,
	recipientActorURI string,
	tier Sensitivity,
	sealRequired bool,
	senderKeyVersion pgtype.Int4,
	senderPrivateEnc []byte,
) error {
	// required: this delivery is never sent in plaintext.
	required := RequiresEncryption(tier) || sealRequired
	// Probe the encryption inputs without paying for the unwrap
	// + seal yet. Both probes are cheap (one in-memory bool
	// lookup + one cache hit / miss).
	peerCan := false
	if w.peerSupportsE2E != nil {
		peerCan = w.peerSupportsE2E(ctx, peerID)
	}

	// Recipient-key probe — only resolve when the peer says it
	// supports e2e (saves a cache miss + DB hit for the legacy
	// peers that won't encrypt anyway). The probe's typed err
	// distinguishes cold-miss from connection error; either
	// counts as "key not available" for the policy decision.
	var (
		recPub []byte
		recVer int32
	)
	keyAvailable := false
	if peerCan && w.recipientEncKey != nil && recipientActorURI != "" {
		p, v, err := w.recipientEncKey(ctx, recipientActorURI)
		if err == nil {
			recPub = p
			recVer = v
			keyAvailable = true
		} else {
			w.logErr(ctx, "outbox.encrypt.recipient_key.miss", err)
			// Audit the cache miss only when the policy still
			// allows plaintext fallback — for required-tier
			// rows the upcoming MarkOutboxRefused + emission.refused
			// audit will carry the full diagnosis. Skipping the
			// extra row keeps the audit feed signal-clean.
			if !required && w.audit != nil {
				w.audit.FederationEmissionSkippedForPeer(ctx,
					peerID.String(),
					"recipient_key_unfetchable",
					string(env.Type),
				)
			}
		}
	}

	// Path decision is now a pure function over the probed state. A
	// delivery that must be sealed has no plaintext path.
	path := ChoosePathFor(tier, peerCan, keyAvailable)
	if sealRequired && path == EmissionPlaintext {
		path = EmissionRefused
	}

	// refuse marks + audits + signals the caller. Terminal: no
	// POST, no retry. The status='refused' transition routes the
	// row out of the queued-partial-index automatically.
	refuse := func() error {
		reasonStr := string(RefuseReasonEncryptionRequiredButUnavailable)
		reasonPtr := &reasonStr
		if _, err := w.q.MarkOutboxRefused(ctx, MarkOutboxRefusedParams{
			ID:            pgtype.UUID{Bytes: outboxID, Valid: true},
			RefusedReason: reasonPtr,
		}); err != nil {
			w.logErr(ctx, "outbox.refuse.mark_row", err)
		}
		if w.audit != nil {
			w.audit.FederationEmissionRefused(ctx,
				peerID.String(),
				string(env.Type),
				string(tier),
				reasonStr,
			)
		}
		return ErrEmissionRefused
	}
	// sealFailed handles a failure after the encrypted path was
	// chosen. A tier that does not require encryption keeps the
	// soft fallback to plaintext (the row still delivers, as
	// before). A tier that requires encryption is refused: falling
	// back would send restricted / embargo / unresolved content in
	// plaintext to a peer we only chose because it could decrypt
	// (#1525).
	sealFailed := func() error {
		if required {
			return refuse()
		}
		return nil
	}

	switch path {
	case EmissionRefused:
		return refuse()

	case EmissionPlaintext:
		// Leave env in 1.22.D plaintext shape. The caller's POST
		// proceeds; was_encrypted stays false. No audit (the
		// row state carries the truth).
		return nil

	case EmissionEncrypted:
		// Fall through to the seal logic below.
	}

	// Sanity-check the inputs the seal needs. Encryption path
	// requires the sender's wrapped private key + a valid
	// version. A missing one (for example an author with no
	// keypair) is logged; sealFailed then soft-fails to plaintext
	// for public / team and refuses a tier that requires
	// encryption.
	if !senderKeyVersion.Valid || senderKeyVersion.Int32 < 1 || len(senderPrivateEnc) == 0 {
		w.logErr(ctx, "outbox.encrypt.sender_key.missing",
			fmt.Errorf("path=encrypted but sender key version invalid or wrapped bytes empty"))
		return sealFailed()
	}

	// Unwrap the sender's at-rest private key. The userkeys
	// package owns the atrest+ecdh wire; we consume the 32-byte
	// X25519 scalar via PrivateKey.Bytes(). Defer a zero of the
	// unwrapped bytes so a panic in the seal step doesn't leak
	// them on the stack.
	senderPriv, err := userkeys.Unwrap(senderPrivateEnc)
	if err != nil {
		w.logErr(ctx, "outbox.encrypt.sender_unwrap", err)
		return sealFailed()
	}
	senderPrivBytes := senderPriv.Bytes()
	defer func() {
		for i := range senderPrivBytes {
			senderPrivBytes[i] = 0
		}
	}()

	// Serialize the plaintext payload (env.Extra). Receivers
	// (1.22.I-f) decrypt + restore Extra so the rest of the
	// inbox dispatch path doesn't change. Marshal as JSON object
	// even when Extra is nil/empty — encrypts to box.Overhead
	// bytes + decrypts to `{}` cleanly.
	plaintext, err := json.Marshal(env.Extra)
	if err != nil {
		w.logErr(ctx, "outbox.encrypt.marshal_extra", err)
		return sealFailed()
	}

	// Seal.
	nonce, ciphertext, err := federation.EncryptActivityPayload(plaintext, senderPrivBytes, recPub)
	if err != nil {
		w.logErr(ctx, "outbox.encrypt.seal", err)
		return sealFailed()
	}

	// Replace env.Extra with the encryption block + mark the row.
	env.Encryption = &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         env.Actor + "#encryption-key",
		SenderKeyVersion:    senderKeyVersion.Int32,
		RecipientKeyID:      recipientActorURI + "#encryption-key",
		RecipientKeyVersion: recVer,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ciphertext),
	}
	env.Extra = nil

	// Observability — best-effort, non-blocking. Mark before
	// audit so the row's was_encrypted column reflects reality
	// even if the audit-row write fails.
	if err := w.q.MarkOutboxEncrypted(ctx, pgtype.UUID{Bytes: outboxID, Valid: true}); err != nil {
		w.logErr(ctx, "outbox.encrypt.mark_row", err)
	}
	if w.audit != nil {
		w.audit.FederationEmissionEncrypted(ctx,
			peerID.String(),
			string(env.Type),
			senderKeyVersion.Int32,
			recVer,
		)
	}
	return nil
}

func (w *Worker) logErr(ctx context.Context, msg string, err error) {
	if w.logger != nil {
		w.logger.LogAttrs(ctx, slog.LevelError, msg, slog.String("err", err.Error()))
	}
}

// IdentitySigner wraps the federation/identity package to
// satisfy the HTTPSigner contract. Kept in this file so the
// outbox package owns the wiring; boot just constructs it.
type IdentitySigner struct {
	PrivateKey ed25519.PrivateKey
	KeyURL     string // e.g. https://local.example/instance#main-key
}

func (s *IdentitySigner) Sign(req *http.Request, body []byte) error {
	// httpsig requires "host" in the signed-headers set; Go's
	// net/http doesn't auto-populate the Host header until the
	// request is dispatched, so the signing path sees ""
	// unless we set it here. Use req.URL.Host (which is always
	// present on a built request) as the canonical source.
	if req.Header.Get("Host") == "" {
		req.Header.Set("Host", req.URL.Host)
	}
	return httpsig.SignAndAttach(req, body, s.KeyURL, s.PrivateKey)
}

func (s *IdentitySigner) KeyID() string { return s.KeyURL }

func ptrStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// markNotFederated closes a row whose activity v1 does not federate
// (#1580): terminal, nothing sent, the reason in last_error. Rows
// queued before the dispatcher stopped enqueueing these types end
// here.
func (w *Worker) markNotFederated(ctx context.Context, row FederationOutbox, err error) {
	_, _ = w.q.MarkOutboxFailedTerminal(ctx, MarkOutboxFailedTerminalParams{
		ID:        row.ID,
		LastError: err.Error(),
	})
}
