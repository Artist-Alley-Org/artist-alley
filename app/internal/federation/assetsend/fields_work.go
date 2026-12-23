// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Durable fields work (#1776, spec v1 §19, ADR 0110 §5, §7): obligations to
// send asset fields Updates to peers, recorded in the transaction of the
// change that requires them and processed later in bounded pages
// (federation_field_work, migration 00145).
//
// It is the metadata work ledger's pattern (metadata_work.go) in its own
// table, for two reasons: a fields capture must read one snapshot, so a
// page runs in a REPEATABLE READ transaction (CaptureAssetFields' contract),
// which the descriptive pages do not; and the descriptive obligations,
// their triggers and their pages stay exactly as they were.
//
// # Producers
//
// Migration 00145's triggers enqueue, in the transaction of the change:
//
//   - 'asset' rows: a value of an opted-in field inserted, changed or
//     deleted (a clear included); an asset's column the policy reads; an
//     asset share's grant; a version of the asset sealed (a fields Update
//     names a sealed version announced to its peer, and work that found
//     none was dropped);
//   - 'field' rows: an opted-in definition changed, or a field opted in or
//     out;
//   - 'all' rows: a peer that becomes able to carry the profile (enabled,
//     connected, not blocked, all four stored tokens).
//
// A change that concerns one peer queues work for that peer only (peer_id):
// a share's grant names its peer, and an 'all' row is always for the peer
// that became able to carry the profile, so neither resends to the others.
//
// A trigger first checks, cheaply, that at least one peer can carry the
// profile and (for a value or a definition) that the field is opted in,
// and queues nothing otherwise: with no peer holding all four tokens (no
// pairing negotiated asset-fields-1), ordinary writes add no row. Those checks race nothing: a change that
// makes a peer carryable, or a field opted in, holds an exclusive advisory
// lock until it commits and queues work itself, while every check takes the
// shared lock first (see the migration).
//
// # Processing (FieldsWork.RunOnce)
//
// One call handles ONE bounded page of ONE row, in one REPEATABLE READ
// transaction whose snapshot is taken by the claim:
//
//  1. the oldest row not locked by another processor is claimed
//     (FOR UPDATE SKIP LOCKED);
//  2. coalescing: a row not started yet absorbs the other not-started rows
//     of the same kind and target that the snapshot sees (an 'asset' row
//     for every peer also the asset's rows for one peer), since their
//     changes committed before it and this page captures them; a row
//     already in progress never absorbs anything, and a change committed
//     after the snapshot keeps its own row;
//  3. an 'all' row adds one 'asset' row for its peer per local live asset
//     after its cursor, and a 'field' row one for every peer per local live
//     asset holding a value of that field, at most a page of them, with no
//     peer work in that call;
//  4. an 'asset' row bumps the asset's send state
//     (federation_field_send_state), so a page whose snapshot predates
//     another page's commit for the same asset fails to serialize and is
//     retried with a fresh snapshot (no Update with an older snapshot is
//     ever ordered after a newer one); locks that asset's row; reads at
//     most a page of distinct peers (or its one peer) that can carry the
//     profile and hold a live peer-wide original-file share of it after its
//     cursor; and calls
//     RecordFieldsUpdate for each. A missing, deleted, remote or ineligible
//     asset or peer records nothing;
//  5. the cursor advances, or the row is deleted when the page was not
//     full.
//
// Everything a page writes commits together; an error, a serialization
// failure or a cancellation rolls all of it back and the next call repeats
// the page.
package assetsend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// The page bounds of FieldsWork.RunOnce.
const (
	DefaultFieldsWorkPage = 16
	MaxFieldsWorkPage     = 64
)

// ErrFieldsWorkPage is a page size out of range.
var ErrFieldsWorkPage = errors.New("assetsend: fields work page size out of range")

// FieldsWork processes the fields work ledger (file header).
type FieldsWork struct {
	Pool    *pgxpool.Pool
	Writer  *activities.Writer
	BaseURL string
	// Username resolves an owner's username, as for RecordFieldsUpdate.
	// When nil, the owner's username is read in the page's transaction.
	Username func(ctx context.Context, userRef int64) string
}

// RunOnce processes one page of at most limit items (0 means
// DefaultFieldsWorkPage) of the oldest unclaimed row. worked is false when
// no row was available. On an error nothing of the page is kept.
func (f FieldsWork) RunOnce(ctx context.Context, limit int) (worked bool, err error) {
	if limit == 0 {
		limit = DefaultFieldsWorkPage
	}
	if limit < 0 || limit > MaxFieldsWorkPage {
		return false, ErrFieldsWorkPage
	}
	if f.Pool == nil || f.Writer == nil {
		return false, errors.New("assetsend: fields work needs a pool and a writer")
	}
	err = pgx.BeginTxFunc(ctx, f.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		var (
			id                                                uuid.UUID
			kind                                              string
			assetID, fieldID, peerID, assetCursor, peerCursor *uuid.UUID
		)
		err := tx.QueryRow(ctx, `SELECT id, kind, asset_id, field_id, peer_id, asset_cursor, peer_cursor FROM federation_field_work
			ORDER BY created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id, &kind, &assetID, &fieldID, &peerID, &assetCursor, &peerCursor)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("assetsend: claim fields work: %w", err)
		}
		worked = true
		switch {
		case kind == "all" && peerID != nil:
			if assetCursor == nil {
				if err := coalesce(ctx, tx, id, `kind = 'all' AND asset_cursor IS NULL AND peer_id = $2`, *peerID); err != nil {
					return err
				}
			}
			return f.expand(ctx, tx, id, assetCursor, peerID, limit, `SELECT id FROM assets
				WHERE origin_server_id IS NULL AND deleted_at IS NULL AND ($1::uuid IS NULL OR id > $1)
				ORDER BY id LIMIT $2`)
		case kind == "field" && fieldID != nil:
			if assetCursor == nil {
				if err := coalesce(ctx, tx, id, `kind = 'field' AND asset_cursor IS NULL AND field_id = $2`, *fieldID); err != nil {
					return err
				}
			}
			return f.expand(ctx, tx, id, assetCursor, nil, limit, `SELECT a.id FROM assets a
				WHERE a.origin_server_id IS NULL AND a.deleted_at IS NULL AND ($1::uuid IS NULL OR a.id > $1)
				  AND EXISTS (SELECT 1 FROM asset_field_value v WHERE v.asset_id = a.id AND v.field_id = $3)
				ORDER BY a.id LIMIT $2`, *fieldID)
		case kind == "asset" && assetID != nil:
			switch {
			case peerID != nil:
				// One peer's row has no cursor; it absorbs that peer's rows only.
				if err := coalesce(ctx, tx, id, `kind = 'asset' AND asset_id = $2 AND peer_id = $3`, *assetID, *peerID); err != nil {
					return err
				}
			case peerCursor == nil:
				// A row for every peer covers the asset's rows for one peer too.
				if err := coalesce(ctx, tx, id, `kind = 'asset' AND peer_cursor IS NULL AND asset_id = $2`, *assetID); err != nil {
					return err
				}
			}
			return f.peers(ctx, tx, id, *assetID, peerID, peerCursor, limit)
		}
		return fmt.Errorf("assetsend: fields work %s has an unknown shape", id)
	})
	if err != nil {
		return false, err
	}
	return worked, nil
}

// coalesce deletes the not-started rows matching where (beside row id)
// that this page's snapshot sees and no other processor holds: their
// changes committed before the snapshot, so this page's capture includes
// them. $1 is id; further arguments follow.
func coalesce(ctx context.Context, tx pgx.Tx, id uuid.UUID, where string, args ...any) error {
	if _, err := tx.Exec(ctx, `DELETE FROM federation_field_work WHERE id IN (
		SELECT id FROM federation_field_work WHERE id <> $1 AND `+where+` FOR UPDATE SKIP LOCKED)`, append([]any{id}, args...)...); err != nil {
		return fmt.Errorf("assetsend: coalesce fields work: %w", err)
	}
	return nil
}

// expand adds one 'asset' row for peer (nil: every peer) per asset of the
// page sql reads after cursor ($1, then the limit $2 and extra), and
// advances or completes row id.
func (f FieldsWork) expand(ctx context.Context, tx pgx.Tx, id uuid.UUID, cursor, peer *uuid.UUID, limit int, sql string, extra ...any) error {
	page, err := uuidPage(ctx, tx, sql, append([]any{cursor, limit}, extra...)...)
	if err != nil {
		return fmt.Errorf("assetsend: read the assets for fields work: %w", err)
	}
	if len(page) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO federation_field_work (kind, asset_id, peer_id)
			SELECT 'asset', a, $2 FROM unnest($1::uuid[]) WITH ORDINALITY AS t(a, n) ORDER BY n`, page, peer); err != nil {
			return fmt.Errorf("assetsend: add asset fields work: %w", err)
		}
	}
	return advanceFields(ctx, tx, id, "asset_cursor", page, limit)
}

// peers records one fields Update of assetID for each carryable peer of a
// page after cursor (only, when it is set), and advances or completes
// 'asset' row id.
func (f FieldsWork) peers(ctx context.Context, tx pgx.Tx, id, assetID uuid.UUID, only, cursor *uuid.UUID, limit int) error {
	// Serialize the asset's pages (file header, step 4).
	if _, err := tx.Exec(ctx, `INSERT INTO federation_field_send_state (asset_id) VALUES ($1)
		ON CONFLICT (asset_id) DO UPDATE SET pages = federation_field_send_state.pages + 1, updated_at = now()`, assetID); err != nil {
		return fmt.Errorf("assetsend: order the asset's fields work: %w", err)
	}
	var held bool
	err := tx.QueryRow(ctx, `SELECT TRUE FROM assets WHERE id = $1 FOR UPDATE`, assetID).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return advanceFields(ctx, tx, id, "peer_cursor", nil, limit)
	}
	if err != nil {
		return fmt.Errorf("assetsend: lock the asset for fields work: %w", err)
	}
	p := federation.AssetFieldsProfiles
	page, err := uuidPage(ctx, tx, `SELECT pe.id FROM federation_peers pe
		WHERE ($2::uuid IS NULL OR pe.id > $2) AND ($8::uuid IS NULL OR pe.id = $8)
		  AND pe.enabled AND pe.status = 'connected' AND NOT pe.blocked AND jsonb_typeof(pe.capabilities) = 'array'
		  AND pe.capabilities ? $4 AND pe.capabilities ? $5 AND pe.capabilities ? $6 AND pe.capabilities ? $7
		  AND EXISTS (SELECT 1 FROM federation_shares s
		               WHERE s.peer_id = pe.id AND s.object_kind = 'asset' AND s.object_id = $1
		                 AND s.allow_original AND s.target_user_url IS NULL AND s.revoked_at IS NULL
		                 AND (s.expires_at IS NULL OR s.expires_at > now()))
		ORDER BY pe.id LIMIT $3`, assetID, cursor, limit, p[0], p[1], p[2], p[3], only)
	if err != nil {
		return fmt.Errorf("assetsend: read the peers for fields work: %w", err)
	}
	username := f.Username
	if username == nil && len(page) > 0 {
		if username, err = ownerUsername(ctx, tx, assetID); err != nil {
			return err
		}
	}
	for _, peer := range page {
		if _, err := RecordFieldsUpdate(ctx, tx, f.Writer, FieldsChange{AssetID: assetID, PeerID: peer, BaseURL: f.BaseURL,
			Username: username}); err != nil {
			return err
		}
	}
	if only != nil {
		// A row for one peer is done in one page.
		return advanceFields(ctx, tx, id, "peer_cursor", nil, limit)
	}
	return advanceFields(ctx, tx, id, "peer_cursor", page, limit)
}

// advanceFields moves row id's cursor column to the page's last item, or
// deletes the row when the page was not full.
func advanceFields(ctx context.Context, tx pgx.Tx, id uuid.UUID, column string, page []uuid.UUID, limit int) error {
	if len(page) < limit {
		if _, err := tx.Exec(ctx, `DELETE FROM federation_field_work WHERE id = $1`, id); err != nil {
			return fmt.Errorf("assetsend: complete fields work: %w", err)
		}
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE federation_field_work SET `+column+` = $2 WHERE id = $1`, id, page[len(page)-1]); err != nil {
		return fmt.Errorf("assetsend: advance fields work: %w", err)
	}
	return nil
}

// FieldsWorkRunner processes the fields work ledger locally (#1776): the
// metadata runner's loop (runWorkPages) around FieldsWork.RunOnce, started
// under the server's lifecycle, logging the constant events
// "fields_work.origin_unavailable", "fields_work.origin_available" and
// "fields_work.page_failed" (a serialization failure between two pages of
// one asset is one, and is retried after the backoff).
type FieldsWorkRunner struct {
	Work   FieldsWork
	Origin func(ctx context.Context) string
	Logger *slog.Logger
	// Zero values mean the metadata runner's defaults (Page:
	// DefaultFieldsWorkPage).
	Burst   int
	Page    int
	Idle    time.Duration
	Yield   time.Duration
	Backoff time.Duration
}

// Run processes work until ctx ends.
func (r *FieldsWorkRunner) Run(ctx context.Context) {
	runWorkPages(ctx, workPacing{burst: r.Burst, idle: r.Idle, yield: r.Yield, backoff: r.Backoff}, "fields_work", r.Origin,
		func(ctx context.Context, level slog.Level, event string) {
			if r.Logger != nil {
				r.Logger.LogAttrs(ctx, level, event)
			}
		},
		func(ctx context.Context, origin string) (bool, error) {
			w := r.Work
			w.BaseURL = origin
			return w.RunOnce(ctx, r.Page)
		})
}
