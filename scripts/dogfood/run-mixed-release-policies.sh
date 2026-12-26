#!/usr/bin/env bash
# scripts/dogfood/run-mixed-release-policies.sh: the mixed-release sharing
# policy check (#1794). A candidate build with sharing policies sends to an
# instance of the previous release, which has none, in a disposable pair.
#
# Usage:
#   ./scripts/dogfood/run-mixed-release-policies.sh [--worktree] [-h|--help]
#
# Prerequisites: docker with the compose plugin, git, openssl and python3
# on PATH. The peer image is pulled when it is not present locally.
#
# Environment:
#   MIXED_RELEASE_PEER_IMAGE  the previous release, pinned by digest.
#                             Default: v0.12.0,
#                             ghcr.io/artist-alley-org/artist-alley@sha256:0201e1786aa22c21d68a5b29f569e78d16a6d786d1b597428036251c8b9ce2cd
#                             (the index digest of the published 0.12.0 tag).
#                             For a later release, pin that release's digest.
#   MIXED_RELEASE_PROJECT     the Compose project prefix (default
#                             aa-mixed-release).
#   MIXED_RELEASE_REPORT      a file the check's JSON report is copied to.
#
# Each run is its own Compose project, <prefix>-<random run id>, in a
# throwaway directory:
#   1. builds the candidate image from the COMMITTED HEAD of this checkout
#      (git archive), or with --worktree from its working tree (every
#      tracked and untracked file git does not ignore), tagged
#      <project>-candidate:local;
#   2. starts two fresh instances on the project's private network, each
#      with its own database and storage in tmpfs (the project creates no
#      volume): studio-a runs the candidate and federates as
#      https://studio-a.local:8443, studio-b runs the peer image and
#      federates as https://studio-b.local:9443. Each origin is an nginx
#      TLS front with a certificate from a throwaway CA that both apps
#      trust (scripts/ci/ephemeral-studio-b-tls.sh; the CA key is destroyed
#      at once). The two apps' plain-http API ports are published on
#      127.0.0.1 only, on ports Docker picks, so this script can drive
#      them; federation never uses them;
#   3. runs scripts/dogfood/mixed-release-policies.py, which drives both
#      instances through their own APIs as their bootstrap admins: it sets
#      each site.base_url (both apps are restarted once, because the
#      handshake reads it at boot), pairs from each side in turn, and runs
#      the sharing policy steps from studio-a to studio-b, then one manual
#      share from studio-b to studio-a. Its header says what each step
#      asserts. It reads studio-b's database only through a read-only
#      session, to count the inbound grants it holds (no release has an
#      API that lists them). The one write into a database is studio-a's
#      fixture: two of its own assets made restricted and embargoed, and
#      one made team-tier, because no API sets an asset's tier (the
#      scheduled-action executor is the only writer, and no endpoint
#      creates one);
#   4. on any exit (failure and interrupt included) removes only what this
#      run created: its Compose project (compose down, never -v), the
#      candidate image, any image it pulled, and the throwaway directory;
#      any residue, a volume included, fails the run.
#
# It never adopts or removes another project's resources. Exit status: 0
# when every step passes.
set -euo pipefail

SOURCE=head
case "${1:-}" in
  -h|--help) sed -n '2,/^set -euo pipefail$/{/^#/p}' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  --worktree) SOURCE=worktree ;;
  "") ;;
  *) echo "run-mixed-release-policies: unknown argument ${1}" >&2; exit 2 ;;
esac

exec 3>&1
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PREFIX="${MIXED_RELEASE_PROJECT:-aa-mixed-release}"
PEER_IMAGE="${MIXED_RELEASE_PEER_IMAGE:-ghcr.io/artist-alley-org/artist-alley@sha256:0201e1786aa22c21d68a5b29f569e78d16a6d786d1b597428036251c8b9ce2cd}"
PG_IMAGE="pgvector/pgvector:pg16"
NGINX_IMAGE="nginx:1.27-alpine"

fail() { echo "run-mixed-release-policies: $*" >&2; exit 1; }
for cmd in docker git openssl python3; do command -v "$cmd" >/dev/null 2>&1 || fail "$cmd is required"; done
case "$PREFIX" in [a-z0-9]*) ;; *) fail "MIXED_RELEASE_PROJECT must start with a lowercase letter or digit" ;; esac
case "$PREFIX" in *[!a-z0-9_-]*) fail "MIXED_RELEASE_PROJECT may hold only lowercase letters, digits, - and _" ;; esac
[ "${#PREFIX}" -le 40 ] || fail "MIXED_RELEASE_PROJECT is longer than 40 characters"
case "$PEER_IMAGE" in *@sha256:*) ;; *) fail "MIXED_RELEASE_PEER_IMAGE must be pinned by digest (name@sha256:...)" ;; esac

# Every docker call runs with a clean environment: only the Docker
# connection settings pass, so exported Compose inputs cannot change the
# disposable pair.
DOCKER_ENV=("PATH=${PATH}" "HOME=${HOME}")
for v in DOCKER_HOST DOCKER_CONTEXT DOCKER_CONFIG DOCKER_TLS_VERIFY DOCKER_CERT_PATH DOCKER_API_VERSION XDG_RUNTIME_DIR; do
  if [ -n "${!v:-}" ]; then DOCKER_ENV+=("${v}=${!v}"); fi
done
dk() { env -i "${DOCKER_ENV[@]}" docker "$@"; }
dk compose version >/dev/null 2>&1 || fail "the docker compose plugin is required"

RUN_ID="$(python3 -c 'import secrets; print(secrets.token_hex(4))')"
PROJECT="${PREFIX}-${RUN_ID}"
IMAGE="${PROJECT}-candidate:local"
[ -z "$(dk ps -aq --filter "label=com.docker.compose.project=${PROJECT}")" ] || fail "containers of ${PROJECT} already exist"
[ -z "$(dk volume ls -q --filter "label=com.docker.compose.project=${PROJECT}")" ] || fail "volumes of ${PROJECT} already exist"
[ -z "$(dk network ls -q --filter "label=com.docker.compose.project=${PROJECT}")" ] || fail "networks of ${PROJECT} already exist"
[ -z "$(dk image ls -q "${IMAGE}")" ] || fail "image ${IMAGE} already exists"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/mixed-release-policies.XXXXXX")"
COMPOSE_READY=0
IMAGE_BUILT=0
PULLED=()

dc() { dk compose --project-name "${PROJECT}" --project-directory "${WORK}" -f "${WORK}/compose.yml" "$@"; }

cleanup() {
  status=$?
  set +e
  local failed="" left img
  if [ "${status}" != 0 ] && [ "${COMPOSE_READY}" = 1 ]; then
    for svc in app-a app-b; do
      echo "--- last log lines of ${svc}" >&2
      dc logs --no-color --tail 25 "${svc}" >&2 2>/dev/null
    done
  fi
  if [ "${COMPOSE_READY}" = 1 ]; then
    dc down --remove-orphans >"${WORK}/down.log" 2>&1 || { failed="${failed} compose-down"; tail -5 "${WORK}/down.log" >&2; }
  fi
  if [ "${IMAGE_BUILT}" = 1 ] && [ -n "$(dk image ls -q "${IMAGE}")" ]; then
    dk image rm "${IMAGE}" >/dev/null 2>&1 || failed="${failed} image"
  fi
  for img in "${PULLED[@]}"; do
    dk image rm "${img}" >/dev/null 2>&1 || failed="${failed} pulled-image"
  done
  rm -rf "${WORK}" || failed="${failed} work-dir"
  left="containers $(dk ps -aq --filter "label=com.docker.compose.project=${PROJECT}" | wc -l)"
  left="${left} volumes $(dk volume ls -q --filter "label=com.docker.compose.project=${PROJECT}" | wc -l)"
  left="${left} networks $(dk network ls -q --filter "label=com.docker.compose.project=${PROJECT}" | wc -l)"
  left="${left} image $(dk image ls -q "${IMAGE}" | wc -l)"
  local pulled_left=0
  for img in "${PULLED[@]}"; do
    dk image inspect "${img}" >/dev/null 2>&1 && pulled_left=$((pulled_left + 1))
  done
  left="${left} pulled ${pulled_left}"
  case "${left}" in *[1-9]*) failed="${failed} residue" ;; esac
  [ -e "${WORK}" ] && failed="${failed} work-dir"
  echo "cleanup of ${PROJECT}: ${left}, work dir $([ -e "${WORK}" ] && echo kept || echo removed)" >&3
  if [ -n "${failed}" ]; then
    echo "run-mixed-release-policies: cleanup INCOMPLETE:${failed}" >&2
    [ "${status}" = 0 ] && status=1
  fi
  exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Images this run needs and does not hold yet are pulled, and removed again.
for img in "${PEER_IMAGE}" "${PG_IMAGE}" "${NGINX_IMAGE}"; do
  if ! dk image inspect "${img}" >/dev/null 2>&1; then
    echo "== pull ${img}"
    PULLED+=("${img}")
    dk pull -q "${img}" >/dev/null || fail "could not pull ${img}"
  fi
done

mkdir -p "${WORK}/app" "${WORK}/certs" "${WORK}/nginx"
if [ "${SOURCE}" = worktree ]; then
  echo "== build ${PROJECT}: working tree on $(git -C "${ROOT}" rev-parse HEAD)"
  git -C "${ROOT}" --no-optional-locks ls-files -z --cached --others --exclude-standard \
    | (cd "${ROOT}" && tar --null --no-recursion --ignore-failed-read -T - -cf -) | tar -x -C "${WORK}/app"
  CANDIDATE_COMMIT="$(git -C "${ROOT}" rev-parse HEAD) plus the working tree"
else
  echo "== build ${PROJECT}: committed HEAD $(git -C "${ROOT}" rev-parse HEAD)"
  git -C "${ROOT}" archive --format=tar HEAD | tar -x -C "${WORK}/app"
  CANDIDATE_COMMIT="$(git -C "${ROOT}" rev-parse HEAD)"
fi
CANDIDATE_VERSION="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["version"])' "${WORK}/app/web/package.json")"

# The throwaway CA and the two server certificates (studio-a.local,
# studio-b.local), written under the names the script documents.
bash "${WORK}/app/scripts/ci/ephemeral-studio-b-tls.sh" "${WORK}/certs" >/dev/null

for side in a b; do
  port=$([ "${side}" = a ] && echo 8443 || echo 9443)
  cat > "${WORK}/nginx/studio-${side}.conf" <<NGINX
# studio-${side}'s https federation origin for the mixed-release check.
resolver         127.0.0.11 valid=10s ipv6=off;
resolver_timeout 5s;
server {
    listen ${port} ssl;
    server_name studio-${side}.local;
    ssl_certificate     /etc/nginx/certs/studio-${side}.local.pem;
    ssl_certificate_key /etc/nginx/certs/studio-${side}.local-key.pem;
    client_max_body_size 5000m;
    location / {
        set                \$app_upstream http://app-${side}:8080;
        proxy_pass         \$app_upstream;
        proxy_http_version 1.1;
        # The exact Host, port included: HTTP signatures sign it.
        proxy_set_header   Host              \$http_host;
        proxy_set_header   X-Forwarded-For   \$proxy_add_x_forwarded_for;
        proxy_set_header   X-Forwarded-Proto https;
        proxy_set_header   X-Forwarded-Host  \$host;
        proxy_read_timeout 300s;
        proxy_buffering    off;
    }
}
NGINX
done

# Fixed disposable settings, never an operator's. Each instance has its
# own keys and database password.
app_service() {
  local side="$1" image="$2" scramble="$3" master="$4" password="$5"
  cat <<YML
  app-${side}:
    image: ${image}
    environment:
      AA_HTTP_ADDR: ":8080"
      AA_DB_HOST: pg-${side}
      AA_DB_PORT: "5432"
      AA_DB_USER: artist_alley
      AA_DB_PASSWORD: ${password}
      AA_DB_NAME: artist_alley
      AA_DB_SSLMODE: disable
      AA_LOG_FORMAT: json
      AA_SCRAMBLE_KEY: ${scramble}
      AA_MASTER_KEY: "${master}"
      AA_BOOTSTRAP_DEFAULT_ADMIN: "1"
      AA_STORAGE_FS_ROOT: /var/lib/aa-storage
      AA_FEDERATION_DIRECTORY_SUGGESTED_URL: ""
      SSL_CERT_DIR: /etc/ssl/certs:/etc/ssl/mixed-release
    ports:
      - "127.0.0.1::8080"
    volumes:
      - type: bind
        source: ${WORK}/certs/mkcert-rootCA.pem
        target: /etc/ssl/mixed-release/rootCA.pem
        read_only: true
      - type: tmpfs
        target: /var/lib/aa-storage
        tmpfs:
          mode: 01777
    depends_on:
      pg-${side}:
        condition: service_healthy
  pg-${side}:
    image: ${PG_IMAGE}
    environment:
      POSTGRES_DB: artist_alley
      POSTGRES_USER: artist_alley
      POSTGRES_PASSWORD: ${password}
    volumes:
      - type: bind
        source: ${WORK}/app/infra/postgres/init.sql
        target: /docker-entrypoint-initdb.d/00-init.sql
        read_only: true
      - type: tmpfs
        target: /var/lib/postgresql/data
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U artist_alley -d artist_alley"]
      interval: 2s
      timeout: 3s
      retries: 30
  nginx-${side}:
    image: ${NGINX_IMAGE}
    volumes:
      - type: bind
        source: ${WORK}/nginx/studio-${side}.conf
        target: /etc/nginx/conf.d/default.conf
        read_only: true
      - type: bind
        source: ${WORK}/certs
        target: /etc/nginx/certs
        read_only: true
    networks:
      default:
        aliases:
          - studio-${side}.local
    depends_on:
      - app-${side}
YML
}
{
  echo "# Disposable mixed-release pair (${PROJECT}): no volume, no fixed port."
  echo "services:"
  app_service a "${IMAGE}" mixed-release-scramble-a "$(openssl rand -base64 32)" mixed_release_a
  app_service b "${PEER_IMAGE}" mixed-release-scramble-b "$(openssl rand -base64 32)" mixed_release_b
} > "${WORK}/compose.yml"

COMPOSE_READY=1
IMAGE_BUILT=1
dk build -f "${WORK}/app/infra/docker/app/Dockerfile" --build-arg GO_VERSION=1.26 \
  --build-arg "BUILD_VERSION=${CANDIDATE_VERSION}" -t "${IMAGE}" "${WORK}/app" >"${WORK}/build.log" 2>&1 \
  || { tail -30 "${WORK}/build.log"; fail "image build failed"; }

echo "== images"
echo "candidate  ${IMAGE}  id $(dk image inspect "${IMAGE}" --format '{{.Id}}')  version ${CANDIDATE_VERSION}  commit ${CANDIDATE_COMMIT}"
echo "peer       ${PEER_IMAGE}  id $(dk image inspect "${PEER_IMAGE}" --format '{{.Id}}')  repo digests $(dk image inspect "${PEER_IMAGE}" --format '{{join .RepoDigests " "}}')"

echo "== start"
dc up -d --no-build >"${WORK}/up.log" 2>&1 || { cat "${WORK}/up.log" >&2; fail "compose up failed"; }
port_of() { dc port "$1" 8080 | head -1 | sed 's/.*://'; }
A_API="http://127.0.0.1:$(port_of app-a)"
B_API="http://127.0.0.1:$(port_of app-b)"

run_driver() {
  MR_A_API="${A_API}" MR_B_API="${B_API}" \
  MR_A_PG="$(dc ps -q pg-a)" MR_B_PG="$(dc ps -q pg-b)" \
  MR_DOCKER_ENV="$(printf '%s\n' "${DOCKER_ENV[@]}")" \
  MR_CANDIDATE="${IMAGE} ${CANDIDATE_COMMIT}" MR_PEER="${PEER_IMAGE}" \
  MR_REPORT="${WORK}/report.json" \
    python3 -I "${ROOT}/scripts/dogfood/mixed-release-policies.py" "$@"
}

run_driver origins
echo "== restart both apps (the handshake reads site.base_url at boot)"
dc restart app-a app-b >/dev/null
A_API="http://127.0.0.1:$(port_of app-a)"
B_API="http://127.0.0.1:$(port_of app-b)"
run_driver check
if [ -n "${MIXED_RELEASE_REPORT:-}" ]; then
  cp "${WORK}/report.json" "${MIXED_RELEASE_REPORT}"
fi
echo "== mixed-release sharing policy check: PASS"
