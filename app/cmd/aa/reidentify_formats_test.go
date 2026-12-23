// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package main

// #1594 `aa reidentify-formats`, through the real command function
// (flag parsing, config.Load, db.Open, the storage walk and the 00107
// enqueue) against a database the test creates and migrates for itself,
// so its counts are exact. Jobs are then delivered by the real jobs
// worker and storage handler over a filesystem backend.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/config"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/db"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage/fs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

// Bad flags are refused before configuration or the database is touched:
// with no database password, a command that got as far as config.Load
// would fail with that error instead.
func TestReidentifyFormats_RefusesBadFlagsBeforeTouchingTheDatabase(t *testing.T) {
	t.Setenv("AA_DB_PASSWORD", "")
	for _, args := range [][]string{
		{"-batch", "0"},
		{"-batch", strconv.Itoa(storage.MaxReidentifyBatch + 1)},
		{"-batch", "-3"},
		{"-limit", "-1"},
		{"-batch", "x"},
		{"apply"},
		{"-apply", "extra"},
		{"-force"},
		{"-fingerprint", "formatid-v1:" + strings.Repeat("0", 64)},
	} {
		var out bytes.Buffer
		err := reidentifyFormats(args, &out)
		if err == nil || strings.Contains(err.Error(), "AA_DB_PASSWORD") {
			t.Fatalf("%v: %v, want a flag error", args, err)
		}
	}
	// Both flag spellings parse; they then reach config.Load.
	for _, args := range [][]string{{"-apply", "-batch", "5", "-limit", "1"}, {"--apply", "--batch=5", "--limit=1"}} {
		if err := reidentifyFormats(args, io.Discard); err == nil || !strings.Contains(err.Error(), "AA_DB_PASSWORD") {
			t.Fatalf("%v: %v, want to get as far as config.Load", args, err)
		}
	}
}

func TestReidentifyFormats_HelpExplainsCandidatesRequestsAndTheFingerprint(t *testing.T) {
	var out bytes.Buffer
	if err := reidentifyFormats([]string{"-h"}, &out); err != nil {
		t.Fatal(err)
	}
	help := out.String()
	for _, want := range []string{
		"An eligible candidate is", "A request asks the server", "A request is not a result",
		"asynchronously", formatid.ExpectedFingerprint, formatid.Tool + " " + formatid.ToolVersion, formatid.ArtifactSHA256,
		"same release as the server", "-apply", "-batch", "-limit", "The dry run (the default)",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("help lacks %q:\n%s", want, help)
		}
	}
}

// cliFakeIdentifier reads the whole stream and reports a PNG.
type cliFakeIdentifier struct{}

func (cliFakeIdentifier) Identify(_ context.Context, r io.ReadCloser) formatid.Result {
	defer r.Close()
	_, _ = io.Copy(io.Discard, r)
	return formatid.Result{Outcome: formatid.Identified, Reason: formatid.ReasonUniqueByteMatch, PUID: "fmt/11",
		FormatName: "Portable Network Graphics", FormatVersion: "1.0", MIME: "image/png", Basis: "byte match at [[0 16]]"}
}

// freshReidentifyDatabase creates and migrates a database of this test's
// own, points AA_DB_NAME at it for the command, and drops it afterwards.
func freshReidentifyDatabase(t *testing.T) (*pgxpool.Pool, config.Config) {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	tail := make([]byte, 4)
	if _, err := rand.Read(tail); err != nil {
		t.Fatal(err)
	}
	name := testdb.Name(t) + "_reid_" + hex.EncodeToString(tail)
	if !testdb.IsDisposable(name) {
		t.Fatalf("%q is not a disposable name", name)
	}
	admin := openResetAdminPool(t)
	ctx := context.Background()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	port, err := strconv.Atoi(resetAdminEnvOr("AA_DB_PORT", "5432"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DBHost: resetAdminEnvOr("AA_DB_HOST", "postgres"), DBPort: port, DBUser: resetAdminEnvOr("AA_DB_USER", "artist_alley"),
		DBPassword: pwd, DBName: name, DBSSLMode: "disable"}
	if err := db.Migrate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, fmt.Sprintf("host=%s port=%d user=%s dbname=%s sslmode=disable password=%s", cfg.DBHost, port, cfg.DBUser, name, pwd))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Setenv("AA_DB_NAME", name)
	if os.Getenv("AA_SCRAMBLE_KEY") == "" {
		t.Setenv("AA_SCRAMBLE_KEY", "reidentify-formats-test")
	}
	return pool, cfg
}

func TestReidentifyFormats_TheRealCommandRequestsAndTheWorkerIdentifies(t *testing.T) {
	pool, _ := freshReidentifyDatabase(t)
	ctx := context.Background()
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := reidentifyFormats(args, &out); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}
	expect := func(out string, wants ...string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(out, w) {
				t.Fatalf("output lacks %q:\n%s", w, out)
			}
		}
	}

	// Nothing stored: zero candidates, nothing requested.
	expect(run(), "dry run: 0 candidate(s) eligible for format identification under "+formatid.ExpectedFingerprint+" (all candidates); nothing requested")
	expect(run("-apply"), "requested format identification of 0 object(s)", "0 candidate(s) examined, 0 no longer eligible (all candidates)")

	backend, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := storage.NewService(backend, pool)
	svc.TempDir = t.TempDir()
	upload := func(label string) string {
		t.Helper()
		body := make([]byte, 24)
		if _, err := rand.Read(body); err != nil {
			t.Fatal(err)
		}
		res, err := svc.UploadOriginal(ctx, bytes.NewReader(append([]byte(label+": "), body...)), "image/png", storage.PinRef{SubjectType: "user", SubjectID: "1594"})
		if err != nil {
			t.Fatal(err)
		}
		return res.Hash
	}
	asset := func(hash string, remote bool) uuid.UUID {
		t.Helper()
		id := uuid.New()
		var origin any
		if remote {
			origin = uuid.New()
		}
		if _, err := pool.Exec(ctx, `INSERT INTO assets (id, title, asset_type, file_hash, origin_server_id) VALUES ($1, 'reidentify', (SELECT MIN(ref) FROM asset_types), $2, $3)`,
			id, hash, origin); err != nil {
			t.Fatal(err)
		}
		return id
	}
	record := func(hash, fingerprint, reason string) {
		t.Helper()
		if _, err := svc.RecordFormatIdentification(ctx, storage.FormatIdentification{ObjectHash: hash, Tool: formatid.Tool, ToolVersion: formatid.ToolVersion,
			Fingerprint: fingerprint, SignatureSHA256: formatid.ArtifactSHA256, Outcome: formatid.Failed, Reason: reason, ObservedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	shared := upload("shared")
	sharedAssets := []uuid.UUID{asset(shared, false), asset(shared, false)}
	earlierFingerprint := "formatid-v1:" + strings.Repeat("e", 64)
	priorFailed := upload("prior failed")
	priorAsset := asset(priorFailed, false)
	record(priorFailed, earlierFingerprint, formatid.ReasonTooLarge)
	plain := upload("plain")
	plainAsset := asset(plain, false)
	current := upload("current failed")
	currentAsset := asset(current, false)
	record(current, formatid.ExpectedFingerprint, formatid.ReasonTooLarge)
	remote := upload("remote")
	asset(remote, true)
	// Objects stored before 00107 were never asked for: drop what the
	// triggers asked for while the fixtures were built.
	if _, err := pool.Exec(ctx, `DELETE FROM jobs WHERE type = 'storage.format_identify'`); err != nil {
		t.Fatal(err)
	}
	candidates := []string{shared, priorFailed, plain}

	state := func() string {
		var s string
		if err := pool.QueryRow(ctx, `SELECT concat_ws('|',
			(SELECT string_agg(id::text || status || attempts, ',' ORDER BY id) FROM jobs),
			(SELECT count(*) FROM storage_format_identifications),
			(SELECT count(*) FROM asset_preservation_events),
			(SELECT string_agg(object_hash || variant_key || fixity_status || generation || coalesce(fixity_checked_at::text, ''), ',' ORDER BY object_hash, variant_key) FROM storage_variants))`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	openJobs := func() map[string]int {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT payload->>'object_hash' FROM jobs WHERE type = 'storage.format_identify' AND status IN ('pending', 'running')`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]int{}
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				t.Fatal(err)
			}
			out[h]++
		}
		return out
	}

	// Dry runs: exact counts and limits, nothing written.
	was := state()
	expect(run(), "dry run: 3 candidate(s)", "(all candidates); nothing requested", "rerun with -apply")
	expect(run("-batch", "1"), "dry run: 3 candidate(s)", "(all candidates)")
	expect(run("--batch=2", "--limit=2"), "dry run: 2 candidate(s)", "(stopped at -limit)")
	if state() != was {
		t.Fatal("a dry run changed the database")
	}

	// A partial apply, then a full one: the first object's request
	// joins its queued job.
	expect(run("-apply", "-batch", "1", "-limit", "1"), "requested format identification of 1 object(s)", "1 candidate(s) examined, 0 no longer eligible (stopped at -limit)",
		"requests only: the server's format identification worker runs them asynchronously")
	if j := openJobs(); len(j) != 1 {
		t.Fatalf("open jobs %v after a limit of 1", j)
	}
	expect(run("-apply", "-batch", "2"), "requested format identification of 3 object(s)", "3 candidate(s) examined, 0 no longer eligible (all candidates)")
	j := openJobs()
	if len(j) != len(candidates) {
		t.Fatalf("open jobs %v", j)
	}
	for _, h := range candidates {
		if j[h] != 1 {
			t.Fatalf("open jobs %v: want one for each candidate", j)
		}
	}

	// The server's side: the real worker and handler run the jobs.
	reg := jobs.NewRegistry()
	reg.Register(storage.NewFormatIdentifyHandler(svc, cliFakeIdentifier{}, 1<<20, nil))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := &jobs.Worker{Service: jobs.NewService(pool, logger, reg), Logger: logger, ID: "reidentify-test-worker",
		Types: []jobs.JobType{jobs.TypeFormatIdentify}, PollInterval: 10 * time.Millisecond}
	wctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { defer close(stopped); w.Run(wctx) }()
	deadline := time.Now().Add(30 * time.Second)
	for len(openJobs()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("jobs still open: %v", openJobs())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-stopped

	history := func(hash string) map[string]string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT fingerprint, outcome FROM storage_format_identifications WHERE object_hash = $1`, hash)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var fp, outcome string
			if err := rows.Scan(&fp, &outcome); err != nil {
				t.Fatal(err)
			}
			if _, dup := out[fp]; dup {
				t.Fatalf("%s: two results under %s", hash, fp)
			}
			out[fp] = outcome
		}
		return out
	}
	events := func(a uuid.UUID) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM asset_preservation_events WHERE asset_id = $1 AND event_type = 'format-identification'`, a).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, h := range []string{shared, plain} {
		if got := history(h); len(got) != 1 || got[formatid.ExpectedFingerprint] != formatid.Identified {
			t.Fatalf("%s history %v", h, got)
		}
	}
	if got := history(priorFailed); len(got) != 2 || got[earlierFingerprint] != formatid.Failed || got[formatid.ExpectedFingerprint] != formatid.Identified {
		t.Fatalf("the earlier failed fingerprint's object: history %v, want the earlier result kept and a current one", got)
	}
	if got := history(current); len(got) != 1 || got[formatid.ExpectedFingerprint] != formatid.Failed {
		t.Fatalf("the current failed result: history %v, want it alone and unchanged", got)
	}
	if got := history(remote); len(got) != 0 {
		t.Fatalf("remote object identified: %v", got)
	}
	for _, a := range append(sharedAssets, priorAsset, plainAsset) {
		if n := events(a); n != 1 {
			t.Fatalf("asset %s: %d events, want 1", a, n)
		}
	}
	if n := events(currentAsset); n != 0 {
		t.Fatalf("the failed object's asset has %d events", n)
	}

	// Nothing is left to ask for, and asking again changes nothing.
	was = state()
	expect(run(), "dry run: 0 candidate(s)")
	expect(run("-apply"), "requested format identification of 0 object(s)", "0 candidate(s) examined")
	if state() != was {
		t.Fatal("a run with no candidates changed the database")
	}
}
