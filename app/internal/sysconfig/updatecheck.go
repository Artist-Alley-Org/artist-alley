// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package sysconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Release update check storage (#1518, ADR 0107).
//
// Two rows, deliberately separate:
//
//   - KeyUpdateCheck is the admin's consent, `{"enabled": true}`. ABSENT
//     MEANS OFF, exactly like KeyPublicMode: no migration seeds it, so a
//     fresh install and an upgraded one both read "off" without a row.
//     Only the exact JSON value `true` under "enabled" in a JSON object
//     counts as consent; anything else (a string "true", 1, null, a
//     non-object) fails closed.
//   - KeyUpdateCheckState is the check's own bookkeeping: the claimed
//     UTC attempt day and the last valid answer. Every write to it
//     merges named fields into the stored object, so the day claim and
//     the answer record never overwrite each other or fields a later
//     slice adds (the admin's dismissed version).
//
// The day claim is one statement: it inserts or advances
// last_attempt_day only while consent is present and the stored day is
// earlier than the requested one. Postgres serialises concurrent
// upserts on the same key, and the ON CONFLICT ... WHERE re-check runs
// against the latest committed row, so across every node and restart
// exactly one caller wins a given day. A failed attempt keeps its
// claim; the next try is the next UTC day.

// updateCheckConsentPredicate is the single definition of "consent is
// on" used by both the read and the claim, applied to a row alias `c`.
const updateCheckConsentPredicate = `c.key = $1
	AND jsonb_typeof(c.value) = 'object'
	AND c.value -> 'enabled' = 'true'::jsonb`

// updateCheckDayLayout is the stored form of a UTC attempt day. It
// sorts lexically in date order, which the claim relies on.
const updateCheckDayLayout = "2006-01-02"

// UpdateCheckConsent is the payload stored under KeyUpdateCheck.
type UpdateCheckConsent struct {
	Enabled bool `json:"enabled"`
}

// UpdateCheckState is the payload stored under KeyUpdateCheckState.
type UpdateCheckState struct {
	// LastAttemptDay is the UTC day (YYYY-MM-DD) the install last
	// claimed an attempt, successful or not.
	LastAttemptDay string `json:"last_attempt_day,omitempty"`
	// LatestVersion and ReleaseNotesURL come only from an answer the
	// update check validated; they are never set from an unchecked
	// payload.
	LatestVersion   string `json:"latest_version,omitempty"`
	ReleaseNotesURL string `json:"release_notes_url,omitempty"`
	// CheckedAt is when the last valid answer was recorded (RFC 3339).
	CheckedAt string `json:"checked_at,omitempty"`
	// DismissedVersion is the one release an admin dismissed the notice
	// for. It is only ever written by DismissUpdateCheckVersion, bound to
	// the LatestVersion stored at that moment.
	DismissedVersion string `json:"dismissed_version,omitempty"`
}

// UpdateCheckEnabled reports whether the admin has turned the update
// check on. An absent or malformed consent row reads as false.
func (s *Store) UpdateCheckEnabled(ctx context.Context) (bool, error) {
	var on bool
	err := s.Pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM system_config c WHERE `+updateCheckConsentPredicate+`)`,
		KeyUpdateCheck,
	).Scan(&on)
	if err != nil {
		return false, fmt.Errorf("sysconfig: read %q: %w", KeyUpdateCheck, err)
	}
	return on, nil
}

// SetUpdateCheckConsent writes the admin's consent. Writing false keeps
// an explicit opt-out row rather than deleting it; both read as off.
func (s *Store) SetUpdateCheckConsent(ctx context.Context, v UpdateCheckConsent) error {
	return s.setKey(ctx, KeyUpdateCheck, v)
}

// SetUpdateCheckConsentTx writes the admin's consent inside the caller's
// transaction. First-run setup uses it so an opt-in lands only when the
// whole setup commits.
func (s *Store) SetUpdateCheckConsentTx(ctx context.Context, tx pgx.Tx, v UpdateCheckConsent) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("sysconfig: marshal %q: %w", KeyUpdateCheck, err)
	}
	if err := New(tx).UpsertSystemConfig(ctx, UpsertSystemConfigParams{Key: KeyUpdateCheck, Value: payload}); err != nil {
		return fmt.Errorf("sysconfig: upsert %q: %w", KeyUpdateCheck, err)
	}
	return nil
}

// DismissUpdateCheckVersion records an admin's dismissal of the notice
// for version, and reports whether it was recorded.
//
// The write is one UPDATE that merges only dismissed_version and only
// while version is still the stored latest_version. So a dismissal that
// arrives after a newer answer has been recorded changes nothing and
// can never hide the newer release, and the claimed day, the latest
// answer and every other field are left as they were. The caller
// validates that version is a release newer than the running build.
func (s *Store) DismissUpdateCheckVersion(ctx context.Context, version string) (bool, error) {
	if version == "" {
		return false, nil
	}
	tag, err := s.Pool.Exec(ctx, `
UPDATE system_config
SET value = value || jsonb_build_object('dismissed_version', $2::text),
    updated_at = NOW()
WHERE key = $1
  AND jsonb_typeof(value) = 'object'
  AND value ->> 'latest_version' = $2::text`,
		KeyUpdateCheckState, version)
	if err != nil {
		return false, fmt.Errorf("sysconfig: dismiss update check version: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// GetUpdateCheckState returns the stored state, or the zero value when
// the check has never claimed a day.
func (s *Store) GetUpdateCheckState(ctx context.Context) (UpdateCheckState, error) {
	var out UpdateCheckState
	if err := s.getKey(ctx, KeyUpdateCheckState, &out); err != nil {
		return UpdateCheckState{}, err
	}
	return out, nil
}

// ClaimUpdateCheckDay atomically claims the UTC attempt day for the
// whole install. It returns true for exactly one caller per day, and
// only while consent is on; it returns false when consent is off, when
// the day (or a later one) is already claimed, or on error. day is a
// UTC calendar day; its time of day is ignored.
func (s *Store) ClaimUpdateCheckDay(ctx context.Context, day time.Time) (bool, error) {
	d := day.UTC().Format(updateCheckDayLayout)
	rows, err := s.Pool.Query(ctx, `
INSERT INTO system_config (key, value, updated_at)
SELECT $2, jsonb_build_object('last_attempt_day', $3::text), NOW()
WHERE EXISTS (SELECT 1 FROM system_config c WHERE `+updateCheckConsentPredicate+`)
ON CONFLICT (key) DO UPDATE SET
    value = (CASE WHEN jsonb_typeof(system_config.value) = 'object'
                  THEN system_config.value ELSE '{}'::jsonb END)
            || jsonb_build_object('last_attempt_day', $3::text),
    updated_at = NOW()
WHERE COALESCE(CASE WHEN jsonb_typeof(system_config.value) = 'object'
                    THEN system_config.value ->> 'last_attempt_day' END, '') < $3::text
RETURNING 1`,
		KeyUpdateCheck, KeyUpdateCheckState, d)
	if err != nil {
		return false, fmt.Errorf("sysconfig: claim update check day: %w", err)
	}
	defer rows.Close()
	won := rows.Next()
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("sysconfig: claim update check day: %w", err)
	}
	return won, nil
}

// ErrUpdateCheckNotRecorded reports that a validated answer was not
// stored: consent was withdrawn, or the attempt's claim day is no
// longer the stored claim (a later day has been claimed since, or no
// day was claimed at all).
var ErrUpdateCheckNotRecorded = errors.New("sysconfig: update check result not recorded")

// RecordUpdateCheckResult merges a validated answer into the state row,
// leaving last_attempt_day and any other stored field untouched.
//
// claimDay is the UTC day the attempt claimed with ClaimUpdateCheckDay.
// The answer is recorded only while that day is still the stored claim
// and consent is still on, both checked in the same UPDATE. So a slow
// answer to a prior day's request can never overwrite the state of a
// newer day another worker has claimed since, and an opt-out that lands
// while a request is in flight discards the answer.
func (s *Store) RecordUpdateCheckResult(ctx context.Context, claimDay time.Time, latestVersion, releaseNotesURL string, checkedAt time.Time) error {
	if latestVersion == "" || releaseNotesURL == "" {
		return fmt.Errorf("sysconfig: record update check result: empty field")
	}
	tag, err := s.Pool.Exec(ctx, `
UPDATE system_config
SET value = value || jsonb_build_object(
        'latest_version', $3::text,
        'release_notes_url', $4::text,
        'checked_at', $5::text),
    updated_at = NOW()
WHERE key = $2
  AND jsonb_typeof(value) = 'object'
  AND value ->> 'last_attempt_day' = $6::text
  AND EXISTS (SELECT 1 FROM system_config c WHERE `+updateCheckConsentPredicate+`)`,
		KeyUpdateCheck, KeyUpdateCheckState, latestVersion, releaseNotesURL,
		checkedAt.UTC().Format(time.RFC3339), claimDay.UTC().Format(updateCheckDayLayout))
	if err != nil {
		return fmt.Errorf("sysconfig: record update check result: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrUpdateCheckNotRecorded
	}
	return nil
}
