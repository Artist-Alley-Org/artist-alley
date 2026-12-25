// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package policies

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// The criteria of a policy (#1792, ADR 0111 section 8), stored in
// federation_share_policy_criteria (migration 00149). An include belongs to
// a rule policy and narrows it (includes are ANDed); an exclude belongs to
// any policy and keeps out what it matches (excludes are ORed). The values
// inside one criterion are ORed. How a criterion is evaluated is coverage.go's.

// Criterion modes.
const (
	ModeInclude = "include"
	ModeExclude = "exclude"
)

// Criterion kinds.
const (
	KindFieldValue    = "field_value"
	KindWorkflowState = "workflow_state"
)

// The asset_field_value columns a field criterion compares, by field type
// (metadata.buildBatchValue's mapping).
const (
	columnText    = "value_text"
	columnOptions = "value_options"
	columnNum     = "value_num"
	columnDate    = "value_date"
	columnRef     = "value_ref"
)

// maxCriteria bounds each of a policy's include and exclude sets (the
// OpenAPI maxItems); maxValues bounds the values of one criterion.
const (
	maxCriteria = 32
	maxValues   = 100
)

// Criterion is one stored criterion. Exactly the typed values of Column
// are set for a field criterion (Texts for value_text and value_options);
// StateIDs for a state criterion.
type Criterion struct {
	Mode     string
	Kind     string
	FieldID  uuid.UUID
	Column   string
	Texts    []string
	Nums     []float64
	Dates    []time.Time
	Refs     []uuid.UUID
	StateIDs []uuid.UUID
}

// attachCriteria reads the criteria of ps into each policy's Includes and
// Excludes, in their stored order.
func attachCriteria(ctx context.Context, db DBTX, ps []Policy) error {
	if len(ps) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(ps))
	at := make(map[uuid.UUID]int, len(ps))
	for i := range ps {
		ids[i], at[ps[i].ID] = ps[i].ID, i
		ps[i].Includes, ps[i].Excludes = nil, nil
	}
	rows, err := db.Query(ctx, `SELECT policy_id, mode, kind, field_id, value_column, value_texts, value_nums, value_dates,
		       value_refs, state_ids
		  FROM federation_share_policy_criteria WHERE policy_id = ANY($1::uuid[]) ORDER BY policy_id, mode, position`, ids)
	if err != nil {
		return fmt.Errorf("policies: read criteria: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var pid uuid.UUID
		var c Criterion
		var field *uuid.UUID
		var column *string
		if err := rows.Scan(&pid, &c.Mode, &c.Kind, &field, &column, &c.Texts, &c.Nums, &c.Dates, &c.Refs, &c.StateIDs); err != nil {
			return fmt.Errorf("policies: read criteria: %w", err)
		}
		if field != nil {
			c.FieldID = *field
		}
		if column != nil {
			c.Column = *column
		}
		p := &ps[at[pid]]
		if c.Mode == ModeInclude {
			p.Includes = append(p.Includes, c)
		} else {
			p.Excludes = append(p.Excludes, c)
		}
	}
	return rows.Err()
}

// writeCriteria replaces the criteria of one mode of policy with cs. Each
// INSERT and DELETE queues a full pass of the policy (migration 00149's
// producer 10), and an INSERT first takes the exclusive lock of each field
// and state it names.
func writeCriteria(ctx context.Context, tx pgx.Tx, policy uuid.UUID, mode string, cs []Criterion) error {
	if _, err := tx.Exec(ctx, `DELETE FROM federation_share_policy_criteria WHERE policy_id = $1 AND mode = $2`, policy, mode); err != nil {
		return fmt.Errorf("policies: replace criteria: %w", err)
	}
	for i, c := range cs {
		var field *uuid.UUID
		var column *string
		if c.Kind == KindFieldValue {
			field, column = &c.FieldID, &c.Column
		}
		if _, err := tx.Exec(ctx, `INSERT INTO federation_share_policy_criteria
			    (policy_id, mode, kind, position, field_id, value_column, value_texts, value_nums, value_dates, value_refs, state_ids)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			policy, mode, c.Kind, i, field, column, nilIfEmpty(c.Texts), nilIfEmpty(c.Nums), nilIfEmpty(c.Dates),
			nilIfEmpty(c.Refs), nilIfEmpty(c.StateIDs)); err != nil {
			return fmt.Errorf("policies: write criterion: %w", err)
		}
	}
	return nil
}

func nilIfEmpty[T any](v []T) any {
	if len(v) == 0 {
		return nil
	}
	return v
}

// criterionAPI is the API form of c.
func criterionAPI(c Criterion) openapi.FederationSharePolicyCriterion {
	out := openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKind(c.Kind)}
	if c.Kind == KindWorkflowState {
		ids := append([]uuid.UUID(nil), c.StateIDs...)
		out.StateIds = &ids
		return out
	}
	f := c.FieldID
	out.FieldId = &f
	switch c.Column {
	case columnText:
		v := append([]string(nil), c.Texts...)
		out.ValueTexts = &v
	case columnOptions:
		v := append([]string(nil), c.Texts...)
		out.ValueOptions = &v
	case columnNum:
		v := append([]float64(nil), c.Nums...)
		out.ValueNums = &v
	case columnDate:
		v := append([]time.Time(nil), c.Dates...)
		out.ValueDates = &v
	case columnRef:
		v := append([]uuid.UUID(nil), c.Refs...)
		out.ValueRefs = &v
	}
	return out
}

func criteriaAPI(cs []Criterion) []openapi.FederationSharePolicyCriterion {
	out := make([]openapi.FederationSharePolicyCriterion, 0, len(cs))
	for _, c := range cs {
		out = append(out, criterionAPI(c))
	}
	return out
}

// criteriaAudit is the audit form of cs (ADR 0111 section 15): kinds and
// field and state ids only, never a field value.
func criteriaAudit(cs []Criterion) []map[string]any {
	out := make([]map[string]any, 0, len(cs))
	for _, c := range cs {
		if c.Kind == KindWorkflowState {
			ids := make([]string, len(c.StateIDs))
			for i, s := range c.StateIDs {
				ids[i] = s.String()
			}
			out = append(out, map[string]any{"kind": c.Kind, "state_ids": ids})
			continue
		}
		out = append(out, map[string]any{"kind": c.Kind, "field_id": c.FieldID.String()})
	}
	return out
}

// sameCriteria reports whether a and b are the same criteria in the same
// order, values included.
func sameCriteria(a, b []Criterion) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Kind != y.Kind || x.FieldID != y.FieldID || x.Column != y.Column ||
			!sameSlice(x.Texts, y.Texts) || !sameSlice(x.Nums, y.Nums) || !sameSlice(x.Refs, y.Refs) ||
			!sameSlice(x.StateIDs, y.StateIDs) || len(x.Dates) != len(y.Dates) {
			return false
		}
		for j := range x.Dates {
			if !x.Dates[j].Equal(y.Dates[j]) {
				return false
			}
		}
	}
	return true
}

func sameSlice[T comparable](a, b []T) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// --- validation (ADR 0111 section 8) -------------------------------------

// errInvalid is a criterion the API refuses with 400; its text is the
// response.
type errInvalid struct{ msg string }

func (e errInvalid) Error() string { return e.msg }

func invalid(format string, args ...any) error { return errInvalid{fmt.Sprintf(format, args...)} }

// invalidMessage is the 400 text of err, ok=false when err is not a
// refusal.
func invalidMessage(err error) (string, bool) {
	var e errInvalid
	if errors.As(err, &e) {
		return e.msg, true
	}
	return "", false
}

// columnOf is the asset_field_value column a field of type t is held in.
func columnOf(t string) (string, bool) {
	switch t {
	case "text", "longtext", "rich_text", "select", "tree":
		return columnText, true
	case "multi_select":
		return columnOptions, true
	case "number", "boolean":
		return columnNum, true
	case "date", "datetime":
		return columnDate, true
	case "reference":
		return columnRef, true
	}
	return "", false
}

// criteriaValidator validates criteria for one policy's creator, reading
// through db (ADR 0111 section 8). creator is the creator's authority,
// resolved by auth (nil when the creator is not an active user).
type criteriaValidator struct {
	db      DBTX
	creator *auth.Identity
}

func newCriteriaValidator(ctx context.Context, db DBTX, creator int64) (*criteriaValidator, error) {
	id, err := auth.ResolveActiveUserIdentity(ctx, db, creator)
	if err != nil {
		return nil, err
	}
	return &criteriaValidator{db: db, creator: id}, nil
}

// set validates the criteria of one mode and returns them as stored
// criteria. A refusal is an errInvalid naming the criterion.
func (v *criteriaValidator) set(ctx context.Context, mode string, in []openapi.FederationSharePolicyCriterion) ([]Criterion, error) {
	out := make([]Criterion, 0, len(in))
	for i, c := range in {
		got, err := v.one(ctx, mode, c)
		if err != nil {
			var e errInvalid
			if errors.As(err, &e) {
				return nil, invalid("%s criterion %d: %s", mode, i+1, e.msg)
			}
			return nil, err
		}
		out = append(out, got)
	}
	return out, nil
}

func (v *criteriaValidator) one(ctx context.Context, mode string, in openapi.FederationSharePolicyCriterion) (Criterion, error) {
	c := Criterion{Mode: mode, Kind: string(in.Kind)}
	values := map[string]int{}
	count := func(name string, n int, set bool) {
		if set {
			values[name] = n
		}
	}
	count("value_texts", lenOf(in.ValueTexts), in.ValueTexts != nil)
	count("value_options", lenOf(in.ValueOptions), in.ValueOptions != nil)
	count("value_nums", lenOf(in.ValueNums), in.ValueNums != nil)
	count("value_dates", lenOf(in.ValueDates), in.ValueDates != nil)
	count("value_refs", lenOf(in.ValueRefs), in.ValueRefs != nil)

	switch c.Kind {
	case KindWorkflowState:
		if in.FieldId != nil || len(values) > 0 {
			return c, invalid("a workflow_state criterion takes state_ids only")
		}
		if in.StateIds == nil || len(*in.StateIds) == 0 {
			return c, invalid("a workflow_state criterion needs at least one state id")
		}
		if len(*in.StateIds) > maxValues {
			return c, invalid("a criterion takes at most %d values", maxValues)
		}
		c.StateIDs = dedupe(*in.StateIds)
		for _, s := range c.StateIDs {
			var domain string
			var terminal bool
			err := v.db.QueryRow(ctx, `SELECT domain, is_terminal FROM workflow_states WHERE id = $1`, s).Scan(&domain, &terminal)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && !strings.HasPrefix(domain, "asset:")) {
				return c, invalid("workflow state %s does not exist as an asset workflow state", s)
			}
			if err != nil {
				return c, fmt.Errorf("policies: read workflow state %s: %w", s, err)
			}
			if terminal && mode == ModeInclude {
				return c, invalid("workflow state %s is terminal; an asset in it is never shared, so an include of it can never match", s)
			}
		}
		return c, nil
	case KindFieldValue:
	default:
		return c, invalid("kind must be field_value or workflow_state")
	}

	if in.StateIds != nil {
		return c, invalid("a field_value criterion takes no state_ids")
	}
	if in.FieldId == nil {
		return c, invalid("a field_value criterion needs field_id")
	}
	c.FieldID = *in.FieldId
	var typ, subject string
	var mirrors, readCap *string
	err := v.db.QueryRow(ctx, `SELECT type, subject_kind, mirrors_column, read_capability FROM field_definition WHERE id = $1`, c.FieldID).
		Scan(&typ, &subject, &mirrors, &readCap)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, invalid("field %s does not exist", c.FieldID)
	}
	if err != nil {
		return c, fmt.Errorf("policies: read field %s: %w", c.FieldID, err)
	}
	if subject != "asset" || mirrors != nil {
		return c, invalid("field %s is not an asset field held as a custom value (a mirrored title or description field, or a collection field)", c.FieldID)
	}
	// Policies are global (ADR 0111 section 16): the creator's global
	// answer, auth's one field read gate.
	if !auth.FieldValueReadable(v.creator, readCap, nil) {
		return c, invalid("the policy's creator does not hold %s, the read capability of field %s", *readCap, c.FieldID)
	}
	column, ok := columnOf(typ)
	if !ok {
		return c, invalid("field %s has a type a criterion cannot compare", c.FieldID)
	}
	c.Column = column
	want := map[string]string{columnText: "value_texts", columnOptions: "value_options", columnNum: "value_nums",
		columnDate: "value_dates", columnRef: "value_refs"}[column]
	for name := range values {
		if name != want {
			return c, invalid("field %s is of type %s, whose values go in %s, not %s", c.FieldID, typ, want, name)
		}
	}
	n, set := values[want]
	if !set || n == 0 {
		return c, invalid("field %s is of type %s: give one or more values in %s", c.FieldID, typ, want)
	}
	if n > maxValues {
		return c, invalid("a criterion takes at most %d values", maxValues)
	}
	switch want {
	case "value_texts":
		c.Texts = dedupe(*in.ValueTexts)
	case "value_options":
		c.Texts = dedupe(*in.ValueOptions)
	case "value_nums":
		c.Nums = dedupe(*in.ValueNums)
		if typ == "boolean" {
			for _, n := range c.Nums {
				if n != 0 && n != 1 {
					return c, invalid("field %s is a boolean: its values are 1 (true) or 0 (false)", c.FieldID)
				}
			}
		}
	case "value_dates":
		seen := map[int64]bool{}
		for _, d := range *in.ValueDates {
			if k := d.UnixNano(); !seen[k] {
				seen[k] = true
				c.Dates = append(c.Dates, d.UTC())
			}
		}
	case "value_refs":
		c.Refs = dedupe(*in.ValueRefs)
	}
	return c, nil
}

func lenOf[T any](p *[]T) int {
	if p == nil {
		return 0
	}
	return len(*p)
}

// dedupe drops repeated values, keeping the first of each.
func dedupe[T comparable](in []T) []T {
	seen := make(map[T]bool, len(in))
	out := make([]T, 0, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// --- references (ADR 0111 section 12, condition 4) -----------------------

// referencesExist reports whether every field and state the criteria of p
// name exists. An archived field exists: archiving keeps its values.
func referencesExist(ctx context.Context, db DBTX, p Policy) (bool, error) {
	fields := map[uuid.UUID]bool{}
	states := map[uuid.UUID]bool{}
	for _, set := range [][]Criterion{p.Includes, p.Excludes} {
		for _, c := range set {
			if c.Kind == KindFieldValue {
				fields[c.FieldID] = true
			}
			for _, s := range c.StateIDs {
				states[s] = true
			}
		}
	}
	if len(fields) == 0 && len(states) == 0 {
		return true, nil
	}
	f, s := keys(fields), keys(states)
	var ok bool
	if err := db.QueryRow(ctx, `SELECT
		    (SELECT count(*) FROM field_definition WHERE id = ANY($1::uuid[])) = cardinality($1::uuid[])
		AND (SELECT count(*) FROM workflow_states WHERE id = ANY($2::uuid[])) = cardinality($2::uuid[])`, f, s).Scan(&ok); err != nil {
		return false, fmt.Errorf("policies: read the references of policy %s: %w", p.ID, err)
	}
	return ok, nil
}

func keys(m map[uuid.UUID]bool) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}
