// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Batched inbox endpoint per spec §10.4 + the 1.22.D design
// proposal §3.10. Phase 1.22.D-b-5.
//
// Amortises HTTP-Sig + TLS overhead across multiple envelopes
// in one request. HTTP-Sig signs the WHOLE batched body; per-
// envelope status reporting in the response so the sender can
// retry individual failures.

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
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/httpsig"
)

// MaxBatchSize is the cap per spec §10.4.
const MaxBatchSize = 50

// MaxBatchBodyBytes is the cap per spec §10.4 (1MB total).
const MaxBatchBodyBytes = 1 << 20

// batchRequest is the on-wire shape for POST /federation/inbox/batch.
type batchRequest struct {
	Envelopes []json.RawMessage `json:"envelopes"`
}

// batchResult is one entry in the per-envelope response array.
type batchResult struct {
	ActivityURI string `json:"activity_uri"`
	Status      string `json:"status"` // accepted | replayed | rejected
	Reason      string `json:"reason"` // §12.1 reject reason; empty for accepted/replayed
}

// batchResponse is the wire shape per spec §10.4.
type batchResponse struct {
	Results []batchResult `json:"results"`
}

// PostInboxBatch is the chi handler for POST /federation/inbox/batch.
// Mounted alongside PostInbox in server.go.
func (h *Handler) PostInboxBatch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Every refusal before the per-envelope stage is logged with
	// logRefusal (#73): a stable reason, the status and bounded
	// metadata, never the body, headers or error text. Signature
	// failures use the singleton endpoint's §12.1 reasons. The wire
	// answers are unchanged.
	refused := func(ops string, status int, attrs ...slog.Attr) {
		logRefusal(ctx, h.logger, endpointInboxBatch, ops, status, attrs...)
	}

	// 1. Drain + cap body.
	if r.Body == nil {
		refused(opsMissingBody, http.StatusBadRequest)
		http.Error(w, "missing body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()
	limited := io.LimitReader(r.Body, MaxBatchBodyBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		refused(opsUnreadableBody, http.StatusBadRequest)
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if int64(len(body)) > MaxBatchBodyBytes {
		refused(opsPayloadTooLarge, http.StatusRequestEntityTooLarge, slog.Int64("limit_bytes", MaxBatchBodyBytes))
		http.Error(w, "batch body exceeds 1MB", http.StatusRequestEntityTooLarge)
		return
	}

	// 2. Parse Signature header.
	sigParams, err := httpsig.ParseSignatureHeader(r.Header.Get("Signature"))
	if err != nil {
		refused(string(httpSigReason(err)), mapHTTPSigErrCode(err))
		writeBatchError(w, mapHTTPSigErrCode(err), err.Error())
		return
	}

	// 3. Resolve peer. Not authenticated yet: the refusals up to
	// and including step 4 name no peer in the log.
	peer, err := h.lookup.ByKeyID(ctx, sigParams.KeyID)
	if err != nil {
		if errors.Is(err, ErrPeerNotFound) {
			refused(string(federation.InboxStatusUnknownPeer), http.StatusUnauthorized)
			writeBatchError(w, http.StatusUnauthorized, "keyId does not resolve to any known peer")
			return
		}
		h.logErr(ctx, "inbox_batch.peer.lookup.error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !peer.Enabled || !peer.Connected {
		if peer.Blocked {
			// #73: the same answer on the wire; the local log says why.
			refused(string(federation.InboxStatusPeerDisabled), http.StatusForbidden, slog.String("local_reason", "peer blocked"))
		} else {
			refused(string(federation.InboxStatusPeerDisabled), http.StatusForbidden)
		}
		writeBatchError(w, http.StatusForbidden, "peer disabled or not connected")
		return
	}

	// 4. Verify HTTP-Sig covers the WHOLE batched body.
	resolver := func(keyID string) (ed25519.PublicKey, error) {
		if keyID != sigParams.KeyID || len(peer.InstancePublicKey) == 0 {
			return nil, httpsig.ErrUnknownKey
		}
		return peer.InstancePublicKey, nil
	}
	if _, err := httpsig.Verify(r, body, resolver, h.clock()); err != nil {
		refused(string(httpSigReason(err)), mapHTTPSigErrCode(err))
		writeBatchError(w, mapHTTPSigErrCode(err), err.Error())
		return
	}

	// 5. Per-peer rate limit. ONE token per batch (not per
	// envelope) — the §5.5 addition A budget is intentionally
	// expressed in REQUESTS not envelopes; batching is the
	// efficiency win.
	if ok, wait := h.limiter.Allow(peer.ID); !ok {
		retry := int(wait.Seconds())
		refused(opsRateLimited, http.StatusTooManyRequests, rateLimitedAttrs(peer.ID, retry)...)
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retry))
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	// 6. Parse the batch envelope.
	var batch batchRequest
	if err := json.Unmarshal(body, &batch); err != nil {
		refused(opsMalformedBatch, http.StatusBadRequest)
		http.Error(w, "malformed batch body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(batch.Envelopes) == 0 {
		writeBatchOK(w, batchResponse{Results: []batchResult{}})
		return
	}
	if len(batch.Envelopes) > MaxBatchSize {
		refused(opsBatchTooLarge, http.StatusBadRequest, slog.Int("max_envelopes", MaxBatchSize))
		http.Error(w, fmt.Sprintf("batch size %d exceeds cap %d", len(batch.Envelopes), MaxBatchSize), http.StatusBadRequest)
		return
	}

	// 7. Per-envelope processing. A per-envelope REJECTION does not
	// abort siblings. A STORAGE failure does (#1569): every result
	// in a 200 body is final for the sender, so an envelope the
	// receiver could not store must not appear in one. The whole
	// batch answers 503, which the sender's outbox retries; on the
	// retry, siblings already stored are answered from their stored
	// rows (replayed, or the same rejection).
	// #1608: a peer with conversation-1 in effect is held to the pending
	// bound for the batch as a whole (batch_pending.go).
	if h.boundsBatch(peer) {
		h.postBoundedBatch(ctx, w, peer, sigParams.KeyID, batch.Envelopes)
		return
	}
	results := make([]batchResult, 0, len(batch.Envelopes))
	for _, raw := range batch.Envelopes {
		res, err := h.processBatchEnvelope(ctx, peer, sigParams.KeyID, raw)
		if err != nil {
			h.logErr(ctx, "inbox_batch.storage.error", err)
			writeBatchError(w, http.StatusServiceUnavailable,
				"temporarily unable to store an envelope; retry the batch")
			return
		}
		results = append(results, res)
	}

	writeBatchOK(w, batchResponse{Results: results})
}

// processBatchEnvelope runs the per-envelope subset of the
// PostInbox pipeline (stages 7-12 — stored-id answer, host check,
// encryption gate, structural-sig check, unsupported-type gate,
// INSERT): prepareBatchEnvelope, then storeBatchEnvelope.
//
// Stages 1-6 (HTTP-level: rate limit, sig verify, body parse)
// already ran ONCE for the whole batch in PostInboxBatch above.
//
// Returns a typed batchResult for every per-envelope outcome; the
// outer loop continues past rejections per spec §10.4. A non-nil
// error means the envelope could not be stored or its stored row
// could not be read: a transient failure the caller turns into a
// whole-batch 503 (#1569), never a result.
func (h *Handler) processBatchEnvelope(ctx context.Context, peer PeerInfo, keyID string, raw json.RawMessage) (batchResult, error) {
	p, err := h.prepareBatchEnvelope(ctx, peer, keyID, raw)
	if err != nil {
		return batchResult{}, err
	}
	return h.storeBatchEnvelope(ctx, peer, keyID, p)
}

// batchPrep is one envelope after prepareBatchEnvelope: answered already
// (done, with its result), or verified and waiting for its storage stage
// (storeBatchEnvelope) with what that stage needs.
type batchPrep struct {
	activityURI string
	done        bool
	result      batchResult
	raw         json.RawMessage
	env         *federation.Envelope
	verified    VerifiedActorKey
	// unsupported: stage 10a found an activity this release does not
	// apply; storeBatchEnvelope records it.
	unsupported bool
	// opening is a sealed post record's open, made here (#1608).
	opening sealedOpening
}

func answered(activityURI, status string, reason federation.InboxStatus) batchPrep {
	return batchPrep{activityURI: activityURI, done: true,
		result: batchResult{ActivityURI: activityURI, Status: status, Reason: string(reason)}}
}

// prepareBatchEnvelope is everything of one envelope that reads no state
// another envelope of the same batch may write, and every network lookup:
// the stored-id answer from what is committed, the envelope's parse and
// structural checks, its actor signature (the actor key resolution and its
// pending key list), stage 10a's member validation, and a sealed post
// record's open. It stores no inbox row. A bounded batch prepares every
// envelope before it takes the peer's admission lock (batch_pending.go).
// A non-nil error is transient, as in processBatchEnvelope.
func (h *Handler) prepareBatchEnvelope(ctx context.Context, peer PeerInfo, keyID string, raw json.RawMessage) (batchPrep, error) {
	// Peek activity_uri for the result envelope (even on
	// rejection we want to surface the id so the sender can
	// pair the result with its source).
	activityURI, err := peekActivityID([]byte(raw))
	if err != nil {
		return answered("", "rejected", federation.InboxStatusInvalidContext), nil
	}

	// A stored id is answered from its stored row before any parse,
	// type gate, object check or insert (#1569), exactly as PostInbox
	// stage 7: "replayed" if accepted, the original rejection if
	// refused as unsupported, a whole-batch 503 if the read fails.
	// Nothing stored: continue as a first delivery.
	// #1608, §16.8: a repeat of a stored conversation-1 Create is verified
	// in full and compared below, never answered from the row alone.
	conv, cerr := h.storedConversation(ctx, activityURI)
	if cerr != nil {
		return batchPrep{}, fmt.Errorf("stored lookup %s: %w", activityURI, cerr)
	}
	if !conv {
		if res, answeredNow, err := h.storedBatchResult(ctx, activityURI); err != nil {
			return batchPrep{}, err
		} else if answeredNow {
			return batchPrep{activityURI: activityURI, done: true, result: res}, nil
		}
	}

	// Strict-parse envelope.
	env, err := federation.Unmarshal([]byte(raw))
	if err != nil {
		rej := mapEnvelopeErr(err).(rejection)
		h.auditReject(ctx, peer.ID, rej.status, activityURI, err.Error())
		return answered(activityURI, "rejected", rej.status), nil
	}
	if env.Context != federation.ContextV1 {
		h.auditReject(ctx, peer.ID, federation.InboxStatusInvalidContext, activityURI, env.Context)
		return answered(activityURI, "rejected", federation.InboxStatusInvalidContext), nil
	}
	if env.Encrypted != nil {
		h.auditReject(ctx, peer.ID, federation.InboxStatusEncryptionNotSupported, activityURI,
			"encrypted envelope received; X25519 decryption ships in 1.22.I")
		return answered(activityURI, "rejected", federation.InboxStatusEncryptionNotSupported), nil
	}
	// Structural envelope-sig check (spec §5.6).
	if env.Signature == nil ||
		env.Signature.Type == "" ||
		env.Signature.PublicKey == "" ||
		env.Signature.Value == "" {
		h.auditReject(ctx, peer.ID, federation.InboxStatusEnvelopeSigMissing, activityURI,
			"envelope signature block absent or malformed")
		return answered(activityURI, "rejected", federation.InboxStatusEnvelopeSigMissing), nil
	}
	if env.Signature.Type != federation.SignatureAlgEd25519 {
		h.auditReject(ctx, peer.ID, federation.InboxStatusUnsupportedAlgorithm, activityURI,
			"signature.type="+string(env.Signature.Type))
		return answered(activityURI, "rejected", federation.InboxStatusUnsupportedAlgorithm), nil
	}

	// Actor signature (#1526): same check and answers as PostInbox
	// stage 10b. A key that cannot be obtained right now is a
	// transient failure, which the caller turns into the
	// whole-batch 503: this envelope is not stored, and envelopes
	// stored earlier in the batch are answered from their stored
	// rows when the sender retries (#1569). verified is stored by the
	// insert below, as in PostInbox (#1581); pending is the key list
	// this envelope's resolution captured, if any.
	verified, pending, err := h.verifyActorSignature(ctx, peer, env)
	if err != nil {
		var transient actorKeyTransientError
		if errors.As(err, &transient) {
			return batchPrep{}, fmt.Errorf("actor key for %s: %w", activityURI, err)
		}
		rej := err.(rejection)
		h.auditReject(ctx, peer.ID, rej.status, activityURI, rej.message)
		return answered(activityURI, "rejected", rej.status), nil
	}
	// #1581: as in PostInbox, this envelope's own pending list, applied
	// once, before stage 10a and the insert. Siblings never see it.
	h.applyPendingKeyList(ctx, peer, env.Actor, verified, pending)

	p := batchPrep{activityURI: activityURI, raw: raw, env: env, verified: verified}
	// Unsupported activity type (#1569): same gate, same stored row
	// and same answer as PostInbox stage 10a.
	// Stage 10a, as in PostInbox (#1569, #1580).
	if err := federation.ValidateMembers(env, h.memberContext(ctx, peer)); err != nil {
		if errors.Is(err, federation.ErrUnsupportedActivity) {
			p.unsupported = true
			return p, nil
		}
		status, _ := MemberReason(err)
		h.auditReject(ctx, peer.ID, status, activityURI, err.Error())
		return answered(activityURI, "rejected", status), nil
	}
	// #1608: a sealed post record's authenticated open (its key and
	// account lookups), before any storage.
	p.opening = h.openSealedPost(ctx, peer, env)
	return p, nil
}

// storeBatchEnvelope is the rest of one prepared envelope: the stored-id
// answer again (an earlier envelope of the same batch may have stored the
// id), the unsupported record, the object reference, the conversation-1
// admission at receipt (which sees what earlier envelopes of the same
// batch stored: an admitted aa:Share, for a dependent activity) and the
// insert or the repeated-id answer. In a bounded batch it runs inside the
// batch's transaction (h bound to it).
func (h *Handler) storeBatchEnvelope(ctx context.Context, peer PeerInfo, keyID string, p batchPrep) (batchResult, error) {
	if p.done {
		return p.result, nil
	}
	activityURI, env, raw, verified := p.activityURI, p.env, p.raw, p.verified
	conv, cerr := h.storedConversation(ctx, activityURI)
	if cerr != nil {
		return batchResult{}, fmt.Errorf("stored lookup %s: %w", activityURI, cerr)
	}
	if !conv {
		if res, answered, err := h.storedBatchResult(ctx, activityURI); err != nil || answered {
			return res, err
		}
	}
	if p.unsupported {
		outcome, _, err := h.recordUnsupported(ctx, peer.ID, keyID, activityURI, env, []byte(raw))
		switch {
		case err != nil:
			return batchResult{}, fmt.Errorf("record unsupported %s: %w", activityURI, err)
		case outcome == storedAccepted:
			return batchResult{ActivityURI: activityURI, Status: "replayed"}, nil
		}
		return batchResult{ActivityURI: activityURI, Status: "rejected", Reason: string(federation.InboxStatusUnsupportedActivity)}, nil
	}

	// Object-ref extraction (host check via the singleton
	// PostInbox path; surfaces unknown_object for foreign-host
	// or bad-shape URLs).
	objectKindPtr, objectIDPtr, err := h.objectRefFor(ctx, env, peer.Capabilities)
	if err != nil {
		if errors.Is(err, ErrUnknownObject) {
			h.auditReject(ctx, peer.ID, federation.InboxStatusUnknownObject, activityURI,
				"object URL does not resolve to a local row")
			return batchResult{ActivityURI: activityURI, Status: "rejected", Reason: string(federation.InboxStatusUnknownObject)}, nil
		}
		// Other extraction errors — surface as error reason but
		// don't fail the whole batch.
		return batchResult{ActivityURI: activityURI, Status: "rejected", Reason: string(federation.InboxStatusError)}, nil
	}

	// INSERT (idempotent via UNIQUE on activity_uri).
	// #1608: the same conversation-1 admission as PostInbox
	// (receiptAdmission). A transient failure, a sealed open included, is
	// the whole-batch 503: this envelope is not stored.
	sealed, rej, err := h.receiptAdmission(ctx, peer, env, p.opening)
	if err != nil {
		return batchResult{}, fmt.Errorf("admit %s: %w", activityURI, err)
	}
	if rej != nil {
		if rej.status == federation.InboxStatusError {
			return batchResult{}, fmt.Errorf("admit %s: %s", activityURI, rej.message)
		}
		h.auditReject(ctx, peer.ID, rej.status, activityURI, rej.message)
		return batchResult{ActivityURI: activityURI, Status: "rejected", Reason: string(rej.status)}, nil
	}
	if sealed != nil && sealed.repeat {
		// An identical repeat of an admitted sealed post record, as
		// PostInbox answers it.
		return batchResult{ActivityURI: activityURI, Status: "replayed"}, nil
	}
	// #73: the same inbound policy decision as PostInbox.
	if rej := receiptPolicyRejection(peer, env, sealed); rej != nil {
		h.auditReject(ctx, peer.ID, rej.status, activityURI, rej.message)
		return batchResult{ActivityURI: activityURI, Status: "rejected", Reason: string(rej.status)}, nil
	}
	_, err = h.storeReceipt(ctx, InsertInboxParams{
		ActivityUri:  activityURI,
		PeerID:       pgtype.UUID{Bytes: peer.ID, Valid: true},
		ActorUri:     env.Actor,
		ActivityType: string(env.Type),
		ObjectKind:   objectKindPtr,
		ObjectID:     objectIDPtr,
		EnvelopeJson: []byte(raw),
		HttpSigKey:   keyID,
		// #1581: the key stage 10b verified under, with its lifetime.
		VerifiedKeyLifetime: &verified.Lifetime,
		VerifiedSigningKey:  verified.PublicKey,
	}, sealed, conversationReceiptFor(env, sealed))
	if err != nil {
		if repeat, _ := repeatFor(env, sealed); isUniqueViolation(err) && federation.IsConversationActivity(repeat) {
			// #1608: as PostInbox (conversation_claim_intake.go). A claim that
			// cannot be stored now is the whole-batch 503.
			rej, cerr := h.repeatedDelivery(ctx, peer.ID, keyID, []byte(raw), env, sealed, verified)
			if cerr != nil {
				return batchResult{}, fmt.Errorf("claim %s: %w", activityURI, cerr)
			}
			if rej != nil {
				if rej.status == federation.InboxStatusError {
					return batchResult{}, fmt.Errorf("replay %s: %s", activityURI, rej.message)
				}
				h.auditReject(ctx, peer.ID, rej.status, activityURI, rej.message)
				return batchResult{ActivityURI: activityURI, Status: "rejected", Reason: string(rej.status)}, nil
			}
			return batchResult{ActivityURI: activityURI, Status: "replayed"}, nil
		}
		if isUniqueViolation(err) {
			// Answer from the stored row (#1569), as PostInbox does.
			res, answered, lerr := h.storedBatchResult(ctx, activityURI)
			if lerr == nil && !answered {
				lerr = errNoStoredRow
			}
			return res, lerr
		}
		// Not stored: transient for the sender (whole-batch 503),
		// not a terminal "rejected" (#1569).
		return batchResult{}, fmt.Errorf("insert %s: %w", activityURI, err)
	}
	return batchResult{ActivityURI: activityURI, Status: "accepted"}, nil
}

// storedBatchResult answers an activity id from its stored row:
// "replayed" if it was accepted, rejected with unsupported_activity if
// it was refused as unsupported (#1569). answered=false means no row
// is stored, so there is nothing to answer from and no receipt may be
// given. err means the row could not be read (transient).
func (h *Handler) storedBatchResult(ctx context.Context, activityURI string) (res batchResult, answered bool, err error) {
	outcome, _, err := h.storedOutcome(ctx, activityURI)
	switch {
	case err != nil:
		return batchResult{}, false, err
	case outcome == storedNone:
		return batchResult{}, false, nil
	case outcome == storedUnsupported:
		return batchResult{ActivityURI: activityURI, Status: "rejected", Reason: string(federation.InboxStatusUnsupportedActivity)}, true, nil
	}
	return batchResult{ActivityURI: activityURI, Status: "replayed"}, true, nil
}

// mapHTTPSigErrCode returns the HTTP status code for a httpsig
// error — used by the batch handler's top-of-stack failures
// (the per-envelope path doesn't call this since envelope-
// level failures don't translate to HTTP codes).
func mapHTTPSigErrCode(err error) int {
	switch {
	case errors.Is(err, httpsig.ErrUnsignedRequest),
		errors.Is(err, httpsig.ErrUnknownKey),
		errors.Is(err, httpsig.ErrSigInvalid):
		return http.StatusUnauthorized
	case errors.Is(err, httpsig.ErrStaleRequest),
		errors.Is(err, httpsig.ErrUnsupportedAlgorithm),
		errors.Is(err, httpsig.ErrSigMalformed),
		errors.Is(err, httpsig.ErrMissingHeader),
		errors.Is(err, httpsig.ErrDigestMismatch):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func writeBatchOK(w http.ResponseWriter, resp batchResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func writeBatchError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// Local helpers re-exported from the singleton path so the
// batch handler doesn't depend on import order.

// Ensure imports stay live in case the per-envelope path's
// rejected-status surface evolves.
var (
	_ = uuid.UUID{}
	_ = (*slog.Logger)(nil)
	_ = url.Parse
	_ = strings.TrimRight
)
