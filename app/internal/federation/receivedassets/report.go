// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// ReportTarget is a received asset a caller may report now (#73), bound
// from the received record and never from a request: its local id and the
// peer it came from. Nothing of the asset itself is carried.
type ReportTarget struct {
	ReceivedID uuid.UUID
	PeerID     uuid.UUID
}

// AuthorizeReport decides, inside tx (the transaction that records the
// report), whether caller may report received asset id: exactly when the
// record is viewable by the caller now under the viewing rule of
// GetReceivedAsset and one grant this transaction holds is live, covers the
// caller (peer-wide or bound to the caller) and is unexpired, as lockViewable
// and heldScope decide it for a Like, with the peer, the asset's grants and
// the record held FOR SHARE until tx ends. View scope is enough. The record
// and its peer must share one origin (failing closed). Unlike a Like nothing
// is addressed to the announcing actor, so its address is not checked. ok
// false is the read's own not-found answer.
func AuthorizeReport(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (ReportTarget, bool, error) {
	t, held, instanceURL, ok, err := lockViewable(ctx, tx, caller, id)
	if err != nil || !ok {
		return ReportTarget{}, false, err
	}
	live, _, _, err := heldScope(ctx, tx, t, caller, held)
	if err != nil {
		return ReportTarget{}, false, err
	}
	origin := federation.OriginOf(instanceURL)
	if !live || origin == "" || federation.OriginOf(t.OriginAssetURI) != origin {
		return ReportTarget{}, false, nil
	}
	return ReportTarget{ReceivedID: id, PeerID: t.PeerID}, true, nil
}
