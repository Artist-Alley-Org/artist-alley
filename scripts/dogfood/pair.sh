#!/usr/bin/env bash
# scripts/dogfood/pair.sh: pair studio-a and studio-b through the
# production handshake (spec v1 §11, §16.2). Idempotent.
#
# Both instances federate under https canonical origins, the only kind
# the v0.12.0 handshake accepts (#1592):
#
#   studio-a   https://studio-a.local:8443   nginx-a (dogfood profile) -> app
#   studio-b   https://studio-b.local:9443   nginx-b (dogfood profile) -> app-b
#
# Their certificates come from one throwaway CA that both apps trust
# (scripts/ci/ephemeral-studio-b-tls.sh, or mkcert locally; see up.sh).
# The runner keeps driving studio-a's API through STUDIO_A_HOST (the
# plain-http dev front, http://nginx in CI): that is only how this
# script and the scenarios reach the API, never a federation origin.
#
# Steps:
#   1. set each instance's site.base_url to its canonical origin;
#   2. restart both apps, because the handshake engine reads
#      site.base_url once at boot (app/internal/http/api.go);
#   3. studio-a initiates (POST /admin/federation/peers/initiate) and
#      studio-b's admin accepts the pending request, so both sides store
#      the negotiated capability intersection; an already connected pair
#      is renegotiated instead (POST .../peers/{id}/renegotiate);
#   4. check that both rows are connected, enabled, negotiated, equal,
#      and hold the profiles the scenarios exercise.
#
# Nothing is inserted or updated directly: no peer row, no capability.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

step() { printf '\n\033[1;36m==>\033[0m %s\n' "$*"; }
pass() { printf '\033[1;32m  ✓\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33mWARN:\033[0m %s\n' "$*" >&2; }
fail() { printf '\033[1;31mERROR:\033[0m %s\n' "$*" >&2; exit 1; }

ADMIN_USER="${AA_DOGFOOD_ADMIN_USER:-admin}"
ADMIN_PASS="${AA_DOGFOOD_ADMIN_PASS:-ArtistAlleyMogul}"

A_HOST="${STUDIO_A_HOST:-http://localhost:5173}"
B_HOST="${STUDIO_B_HOST:-https://studio-b.local:9443}"

# Canonical origins: what each instance signs as and the other dials.
B_URL_FROM_A="https://studio-b.local:9443"
A_URL_FROM_B="https://studio-a.local:8443"  # nginx-a, Docker DNS only

# The profiles a pair must negotiate for the scenarios (received posts
# exist only under conversation-1 with share-lifecycle-1; sealed
# delivery needs the three e2e tokens).
REQUIRED_CAPS="conversation-1 share-lifecycle-1 e2e-encrypted nacl-box x25519"

a_cookies=$(mktemp)
trap 'rm -f "$a_cookies"' EXIT

# --- 1. log into both stacks (admin API needs the session) ---------------

step "Logging in as admin on both stacks"
b_cookies=$(mktemp); trap 'rm -f "$a_cookies" "$b_cookies"' EXIT
for pair in "studio-a:${A_HOST}:${a_cookies}" "studio-b:${B_HOST}:${b_cookies}"; do
    name="${pair%%:*}"; rest="${pair#*:}"; cookies="${rest##*:}"; host="${rest%:*}"
    code=$(curl -sk -o /dev/null -w "%{http_code}" \
        -c "$cookies" \
        -X POST "${host}/api/v1/auth/login" \
        -H "Content-Type: application/json" \
        -d "{\"username\":\"${ADMIN_USER}\",\"password\":\"${ADMIN_PASS}\"}")
    [ "$code" = "200" ] || fail "${name} login: HTTP ${code}"
    pass "${name} admin in"
done

# --- 1b. set each instance's site.base_url to its canonical origin --------

step "Setting site.base_url on both stacks"
# The federation signer builds every keyId and actor URI under
# site.base_url, and a peer accepts an envelope only from the origin it
# paired. So each instance's base_url must be the https origin the other
# pairs with below.
#
# `label` is for log lines only. It must NOT reach the request body: the
# name is re-sent rather than omitted because PATCH /admin/system/site
# replaces rather than merges (omitting `name` blanks it), and sending a
# label as the name renamed the instance once (#294).
patch_site() {
    local label="$1" host="$2" cookies="$3" base_url="$4"
    local current_name body
    current_name=$(curl -sk -b "$cookies" "${host}/api/v1/admin/system/site" \
        | python3 -c 'import sys, json; print(json.load(sys.stdin)["name"])') \
        || fail "${label} GET /admin/system/site failed: can't preserve site name"
    body=$(python3 -c \
        'import json, sys; print(json.dumps({"name": sys.argv[1], "base_url": sys.argv[2]}))' \
        "$current_name" "$base_url")
    code=$(curl -sk -o /dev/null -w "%{http_code}" \
        -b "$cookies" -X PATCH "${host}/api/v1/admin/system/site" \
        -H "Content-Type: application/json" \
        -d "$body")
    case "$code" in
        200|204) pass "${label} site.base_url = ${base_url} (name kept: ${current_name})" ;;
        *)       fail "${label} PATCH /admin/system/site: HTTP ${code}" ;;
    esac
}
patch_site "studio-a" "$A_HOST" "$a_cookies" "$A_URL_FROM_B"
patch_site "studio-b" "$B_HOST" "$b_cookies" "$B_URL_FROM_A"

# --- 1c. restart both apps so the handshake engine sees the origin --------

step "Restarting app + app-b (the handshake engine reads site.base_url at boot)"
docker compose --profile dogfood restart app app-b >/dev/null
for svc in app app-b; do
    for i in $(seq 1 60); do
        if docker compose exec -T "$svc" curl -fsS http://localhost:8080/healthz >/dev/null 2>&1; then
            pass "${svc} healthy after restart (${i} probe(s))"
            break
        fi
        [ "$i" = 60 ] && fail "${svc} not healthy 120s after restart: docker compose logs ${svc}"
        sleep 2
    done
done
for pair in "studio-a:${A_HOST}:${a_cookies}" "studio-b:${B_HOST}:${b_cookies}"; do
    name="${pair%%:*}"; rest="${pair#*:}"; cookies="${rest##*:}"; host="${rest%:*}"
    for i in $(seq 1 30); do
        code=$(curl -sk -o /dev/null -w "%{http_code}" -c "$cookies" -X POST "${host}/api/v1/auth/login" \
            -H "Content-Type: application/json" -d "{\"username\":\"${ADMIN_USER}\",\"password\":\"${ADMIN_PASS}\"}")
        [ "$code" = "200" ] && break
        [ "$i" = 30 ] && fail "${name} login after restart: HTTP ${code}"
        sleep 2
    done
    pass "${name} admin in again"
done

# --- 2. fetch each peer's instance doc (public, unauth) ------------------

step "Fetching federation instance docs"
A_FINGERPRINT=$(curl -sk "${A_HOST}/api/v1/federation/instance" | python3 -c 'import sys, json; print(json.load(sys.stdin)["fingerprint"])')
B_FINGERPRINT=$(curl -sk "${B_HOST}/api/v1/federation/instance" | python3 -c 'import sys, json; print(json.load(sys.stdin)["fingerprint"])')
pass "studio-a fingerprint ${A_FINGERPRINT:0:16}…"
pass "studio-b fingerprint ${B_FINGERPRINT:0:16}…"

# --- 3. pair through the handshake ----------------------------------------

# row <postgres service> <instance_url>: "id status" of that peer row, or "".
row() {
    docker compose exec -T "$1" psql -U artist_alley -d artist_alley -tAc \
        "SELECT id || ' ' || status FROM federation_peers WHERE instance_url = '$2'" | tr -d '\r' | head -1
}
a_row=$(row postgres "$B_URL_FROM_A")
b_row=$(row postgres-b "$A_URL_FROM_B")
out=$(mktemp); trap 'rm -f "$a_cookies" "$b_cookies" "$out"' EXIT
if [ "${a_row#* }" = "connected" ] && [ "${b_row#* }" = "connected" ]; then
    step "Already paired: renegotiating from studio-a (POST /admin/federation/peers/{id}/renegotiate)"
    code=$(curl -sk -b "$a_cookies" -o "$out" -w "%{http_code}" -X POST \
        "${A_HOST}/api/v1/admin/federation/peers/${a_row%% *}/renegotiate")
    [ "$code" = "200" ] || { cat "$out" >&2; fail "renegotiate: HTTP ${code}"; }
    pass "renegotiated (HTTP 200)"
else
    step "studio-a initiates the handshake to ${B_URL_FROM_A}"
    body=$(python3 -c 'import json, sys; print(json.dumps({"instance_url": sys.argv[1], "display_name": "Studio B (dogfood)"}))' "$B_URL_FROM_A")
    code=$(curl -sk -b "$a_cookies" -o "$out" -w "%{http_code}" -X POST \
        "${A_HOST}/api/v1/admin/federation/peers/initiate" -H "Content-Type: application/json" -d "$body")
    [ "$code" = "201" ] || { cat "$out" >&2; fail "studio-a initiate: HTTP ${code}"; }
    pass "studio-a sent the offer (HTTP 201)"

    step "studio-b's admin accepts the pending request from ${A_URL_FROM_B}"
    pending_id=""
    for i in $(seq 1 15); do
        pending_id=$(curl -sk -b "$b_cookies" "${B_HOST}/api/v1/admin/federation/peers/pending-inbound" \
            | python3 -c 'import sys, json
want = sys.argv[1]
print(next((p["id"] for p in json.load(sys.stdin).get("items", []) if p.get("instance_url") == want), ""))' "$A_URL_FROM_B")
        [ -n "$pending_id" ] && break
        sleep 1
    done
    [ -n "$pending_id" ] || fail "studio-b holds no pending request from ${A_URL_FROM_B}"
    code=$(curl -sk -b "$b_cookies" -o "$out" -w "%{http_code}" -X POST \
        "${B_HOST}/api/v1/admin/federation/peers/${pending_id}/accept")
    case "$code" in
        200|201) pass "studio-b accepted (HTTP ${code})" ;;
        *) cat "$out" >&2; fail "studio-b accept: HTTP ${code}" ;;
    esac
fi

# --- 4. verify both sides --------------------------------------------------

step "Verifying the negotiated pair on both sides"
# caps <postgres service> <instance_url>: the stored intersection, one
# token per line, sorted, of a connected, enabled, negotiated row.
caps() {
    docker compose exec -T "$1" psql -U artist_alley -d artist_alley -tAc \
        "SELECT t FROM federation_peers p, jsonb_array_elements_text(p.capabilities) t
          WHERE p.instance_url = '$2' AND p.status = 'connected' AND p.enabled AND NOT p.blocked
            AND p.capabilities_negotiated_at IS NOT NULL ORDER BY t" | tr -d '\r'
}
a_caps=""; b_caps=""
for i in $(seq 1 15); do
    a_caps=$(caps postgres "$B_URL_FROM_A"); b_caps=$(caps postgres-b "$A_URL_FROM_B")
    [ -n "$a_caps" ] && [ "$a_caps" = "$b_caps" ] && break
    sleep 1
done
[ -n "$a_caps" ] || fail "studio-a has no connected, negotiated row for ${B_URL_FROM_A}"
[ -n "$b_caps" ] || fail "studio-b has no connected, negotiated row for ${A_URL_FROM_B}"
[ "$a_caps" = "$b_caps" ] || fail "the two sides stored different intersections: a=[$(echo $a_caps)] b=[$(echo $b_caps)]"
for tok in $REQUIRED_CAPS; do
    printf '%s\n' "$a_caps" | grep -qx "$tok" || fail "the negotiated intersection lacks ${tok}: [$(echo $a_caps)]"
done
pass "both sides connected with the same intersection: $(echo $a_caps)"

# --- 5. done --------------------------------------------------------------

cat <<EOF

$(printf '\033[1;32mpaired.\033[0m')

Verify in the admin UI:
  studio-a:  ${A_HOST}/admin/federation/peers
  studio-b:  ${B_HOST}/admin/federation/peers

Next:
  ./scripts/dogfood/scenarios/01-like-cross-instance.sh
EOF
