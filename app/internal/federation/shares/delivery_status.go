// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Observed delivery of a share's grant to its peer (#1583), for the
// admin share list.
//
// A grant records one aa:Share activity (granted_activity_id). The
// outbox dispatcher turns that activity into at most one
// federation_outbox row for the grant's own peer and recipient: the
// resolver addresses a share activity by its share row (peer_id, and
// target_user_url with NULL read as the empty string), and the
// dispatcher stores an empty recipient as NULL. The partial unique indexes on federation_outbox
// key a row by (activity_id, peer_id) when the recipient is NULL and by
// (activity_id, peer_id, target_user_url) otherwise. So a grant's row is
// the one with its activity, its peer and, null-safe, its recipient:
// never a row of another grant, peer or recipient, even one for the same
// object or in the same tuple.
//
// What the state means:
//
//   - pending: the activity is recorded and still waits in
//     federation_dispatch_work to be routed; no outbox row yet.
//   - queued: an outbox row waits for its first or next attempt.
//   - delivered: the peer's inbox accepted the activity (a 2xx; the
//     receiver answers once it has stored it). It does not say the peer
//     applied the grant, found the recipient, or that any file moved.
//   - refused: this instance did not send it, because the object's tier
//     requires encryption and encrypted delivery to this recipient was
//     not possible. Not retried automatically.
//   - failed: delivery stopped (the peer rejected it, retries ran out, or
//     it could not be sent). An operator may re-queue it.
//   - cancelled: the peer was defederated before delivery.
//   - unsupported: not sent, because when the dispatcher routed the
//     activity the grant's own peer had not negotiated share-lifecycle-1.
//     The dispatcher records that decision (federation_share_dispatch_
//     unsupported, migration 00115) for this activity, peer and recipient
//     in the transaction that acknowledges the activity's dispatch work.
//     Not retried automatically.
//   - unknown: no outbox row, no pending work and no recorded unsupported
//     outcome. The dispatcher may have decided not to queue it for another
//     reason (that decision is only audited, best effort), it was routed
//     before 00115, or the record is gone. Nothing is guessed, and nothing
//     is read from the peer's current state.
//
// A persisted outbox row wins over pending work, and both win over a
// recorded unsupported outcome. The unsupported record is matched the
// same way as the outbox row: its activity, its peer and, null-safe, its
// recipient. Only the state and, for delivered, whether it went encrypted
// are reported: no error text, peer response, key id, payload or recipient
// detail.
package shares

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// DeliveryState is the observed state of a grant's aa:Share delivery.
type DeliveryState string

const (
	DeliveryPending   DeliveryState = "pending"
	DeliveryQueued    DeliveryState = "queued"
	DeliveryDelivered DeliveryState = "delivered"
	DeliveryRefused   DeliveryState = "refused"
	DeliveryFailed    DeliveryState = "failed"
	DeliveryCancelled DeliveryState = "cancelled"
	// DeliveryUnsupported: the dispatcher did not queue the grant's
	// aa:Share because its peer lacked share-lifecycle-1 (#1583).
	DeliveryUnsupported DeliveryState = "unsupported"
	DeliveryUnknown     DeliveryState = "unknown"
)

// Delivery is one grant's observed delivery. Encrypted is meaningful only
// when State is DeliveryDelivered.
type Delivery struct {
	State     DeliveryState
	Encrypted bool
}

// deliveryFromRow maps a matched outbox status (nil when no row matched),
// whether dispatch work is pending and whether an unsupported outcome is
// recorded to a Delivery, in that order of precedence.
func deliveryFromRow(status *string, wasEncrypted, workPending, unsupported bool) Delivery {
	if status == nil {
		switch {
		case workPending:
			return Delivery{State: DeliveryPending}
		case unsupported:
			return Delivery{State: DeliveryUnsupported}
		}
		return Delivery{State: DeliveryUnknown}
	}
	switch *status {
	case "queued":
		return Delivery{State: DeliveryQueued}
	case "sent":
		return Delivery{State: DeliveryDelivered, Encrypted: wasEncrypted}
	case "refused":
		return Delivery{State: DeliveryRefused}
	case "failed":
		return Delivery{State: DeliveryFailed}
	case "cancelled":
		return Delivery{State: DeliveryCancelled}
	}
	return Delivery{State: DeliveryUnknown}
}

// DeliveryOf reads the observed delivery of each given share's grant in
// one query, keyed by share id. Shares are matched by their own
// granted_activity_id, peer_id and recipient as listed, against outbox
// rows, pending dispatch work and recorded unsupported outcomes; nothing
// else.
func (r *Registry) DeliveryOf(ctx context.Context, in []Share) (map[uuid.UUID]Delivery, error) {
	out := make(map[uuid.UUID]Delivery, len(in))
	if len(in) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, len(in))
	acts := make([]uuid.UUID, len(in))
	peers := make([]uuid.UUID, len(in))
	targets := make([]pgtype.Text, len(in))
	for i, s := range in {
		ids[i], acts[i], peers[i] = s.ID, s.GrantedActivityID, s.PeerID
		if s.TargetUserURL != nil {
			targets[i] = pgtype.Text{String: *s.TargetUserURL, Valid: true}
		}
	}
	rows, err := r.Pool.Query(ctx, `
		SELECT g.share_id, o.status, COALESCE(o.was_encrypted, false),
		       EXISTS (SELECT 1 FROM federation_dispatch_work w WHERE w.activity_id = g.activity_id),
		       EXISTS (SELECT 1 FROM federation_share_dispatch_unsupported u
		                WHERE u.activity_id = g.activity_id
		                  AND u.peer_id = g.peer_id
		                  AND u.target_user_url IS NOT DISTINCT FROM NULLIF(g.target, ''))
		  FROM unnest($1::uuid[], $2::uuid[], $3::uuid[], $4::text[]) AS g(share_id, activity_id, peer_id, target)
		  LEFT JOIN LATERAL (
		        SELECT o.status, o.was_encrypted
		          FROM federation_outbox o
		         WHERE o.activity_id = g.activity_id
		           AND o.peer_id = g.peer_id
		           AND o.target_user_url IS NOT DISTINCT FROM NULLIF(g.target, '')
		         ORDER BY o.created_at DESC, o.id DESC
		         LIMIT 1) o ON true`, ids, acts, peers, targets)
	if err != nil {
		return nil, fmt.Errorf("shares: delivery: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id          uuid.UUID
			status      *string
			enc         bool
			pending     bool
			unsupported bool
		)
		if err := rows.Scan(&id, &status, &enc, &pending, &unsupported); err != nil {
			return nil, fmt.Errorf("shares: delivery: scan: %w", err)
		}
		out[id] = deliveryFromRow(status, enc, pending, unsupported)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("shares: delivery: %w", err)
	}
	return out, nil
}
