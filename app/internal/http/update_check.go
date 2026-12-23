// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package http

import (
	"context"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/config"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/updatecheck"
)

// Release update check admin endpoints (#1518, ADR 0107). The handlers
// live in package sysconfig; this file passes them the running build's
// version, which only the HTTP server holds (main.Version, set on
// apiServer.version at boot). wireUpdateCheck, called from newAPIServer,
// supplies the environment lock and the release rules.

// wireUpdateCheck gives the admin endpoints the AA_UPDATE_CHECK lock,
// which wins over the stored consent, and the release rules, which live
// in package updatecheck because it imports sysconfig.
func wireUpdateCheck(h *sysconfig.Handler, cfg config.Config) {
	h.UpdateCheckLocked = cfg.UpdateCheckLocked
	h.UpdateCheck = updatecheck.Rules()
}

func (s *apiServer) GetUpdateCheck(ctx context.Context, req openapi.GetUpdateCheckRequestObject) (openapi.GetUpdateCheckResponseObject, error) {
	return s.sysconfigH.GetUpdateCheck(ctx, req, s.version)
}

func (s *apiServer) UpdateUpdateCheck(ctx context.Context, req openapi.UpdateUpdateCheckRequestObject) (openapi.UpdateUpdateCheckResponseObject, error) {
	return s.sysconfigH.UpdateUpdateCheck(ctx, req, s.version)
}

func (s *apiServer) DismissUpdateCheck(ctx context.Context, req openapi.DismissUpdateCheckRequestObject) (openapi.DismissUpdateCheckResponseObject, error) {
	return s.sysconfigH.DismissUpdateCheck(ctx, req, s.version)
}
