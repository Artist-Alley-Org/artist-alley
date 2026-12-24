#!/usr/bin/env bash
# scripts/dogfood/run-received-post-actions.sh: the named received-post
# action gate (#1608), in a real browser against a disposable stack.
#
# Usage:
#   ./scripts/dogfood/run-received-post-actions.sh [-h|--help]
#
# Prerequisites: docker with the compose plugin, git and python3 on PATH,
# and network access to pull the Playwright image the UI suite's lockfile
# pins (mcr.microsoft.com/playwright:v<version>-noble).
#
# Each run is its own Compose project, <prefix>-<random run id>, where the
# prefix is RECEIVED_POST_ACTIONS_PROJECT (default aa-received-post-actions),
# with its own image tag and run label, all in a throwaway directory:
#   1. builds the application image from the COMMITTED HEAD of this
#      checkout (git archive; uncommitted changes are not built) with the
#      CI compose files and no published port (the app is app.aa:8080 on the
#      project network), and fixed disposable test credentials with the
#      documented bootstrap admin; operator settings and exported POSTGRES_*,
#      AA_* or COMPOSE_* variables never reach Compose (only the Docker
#      connection settings pass through);
#   2. starts app and postgres, waits for the migrations and /healthz, and
#      loads ui/fixtures/received-post-actions.sql into that database only:
#      three synthetic local accounts and two received posts from a reserved
#      .invalid peer, each bound to one account, and one received asset with
#      a named grant to two of them (#1608: rpa_alice at comment scope,
#      rpa_bob at view scope);
#   3. runs ui/tests/received-post-actions/named-actions.spec.ts from this
#      checkout with ui/playwright.received-post-actions.config.ts, phase 1;
#      revokes one post grant and expires the other, and ends rpa_alice's
#      asset grant (rpa_bob's stays live); runs phase 2;
#   4. on any exit (failure and interrupt included) removes only what this
#      run created: first its browser containers (they attach to the project
#      network), then its Compose project (compose down, never -v: the
#      database and the storage are tmpfs, so the project creates no volume
#      at all), its image and the throwaway directory; any residue, a
#      volume included, fails the run.
#
# It never adopts or removes another project's resources, a configured
# database, an owner account or a live peer. Exit status: 0 when both
# phases pass.
set -euo pipefail

if [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
  sed -n '2,41p' "$0" | sed 's/^# \{0,1\}//'
  exit 0
fi

# The original stdout, kept for the cleanup report: an interrupt can run the
# EXIT handler inside a redirected command, whose stdout is not the caller's.
exec 3>&1
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
UI_DIR="${ROOT}/scripts/dogfood/ui"
PREFIX="${RECEIVED_POST_ACTIONS_PROJECT:-aa-received-post-actions}"

fail() { echo "run-received-post-actions: $*" >&2; exit 1; }
for cmd in docker git python3; do command -v "$cmd" >/dev/null 2>&1 || fail "$cmd is required"; done
case "$PREFIX" in [a-z0-9]*) ;; *) fail "RECEIVED_POST_ACTIONS_PROJECT must start with a lowercase letter or digit" ;; esac
case "$PREFIX" in *[!a-z0-9_-]*) fail "RECEIVED_POST_ACTIONS_PROJECT may hold only lowercase letters, digits, - and _" ;; esac
[ "${#PREFIX}" -le 40 ] || fail "RECEIVED_POST_ACTIONS_PROJECT is longer than 40 characters"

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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/received-post-actions.XXXXXX")"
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
    echo "run-received-post-actions: cleanup INCOMPLETE:${failed}" >&2
    # A failed gate keeps its own status; a passing gate fails on residue.
    [ "${status}" = 0 ] && status=1
  fi
  exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

echo "== build ${PROJECT}: committed HEAD $(git -C "${ROOT}" rev-parse HEAD)"
mkdir -p "${WORK}/app" "${WORK}/repo/scripts/dogfood/ui"
git -C "${ROOT}" archive --format=tar HEAD | tar -x -C "${WORK}/app"
# Fixed disposable test settings (the CI literals and the documented
# bootstrap admin), never an operator's.
{
  grep -vE '^(POSTGRES_DB|POSTGRES_USER|POSTGRES_PASSWORD|AA_MASTER_KEY|AA_BOOTSTRAP_DEFAULT_ADMIN)=' "${WORK}/app/.env.example"
  echo "POSTGRES_DB=artist_alley"
  echo "POSTGRES_USER=artist_alley"
  echo "POSTGRES_PASSWORD=received_post_actions"
  echo "AA_MASTER_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
  echo "AA_BOOTSTRAP_DEFAULT_ADMIN=1"
} > "${WORK}/app/.env"
cat > "${WORK}/override.yml" <<YML
# Disposable received-post action gate: this run's image tag; Compose labels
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
health || fail "/healthz did not answer"
for _ in $(seq 1 30); do [ "$(psql -c "SELECT count(*) FROM \"user\" WHERE username = 'admin'")" = 1 ] && break; sleep 2; done
echo "healthz ok; bootstrap admin present"

echo "== fixture"
psql -f - < "${WORK}/repo/scripts/dogfood/ui/fixtures/received-post-actions.sql"
PEER_URL="https://received-post-actions.invalid"
rec() { psql -c "SELECT rp.id FROM federation_received_posts rp JOIN federation_peers p ON p.id = rp.peer_id WHERE p.instance_url = '${PEER_URL}' AND rp.grant_activity_uri = '${PEER_URL}/activities/share-$1'"; }
ref() { psql -c "SELECT ref FROM \"user\" WHERE username = 'rpa_$1'"; }
asset() { psql -c "SELECT id FROM federation_received_assets WHERE origin_asset_uri = '${PEER_URL}/assets/5b7e2c1a-9d34-4f60-8a21-3c4d5e6f7a80' AND origin_asset_id = '5b7e2c1a-9d34-4f60-8a21-3c4d5e6f7a80' AND state = 'complete'"; }
ENVS=(-e "RECEIVED_POST_ACTIONS_REC_ALICE=$(rec alice)" -e "RECEIVED_POST_ACTIONS_REC_BOB=$(rec bob)" -e "RECEIVED_POST_ACTIONS_REC_ASSET=$(asset)"
      -e "RECEIVED_POST_ACTIONS_REF_ALICE=$(ref alice)" -e "RECEIVED_POST_ACTIONS_REF_BOB=$(ref bob)" -e "RECEIVED_POST_ACTIONS_REF_CAROL=$(ref carol)")
echo "fixture loaded: 3 synthetic accounts, 2 named received posts and 1 named received asset from ${PEER_URL}"

echo "== playwright ${PW_VERSION}"
pw "${PW_IMAGE}" sh -c 'npm ci --no-audit --no-fund >/dev/null 2>&1' || fail "npm ci failed"
run_phase() {
  pw "${ENVS[@]}" -e "RECEIVED_POST_ACTIONS_PHASE=$1" "${PW_IMAGE}" \
    npx playwright test -c playwright.received-post-actions.config.ts
}
echo "-- phase 1: named comment scope, named view scope, other accounts"
run_phase 1
psql -c "UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE grant_activity_uri = '${PEER_URL}/activities/share-alice';
         UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second' WHERE grant_activity_uri = '${PEER_URL}/activities/share-bob';
         UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE grant_activity_uri = '${PEER_URL}/activities/share-asset-alice';"
echo "-- phase 2: after the revoke (rpa_alice), the expiry (rpa_bob) and the end of rpa_alice's asset grant"
run_phase 2
echo "== received-post action gate: PASS"
