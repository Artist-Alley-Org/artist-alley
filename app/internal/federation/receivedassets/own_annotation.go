// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// A signed-in user's own canvas annotations of received assets (#1578): the
// author's list of contributions and one of them, as the author last
// recorded it on this instance. Both read only the caller's own recorded
// activities (annotation.go records the create, annotation_lifecycle.go its
// revisions and withdrawal), never the received record, a grant or a peer
// to decide what is listed, so the author still finds an annotation after
// the share ended or the record was superseded or withdrawn.
//
// An annotation is named by its create's local activity id. A create is the
// caller's only when it is a local aa:Annotation recorded by that exact user
// under this instance's own actor for that user (the actor the lifecycle
// requires of its changes), of an asset on another instance (no local id),
// with its body and media, the received record and peer it was bound to,
// exactly one recipient, and no change of its own. Nothing else is ever
// read as the caller's annotation: another user's, a whiteboard annotation
// (a comment-kind activity), a revision or withdrawal, or an external
// activity.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// ownAnnotationSQL selects, as activities a, the creates of caller $1 under
// actor URI $2 (file header). to_uris has no shape constraint in storage, so
// its shape is read in a CASE, in order, before its length or member is
// read, so no stored value makes the statement fail.
const ownAnnotationSQL = `a.source = 'local' AND a.activity_type = 'aa:Annotation' AND a.actor_user_ref = $1 AND a.actor_uri = $2
	   AND a.object_kind = 'asset' AND a.object_local_id IS NULL AND a.object_uri IS NOT NULL AND a.object_uri <> ''
	   AND NOT (a.payload ? '` + federation.CanvasAnnotationChangeKey + `')
	   AND jsonb_typeof(a.payload->'` + federation.CanvasAnnotationMemberKey + `') = 'object'
	   AND jsonb_typeof(a.payload->'` + federation.CanvasAnnotationMediaKey + `') = 'object'
	   AND jsonb_typeof(a.payload->'` + emit.ReceivedAssetIDKey + `') = 'string'
	   AND jsonb_typeof(a.payload->'target_peer_id') = 'string'
	   AND CASE WHEN a.to_uris IS NULL OR jsonb_typeof(a.to_uris) <> 'array' THEN FALSE
	            WHEN jsonb_array_length(a.to_uris) <> 1 THEN FALSE
	            ELSE jsonb_typeof(a.to_uris->0) = 'string' AND a.to_uris->>0 <> '' END`

// ownAnnotationWithdrawnSQL is true when the create a has a withdrawal
// recorded by its own author (WithdrawReceivedAssetAnnotation).
const ownAnnotationWithdrawnSQL = `EXISTS (SELECT 1 FROM activities w
	   WHERE w.source = 'local' AND w.activity_type = 'aa:Annotation' AND w.actor_user_ref = a.actor_user_ref
	     AND w.payload->'` + federation.CanvasAnnotationChangeKey + `'->>'create' = a.activity_uri
	     AND w.payload->'` + federation.CanvasAnnotationChangeKey + `'->>'operation' = '` + federation.AnnotationChangeWithdraw + `')`

// OwnAnnotation is one of the caller's annotations as last recorded on this
// instance: the create's identity and binding, its newest recorded revision,
// whether it is withdrawn and, unless it is, the annotation as last recorded.
type OwnAnnotation struct {
	ID         uuid.UUID
	RecordedAt time.Time
	// URI is the create's activity id; RecordID the received record and
	// PeerID the peer it was bound to; Object the asset's URI there and
	// Recipient its one recipient; MediaNumber and MediaHash its media.
	URI         string
	RecordID    uuid.UUID
	PeerID      uuid.UUID
	Object      string
	Recipient   string
	MediaNumber int64
	MediaHash   string
	// Revision is the newest recorded revision (1, the create, when there
	// is none) and Withdrawn whether a withdrawal is recorded.
	Revision  int64
	Withdrawn bool
	// Annotation is the newest recorded annotation (the newest revision's,
	// else the create's); nil once withdrawn.
	Annotation *federation.ArchivalAnnotation
}

// errMalformedOwnAnnotation: a recorded create or change of the caller that
// this instance cannot read back. Nothing is answered from it.
var errMalformedOwnAnnotation = errors.New("receivedassets: own annotation: the recorded annotation cannot be read")

// ownAnnotationRow reads one selected create (id, published_at,
// activity_uri, object_uri, to_uris, payload) into o.
func ownAnnotationRow(id uuid.UUID, at time.Time, uri, object string, to, payload []byte) (OwnAnnotation, bool) {
	o := OwnAnnotation{ID: id, RecordedAt: at, URI: uri, Object: object}
	var rec annotationRecord
	var recipients []string
	if json.Unmarshal(payload, &rec) != nil || json.Unmarshal(to, &recipients) != nil || len(recipients) != 1 || rec.TargetURI != object {
		return OwnAnnotation{}, false
	}
	var err error
	if o.RecordID, err = uuid.Parse(rec.ReceivedID); err != nil {
		return OwnAnnotation{}, false
	}
	if o.PeerID, err = uuid.Parse(rec.TargetPeerID); err != nil {
		return OwnAnnotation{}, false
	}
	if o.MediaNumber, o.MediaHash, err = federation.ParseArchivalAnnotationMedia(rec.Media, object); err != nil {
		return OwnAnnotation{}, false
	}
	if o.Annotation, err = federation.ParseArchivalAnnotation(rec.Annotation); err != nil {
		return OwnAnnotation{}, false
	}
	o.Recipient = recipients[0]
	return o, true
}

// withCurrentState reads, inside tx, the recorded changes of o by caller and
// sets its revision, withdrawal and newest annotation.
func withCurrentState(ctx context.Context, tx pgx.Tx, caller int64, o OwnAnnotation) (OwnAnnotation, error) {
	changes, err := recordedChanges(ctx, tx, caller, o.URI)
	if err != nil {
		return OwnAnnotation{}, err
	}
	latest, withdrawal := latestOf(changes)
	o.Revision = latest
	if withdrawal != nil {
		o.Withdrawn, o.Annotation = true, nil
		return o, nil
	}
	newest := ""
	var at int64
	for _, c := range changes {
		if c.operation == federation.AnnotationChangeRevise && c.revision > at {
			newest, at = c.uri, c.revision
		}
	}
	if newest == "" {
		return o, nil
	}
	var raw json.RawMessage
	if err := tx.QueryRow(ctx, `SELECT payload->'`+federation.CanvasAnnotationMemberKey+`' FROM activities
		 WHERE activity_uri = $1 AND source = 'local' AND actor_user_ref = $2`, newest, caller).Scan(&raw); err != nil {
		return OwnAnnotation{}, fmt.Errorf("receivedassets: own annotation revision: %w", err)
	}
	if o.Annotation, err = federation.ParseArchivalAnnotation(raw); err != nil {
		return OwnAnnotation{}, errMalformedOwnAnnotation
	}
	return o, nil
}

// OwnAnnotations lists, inside tx, caller's (as actorURI) own annotations of
// received assets that are not withdrawn, newest first by the create's
// recorded time and then id, at most limit of them and only those after
// (afterAt, afterID) when afterAt is set, each with its current state. A
// selected create whose record cannot be read back is left out.
func OwnAnnotations(ctx context.Context, tx pgx.Tx, caller int64, actorURI string, afterAt *time.Time, afterID uuid.UUID, limit int) ([]OwnAnnotation, error) {
	if caller <= 0 || actorURI == "" || limit <= 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT a.id, a.published_at, a.activity_uri, a.object_uri, a.to_uris, a.payload FROM activities a
		 WHERE `+ownAnnotationSQL+` AND NOT `+ownAnnotationWithdrawnSQL+`
		   AND ($3::timestamptz IS NULL OR (a.published_at, a.id) < ($3::timestamptz, $4::uuid))
		 ORDER BY a.published_at DESC, a.id DESC
		 LIMIT $5`, caller, actorURI, afterAt, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: own annotations: %w", err)
	}
	var found []OwnAnnotation
	for rows.Next() {
		var id uuid.UUID
		var at time.Time
		var uri, object string
		var to, payload []byte
		if err := rows.Scan(&id, &at, &uri, &object, &to, &payload); err != nil {
			rows.Close()
			return nil, fmt.Errorf("receivedassets: own annotations: %w", err)
		}
		if o, ok := ownAnnotationRow(id, at, uri, object, to, payload); ok {
			found = append(found, o)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedassets: own annotations: %w", err)
	}
	out := make([]OwnAnnotation, 0, len(found))
	for _, o := range found {
		o, err := withCurrentState(ctx, tx, caller, o)
		if err != nil {
			return nil, err
		}
		if !o.Withdrawn {
			out = append(out, o)
		}
	}
	return out, nil
}

// ReadOwnAnnotation reads, inside tx, caller's (as actorURI) own annotation
// whose create has local id id, withdrawn or not, with its current state. ok
// false for an unknown id, another user's record and anything that is not
// the caller's own create (file header), all alike.
func ReadOwnAnnotation(ctx context.Context, tx pgx.Tx, caller int64, actorURI string, id uuid.UUID) (OwnAnnotation, bool, error) {
	if caller <= 0 || actorURI == "" {
		return OwnAnnotation{}, false, nil
	}
	var at time.Time
	var uri, object string
	var to, payload []byte
	err := tx.QueryRow(ctx, `SELECT a.published_at, a.activity_uri, a.object_uri, a.to_uris, a.payload FROM activities a
		 WHERE a.id = $3 AND `+ownAnnotationSQL, caller, actorURI, id).Scan(&at, &uri, &object, &to, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnAnnotation{}, false, nil
	}
	if err != nil {
		return OwnAnnotation{}, false, fmt.Errorf("receivedassets: own annotation: %w", err)
	}
	o, ok := ownAnnotationRow(id, at, uri, object, to, payload)
	if !ok {
		return OwnAnnotation{}, false, nil
	}
	if o, err = withCurrentState(ctx, tx, caller, o); err != nil {
		return OwnAnnotation{}, false, err
	}
	return o, true, nil
}
