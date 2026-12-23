// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// signedVersion is the place of one snapshot in its grant's revision
// order (§16.8, ADR 0108 Audience binding): the signed published time of
// the activity that carried it, to the nanosecond, then that activity's
// id byte by byte.
type signedVersion struct {
	seconds int64
	nanos   int32
	id      string
}

// versionOf is the version env carries.
func versionOf(env *federation.Envelope) signedVersion {
	return signedVersion{seconds: env.Published.Unix(), nanos: int32(env.Published.Nanosecond()), id: env.ID}
}

// earliestVersion sorts before every signed version: the version of a
// received post whose bootstrap delivery cannot be read
// (lockStoredSnapshot).
var earliestVersion = signedVersion{seconds: math.MinInt64}

// after reports whether v comes after cur: a later signed published time,
// or the same time and a greater id byte by byte.
func (v signedVersion) after(cur signedVersion) bool {
	if v.seconds != cur.seconds {
		return v.seconds > cur.seconds
	}
	if v.nanos != cur.nanos {
		return v.nanos > cur.nanos
	}
	return v.id > cur.id
}

// lockSnapshotIdentity serializes, inside tx, every write of one grant's
// received post: its bootstrap and its revisions (a transaction-scoped
// advisory lock on the peer and the grant's aa:Share id). It is taken
// after the grant's row lock and before the received post's, so two
// writers that both find no record yet never both insert one.
func lockSnapshotIdentity(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, grantURI string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('received post ' || $1::text || ' ' || $2, 0))`, peerID, grantURI)
	return err
}

// storedSnapshot is a grant's received post as a revision or a retraction
// reads it, locked FOR UPDATE.
type storedSnapshot struct {
	id                             uuid.UUID
	objectURI, author, sensitivity string
	version                        signedVersion
	// retracted: its author retracted it (00120); final.
	retracted bool
}

// lockStoredSnapshot reads the received post of exactly this grant FOR
// UPDATE inside tx, with the version it shows. A record stored before
// 00119 has no stored version: its version is its bootstrap aa:Share,
// whose id is the grant's own and whose signed published time is read
// from that aa:Share's stored inbox delivery, the same time a record
// stored now keeps. Should that delivery not be readable, the record
// sorts before every signed version, so the next revision applies.
func lockStoredSnapshot(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, grantURI string) (storedSnapshot, bool, error) {
	var s storedSnapshot
	var seconds *int64
	var nanos *int32
	var activity *string
	err := tx.QueryRow(ctx, `SELECT id, object_uri, author_actor_uri, sensitivity,
		        version_published_seconds, version_published_nanos, version_activity_uri, retracted_at IS NOT NULL
		 FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2 FOR UPDATE`,
		peerID, grantURI).Scan(&s.id, &s.objectURI, &s.author, &s.sensitivity, &seconds, &nanos, &activity, &s.retracted)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedSnapshot{}, false, nil
	}
	if err != nil {
		return storedSnapshot{}, false, err
	}
	if seconds != nil && nanos != nil && activity != nil {
		s.version = signedVersion{seconds: *seconds, nanos: *nanos, id: *activity}
		return s, true, nil
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT envelope_json FROM federation_inbox
		 WHERE peer_id = $1 AND activity_uri = $2 AND activity_type = 'aa:Share'`, peerID, grantURI).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return storedSnapshot{}, false, err
	}
	s.version = earliestVersion
	if err == nil {
		if share, perr := federation.Unmarshal(raw); perr == nil && share.ID == grantURI {
			s.version = versionOf(share)
		}
	}
	return s, true, nil
}

// writeSnapshot stores snap as the received post of the grant
// (peer, grantURI) at version v: a new record when cur is nil, otherwise
// cur's record updated in place, keeping its id, peer, grant, post and
// receipt time. A new record whose post its author retracted first
// (retractedBy, the tombstone's Delete id) is stored already retracted:
// its author, post and version, with no title or description, never read.
// A retracted record is never updated (callers check cur.retracted).
func writeSnapshot(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, grantURI string, cur *storedSnapshot,
	snap federation.PostSnapshot, digest string, v signedVersion, retractedBy *string) error {
	pub, err1 := time.Parse(time.RFC3339Nano, snap.Published)
	upd, err2 := time.Parse(time.RFC3339Nano, snap.Updated)
	if err := errors.Join(err1, err2); err != nil {
		return fmt.Errorf("received post snapshot times: %w", err)
	}
	if cur == nil {
		title, description := snap.Title, snap.Description
		if retractedBy != nil {
			title, description = "", ""
		}
		_, err := tx.Exec(ctx, `INSERT INTO federation_received_posts
			 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
			  comments_enabled, published_at, updated_at, logical_digest,
			  version_published_seconds, version_published_nanos, version_activity_uri,
			  retracted_at, retracted_activity_uri)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
			         CASE WHEN $15::text IS NULL THEN NULL ELSE now() END, $15)`,
			peerID, grantURI, snap.ID, snap.AttributedTo, title, description, snap.Sensitivity,
			snap.CommentsEnabled, pub, upd, digest, v.seconds, v.nanos, v.id, retractedBy)
		return err
	}
	if cur.retracted {
		return errors.New("received post snapshot: a retracted record is never revised")
	}
	_, err := tx.Exec(ctx, `UPDATE federation_received_posts
		 SET title = $2, description = $3, sensitivity = $4, comments_enabled = $5, published_at = $6,
		     updated_at = $7, logical_digest = $8,
		     version_published_seconds = $9, version_published_nanos = $10, version_activity_uri = $11
		 WHERE id = $1 AND retracted_at IS NULL`,
		cur.id, snap.Title, snap.Description, snap.Sensitivity, snap.CommentsEnabled, pub, upd, digest,
		v.seconds, v.nanos, v.id)
	return err
}

// ApplyPostRevision decides and applies a revision of a post (an Update
// carrying aa:post and aa:audience, §16.8) in one transaction, to the
// received post of exactly the grant its aa:audience names.
//
// Every decision is made here, under the transaction's locks, in the
// order of §16.8 Dispatch and of every other writer of a received post:
// the peer (enabled, connected, both profiles), the exact grant (applied,
// live by the database clock after its lock, peer-wide, at view scope or
// above, of this very post), then that grant's received post.
//
//   - A grant not applied yet whose admitted aa:Share is still pending is
//     waited for (awaiting_grant); anything else that names no applied
//     grant, an ended or insufficient one, or another post is refused
//     with audience_refused.
//   - A revision establishes the snapshot of a grant that has none (a
//     grant made before the profile, or one whose snapshot has not
//     arrived), and otherwise revises that grant's record in place: same
//     id, peer, grant and post, so the record keeps its exact permission
//     boundary. It never touches another grant's record, a local post or
//     the conversation.
//   - It applies only when its signed (published, id) comes after the
//     version the record shows; an older, equal or repeated one is
//     processed and changes nothing.
//   - It never replaces the author the record established: a revision
//     naming another author is refused (conversation_invalid). Before the
//     record exists, the author named by the grant's admitted bootstrap
//     aa:Share, when it carries a snapshot, is that author already.
//   - Public only: a revision whose snapshot is not public, or of a record
//     stored with a snapshot that is not public, is refused
//     (audience_refused), and that record is kept as it is.
//   - A retraction is final (§16.8): a revision of a record its author
//     retracted is refused (conversation_invalid) and changes nothing, and
//     a revision that would establish the record of a grant under which
//     its author's retraction arrived first (a tombstone for this peer,
//     grant, post and author) stores it already retracted.
func (s Service) ApplyPostRevision(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	var dec inbox.ConversationDecision
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		dec, err = s.applyPostRevision(ctx, tx, peerID, env)
		return err
	})
	return dec, err
}

func (s Service) applyPostRevision(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, env *federation.Envelope) (inbox.ConversationDecision, error) {
	// 1. The peer: enabled and connected, with both profiles.
	if dec, err := lockPeerLive(ctx, tx, peerID); dec != nil || err != nil {
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		return *dec, nil
	}
	// 2. The exact grant aa:audience names; when it is not applied, read
	// again with its aa:Share under the per-peer lock (lockAudienceGrant).
	audience := federation.ConversationAudience(env)
	g, ok, st, err := lockAudienceGrant(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if !ok {
		if st == "pending" {
			return waiting("awaiting_grant", audience), nil
		}
		return refused(federation.InboxStatusAudienceRefused, "aa:audience names no grant of this peer"), nil
	}
	if !g.live {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not live"), nil
	}
	// A grant bound to one user is revised only by a revision sealed to
	// that user (#1608 named view, namedBound).
	bound, err := namedBound(ctx, tx, peerID, env.ID, evidenceKindRevision, g)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	if !bound || !g.scope.Covers(federation.ShareScopeView) {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is not peer-wide at view scope"), nil
	}
	// 3. The post is the grant's post.
	if g.kind != string(federation.ShareObjectKindPost) || g.objectURI != env.Object {
		return refused(federation.InboxStatusAudienceRefused, "the grant aa:audience names is for another object"), nil
	}
	// The revision itself, checked at receipt and again here.
	snap, err := federation.ParsePostSnapshot(env.Extra[federation.MemberPost], env.Object, federation.OriginOf(env.Actor))
	if err != nil {
		return refused(federation.InboxStatusConversationInvalid, err.Error()), nil
	}
	if snap.AttributedTo != env.Actor {
		return refused(federation.InboxStatusConversationInvalid, "a revision of a post must be signed by its author"), nil
	}
	// This receiver applies revisions of public posts only (its public,
	// peer-wide slice); the snapshot shape itself allows team.
	if snap.Sensitivity != "public" {
		return refused(federation.InboxStatusAudienceRefused, "this receiver applies a revision only of a public post"), nil
	}
	digest, err := federation.ConversationLogicalDigest(env)
	if err != nil {
		return refused(federation.InboxStatusConversationInvalid, err.Error()), nil
	}
	// 4. That grant's received post, the only record a revision under it
	// may change.
	if err := lockSnapshotIdentity(ctx, tx, peerID, audience); err != nil {
		return inbox.ConversationDecision{}, err
	}
	cur, found, err := lockStoredSnapshot(ctx, tx, peerID, audience)
	if err != nil {
		return inbox.ConversationDecision{}, err
	}
	v := versionOf(env)
	if !found {
		// The admitted bootstrap's snapshot already names the author of
		// this grant's first snapshot: a revision by anyone else never
		// establishes the record ahead of it.
		author, err := bootstrapAuthor(ctx, tx, peerID, audience, env.Object)
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		if author != "" && author != snap.AttributedTo {
			return refused(federation.InboxStatusConversationInvalid, "a revision cannot name another author than its grant's bootstrap snapshot"), nil
		}
		gone, err := postTombstone(ctx, tx, peerID, audience, env.Object, snap.AttributedTo)
		if err != nil {
			return inbox.ConversationDecision{}, err
		}
		if err := writeSnapshot(ctx, tx, peerID, audience, nil, snap, digest, v, gone); err != nil {
			return inbox.ConversationDecision{}, fmt.Errorf("store received post revision: %w", err)
		}
		return inbox.ConversationDecision{Applied: true, SnapshotWritten: true}, nil
	}
	if cur.objectURI != env.Object || cur.author != snap.AttributedTo {
		return refused(federation.InboxStatusConversationInvalid, "a revision cannot change the received post's post or author"), nil
	}
	if cur.retracted {
		return refused(federation.InboxStatusConversationInvalid, "the received post was retracted by its author"), nil
	}
	// A record stored with a snapshot that is not public (a bootstrap of a
	// team post) stays as it is: a public revision never makes it readable.
	if cur.sensitivity != "public" {
		return refused(federation.InboxStatusAudienceRefused, "the grant's received post is not public; this receiver does not revise it"), nil
	}
	if !v.after(cur.version) {
		return inbox.ConversationDecision{Applied: true}, nil // an older, equal or repeated revision changes nothing
	}
	if err := writeSnapshot(ctx, tx, peerID, audience, &cur, snap, digest, v, nil); err != nil {
		return inbox.ConversationDecision{}, fmt.Errorf("apply received post revision: %w", err)
	}
	return inbox.ConversationDecision{Applied: true, SnapshotWritten: true}, nil
}
