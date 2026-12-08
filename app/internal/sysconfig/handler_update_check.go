// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package sysconfig

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// ---------------------------------------------------------------------------
// Release update check (#1518, ADR 0107): the admin endpoints
// ---------------------------------------------------------------------------
//
// GET  /admin/system/update-check          system.config.read  (or system.admin)
// PUT  /admin/system/update-check          system.config.write (or system.admin)
// POST /admin/system/update-check/dismiss  system.config.write (or system.admin)
//
// These endpoints only read and write the stored consent and the
// dismissal. Nothing here sends a request: the checker's production
// lifecycle and its receiver are a later slice.
//
// GET is the only endpoint that returns the status and the notice. The
// two mutations answer 204 with no body, so a caller that holds
// system.config.write but not system.config.read learns nothing it could
// not GET.
//
// The effective state is consent AND NOT the environment lock, and the
// lock always wins: turning the check on while AA_UPDATE_CHECK locks it
// off is refused without touching the stored consent.
//
// Update state is admin-only. It is not part of GET /build-info or any
// anonymous boot payload, and nothing here is reachable without the
// configuration capability.

// UpdateCheckRules are the release rules these endpoints need from
// package updatecheck. They are injected rather than imported because
// updatecheck imports this package.
type UpdateCheckRules struct {
	// Notice returns the notice for the running build current and the
	// stored state: the latest release and a validated release-notes
	// link, and true, only when the stored answer names a valid release
	// newer than current that has not been dismissed.
	Notice func(current string, st UpdateCheckState) (latestVersion, releaseNotesURL string, ok bool)
	// IsRelease reports whether v is a stable release version.
	IsRelease func(v string) bool
	// Newer reports whether candidate is a release newer than current.
	Newer func(current, candidate string) bool
}

// GetUpdateCheck reports the consent, the lock, the running version and
// the notice, if one applies. version is the running build's version.
func (h *Handler) GetUpdateCheck(
	ctx context.Context,
	_ openapi.GetUpdateCheckRequestObject,
	version string,
) (openapi.GetUpdateCheckResponseObject, error) {
	if _, denied := h.requireCap(ctx, CapConfigRead); denied != nil {
		switch e := denied.(type) {
		case errUnauthenticated:
			return openapi.GetUpdateCheck401JSONResponse{
				UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
			}, nil
		case errForbidden:
			return openapi.GetUpdateCheck403JSONResponse{
				ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "missing capability: " + e.Cap},
			}, nil
		}
	}
	st, err := h.updateCheckStatus(ctx, version)
	if err != nil {
		return nil, err
	}
	return openapi.GetUpdateCheck200JSONResponse(st), nil
}

// UpdateUpdateCheck stores the admin's consent. enabled must be an
// explicit true or false: a missing body, or a missing or null enabled,
// is refused with 400 before anything is read, stored or audited.
// Enabling while locked is refused with 409 and changes nothing;
// disabling is always accepted. Success is 204 with no body.
func (h *Handler) UpdateUpdateCheck(
	ctx context.Context,
	req openapi.UpdateUpdateCheckRequestObject,
	_ string,
) (openapi.UpdateUpdateCheckResponseObject, error) {
	id, denied := h.requireCap(ctx, CapConfigWrite)
	if denied != nil {
		switch e := denied.(type) {
		case errUnauthenticated:
			return openapi.UpdateUpdateCheck401JSONResponse{
				UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
			}, nil
		case errForbidden:
			return openapi.UpdateUpdateCheck403JSONResponse{
				ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "missing capability: " + e.Cap},
			}, nil
		}
	}
	if req.Body == nil || req.Body.Enabled == nil {
		return openapi.UpdateUpdateCheck400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "enabled is required and must be true or false"},
		}, nil
	}
	enable := *req.Body.Enabled
	if enable && h.UpdateCheckLocked {
		return openapi.UpdateUpdateCheck409JSONResponse{
			Error: "the update check is locked off by AA_UPDATE_CHECK; consent was not changed",
		}, nil
	}

	before, beforeErr := h.Store.UpdateCheckEnabled(ctx)
	after := UpdateCheckConsent{Enabled: enable}
	if err := h.Store.SetUpdateCheckConsent(ctx, after); err != nil {
		return nil, fmt.Errorf("sysconfig: set update check consent: %w", err)
	}
	if h.Audit != nil {
		var beforeArg any = &UpdateCheckConsent{Enabled: before}
		if beforeErr != nil {
			beforeArg = (*UpdateCheckConsent)(nil)
		}
		h.Audit.RecordChange(ctx, auth.RequestFromContext(ctx),
			audit.EventAdminUpdateCheckUpdated,
			nil, &id.UserRef,
			beforeArg, &after, nil)
	}
	return openapi.UpdateUpdateCheck204Response{}, nil
}

// DismissUpdateCheck hides the notice for exactly one release: a valid
// release newer than the running build that is still the stored latest
// answer. Anything else is refused and nothing is stored. Success is 204
// with no body.
func (h *Handler) DismissUpdateCheck(
	ctx context.Context,
	req openapi.DismissUpdateCheckRequestObject,
	version string,
) (openapi.DismissUpdateCheckResponseObject, error) {
	id, denied := h.requireCap(ctx, CapConfigWrite)
	if denied != nil {
		switch e := denied.(type) {
		case errUnauthenticated:
			return openapi.DismissUpdateCheck401JSONResponse{
				UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
			}, nil
		case errForbidden:
			return openapi.DismissUpdateCheck403JSONResponse{
				ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "missing capability: " + e.Cap},
			}, nil
		}
	}
	if req.Body == nil {
		return openapi.DismissUpdateCheck400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}
	v := req.Body.Version
	if h.UpdateCheck.IsRelease == nil || h.UpdateCheck.Newer == nil || !h.UpdateCheck.IsRelease(v) {
		return openapi.DismissUpdateCheck400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "version must be a release such as v1.2.3"},
		}, nil
	}
	if !h.UpdateCheck.Newer(version, v) {
		return openapi.DismissUpdateCheck409JSONResponse{
			Error: "version is not a release newer than the running build; nothing was dismissed",
		}, nil
	}
	recorded, err := h.Store.DismissUpdateCheckVersion(ctx, v)
	if err != nil {
		return nil, err
	}
	if !recorded {
		return openapi.DismissUpdateCheck409JSONResponse{
			Error: "version is not the latest release on record; nothing was dismissed",
		}, nil
	}
	if h.Audit != nil {
		h.Audit.UpdateCheckDismissed(ctx, auth.RequestFromContext(ctx), id.UserRef, v)
	}
	return openapi.DismissUpdateCheck204Response{}, nil
}

// updateCheckStatus builds the admin view. It fails closed: consent that
// is absent or malformed reads as off, and stored state that is missing,
// malformed or invalid yields no notice.
func (h *Handler) updateCheckStatus(ctx context.Context, version string) (openapi.UpdateCheckStatus, error) {
	enabled, err := h.Store.UpdateCheckEnabled(ctx)
	if err != nil {
		return openapi.UpdateCheckStatus{}, err
	}
	out := openapi.UpdateCheckStatus{
		Enabled:        enabled,
		Locked:         h.UpdateCheckLocked,
		Effective:      enabled && !h.UpdateCheckLocked,
		CurrentVersion: version,
		ReleaseBuild:   h.UpdateCheck.IsRelease != nil && h.UpdateCheck.IsRelease(version),
	}
	if h.UpdateCheckLocked {
		reason := openapi.Environment
		out.LockReason = &reason
	}
	if !out.Effective || h.UpdateCheck.Notice == nil {
		return out, nil
	}
	st, err := h.Store.GetUpdateCheckState(ctx)
	if err != nil {
		// Malformed stored state: no notice, never an error page.
		if h.Logger != nil {
			h.Logger.LogAttrs(ctx, slog.LevelWarn, "sysconfig.update_check.state_unreadable")
		}
		return out, nil
	}
	if latest, notes, ok := h.UpdateCheck.Notice(version, st); ok {
		out.Notice = &openapi.UpdateCheckNotice{LatestVersion: latest, ReleaseNotesUrl: notes}
	}
	return out, nil
}
