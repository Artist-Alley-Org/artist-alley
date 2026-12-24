#!/usr/bin/env bash
# scripts/dogfood/run-received-preservation-fields.sh: the received
# preservation and custom-value gate (#1776), in a real browser against a
# disposable stack.
#
# Usage:
#   ./scripts/dogfood/run-received-preservation-fields.sh [--worktree] [-h|--help]
#
# Prerequisites: docker with the compose plugin, git and python3 on PATH,
# and network access to pull the Playwright image the UI suite's lockfile
# pins (mcr.microsoft.com/playwright:v<version>-noble).
#
# Each run is its own Compose project, <prefix>-<random run id>, where the
# prefix is RECEIVED_FIELDS_PROJECT (default aa-received-fields), with its
# own image tag and run label, all in a throwaway directory:
#   1. builds the application image from the COMMITTED HEAD of this
#      checkout (git archive), or with --worktree from its working tree (every
#      tracked and untracked file git does not ignore, as they are now, so a
#      change can be checked before it is committed), with the CI compose
#      files and no published port (the app is app.aa:8080 on the project
#      network), and fixed disposable test credentials with the documented
#      bootstrap admin; operator settings and exported POSTGRES_*, AA_* or
#      COMPOSE_* variables never reach Compose (only the Docker connection
#      settings pass through);
#   2. starts app and postgres, waits for the migrations and /healthz, and
#      loads ui/fixtures/received-preservation-fields.sql into that database
#      only: one synthetic reader account and one received asset from a
#      reserved .invalid peer, with a named view grant to the reader and
#      both preservation sources (the peer's reported claims and this
#      instance's own arrival checks);
#   3. runs ui/tests/received-preservation-fields/preservation-fields.spec.ts
#      from this checkout with ui/playwright.received-preservation-fields.config.ts:
#      phase 1 (an import through the schema exchange page, three mapping
#      approvals from its receipt, the sharing opt-in); then keeps one
#      custom-value snapshot for the record as the receiver keeps one, with
#      the schema digests that receipt recorded (one stack has no peer to
#      send one; the two-instance gates cover the real negotiated send); phase 2 (the reader's
#      values and preservation history, the operator's review, a revoke);
#      then deprecates one mapped local field; phase 3;
#   4. when RECEIVED_FIELDS_ARTIFACTS names a directory, copies Playwright's
#      output of each phase (its screenshots, and a failure's traces) to
#      phase-<n> there, before the next phase's run clears it;
#   5. on any exit (failure and interrupt included) removes only what this
#      run created: first its browser containers (they attach to the project
#      network), then its Compose project (compose down, never -v: the
#      database and the storage are tmpfs, so the project creates no volume
#      at all), its image and the throwaway directory; any residue, a
#      volume included, fails the run.
#
# It never adopts or removes another project's resources, a configured
# database, an owner account or a live peer. Exit status: 0 when all three
# phases pass.
set -euo pipefail

SOURCE=head
case "${1:-}" in
  -h|--help) sed -n '2,52p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  --worktree) SOURCE=worktree ;;
  "") ;;
  *) echo "run-received-preservation-fields: unknown argument ${1}" >&2; exit 2 ;;
esac

# The original stdout, kept for the cleanup report: an interrupt can run the
# EXIT handler inside a redirected command, whose stdout is not the caller's.
exec 3>&1
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
UI_DIR="${ROOT}/scripts/dogfood/ui"
PREFIX="${RECEIVED_FIELDS_PROJECT:-aa-received-fields}"

fail() { echo "run-received-preservation-fields: $*" >&2; exit 1; }
for cmd in docker git python3; do command -v "$cmd" >/dev/null 2>&1 || fail "$cmd is required"; done
case "$PREFIX" in [a-z0-9]*) ;; *) fail "RECEIVED_FIELDS_PROJECT must start with a lowercase letter or digit" ;; esac
case "$PREFIX" in *[!a-z0-9_-]*) fail "RECEIVED_FIELDS_PROJECT may hold only lowercase letters, digits, - and _" ;; esac
[ "${#PREFIX}" -le 40 ] || fail "RECEIVED_FIELDS_PROJECT is longer than 40 characters"

# Every docker and compose call runs with a clean environment: only the
# Docker connection settings pass, so exported Compose inputs cannot change
# the disposable stack.
DOCKER_ENV=("PATH=${PATH}" "HOME=${HOME}")
for v in DOCKER_HOST DOCKER_CONTEXT DOCKER_CONFIG DOCKER_TLS_VERIFY DOCKER_CERT_PATH DOCKER_API_VERSION XDG_RUNTIME_DIR; do
  if [ -n "${!v:-}" ]; then DOCKER_ENV+=("${v}=${!v}"); fi
done
dk() { env -i "${DOCKER_ENV[@]}" docker "$@"; }
dk compose version >/dev/null 2>&1 || fail "the docker compose plugin is required"

RUN_ID="$(python3 -c 'import secrets; print(secrets.token_hex(4))')"
PROJECT="${PREFIX}-${RUN_ID}"
BROWSER_LABEL="com.artist-alley.test.browser=${PROJECT}"
IMAGE="${PROJECT}-app:local"
# Fresh names only: nothing of this run's name may exist already.
[ -z "$(dk ps -aq --filter "label=com.docker.compose.project=${PROJECT}")$(dk ps -aq --filter "label=${BROWSER_LABEL}")" ] || fail "containers of ${PROJECT} already exist"
[ -z "$(dk volume ls -q --filter "label=com.docker.compose.project=${PROJECT}")" ] || fail "volumes of ${PROJECT} already exist"
[ -z "$(dk network ls -q --filter "label=com.docker.compose.project=${PROJECT}")" ] || fail "networks of ${PROJECT} already exist"
[ -z "$(dk image ls -q "${IMAGE}")" ] || fail "image ${IMAGE} already exists"

PW_VERSION="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["packages"]["node_modules/@playwright/test"]["version"])' "${UI_DIR}/package-lock.json")"
PW_IMAGE="mcr.microsoft.com/playwright:v${PW_VERSION}-noble"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/received-preservation-fields.XXXXXX")"
COMPOSE_READY=0
IMAGE_BUILT=0

# The disposable project, named and configured explicitly on every call.
dc() {
  dk compose --project-name "${PROJECT}" --project-directory "${WORK}/app" --env-file "${WORK}/app/.env" \
    -f "${WORK}/app/docker-compose.yml" -f "${WORK}/app/infra/docker/ci/docker-compose.ci.yml" \
    -f "${WORK}/app/infra/docker/ci/docker-compose.resources.yml" -f "${WORK}/override.yml" "$@"
}

cleanup() {
  status=$?
  set +e
  local failed="" left
  # Browser containers first: one still attached to the project network
  # would keep compose down from removing that network.
  for c in $(dk ps -aq --filter "label=${BROWSER_LABEL}"); do
    dk rm -f "$c" >/dev/null 2>&1 || failed="${failed} browser-container"
  done
  if [ "${COMPOSE_READY}" = 1 ]; then
    dc down --remove-orphans >"${WORK}/down.log" 2>&1 || { failed="${failed} compose-down"; tail -5 "${WORK}/down.log" >&2; }
  fi
  if [ "${IMAGE_BUILT}" = 1 ] && [ -n "$(dk image ls -q "${IMAGE}")" ]; then
    dk image rm "${IMAGE}" >/dev/null 2>&1 || failed="${failed} image"
  fi
  rm -rf "${WORK}" || failed="${failed} work-dir"
  left="containers $(dk ps -aq --filter "label=com.docker.compose.project=${PROJECT}" | wc -l)"
  left="${left} browser $(dk ps -aq --filter "label=${BROWSER_LABEL}" | wc -l)"
  left="${left} volumes $(dk volume ls -q --filter "label=com.docker.compose.project=${PROJECT}" | wc -l)"
  left="${left} networks $(dk network ls -q --filter "label=com.docker.compose.project=${PROJECT}" | wc -l)"
  left="${left} image $(dk image ls -q "${IMAGE}" | wc -l)"
  case "${left}" in *[1-9]*) failed="${failed} residue" ;; esac
  [ -e "${WORK}" ] && failed="${failed} work-dir"
  echo "cleanup of ${PROJECT}: ${left}, work dir $([ -e "${WORK}" ] && echo kept || echo removed)" >&3
  if [ -n "${failed}" ]; then
    echo "run-received-preservation-fields: cleanup INCOMPLETE:${failed}" >&2
    # A failed gate keeps its own status; a passing gate fails on residue.
    [ "${status}" = 0 ] && status=1
  fi
  exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

mkdir -p "${WORK}/app" "${WORK}/repo/scripts/dogfood/ui"
if [ "${SOURCE}" = worktree ]; then
  # The working tree as it is now: every tracked file and every untracked
  # file git does not ignore (an ignored .env or build output never enters).
  echo "== build ${PROJECT}: working tree on $(git -C "${ROOT}" rev-parse HEAD)"
  git -C "${ROOT}" --no-optional-locks ls-files -z --cached --others --exclude-standard \
    | (cd "${ROOT}" && tar --null --no-recursion --ignore-failed-read -T - -cf -) | tar -x -C "${WORK}/app"
else
  echo "== build ${PROJECT}: committed HEAD $(git -C "${ROOT}" rev-parse HEAD)"
  git -C "${ROOT}" archive --format=tar HEAD | tar -x -C "${WORK}/app"
fi
# Fixed disposable test settings (the CI literals and the documented
# bootstrap admin), never an operator's.
{
  grep -vE '^(POSTGRES_DB|POSTGRES_USER|POSTGRES_PASSWORD|AA_MASTER_KEY|AA_BOOTSTRAP_DEFAULT_ADMIN)=' "${WORK}/app/.env.example"
  echo "POSTGRES_DB=artist_alley"
  echo "POSTGRES_USER=artist_alley"
  echo "POSTGRES_PASSWORD=received_preservation_fields"
  echo "AA_MASTER_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
  echo "AA_BOOTSTRAP_DEFAULT_ADMIN=1"
} > "${WORK}/app/.env"
cat > "${WORK}/override.yml" <<YML
# Disposable received preservation and custom-value gate: this run's image tag; Compose labels
# its containers with the project. The CI resources file already clears every
# published port.
# The database and the storage live in tmpfs: the project creates no volume,
# so teardown never has to delete one.
services:
  app:
    image: ${IMAGE}
    volumes: !override
      # The app runs as a non-root user: a world-writable, sticky tmpfs.
      - type: tmpfs
        target: /var/lib/aa-storage
        tmpfs:
          mode: 01777
  postgres:
    volumes: !override
      - type: bind
        source: ${WORK}/app/infra/postgres/init.sql
        target: /docker-entrypoint-initdb.d/00-init.sql
        read_only: true
      - type: tmpfs
        target: /var/lib/postgresql/data
YML
COMPOSE_READY=1
IMAGE_BUILT=1
dc build app >"${WORK}/build.log" 2>&1 || { tail -30 "${WORK}/build.log"; fail "image build failed"; }
echo "image $(dk image inspect "${IMAGE}" --format '{{.Id}}')"

echo "== start"
dc up -d --no-build app postgres >/dev/null
psql() { dc exec -T postgres psql -U artist_alley -d artist_alley -v ON_ERROR_STOP=1 -qtA "$@"; }
latest="$(ls "${WORK}"/app/app/internal/db/migrations/*.sql | sed -E 's@.*/0*([0-9]+)_.*@\1@' | sort -n | tail -1)"
for _ in $(seq 1 120); do [ "$(psql -c 'SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version' 2>/dev/null || true)" = "${latest}" ] && break; sleep 2; done
[ "$(psql -c 'SELECT MAX(version_id) FROM goose_db_version')" = "${latest}" ] || fail "migrations did not reach ${latest}"
echo "migrations ${latest}"

tar -C "${UI_DIR}" --exclude=./node_modules --exclude='./.pw-*' -cf - . | tar -x -C "${WORK}/repo/scripts/dogfood/ui"
pw() {
  dk run --rm --label "${BROWSER_LABEL}" --user "$(id -u):$(id -g)" --network "${PROJECT}_default" \
    -v "${WORK}/repo:/repo" -w /repo/scripts/dogfood/ui -e HOME=/tmp -e CI=1 -e STUDIO_A_HOST=http://app.aa:8080 \
    -e AA_DOGFOOD_ADMIN_USER=admin -e AA_DOGFOOD_ADMIN_PASS=ArtistAlleyMogul "$@"
}
health() { pw "${PW_IMAGE}" node -e "fetch('http://app.aa:8080/healthz').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"; }
for _ in $(seq 1 90); do health >/dev/null 2>&1 && break; sleep 2; done
health || { dc logs --no-color --tail 60 app >&2 || true; fail "/healthz did not answer"; }
for _ in $(seq 1 30); do [ "$(psql -c "SELECT count(*) FROM \"user\" WHERE username = 'admin'")" = 1 ] && break; sleep 2; done
echo "healthz ok; bootstrap admin present"

echo "== fixture"
psql -f - < "${WORK}/repo/scripts/dogfood/ui/fixtures/received-preservation-fields.sql"
PEER_URL="https://received-fields.invalid"
ASSET_URI="${PEER_URL}/assets/6c8f3d2b-0e45-4a71-9b32-4d5e6f7a8b91"
REC="$(psql -c "SELECT id FROM federation_received_assets WHERE origin_asset_uri = '${ASSET_URI}' AND state = 'complete'")"
PEER="$(psql -c "SELECT id FROM federation_peers WHERE instance_url = '${PEER_URL}'")"
READER="$(psql -c "SELECT ref FROM \"user\" WHERE username = 'rpf_reader'")"
ENVS=(-e "RECEIVED_FIELDS_REC=${REC}" -e "RECEIVED_FIELDS_PEER=${PEER}" -e "RECEIVED_FIELDS_REF_READER=${READER}")
echo "fixture loaded: 1 synthetic reader and 1 named received asset from ${PEER_URL}"

echo "== playwright ${PW_VERSION}"
pw "${PW_IMAGE}" sh -c 'npm ci --no-audit --no-fund >/dev/null 2>&1' || fail "npm ci failed"
run_phase() {
  local rc=0 out="${WORK}/repo/scripts/dogfood/ui/.pw-results-received-preservation-fields"
  pw "${ENVS[@]}" -e "RECEIVED_FIELDS_PHASE=$1" "${PW_IMAGE}" \
    npx playwright test -c playwright.received-preservation-fields.config.ts || rc=$?
  if [ -n "${RECEIVED_FIELDS_ARTIFACTS:-}" ] && [ -d "${out}" ]; then
    mkdir -p "${RECEIVED_FIELDS_ARTIFACTS}/phase-$1" && cp -r "${out}/." "${RECEIVED_FIELDS_ARTIFACTS}/phase-$1/" || fail "could not keep the phase $1 output"
  fi
  return "${rc}"
}
echo "-- phase 1: import, three mapping approvals from its receipt, the sharing opt-in"
run_phase 1
# The receiver keeps a custom-value snapshot (#1776, spec v1 §19.6): a
# revision bound to the record's version and file set, and its immutable
# fields row. Each claim declares the schema digest this instance's own
# receipt recorded for its code; rpf_count was imported but never approved.
[ "$(psql -c "SELECT count(*) FROM field_schema_import_receipt_item WHERE code LIKE 'rpf\\_%'")" = 4 ] || fail "phase 1 did not record the receipt"
psql -f - <<SQL
BEGIN;
WITH d AS (SELECT code, incoming_field_digest AS digest FROM field_schema_import_receipt_item WHERE code LIKE 'rpf\\_%'),
     member AS (
       SELECT jsonb_build_object('fields', jsonb_agg(jsonb_build_object('code', d.code, 'schema', d.digest, 'type', v.typ, 'value', v.val) ORDER BY d.code)) AS m
         FROM d JOIN (VALUES ('rpf_caption', 'text', to_jsonb('<b>Harbour</b> at dusk'::text)),
                             ('rpf_colour', 'select', to_jsonb('blue'::text)),
                             ('rpf_count', 'number', to_jsonb(0)),
                             ('rpf_flag', 'boolean', to_jsonb(false))) AS v(code, typ, val) ON v.code = d.code),
     rev AS (
       INSERT INTO federation_received_asset_revisions
         (peer_id, origin_asset_uri, activity_uri, activity_type, actor_uri, published, version_uri, file_set_sha256, mature, ai_provenance, record)
       SELECT r.peer_id, r.origin_asset_uri, '${PEER_URL}/activities/fields-1', 'Update', '${PEER_URL}/users/owner',
              '2026-12-01T10:00:00Z', r.version_uri, r.file_set_sha256, FALSE, NULL, '{}'::jsonb
         FROM federation_received_assets r WHERE r.id = '${REC}'
       RETURNING id)
INSERT INTO federation_received_asset_fields
  (revision_id, profile_token, member, snapshot, published_seconds, published_nanos, published_text,
   origin_signer_key_id, origin_signature_algorithm, origin_signature_value, recipient_signer_key_id)
SELECT rev.id, 'asset-fields-1', member.m::text, member.m, extract(epoch FROM timestamptz '2026-12-01T10:00:00Z')::bigint, 0,
       '2026-12-01T10:00:00Z', '${PEER_URL}/users/owner#main-key', 'Ed25519', 'synthetic', 'http://app.aa:8080/actor#main-key'
  FROM rev, member;
COMMIT;
SQL
[ "$(psql -c "SELECT jsonb_array_length(f.snapshot->'fields') FROM federation_received_asset_fields f JOIN federation_received_asset_revisions v ON v.id = f.revision_id WHERE v.origin_asset_uri = '${ASSET_URI}'")" = 4 ] || fail "the snapshot was not kept"
echo "-- phase 2: the reader's values and preservation history, the review, a revoke"
run_phase 2
psql -c "UPDATE field_definition SET status = 'deprecated' WHERE code = 'rpf_colour'"
echo "-- phase 3: after rpf_colour was deprecated locally"
run_phase 3
echo "== received preservation and custom-value gate: PASS"
