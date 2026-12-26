// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Rules, exclude criteria and their producers (#1792, ADR 0111 sections 8,
// 10, 12, 14 and 15). Every assertion reads the persisted rows. A rule's
// fields are made by its test, so only the test's own assets can match
// them; a state criterion or a library policy also reaches whatever other
// packages left in the suite's database, so those tests assert on their
// own assets only.

package policies_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

func (f *fixture) editCriteria(user int64, id uuid.UUID, includes, excludes *[]openapi.FederationSharePolicyCriterion) openapi.UpdateFederationSharePolicyResponseObject {
	f.t.Helper()
	cur := f.policyState(id)
	resp, err := f.admin.UpdateFederationSharePolicy(f.as(user), openapi.UpdateFederationSharePolicyRequestObject{Id: id,
		Body: &openapi.FederationSharePolicyUpdate{Scope: openapi.FederationSharePolicyUpdateScope(cur.Scope), ExpiresAt: cur.ExpiresAt,
			AllowOriginal: cur.AllowOriginal, AllowAccessCopies: cur.AllowAccessCopies, Includes: includes, Excludes: excludes}})
	if err != nil {
		f.t.Fatal(err)
	}
	return resp
}

func (f *fixture) mustEdit(user int64, id uuid.UUID, includes, excludes *[]openapi.FederationSharePolicyCriterion) {
	f.t.Helper()
	if resp, ok := f.editCriteria(user, id, includes, excludes).(openapi.UpdateFederationSharePolicy200JSONResponse); !ok {
		f.t.Fatalf("edit: %T %+v", resp, resp)
	}
}

func crit(cs ...openapi.FederationSharePolicyCriterion) *[]openapi.FederationSharePolicyCriterion {
	return &cs
}

func want(t *testing.T, what string, got map[uuid.UUID]bool, ids ...uuid.UUID) {
	t.Helper()
	if len(got) != len(ids) {
		t.Fatalf("%s: %d shared, want %d (%v)", what, len(got), len(ids), got)
	}
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("%s: %s is not shared", what, id)
		}
	}
}

// An include by field value alone, and an include by state alone, each
// share exactly the assets that match it; an asset with no value for the
// field, and one with no workflow state, match neither.
func TestRule_IncludeByFieldValueAndByState(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	final, draft, none, nullState := f.newAsset("public", nil), f.newAsset("public", nil), f.newAsset("public", nil), f.newUploadedAsset(nil)
	f.setValue(final, stage, "value_text", "Final")
	f.setValue(draft, stage, "value_text", "Draft")
	f.setValue(nullState, stage, "value_text", "Final")
	f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(stage, "Final")})
	f.drain()
	// A NULL-state asset is admitted by a rule with only field criteria.
	want(t, "field include", f.shared(asset, f.creator, final, draft, none, nullState), final, nullState)

	g := newFixture(t)
	published, inDraft, uploaded := g.newAsset("public", nil), g.newAsset("public", nil), g.newUploadedAsset(nil)
	g.setState(published, "published")
	g.rule(g.creator, []openapi.FederationSharePolicyCriterion{stateIn(g.state("published"))})
	g.drain()
	// A NULL state matches no state criterion.
	want(t, "state include", g.shared(asset, g.creator, published, inDraft, uploaded), published)
}

// A state criterion matches an asset of any type that holds the state,
// not only an asset of the state's own type (ADR 0111 section 8,
// amendment of 2026-12-25 for #1813). An include by the asset:1
// published state admits a 3D Object (type 5) in it; an exclude by the
// draft state removes a type 5 draft that the same rule without the
// exclude shares.
func TestRule_StateCriteriaMatchAnyAssetType(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	published, inDraft := f.newAsset("public", nil), f.newAsset("public", nil)
	for _, a := range []uuid.UUID{published, inDraft} {
		f.setType(a, 5)
		f.setValue(a, stage, "value_text", "Final")
	}
	f.setState(published, "published")
	include := f.rule(f.creator, []openapi.FederationSharePolicyCriterion{stateIn(f.state("published"))})
	excluding := f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(stage, "Final")}, stateIn(f.draft))
	plain := f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(stage, "Final")})
	f.drain()
	mine := func(policy uuid.UUID) map[uuid.UUID]bool {
		out := map[uuid.UUID]bool{}
		for _, id := range f.grantedBy(policy, asset) {
			if id == published || id == inDraft {
				out[id] = true
			}
		}
		return out
	}
	want(t, "include by published", mine(include), published)
	want(t, "Final, excluding draft", mine(excluding), published)
	want(t, "Final", mine(plain), published, inDraft)
}

// Two include criteria give the intersection, not the union: on fixtures
// shaped like the coding stack's numbers (pipeline_stage = Final, state
// published), the rule shares exactly the assets in both sets, fewer than
// either set alone.
func TestRule_TwoIncludesIntersect(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	var finals, published, both []uuid.UUID
	for i := 0; i < 5; i++ {
		a := f.newAsset("public", nil)
		isFinal, isPublished := i < 3, i >= 1 // finals 0,1,2; published 1,2,3,4; both 1,2
		if isFinal {
			f.setValue(a, stage, "value_text", "Final")
			finals = append(finals, a)
		} else {
			f.setValue(a, stage, "value_text", "Draft")
		}
		if isPublished {
			f.setState(a, "published")
			published = append(published, a)
		}
		if isFinal && isPublished {
			both = append(both, a)
		}
	}
	all := append(append([]uuid.UUID{}, finals...), published...)
	f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(stage, "Final"), stateIn(f.state("published"))})
	f.drain()
	got := f.shared(asset, f.creator, all...)
	if len(got) >= min(len(finals), len(published)) {
		t.Fatalf("%d shared: not fewer than either set (%d finals, %d published)", len(got), len(finals), len(published))
	}
	want(t, "the intersection", got, both...)
}

// One criterion with two values gives the union of its values: count =
// a + b for disjoint values.
func TestRule_OneCriterionTwoValuesUnion(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	var final, locked, ids []uuid.UUID
	for i := 0; i < 6; i++ {
		a := f.newAsset("public", nil)
		ids = append(ids, a)
		switch {
		case i < 2:
			f.setValue(a, stage, "value_text", "Final")
			final = append(final, a)
		case i < 5:
			f.setValue(a, stage, "value_text", "Locked")
			locked = append(locked, a)
		default:
			f.setValue(a, stage, "value_text", "Draft")
		}
	}
	f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(stage, "Final", "Locked")})
	f.drain()
	got := f.shared(asset, f.creator, ids...)
	if len(got) != len(final)+len(locked) {
		t.Fatalf("%d shared, want %d + %d", len(got), len(final), len(locked))
	}
	want(t, "the union", got, append(append([]uuid.UUID{}, final...), locked...)...)
}

// multi_select: an asset holding the options {x, y} matches a criterion
// {y, z} and not {z}. Editing the include from {z} to {y, z} grants it.
func TestRule_MultiSelectMatchesAnyOption(t *testing.T) {
	f := newFixture(t)
	tags := f.newField("multi_select", nil)
	a := f.newAsset("public", nil)
	f.setValue(a, tags, "value_options", []string{"x", "y"})
	opts := func(v ...string) openapi.FederationSharePolicyCriterion {
		return openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindFieldValue, FieldId: &tags, ValueOptions: &v}
	}
	p := f.rule(f.creator, []openapi.FederationSharePolicyCriterion{opts("z")})
	f.drain()
	want(t, "{z}", f.shared(asset, f.creator, a))
	f.mustEdit(f.creator, p, crit(opts("y", "z")), nil)
	f.drain()
	want(t, "{y, z}", f.shared(asset, f.creator, a), a)
	if n := f.count(`SELECT count(*) FROM federation_share_policy_criteria WHERE policy_id = $1 AND value_column = 'value_options'
		AND value_texts = ARRAY['y', 'z']`, p); n != 1 {
		t.Fatalf("%d stored criteria", n)
	}
}

// Exclude criteria beat the level: on a library policy (by field value)
// and on a team policy (by state). Nothing is excluded as an object.
func TestExclude_BeatsLibraryAndTeam(t *testing.T) {
	f := newFixture(t)
	confidential := f.newField("boolean", nil)
	secret, open := f.newAsset("public", nil), f.newAsset("public", nil)
	f.setValue(secret, confidential, "value_num", 1.0)
	f.library(f.creator, func(b *openapi.FederationSharePolicyCreate) {
		b.Excludes = crit(openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindFieldValue,
			FieldId: &confidential, ValueNums: &[]float64{1}})
	})
	f.drain()
	want(t, "library with an exclude", f.shared(asset, f.creator, secret, open), open)
	if f.exclusions(secret) != 0 {
		t.Fatal("a criterion made an object exclusion")
	}

	g := newFixture(t)
	team := g.newTeam()
	inDraft, published, uploaded := g.newAsset("public", &team), g.newAsset("public", &team), g.newUploadedAsset(&team)
	g.setState(published, "published")
	g.create(g.creator, openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelTeam, TeamId: &team,
		Excludes: crit(stateIn(g.draft))})
	g.drain()
	// A NULL-state asset is not removed by an exclude that names states.
	want(t, "team with an exclude", g.shared(asset, g.creator, inDraft, published, uploaded), published, uploaded)
}

// Two exclude criteria are ORed: either one keeps an asset out.
func TestExclude_TwoExcludesAreOred(t *testing.T) {
	f := newFixture(t)
	team := f.newTeam()
	flag := f.newField("text", nil)
	byField, byState, neither := f.newAsset("public", &team), f.newAsset("public", &team), f.newAsset("public", &team)
	for _, a := range []uuid.UUID{byField, neither} {
		f.setState(a, "published")
	}
	f.setValue(byField, flag, "value_text", "Confidential")
	f.setValue(neither, flag, "value_text", "Open")
	f.create(f.creator, openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelTeam, TeamId: &team,
		Excludes: crit(textIs(flag, "Confidential"), stateIn(f.draft))})
	f.drain()
	want(t, "two excludes", f.shared(asset, f.creator, byField, byState, neither), neither)
}

// Exclusions belong to one policy (ADR 0111 section 1): an exclude added
// to P1 while P2 of the same grantor and peer still covers the asset keeps
// the share, linked to P2 only, with no activity.
func TestExclude_OnOnePolicyWhileAnotherCovers(t *testing.T) {
	f := newFixture(t)
	flag := f.newField("text", nil)
	a := f.newAsset("public", nil)
	f.setValue(a, flag, "value_text", "Final")
	p1 := f.library(f.creator, nil)
	p2 := f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(flag, "Final")})
	f.drain()
	s := f.liveShare(asset, a, f.creator)
	if s == nil {
		t.Fatal("not granted")
	}
	linked := func(p uuid.UUID) int {
		return f.count(`SELECT count(*) FROM federation_share_policy_links WHERE share_id = $1 AND policy_id = $2 AND unlinked_at IS NULL`, s.ID, p)
	}
	if linked(p1) != 1 || linked(p2) != 1 {
		t.Fatalf("links %d %d, want both", linked(p1), linked(p2))
	}
	f.mustEdit(f.creator, p1, nil, crit(textIs(flag, "Final")))
	f.drain()
	after := f.liveShare(asset, a, f.creator)
	if after == nil || after.ID != s.ID {
		t.Fatalf("the share did not stay: %+v", after)
	}
	if linked(p1) != 0 || linked(p2) != 1 {
		t.Fatalf("links %d %d, want P2 only", linked(p1), linked(p2))
	}
	if f.activities("aa:Unshare", a) != 0 || f.exclusions(a) != 0 {
		t.Fatal("the exclude withdrew the share or made an object exclusion")
	}
}

// NULL cases: an asset without the field matches neither an include nor
// an exclude of it; a boolean false (0) is a value, distinct from absent.
func TestRule_AbsentValuesAndBooleanFalse(t *testing.T) {
	f := newFixture(t)
	flag := f.newField("boolean", nil)
	yes, no, absent := f.newAsset("public", nil), f.newAsset("public", nil), f.newAsset("public", nil)
	f.setValue(yes, flag, "value_num", 1.0)
	f.setValue(no, flag, "value_num", 0.0)
	isFalse := openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindFieldValue, FieldId: &flag, ValueNums: &[]float64{0}}
	f.rule(f.creator, []openapi.FederationSharePolicyCriterion{isFalse})
	f.drain()
	want(t, "include false", f.shared(asset, f.creator, yes, no, absent), no)

	g := newFixture(t)
	gflag := g.newField("boolean", nil)
	gyes, gno, gabsent := g.newAsset("public", nil), g.newAsset("public", nil), g.newAsset("public", nil)
	g.setValue(gyes, gflag, "value_num", 1.0)
	g.setValue(gno, gflag, "value_num", 0.0)
	g.library(g.creator, func(b *openapi.FederationSharePolicyCreate) {
		b.Excludes = crit(openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindFieldValue,
			FieldId: &gflag, ValueNums: &[]float64{0}})
	})
	g.drain()
	want(t, "exclude false", g.shared(asset, g.creator, gyes, gno, gabsent), gyes, gabsent)
}

// Leaving the rule: a value change, and a state change, take the asset out
// and the processor withdraws its share (policy_withdrawn) with no
// exclusion; a change back grants it again.
func TestRule_LeavingAndRejoining(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	a := f.newAsset("public", nil)
	f.setValue(a, stage, "value_text", "Final")
	f.setState(a, "published")
	f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(stage, "Final"), stateIn(f.state("published"))})
	f.drain()
	for _, step := range []struct {
		name        string
		leave, back func()
	}{
		{"value", func() { f.setValue(a, stage, "value_text", "Draft") }, func() { f.setValue(a, stage, "value_text", "Final") }},
		{"state", func() { f.setState(a, "pending_review") }, func() { f.setState(a, "published") }},
		{"cleared value", func() { f.exec(`DELETE FROM asset_field_value WHERE asset_id = $1 AND field_id = $2`, a, stage) },
			func() { f.setValue(a, stage, "value_text", "Final") }},
	} {
		s := f.liveShare(asset, a, f.creator)
		if s == nil {
			t.Fatalf("%s: not shared before the change", step.name)
		}
		step.leave()
		f.drain()
		if f.liveShare(asset, a, f.creator) != nil {
			t.Fatalf("%s: still shared after leaving the rule", step.name)
		}
		if r := f.revokedReason(s.ID); r != "policy_withdrawn" {
			t.Fatalf("%s: reason %q", step.name, r)
		}
		if f.exclusions(a) != 0 {
			t.Fatalf("%s: leaving the rule made an exclusion", step.name)
		}
		step.back()
		f.drain()
		if f.liveShare(asset, a, f.creator) == nil {
			t.Fatalf("%s: not granted again after the change back", step.name)
		}
	}
	if n := f.activities("aa:Unshare", a); n != 3 {
		t.Fatalf("%d aa:Unshare, want 3", n)
	}
}

// The value producer: with no live criterion naming a field, a value write
// on it queues no work row, even with a live policy; with one, it queues
// the asset; a revoked policy's criterion no longer counts.
func TestLedger_ValueProducer(t *testing.T) {
	f := newFixture(t)
	named, other := f.newField("text", nil), f.newField("text", nil)
	a := f.newAsset("public", nil)
	f.library(f.creator, nil)
	f.drain()
	work := func() int {
		return f.count(`SELECT count(*) FROM federation_policy_work WHERE kind = 'asset' AND asset_id = $1`, a)
	}
	f.setValue(a, named, "value_text", "Final")
	if n := work(); n != 0 {
		t.Fatalf("a value write on a field no criterion names queued %d rows", n)
	}
	p := f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(named, "Final")})
	f.drain()
	f.setValue(a, named, "value_text", "Locked")
	if n := work(); n != 1 {
		t.Fatalf("a value write on a named field queued %d rows, want 1", n)
	}
	f.setValue(a, other, "value_text", "Final")
	if n := work(); n != 1 {
		t.Fatalf("a value write on another field queued work (%d rows)", n)
	}
	f.drain()
	f.revokePolicy(f.creator, p)
	f.drain()
	f.setValue(a, named, "value_text", "Final")
	if n := work(); n != 0 {
		t.Fatalf("a revoked policy's criterion still queues work (%d rows)", n)
	}
}

// A criterion added in the same window as a value write is not lost, in
// either order (00149's lock pattern): the write commits first and the
// criterion's pass sees it, or the criterion commits first and the write's
// check queues the asset. Here the criterion is an exclude on a library
// policy, so the asset written into it must end withdrawn.
func TestLedger_CriterionAndValueWriteRace(t *testing.T) {
	ctx := context.Background()
	for _, valueFirst := range []bool{true, false} {
		f := newFixture(t)
		field := f.newField("text", nil)
		a := f.newAsset("public", nil)
		f.setValue(a, field, "value_text", "Draft")
		p := f.library(f.creator, nil)
		f.drain()
		if f.liveShare(asset, a, f.creator) == nil {
			t.Fatal("not granted")
		}

		value, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		criterion, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		writeValue := func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE asset_field_value SET value_text = 'Final' WHERE asset_id = $1 AND field_id = $2`, a, field)
			return err
		}
		addCriterion := func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO federation_share_policy_criteria (policy_id, mode, kind, position, field_id, value_column, value_texts)
				VALUES ($1, 'exclude', 'field_value', 0, $2, 'value_text', ARRAY['Final'])`, p, field)
			return err
		}
		first, second := writeValue, addCriterion
		firstTx, secondTx := value, criterion
		if !valueFirst {
			first, second, firstTx, secondTx = addCriterion, writeValue, criterion, value
		}
		if err := first(firstTx); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			if err := second(secondTx); err != nil {
				done <- err
				return
			}
			done <- secondTx.Commit(ctx)
		}()
		// The second waits on the first's advisory lock.
		deadline := time.Now().Add(10 * time.Second)
		for f.count(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND classid = 17910`) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("valueFirst=%v: the second transaction did not wait on the field lock", valueFirst)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := firstTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !valueFirst {
			// The write's check ran after the criterion committed: it
			// queued the asset itself.
			if n := f.count(`SELECT count(*) FROM federation_policy_work WHERE kind = 'asset' AND asset_id = $1`, a); n != 1 {
				t.Fatalf("the value write after the criterion queued %d rows, want 1", n)
			}
		}
		f.drain()
		if f.liveShare(asset, a, f.creator) != nil {
			t.Fatalf("valueFirst=%v: the asset whose value was written in the criterion's window is still shared", valueFirst)
		}
	}
}

// Validation (ADR 0111 section 8): each refusal is a 400 and writes
// nothing; an archived field is accepted.
func TestRule_Validation(t *testing.T) {
	f := newFixture(t)
	text := f.newField("text", nil)
	gated := f.newField("text", ptr("federation.read"))
	number := f.newField("number", nil)
	boolean := f.newField("boolean", nil)
	collection := f.newField("text", nil)
	f.exec(`UPDATE field_definition SET subject_kind = 'collection' WHERE id = $1`, collection)
	var mirrored uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM field_definition WHERE mirrors_column = 'title' LIMIT 1`).Scan(&mirrored); err != nil {
		t.Fatalf("a mirrored field: %v", err)
	}
	var postState uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM workflow_states WHERE domain = 'post' LIMIT 1`).Scan(&postState); err != nil {
		t.Fatal(err)
	}
	nums := func(field uuid.UUID, v ...float64) openapi.FederationSharePolicyCriterion {
		return openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindFieldValue, FieldId: &field, ValueNums: &v}
	}
	rule := func(inc ...openapi.FederationSharePolicyCriterion) openapi.FederationSharePolicyCreate {
		return openapi.FederationSharePolicyCreate{PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelRule, Includes: &inc}
	}
	cases := map[string]openapi.FederationSharePolicyCreate{
		"a field that does not exist":        rule(textIs(uuid.New(), "x")),
		"a state that does not exist":        rule(stateIn(uuid.New())),
		"a post workflow state":              rule(stateIn(postState)),
		"a mirrored field":                   rule(textIs(mirrored, "x")),
		"a collection field":                 rule(textIs(collection, "x")),
		"a field the creator cannot read":    rule(textIs(gated, "x")),
		"an include of a terminal state":     rule(stateIn(f.terminal)),
		"a rule with no include":             {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelRule},
		"an include on a library policy":     {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelLibrary, Includes: crit(textIs(text, "x"))},
		"a number value for a text field":    rule(nums(text, 1)),
		"a text value for a number field":    rule(textIs(number, "1")),
		"a boolean that is not 0 or 1":       rule(nums(boolean, 2)),
		"a field criterion with no values":   rule(textIs(text)),
		"a state criterion with a field":     rule(openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindWorkflowState, FieldId: &text, StateIds: &[]uuid.UUID{f.draft}}),
		"an exclude naming a missing field":  {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelLibrary, Excludes: crit(textIs(uuid.New(), "x"))},
		"an unknown criterion kind":          rule(openapi.FederationSharePolicyCriterion{Kind: "asset_status"}),
		"a value_options for a text field":   rule(openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindFieldValue, FieldId: &text, ValueOptions: &[]string{"x"}}),
		"two members for one field criteria": rule(openapi.FederationSharePolicyCriterion{Kind: openapi.FederationSharePolicyCriterionKindFieldValue, FieldId: &number, ValueNums: &[]float64{1}, ValueTexts: &[]string{"1"}}),
	}
	before := f.count(`SELECT count(*) FROM federation_share_policies WHERE peer_id = $1`, f.peer)
	for name, body := range cases {
		resp, err := f.admin.CreateFederationSharePolicy(f.as(f.creator), openapi.CreateFederationSharePolicyRequestObject{Body: &body})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, ok := resp.(openapi.CreateFederationSharePolicy400JSONResponse); !ok {
			t.Errorf("%s: %T, want 400", name, resp)
		}
		pr, err := f.admin.PreviewFederationSharePolicy(f.as(f.creator), openapi.PreviewFederationSharePolicyRequestObject{Body: &body})
		if err != nil {
			t.Fatalf("%s: preview: %v", name, err)
		}
		if _, ok := pr.(openapi.PreviewFederationSharePolicy400JSONResponse); !ok {
			t.Errorf("%s: preview %T, want 400", name, pr)
		}
	}
	if n := f.count(`SELECT count(*) FROM federation_share_policies WHERE peer_id = $1`, f.peer); n != before {
		t.Fatalf("refusals wrote %d policies", n-before)
	}

	// The creator holding the field's read capability is accepted, and an
	// edit by another administrator is checked against the creator.
	f.grant(f.creator, "federation.read", nil)
	p := f.create(f.creator, rule(textIs(gated, "x")))
	other := f.newUser("other")
	f.grant(other, "federation.policies.admin", nil)
	f.exec(`DELETE FROM user_capability_grants WHERE user_ref = $1 AND capability_code = 'federation.read'`, f.creator)
	if _, ok := f.editCriteria(other, p, crit(textIs(gated, "y")), nil).(openapi.UpdateFederationSharePolicy400JSONResponse); !ok {
		t.Fatal("an edit naming a field the creator can no longer read was accepted")
	}
	if _, ok := f.editCriteria(f.creator, p, crit(), nil).(openapi.UpdateFederationSharePolicy400JSONResponse); !ok {
		t.Fatal("an edit leaving a rule with no include was accepted")
	}
	// An archived field exists for a criterion.
	f.exec(`UPDATE field_definition SET status = 'archived' WHERE id = $1`, text)
	f.create(f.creator, rule(textIs(text, "x")))
}

// Suspension (ADR 0111 sections 8 and 12): deleting a field a criterion
// names, as the seed reset can, suspends the policy until it is edited;
// its shares are withdrawn and nothing is excluded. Editing the criteria
// resumes it.
func TestRule_DeletedReferenceSuspends(t *testing.T) {
	f := newFixture(t)
	stage, flag := f.newField("text", nil), f.newField("text", nil)
	a := f.newAsset("public", nil)
	f.setValue(a, stage, "value_text", "Final")
	f.setValue(a, flag, "value_text", "Final")
	p := f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(stage, "Final")})
	f.drain()
	s := f.liveShare(asset, a, f.creator)
	if s == nil {
		t.Fatal("not granted")
	}
	f.exec(`DELETE FROM field_definition WHERE id = $1`, stage)
	f.drain()
	if f.liveShare(asset, a, f.creator) != nil {
		t.Fatal("still shared after its criterion's field was deleted")
	}
	if r := f.revokedReason(s.ID); r != "policy_withdrawn" || f.exclusions(a) != 0 {
		t.Fatalf("reason %q, %d exclusions", r, f.exclusions(a))
	}
	st := f.policyState(p)
	if st.State != openapi.FederationSharePolicyStateSuspended || st.SuspendedReason == nil ||
		*st.SuspendedReason != openapi.FederationSharePolicySuspendedReasonCriterionReferenceMissing {
		t.Fatalf("state %+v", st)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.policy.suspended' AND metadata->>'policy_id' = $1
		AND metadata->>'condition' = 'criterion_reference_missing'`, p.String()); n != 1 {
		t.Fatalf("%d suspended audit rows", n)
	}
	f.mustEdit(f.creator, p, crit(textIs(flag, "Final")), nil)
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil {
		t.Fatal("not granted again after the criteria were edited")
	}
	if st := f.policyState(p); st.State != openapi.FederationSharePolicyStateActive {
		t.Fatalf("state %+v after the edit", st)
	}
}

// Audit (ADR 0111 section 15): criteria go in federation.policy.created
// and .updated, before and after, as field and state ids only, never a
// criterion value.
func TestRule_AuditCarriesIdsOnly(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	p := f.rule(f.creator, []openapi.FederationSharePolicyCriterion{textIs(stage, "Sekrit-Value-1")}, stateIn(f.draft))
	f.mustEdit(f.creator, p, crit(textIs(stage, "Sekrit-Value-2")), crit())
	var created, updated string
	if err := f.pool.QueryRow(context.Background(), `SELECT metadata::text FROM audit_events WHERE event_type = 'federation.policy.created'
		AND metadata->>'policy_id' = $1`, p.String()).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(context.Background(), `SELECT metadata::text FROM audit_events WHERE event_type = 'federation.policy.updated'
		AND metadata->>'policy_id' = $1`, p.String()).Scan(&updated); err != nil {
		t.Fatal(err)
	}
	for name, md := range map[string]string{"created": created, "updated": updated} {
		if strings.Contains(md, "Sekrit") {
			t.Fatalf("%s audit carries a criterion value: %s", name, md)
		}
		if !strings.Contains(md, stage.String()) {
			t.Fatalf("%s audit does not name the field: %s", name, md)
		}
	}
	if !strings.Contains(created, f.draft.String()) {
		t.Fatalf("created audit does not name the state: %s", created)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.policy.updated' AND metadata->>'policy_id' = $1
		AND metadata->'changes' ? 'includes' AND metadata->'changes' ? 'excludes'
		AND jsonb_array_length(metadata->'changes'->'excludes'->'before') = 1
		AND jsonb_array_length(metadata->'changes'->'excludes'->'after') = 0`, p.String()); n != 1 {
		t.Fatalf("the update audit does not carry the criteria before and after: %s", updated)
	}
}

// The fold (ADR 0111 sections 2 and 16): the creator's authority is
// auth's resolution, so a capability held only through a parent role
// counts, and an inactive creator does not.
func TestRule_CreatorAuthorityIsAuthsResolution(t *testing.T) {
	f := newFixture(t)
	viaRole := f.newUser("viarole")
	var parent, child uuid.UUID
	suffix := randHex(t, 4)
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO roles (name, description) VALUES ($1, '') RETURNING id`, "pol-parent-"+suffix).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO roles (name, description, parent_id) VALUES ($1, '', $2) RETURNING id`, "pol-child-"+suffix, parent).Scan(&child); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM user_roles WHERE role_id = ANY($1::uuid[])`, []uuid.UUID{parent, child})
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM role_capabilities WHERE role_id = ANY($1::uuid[])`, []uuid.UUID{parent, child})
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM roles WHERE id = $1`, child)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM roles WHERE id = $1`, parent)
	})
	f.exec(`INSERT INTO role_capabilities (role_id, capability_code) VALUES ($1, $2)`, parent, "federation.policies.admin")
	f.exec(`INSERT INTO user_roles (user_ref, role_id) VALUES ($1, $2)`, viaRole, child)
	a := f.newAsset("public", nil)
	stage := f.newField("text", nil)
	f.setValue(a, stage, "value_text", "Final")
	p := f.rule(viaRole, []openapi.FederationSharePolicyCriterion{textIs(stage, "Final")})
	f.drain()
	if st := f.policyState(p); st.State != openapi.FederationSharePolicyStateActive {
		t.Fatalf("a creator holding the capability through a parent role: %+v", st)
	}
	if f.liveShare(asset, a, viaRole) == nil {
		t.Fatal("not granted")
	}
	f.exec(`UPDATE "user" SET approved = 2 WHERE ref = $1`, viaRole)
	if _, err := f.proc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.drain()
	if st := f.policyState(p); st.SuspendedReason == nil || *st.SuspendedReason != openapi.FederationSharePolicySuspendedReasonCreatorLacksAuthority {
		t.Fatalf("a disabled creator: %+v", st)
	}
	if f.liveShare(asset, a, viaRole) != nil {
		t.Fatal("a disabled creator's share was kept")
	}
}
