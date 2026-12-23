// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package moderationreports keeps local abuse reports about material this
// instance received from a peer (#73; migration 00142,
// federation_abuse_reports).
//
// A signed-in user who can read a received post or a received asset now
// reports it to this instance's administrators. A report stays on this
// instance: nothing is sent to the peer, no policy changes by itself and
// nobody outside the instance is notified. It names the local received
// record by kind and id and the peer it came from, both taken from the
// record under its own read rule (receivedposts.Service.AuthorizeReport,
// receivedassets.AuthorizeReport) inside the transaction that records the
// report, so a grant end, expiry or peer stop racing the report is either
// seen or waits. Nothing of the record is copied.
//
// Administrators (system.admin only) list reports and move an open one to
// resolved or dismissed, once: the decision is one UPDATE that only an open
// report passes.
package moderationreports

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Category is a report category, from a closed list.
type Category string

const (
	CategorySpam            Category = "spam"
	CategoryHarassment      Category = "harassment"
	CategoryUnsafeContent   Category = "unsafe_content"
	CategoryRightsViolation Category = "rights_violation"
	CategoryOther           Category = "other"
)

// Valid reports whether c is in the closed list.
func (c Category) Valid() bool {
	switch c {
	case CategorySpam, CategoryHarassment, CategoryUnsafeContent, CategoryRightsViolation, CategoryOther:
		return true
	}
	return false
}

// TargetKind is the kind of received record a report names.
type TargetKind string

const (
	TargetReceivedPost  TargetKind = "received_post"
	TargetReceivedAsset TargetKind = "received_asset"
)

// State is a report's state: open, then one terminal decision.
type State string

const (
	StateOpen      State = "open"
	StateResolved  State = "resolved"
	StateDismissed State = "dismissed"
)

// NoteLimit is the most characters a report's note may have after trimming.
const NoteLimit = 1000

var (
	// ErrInvalidCategory: a category outside the closed list.
	ErrInvalidCategory = errors.New("moderationreports: category not in the closed list")
	// ErrInvalidNote: a note over NoteLimit characters after trimming,
	// not valid UTF-8, or with control characters other than line breaks
	// and tabs.
	ErrInvalidNote = errors.New("moderationreports: note must be plain text of at most 1000 characters")
	// ErrInvalidDecision: a decision other than resolved or dismissed.
	ErrInvalidDecision = errors.New("moderationreports: decision must be resolved or dismissed")
	// ErrInvalidCursor: a list cursor this service did not issue.
	ErrInvalidCursor = errors.New("moderationreports: invalid cursor")
)

// NormalizeNote trims note; an empty note is none (nil). It refuses one
// over NoteLimit characters, not valid UTF-8, or with a control character
// other than a line break or a tab.
func NormalizeNote(note *string) (*string, error) {
	if note == nil {
		return nil, nil
	}
	n := strings.TrimSpace(*note)
	if n == "" {
		return nil, nil
	}
	if !utf8.ValidString(n) || utf8.RuneCountInString(n) > NoteLimit {
		return nil, ErrInvalidNote
	}
	for _, r := range n {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return nil, ErrInvalidNote
		}
	}
	return &n, nil
}

// Authorize decides, inside tx, whether caller may report the received
// record id now, and answers the peer it came from (taken from the record).
// ok false is the record's own not-found answer.
type Authorize func(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (peerID uuid.UUID, ok bool, err error)

// Auditor records the two report events inside the transaction that made
// them. Only stable references are passed: never the note or the content.
type Auditor interface {
	Submitted(ctx context.Context, tx pgx.Tx, reporter int64, reportID, peerID uuid.UUID, kind TargetKind, category Category)
	Decided(ctx context.Context, tx pgx.Tx, actor int64, reportID, peerID uuid.UUID, previous, current State)
}

// Service records, lists and decides reports.
type Service struct {
	Pool *pgxpool.Pool
	// AuthorizePost and AuthorizeAsset are the read rules of a received
	// post and a received asset (receivedposts.Service.AuthorizeReport,
	// receivedassets.AuthorizeReport). A kind without one refuses every
	// report of it.
	AuthorizePost  Authorize
	AuthorizeAsset Authorize
	// Audit, when set, records each new report and each real decision.
	Audit Auditor
}

// Submit records caller's report of the received record (kind, id), or
// finds caller's open report of it. It answers the report's id; ok false is
// the record's not-found answer (the caller cannot read it now), also when
// caller reported it before. category and note must be valid (ErrInvalid*),
// checked before anything is read.
//
// The record is authorized and the report written in one transaction, so
// the decision is made on the rows the read rule holds. At most one open
// report per caller and record: a concurrent or repeated submit finds the
// first one and records nothing; its note is never replaced.
func (s *Service) Submit(ctx context.Context, caller int64, kind TargetKind, id uuid.UUID, category Category, note *string) (uuid.UUID, bool, error) {
	if !category.Valid() {
		return uuid.Nil, false, ErrInvalidCategory
	}
	n, err := NormalizeNote(note)
	if err != nil {
		return uuid.Nil, false, err
	}
	var authorize Authorize
	switch kind {
	case TargetReceivedPost:
		authorize = s.AuthorizePost
	case TargetReceivedAsset:
		authorize = s.AuthorizeAsset
	}
	if caller <= 0 || authorize == nil {
		return uuid.Nil, false, nil
	}
	var reportID uuid.UUID
	var ok bool
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		peerID, readable, err := authorize(ctx, tx, caller, id)
		if err != nil || !readable {
			return err
		}
		// A concurrent submit either commits first (this INSERT then does
		// nothing and the SELECT finds its row) or waits for this one. The
		// loop covers an open report decided between the two statements.
		for attempt := 0; attempt < 3; attempt++ {
			err = tx.QueryRow(ctx, `INSERT INTO federation_abuse_reports (reporter_user_ref, target_kind, target_id, peer_id, category, note)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (reporter_user_ref, target_kind, target_id) WHERE state = 'open' DO NOTHING
				RETURNING id`, caller, string(kind), id, peerID, string(category), n).Scan(&reportID)
			if err == nil {
				if s.Audit != nil {
					s.Audit.Submitted(ctx, tx, caller, reportID, peerID, kind, category)
				}
				ok = true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("moderationreports: record report: %w", err)
			}
			err = tx.QueryRow(ctx, `SELECT id FROM federation_abuse_reports
				WHERE reporter_user_ref = $1 AND target_kind = $2 AND target_id = $3 AND state = 'open'`,
				caller, string(kind), id).Scan(&reportID)
			if err == nil {
				ok = true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("moderationreports: find open report: %w", err)
			}
		}
		return errors.New("moderationreports: open report changed concurrently")
	})
	if err != nil {
		return uuid.Nil, false, err
	}
	return reportID, ok, nil
}

// Report is one report as the administrators' queue shows it.
type Report struct {
	ID                uuid.UUID
	TargetKind        TargetKind
	TargetID          uuid.UUID
	PeerID            uuid.UUID
	PeerDisplayName   *string
	Category          Category
	Note              *string
	State             State
	CreatedAt         time.Time
	ReporterUsername  *string
	DecidedAt         *time.Time
	DecidedByUsername *string
}

const reportColumns = `r.id, r.target_kind, r.target_id, r.peer_id, p.display_name, r.category, r.note, r.state, r.created_at,
	u.username, r.decided_at, d.username
	FROM federation_abuse_reports r
	LEFT JOIN federation_peers p ON p.id = r.peer_id
	LEFT JOIN "user" u ON u.ref = r.reporter_user_ref
	LEFT JOIN "user" d ON d.ref = r.decided_by_user_ref`

func scanReport(row pgx.Row) (Report, error) {
	var r Report
	var kind, category, state string
	err := row.Scan(&r.ID, &kind, &r.TargetID, &r.PeerID, &r.PeerDisplayName, &category, &r.Note, &state, &r.CreatedAt,
		&r.ReporterUsername, &r.DecidedAt, &r.DecidedByUsername)
	r.TargetKind, r.Category, r.State = TargetKind(kind), Category(category), State(state)
	return r, err
}

// List answers one page of reports in states, newest first, and the cursor
// of the next page ("" when there is none). limit is clamped to 1..100.
func (s *Service) List(ctx context.Context, states []State, limit int, cursor string) ([]Report, string, error) {
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	var after *time.Time
	var afterID uuid.UUID
	if cursor != "" {
		t, id, err := decodeCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		after, afterID = &t, id
	}
	ss := make([]string, len(states))
	for i, st := range states {
		ss[i] = string(st)
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+reportColumns+`
		WHERE r.state = ANY($1::text[]) AND ($2::timestamptz IS NULL OR (r.created_at, r.id) < ($2, $3))
		ORDER BY r.created_at DESC, r.id DESC LIMIT $4`, ss, after, afterID, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("moderationreports: list: %w", err)
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, "", fmt.Errorf("moderationreports: list: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("moderationreports: list: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = encodeCursor(last.CreatedAt, last.ID)
	}
	return out, next, nil
}

func encodeCursor(t time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(t.UTC().Format(time.RFC3339Nano) + "|" + id.String()))
}

func decodeCursor(c string) (time.Time, uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, uuid.Nil, ErrInvalidCursor
	}
	ts, idStr, found := strings.Cut(string(raw), "|")
	if !found {
		return time.Time{}, uuid.Nil, ErrInvalidCursor
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, uuid.Nil, ErrInvalidCursor
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return time.Time{}, uuid.Nil, ErrInvalidCursor
	}
	return t, id, nil
}

// Outcome is Decide's answer.
type Outcome int

const (
	// Decided: this request moved the open report to the decision.
	Decided Outcome = iota
	// Unchanged: the report already had this decision; nothing recorded.
	Unchanged
	// Conflict: the report already has the other decision; nothing changed.
	Conflict
	// NotFound: there is no such report.
	NotFound
)

// Decide moves open report id to decision (resolved or dismissed) by actor.
// The move is one UPDATE that only an open report passes, so of concurrent
// decisions exactly one wins; the others then read the winner's state.
func (s *Service) Decide(ctx context.Context, actor int64, id uuid.UUID, decision State) (Report, Outcome, error) {
	if decision != StateResolved && decision != StateDismissed {
		return Report{}, NotFound, ErrInvalidDecision
	}
	outcome := NotFound
	var rep Report
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var peerID uuid.UUID
		err := tx.QueryRow(ctx, `UPDATE federation_abuse_reports SET state = $2, decided_at = now(), decided_by_user_ref = $3
			WHERE id = $1 AND state = 'open' RETURNING peer_id`, id, string(decision), actor).Scan(&peerID)
		switch {
		case err == nil:
			outcome = Decided
			if s.Audit != nil {
				s.Audit.Decided(ctx, tx, actor, id, peerID, StateOpen, decision)
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("moderationreports: decide: %w", err)
		}
		rep, err = scanReport(tx.QueryRow(ctx, `SELECT `+reportColumns+` WHERE r.id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			outcome = NotFound
			return nil
		}
		if err != nil {
			return fmt.Errorf("moderationreports: read report: %w", err)
		}
		if outcome != Decided {
			if rep.State == decision {
				outcome = Unchanged
			} else {
				outcome = Conflict
			}
		}
		return nil
	})
	if err != nil {
		return Report{}, NotFound, err
	}
	return rep, outcome, nil
}
