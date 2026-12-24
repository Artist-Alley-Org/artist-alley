#!/usr/bin/env bash
# scripts/dogfood/scenarios/11-refusal-flip.sh
#
# Scenario 11: the sender's encrypt-or-refuse contract (Phase 1.22.I-g,
# #1525), on two real instances with nothing synthetic: the same peer, the
# same negotiated capabilities, the same peer-wide comment-scope grant, the
# same liker. The only difference between the two halves is whether
# studio-a knows the recipient's current encryption key.
#
# A Like of a received post has no local sensitivity tier (its object is
# on the origin), so studio-a's delivery worker seals it to the post's
# author or refuses it, never sends it in plaintext.
#
#   Part A, refusal (fail-closed). The post's author is a new studio-b
#           account that has never sent anything to studio-a; studio-b's
#           admin grants the post. studio-a therefore holds no key for the
#           author. Its admin's Like is refused: the outbox row ends
#           refused with encryption_required_but_unavailable, a
#           federation.emission.refused audit fires, and no envelope
#           reaches studio-b.
#
#   Part B, the permitted counterpart. A post by studio-b's admin, whose
#           current key studio-a learned at first contact (the aa:Share
#           the admin signed, ADR 0105 O4), is liked the same way: the Like
#           is sealed and sent, studio-b processes it, the Like row lands,
#           and no further refusal is audited.
#
# Neither half overrides a capability, a key or a tier: the refusal is the
# product's own answer to a missing recipient key.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
source "${ROOT}/scripts/dogfood/scenarios/lib.sh"
source "${ROOT}/scripts/dogfood/scenarios/federation-fixtures.sh"

step "Logging in as admin on both stacks"
login_admin "$A_HOST" "$A_COOKIES"; pass "studio-a admin in"
login_admin "$B_HOST" "$B_COOKIES"; pass "studio-b admin in"

step "Setting up fixtures (one post by a new studio-b author, one by studio-b's admin)"
suffix=$(python3 -c 'import secrets; print(secrets.token_hex(4))')
peer_a=$(ff_peer_on_a)
peer_b=$(ff_peer_on_b)
ff_require_caps conversation-1 share-lifecycle-1 e2e-encrypted nacl-box x25519
admin_ref=$(ff_user_ref_a admin)
[ -n "$admin_ref" ] || fail "studio-a admin user not found"
actor_uri="$(studio_a_actor_uri admin)"
assert_actor_bound_to_peer "$actor_uri"

read -r author_ref author_tok author_name <<<"$(ff_fresh_author_on_b "s11author")"
author_uri="${B_ORIGIN}/users/${author_name}"
pass "studio-b author ${author_uri} (ref ${author_ref})"
unknown_post=$(ff_public_post "$B_HOST" "$author_tok" "Scenario 11 unknown-key post ${suffix}")
known_post=$(ff_public_post "$B_HOST" "$B_COOKIES" "Scenario 11 known-key post ${suffix}")
unknown_uri="${B_ORIGIN}/posts/${unknown_post}"
known_uri="${B_ORIGIN}/posts/${known_post}"
ff_share "$B_HOST" "$B_COOKIES" "$unknown_post" "$peer_b" >/dev/null
ff_share "$B_HOST" "$B_COOKIES" "$known_post" "$peer_b" >/dev/null
unknown_received=$(ff_received_on_a "$peer_a" "$unknown_uri")
known_received=$(ff_received_on_a "$peer_a" "$known_uri")
pass "studio-a holds both received posts"

[ -z "$(ff_cached_key_hex_a "$author_uri")" ] || fail "studio-a already holds a key for the new author ${author_uri}"
pass "studio-a holds no key for ${author_uri} (it never contacted that actor)"
[ "$(ff_cached_key_hex_a "${B_ORIGIN}/users/admin")" = "$(ff_key_hex_b "$(ff_user_ref_b admin)")" ] \
    || fail "studio-a does not hold studio-b's admin's current key"
pass "studio-a holds studio-b's admin's current key (learned at first contact)"

refused_count() {
    psql_a "SELECT count(*) FROM audit_events WHERE event_type = 'federation.emission.refused' AND metadata->>'peer_id' = '${peer_a}'"
}
# outbox_of <activity uri>: the outbox row id of that activity on studio-a.
outbox_of() {
    local id="" _
    for _ in $(seq 1 15); do
        id=$(psql_a "SELECT o.id FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = '$1'")
        [ -n "$id" ] && break
        sleep 1
    done
    [ -n "$id" ] || fail "studio-a queued no outbox row for $1"
    printf '%s' "$id"
}

# --- Part A: the recipient's key is unknown: refused ------------------

step "Part A: Like of a post whose author studio-a holds no key for (expect refusal)"
audit_before_refused=$(refused_count)
info "before refused count: ${audit_before_refused}"
ff_like "$A_HOST" "$A_COOKIES" "$unknown_received"
refused_activity=$(ff_newest_like_a "$admin_ref" "$unknown_uri")
[ -n "$refused_activity" ] || fail "studio-a recorded no Like of ${unknown_uri}"
refused_outbox_id=$(outbox_of "$refused_activity")

step "Polling studio-a's outbox row for the refusal terminal state"
wait_for "studio-a outbox row for the unknown-key author transitions to refused" 15 "
    status=\$(psql_a \"SELECT status FROM federation_outbox WHERE id = '${refused_outbox_id}'\")
    [ \"\$status\" = 'refused' ]
"
refused_reason=$(psql_a "SELECT refused_reason FROM federation_outbox WHERE id = '${refused_outbox_id}'")
[ "$refused_reason" = "encryption_required_but_unavailable" ] \
    || fail "refused_reason: got '${refused_reason}' want 'encryption_required_but_unavailable'"
[ "$(psql_a "SELECT was_encrypted FROM federation_outbox WHERE id = '${refused_outbox_id}'")" = "f" ] \
    || fail "the refused row claims it was encrypted"
pass "studio-a outbox row: status=refused, reason=encryption_required_but_unavailable"
refused_delta=$(( $(refused_count) - audit_before_refused ))
[ "$refused_delta" -ge 1 ] || fail "federation.emission.refused audit did not fire (delta=${refused_delta})"
pass "studio-a fired federation.emission.refused (delta=${refused_delta})"

step "Confirming studio-b's inbox saw NO envelope for the refused activity"
b_inbox_count=$(psql_b "SELECT count(*) FROM federation_inbox WHERE activity_uri = '${refused_activity}'")
[ "$b_inbox_count" = "0" ] || fail "studio-b unexpectedly received the refused envelope (count=${b_inbox_count})"
[ "$(psql_b "SELECT count(*) FROM likes WHERE target_kind = 'post' AND target_id = '${unknown_post}'")" = "0" ] \
    || fail "studio-b holds a Like of the refused post"
pass "studio-b inbox: 0 rows for the refused activity (no envelope dispatched)"

# --- Part B: the recipient's key is known: sealed and delivered -------

step "Part B: Like of a post whose author's key studio-a learned (expect sealed dispatch)"
ff_like "$A_HOST" "$A_COOKIES" "$known_received"
sent_activity=$(ff_newest_like_a "$admin_ref" "$known_uri")
[ -n "$sent_activity" ] || fail "studio-a recorded no Like of ${known_uri}"
sent_outbox_id=$(outbox_of "$sent_activity")

step "Polling studio-a's outbox row for the sent terminal state"
wait_for "studio-a known-key outbox row transitions to sent" 15 "
    status=\$(psql_a \"SELECT status FROM federation_outbox WHERE id = '${sent_outbox_id}'\")
    [ \"\$status\" = 'sent' ]
"
[ "$(psql_a "SELECT was_encrypted FROM federation_outbox WHERE id = '${sent_outbox_id}'")" = "t" ] \
    || fail "the delivered Like was not sealed"
pass "studio-a outbox row: sent, was_encrypted=true (sealed to the author)"

step "Confirming studio-b RECEIVED and applied the Like"
wait_for "studio-b processed the known-key Like" 10 "
    [ \"\$(psql_b \"SELECT count(*) FROM federation_inbox WHERE activity_uri = '${sent_activity}' AND status = 'processed'\")\" = '1' ]
"
[ "$(psql_b "SELECT count(*) FROM likes WHERE target_kind = 'post' AND target_id = '${known_post}' AND actor_uri = '${actor_uri}' AND peer_id = '${peer_b}'")" = "1" ] \
    || fail "studio-b holds no Like row for the known-key post"
pass "studio-b inbox processed the Like and the Like row landed"

step "Confirming NO additional refused audit fired during Part B"
audit_after_part_b=$(refused_count)
[ "$audit_after_part_b" = "$(( audit_before_refused + refused_delta ))" ] \
    || fail "an extra federation.emission.refused fired during Part B (${audit_before_refused} + ${refused_delta} -> ${audit_after_part_b})"
pass "no extra refusal during Part B"

# --- machine-readable result ---------------------------------------------

if [ -n "${DOGFOOD_REPORT_PATH:-}" ]; then
    python3 -c "
import json
print(json.dumps({
    'scenario':             '11-refusal-flip',
    'pass':                 True,
    'refused_activity':     '${refused_activity}',
    'refused_reason':       '${refused_reason}',
    'refused_audit_delta':  ${refused_delta},
    'sent_activity':        '${sent_activity}',
    'sent_was_encrypted':   True,
}))" >> "$DOGFOOD_REPORT_PATH"
fi
