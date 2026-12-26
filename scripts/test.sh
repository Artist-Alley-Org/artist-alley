#!/usr/bin/env bash
# scripts/test.sh
#
# Run artist-alley's Go integration tests against the live
# docker-compose stack. Postgres must be up (docker compose up -d).
#
# Usage:
#   ./scripts/test.sh             # Go tests
#   ./scripts/test.sh --with-s3   # also bring up MinIO + run S3-backend tests
#
# (The legacy `--php` flag is gone — the PHP-side test harness was
# removed when the strangler-fig migration was abandoned. The upstream
# fork base is reference-only and there is no PHP code path in the
# runtime.)

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if [ ! -f .env ]; then
    echo "ERROR: .env not found. Run ./scripts/bootstrap.sh first." >&2
    exit 2
fi
# shellcheck disable=SC2046
export $(grep -E '^(POSTGRES_DB|POSTGRES_USER|POSTGRES_PASSWORD|POSTGRES_HOST_PORT)=' .env | xargs)

# Inside the docker network, postgres is reachable on its service name
# at its native port.
export AA_DB_HOST=postgres
export AA_DB_PORT=5432
export AA_DB_USER="${POSTGRES_USER:-artist_alley}"
export AA_DB_PASSWORD="${POSTGRES_PASSWORD:-}"

# ── Test-database isolation (#291) ────────────────────────────────
# The Go suite TRUNCATEs / DELETEs shared tables (users, user_roles,
# jobs, goose_db_version). Pointed at the live dev database this has
# repeatedly corrupted dev state — wiped the admin's roles (locking
# login out), poisoned real background jobs, reset goose bookkeeping.
# So the whole suite runs against a dedicated, disposable
# `<dev>_test` database in the SAME postgres container, reset to a
# clean migrated state each run (see "Resetting isolated test
# database" below). Every openPool helper reads AA_DB_NAME, so this
# single override redirects all 43 test files with no per-file edits —
# nothing after this point touches the dev database.
DEV_DB_NAME="${POSTGRES_DB:-artist_alley}"
export AA_DB_NAME="${DEV_DB_NAME}_test"

# ── Per-worktree test databases (#644) ────────────────────────────
# Every `git worktree` shares the primary checkout's gitignored .env,
# so POSTGRES_DB — and therefore `<dev>_test` — is identical in all of
# them. Two agents running this script at once both reset the SAME
# database, and the reset's WITH (FORCE) below terminates the other
# run's live connections mid-suite: the victim sees 40+ failures
# ("terminating connection due to administrator command", `relation
# "user" does not exist`) that look like catastrophic application
# breakage and have nothing to do with its change.
#
# So a *linked* worktree gets its own database, keyed on a short hash
# of its checkout path (stable for the life of the worktree, unlike
# the branch name, which can change mid-run). The primary checkout
# keeps plain `<dev>_test` — the single-checkout case is unchanged,
# and its database persists between runs as before.
#
# Isolation, not serialisation: parallel worktrees exist so agents can
# work in parallel, and a flock around the whole suite would just make
# them queue behind each other for ~10 minutes.
OWN_TEST_DB="no"
if [ "$(git rev-parse --git-dir 2>/dev/null || echo .)" \
     != "$(git rev-parse --git-common-dir 2>/dev/null || echo .)" ]; then
    wt_id="$(printf '%s' "$ROOT" | sha1sum | cut -c1-8)"
    export AA_DB_NAME="${AA_DB_NAME}_${wt_id}"
    # This run owns a disposable database nobody else will ever reuse,
    # so it must also drop it — see the trap below. Per-worktree
    # databases that pile up are their own problem (cf. #622).
    OWN_TEST_DB="yes"
fi

# Postgres truncates identifiers at 63 bytes, and a truncated name is a
# silent collision — exactly the failure mode this block exists to
# prevent. Refuse rather than truncate.
if [ "${#AA_DB_NAME}" -gt 63 ]; then
    echo "ERROR: test database name '${AA_DB_NAME}' exceeds Postgres' 63-byte identifier limit." >&2
    echo "       Shorten POSTGRES_DB in .env." >&2
    exit 2
fi

# The two dedicated databases of the two-instance federation gate
# (internal/federation/twostack, #72): instance A and instance B each run
# on their own, separately migrated database, never on $AA_DB_NAME, so
# nothing the gate creates reaches the rest of the suite and the two
# production servers share no table. The gate FAILS (never skips) when
# either is missing, when they are equal, or when either is $AA_DB_NAME.
export AA_DB_NAME_A="${AA_DB_NAME}_a"
export AA_DB_NAME_B="${AA_DB_NAME}_b"
for gate_db in "$AA_DB_NAME_A" "$AA_DB_NAME_B"; do
    if [ "${#gate_db}" -gt 63 ]; then
        echo "ERROR: test database name '${gate_db}' exceeds Postgres' 63-byte identifier limit." >&2
        echo "       Shorten POSTGRES_DB in .env." >&2
        exit 2
    fi
done

# Whatever name we landed on, claim it for the duration of the run. If
# a second run computes the same name — two invocations in one
# checkout, two clones at different paths, a hand-set POSTGRES_DB — it
# stops here with one clear message instead of quietly force-dropping
# the database out from under the run that got there first.
LOCK_FILE="${TMPDIR:-/tmp}/aa-test-db-${AA_DB_NAME}.lock"
if command -v flock >/dev/null 2>&1; then
    exec 9>"$LOCK_FILE"
    if ! flock -n 9; then
        echo "ERROR: test database '${AA_DB_NAME}' is already in use by another ./scripts/test.sh run." >&2
        echo "       Wait for it to finish, or give this checkout its own database by" >&2
        echo "       setting a distinct POSTGRES_DB in its .env." >&2
        exit 2
    fi
else
    echo "WARNING: flock not found — cannot detect a concurrent run on ${AA_DB_NAME}." >&2
fi

if ! docker compose ps --status running --format json 2>/dev/null | grep -q '"postgres"'; then
    echo "ERROR: postgres container is not running. Start it with 'docker compose up -d'." >&2
    exit 2
fi

# Drop a per-worktree database on the way out, however we exit — a
# throwaway database per checkout is only an improvement if it also
# goes away. Set AA_TEST_KEEP_DB=1 to keep it for a post-mortem.
# The primary checkout's `<dev>_test` is deliberately left alone: it
# is reset at the start of each run, not accumulated.
cleanup_test_db() {
    local rc=$?
    if [ "$OWN_TEST_DB" = "yes" ] && [ "${AA_TEST_KEEP_DB:-0}" != "1" ]; then
        docker compose exec -T postgres psql -U "$AA_DB_USER" -d postgres \
            -c "DROP DATABASE IF EXISTS ${AA_DB_NAME} WITH (FORCE);" \
            -c "DROP DATABASE IF EXISTS ${AA_DB_NAME_A} WITH (FORCE);" \
            -c "DROP DATABASE IF EXISTS ${AA_DB_NAME_B} WITH (FORCE);" >/dev/null 2>&1 || true
    fi
    return $rc
}
trap cleanup_test_db EXIT

with_s3="no"
for arg in "$@"; do
    case "$arg" in
        --with-s3) with_s3="yes"; shift ;;
        # Back-compat: --go is a no-op now (Go is the only target).
        # --php is rejected loudly so a stale invocation surfaces
        # rather than silently doing nothing.
        --go) shift ;;
        --php)
            echo "ERROR: --php flag removed — PHP harness was deleted." >&2
            exit 2
            ;;
    esac
done

step() { printf '\n\033[1;36m==>\033[0m %s\n' "$*"; }

failed=0

step "Go tests (app/...)"

# The dev app container can keep running. It is pinned to the dev
# database ($DEV_DB_NAME); this suite runs entirely against
# $AA_DB_NAME, and LISTEN/NOTIFY channels (migration 00006 —
# federation_outbox / federation_inbox) are per-database, so the live
# dispatcher + delivery worker cannot race the tests. Before #291 the
# suite shared the dev DB and we had to stop `app` to avoid exactly
# that race; the dedicated test DB makes stopping it unnecessary.
#
# AA_E2E_ISOLATED opts the federation latency-contract e2e test
# (TestFederation_EndToEnd_ProductionDefaults_SubSecond) in — the
# dedicated test DB gives it the committed-state isolation it needs.
# It must reach the TEST container (the `-e AA_E2E_ISOLATED` on the go
# test command below): exported here alone it stayed on the host, and the
# test skipped on every run.
export AA_E2E_ISOLATED=1

# When --with-s3, bring MinIO up in the same compose stack and
# expose its credentials to the test container so the s3 backend's
# contract tests run. Otherwise those tests skip cleanly.
s3_env=()
if [ "$with_s3" = "yes" ]; then
    step "Bringing up MinIO (storage-s3 profile)"
    docker compose --profile storage-s3 up -d minio
    # Wait for the MinIO API to answer. ~30s budget.
    for i in $(seq 1 30); do
        if docker compose exec -T minio sh -c 'curl -fs http://localhost:9000/minio/health/live' >/dev/null 2>&1; then
            echo "MinIO ready"
            break
        fi
        sleep 1
    done
    # Pull MinIO creds from .env so the test container uses them.
    # shellcheck disable=SC2046
    export $(grep -E '^MINIO_ROOT_(USER|PASSWORD)=' .env | xargs)
    s3_env=(
        -e AA_S3_TEST_ENDPOINT=http://minio:9000
        -e AA_S3_TEST_BUCKET=artist-alley-test
        -e AA_S3_TEST_ACCESS_KEY="${MINIO_ROOT_USER:-aaminio}"
        -e AA_S3_TEST_SECRET_KEY="${MINIO_ROOT_PASSWORD}"
    )
fi

NET=$(docker inspect -f '{{range $k,$v := .NetworkSettings.Networks}}{{$k}}{{end}}' \
    "$(docker compose ps -q postgres)")

# Reset the isolated test DB to a clean, migrated state. Drop +
# recreate gives every run an identical starting point regardless of
# what the previous run's destructive tests left behind; WITH (FORCE)
# terminates any leftover connections. The baseline migration creates
# the pgvector extension itself, so no separate CREATE EXTENSION step
# is needed. In CI this just creates the test DB alongside the
# app-migrated dev DB — CI's postgres is ephemeral, so it's a safe
# superset that keeps CI green.
step "Resetting isolated test databases ($AA_DB_NAME, $AA_DB_NAME_A, $AA_DB_NAME_B)"
docker compose exec -T postgres psql -v ON_ERROR_STOP=1 -U "$AA_DB_USER" -d postgres \
    -c "DROP DATABASE IF EXISTS ${AA_DB_NAME} WITH (FORCE);" \
    -c "CREATE DATABASE ${AA_DB_NAME};" \
    -c "DROP DATABASE IF EXISTS ${AA_DB_NAME_A} WITH (FORCE);" \
    -c "CREATE DATABASE ${AA_DB_NAME_A};" \
    -c "DROP DATABASE IF EXISTS ${AA_DB_NAME_B} WITH (FORCE);" \
    -c "CREATE DATABASE ${AA_DB_NAME_B};"

# Migrate it with the app's own embedded goose migrations (via the
# aa-migrate helper) so the test schema can never drift from what the
# server applies at boot.
step "Migrating test database ($AA_DB_NAME)"
docker run --rm \
    --network "$NET" \
    -v "${ROOT}/app:/src/app" \
    -w /src/app \
    -e AA_DB_HOST -e AA_DB_PORT -e AA_DB_NAME -e AA_DB_USER -e AA_DB_PASSWORD \
    -e GOFLAGS -e GOMAXPROCS \
    golang:1.26 \
    go run ./cmd/aa-migrate

for gate_db in "$AA_DB_NAME_A" "$AA_DB_NAME_B"; do
    step "Migrating two-instance gate database ($gate_db)"
    docker run --rm \
        --network "$NET" \
        -v "${ROOT}/app:/src/app" \
        -w /src/app \
        -e AA_DB_HOST -e AA_DB_PORT -e AA_DB_NAME="$gate_db" -e AA_DB_USER -e AA_DB_PASSWORD \
        -e GOFLAGS -e GOMAXPROCS \
        golang:1.26 \
        go run ./cmd/aa-migrate
done

# -p 1 serialises package execution: every test binary writes to the
# same artist_alley DB, and parallel packages were racing on shared
# rows (e.g. setup tests wipe system.admin user_roles to assert
# needs_setup=true; a parallel teams/workflow test creating its own
# admin during that window flipped TestCompleteSetup_InputValidation
# to 409 + TestAssetCount_ExcludesSubtitleTracks similarly). Cost of
# serialisation is ~5min added CI duration on self-hosted runner where
# wall-clock is queue time, not minute-budget — cheap. Real fix is
# per-package schema isolation; serialise is the precursor.
#
# -timeout 30m is the single explicit per-package bound (#622). The
# two-instance federation race suite (internal/federation/twostack) is
# the package that sets it: Go's default 10m cannot run all its
# coverage. Measured on GitHub-hosted runners it took 1139s before
# #1597 and 1185-1191s after it, and the dev push of #1666 hit the old
# 20m (1200s) bound and failed. 25m (1500s) restored about 5 minutes
# of headroom without dropping any coverage. #1807 raised it to 30m
# (1800s): green dev runs took 1332-1364s, and a slow hosted runner on
# PR #1803 took 1413s, 87s inside the 25m bound against the 120s minimum
# margin. The lasting fix, a parallel job or a shorter suite, is #1808.
# It is still one bound for
# every package, and it is the ONLY timeout: the tests
# themselves use t.Context() rather than hardcoded context deadlines,
# because an inner N-second cap under -race -p 1 contention is an
# arbitrary second bound that fires on loaded runners and replaces the
# real error ("which query was slow") with `context deadline exceeded`.
#
# seed/profiles is mounted read-only alongside app/ because the seed
# catalogue is an INPUT to the code under test, not a fixture the code
# ships: applyFields reads dataset.field_definitions.json verbatim, so
# a hand-edit that breaks it (a duplicate option slug, a renamed tree
# node) is a defect no amount of testing app/ alone can see. Mounting
# it is what lets TestFieldCatalogue_* check the real file rather than
# a second copy of it that could drift.
#
# web/src/lib/i18n is mounted for exactly the same reason, and #956 is
# what proved it was missing. app/internal/sitetext/catalogue.json is a
# generated copy of the frontend's en.json, and
# TestEmbeddedCatalogueMatchesFrontend exists to catch it going stale —
# its doc says it asserts the invariant from inside the test suite "so
# removing the CI step does not silently remove the guarantee".
#
# It could never do that. It reads ../../../web/src/lib/i18n/en.json,
# which resolves to /src/web/... — a path this container did not have —
# so it took its t.Skipf branch on every run here and in CI, and that
# branch says "the CI drift check still covers this". A backstop whose
# fallback is the thing it backs up is not a backstop. #956 added two
# i18n keys, ./scripts/test.sh went green with a stale catalogue, and
# the Codegen drift check caught it on the PR instead.
#
# ONLY the paths a test actually reads, not all of web/: the mount
# should expose what a test legitimately reads and nothing more.
#
# The THIRD is the shared rich_text emptiness case list (#1389).
# app/internal/richtext.IsEmpty and web/src/lib/fieldDisplay.ts's
# isFieldValueEmpty are two implementations of one rule — whether a
# rich_text value carries anything a reader can see — and they must
# agree, or a required field renders blank while the server considers it
# filled. TestIsEmpty_SharedCaseList reads the case list rather than
# carrying a second copy of it, which is the only shape that catches one
# plane moving without the other. Without the mount it takes the same
# t.Skipf branch #956 caught the catalogue guard taking.
#
# The FOURTH is the shared display-condition case list (#1119).
# app/internal/metadata's parser plus evaluator and
# web/src/lib/displayCondition.ts are two implementations of one grammar
# — the authority is facet.SplitFieldTerm, which the browser cannot call
# — and they must agree, or an operator's condition hides a field on one
# plane and shows it on the other. TestDisplayCondition*_SharedCorpus
# reads the case list rather than carrying a second copy.
#
# ⛔ IT FATALS RATHER THAN SKIPPING WHEN THE MOUNT IS MISSING, which is
# the deliberate difference from the three above and is #956's lesson
# applied: a guard whose fallback is a skip reports green for exactly the
# situation it exists to detect. If this line is ever dropped the suite
# goes RED and says so.
#
# The FIFTH is the normative federation spec (#1524).
# shares.TestShareScopeContract_SpecGoDBOpenAPIAgree reads the aa:Share
# `scope` line of docs/spec/federation/v1.md §7.5.1 and compares it with
# the Go catalogue, the database CHECK and the OpenAPI enums. The spec
# listed `edit` while every other source said `remix` for five months; a
# test that carried its own copy of the ladder could not have noticed.
# Only that one file is mounted, and like the fourth it FATALS rather
# than skipping when the mount is missing.
#
# The second such path is the viewer controller (#1166).
# app/internal/viewkind mirrors its kind resolver — the derivation
# behind the browse card's type badge, which `GET /posts?kind=` filters
# on — and TestKindSetsMatchFrontend reads that file to prove the mirror
# has not drifted. Without the mount it takes the same t.Skipf branch
# #956 caught the catalogue guard taking, and a drifted extension table
# would ship green: the badge would say one thing and the filter select
# another, silently, for whichever extensions moved.
if ! docker run --rm \
    --network "$NET" \
    -v "${ROOT}/app:/src/app" \
    -v "${ROOT}/seed:/src/seed:ro" \
    -v "${ROOT}/web/src/lib/i18n:/src/web/src/lib/i18n:ro" \
    -v "${ROOT}/web/src/lib/components/viewers/controller.ts:/src/web/src/lib/components/viewers/controller.ts:ro" \
    -v "${ROOT}/web/src/lib/fieldEmptiness.cases.json:/src/web/src/lib/fieldEmptiness.cases.json:ro" \
    -v "${ROOT}/web/src/lib/displayCondition.cases.json:/src/web/src/lib/displayCondition.cases.json:ro" \
    -v "${ROOT}/docs/spec/federation/v1.md:/src/docs/spec/federation/v1.md:ro" \
    -w /src/app \
    -e AA_DB_HOST -e AA_DB_PORT -e AA_DB_NAME -e AA_DB_NAME_A -e AA_DB_NAME_B -e AA_DB_USER -e AA_DB_PASSWORD \
    -e AA_E2E_ISOLATED \
    -e GOFLAGS -e GOMAXPROCS \
    "${s3_env[@]}" \
    golang:1.26 \
    go test -race -count=1 -p 1 -timeout 30m ./...; then
    failed=$((failed + 1))
fi

if [ "$failed" -gt 0 ]; then
    echo
    echo "${failed} test step(s) failed"
    exit 1
fi

echo
echo "All tests passed."
