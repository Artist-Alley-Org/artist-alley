#!/usr/bin/env bash
# scripts/dogfood/scenarios/07-encryption-key-distribution.sh
#
# Scenario 07: cross-instance encryption-key distribution (Phase
# 1.22.I-c, ADR 0105 O4).
#
# Reuses scenario 06's production path: studio-b's admin shares a public
# post with studio-a, studio-a's admin Likes the received post through
# studio-a's API, and studio-a's delivery worker carries the sealed
# envelope to studio-b. Then asserts that studio-b observed the actor's
# CURRENT advertised key the normal way (first contact with the actor's
# document, and the envelope's own aa:encryptionPublicKey block):
#
#   1. studio-b's federation_remote_actors row for studio-a's actor URI
#      carries a 32-byte encryption_public_key with version >= 1;
#   2. those bytes and that version are exactly studio-a's current
#      federation_user_keys row for the actor (nothing was taught by SQL);
#   3. studio-b recorded federation.remote_actor.key_updated for the actor
#      (on its first observation; a re-run against the same stack keeps
#      the first one).
#
# Idempotency: each run mints a fresh post and Like.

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
ff_require_caps conversation-1 share-lifecycle-1 e2e-encrypted nacl-box x25519

admin_ref=$(ff_user_ref_a admin)
[ -n "$admin_ref" ] || fail "studio-a admin user not found"
# Confirm studio-a's admin has a current X25519 keypair from 1.22.I-b. If
# not, no key can be advertised and this scenario cannot pass: make that
# diagnostic explicit before the wire test starts.
a_key=$(ff_key_hex_a "$admin_ref")
[ "${#a_key}" -gt 64 ] || fail "studio-a admin has no current federation_user_keys row: was 1.22.I-b applied?"
pass "studio-a admin has a 32-byte X25519 public key (version ${a_key#* })"

# #1526: the actor URI must be studio-a's canonical origin.
actor_uri="$(studio_a_actor_uri admin)"
assert_actor_bound_to_peer "$actor_uri"

# studio-b's pre-state for the actor, to show "no key" -> "key" (or the
# same current key on a re-run).
pre=$(ff_cached_key_hex_b "$actor_uri")
pre_keylen=0; [ -n "$pre" ] && pre_keylen=32
info "studio-b pre-state: encryption_public_key length = ${pre_keylen}"

post_id=$(ff_public_post "$B_HOST" "$B_COOKIES" "Scenario 07 fixture ${suffix}")
post_uri="${B_ORIGIN}/posts/${post_id}"
ff_share "$B_HOST" "$B_COOKIES" "$post_id" "$peer_b" >/dev/null
received=$(ff_received_on_a "$peer_a" "$post_uri")
pass "studio-a holds the received post id=${received}"

step "Liking the received post through studio-a's API"
start_ts=$(date +%s%3N)
ff_like "$A_HOST" "$A_COOKIES" "$received"
activity_uri=$(ff_newest_like_a "$admin_ref" "$post_uri")
[ -n "$activity_uri" ] || fail "studio-a recorded no Like of ${post_uri}"

# --- assert delivery + encryption-key landed on studio-b ------------------

step "Polling studio-b for the inbound activity + encryption key"
wait_for "studio-b processed the activity AND has encryption_public_key for the actor" 30 "
    inbox_ok=\$(psql_b \"SELECT count(*) FROM federation_inbox
        WHERE activity_uri = '${activity_uri}' AND status = 'processed'\")
    key_len=\$(psql_b \"SELECT COALESCE(octet_length(encryption_public_key), 0) FROM federation_remote_actors
        WHERE actor_uri = '${actor_uri}'\")
    [ \"\$inbox_ok\" -ge 1 ] && [ \"\$key_len\" = '32' ]
"
elapsed_ms=$(( $(date +%s%3N) - start_ts ))
pass "studio-b processed + persisted the encryption key (${elapsed_ms}ms wall)"

post_version=$(psql_b "SELECT encryption_public_key_version FROM federation_remote_actors WHERE actor_uri = '${actor_uri}'")
[ "$post_version" -ge 1 ] 2>/dev/null || fail "encryption_public_key_version = ${post_version}, want >= 1"
cached=$(ff_cached_key_hex_b "$actor_uri")
[ "$cached" = "$a_key" ] \
    || fail "studio-b holds key version ${cached#* } for ${actor_uri}, not studio-a's current key (version ${a_key#* }, same bytes required)"
pass "studio-b holds exactly studio-a's current key for the actor: 32 bytes, version=${post_version}"

# --- assert audit event fired (first-time observation) -------------------

step "Verifying federation.remote_actor.key_updated audit fired on studio-b"
audit_count=$(psql_b "SELECT count(*) FROM audit_events
    WHERE event_type = 'federation.remote_actor.key_updated' AND metadata->>'actor_uri' = '${actor_uri}'")
[ "$audit_count" -ge 1 ] || fail "studio-b recorded no federation.remote_actor.key_updated for ${actor_uri}"
pass "studio-b audit log has key_updated row (count=${audit_count})"

# --- machine-readable result ---------------------------------------------

if [ -n "${DOGFOOD_REPORT_PATH:-}" ]; then
    python3 -c "
import json
print(json.dumps({
    'scenario':       '07-encryption-key-distribution',
    'pass':           True,
    'dispatch_ms':    ${elapsed_ms},
    'activity_uri':   '${activity_uri}',
    'pre_keylen':     ${pre_keylen},
    'post_keylen':    32,
    'post_version':   ${post_version},
    'audit_rows':     ${audit_count},
}))" >> "$DOGFOOD_REPORT_PATH"
fi
