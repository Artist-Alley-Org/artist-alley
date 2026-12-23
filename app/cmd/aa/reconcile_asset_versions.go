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
	"time"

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
//
// With -asset and -preview-retry it handles ONE asset's draft whose preview
// processing never ended (#1639): pending or processing, with its terminal
// preview job missing, failed, cancelled, exhausted or done. Dry run by
// default: it prints the asset, its current version, each step of the
// preview plan with that version's own jobs and their state, and either
// why a retry is eligible or the exact refusal (a live claim, even an
// overdue one, an expired lease the watchdog resolves, or queued or
// scheduled work). -apply also needs -version; it queues the plan's steps
// that have no active work, bound to that version, and records the request
// (assets.PreviewRetryRequest). It never sets the processing status, seals
// or announces; the preview and reconcile workers do that as usual.
func runReconcileAssetVersions(args []string) error {
	fs := flag.NewFlagSet("reconcile-asset-versions", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "request a reconcile for every eligible hash (or, with -asset, for that asset). Omit for a dry run")
	limit := fs.Int("limit", 0, "request at most this many hashes (0 = all); backfilled drafts only")
	assetFlag := fs.String("asset", "", "operator request for ONE local asset whose processing ended (ready or failed) but whose current draft is unsealed with no reconcile job that can run; not used at startup or by preview processing")
	versionFlag := fs.String("version", "", "with -asset: the asset's current version id, as the dry run printed it; required with -apply")
	previewRetry := fs.Bool("preview-retry", false, "with -asset: retry the preview processing of the asset's current draft when it never ended (pending or processing) and no preview job will end it; default mode is unchanged")
	overdue := fs.Duration("overdue", assets.DefaultPreviewOverdue, "with -preview-retry: report a live terminal preview claim older than this as overdue (it is still never retried)")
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
	if *previewRetry && *assetFlag == "" {
		return fmt.Errorf("-preview-retry needs -asset")
	}
	if *overdue <= 0 {
		return fmt.Errorf("-overdue must be positive")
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

	if *assetFlag != "" && *previewRetry {
		return retryOneDraftPreview(ctx, pool, assetID, expected, *apply, *overdue)
	}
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

// retryOneDraftPreview is the -preview-retry mode: print what
// assets.PreviewRetryRequest found and, with apply, did.
func retryOneDraftPreview(ctx context.Context, pool *pgxpool.Pool, assetID uuid.UUID, expected *uuid.UUID, apply bool, overdue time.Duration) error {
	res, err := assets.PreviewRetryRequest(ctx, pool, assetID, expected, apply, overdue, nil)
	if err != nil {
		return err
	}
	version := "none"
	if res.VersionID != nil {
		version = res.VersionID.String()
	}
	fmt.Printf("asset %s\ncurrent version %s (number %d, original %s, extension %s, processing %s)\n",
		assetID, version, res.VersionNumber, res.OriginalHash, res.Extension, res.ProcessingStatus)
	for _, st := range res.Steps {
		role := "step"
		if st.Driver {
			role = "terminal step"
		}
		line := fmt.Sprintf("%s %s: %s", role, st.Type, st.State)
		if st.Overdue {
			line += " (overdue)"
		}
		if len(st.JobIDs) > 0 {
			line += fmt.Sprintf(", this version's jobs %v", st.JobIDs)
		}
		if st.Action != "" {
			line += ", action " + st.Action
		}
		if st.RetiredJobID != nil {
			line += fmt.Sprintf(", retired exhausted retry job %s", *st.RetiredJobID)
		}
		if st.RequestedJobID != nil {
			if st.Absorbed {
				line += fmt.Sprintf(", already requested as job %s", *st.RequestedJobID)
			} else {
				line += fmt.Sprintf(", requested job %s", *st.RequestedJobID)
			}
		}
		fmt.Println(line)
	}
	fmt.Printf("outcome: %s: %s\n", res.Outcome, res.Detail)
	if res.AuditEventID != nil {
		fmt.Printf("recorded: audit event %s\n", *res.AuditEventID)
	}
	switch {
	case res.Requested:
		fmt.Println("requested: the preview worker renders and ends processing; the reconcile worker then seals and announces")
	case res.Outcome == assets.PreviewRetryEligible:
		fmt.Printf("dry run: rerun with -preview-retry -apply -version %s to queue the steps marked queue\n", version)
	case res.Outcome == assets.PreviewRetryAlreadyRequested:
		fmt.Println("nothing new: this version's retry work is already queued")
	case apply:
		return fmt.Errorf("not requested: %s", res.Outcome)
	}
	return nil
}
