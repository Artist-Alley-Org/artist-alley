// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package policies

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// The coverage predicate (ADR 0111 section 1), in one definition: a policy
// covers an object when the policy is active (section 12, the evaluator's
// suspendedReason) and the object satisfies assetCoversSQL or
// postCoversSQL, which is the
// object's eligibility (sections 6 and 7), the policy's level (its team,
// or a rule's includes, section 8), its exclude criteria and its object
// exclusions (section 9).
//
// Every reader of coverage builds its SQL here and nowhere else: a policy
// pass selects its candidates with it (processor.go, policyPass), the
// per-object decision re-evaluates it for each of the peer's policies
// under the object's lock (decideIn), and the preview counts and lists
// with it (preview.go), so the three cannot drift (section 17, as ADR 0063
// keeps one read rule in one place).
//
// The asset predicate reads the asset as `a` and its workflow state row as
// `ws` (assetFrom); the post predicate reads the post as `p` (postFrom).

// assetFrom is the FROM clause every asset coverage predicate reads.
const assetFrom = `assets a LEFT JOIN workflow_states ws ON ws.id = a.state_id`

// postFrom is the FROM clause every post coverage predicate reads.
const postFrom = `posts p`

// assetEligible is section 6's eligibility of an asset at the library
// level: local (origin_server_id NULL), not deleted, public or team, and
// either with no workflow state (NULL: never given one, as every upload is
// born, the amendment of 2026-12-25 for #1791) or in a non-terminal state
// of any asset domain (`asset:<type>`, whichever type it names, since
// nothing ties an asset's state to its own type: the amendment of
// 2026-12-25 for #1813). A terminal state, or a state of a non-asset
// domain such as `post`, is never eligible.
const assetEligible = `a.origin_server_id IS NULL AND a.deleted_at IS NULL AND a.sensitivity IN ('public', 'team')
	AND (a.state_id IS NULL OR (ws.domain LIKE 'asset:%' AND NOT ws.is_terminal))`

// args collects the bind parameters of one statement; add returns the
// placeholder of v.
type args struct{ vals []any }

func (q *args) add(v any) string {
	q.vals = append(q.vals, v)
	return fmt.Sprintf("$%d", len(q.vals))
}

// covered is what the predicate needs of a policy: a stored one, or a
// preview's draft (ID nil, so it has no object exclusions yet).
type covered struct {
	ID       *uuid.UUID
	Level    Level
	TeamID   *uuid.UUID
	Includes []Criterion
	Excludes []Criterion
}

func coveredOf(p Policy) covered {
	id := p.ID
	return covered{ID: &id, Level: p.Level, TeamID: p.TeamID, Includes: p.Includes, Excludes: p.Excludes}
}

// criterionSQL is whether the asset `a` matches one criterion (section 8):
// any of its values. A field criterion matches only a stored value of the
// field (an asset with no value matches none), compared exactly on the
// typed column the field's type uses; for a multi_select, any stored
// option that is any of the values. A state criterion matches only an
// asset in one of its states (a NULL state matches none). Never NULL.
func criterionSQL(q *args, c Criterion) string {
	if c.Kind == KindWorkflowState {
		return `COALESCE(a.state_id = ANY(` + q.add(c.StateIDs) + `::uuid[]), FALSE)`
	}
	var match string
	switch c.Column {
	case columnText:
		match = `v.value_text = ANY(` + q.add(c.Texts) + `::text[])`
	case columnOptions:
		match = `v.value_options && ` + q.add(c.Texts) + `::text[]`
	case columnNum:
		match = `v.value_num = ANY(` + q.add(c.Nums) + `::double precision[])`
	case columnDate:
		match = `v.value_date = ANY(` + q.add(c.Dates) + `::timestamptz[])`
	case columnRef:
		match = `v.value_ref = ANY(` + q.add(c.Refs) + `::uuid[])`
	default:
		return `FALSE`
	}
	return `EXISTS (SELECT 1 FROM asset_field_value v WHERE v.asset_id = a.id AND v.field_id = ` +
		q.add(c.FieldID) + `::uuid AND ` + match + `)`
}

// assetCoversSQL is whether policy p covers the asset `a`, beside its
// being active: eligible; in the policy's team for a team policy; matching
// every include of a rule policy (a rule with no include covers nothing);
// matching no exclude criterion; and not excluded as an object. Never NULL.
func assetCoversSQL(q *args, p covered) string {
	parts := []string{assetEligible}
	switch p.Level {
	case LevelTeam:
		if p.TeamID == nil {
			return `FALSE`
		}
		parts = append(parts, `a.team_id = `+q.add(*p.TeamID)+`::uuid`)
	case LevelRule:
		if len(p.Includes) == 0 {
			return `FALSE`
		}
		for _, c := range p.Includes {
			parts = append(parts, criterionSQL(q, c))
		}
	case LevelLibrary:
	default:
		return `FALSE`
	}
	for _, c := range p.Excludes {
		parts = append(parts, `NOT `+criterionSQL(q, c))
	}
	if p.ID != nil {
		parts = append(parts, `NOT EXISTS (SELECT 1 FROM federation_share_policy_exclusions x
		    WHERE x.policy_id = `+q.add(*p.ID)+`::uuid AND x.object_kind = 'asset' AND x.object_id = a.id)`)
	}
	return `COALESCE((` + strings.Join(parts, `) AND (`) + `), FALSE)`
}

// postCoversSQL is whether policy p covers the post `p`, beside its being
// active (section 7): local, not deleted, public, in the post domain's
// published state, of a public or team tier (visibility.PostSensitivitySQL,
// the strictest of its attached assets, its cover and its cover
// thumbnail); in the policy's team for a team policy; and not excluded as
// an object. A rule covers no post, and criteria name asset fields and
// asset states, so an exclude criterion never matches a post. Never NULL.
func postCoversSQL(q *args, pol covered) string {
	switch pol.Level {
	case LevelLibrary:
	case LevelTeam:
		if pol.TeamID == nil {
			return `FALSE`
		}
	default:
		return `FALSE`
	}
	parts := []string{`p.origin_server_id IS NULL AND p.deleted_at IS NULL AND p.visibility = 'public'`,
		`p.state_id = (SELECT id FROM workflow_states WHERE domain = ` + q.add(visibility.PostWorkflowDomain) +
			`::text AND code = ` + q.add(visibility.PostPublishedStateCode) + `::text)`,
		visibility.PostSensitivitySQL("p.id") + ` IN ('public', 'team')`}
	if pol.Level == LevelTeam {
		parts = append(parts, `p.team_id = `+q.add(*pol.TeamID)+`::uuid`)
	}
	if pol.ID != nil {
		parts = append(parts, `NOT EXISTS (SELECT 1 FROM federation_share_policy_exclusions x
		    WHERE x.policy_id = `+q.add(*pol.ID)+`::uuid AND x.object_kind = 'post' AND x.object_id = p.id)`)
	}
	return `COALESCE((` + strings.Join(parts, `) AND (`) + `), FALSE)`
}

// coveredPage is one page of the ids of the objects of kind that policy
// covers (beside its being active), in id order after cursor.
func coveredPage(ctx context.Context, db DBTX, kind federation.ShareObjectKind, pol covered, cursor *uuid.UUID, limit int) ([]uuid.UUID, error) {
	q := &args{}
	var sql string
	switch kind {
	case federation.ShareObjectKindAsset:
		cov := assetCoversSQL(q, pol)
		sql = `SELECT a.id FROM ` + assetFrom + ` WHERE ` + cov + ` AND (` + q.add(cursor) + `::uuid IS NULL OR a.id > ` +
			q.add(cursor) + `::uuid) ORDER BY a.id LIMIT ` + q.add(limit)
	case federation.ShareObjectKindPost:
		cov := postCoversSQL(q, pol)
		sql = `SELECT p.id FROM ` + postFrom + ` WHERE ` + cov + ` AND (` + q.add(cursor) + `::uuid IS NULL OR p.id > ` +
			q.add(cursor) + `::uuid) ORDER BY p.id LIMIT ` + q.add(limit)
	default:
		return nil, nil
	}
	rows, err := db.Query(ctx, sql, q.vals...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// objectCoverage reads one object FOR SHARE and reports, for each of pols
// in order, whether the policy covers it (coverage.go; the policies'
// being active is the caller's). A missing object is covered by none.
func objectCoverage(ctx context.Context, tx pgx.Tx, kind federation.ShareObjectKind, id uuid.UUID, pols []Policy) ([]bool, error) {
	q := &args{}
	cols := []string{`TRUE`}
	var sql string
	switch kind {
	case federation.ShareObjectKindAsset:
		for _, p := range pols {
			cols = append(cols, assetCoversSQL(q, coveredOf(p)))
		}
		sql = `SELECT ` + strings.Join(cols, ", ") + ` FROM ` + assetFrom + ` WHERE a.id = ` + q.add(id) + `::uuid FOR SHARE OF a`
	case federation.ShareObjectKindPost:
		for _, p := range pols {
			cols = append(cols, postCoversSQL(q, coveredOf(p)))
		}
		sql = `SELECT ` + strings.Join(cols, ", ") + ` FROM ` + postFrom + ` WHERE p.id = ` + q.add(id) + `::uuid FOR SHARE OF p`
	default:
		return make([]bool, len(pols)), nil
	}
	got := make([]bool, len(cols))
	dst := make([]any, len(cols))
	for i := range got {
		dst[i] = &got[i]
	}
	err := tx.QueryRow(ctx, sql, q.vals...).Scan(dst...)
	if errors.Is(err, pgx.ErrNoRows) {
		return make([]bool, len(pols)), nil
	}
	if err != nil {
		return nil, fmt.Errorf("policies: read %s %s: %w", kind, id, err)
	}
	return got[1:], nil
}
