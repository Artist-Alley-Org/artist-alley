#!/usr/bin/env bash
# scripts/dogfood/scenarios/06-wire-dispatch.sh
#
# Wire dispatch, end to end through production paths: studio-b's admin
# shares a public post with studio-a (peer-wide, comment scope); studio-a
# holds it as a received post; studio-a's admin Likes it through
# POST /federation/received-posts/{id}/like. Asserts that studio-a's own
# outbox and delivery worker signed and sent the Like, that studio-b's
# inbox processed it as a `Like`, and that the Like row landed on
# studio-b's post, bound to the peer and the actor.
#
# Why: this is the WIRE the dogfood week exercises: envelope construction,
# per-actor HTTP signature, sealing, transport, inbox classification,
# LikeHandler dispatch and the federation_inbox row. Nothing is staged by
# SQL: the activity, its outbox row, its tier and its keys are the
# product's own (a received-post Like is sealed to its author; studio-a
# learned that key at its first contact with studio-b's admin, from the
# aa:Share).
#
# Idempotency: each run creates a fresh post, so a re-run always measures
# a fresh dispatch.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
source "${ROOT}/scripts/dogfood/scenarios/lib.sh"
source "${ROOT}/scripts/dogfood/scenarios/federation-fixtures.sh"

step "Logging in as admin on both stacks"
login_admin "$A_HOST" "$A_COOKIES"; pass "studio-a admin in"
login_admin "$B_HOST" "$B_COOKIES"; pass "studio-b admin in"

step "Setting up fixtures"
suffix=$(python3 -c 'import secrets; print(secrets.token_hex(4))')
peer_a=$(ff_peer_on_a)
peer_b=$(ff_peer_on_b)
ff_require_caps conversation-1 share-lifecycle-1

# #1526: the actor URI must be studio-a's canonical origin (its
# site.base_url, which is how studio-b paired it); checked before
# anything is sent.
actor_uri="$(studio_a_actor_uri admin)"
assert_actor_bound_to_peer "$actor_uri"
admin_ref=$(ff_user_ref_a admin)
[ -n "$admin_ref" ] || fail "studio-a admin user not found"

post_id=$(ff_public_post "$B_HOST" "$B_COOKIES" "Scenario 06 fixture ${suffix}")
post_uri="${B_ORIGIN}/posts/${post_id}"
pass "studio-b public post ${post_uri}"
ff_share "$B_HOST" "$B_COOKIES" "$post_id" "$peer_b" >/dev/null
received=$(ff_received_on_a "$peer_a" "$post_uri")
pass "studio-a holds the received post id=${received}"

# --- like through studio-a's API -------------------------------------------

step "Liking the received post through studio-a's API"
start_ts=$(date +%s%3N)
ff_like "$A_HOST" "$A_COOKIES" "$received"
activity_uri=$(ff_newest_like_a "$admin_ref" "$post_uri")
[ -n "$activity_uri" ] || fail "studio-a recorded no Like of ${post_uri}"
pass "studio-a recorded ${activity_uri}"

# --- assert delivery + inbox processing -----------------------------------

step "Polling studio-b inbox for the Like (sub-1s p99 target)"
wait_for "studio-b processed Like with activity_uri=${activity_uri}" 30 "
    count=\$(psql_b \"SELECT count(*) FROM federation_inbox
        WHERE activity_uri = '${activity_uri}' AND status = 'processed'\")
    [ \"\$count\" -ge 1 ]
"
elapsed_ms=$(( $(date +%s%3N) - start_ts ))
pass "studio-b processed the Like (${elapsed_ms}ms wall)"

# --- assert the Like row landed on the social side -----------------------

step "Verifying the Like row was inserted on studio-b"
like_count=$(psql_b "SELECT count(*) FROM likes
    WHERE target_kind = 'post' AND target_id = '${post_id}'
      AND peer_id = '${peer_b}' AND actor_uri = '${actor_uri}'")
if [ "$like_count" = "1" ]; then
    pass "studio-b.likes has the federated row (peer_id + actor_uri set)"
else
    fail "expected 1 Like row on studio-b's post from ${actor_uri} under peer ${peer_b}, got ${like_count}"
fi

# --- assert outbox marked delivered --------------------------------------

step "Verifying studio-a outbox row marked sent"
wait_for "studio-a outbox row for ${activity_uri} is sent" 10 "
    out_status=\$(psql_a \"SELECT string_agg(o.status, ',') FROM federation_outbox o
        JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = '${activity_uri}'\")
    [ \"\$out_status\" = 'sent' ]
"
pass "studio-a outbox status = sent (one row, to studio-b)"

# --- machine-readable result ---------------------------------------------

if [ -n "${DOGFOOD_REPORT_PATH:-}" ]; then
    python3 -c "
import json
print(json.dumps({
    'scenario': '06-wire-dispatch',
    'pass': True,
    'dispatch_ms': ${elapsed_ms},
    'activity_uri': '${activity_uri}',
    'post_id': '${post_id}',
    'outbox_status': 'sent',
}))" >> "$DOGFOOD_REPORT_PATH"
fi

printf '\n%sScenario 06 PASS%s: production dispatch end-to-end in %sms.\n' \
    "$GREEN" "$RESET" "$elapsed_ms"
