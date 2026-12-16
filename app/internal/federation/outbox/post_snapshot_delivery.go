// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// conversation-1 sender (#1608, spec v1 §16.8, ADR 0108; the profile is
// not advertised): durable evidence of which associations a post's
// snapshot (aa:post) was actually sent under
// (federation_conversation_snapshot_deliveries, migration 00121), the
// only thing a retraction of the post is addressed from.
//
//   - Shape. Every delivery of an aa:Share of a post, and of a revision,
//     reserves, in its last statement before the request is sent, whether
//     its plaintext envelope, as built for that peer before any sealing,
//     carries aa:post; the first reservation holds for every later or
//     concurrent attempt of the same id. An aa:Share reserved share-only is
//     never sent with a snapshot (firstAttemptShareOnly strips it;
//     recordSnapshotProjection refuses to count it): a receiver that stored
//     it answers a changed repeat of a row outside the profile as a
//     replay, from the row, so such an answer is never evidence. An
//     aa:Share reserved with a snapshot is never sent without one
//     (recordShareOnlyShape refuses it for good), and never sent with one
//     again once its post no longer qualifies: it ends.
//   - Projection. An attempt that carries aa:post is recorded, or counted
//     as one more unconfirmed attempt, right before the request is sent
//     (recordSnapshotProjection), in one statement that holds the post row
//     FOR SHARE and requires the post to be live, public and published, so
//     a deletion or an unpublication (each updates that row) either sees
//     the record or happens first; in the second case nothing is sent and
//     the next attempt is built again (a bootstrap then carries no
//     snapshot, a revision is refused).
//   - Acknowledgement. An attempt that carried aa:post and was answered
//     202 or 200, or by exactly one batch entry accepted or replayed for
//     its own id, is marked delivered in the transaction that locks its
//     outbox row and moves it from queued to sent (markSent); a row that
//     had already settled is left as it is, the acknowledgement still
//     recorded; a failed write leaves both for another attempt.
//   - Definite refusal. An attempt that carried aa:post and that the
//     receiver did not store (any 4xx, a rejected batch entry, a whole
//     batch refused with a 4xx) counts back down (snapshotNotStored).
//     Anything else (a network error, a 5xx, another 2xx, a malformed
//     batch answer, an entry missing from it or answered twice) stays
//     counted: the receiver may hold the snapshot.
//
// The evidence of one association is then: delivered, an unconfirmed
// attempt whose delivery is still being retried (in flight), an
// unconfirmed attempt that is no longer retried (ambiguous), or none
// (snapshotEvidence). Only deliveries that carried a snapshot count.

package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// carriesSnapshot reports whether a plaintext envelope, as built for one
// recipient before any sealing, carries aa:post.
func carriesSnapshot(env *federation.Envelope) bool {
	if env == nil || env.Extra == nil {
		return false
	}
	_, ok := env.Extra[federation.MemberPost]
	return ok
}

// postIDOf is the local post a post URI of this instance names.
func postIDOf(objectURI string) (uuid.UUID, bool) {
	i := strings.LastIndex(objectURI, "/posts/")
	if i < 0 {
		return uuid.UUID{}, false
	}
	id, err := uuid.Parse(objectURI[i+len("/posts/"):])
	return id, err == nil
}

// snapshotAssociation is the association a delivery of a post snapshot
// is sent under: a bootstrap aa:Share's own share row and aa:Share id
// (its local record's share_id and its id), or a revision's route; with
// the post its envelope object names.
func (w *Worker) snapshotAssociation(ctx context.Context, activityID, peerID uuid.UUID, t federation.ActivityType, env *federation.Envelope, payload []byte) (shareID uuid.UUID, audience string, postID uuid.UUID, err error) {
	switch t {
	case federation.ActivityAAShare:
		var local struct {
			ShareID string `json:"share_id"`
		}
		_ = json.Unmarshal(payload, &local)
		id, perr := uuid.Parse(local.ShareID)
		if perr != nil {
			return uuid.UUID{}, "", uuid.UUID{}, fmt.Errorf("%w: an aa:Share of a post without its share row", federation.ErrNotFederated)
		}
		shareID, audience = id, env.ID
	case federation.ActivityUpdate:
		err = w.pool.QueryRow(ctx, `SELECT share_id, audience_activity_uri FROM federation_conversation_deliveries
			 WHERE activity_id = $1 AND peer_id = $2`, activityID, peerID).Scan(&shareID, &audience)
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.UUID{}, "", uuid.UUID{}, fmt.Errorf("%w: a revision of a post without its route", federation.ErrNotFederated)
		}
		if err != nil {
			return uuid.UUID{}, "", uuid.UUID{}, err
		}
	default:
		return uuid.UUID{}, "", uuid.UUID{}, fmt.Errorf("%w: aa:post on a %s", federation.ErrNotFederated, t)
	}
	id, ok := postIDOf(env.Object)
	if !ok {
		return uuid.UUID{}, "", uuid.UUID{}, fmt.Errorf("%w: an envelope whose object is not a post", federation.ErrNotFederated)
	}
	return shareID, audience, id, nil
}

// firstAttemptShareOnly reports whether the delivery (activityID, peerID)
// was first sent without aa:post. Its shape is then fixed: every later
// attempt of the same id is sent without one (stripSnapshot), because a
// receiver that stored the first attempt answers a repeat of a stored row
// outside the profile from that row, as a replay, without comparing the
// repeat (§12.1), so an aa:post added later would be acknowledged without
// ever being stored. A snapshot reaches that grant through a revision.
func (w *Worker) firstAttemptShareOnly(ctx context.Context, activityID, peerID uuid.UUID) (bool, error) {
	if w.pool == nil {
		return false, nil
	}
	var carried bool
	err := w.pool.QueryRow(ctx, `SELECT carried_snapshot FROM federation_conversation_snapshot_deliveries
		 WHERE activity_id = $1 AND peer_id = $2`, activityID, peerID).Scan(&carried)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && !carried, err
}

// stripSnapshot removes aa:post from a built local payload.
func stripSnapshot(payload []byte) ([]byte, error) {
	local := map[string]json.RawMessage{}
	if err := json.Unmarshal(payload, &local); err != nil {
		return nil, err
	}
	delete(local, federation.MemberPost)
	return json.Marshal(local)
}

// recordShareOnlyShape reserves, right before an attempt of an aa:Share
// of a post that carries no aa:post is sent, the share-only shape for the
// delivery, and then reads back the shape that holds: the one reserved
// first, by this attempt or by an earlier or concurrent one (an insert
// that meets a concurrent one waits for it, so the read sees the winner).
// When a snapshot was reserved first, the delivery may already have been
// sent with a snapshot under this id; a share-only form of the same id
// could then be stored first by the receiver and make the snapshot's
// repeat look like a replay, so it is never sent: the delivery is refused
// for good (federation.ErrNotFederated). A snapshot is never sent again
// to avoid that, either: the post no longer qualifies for one, which is
// why this attempt was built without it.
func (w *Worker) recordShareOnlyShape(ctx context.Context, activityID, peerID uuid.UUID, env *federation.Envelope, payload []byte) error {
	if w.pool == nil {
		return nil
	}
	shareID, audience, postID, err := w.snapshotAssociation(ctx, activityID, peerID, federation.ActivityAAShare, env, payload)
	if err != nil {
		// An aa:Share of a post that names no share row of this instance
		// carries no snapshot either; nothing to record.
		return nil
	}
	if _, err := w.pool.Exec(ctx, `INSERT INTO federation_conversation_snapshot_deliveries
		    (activity_id, peer_id, share_id, audience_activity_uri, post_id, author_user_ref, carried_snapshot)
		 SELECT $1, $2, $3, $4, p.id, p.author_user_ref, FALSE FROM posts p WHERE p.id = $5
		 ON CONFLICT (activity_id, peer_id) DO NOTHING`, activityID, peerID, shareID, audience, postID); err != nil {
		return fmt.Errorf("record the share-only shape of an aa:Share of a post: %w", err)
	}
	var carried bool
	err = w.pool.QueryRow(ctx, `SELECT carried_snapshot FROM federation_conversation_snapshot_deliveries
		 WHERE activity_id = $1 AND peer_id = $2`, activityID, peerID).Scan(&carried)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read the shape of an aa:Share of a post: %w", err)
	}
	if carried {
		return fmt.Errorf("%w: this aa:Share may have been sent with a post snapshot, which the post no longer qualifies for; "+
			"it is never sent without one under the same id", federation.ErrNotFederated)
	}
	return nil
}

// recordSnapshotProjection records that one attempt of the delivery
// (activityID, peerID) carries aa:post, right before it is sent (see the
// file comment): the delivery's first attempt records it as carrying a
// snapshot, each later one counts one more unconfirmed attempt. When the
// post is no longer live, public and published, or the delivery was first
// sent share-only, nothing is recorded and the attempt waits
// (federation.ErrWaitingForDelivery, no attempt counted) to be built
// again.
func (w *Worker) recordSnapshotProjection(ctx context.Context, activityID, peerID uuid.UUID, t federation.ActivityType, env *federation.Envelope, payload []byte) error {
	if w.pool == nil {
		return fmt.Errorf("%w: no database to record a post snapshot delivery", federation.ErrNotFederated)
	}
	shareID, audience, postID, err := w.snapshotAssociation(ctx, activityID, peerID, t, env, payload)
	if err != nil {
		return err
	}
	tag, err := w.pool.Exec(ctx, `INSERT INTO federation_conversation_snapshot_deliveries AS d
		    (activity_id, peer_id, share_id, audience_activity_uri, post_id, author_user_ref, carried_snapshot, unconfirmed_attempts)
		 SELECT $1, $2, $3, $4, p.id, p.author_user_ref, TRUE, 1
		   FROM posts p
		  WHERE p.id = $5 AND p.deleted_at IS NULL AND p.visibility = 'public' AND `+postPublishedSQL+`
		    FOR SHARE OF p
		 ON CONFLICT (activity_id, peer_id) DO UPDATE
		    SET unconfirmed_attempts = d.unconfirmed_attempts + 1, last_projected_at = now()
		  WHERE d.carried_snapshot`,
		activityID, peerID, shareID, audience, postID)
	if err != nil {
		return fmt.Errorf("record post snapshot delivery: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: the post was deleted or unpublished, or the delivery is share-only, while its snapshot was built", federation.ErrWaitingForDelivery)
	}
	return nil
}

// positiveAnswer reports whether a singleton answer is one this profile
// counts as stored: 202 (first receipt) or 200 (replay), §16.8.
func positiveAnswer(code int) bool { return code == http.StatusAccepted || code == http.StatusOK }

// namedShare reports whether a built envelope is an aa:Share of a post of
// this instance: the grant a conversation-1 delivery names, whose delivery
// is recorded sent only on a positive answer (§16.8 sender prerequisite).
// The type and object stay in clear on a sealed envelope.
func namedShare(env *federation.Envelope) bool {
	if env == nil || env.Type != federation.ActivityAAShare {
		return false
	}
	_, ok := postIDOf(env.Object)
	return ok
}

// markSent records an acknowledged attempt of row in one transaction that
// locks the outbox row (#1608):
//
//   - when the row is still queued, it moves to sent, and transitioned is
//     true;
//   - when it already settled (sent by an earlier attempt, or terminal),
//     it is left as it is: no second transition;
//   - in either case, when affirmSnapshot (the attempt carried aa:post and
//     its answer was positive for this profile), the delivery's snapshot is
//     marked delivered and this attempt no longer counts as unconfirmed.
//
// An error leaves everything as it was and the attempt is reported for a
// retry: nothing counts as sent that is not persisted.
func (w *Worker) markSent(ctx context.Context, row FederationOutbox, affirmSnapshot bool) (transitioned bool, err error) {
	if w.pool == nil {
		n, err := w.q.MarkOutboxSent(ctx, MarkOutboxSentParams{ID: row.ID, DeliveredWithKeyID: ptrStr(w.signer.KeyID())})
		return n == 1, err
	}
	err = pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		transitioned = false
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM federation_outbox WHERE id = $1 FOR UPDATE`, row.ID).Scan(&status); err != nil {
			return fmt.Errorf("lock the outbox row: %w", err)
		}
		if status == "queued" {
			tag, err := tx.Exec(ctx, `UPDATE federation_outbox
				    SET status = 'sent', sent_at = NOW(), last_attempt_at = NOW(), updated_at = NOW(), delivered_with_key_id = $2
				  WHERE id = $1 AND status = 'queued'`, row.ID, ptrStr(w.signer.KeyID()))
			if err != nil {
				return fmt.Errorf("mark the outbox row sent: %w", err)
			}
			transitioned = tag.RowsAffected() == 1
		}
		if affirmSnapshot {
			if _, err := tx.Exec(ctx, `UPDATE federation_conversation_snapshot_deliveries
				   SET delivered_at = COALESCE(delivered_at, now()), unconfirmed_attempts = GREATEST(unconfirmed_attempts - 1, 0)
				 WHERE activity_id = $1 AND peer_id = $2 AND carried_snapshot`, row.ActivityID, row.PeerID); err != nil {
				return fmt.Errorf("mark the post snapshot delivered: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		transitioned = false
	}
	return transitioned, err
}

// snapshotNotStored counts back down one attempt of the delivery that
// carried aa:post and that the receiver answered as not stored.
func (w *Worker) snapshotNotStored(ctx context.Context, row FederationOutbox) {
	if w.pool == nil {
		return
	}
	if _, err := w.pool.Exec(ctx, `UPDATE federation_conversation_snapshot_deliveries
		   SET unconfirmed_attempts = GREATEST(unconfirmed_attempts - 1, 0)
		 WHERE activity_id = $1 AND peer_id = $2 AND carried_snapshot`, row.ActivityID, row.PeerID); err != nil && w.logger != nil {
		w.logger.Warn("outbox.snapshot_delivery.unconfirm.error", "err", err.Error())
	}
}

// snapshotEvidenceState is what the sender knows about one association's
// snapshot deliveries.
type snapshotEvidenceState int

const (
	// evidenceNone: no attempt carried aa:post under the association, or
	// every one that did was refused unstored.
	evidenceNone snapshotEvidenceState = iota
	// evidenceInFlight: no attempt was acknowledged, and an attempt whose
	// storage is unknown belongs to a delivery that is still being
	// retried.
	evidenceInFlight
	// evidenceAmbiguous: no attempt was acknowledged, an attempt whose
	// storage is unknown remains, and its delivery is no longer retried.
	evidenceAmbiguous
	// evidenceDelivered: an acknowledged attempt carried aa:post.
	evidenceDelivered
)

// snapshotEvidence decides one association (peer, aa:Share id) of the
// post by its author from the recorded snapshot deliveries.
func snapshotEvidence(ctx context.Context, q Pooler, peerID uuid.UUID, audience string, postID uuid.UUID, authorRef int64) (snapshotEvidenceState, error) {
	var delivered, inFlight, unconfirmed bool
	err := q.QueryRow(ctx, `SELECT COALESCE(bool_or(d.delivered_at IS NOT NULL), FALSE),
		       COALESCE(bool_or(d.unconfirmed_attempts > 0 AND EXISTS (SELECT 1 FROM federation_outbox o
		            WHERE o.activity_id = d.activity_id AND o.peer_id = d.peer_id AND o.status = 'queued')), FALSE),
		       COALESCE(bool_or(d.unconfirmed_attempts > 0), FALSE)
		  FROM federation_conversation_snapshot_deliveries d
		 WHERE d.peer_id = $1 AND d.audience_activity_uri = $2 AND d.post_id = $3 AND d.author_user_ref = $4
		   AND d.carried_snapshot`,
		peerID, audience, postID, authorRef).Scan(&delivered, &inFlight, &unconfirmed)
	switch {
	case err != nil:
		return evidenceNone, err
	case delivered:
		return evidenceDelivered, nil
	case inFlight:
		return evidenceInFlight, nil
	case unconfirmed:
		return evidenceAmbiguous, nil
	}
	return evidenceNone, nil
}

// NamedPostRevisionRoutes is every named (user-bound) association a
// revision of the post is sent under (#1608, §16.8), read through q inside
// the transaction of the author's edit: each live named share of the post
// at view scope or above on an enabled, connected peer whose snapshot was
// delivered, or may have been delivered, under it for its author (the
// evidence PostRetractionRoutes reads). One route per share; the resolver
// and the worker check everything again. Peer-wide shares are not listed:
// their revision keeps the peer-wide addressing (postRevisionRecipients).
func NamedPostRevisionRoutes(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, postID uuid.UUID, authorRef int64) ([]federation.PostRetractionRoute, error) {
	rows, err := q.Query(ctx, `SELECT s.peer_id, s.id, a.activity_uri
		  FROM federation_shares s
		  JOIN federation_peers p ON p.id = s.peer_id
		  JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.object_kind = 'post' AND s.object_id = $1 AND s.target_user_url IS NOT NULL
		   AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW())
		   AND s.scope IN ('view', 'comment', 'annotate', 'remix')
		   AND p.enabled = TRUE AND p.status = 'connected'
		   AND EXISTS (SELECT 1 FROM federation_conversation_snapshot_deliveries d
		        WHERE d.peer_id = s.peer_id AND d.share_id = s.id AND d.audience_activity_uri = a.activity_uri
		          AND d.post_id = $1 AND d.author_user_ref = $2 AND d.carried_snapshot
		          AND (d.delivered_at IS NOT NULL OR d.unconfirmed_attempts > 0))
		 ORDER BY s.peer_id, a.activity_uri, s.id`, postID, authorRef)
	if err != nil {
		return nil, fmt.Errorf("named post revision routes: %w", err)
	}
	defer rows.Close()
	var out []federation.PostRetractionRoute
	for rows.Next() {
		var peer, share uuid.UUID
		var audience string
		if err := rows.Scan(&peer, &share, &audience); err != nil {
			return nil, err
		}
		out = append(out, federation.PostRetractionRoute{PeerID: peer.String(), ShareID: share.String(), Audience: audience})
	}
	return out, rows.Err()
}

// PostRetractionRoutes is every association the post's snapshot was
// delivered, or may have been delivered, under for its author, read
// through q inside the transaction that deletes or unpublishes the post
// (after its write, which holds the post row): one route per peer and
// aa:Share id, with the share row it names. Associations that already
// have a retraction of this post are left out, so a second removal of the
// same post records none again.
func PostRetractionRoutes(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, postID uuid.UUID, authorRef int64) ([]federation.PostRetractionRoute, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT d.peer_id, d.share_id, d.audience_activity_uri
		  FROM federation_conversation_snapshot_deliveries d
		 WHERE d.post_id = $1 AND d.author_user_ref = $2 AND d.carried_snapshot
		   AND (d.delivered_at IS NOT NULL OR d.unconfirmed_attempts > 0)
		   AND NOT EXISTS (SELECT 1 FROM activities a
		        WHERE a.activity_type = 'Delete' AND a.object_kind = 'post' AND a.object_local_id = $1::text
		          AND a.source = 'local'
		          AND a.payload -> '`+federation.PostRetractionKey+`' ->> 'peer_id' = d.peer_id::text
		          AND a.payload -> '`+federation.PostRetractionKey+`' ->> 'audience' = d.audience_activity_uri)
		 ORDER BY d.peer_id, d.audience_activity_uri, d.share_id`, postID, authorRef)
	if err != nil {
		return nil, fmt.Errorf("post retraction routes: %w", err)
	}
	defer rows.Close()
	var out []federation.PostRetractionRoute
	seen := map[[2]string]bool{}
	for rows.Next() {
		var peer, share uuid.UUID
		var audience string
		if err := rows.Scan(&peer, &share, &audience); err != nil {
			return nil, err
		}
		// One association per peer and aa:Share id (a share row names
		// exactly one aa:Share, so this is the first and only one).
		k := [2]string{peer.String(), audience}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, federation.PostRetractionRoute{PeerID: peer.String(), ShareID: share.String(), Audience: audience})
	}
	return out, rows.Err()
}
