// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ReportTarget is a received post a caller may report now (#73), bound from
// the received record and never from a request: its local id and the peer
// it came from. Nothing of the post itself is carried.
type ReportTarget struct {
	ReceivedID uuid.UUID
	PeerID     uuid.UUID
}

// AuthorizeReport decides, inside tx (the transaction that records the
// report), whether caller may report received post id: exactly when the
// post is readable by the caller now under the read rule of GetReceivedPost
// (any scope, view included; a named grant only for its user) and its
// current grant is live and unexpired, as lockAuthorized decides it with the
// peer, the post's grants and the record held FOR SHARE until tx ends. A
// grant end, revoke, supersede, expiry or peer stop racing the report is
// then either seen here or waits for tx. ok false is the read's own
// not-found answer. Comment scope and the snapshot's comment setting do not
// apply.
func (s Service) AuthorizeReport(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (ReportTarget, bool, error) {
	if caller <= 0 {
		return ReportTarget{}, false, nil
	}
	p, ok, err := s.lockAuthorized(ctx, tx, caller, id)
	if err != nil || !ok {
		return ReportTarget{}, false, err
	}
	return ReportTarget{ReceivedID: p.id, PeerID: p.peerID}, true, nil
}
