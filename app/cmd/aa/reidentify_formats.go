// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/config"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/db"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// runReidentifyFormats is `aa reidentify-formats` (#1594): the operator
// path that asks for format identifications the database did not ask for
// itself: originals that were already stored and verified before
// migration 00107, and every eligible original again after the
// identification tool or its signatures change (a new fingerprint).
//
// Dry run by default: it counts the eligible candidates and changes
// nothing. With -apply it requests one identification per candidate
// through migration 00107's enqueue. Requests only: the server's format
// identification worker does the work later, at its own pace.
func runReidentifyFormats(args []string) error {
	return reidentifyFormats(args, os.Stdout)
}

const reidentifyFormatsHelp = `usage: aa reidentify-formats [-apply] [-batch N] [-limit N]

Requests format identification of stored originals.

An eligible candidate is a stored object whose original is verified (its
digest is its address and its verified size is the object's size), that a
local asset has as a version's original, and that has no identification
result under the current fingerprint. Objects only received from a peer,
derived variants, and unverified or missing originals are never
candidates; neither is an object that already has a result under the
current fingerprint, including a failed one. A result under an earlier
fingerprint does not count: after a tool or signature update every
eligible original is a candidate again, and its earlier history is kept.

A request asks the server to identify one candidate. With -apply this
command makes one request per candidate (a request for an object that
already has one queued joins it) and then exits: the server's format
identification worker runs the jobs asynchronously, reads the bytes and
records the results. A request is not a result.

Current fingerprint: %s
  (%s %s, signature file sha256 %s)

The fingerprint is the one built into this binary. After a tool or
signature update, run the aa from the same release as the server whose
worker will run the jobs, once that server is deployed.

The dry run (the default) only counts candidates: it requests nothing,
reads no stored bytes and changes no verification state. Stop it or
-apply at any time; running again resumes safely.

Flags:
`

// reidentifyFormats runs the command with its report written to out.
func reidentifyFormats(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("reidentify-formats", flag.ContinueOnError)
	fs.SetOutput(out)
	apply := fs.Bool("apply", false, "request identification of every candidate. Omit for a dry run that only counts")
	batch := fs.Int("batch", 200, fmt.Sprintf("candidates per page (1 to %d)", storage.MaxReidentifyBatch))
	limit := fs.Int("limit", 0, "stop after this many candidates (0 = all)")
	fs.Usage = func() {
		fmt.Fprintf(out, reidentifyFormatsHelp, formatid.ExpectedFingerprint, formatid.Tool, formatid.ToolVersion, formatid.ArtifactSHA256)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (flags are -apply, -batch and -limit)", fs.Arg(0))
	}
	opts := storage.ReidentifyOptions{Apply: *apply, Batch: *batch, Limit: *limit}
	if err := opts.Validate(); err != nil {
		return err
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

	rep, err := storage.ReidentifyFormats(ctx, pool, opts)
	printReidentifyReport(out, rep, err != nil)
	return err
}

func printReidentifyReport(out io.Writer, rep storage.ReidentifyReport, stopped bool) {
	scope := "all candidates"
	switch {
	case stopped:
		scope = "stopped early by the error below"
	case !rep.Complete:
		scope = "stopped at -limit"
	}
	if !rep.Apply {
		fmt.Fprintf(out, "dry run: %d candidate(s) eligible for format identification under %s (%s); nothing requested\n",
			rep.Candidates, rep.Fingerprint, scope)
		if rep.Candidates > 0 && !stopped {
			fmt.Fprintln(out, "rerun with -apply to request their identification")
		}
		return
	}
	fmt.Fprintf(out, "requested format identification of %d object(s) under %s: %d candidate(s) examined, %d no longer eligible (%s)\n",
		rep.Requested, rep.Fingerprint, rep.Candidates, rep.NoLongerEligible, scope)
	if rep.Requested > 0 {
		fmt.Fprintln(out, "requests only: the server's format identification worker runs them asynchronously")
	}
}
