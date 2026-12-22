// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// HTTP admin surface for the federation peers registry —
// /admin/federation/peers CRUD. Phase 1.22.B-a.
//
// Gated on system.admin per ADR 0044's audit surface convention.
// A finer-grained federation.admin capability split is reserved
// for the moderation phase but not needed at v1.

package peer

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// AdminHandler is the openapi-strict adapter for the four
// federation peers admin endpoints.
type AdminHandler struct {
	registry *Registry
}

// NewAdminHandler wires the admin handler to the registry.
func NewAdminHandler(r *Registry) *AdminHandler {
	return &AdminHandler{registry: r}
}

const (
	capAdmin = "system.admin"
	// capRead gates the federation READ surfaces (peers, pending
	// inbound handshakes) so a read-only auditor role can view them
	// without the system.admin wildcard (#356). Every mutation —
	// create/update/delete a peer, initiate/accept a handshake —
	// stays on capAdmin.
	capRead = "federation.read"
)

// ListFederationPeers — GET /admin/federation/peers.
func (h *AdminHandler) ListFederationPeers(
	ctx context.Context,
	req openapi.ListFederationPeersRequestObject,
) (openapi.ListFederationPeersResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ListFederationPeers401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capRead) && !id.Can(capAdmin) {
		return openapi.ListFederationPeers403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: capRead + " capability required"},
		}, nil
	}
	limit := 50
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	peers, err := h.registry.List(ctx, limit)
	if err != nil {
		return nil, err
	}
	items := make([]openapi.FederationPeer, len(peers))
	for i, p := range peers {
		items[i] = peerToAPI(p)
	}
	return openapi.ListFederationPeers200JSONResponse(openapi.FederationPeerList{Items: items}), nil
}

// GetFederationPeer — GET /admin/federation/peers/{id}.
func (h *AdminHandler) GetFederationPeer(
	ctx context.Context,
	req openapi.GetFederationPeerRequestObject,
) (openapi.GetFederationPeerResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.GetFederationPeer401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capRead) && !id.Can(capAdmin) {
		return openapi.GetFederationPeer403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: capRead + " capability required"},
		}, nil
	}
	p, err := h.registry.ByID(ctx, uuid.UUID(req.Id))
	if err != nil {
		if errors.Is(err, ErrPeerNotFound) {
			return openapi.GetFederationPeer404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "peer not found"},
			}, nil
		}
		return nil, err
	}
	out := peerToAPI(*p)
	return openapi.GetFederationPeer200JSONResponse(out), nil
}

// CreateFederationPeer — POST /admin/federation/peers.
//
// Maps:
//   - ErrInstanceURLInvalid / ErrInstancePublicKeyInvalid /
//     ErrTrustTierInvalid / ErrEncryptionPolicyInvalid → 400
//   - UNIQUE-violation on instance_url → 409
//   - everything else → 500
func (h *AdminHandler) CreateFederationPeer(
	ctx context.Context,
	req openapi.CreateFederationPeerRequestObject,
) (openapi.CreateFederationPeerResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.CreateFederationPeer401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.CreateFederationPeer403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.CreateFederationPeer400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "request body required"},
		}, nil
	}

	// Defaults — openapi defaults aren't autowired into request bodies.
	tier := federation.TrustConnected
	if req.Body.TrustTier != nil {
		tier = federation.TrustTier(*req.Body.TrustTier)
	}
	enc := federation.EncryptionPlaintext
	if req.Body.EncryptionPolicy != nil {
		enc = federation.EncryptionPolicy(*req.Body.EncryptionPolicy)
	}
	notes := ""
	if req.Body.Notes != nil {
		notes = *req.Body.Notes
	}
	var enabled *bool
	if req.Body.Enabled != nil {
		v := *req.Body.Enabled
		enabled = &v
	}

	p, err := h.registry.Add(ctx, AddInput{
		InstanceURL:        req.Body.InstanceUrl,
		DisplayName:        req.Body.DisplayName,
		InstancePublicKey:  req.Body.InstancePublicKey,
		TrustTier:          tier,
		EncryptionPolicy:   enc,
		HandshakeByUserRef: id.UserRef,
		Notes:              notes,
		Enabled:            enabled,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrInstanceURLInvalid),
			errors.Is(err, ErrInstancePublicKeyInvalid),
			errors.Is(err, ErrTrustTierInvalid),
			errors.Is(err, ErrEncryptionPolicyInvalid):
			return openapi.CreateFederationPeer400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
			}, nil
		}
		if isUniqueViolation(err) {
			return openapi.CreateFederationPeer409JSONResponse{Error: "a peer with this instance_url already exists"}, nil
		}
		return nil, err
	}
	out := peerToAPI(*p)
	return openapi.CreateFederationPeer201JSONResponse(out), nil
}

// UpdateFederationPeer — PATCH /admin/federation/peers/{id}.
func (h *AdminHandler) UpdateFederationPeer(
	ctx context.Context,
	req openapi.UpdateFederationPeerRequestObject,
) (openapi.UpdateFederationPeerResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.UpdateFederationPeer401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.UpdateFederationPeer403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.UpdateFederationPeer400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "request body required"},
		}, nil
	}
	in := UpdateInput{
		DisplayName:        req.Body.DisplayName,
		Enabled:            req.Body.Enabled,
		Notes:              req.Body.Notes,
		ShareInVisibleList: req.Body.ShareInVisibleList,
		Blocked:            req.Body.Blocked,
		InboundMuted:       req.Body.InboundMuted,
		ActorUserRef:       id.UserRef,
	}
	if req.Body.InboundFilters != nil {
		fs := make([]string, 0, len(*req.Body.InboundFilters))
		for _, f := range *req.Body.InboundFilters {
			fs = append(fs, string(f))
		}
		in.InboundFilters = &fs
	}
	if req.Body.TrustTier != nil {
		v := federation.TrustTier(*req.Body.TrustTier)
		in.TrustTier = &v
	}
	if req.Body.EncryptionPolicy != nil {
		v := federation.EncryptionPolicy(*req.Body.EncryptionPolicy)
		in.EncryptionPolicy = &v
	}
	p, err := h.registry.Update(ctx, uuid.UUID(req.Id), in)
	if err != nil {
		switch {
		case errors.Is(err, ErrPeerNotFound):
			return openapi.UpdateFederationPeer404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "peer not found"},
			}, nil
		case errors.Is(err, ErrTrustTierInvalid),
			errors.Is(err, ErrEncryptionPolicyInvalid),
			errors.Is(err, ErrPeerBlockConflict),
			errors.Is(err, federation.ErrInboundFilterInvalid):
			return openapi.UpdateFederationPeer400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
			}, nil
		case errors.Is(err, ErrPeerBlocked):
			return openapi.UpdateFederationPeer409JSONResponse{Error: "peer is blocked: unblock it before resuming it"}, nil
		}
		return nil, err
	}
	out := peerToAPI(*p)
	return openapi.UpdateFederationPeer200JSONResponse(out), nil
}

// DeleteFederationPeer — DELETE /admin/federation/peers/{id}.
func (h *AdminHandler) DeleteFederationPeer(
	ctx context.Context,
	req openapi.DeleteFederationPeerRequestObject,
) (openapi.DeleteFederationPeerResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.DeleteFederationPeer401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.DeleteFederationPeer403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	if err := h.registry.Delete(ctx, uuid.UUID(req.Id)); err != nil {
		if errors.Is(err, ErrPeerNotFound) {
			return openapi.DeleteFederationPeer404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "peer not found"},
			}, nil
		}
		if errors.Is(err, ErrPeerBlocked) {
			return openapi.DeleteFederationPeer409JSONResponse{Error: "peer is blocked: removing it would forget the block; unblock it first"}, nil
		}
		return nil, err
	}
	return openapi.DeleteFederationPeer204Response{}, nil
}

// --- helpers -------------------------------------------------------------

func peerToAPI(p Peer) openapi.FederationPeer {
	share := p.ShareInVisibleList
	out := openapi.FederationPeer{
		Id:                 p.ID,
		InstanceUrl:        p.InstanceURL,
		DisplayName:        p.DisplayName,
		InstancePublicKey:  p.InstancePublicKey,
		Status:             openapi.FederationPeerStatus(p.Status),
		TrustTier:          openapi.FederationPeerTrustTier(p.TrustTier),
		EncryptionPolicy:   openapi.FederationPeerEncryptionPolicy(p.EncryptionPolicy),
		Enabled:            p.Enabled,
		Blocked:            p.Blocked,
		InboundMuted:       p.InboundMuted,
		InboundFilters:     inboundFiltersToAPI(p.InboundFilters),
		HandshakeByUserRef: p.HandshakeByUserRef,
		Notes:              p.Notes,
		ShareInVisibleList: &share,
	}
	if p.HandshakeAt.Valid {
		out.HandshakeAt = p.HandshakeAt.Time
	}
	if p.LastSeenAt.Valid {
		t := p.LastSeenAt.Time
		out.LastSeenAt = &t
	}
	return out
}

// inboundFiltersToAPI is the peer's filters as the API's enum values,
// never null.
func inboundFiltersToAPI(fs []string) []openapi.FederationInboundFilter {
	out := make([]openapi.FederationInboundFilter, 0, len(fs))
	for _, f := range fs {
		out = append(out, openapi.FederationInboundFilter(f))
	}
	return out
}

// isUniqueViolation detects a Postgres unique-constraint
// violation (SQLSTATE 23505) so the handler can map it to 409.
// Kept inline here because peer is the only consumer; if more
// packages need it we promote to a shared helper.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	// Fallback string match for drivers that wrap without the
	// typed error — unlikely but defensive.
	return strings.Contains(strings.ToLower(err.Error()), "duplicate key")
}

// --- handshake admin endpoints (Phase 1.22.B-b) -------------------------

// AdminHandshakeHandler is the admin-side handshake control
// surface — initiate outbound, list pending inbound, accept
// inbound. Separate from AdminHandler so the wiring stays
// composable (handshake needs the Engine + identity manager;
// CRUD doesn't).
type AdminHandshakeHandler struct {
	registry *Registry
	engine   *Engine
	// renegotiated, when set, records each renegotiation attempt
	// (audit.Recorder.PeerRenegotiated).
	renegotiated RenegotiationAudit
}

// RenegotiationAudit records one renegotiation attempt: the acting
// admin, the peer, the outcome ("renegotiated", "refused", "failed"),
// the reason for a refusal or failure, and the stored intersection
// before and after.
type RenegotiationAudit func(ctx context.Context, req *http.Request, actorUserRef int64,
	peerID, outcome, reason string, previous, current []string)

// NewAdminHandshakeHandler wires the admin handshake surface.
func NewAdminHandshakeHandler(r *Registry, e *Engine) *AdminHandshakeHandler {
	return &AdminHandshakeHandler{registry: r, engine: e}
}

// SetRenegotiationAudit installs the renegotiation audit hook.
func (h *AdminHandshakeHandler) SetRenegotiationAudit(fn RenegotiationAudit) { h.renegotiated = fn }

// InitiateFederationHandshake — POST /admin/federation/peers/initiate.
func (h *AdminHandshakeHandler) InitiateFederationHandshake(
	ctx context.Context,
	req openapi.InitiateFederationHandshakeRequestObject,
) (openapi.InitiateFederationHandshakeResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.InitiateFederationHandshake401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.InitiateFederationHandshake403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.InitiateFederationHandshake400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "request body required"},
		}, nil
	}
	display := ""
	if req.Body.DisplayName != nil {
		display = *req.Body.DisplayName
	}
	p, err := h.engine.InitiateOffer(ctx, req.Body.InstanceUrl, display, id.UserRef)
	if err != nil {
		// We always created the local row before the POST attempt,
		// so a POST failure surfaces here AS WELL AS via the
		// returned peer's notes. The HTTP shape returns 201 with
		// the row and the failure in notes: the admin sees a
		// pending_outbound row with the reason and can pair by URL
		// again, which re-sends the offer on that row (#1592).
		if errors.Is(err, ErrInstanceURLInvalid) {
			return openapi.InitiateFederationHandshake400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
			}, nil
		}
		if errors.Is(err, ErrPeerBlocked) {
			return openapi.InitiateFederationHandshake409JSONResponse{Error: "peer is blocked: nothing was sent; unblock it first"}, nil
		}
		if p != nil {
			return openapi.InitiateFederationHandshake201JSONResponse(peerToAPI(*p)), nil
		}
		return nil, err
	}
	return openapi.InitiateFederationHandshake201JSONResponse(peerToAPI(*p)), nil
}

// ListFederationPendingInbound — GET /admin/federation/peers/pending-inbound.
func (h *AdminHandshakeHandler) ListFederationPendingInbound(
	ctx context.Context,
	req openapi.ListFederationPendingInboundRequestObject,
) (openapi.ListFederationPendingInboundResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ListFederationPendingInbound401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capRead) && !id.Can(capAdmin) {
		return openapi.ListFederationPendingInbound403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: capRead + " capability required"},
		}, nil
	}
	peers, err := h.registry.listPendingInbound(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]openapi.FederationPeer, len(peers))
	for i, p := range peers {
		items[i] = peerToAPI(p)
	}
	return openapi.ListFederationPendingInbound200JSONResponse(openapi.FederationPeerList{Items: items}), nil
}

// AcceptFederationPeer — POST /admin/federation/peers/{id}/accept.
func (h *AdminHandshakeHandler) AcceptFederationPeer(
	ctx context.Context,
	req openapi.AcceptFederationPeerRequestObject,
) (openapi.AcceptFederationPeerResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.AcceptFederationPeer401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.AcceptFederationPeer403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	p, err := h.registry.ByID(ctx, uuid.UUID(req.Id))
	if err != nil {
		if errors.Is(err, ErrPeerNotFound) {
			return openapi.AcceptFederationPeer404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "peer not found"},
			}, nil
		}
		return nil, err
	}
	if err := h.engine.AcceptInbound(ctx, *p); err != nil {
		if errors.Is(err, ErrPeerBlocked) {
			return openapi.AcceptFederationPeer409JSONResponse{Error: "peer is blocked: nothing was sent; unblock it first"}, nil
		}
		// The row goes connected only after the peer accepts the
		// confirm (#1592), so a failure leaves it pending_inbound,
		// with the reason in its notes, and the admin can accept
		// again. Report it; never a 200 with a connected row.
		return openapi.AcceptFederationPeer400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
		}, nil
	}
	updated, _ := h.registry.ByID(ctx, uuid.UUID(req.Id))
	return openapi.AcceptFederationPeer200JSONResponse(peerToAPI(*updated)), nil
}

// RenegotiateFederationPeer: POST /admin/federation/peers/{id}/renegotiate
// (spec v1 §16.2). system.admin only, checked before the peer is read or
// anything is sent. Every attempt on an existing peer is audited, refused
// and failed ones included; an unknown peer is a 404 with no audit row.
func (h *AdminHandshakeHandler) RenegotiateFederationPeer(
	ctx context.Context,
	req openapi.RenegotiateFederationPeerRequestObject,
) (openapi.RenegotiateFederationPeerResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.RenegotiateFederationPeer401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.RenegotiateFederationPeer403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	peerID := uuid.UUID(req.Id)
	res, err := h.engine.Renegotiate(ctx, peerID)
	if errors.Is(err, ErrPeerNotFound) {
		return openapi.RenegotiateFederationPeer404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "peer not found"},
		}, nil
	}
	if res == nil {
		return nil, err
	}
	outcome, reason := "renegotiated", ""
	switch {
	case errors.Is(err, ErrRenegotiateState):
		outcome, reason = "refused", err.Error()
	case err != nil:
		outcome, reason = "failed", err.Error()
	}
	if h.renegotiated != nil {
		h.renegotiated(ctx, nil, id.UserRef, peerID.String(), outcome, reason,
			capabilityStrings(res.Previous), capabilityStrings(res.Current))
	}
	body := openapi.FederationPeerRenegotiation{
		Peer:                 peerToAPI(*res.Peer),
		PreviousCapabilities: capabilityStrings(res.Previous),
		Capabilities:         capabilityStrings(res.Current),
	}
	switch outcome {
	case "refused":
		return openapi.RenegotiateFederationPeer409JSONResponse{Error: err.Error()}, nil
	case "failed":
		msg := err.Error()
		body.Error = &msg
		return openapi.RenegotiateFederationPeer502JSONResponse(body), nil
	}
	return openapi.RenegotiateFederationPeer200JSONResponse(body), nil
}

// capabilityStrings is a stored intersection as plain strings, never nil.
func capabilityStrings(c CapabilitySet) []string {
	out := make([]string, 0, len(c))
	for _, t := range c {
		out = append(out, string(t))
	}
	return out
}
