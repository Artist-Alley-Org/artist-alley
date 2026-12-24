#!/usr/bin/env bash
# scripts/dogfood/scenarios/01-like-cross-instance.sh
#
# Scenario 01 (ADR 0049 §Scenarios): Basic pairing + Like.
#
# What this script ships TODAY (1.22.I-a):
#   Phase A — pairing health + instance endpoint round-trip.
#   Confirms the wire is alive in both directions, both peers
#   appear in each other's federation_peers, and the public
#   instance endpoint returns the right shape on both ends.
#
# Phase B, the actual cross-instance Like, is exercised by scenarios 06,
# 07, 09 and 11 on the production path: studio-b shares a post with
# studio-a (aa:Share with its snapshot), studio-a holds it as a received
# post, and studio-a's user Likes it through POST
# /federation/received-posts/{id}/like. Keeping this script Phase-A-only
# keeps the pairing check independent of that path.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
source "${ROOT}/scripts/dogfood/scenarios/lib.sh"

# --- Phase A: pairing + instance round-trip --------------------------------

step "Logging in as admin on both stacks"
login_admin "$A_HOST" "$A_COOKIES"; pass "studio-a admin in"
login_admin "$B_HOST" "$B_COOKIES"; pass "studio-b admin in"

step "Fetching /federation/instance on both stacks"
a_inst=$(api_get "$A_HOST" "$A_COOKIES" "/federation/instance")
b_inst=$(api_get "$B_HOST" "$B_COOKIES" "/federation/instance")
a_fp=$(echo "$a_inst"  | python3 -c 'import sys, json; print(json.load(sys.stdin)["fingerprint"])')
b_fp=$(echo "$b_inst"  | python3 -c 'import sys, json; print(json.load(sys.stdin)["fingerprint"])')
[ -n "$a_fp" ] || fail "studio-a instance endpoint missing fingerprint"
[ -n "$b_fp" ] || fail "studio-b instance endpoint missing fingerprint"
pass "studio-a fingerprint ${a_fp:0:16}…"
pass "studio-b fingerprint ${b_fp:0:16}…"

step "Verifying each peer appears in the other's federation_peers"
a_sees_b=$(docker compose exec -T postgres psql \
    -U artist_alley -d artist_alley -tAc \
    "SELECT count(*) FROM federation_peers
     WHERE instance_url = 'https://studio-b.local:9443' AND enabled = TRUE")
b_sees_a=$(docker compose exec -T postgres-b psql \
    -U artist_alley -d artist_alley -tAc \
    "SELECT count(*) FROM federation_peers
     WHERE instance_url = 'https://studio-a.local:8443' AND enabled = TRUE")
[ "$a_sees_b" -ge 1 ] || fail "studio-a doesn't have studio-b as a peer"
[ "$b_sees_a" -ge 1 ] || fail "studio-b doesn't have studio-a as a peer"
pass "studio-a sees studio-b as peer (enabled)"
pass "studio-b sees studio-a as peer (enabled)"

# --- Phase A done ----------------------------------------------------------

printf '\n%sScenario 01 Phase A PASS%s — pairing + instance endpoints healthy.\n' \
    "$GREEN" "$RESET"
printf '\n%sPhase B (cross-instance Like):%s covered by scenarios 06, 07, 09 and 11,\n' "$YELLOW" "$RESET"
info "which share a post from studio-b, hold it as a received post on studio-a, and"
info "Like it through POST /federation/received-posts/{id}/like."
