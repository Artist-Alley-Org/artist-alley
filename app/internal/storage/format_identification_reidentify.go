// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

// The operator re-identification walk (#1594, `aa reidentify-formats`).
//
// A CANDIDATE is an object eligible for a format identification under the
// current fingerprint (formatid.ExpectedFingerprint): an original row that
// is verified with its own address as digest and the object's size as
// verified size, that a local asset has as a version's original, and that
// has no result under that fingerprint (every stored result is terminal,
// failed ones included). A result under another fingerprint does not
// matter: a new tool or signature version makes the object a candidate
// again, and the earlier history stays as it is.
//
// A REQUEST is one call of migration 00107's
// storage_format_identify_enqueue for a candidate, so the request joins a
// queued job for the object if there is one, follows a running one, and
// is fulfilled by the server's local worker only. It is not an
// identification: the worker re-reads everything and decides what is
// recorded, later.
//
// The walk pages through candidates by object hash (the primary key),
// never reads stored bytes (it has no storage backend) and never changes
// verification state. A dry run reads in read-only transactions and only
// counts. Apply reads each candidate's eligibility again in the request's
// transaction and asks only if it still holds.

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
)

// MaxReidentifyBatch is the largest page a walk reads at once.
const MaxReidentifyBatch = 10000

// ReidentifyOptions bounds one walk.
type ReidentifyOptions struct {
	// Apply requests an identification for each candidate. False: a dry
	// run that only counts.
	Apply bool
	// Batch is the page size, 1..MaxReidentifyBatch.
	Batch int
	// Limit stops the walk after this many candidates; 0 is no limit.
	Limit int
}

// Validate checks the bounds before anything is read.
func (o ReidentifyOptions) Validate() error {
	if o.Batch < 1 || o.Batch > MaxReidentifyBatch {
		return fmt.Errorf("batch must be between 1 and %d, got %d", MaxReidentifyBatch, o.Batch)
	}
	if o.Limit < 0 {
		return fmt.Errorf("limit must be 0 (no limit) or more, got %d", o.Limit)
	}
	return nil
}

// ReidentifyReport is what a walk did, also when it stopped early.
type ReidentifyReport struct {
	Fingerprint string
	Apply       bool
	// Candidates is the number of eligible objects the walk found (a dry
	// run) or went through (apply).
	Candidates int
	// Requested is the number of requests made (apply). A request for an
	// object that already has a queued job joins that job.
	Requested int
	// NoLongerEligible counts candidates that were not eligible any more
	// when their request was about to be made (apply); nothing was asked.
	NoLongerEligible int
	// Complete is true when the walk reached the end of the candidates.
	// False: it stopped at Limit, or on an error.
	Complete bool
}

// ReidentifyFormats walks the candidates under the current fingerprint.
// On an error it returns what it did so far with the error.
func ReidentifyFormats(ctx context.Context, pool *pgxpool.Pool, opts ReidentifyOptions) (ReidentifyReport, error) {
	return reidentifyFormats(ctx, pool, opts, formatid.ExpectedFingerprint)
}

// reidentifyFormats is ReidentifyFormats for a given fingerprint. Only
// tests pass one other than formatid.ExpectedFingerprint, to keep
// fingerprint histories independent.
func reidentifyFormats(ctx context.Context, pool *pgxpool.Pool, opts ReidentifyOptions, fingerprint string) (ReidentifyReport, error) {
	rep := ReidentifyReport{Fingerprint: fingerprint, Apply: opts.Apply}
	if err := opts.Validate(); err != nil {
		return rep, err
	}
	after := ""
	for {
		n := opts.Batch
		if opts.Limit > 0 {
			if left := opts.Limit - rep.Candidates; left < n {
				n = left
			}
			if n <= 0 {
				return rep, nil
			}
		}
		page, err := formatIdentificationCandidates(ctx, pool, after, fingerprint, int32(n))
		if err != nil {
			return rep, err
		}
		for _, hash := range page {
			if opts.Apply {
				asked, err := askForFormatIdentification(ctx, pool, hash, fingerprint)
				if err != nil {
					return rep, fmt.Errorf("storage: request identification of %s: %w", short(hash), err)
				}
				if asked {
					rep.Requested++
				} else {
					rep.NoLongerEligible++
				}
			}
			rep.Candidates++
			after = hash
		}
		if len(page) < n {
			rep.Complete = true
			return rep, nil
		}
	}
}

// formatIdentificationCandidates reads one page in a read-only
// transaction.
func formatIdentificationCandidates(ctx context.Context, pool *pgxpool.Pool, after, fingerprint string, n int32) ([]string, error) {
	var page []string
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		page, err = New(tx).ListFormatIdentificationCandidates(ctx, ListFormatIdentificationCandidatesParams{
			AfterHash: after, Fingerprint: fingerprint, MaxRows: n,
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list format identification candidates: %w", err)
	}
	return page, nil
}

// askForFormatIdentification asks for one object's identification if it
// is still a candidate, in one transaction. asked is false, with nothing
// written, when it is not.
func askForFormatIdentification(ctx context.Context, pool *pgxpool.Pool, hash, fingerprint string) (asked bool, err error) {
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		q := New(tx)
		ok, err := q.IsFormatIdentificationCandidate(ctx, IsFormatIdentificationCandidateParams{ObjectHash: hash, Fingerprint: fingerprint})
		if err != nil || !ok {
			return err
		}
		if err := q.RequestFormatIdentification(ctx, hash); err != nil {
			return err
		}
		asked = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return asked, nil
}
