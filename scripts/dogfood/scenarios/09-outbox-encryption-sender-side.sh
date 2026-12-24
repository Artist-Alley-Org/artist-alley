#!/usr/bin/env bash
# scripts/dogfood/scenarios/09-outbox-encryption-sender-side.sh
#
# Scenario 09: full cross-instance sealed dispatch.
#
# The 1.22.I arc end to end across studio-a and studio-b with NO
# capability override and NO key priming: per-user X25519 keypairs (I-b),
# the negotiated nacl-box capability (I-d, stored by pair.sh's handshake),
# sealing in the sender's outbox delivery worker (I-e) and opening in the
# receiver's inbox dispatcher (I-f).
#
# Keys are learned the normal way (ADR 0105 O4): studio-b's admin shares a
# public post with studio-a, and studio-a's first contact with that actor
# (the aa:Share) fetches the actor's document, whose current key studio-a
# adopts. studio-a's admin then Likes the received post through studio-a's
# API. A received-post Like has no local tier, so the worker seals it to
# the post's author or refuses it: it must go sealed.
#
# # What it proves
#
#   1. studio-a holds studio-b's admin's CURRENT key (the bytes and the
#      version of studio-b's own row), learned at first contact.
#   2. studio-a's outbox sealed the Like (was_encrypted=true, a
#      federation.emission.encrypted audit row).
#   3. studio-b's inbox received the sealed envelope, opened it
#      (was_encrypted=true, decrypted_with_key_version set, a
#      federation.inbox.decrypted audit row), dispatched it to the Like
#      handler, and the Like row exists on studio-b's post: the sealed
#      delivery read back on both sides.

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

# --- Phase A: the negotiated capability set, never written here ---------

step "Confirming the handshake negotiated nacl-box on both sides (no backfill)"
ff_require_caps conversation-1 share-lifecycle-1 e2e-encrypted nacl-box x25519

admin_ref=$(ff_user_ref_a admin)
b_admin_ref=$(ff_user_ref_b admin)
[ -n "$admin_ref" ] && [ -n "$b_admin_ref" ] || fail "an admin user is missing"
a_key=$(ff_key_hex_a "$admin_ref"); b_key=$(ff_key_hex_b "$b_admin_ref")
[ "${#a_key}" -gt 64 ] || fail "studio-a admin has no current keypair (I-b not bootstrapped)"
[ "${#b_key}" -gt 64 ] || fail "studio-b admin has no current keypair (I-b not bootstrapped)"
pass "both admins hold a current 32-byte X25519 key"

# #1526: the actor URI must be studio-a's canonical origin.
actor_uri="$(studio_a_actor_uri admin)"
assert_actor_bound_to_peer "$actor_uri"
b_admin_actor_uri="${B_ORIGIN}/users/admin"

# --- Phase B: studio-b shares; studio-a learns the author's key ---------

step "studio-b's admin shares a public post; studio-a learns the author's key at first contact"
post_id=$(ff_public_post "$B_HOST" "$B_COOKIES" "Scenario 09 fixture ${suffix}")
post_uri="${B_ORIGIN}/posts/${post_id}"
ff_share "$B_HOST" "$B_COOKIES" "$post_id" "$peer_b" >/dev/null
received=$(ff_received_on_a "$peer_a" "$post_uri")
pass "studio-a holds the received post id=${received}"
cached=$(ff_cached_key_hex_a "$b_admin_actor_uri")
[ "$cached" = "$b_key" ] \
    || fail "studio-a's key for ${b_admin_actor_uri} is '${cached#* }', not studio-b's current key (version ${b_key#* }, same bytes required)"
pass "studio-a holds studio-b's admin's current key (version ${b_key#* })"

step "Capturing audit baselines"
a_audit_before=$(psql_a "SELECT count(*) FROM audit_events
    WHERE event_type = 'federation.emission.encrypted' AND metadata->>'peer_id' = '${peer_a}'")
b_audit_before=$(psql_b "SELECT count(*) FROM audit_events WHERE event_type = 'federation.inbox.decrypted'")

# --- Phase C: the Like, sealed by studio-a's own worker ----------------

step "Liking the received post through studio-a's API"
ff_like "$A_HOST" "$A_COOKIES" "$received"
activity_uri=$(ff_newest_like_a "$admin_ref" "$post_uri")
[ -n "$activity_uri" ] || fail "studio-a recorded no Like of ${post_uri}"
outbox_id=$(psql_a "SELECT o.id FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
    WHERE a.activity_uri = '${activity_uri}'")
for _ in $(seq 1 15); do
    [ -n "$outbox_id" ] && break
    sleep 1
    outbox_id=$(psql_a "SELECT o.id FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
        WHERE a.activity_uri = '${activity_uri}'")
done
[ -n "$outbox_id" ] || fail "studio-a queued no outbox row for ${activity_uri}"

step "Polling studio-a's outbox row for the sealed-dispatch result"
wait_for "studio-a outbox row transitions to sent" 15 "
    status=\$(psql_a \"SELECT status FROM federation_outbox WHERE id = '${outbox_id}'\")
    [ \"\$status\" = 'sent' ]
"
was_encrypted=$(psql_a "SELECT was_encrypted FROM federation_outbox WHERE id = '${outbox_id}'")
[ "$was_encrypted" = "t" ] || fail "studio-a outbox row was_encrypted=${was_encrypted}, want true (the encryption branch did NOT fire)"
pass "studio-a outbox row: was_encrypted=true"
a_audit_after=$(psql_a "SELECT count(*) FROM audit_events
    WHERE event_type = 'federation.emission.encrypted' AND metadata->>'peer_id' = '${peer_a}'")
a_delta=$(( a_audit_after - a_audit_before ))
[ "$a_delta" -ge 1 ] || fail "federation.emission.encrypted audit did not fire (delta=${a_delta})"
pass "studio-a fired federation.emission.encrypted (delta=${a_delta})"

# --- Phase D: receiver-side read-back ----------------------------------

step "Polling studio-b's federation_inbox row for the decrypt + dispatch"
# Inline poll loop (not lib.sh's wait_for, which exits): on a timeout the
# diagnostics below run before the failure.
inbox_ok=0
for _ in $(seq 1 30); do
    if [ "$(psql_b "SELECT status FROM federation_inbox WHERE activity_uri = '${activity_uri}'" 2>/dev/null)" = "processed" ]; then
        inbox_ok=1
        break
    fi
    sleep 1
done
if [ "$inbox_ok" != "1" ]; then
    out_state=$(psql_a "SELECT status || ' attempts=' || attempts || ' err=' || left(coalesce(last_error,''), 80)
        FROM federation_outbox WHERE id = '${outbox_id}'" 2>&1 | tail -1)
    in_state=$(psql_b "SELECT coalesce(status,'<no row>') || ' reject=' || coalesce(reject_reason,'-') ||
        ' was_enc=' || coalesce(was_encrypted::text,'-') || ' err=' || left(coalesce(last_error,''), 80)
        FROM federation_inbox WHERE activity_uri = '${activity_uri}'" 2>&1 | tail -1)
    echo "DIAG outbox: ${out_state:-<query failed>}"
    echo "DIAG inbox:  ${in_state:-<query failed or no row>}"
    echo "DIAG app-b:  $(docker compose logs --tail=1 --no-log-prefix app-b 2>&1 | tail -1 | cut -c1-160)"
    fail "studio-b inbox row never reached processed (see DIAG lines above)"
fi
[ "$(psql_b "SELECT was_encrypted FROM federation_inbox WHERE activity_uri = '${activity_uri}'")" = "t" ] \
    || fail "studio-b inbox row was_encrypted is not true"
pass "studio-b inbox row: was_encrypted=true"
b_decrypted_with=$(psql_b "SELECT decrypted_with_key_version FROM federation_inbox WHERE activity_uri = '${activity_uri}'")
[ -n "$b_decrypted_with" ] || fail "studio-b inbox row decrypted_with_key_version is NULL: the decrypt branch didn't run"
pass "studio-b inbox row: decrypted_with_key_version=${b_decrypted_with}"
b_audit_after=$(psql_b "SELECT count(*) FROM audit_events WHERE event_type = 'federation.inbox.decrypted'")
b_delta=$(( b_audit_after - b_audit_before ))
[ "$b_delta" -ge 1 ] || fail "federation.inbox.decrypted audit did not fire on studio-b (delta=${b_delta})"
pass "studio-b fired federation.inbox.decrypted (delta=${b_delta})"

# --- Phase E: domain-write assertion (the Like landed) ----------------

step "Confirming the Like reached the studio-b posts table"
like_count=$(psql_b "SELECT count(*) FROM likes
    WHERE target_kind = 'post' AND target_id = '${post_id}' AND actor_uri = '${actor_uri}' AND peer_id = '${peer_b}'")
[ "$like_count" = "1" ] || fail "expected 1 remote like row on studio-b, got ${like_count}"
pass "studio-b likes row exists: full sealed pipeline succeeded"

# --- Report -----------------------------------------------------------

if [ -n "${DOGFOOD_REPORT_PATH:-}" ]; then
    python3 -c "
import json
print(json.dumps({
    'scenario':                  '09-outbox-encryption-sender-side',
    'pass':                      True,
    'activity_uri':              '${activity_uri}',
    'outbox_id':                 '${outbox_id}',
    'sender_was_encrypted':      True,
    'sender_audit_delta':        ${a_delta},
    'receiver_was_encrypted':    True,
    'receiver_decrypted_with':   '${b_decrypted_with}',
    'receiver_audit_delta':      ${b_delta},
    'like_landed':               True,
}))" >> "$DOGFOOD_REPORT_PATH"
fi
