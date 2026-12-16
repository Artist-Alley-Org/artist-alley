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
# What it does, all in a throwaway directory and its own Compose project
# (RECEIVED_POST_ACTIONS_PROJECT, default aa-received-post-actions):
#   1. builds the application image from the COMMITTED HEAD of this
#      checkout (git archive; uncommitted changes are not built), with the
#      CI compose files and no published port (the app is app.aa:8080 on
#      the project network), and a generated throwaway database password and
#      master key that are never printed;
#   2. starts app and postgres, waits for the migrations and /healthz, and
#      loads ui/fixtures/received-post-actions.sql into that database only:
#      three synthetic local accounts and two received posts from a
#      reserved .invalid peer, each bound to one account;
#   3. runs ui/tests/received-post-actions/named-actions.spec.ts from this
#      checkout with ui/playwright.received-post-actions.config.ts, phase 1;
#      revokes one grant and expires the other; runs phase 2;
#   4. removes the project's containers, volumes, network and image and the
#      throwaway directory, whatever the outcome.
#
# It never touches another Compose project, a configured database, an
# owner account or a live peer. Exit status: 0 when both phases pass.
set -euo pipefail

if [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
  sed -n '2,30p' "$0" | sed 's/^# \{0,1\}//'
  exit 0
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
UI_DIR="${ROOT}/scripts/dogfood/ui"
PROJECT="${RECEIVED_POST_ACTIONS_PROJECT:-aa-received-post-actions}"
LABEL="com.artist-alley.test=received-post-actions"
IMAGE="${PROJECT}-app:local"

fail() { echo "run-received-post-actions: $*" >&2; exit 1; }
for cmd in docker git python3; do command -v "$cmd" >/dev/null 2>&1 || fail "$cmd is required"; done
docker compose version >/dev/null 2>&1 || fail "the docker compose plugin is required"
case "$PROJECT" in *[!a-z0-9_-]*|"") fail "RECEIVED_POST_ACTIONS_PROJECT must be lowercase letters, digits, - or _" ;; esac
[ -z "$(docker ps -aq --filter "label=com.docker.compose.project=${PROJECT}")" ] \
  || fail "Compose project ${PROJECT} already has containers; remove them or set RECEIVED_POST_ACTIONS_PROJECT"

PW_VERSION="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["packages"]["node_modules/@playwright/test"]["version"])' "${UI_DIR}/package-lock.json")"
PW_IMAGE="mcr.microsoft.com/playwright:v${PW_VERSION}-noble"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/received-post-actions.XXXXXX")"

cleanup() {
  status=$?
  if [ -d "${WORK}/app" ]; then
    (cd "${WORK}/app" && docker compose down --remove-orphans >/dev/null 2>&1) || true
  fi
  for v in $(docker volume ls -q --filter "label=com.docker.compose.project=${PROJECT}"); do docker volume rm "$v" >/dev/null 2>&1 || true; done
  for n in $(docker network ls -q --filter "label=com.docker.compose.project=${PROJECT}"); do docker network rm "$n" >/dev/null 2>&1 || true; done
  for c in $(docker ps -aq --filter "label=${LABEL}"); do docker rm -f "$c" >/dev/null 2>&1 || true; done
  docker image rm "${IMAGE}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
  echo "cleanup: project ${PROJECT} containers $(docker ps -aq --filter "label=com.docker.compose.project=${PROJECT}" | wc -l)," \
       "volumes $(docker volume ls -q --filter "label=com.docker.compose.project=${PROJECT}" | wc -l)," \
       "image $(docker image ls -q "${IMAGE}" | wc -l), work dir $([ -e "${WORK}" ] && echo kept || echo removed)"
  exit "$status"
}
trap cleanup EXIT

echo "== build: committed HEAD $(git -C "${ROOT}" rev-parse HEAD)"
mkdir -p "${WORK}/app" "${WORK}/repo/scripts/dogfood/ui"
git -C "${ROOT}" archive --format=tar HEAD | tar -x -C "${WORK}/app"
secret() { python3 -c 'import secrets,sys; print(secrets.token_hex(int(sys.argv[1])) if sys.argv[2]=="hex" else __import__("base64").b64encode(secrets.token_bytes(32)).decode())' "$1" "$2"; }
(
  cd "${WORK}/app"
  sed -e "s|^POSTGRES_PASSWORD=.*|POSTGRES_PASSWORD=$(secret 24 hex)|" -e "s|^AA_MASTER_KEY=.*|AA_MASTER_KEY=$(secret 32 b64)|" .env.example > .env
  chmod 600 .env
)
cat > "${WORK}/override.yml" <<YML
# Disposable received-post action gate: its own image tag and label; the CI
# resources file already clears every published port.
services:
  app:
    image: ${IMAGE}
    labels:
      com.artist-alley.test: received-post-actions
  postgres:
    labels:
      com.artist-alley.test: received-post-actions
YML
export COMPOSE_PROJECT_NAME="${PROJECT}"
export COMPOSE_FILE="docker-compose.yml:infra/docker/ci/docker-compose.ci.yml:infra/docker/ci/docker-compose.resources.yml:${WORK}/override.yml"
cd "${WORK}/app"
docker compose build app >"${WORK}/build.log" 2>&1 || { tail -30 "${WORK}/build.log"; fail "image build failed"; }
echo "image $(docker image inspect "${IMAGE}" --format '{{.Id}}')"

echo "== start"
docker compose up -d --no-build app postgres >/dev/null
DB_USER="$(sed -n 's/^POSTGRES_USER=//p' .env)"; DB_USER="${DB_USER:-artist_alley}"
DB_NAME="$(sed -n 's/^POSTGRES_DB=//p' .env)"; DB_NAME="${DB_NAME:-artist_alley}"
psql() { docker compose exec -T postgres psql -U "${DB_USER}" -d "${DB_NAME}" -v ON_ERROR_STOP=1 -qtA "$@"; }
latest="$(ls app/internal/db/migrations/*.sql | sed -E 's@.*/0*([0-9]+)_.*@\1@' | sort -n | tail -1)"
for _ in $(seq 1 120); do [ "$(psql -c 'SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version' 2>/dev/null || true)" = "${latest}" ] && break; sleep 2; done
[ "$(psql -c 'SELECT MAX(version_id) FROM goose_db_version')" = "${latest}" ] || fail "migrations did not reach ${latest}"
echo "migrations ${latest}"

tar -C "${UI_DIR}" --exclude=./node_modules --exclude='./.pw-*' -cf - . | tar -x -C "${WORK}/repo/scripts/dogfood/ui"
pw() {
  docker run --rm --label "${LABEL}" --user "$(id -u):$(id -g)" --network "${PROJECT}_default" \
    -v "${WORK}/repo:/repo" -w /repo/scripts/dogfood/ui -e HOME=/tmp -e CI=1 -e STUDIO_A_HOST=http://app.aa:8080 "$@"
}
for _ in $(seq 1 90); do
  pw "${PW_IMAGE}" node -e "fetch('http://app.aa:8080/healthz').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))" >/dev/null 2>&1 && break
  sleep 2
done
pw "${PW_IMAGE}" node -e "fetch('http://app.aa:8080/healthz').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))" || fail "/healthz did not answer"
for _ in $(seq 1 30); do [ "$(psql -c "SELECT count(*) FROM \"user\" WHERE username = 'admin'")" = 1 ] && break; sleep 2; done
echo "healthz ok; bootstrap admin present"

echo "== fixture"
psql -f - < "${WORK}/repo/scripts/dogfood/ui/fixtures/received-post-actions.sql"
PEER_URL="https://received-post-actions.invalid"
rec() { psql -c "SELECT rp.id FROM federation_received_posts rp JOIN federation_peers p ON p.id = rp.peer_id WHERE p.instance_url = '${PEER_URL}' AND rp.grant_activity_uri = '${PEER_URL}/activities/share-$1'"; }
ref() { psql -c "SELECT ref FROM \"user\" WHERE username = 'rpa_$1'"; }
ENVS=(-e "RECEIVED_POST_ACTIONS_REC_ALICE=$(rec alice)" -e "RECEIVED_POST_ACTIONS_REC_BOB=$(rec bob)"
      -e "RECEIVED_POST_ACTIONS_REF_ALICE=$(ref alice)" -e "RECEIVED_POST_ACTIONS_REF_BOB=$(ref bob)" -e "RECEIVED_POST_ACTIONS_REF_CAROL=$(ref carol)")
echo "fixture loaded: 3 synthetic accounts, 2 named received posts from ${PEER_URL}"

echo "== playwright ${PW_VERSION}"
pw "${PW_IMAGE}" sh -c 'npm ci --no-audit --no-fund >/dev/null 2>&1' || fail "npm ci failed"
run_phase() {
  pw "${ENVS[@]}" -e "RECEIVED_POST_ACTIONS_PHASE=$1" "${PW_IMAGE}" \
    npx playwright test -c playwright.received-post-actions.config.ts
}
echo "-- phase 1: named comment scope, named view scope, other accounts"
run_phase 1
psql -c "UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE grant_activity_uri = '${PEER_URL}/activities/share-alice';
         UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second' WHERE grant_activity_uri = '${PEER_URL}/activities/share-bob';"
echo "-- phase 2: after the revoke (rpa_alice) and the expiry (rpa_bob)"
run_phase 2
echo "== received-post action gate: PASS"
