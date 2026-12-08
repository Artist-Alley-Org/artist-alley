// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/config"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/db"
)

// runReconcileAssetVersions is `aa reconcile-asset-versions` (#1596): the
// operator path for the versions migration 00084 backfilled as drafts.
//
// Dry run by default: it counts the backfilled drafts and splits their
// object hashes into those whose original is verified (#1597) and can be
// reconciled now, and those that cannot until `aa backfill-variant-digests
// -apply` has verified the original. Nothing is sealed over unverified
// bytes, so the second group is only reported.
//
// With -apply it requests one asset.version_reconcile job per eligible
// hash (coalesced with any already queued). Enqueue only: the server's
// worker pool does the work, at the type's concurrency cap.
//
// With -asset it handles ONE asset instead (#1639): an operator request
// for a draft whose processing already ended (ready or failed) but that
// no reconcile job will ever seal. It is not part of installation or
// startup, and it never touches preview processing. Dry run by default:
// it prints the asset, its current version and either why the draft is
// eligible or the exact refusal. -apply also needs -version, the current
// version id the operator inspected; the request then retires only
// pending reconcile rows for those bytes that no claim can run and that
// hold the enqueue function's own key, and queues the reconcile through
// the same function the database triggers use
// (assets.TerminalDraftReconcileRequest). The worker seals and announces.
func runReconcileAssetVersions(args []string) error {
	fs := flag.NewFlagSet("reconcile-asset-versions", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "request a reconcile for every eligible hash (or, with -asset, for that asset). Omit for a dry run")
	limit := fs.Int("limit", 0, "request at most this many hashes (0 = all); backfilled drafts only")
	assetFlag := fs.String("asset", "", "operator request for ONE local asset whose processing ended (ready or failed) but whose current draft is unsealed with no reconcile job that can run; not used at startup or by preview processing")
	versionFlag := fs.String("version", "", "with -asset: the asset's current version id, as the dry run printed it; required with -apply")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var assetID, versionID uuid.UUID
	var expected *uuid.UUID
	if *assetFlag != "" {
		var err error
		if assetID, err = uuid.Parse(*assetFlag); err != nil {
			return fmt.Errorf("-asset: %w", err)
		}
		if *limit != 0 {
			return fmt.Errorf("-limit applies to backfilled drafts only, not to -asset")
		}
		if *versionFlag != "" {
			if versionID, err = uuid.Parse(*versionFlag); err != nil {
				return fmt.Errorf("-version: %w", err)
			}
			expected = &versionID
		}
		if *apply && expected == nil {
			return fmt.Errorf("-apply with -asset needs -version, the current version id from a dry run")
		}
	} else if *versionFlag != "" {
		return fmt.Errorf("-version is only used with -asset")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	if *assetFlag != "" {
		return reconcileOneTerminalDraft(ctx, pool, assetID, expected, *apply)
	}

	eligible, ineligible, drafts, err := assets.BackfilledDrafts(ctx, pool)
	if err != nil {
		return err
	}
	fmt.Printf("%d backfilled draft version(s) on %d hash(es): %d with a verified original, %d without (run aa backfill-variant-digests -apply first)\n",
		drafts, len(eligible)+len(ineligible), len(eligible), len(ineligible))
	if !*apply {
		fmt.Println("dry run: rerun with -apply to request their reconciliation")
		return nil
	}
	n := 0
	for _, h := range eligible {
		if *limit > 0 && n >= *limit {
			break
		}
		if err := assets.EnqueueVersionReconcile(ctx, pool, h); err != nil {
			return fmt.Errorf("request reconcile of %s: %w", h, err)
		}
		n++
	}
	fmt.Printf("requested reconciliation of %d hash(es)\n", n)
	return nil
}

// reconcileOneTerminalDraft is the -asset mode: print what
// assets.TerminalDraftReconcileRequest found and, with apply, did.
func reconcileOneTerminalDraft(ctx context.Context, pool *pgxpool.Pool, assetID uuid.UUID, expected *uuid.UUID, apply bool) error {
	res, err := assets.TerminalDraftReconcileRequest(ctx, pool, assetID, expected, apply)
	if err != nil {
		return err
	}
	version := "none"
	if res.VersionID != nil {
		version = res.VersionID.String()
	}
	fmt.Printf("asset %s\ncurrent version %s (number %d, original %s, processing %s)\n",
		assetID, version, res.VersionNumber, res.OriginalHash, res.ProcessingStatus)
	fmt.Printf("outcome: %s: %s\n", res.Outcome, res.Detail)
	switch {
	case res.RequestedJobID != nil:
		fmt.Printf("requested: reconcile job %s; retired %d exhausted row(s)\n", *res.RequestedJobID, res.Retired)
	case res.Outcome == assets.TerminalDraftEligible:
		fmt.Printf("dry run: an apply would retire %d exhausted row(s); rerun with -apply -version %s to request the reconcile\n", res.Retired, version)
	case apply:
		return fmt.Errorf("not requested: %s", res.Outcome)
	}
	return nil
}
