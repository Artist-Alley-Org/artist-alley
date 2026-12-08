// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package jobs_test

// #1594: the external batch claim never hands out a format
// identification job, whatever the scope (nil, empty or naming it), and
// still claims ordinary jobs; the local claim still takes it.

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
)

func TestClaimBatch_NeverHandsOutFormatIdentification(t *testing.T) {
	pool := openTestPool(t)
	t.Cleanup(pool.Close) // registered first, so it runs after the row cleanup
	ctx := context.Background()
	svc := jobs.NewService(pool, nil, jobs.NewRegistry())
	const ordinary = "idemp_test_fi_claim"
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM jobs WHERE id IN (SELECT id FROM jobs WHERE type = $1 OR idempotency_key LIKE 'fi-claim-test:%')`, ordinary)
	}
	clean()
	t.Cleanup(clean)

	// Both rows sort before anything else in the queue: the format
	// identification job first, so an unfiltered claim of one row
	// would take it.
	insert := func(typ string, priority int, key string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO jobs (type, payload, priority, idempotency_key, enqueued_at)
			VALUES ($1, '{}'::jsonb, $2, $3, '2000-01-01T00:00:00Z') RETURNING id`, typ, priority, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for _, scope := range [][]jobs.JobType{nil, {}, {jobs.TypeFormatIdentify}, {jobs.TypeFormatIdentify, ordinary}} {
		clean()
		fi := insert(string(jobs.TypeFormatIdentify), -1000, "fi-claim-test:fi")
		ord := insert(ordinary, -999, "fi-claim-test:ordinary")
		claims, err := svc.ClaimBatch(ctx, "fi-claim-test", scope, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range claims {
			if c.Type == jobs.TypeFormatIdentify || c.ID == fi {
				t.Fatalf("scope %v: the external claim handed out the format identification job", scope)
			}
		}
		named := len(scope) == 1 // only the format identification type
		if named && len(claims) != 0 {
			t.Fatalf("scope %v: claimed %+v", scope, claims)
		}
		if !named && (len(claims) != 1 || claims[0].ID != ord) {
			t.Fatalf("scope %v: claimed %+v, want the ordinary job", scope, claims)
		}
		var status string
		if err := pool.QueryRow(ctx, `SELECT status FROM jobs WHERE id = $1`, fi).Scan(&status); err != nil || status != "pending" {
			t.Fatalf("scope %v: format identification job %q (%v), want pending", scope, status, err)
		}
	}

	// The local claim, scoped to the type, still takes it.
	clean()
	fi := insert(string(jobs.TypeFormatIdentify), -1000, "fi-claim-test:fi-local")
	c, err := svc.ClaimNext(ctx, "fi-claim-test-local", []jobs.JobType{jobs.TypeFormatIdentify})
	if err != nil || c == nil || c.ID != fi {
		t.Fatalf("local claim %+v %v, want the format identification job", c, err)
	}
}
