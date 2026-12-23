// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// HTTP inbox endpoint per the 1.22.D design proposal §2.
// Phase 1.22.D-a-3.
//
// This file implements the synchronous portion of the inbox
// pipeline (stages 1-11). Stages 12-13 (dispatch + handler
// invocation) run in a background goroutine — that ships in
// 1.22.D-a-4.
//
// # Pipeline summary
//
// Each stage either short-circuits the response with a typed
// rejection OR advances to the next. Rejections AFTER stage 4
// (peer resolved) record an `federation_inbox` row with
// status='rejected' so admins can see what bounced + why.
// Rejections BEFORE stage 4 return without a DB write — we
// can't attribute them to a peer.
//
//   1. Body drain + size cap (§5.5 Q6 — 2MB, 413 on overflow)
//   2. Parse Signature header → keyId
//   3. Resolve peer by keyId URL
//   4. Confirm peer enabled + connected
//   5. Verify HTTP-Signature (httpsig.Verify) — checks Date,
//      Digest, allowlist algo, signed-header set
//   6. Per-peer rate-limit token consume (§5.5 addition A)
//   7. Peek the activity id and read its STORED row (#1569). A
//      stored id is answered from that row, before any parse,
//      type gate, object check or insert: a stored unsupported
//      refusal always gets its original 422, even after a
//      restart or once a handler for the verb has landed; a
//      stored accepted id gets the idempotent 200. No row: first
//      delivery. A read failure: 500 (retryable).
//   8. Parse envelope (federation.Unmarshal) — strict-parse,
//      catches unknown fields + invalid types
//   9. Reject encrypted envelopes (§5.5 addition 1 — 1.22.I
//      will flip this to decrypt-and-continue)
//  10. Structural-validate envelope `signature` field
//      (§5.5 addition C — full crypto verify lands in 1.22.I)
//  10b. Actor signature (#1526, actor_signature.go). With a list
//      applier set, the first-contact key list captured for this
//      envelope is applied right after it, once, before 10a (#1581);
//      its outcome never changes the answer or what is stored.
//  10a. Unsupported activity type (#1569): a §7 type this release
//      does not apply (see Applies) is recorded with
//      status='rejected', reject_reason='unsupported_activity' and
//      answered 422. It never reaches the dispatcher and never
//      becomes processed. Runs after every authentication and
//      structural gate above, so only an authenticated envelope
//      is ever stored.
//  11. INSERT federation_inbox row (UNIQUE on activity_uri →
//      authoritative dedup for a concurrent first delivery)
//  12. Return 202 Accepted
//
// A duplicate (same activity id) is answered from the STORED row
// (stage 7): 200 if it was accepted, the same 422
// unsupported_activity if it was recorded as unsupported. There is
// no receipt without a stored row, and no in-memory shortcut: the
// stored row is authoritative on a cold start too. A concurrent
// first delivery is settled by the UNIQUE index at insert, which is
// answered from the stored row the same way. A failure to store or
// to read the stored row is a 5xx, which the sender retries.
//
// Cost: one indexed read (federation_inbox.activity_uri UNIQUE) per
// authenticated envelope, after the HTTP Signature, peer and rate
// limit gates. The former in-memory replay cache could not avoid it
// without breaking the invariant: a cold cache is exactly the case
// that must still answer from the stored row, and a remembered
// outcome would outlive rows deleted with their peer.

package inbox

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/httpsig"
)

// MaxBodyBytes is the inbox payload cap per the 1.22.D design
// proposal §5.5 Q6. Envelopes carry metadata + signatures + at
// most ~100KB of inline content; asset bytes go through CAS.
// 2MB is generous headroom.
const MaxBodyBytes = 2 << 20

// PeerLookup is the contract the handler needs to resolve a
// peer from a httpsig keyId URL. Boot wires this to
// peer.Registry's ByInstanceURL lookup.
type PeerLookup interface {
	// ByKeyID returns the peer that owns the given httpsig
	// keyId URL. The lookup is typically by URL-prefix match
	// against federation_peers.instance_url.
	ByKeyID(ctx context.Context, keyID string) (PeerInfo, error)
}

// PeerInfo is the subset of peer.Peer the inbox handler needs.
// Mirrors shares.PeerInfo to keep cross-package coupling local.
type PeerInfo struct {
	ID                uuid.UUID
	InstanceURL       string
	InstancePublicKey ed25519.PublicKey
	Enabled           bool
	Connected         bool
	// Blocked is an administrator's block (#73). A blocked peer is never
	// Enabled, so it is refused as peer_disabled on the wire; Blocked
	// only gives the refusal its own local reason.
	Blocked bool
	// InboundMuted and InboundFilters are this instance's inbound policy
	// for the peer (#73, peer_moderation.go), read from its committed row.
	InboundMuted   bool
	InboundFilters []string
	// Capabilities is the stored, negotiated capability intersection
	// with the peer (§11, §16): which profiles are in effect.
	Capabilities []string
}

// ErrPeerNotFound is what PeerLookup.ByKeyID returns when no
// peer matches the supplied keyId URL.
var ErrPeerNotFound = errors.New("inbox: peer not found for keyId")

// ErrUnknownObject is returned by extractObjectRef when the
// envelope's object URL does not resolve to a local row on
// this instance — either the host portion doesn't match our
// base URL or the URL shape isn't `<base>/<kind>/<uuid>` per
// spec §8.2. Maps to the §12.1 unknown_object reject reason.
//
// Distinct from ErrUnsharedObject (which means "I have the
// local row but the sender doesn't have a share grant") —
// see the spec §12.1 entry for the operator-remediation
// distinction.
var ErrUnknownObject = errors.New("inbox: object URL does not resolve to a local row")

// Handler is the chi-mountable handler for POST /federation/inbox.
// All dependencies are injected so tests can wire stubs.
type Handler struct {
	pool    *Queries // sqlc binding — see queries.sql.go
	lookup  PeerLookup
	limiter *PeerRateLimiter
	logger  *slog.Logger
	clock   func() time.Time
	// localBaseURL resolves the receiver instance's canonical
	// base URL (e.g. https://studio-a.example). The inbox-stage
	// object-ref check compares envelope.object's host against
	// this — a host mismatch → unknown_object reject (per
	// spec §12.1: sender's outbox built a foreign URL).
	localBaseURL func(ctx context.Context) string
	rejectAudit  func(ctx context.Context, peerID uuid.UUID, reason federation.InboxStatus, activityURI, msg string)
	// actorKeys resolves actor signing keys for stage 10b (#1526).
	// Set with SetActorKeyResolver; nil answers every envelope 503.
	actorKeys ActorKeyResolver
	// keyLists applies first-contact key lists after stage 10b, and
	// keyListConflict audits a conflicting one (#1581). Set with
	// SetKeyListApplier; nil keeps stage 10b signing-only.
	keyLists        KeyListApplier
	keyListConflict KeyListConflictAudit
	// keyAdopt adopts a first-contact document's current encryption key
	// for an actor that has none (ADR 0105 O4, v0.12.0). Set with
	// SetKeyAdopter; nil adopts nothing.
	keyAdopt KeyAdopter
	// sealed opens a sealed conversation-1 post record at receipt
	// (#1608, sealed_post_receipt.go). Set with SetSealedPostOpener; nil
	// stores every sealed envelope as before, for dispatch to open.
	// sealedSenderKeyTemporary classifies its sender key lookup errors.
	sealed                   *sealedOpener
	sealedSenderKeyTemporary func(error) bool
	// pendingBound is the pending bound on dependent conversation work per
	// peer (conversation_pending.go); 0 is DefaultConversationPendingBound.
	pendingBound int

	// assetFields: this receiver applies asset-fields-1 (#1776,
	// SetAssetFieldsApplied).
	assetFields bool
}

// HandlerDeps bundles the constructor inputs. Required for the
// non-trivial set + lets tests skip the rejectAudit hook cleanly.
type HandlerDeps struct {
	Pool    *Queries
	Lookup  PeerLookup
	Limiter *PeerRateLimiter
	Logger  *slog.Logger
	// Clock override for tests. Defaults to time.Now if nil.
	Clock func() time.Time
	// LocalBaseURL resolves the receiver instance's canonical
	// base URL (used by the object-ref host check). nil → host
	// check is skipped (tests that don't care about it).
	LocalBaseURL func(ctx context.Context) string
	// Audit hook. Called whenever the pipeline rejects an
	// envelope post-peer-resolution. Production wires
	// audit.Recorder.ActivityRejected. nil-safe (skipped).
	RejectAudit func(ctx context.Context, peerID uuid.UUID, reason federation.InboxStatus, activityURI, msg string)
}

// NewHandler wires the handler.
func NewHandler(deps HandlerDeps) *Handler {
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	limiter := deps.Limiter
	if limiter == nil {
		limiter = NewPeerRateLimiter(100, 100)
	}
	return &Handler{
		pool:         deps.Pool,
		lookup:       deps.Lookup,
		limiter:      limiter,
		logger:       deps.Logger,
		clock:        clock,
		localBaseURL: deps.LocalBaseURL,
		rejectAudit:  deps.RejectAudit,
	}
}

// rejection is the typed result of a pipeline stage that failed.
// status is the §12.1 reject reason; message is the operator-
// facing explanation.
//
// ops is the operational reason logged for the refusal when it is
// more precise than status (#73: a 413 answers invalid_context and a
// 429 answers error on the wire); empty means status. logAttrs is
// bounded limit metadata logged with it. Neither reaches the wire.
type rejection struct {
	status     federation.InboxStatus
	httpStatus int
	message    string
	ops        string
	logAttrs   []slog.Attr
	// repeat is the internal class of a repeated-id comparison's refusal
	// (compareRepeat, #1608), read by the intake of a second grant's claim;
	// the zero value for every other refusal.
	repeat repeatDecision
}

// Operational refusal reasons (#73). Stable labels for the inbox.rejected
// log line where the §12.1 wire reason is missing or less precise, so
// repeated refusals can be counted from the logs. Every other refusal is
// logged under its §12.1 reason.
const (
	opsPayloadTooLarge = "payload_too_large"
	opsUnreadableBody  = "unreadable_body"
	opsRateLimited     = "rate_limited"
	opsPendingBound    = "pending_bound"
	opsMissingBody     = "missing_body"
	opsMalformedBatch  = "malformed_batch"
	opsBatchTooLarge   = "batch_too_large"
)

// Endpoint labels for the inbox.rejected log line.
const (
	endpointInbox      = "inbox"
	endpointInboxBatch = "inbox_batch"
)

// logRefusal writes the inbox.rejected line both inbox endpoints share
// (#73): the endpoint, a stable reason label, the HTTP status and any
// bounded metadata. It never carries the request body, headers, key
// material or peer-supplied error text, and it names a peer only when
// the caller passes one that has passed HTTP signature verification.
func logRefusal(ctx context.Context, logger *slog.Logger, endpoint, opsReason string, status int, attrs ...slog.Attr) {
	if logger == nil {
		return
	}
	all := make([]slog.Attr, 0, 3+len(attrs))
	all = append(all,
		slog.String("endpoint", endpoint),
		slog.String("ops_reason", opsReason),
		slog.Int("status", status),
	)
	logger.LogAttrs(ctx, slog.LevelWarn, "inbox.rejected", append(all, attrs...)...)
}

// rateLimitedAttrs is the bounded metadata for a rate-limited request:
// the Retry-After value sent and the peer, which the limiter is only
// reached after HTTP signature verification has authenticated.
func rateLimitedAttrs(peerID uuid.UUID, retryAfterSeconds int) []slog.Attr {
	return []slog.Attr{
		slog.Int("retry_after_seconds", retryAfterSeconds),
		slog.String("peer_id", peerID.String()),
	}
}

// httpSigReason is the §12.1 reason for an httpsig error, as the
// singleton endpoint answers it; the batch endpoint logs it too.
func httpSigReason(err error) federation.InboxStatus {
	return mapHTTPSigErr(err).(rejection).status
}

func (r rejection) Error() string { return r.message }

// reject builds a typed pipeline rejection.
func reject(s federation.InboxStatus, http int, msg string) error {
	return rejection{status: s, httpStatus: http, message: msg}
}

// PostInbox is the HTTP entry point.
//
// `responseSink` lets tests inspect the response.WriteHeader call
// without spinning a full httptest server. Production callers pass
// the chi handler's ResponseWriter directly.
func (h *Handler) PostInbox(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Stage 1: body drain with size cap.
	body, err := h.drainCappedBody(r)
	if err != nil {
		// The answer is the same for an oversize body and a body that
		// could not be read; the log tells them apart (#73).
		rej := rejection{status: federation.InboxStatusInvalidContext, httpStatus: http.StatusRequestEntityTooLarge,
			message: "envelope larger than 2MB; use CAS URIs for content", ops: opsUnreadableBody}
		if errors.Is(err, errBodyTooLarge) {
			rej.ops = opsPayloadTooLarge
			rej.logAttrs = []slog.Attr{slog.Int64("limit_bytes", MaxBodyBytes)}
		}
		writeRejection(w, r, h.logger, rej)
		return
	}

	// Stage 2: parse Signature header for the keyId.
	sigParams, err := httpsig.ParseSignatureHeader(r.Header.Get("Signature"))
	if err != nil {
		writeRejection(w, r, h.logger, mapHTTPSigErr(err))
		return
	}

	// Stage 3: resolve peer.
	peer, err := h.lookup.ByKeyID(ctx, sigParams.KeyID)
	if err != nil {
		if errors.Is(err, ErrPeerNotFound) {
			writeRejection(w, r, h.logger, reject(federation.InboxStatusUnknownPeer, http.StatusUnauthorized,
				"keyId does not resolve to any known peer"))
			return
		}
		h.logErr(ctx, "inbox.peer.lookup.error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Stage 4: peer enabled + connected.
	if !peer.Enabled {
		// #73: a blocked peer gets the paused answer on the wire; only the
		// local audit message and log line say it is blocked.
		local := "peer disabled"
		rej := rejection{status: federation.InboxStatusPeerDisabled, httpStatus: http.StatusForbidden, message: "peer disabled"}
		if peer.Blocked {
			local = "peer blocked"
			rej.logAttrs = []slog.Attr{slog.String("local_reason", local)}
		}
		h.auditReject(ctx, peer.ID, federation.InboxStatusPeerDisabled, "", local)
		writeRejection(w, r, h.logger, rej)
		return
	}
	if !peer.Connected {
		h.auditReject(ctx, peer.ID, federation.InboxStatusPeerDisabled, "", "peer not connected (status != 'connected')")
		writeRejection(w, r, h.logger, reject(federation.InboxStatusPeerDisabled, http.StatusForbidden,
			"peer not in 'connected' status"))
		return
	}

	// Stage 5: HTTP-Signature verify.
	resolver := func(keyID string) (ed25519.PublicKey, error) {
		if keyID != sigParams.KeyID {
			return nil, httpsig.ErrUnknownKey
		}
		if len(peer.InstancePublicKey) == 0 {
			return nil, httpsig.ErrUnknownKey
		}
		return peer.InstancePublicKey, nil
	}
	if _, err := httpsig.Verify(r, body, resolver, h.clock()); err != nil {
		rej := mapHTTPSigErr(err)
		h.auditReject(ctx, peer.ID, rej.(rejection).status, "", err.Error())
		writeRejection(w, r, h.logger, rej)
		return
	}

	// Stage 6: per-peer rate limit.
	if ok, wait := h.limiter.Allow(peer.ID); !ok {
		retry := int(wait.Seconds())
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeRejection(w, r, h.logger, rejection{status: federation.InboxStatusError, httpStatus: http.StatusTooManyRequests,
			message: fmt.Sprintf("rate limit exceeded; retry after %v", wait),
			ops:     opsRateLimited, logAttrs: rateLimitedAttrs(peer.ID, retry)})
		return
	}

	// Stage 7: peek the activity id with a tiny parse pass (full
	// envelope unmarshal happens at stage 8), then answer a stored
	// id from its stored row.
	activityURI, err := peekActivityID(body)
	if err != nil {
		writeRejection(w, r, h.logger, reject(federation.InboxStatusInvalidContext, http.StatusBadRequest,
			"envelope JSON missing or invalid 'id'"))
		return
	}
	// The stored row is authoritative (#1569), so this runs BEFORE
	// any parse, type gate, object check or insert: 200 OK no-op
	// (idempotent receipt) if the id was accepted, the original
	// rejection if it was refused as unsupported — whatever
	// handlers exist now. With nothing stored, fall through and
	// treat this as a first delivery.
	// #1608, §16.8: a repeat of a stored conversation-1 Create is verified
	// in full and compared below, never answered from the row alone.
	conv, cerr := h.storedConversation(ctx, activityURI)
	if cerr != nil {
		h.logErr(ctx, "inbox.duplicate.lookup.error", cerr)
		w.Header().Set("Retry-After", "30")
		http.Error(w, "stored delivery lookup failed", http.StatusServiceUnavailable)
		return
	}
	if !conv && h.answerStored(w, r, activityURI) {
		return
	}

	// Stage 8: parse envelope (strict).
	env, err := federation.Unmarshal(body)
	if err != nil {
		rej := mapEnvelopeErr(err)
		h.auditReject(ctx, peer.ID, rej.(rejection).status, activityURI, err.Error())
		writeRejection(w, r, h.logger, rej)
		return
	}
	// Spec §3.1: @context must equal the protocol-v1 string.
	if env.Context != federation.ContextV1 {
		h.auditReject(ctx, peer.ID, federation.InboxStatusInvalidContext, activityURI, env.Context)
		writeRejection(w, r, h.logger, reject(federation.InboxStatusInvalidContext, http.StatusBadRequest,
			"unexpected @context"))
		return
	}

	// Stage 9: rejection for the LEGACY multi-recipient
	// `Encrypted` field (the pre-I-e EncryptedEnvelope shape
	// reserved in 1.22.A). Per-recipient envelope encryption
	// ships at v0.5 (Phase 1.22.I-e) via the `Encryption`
	// field, handled downstream by the dispatcher's stage-4
	// decrypt branch. The legacy field has NO live producers in
	// the reference implementation — this rejection catches a
	// peer somehow constructing the old shape (forward-compat
	// catalogue cleanup at v1.0 may drop the field entirely).
	if env.Encrypted != nil {
		h.auditReject(ctx, peer.ID, federation.InboxStatusEncryptionNotSupported, activityURI,
			"encrypted envelope received; X25519 decryption ships in 1.22.I")
		writeRejection(w, r, h.logger, reject(federation.InboxStatusEncryptionNotSupported, http.StatusUnprocessableEntity,
			"encrypted federation not supported until Phase 1.22.I"))
		return
	}

	// Stage 10: structural-validate envelope signature per spec
	// §5.6 + §5.5 addition C, so a malformed block is
	// envelope_sig_missing / unsupported_algorithm. Stage 10b
	// below then verifies the signature cryptographically against
	// the actor's key (#1526), which surfaces sig_malformed /
	// sig_invalid / unknown_key / unknown_actor distinctly so
	// operators can tell "spec-noncompliant peer" from "key
	// compromised / drifted".
	if env.Signature == nil ||
		env.Signature.Type == "" ||
		env.Signature.PublicKey == "" ||
		env.Signature.Value == "" {
		h.auditReject(ctx, peer.ID, federation.InboxStatusEnvelopeSigMissing, activityURI,
			"envelope signature block absent or malformed")
		writeRejection(w, r, h.logger, reject(federation.InboxStatusEnvelopeSigMissing, http.StatusUnauthorized,
			"envelope signature block absent or malformed"))
		return
	}
	if env.Signature.Type != federation.SignatureAlgEd25519 {
		h.auditReject(ctx, peer.ID, federation.InboxStatusUnsupportedAlgorithm, activityURI,
			"signature.type="+string(env.Signature.Type))
		writeRejection(w, r, h.logger, reject(federation.InboxStatusUnsupportedAlgorithm, http.StatusBadRequest,
			"signature algorithm not in allowlist"))
		return
	}

	// Stage 10b (#1526): the envelope must be signed by its actor,
	// an actor of THIS peer. Before the unsupported-type record and
	// the insert, so nothing unverified is ever stored. See
	// actor_signature.go. verified is the key the signature verified
	// under, with its actor-row lifetime, stored by the insert below
	// (#1581). pending is the first-contact key list this request
	// captured, if any.
	verified, pending, err := h.verifyActorSignature(ctx, peer, env)
	if err != nil {
		var transient actorKeyTransientError
		if errors.As(err, &transient) {
			h.logErr(ctx, "inbox.actor_key.unavailable", err)
			w.Header().Set("Retry-After", "30")
			http.Error(w, "actor signing key temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		rej := err.(rejection)
		h.auditReject(ctx, peer.ID, rej.status, activityURI, rej.message)
		writeRejection(w, r, h.logger, rej)
		return
	}
	// #1581: this request's pending list, applied once, before stage 10a
	// and any storage. Nothing below depends on its outcome.
	h.applyPendingKeyList(ctx, peer, env.Actor, verified, pending)

	// Stage 10a (#1569, #1580): the envelope's members against its
	// activity's v1 schema and the peer's negotiated profiles
	// (federation.ValidateMembers). An activity this release does not
	// apply, including a Create that is not a comment, is recorded as
	// rejected (envelope kept), never dispatched, and answered 422 so
	// the sender's outbox stops retrying (a 4xx other than 429 is
	// terminal there). Any other refusal is answered like the stages
	// above, with nothing stored.
	if err := federation.ValidateMembers(env, h.memberContext(ctx, peer)); err != nil {
		if errors.Is(err, federation.ErrUnsupportedActivity) {
			switch outcome, storedType, err := h.recordUnsupported(ctx, peer.ID, sigParams.KeyID, activityURI, env, body); {
			case err != nil:
				// Not stored: a 5xx, so the sender retries. Never a
				// receipt, never a terminal rejection.
				h.logErr(ctx, "inbox.unsupported.record.error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
			case outcome == storedAccepted:
				w.WriteHeader(http.StatusOK)
			default:
				writeRejection(w, r, h.logger, unsupportedRejection(federation.ActivityType(storedType)))
			}
			return
		}
		rej := memberRejection(err)
		h.auditReject(ctx, peer.ID, rej.status, activityURI, err.Error())
		writeRejection(w, r, h.logger, rej)
		return
	}

	// Stage 11: INSERT. UNIQUE constraint on activity_uri is
	// the authoritative dedup; a duplicate that raced past the
	// stage-7 read (a concurrent first delivery) surfaces here as
	// a constraint violation, answered from the stored row.
	//
	// extractObjectRef is also where we surface the §12.1
	// unknown_object rejection: the envelope's object URL has
	// to resolve to a local row (host matches + URL shape
	// matches §8.2). Distinct from unshared_object — that
	// fires LATER at dispatch time when the gate checks the
	// federation_shares table; this fires NOW because we can't
	// even classify the object.
	//
	// A share activity's object is the SENDER's object, never a local
	// row (validated in stage 10a to be on the sender's origin), so it
	// is not classified as a local reference (#1571).
	objectKindPtr, objectIDPtr, err := h.objectRefFor(ctx, env, peer.Capabilities)
	if err != nil {
		if errors.Is(err, ErrUnknownObject) {
			h.auditReject(ctx, peer.ID, federation.InboxStatusUnknownObject, activityURI,
				"object URL does not resolve to a local row")
			writeRejection(w, r, h.logger, reject(federation.InboxStatusUnknownObject, http.StatusNotFound,
				"object URL does not resolve to a local row on this instance"))
			return
		}
		h.logErr(ctx, "inbox.extract_object.error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// #1608: the conversation-1 admission at receipt, shared with the
	// batch path (receiptAdmission): a sealed post record is opened and
	// admitted on its logical members, a plaintext conversation activity
	// as before. A transient open failure stores nothing: 503, retried.
	sealed, rej, err := h.receiptAdmission(ctx, peer, env, h.openSealedPost(ctx, peer, env))
	if err != nil {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "sealed delivery temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if rej != nil {
		h.auditReject(ctx, peer.ID, rej.status, activityURI, rej.message)
		writeRejection(w, r, h.logger, *rej)
		return
	}
	if sealed != nil && sealed.repeat {
		// An identical repeat of an admitted sealed post record: the
		// usual replay receipt, nothing stored.
		w.WriteHeader(http.StatusOK)
		return
	}
	// #73: the inbound policy for the peer, once the material is known
	// (peer_moderation.go). A refusal stores nothing and is terminal.
	if rej := receiptPolicyRejection(peer, env, sealed); rej != nil {
		h.auditReject(ctx, peer.ID, rej.status, activityURI, rej.message)
		writeRejection(w, r, h.logger, *rej)
		return
	}
	// #1608: a new dependent conversation delivery reserves a slot of the
	// peer's pending bound in its own write transaction
	// (conversation_pending.go); a replay or a refusal never does.
	store := withPendingReservation(ctx, h.conversationPendingBound())
	row, err := h.storeReceipt(store, InsertInboxParams{
		ActivityUri:  activityURI,
		PeerID:       pgtype.UUID{Bytes: peer.ID, Valid: true},
		ActorUri:     env.Actor,
		ActivityType: string(env.Type),
		ObjectKind:   objectKindPtr,
		ObjectID:     objectIDPtr,
		EnvelopeJson: body,
		HttpSigKey:   sigParams.KeyID,
		// #1581: the key stage 10b verified under, with its lifetime.
		VerifiedKeyLifetime: &verified.Lifetime,
		VerifiedSigningKey:  verified.PublicKey,
	}, sealed, conversationReceiptFor(env, sealed))
	if err != nil {
		if errors.Is(err, ErrPendingBound) {
			h.pendingBoundReached(w, r, peer.ID, activityURI)
			return
		}
		if repeat, _ := repeatFor(env, sealed); isUniqueViolation(err) && federation.IsConversationActivity(repeat) {
			// #1608: the repeated-id comparison, and a second grant's claim
			// stored for its own grant (conversation_claim_intake.go),
			// reserving its slot of the pending bound like a first receipt.
			rej, cerr := h.repeatedDelivery(store, peer.ID, sigParams.KeyID, body, env, sealed, verified)
			if errors.Is(cerr, ErrPendingBound) {
				h.pendingBoundReached(w, r, peer.ID, activityURI)
				return
			}
			if cerr != nil {
				h.claimUnavailable(ctx, w, cerr)
				return
			}
			if rej != nil {
				h.auditReject(ctx, peer.ID, rej.status, activityURI, rej.message)
				writeRejection(w, r, h.logger, *rej)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if isUniqueViolation(err) {
			// Replay caught by the DB. Answer from the stored
			// row: 200 OK no-op if it was accepted, the same
			// unsupported rejection if this id was recorded as
			// unsupported (#1569).
			if !h.answerStored(w, r, activityURI) {
				h.logErr(ctx, "inbox.duplicate.lookup.error", errNoStoredRow)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
			return
		}
		h.logErr(ctx, "inbox.insert.error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if h.logger != nil {
		h.logger.LogAttrs(ctx, slog.LevelInfo, "inbox.received",
			slog.String("activity_uri", activityURI),
			slog.String("activity_type", string(env.Type)),
			slog.String("peer_id", peer.ID.String()),
			slog.String("inbox_id", row.ID.String()),
		)
	}

	// Stage 12: 202 Accepted. Dispatch happens async in the
	// 1.22.D-a-4 worker.
	w.WriteHeader(http.StatusAccepted)
}

// --- helpers ----------------------------------------------------------

// errBodyTooLarge is drainCappedBody's error for a body over
// MaxBodyBytes, as distinct from one that could not be read.
var errBodyTooLarge = fmt.Errorf("body exceeds %d bytes", MaxBodyBytes)

// drainCappedBody reads up to MaxBodyBytes + 1 from r.Body. If
// the body is larger, returns errBodyTooLarge so the caller can
// reply 413. The +1 is the standard trick for "anything-larger-than-N
// is too big" without consuming the entire stream.
func (h *Handler) drainCappedBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	limited := io.LimitReader(r.Body, MaxBodyBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > MaxBodyBytes {
		return nil, errBodyTooLarge
	}
	return body, nil
}

// peekActivityID extracts the envelope's `id` field via a small
// parse pass, so stage 7 can answer a stored id before the full
// strict-unmarshal of stage 8.
func peekActivityID(body []byte) (string, error) {
	var head struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return "", err
	}
	if head.ID == "" {
		return "", fmt.Errorf("missing id field")
	}
	// Sanity: id must be a syntactically-valid URL per spec §3.
	if _, err := url.Parse(head.ID); err != nil {
		return "", fmt.Errorf("id not a URL: %w", err)
	}
	return head.ID, nil
}

// storedRowOutcome is what an already-stored activity id means for a
// duplicate delivery of it.
type storedRowOutcome int

const (
	// storedNone: no row for the id. There is nothing to answer
	// from; the delivery is handled as a first delivery.
	storedNone storedRowOutcome = iota
	// storedAccepted: the id is stored as anything other than an
	// unsupported rejection. A duplicate gets the idempotent
	// receipt (200 / batch "replayed"), as before #1569.
	storedAccepted
	// storedUnsupported: the id is stored as rejected with
	// unsupported_activity. A duplicate gets that same rejection.
	storedUnsupported
)

// errNoStoredRow: the UNIQUE index reported the id as taken but no
// row could be read for it. Treated as a transient failure, never as
// a receipt.
var errNoStoredRow = errors.New("inbox: activity id is taken but no stored row was found")

// recordUnsupported persists an authenticated envelope whose type this
// release does not apply, directly as status='rejected' with
// reject_reason='unsupported_activity' and the envelope kept in
// envelope_json (#1569). The row is never pending, so the dispatcher
// never sees it. A duplicate id is answered from the stored row.
//
// The object reference is recorded when it parses, for the admin
// filters; an unparseable or foreign object does not change the
// outcome, because the honest reason for this envelope is the verb.
//
// storedType is the type the answer is about: env.Type for a new row,
// the stored row's type for a duplicate.
func (h *Handler) recordUnsupported(ctx context.Context, peerID uuid.UUID, keyID, activityURI string, env *federation.Envelope, raw []byte) (outcome storedRowOutcome, storedType string, err error) {
	objectKind, objectID, err := h.objectRefFor(ctx, env, nil)
	if err != nil {
		objectKind, objectID = nil, pgtype.UUID{}
	}
	msg := UnsupportedActivityMessage(string(env.Type))
	params := InsertInboxRejectedParams{
		ActivityUri:  activityURI,
		PeerID:       pgtype.UUID{Bytes: peerID, Valid: true},
		ActorUri:     env.Actor,
		ActivityType: string(env.Type),
		ObjectKind:   objectKind,
		ObjectID:     objectID,
		EnvelopeJson: raw,
		HttpSigKey:   keyID,
		RejectReason: ptrTo(string(federation.InboxStatusUnsupportedActivity)),
		LastError:    msg,
	}
	if h.boundTx() {
		// Inside a bounded batch: a savepoint, so a duplicate id never
		// aborts the batch's transaction (batch_pending.go).
		err = h.inWriteTx(ctx, func(tx pgx.Tx) error {
			_, err := h.pool.WithTx(tx).InsertInboxRejected(ctx, params)
			return err
		})
	} else {
		_, err = h.pool.InsertInboxRejected(ctx, params)
	}
	if err != nil {
		if isUniqueViolation(err) {
			outcome, storedType, lerr := h.storedOutcome(ctx, activityURI)
			if lerr == nil && outcome == storedNone {
				lerr = errNoStoredRow
			}
			return outcome, storedType, lerr
		}
		return storedNone, string(env.Type), err
	}
	h.auditReject(ctx, peerID, federation.InboxStatusUnsupportedActivity, activityURI, msg)
	if h.logger != nil {
		h.logger.LogAttrs(ctx, slog.LevelInfo, "inbox.unsupported_activity",
			slog.String("activity_uri", activityURI),
			slog.String("activity_type", string(env.Type)),
			slog.String("peer_id", peerID.String()),
		)
	}
	return storedUnsupported, string(env.Type), nil
}

// storedOutcome reads the stored row for an activity id. storedNone
// means no row: never a receipt (#1569). storedType is the stored
// row's activity type, for the rejection message.
func (h *Handler) storedOutcome(ctx context.Context, activityURI string) (outcome storedRowOutcome, storedType string, err error) {
	row, err := h.pool.GetInboxByActivityURI(ctx, activityURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedNone, "", nil
	}
	if err != nil {
		return storedNone, "", fmt.Errorf("look up stored activity: %w", err)
	}
	if row.Status == "rejected" && row.RejectReason != nil &&
		*row.RejectReason == string(federation.InboxStatusUnsupportedActivity) {
		return storedUnsupported, row.ActivityType, nil
	}
	return storedAccepted, row.ActivityType, nil
}

// answerStored answers an activity id on the singleton endpoint from
// its stored row and reports true: 200 OK if it was accepted, 422
// unsupported_activity if it was refused as unsupported (#1569), 500
// (retryable) if the row cannot be read. With no stored row it writes
// nothing and reports false, so no receipt is ever sent for an
// activity that is not stored.
func (h *Handler) answerStored(w http.ResponseWriter, r *http.Request, activityURI string) bool {
	outcome, storedType, err := h.storedOutcome(r.Context(), activityURI)
	switch {
	case err != nil:
		h.logErr(r.Context(), "inbox.duplicate.lookup.error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	case outcome == storedNone:
		return false
	case outcome == storedUnsupported:
		writeRejection(w, r, h.logger, unsupportedRejection(federation.ActivityType(storedType)))
	default:
		w.WriteHeader(http.StatusOK)
	}
	return true
}

// unsupportedRejection is the singleton-endpoint answer for an
// unsupported activity type: 422 with reason unsupported_activity.
func unsupportedRejection(t federation.ActivityType) error {
	return reject(federation.InboxStatusUnsupportedActivity, http.StatusUnprocessableEntity,
		UnsupportedActivityMessage(string(t)))
}

// UnsupportedActivityMessage is the operator-facing explanation stored
// in federation_inbox.last_error and returned to the sender for an
// activity type this release does not apply.
func UnsupportedActivityMessage(activityType string) string {
	return fmt.Sprintf("activity type %q is not applied by this release; recorded as rejected and not retried", activityType)
}

// extractObjectRef pulls (kind, uuid) from the envelope's Object
// per spec §8.2 (`<base>/<kind>/<uuid>`). Returns three outcomes:
//
//   - (kind, uuid, nil)        — known kind, well-formed URL.
//     Stored on the inbox row for
//     admin filtering.
//   - (nil, zero, nil)         — activity has no Object field
//     (Follow, Block, Subscribe etc.)
//     OR the kind is one we don't
//     index on the inbox row. The
//     row still lands; dispatch
//     handles it.
//   - (nil, zero, ErrUnknownObject) — object URL is present but
//     doesn't resolve to a local row.
//     Wrong host, or URL shape isn't
//     `<base>/<kind>/<uuid>`, or UUID
//     portion unparseable. Caller
//     rejects with §12.1 unknown_object.
//
// The host check uses localBaseURL (passed at construction).
// nil-safe — when localBaseURL isn't wired the host check
// is skipped (tests that don't care about it).
func (h *Handler) extractObjectRef(ctx context.Context, env *federation.Envelope) (*string, pgtype.UUID, error) {
	if env.Object == "" {
		return nil, pgtype.UUID{}, nil
	}
	parsed, err := url.Parse(env.Object)
	if err != nil {
		// URL itself doesn't parse — sender shipped a malformed
		// object URL. Maps to unknown_object since we can't
		// extract any useful local reference.
		return nil, pgtype.UUID{}, ErrUnknownObject
	}
	// Host check: if we know our local base URL, the envelope's
	// object MUST point at us. A foreign host means the sender's
	// outbox built the URL wrong (or is referencing a different
	// instance's object), neither of which we can dispatch
	// against.
	if h.localBaseURL != nil {
		if base, err := url.Parse(h.localBaseURL(ctx)); err == nil && base.Host != "" {
			if !strings.EqualFold(parsed.Host, base.Host) {
				return nil, pgtype.UUID{}, ErrUnknownObject
			}
		}
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 2 {
		return nil, pgtype.UUID{}, ErrUnknownObject
	}
	kind := parts[0]
	id, err := uuid.Parse(parts[1])
	if err != nil {
		return nil, pgtype.UUID{}, ErrUnknownObject
	}
	// Singular kinds in URLs (per spec §8.2: /posts/, /assets/
	// etc.) translate to our singular catalogue values.
	switch kind {
	case "posts":
		k := "post"
		return &k, pgtype.UUID{Bytes: id, Valid: true}, nil
	case "assets":
		k := "asset"
		return &k, pgtype.UUID{Bytes: id, Valid: true}, nil
	case "collections":
		k := "collection"
		return &k, pgtype.UUID{Bytes: id, Valid: true}, nil
	case "workspaces":
		k := "workspace"
		return &k, pgtype.UUID{Bytes: id, Valid: true}, nil
	case "brand_kits":
		k := "brand_kit"
		return &k, pgtype.UUID{Bytes: id, Valid: true}, nil
	case "users":
		k := "user"
		return &k, pgtype.UUID{Bytes: id, Valid: true}, nil
	}
	// Known URL shape but the kind segment isn't one we index.
	// This is fine — the row still lands without an object_kind/id
	// and dispatch handles it (e.g. Follow doesn't target an
	// object).
	return nil, pgtype.UUID{}, nil
}

// mapHTTPSigErr translates a httpsig package error into the
// pipeline's typed rejection.
func mapHTTPSigErr(err error) error {
	switch {
	case errors.Is(err, httpsig.ErrUnsignedRequest):
		return reject(federation.InboxStatusUnsigned, http.StatusUnauthorized, err.Error())
	case errors.Is(err, httpsig.ErrUnsupportedAlgorithm):
		return reject(federation.InboxStatusUnsupportedAlgorithm, http.StatusBadRequest, err.Error())
	case errors.Is(err, httpsig.ErrSigMalformed):
		return reject(federation.InboxStatusSigMalformed, http.StatusBadRequest, err.Error())
	case errors.Is(err, httpsig.ErrMissingHeader):
		return reject(federation.InboxStatusSigMalformed, http.StatusBadRequest, err.Error())
	case errors.Is(err, httpsig.ErrUnknownKey):
		return reject(federation.InboxStatusUnknownKey, http.StatusUnauthorized, err.Error())
	case errors.Is(err, httpsig.ErrDigestMismatch):
		return reject(federation.InboxStatusSigInvalid, http.StatusBadRequest, err.Error())
	case errors.Is(err, httpsig.ErrStaleRequest):
		return reject(federation.InboxStatusStaleRequest, http.StatusBadRequest, err.Error())
	case errors.Is(err, httpsig.ErrSigInvalid):
		return reject(federation.InboxStatusSigInvalid, http.StatusUnauthorized, err.Error())
	}
	return reject(federation.InboxStatusError, http.StatusInternalServerError, err.Error())
}

// mapEnvelopeErr translates a federation.Envelope parse error
// into the pipeline's typed rejection.
func mapEnvelopeErr(err error) error {
	switch {
	case errors.Is(err, federation.ErrInvalidContext):
		return reject(federation.InboxStatusInvalidContext, http.StatusBadRequest, err.Error())
	case errors.Is(err, federation.ErrUnknownField):
		return reject(federation.InboxStatusUnknownField, http.StatusBadRequest, err.Error())
	case errors.Is(err, federation.ErrInvalidMember):
		return reject(federation.InboxStatusInvalidMember, http.StatusBadRequest, err.Error())
	case errors.Is(err, federation.ErrMissingField):
		return reject(federation.InboxStatusSigMalformed, http.StatusBadRequest, err.Error())
	case errors.Is(err, federation.ErrInvalidType):
		return reject(federation.InboxStatusInvalidType, http.StatusBadRequest, err.Error())
	case errors.Is(err, federation.ErrInvalidPublished):
		return reject(federation.InboxStatusInvalidPublished, http.StatusBadRequest, err.Error())
	case errors.Is(err, federation.ErrUnsigned):
		// envelope.Unmarshal's ErrUnsigned is the envelope-layer
		// "no signature block" — route to envelope_sig_missing
		// per spec §5.6, NOT to unsigned (which is the request-
		// level HTTP-Sig header missing).
		return reject(federation.InboxStatusEnvelopeSigMissing, http.StatusUnauthorized, err.Error())
	case errors.Is(err, federation.ErrUnsupportedAlg):
		return reject(federation.InboxStatusUnsupportedAlgorithm, http.StatusBadRequest, err.Error())
	}
	return reject(federation.InboxStatusError, http.StatusBadRequest, err.Error())
}

// writeRejection serialises a pipeline rejection to the HTTP
// response. Body shape: {"error":"...","reason":"<§12.1>"} so
// peers can machine-read the failure.
//
// The log line (logRefusal) keeps the §12.1 reason, adds the
// operational reason and bounded metadata, and leaves out the message:
// it can quote the sender's headers or envelope (#73). The message
// still goes back to the sender, and the audit hook still records it
// for a refusal attributed to a peer.
func writeRejection(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	rej, ok := err.(rejection)
	if !ok {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rej.httpStatus)
	body, _ := json.Marshal(map[string]string{
		"error":  rej.message,
		"reason": string(rej.status),
	})
	_, _ = w.Write(body)
	ops := rej.ops
	if ops == "" {
		ops = string(rej.status)
	}
	logRefusal(r.Context(), logger, endpointInbox, ops, rej.httpStatus,
		append([]slog.Attr{slog.String("reason", string(rej.status))}, rej.logAttrs...)...)
}

// auditReject calls the audit hook when wired. nil-safe.
func (h *Handler) auditReject(ctx context.Context, peerID uuid.UUID, reason federation.InboxStatus, activityURI, msg string) {
	if h.rejectAudit == nil {
		return
	}
	h.rejectAudit(ctx, peerID, reason, activityURI, msg)
}

func (h *Handler) logErr(ctx context.Context, msg string, err error) {
	if h.logger != nil {
		h.logger.LogAttrs(ctx, slog.LevelError, msg, slog.String("err", err.Error()))
	}
}

// isUniqueViolation detects a Postgres 23505 unique-constraint
// violation. The activity_uri UNIQUE index surfaces replays here.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

// MemberContext is the federation.ValidateMembers context for an
// envelope from a peer with these negotiated capabilities, on a
// receiver that applies the types applied reports for that peer, whose
// own origin is localOrigin ("" when unknown).
func MemberContext(capabilities []string, applied func(federation.ActivityType) bool, localOrigin string) federation.MemberContext {
	return federation.MemberContext{
		Negotiated:  func(token string) bool { return slices.Contains(capabilities, token) },
		Applied:     applied,
		LocalOrigin: localOrigin,
	}
}

// memberContext is the stage-10a context for peer: what this release
// applies for that peer's negotiated profiles, and this instance's
// origin.
func (h *Handler) memberContext(ctx context.Context, peer PeerInfo) federation.MemberContext {
	origin := ""
	if h.localBaseURL != nil {
		origin = federation.OriginOf(h.localBaseURL(ctx))
	}
	mc := MemberContext(peer.Capabilities,
		func(t federation.ActivityType) bool { return Applies(t, peer.Capabilities) }, origin)
	mc.AssetFields = h.assetFields
	return mc
}

// SetAssetFieldsApplied says whether this receiver applies asset-fields-1
// (#1776, spec v1 §19): set only where the receiver's storage is wired
// (the asset receiver keeps aa:fields with its Update). Unset, every
// aa:fields is refused profile_not_negotiated, as before. It admits
// nothing by itself: ValidateAssetFieldsMembers still requires all four
// tokens in the peer's stored intersection.
func (h *Handler) SetAssetFieldsApplied(on bool) { h.assetFields = on }

// isShareVerb: aa:Share, aa:Unshare and the aa:RevokeShare alias.
func isShareVerb(t federation.ActivityType) bool {
	switch normalizeVerb(t) {
	case federation.ActivityAAShare, federation.ActivityAAUnshare:
		return true
	}
	return false
}

// objectRefFor is extractObjectRef for an activity about a local
// object. A share activity, an aa:AssetVersion or a Create of an asset
// (#1574, federation.IsAssetCreate: a plaintext Create carrying aa:asset)
// and an aa:Provenance (#1577, the origin's event about its own asset) name the
// sender's object, an Undo, a Delete or an Update the sender's own
// earlier activity (#1572), and a conversation-1 Create or Like (#1608)
// the post the sender shared; ValidateMembers has checked that each is on
// the sender's origin, and all are stored without a local reference. A
// sealed comment Create or Like (00131) of a post on the actor's origin from
// a peer with conversation-1 in effect (isSealedPostCandidate, caps the
// peer's) keeps its aa:audience in the ciphertext and names that post too:
// the receipt opens and admits it (sealed_post_receipt.go), never as a
// local object. Every other Create and Like, an owner-directed one among
// them, keeps the local-object lookup.
func (h *Handler) objectRefFor(ctx context.Context, env *federation.Envelope, caps []string) (*string, pgtype.UUID, error) {
	if isShareVerb(env.Type) || env.Type == federation.ActivityUndo || env.Type == federation.ActivityDelete ||
		env.Type == federation.ActivityUpdate || env.Type == federation.ActivityAAAssetVersion ||
		env.Type == federation.ActivityAAProvenance || federation.IsAssetCreate(env) ||
		federation.IsConversationCreate(env) || federation.IsConversationLike(env) ||
		((env.Type == federation.ActivityCreate || env.Type == federation.ActivityLike) && isSealedPostCandidate(env, caps)) {
		return nil, pgtype.UUID{}, nil
	}
	return h.extractObjectRef(ctx, env)
}

// memberRejection maps a ValidateMembers refusal to its §12.1 reason.
func memberRejection(err error) rejection {
	status, code := MemberReason(err)
	return rejection{status: status, httpStatus: code, message: err.Error()}
}

// MemberReason is the §12.1 reason and HTTP status for a
// ValidateMembers refusal: a profile the peer did not negotiate, or an
// activity this receiver does not apply, is 422 (understood, not
// accepted); a malformed or undefined member is 400.
func MemberReason(err error) (federation.InboxStatus, int) {
	switch {
	case errors.Is(err, federation.ErrProfileNotNegotiated):
		return federation.InboxStatusProfileNotNegotiated, http.StatusUnprocessableEntity
	case errors.Is(err, federation.ErrArchivalInvalid):
		return federation.InboxStatusArchivalInvalid, http.StatusBadRequest
	case errors.Is(err, federation.ErrMetadataInvalid):
		return federation.InboxStatusMetadataInvalid, http.StatusBadRequest
	case errors.Is(err, federation.ErrFieldsInvalid):
		return federation.InboxStatusFieldsInvalid, http.StatusBadRequest
	case errors.Is(err, federation.ErrUnsupportedActivity):
		return federation.InboxStatusUnsupportedActivity, http.StatusUnprocessableEntity
	case errors.Is(err, federation.ErrConversationInvalid):
		return federation.InboxStatusConversationInvalid, http.StatusBadRequest
	case errors.Is(err, federation.ErrAudienceRefused):
		return federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity
	case errors.Is(err, federation.ErrUnknownField):
		return federation.InboxStatusUnknownField, http.StatusBadRequest
	}
	return federation.InboxStatusInvalidMember, http.StatusBadRequest
}
