// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// readOnlyBegin is the one transaction framing a read of these routes may
// open: pgx's statement for TxOptions{IsoLevel: RepeatableRead,
// AccessMode: ReadOnly} (the #1776 fields projection's snapshot).
const readOnlyBegin = "begin isolation level repeatable read read only"

// readOnlyFramingProblems lists what is wrong with stmts as a read: every
// statement is a SELECT, or exactly readOnlyBegin, or the COMMIT closing
// it, with frames balanced and never nested. Anything else (a write, a
// plain or read-write BEGIN, another isolation, a ROLLBACK, an unclosed or
// unopened frame) is a problem. frames counts the closed frames.
func readOnlyFramingProblems(stmts []string) (problems []string, frames int) {
	inside := false
	for _, raw := range stmts {
		s := strings.ToLower(strings.Join(strings.Fields(stripLeadingComments(raw)), " "))
		switch {
		case s == readOnlyBegin:
			if inside {
				problems = append(problems, "nested: "+raw)
			}
			inside = true
		case s == "commit":
			if !inside {
				problems = append(problems, "commit outside a read-only frame")
			}
			inside = false
			frames++
		case strings.HasPrefix(s, "select"):
		default:
			problems = append(problems, "not a read: "+raw)
		}
	}
	if inside {
		problems = append(problems, "a read-only frame was never committed")
	}
	return problems, frames
}

// stripLeadingComments drops the leading "--" comment lines a statement
// may carry (sqlc prefixes its queries with "-- name: ..."), so the
// statement itself is what is classified.
func stripLeadingComments(sql string) string {
	for {
		t := strings.TrimLeft(sql, " \t\r\n")
		if !strings.HasPrefix(t, "--") {
			return t
		}
		i := strings.IndexByte(t, '\n')
		if i < 0 {
			return ""
		}
		sql = t[i+1:]
	}
}

// checkReadOnlyFraming fails t for every problem and returns the frames.
func checkReadOnlyFraming(t *testing.T, what string, stmts []string) int {
	t.Helper()
	problems, frames := readOnlyFramingProblems(stmts)
	for _, p := range problems {
		t.Errorf("%s: %s", what, p)
	}
	return frames
}

// The checker is the guard: it accepts only SELECTs and the verified
// read-only repeatable-read framing, and refuses every other shape.
func TestReadOnlyFraming_TheGuardRefusesAnythingButAVerifiedRead(t *testing.T) {
	ok := [][]string{
		{"SELECT 1"},
		{"select 1", readOnlyBegin, "SELECT 2", "SELECT 3", "commit", "SELECT 4"},
		{"BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY", "SELECT 1", "COMMIT"},
		{readOnlyBegin, "-- name: ListThings :many\n-- a note\nSELECT 1", "commit"},
	}
	for _, s := range ok {
		if p, _ := readOnlyFramingProblems(s); len(p) != 0 {
			t.Errorf("%q refused: %v", s, p)
		}
	}
	bad := map[string][]string{
		"a write":                      {"SELECT 1", "INSERT INTO t VALUES (1)"},
		"an update inside the frame":   {readOnlyBegin, "UPDATE t SET x = 1", "commit"},
		"a plain begin":                {"begin", "SELECT 1", "commit"},
		"a read-write repeatable read": {"begin isolation level repeatable read", "SELECT 1", "commit"},
		"another isolation":            {"begin isolation level read committed read only", "SELECT 1", "commit"},
		"a serializable read write":    {"begin isolation level serializable read write", "SELECT 1", "commit"},
		"a rollback":                   {readOnlyBegin, "SELECT 1", "rollback"},
		"an unclosed frame":            {readOnlyBegin, "SELECT 1"},
		"a commit without a frame":     {"SELECT 1", "commit"},
		"a nested frame":               {readOnlyBegin, readOnlyBegin, "commit", "commit"},
		"a locking read via CTE":       {"WITH x AS (DELETE FROM t RETURNING *) SELECT * FROM x"},
		"set transaction read write":   {readOnlyBegin, "SET TRANSACTION READ WRITE", "commit"},
		"a commented write":            {"-- name: DropThings :exec\nDELETE FROM t"},
		"only a comment":               {"-- SELECT 1"},
	}
	for name, s := range bad {
		if p, _ := readOnlyFramingProblems(s); len(p) == 0 {
			t.Errorf("%s accepted: %q", name, s)
		}
	}
}

// keepFields stores a fields snapshot (member, in its RFC 8785 form) of r
// bound to version and fileSet, published at, as the receiver keeps one.
func (f *fx) keepFields(r record, version, fileSet string, at time.Time, member string) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	var rev uuid.UUID
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO federation_received_asset_revisions
			(peer_id, origin_asset_uri, activity_uri, activity_type, actor_uri, published, version_uri, file_set_sha256, mature, ai_provenance, record)
			VALUES ($1, $2, $3, 'Update', $4, $5, $6, $7, FALSE, NULL, '{}'::jsonb) RETURNING id`,
			r.peer.id, r.object, r.peer.url+"/activities/f-"+uuid.NewString(), r.peer.url+"/users/alice", at, version, fileSet).Scan(&rev); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO federation_received_asset_fields
			(revision_id, profile_token, member, snapshot, published_seconds, published_nanos, published_text,
			 origin_signer_key_id, origin_signature_algorithm, origin_signature_value, recipient_signer_key_id)
			VALUES ($1, 'asset-fields-1', $2::text, $2::text::jsonb, $3, $4, $5, $6, 'Ed25519', 'sig', $7)`,
			rev, member, at.Unix(), at.Nanosecond(), at.UTC().Format(time.RFC3339Nano), r.peer.url+"/users/alice#main-key", recipientKey)
		return err
	}); err != nil {
		f.t.Fatalf("keep fields: %v", err)
	}
	return rev
}
