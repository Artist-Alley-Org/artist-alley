# shellcheck shell=bash
# scripts/dogfood/scenarios/federation-fixtures.sh: the peer-granted
# received-post fixtures the federation scenarios share (06, 07, 09, 11).
#
# Source after lib.sh. Every step goes through a production surface, as
# the two-instance gates in app/internal/federation/twostack do:
#
#   - a public post is created through the instance's own API (upload with
#     its receipt, asset, post);
#   - it is shared with the peer peer-wide at comment scope through POST
#     /admin/federation/shares, so the origin sends its aa:Share with the
#     post snapshot (conversation-1);
#   - the peer holds it as a received post, and its user Likes it through
#     POST /federation/received-posts/{id}/like, so the peer's own emitter,
#     outbox and delivery worker send the v1 Like to the post's author.
#
# A Like of a received post has no local sensitivity tier, so it is sealed
# to the author's current encryption key or refused (#1525). Keys are
# learned the normal way: the first envelope an actor signs to an instance
# makes it fetch that actor's document, which carries the actor's current
# key (ADR 0105 O4, first-contact adoption). Nothing here writes a peer row,
# a capability or a key.
#
# Rows are only READ through psql, with one exception: ff_fresh_author_on_b
# creates a local account on the test-owned studio-b exactly as the
# twostack gates' userOnB does (a user row, the Base role and an API token
# whose sha256 is stored), so a scenario has an author studio-a has never
# heard from.

# The canonical origins pair.sh pairs (https, as the handshake requires).
A_ORIGIN="https://studio-a.local:8443"
B_ORIGIN="https://studio-b.local:9443"

# psql_a / psql_b <sql>: one statement on studio-a's / studio-b's database,
# unaligned, without headers or command tags; carriage returns removed.
psql_a() { docker compose exec -T postgres psql -v ON_ERROR_STOP=1 -qtA -U artist_alley -d artist_alley -c "$1" | tr -d '\r'; }
psql_b() { docker compose exec -T postgres-b psql -v ON_ERROR_STOP=1 -qtA -U artist_alley -d artist_alley -c "$1" | tr -d '\r'; }

# ff_peer_on_a / ff_peer_on_b: each side's connected, negotiated row for the
# other, by its canonical origin.
ff_peer_on_a() {
    local id
    id=$(psql_a "SELECT id FROM federation_peers WHERE instance_url = '${B_ORIGIN}' AND status = 'connected' AND enabled
                 AND capabilities_negotiated_at IS NOT NULL")
    [ -n "$id" ] || fail "studio-a has no connected, negotiated peer row for ${B_ORIGIN} (run pair.sh)"
    printf '%s' "$id"
}
ff_peer_on_b() {
    local id
    id=$(psql_b "SELECT id FROM federation_peers WHERE instance_url = '${A_ORIGIN}' AND status = 'connected' AND enabled
                 AND capabilities_negotiated_at IS NOT NULL")
    [ -n "$id" ] || fail "studio-b has no connected, negotiated peer row for ${A_ORIGIN} (run pair.sh)"
    printf '%s' "$id"
}

# ff_require_caps <tokens...>: both sides negotiated every token (never set
# here: pair.sh's handshake stores them).
ff_require_caps() {
    local tok
    for tok in "$@"; do
        [ "$(psql_a "SELECT capabilities ? '${tok}' FROM federation_peers WHERE instance_url = '${B_ORIGIN}'")" = "t" ] \
            || fail "studio-a's negotiated intersection with studio-b lacks ${tok}"
        [ "$(psql_b "SELECT capabilities ? '${tok}' FROM federation_peers WHERE instance_url = '${A_ORIGIN}'")" = "t" ] \
            || fail "studio-b's negotiated intersection with studio-a lacks ${tok}"
    done
    pass "both sides negotiated: $*"
}

# ff_auth <cookie jar | API token>: curl arguments for either credential.
ff_auth() {
    case "$1" in
        aa_pat_*) printf '%s\n' -H "Authorization: Bearer $1" ;;
        *)        printf '%s\n' -b "$1" ;;
    esac
}

# ff_png <file>: a valid one-pixel PNG with a random text chunk, so every
# upload has bytes of its own.
ff_png() {
    python3 - "$1" <<'PY'
import secrets, struct, sys, zlib
def chunk(t, d):
    return struct.pack('>I', len(d)) + t + d + struct.pack('>I', zlib.crc32(t + d) & 0xffffffff)
data = (b'\x89PNG\r\n\x1a\n' + chunk(b'IHDR', struct.pack('>IIBBBBB', 1, 1, 8, 2, 0, 0, 0))
        + chunk(b'tEXt', b'dogfood\x00' + secrets.token_hex(8).encode())
        + chunk(b'IDAT', zlib.compress(b'\x00\x99\x33\x66')) + chunk(b'IEND', b''))
open(sys.argv[1], 'wb').write(data)
PY
}

# ff_json <field> <body> [label]: the field of a JSON body, or fail with the
# body (curl exits 0 on an error answer).
ff_json() {
    local v
    v=$(printf '%s' "$2" | python3 -c 'import sys, json; print(json.load(sys.stdin)[sys.argv[1]])' "$1" 2>/dev/null) \
        || fail "${3:-response} has no '$1': $2"
    printf '%s' "$v"
}

# ff_public_post <host> <credential> <title>: a public post with one PNG
# asset, through the instance's API; prints the post id.
ff_public_post() {
    local host="$1" cred="$2" title="$3" png up asset post
    local -a auth
    mapfile -t auth < <(ff_auth "$cred")
    png=$(mktemp)
    ff_png "$png"
    up=$(curl -sk "${auth[@]}" -X POST "${host}/api/v1/storage/objects" \
        -H "Content-Type: application/octet-stream" -H "X-Content-Type: image/png" \
        -H "X-Original-Filename: dogfood.png" --data-binary @"$png")
    rm -f "$png"
    asset=$(curl -sk "${auth[@]}" -X POST "${host}/api/v1/assets" -H "Content-Type: application/json" \
        -d "$(python3 -c 'import json, sys; print(json.dumps({"title": sys.argv[1], "asset_type": 1, "file_hash": sys.argv[2],
            "upload_receipt": sys.argv[3], "file_extension": "png"}))' "$title" "$(ff_json hash "$up" upload)" "$(ff_json upload_receipt "$up" upload)")")
    post=$(curl -sk "${auth[@]}" -X POST "${host}/api/v1/posts" -H "Content-Type: application/json" \
        -d "$(python3 -c 'import json, sys; print(json.dumps({"title": sys.argv[1], "description": "Dogfood scenario post.",
            "visibility": "public", "draft": False, "comments_enabled": True, "members": [{"asset_id": sys.argv[2]}]}))' \
            "$title" "$(ff_json id "$asset" asset)")")
    ff_json id "$post" post
}

# ff_share <host> <cookies> <post id> <peer id>: a peer-wide share at comment
# scope through the admin share API; prints the share id.
ff_share() {
    local body
    body=$(api_post "$1" "$2" "/admin/federation/shares" \
        "$(python3 -c 'import json, sys; print(json.dumps({"object_kind": "post", "object_id": sys.argv[1],
            "peer_id": sys.argv[2], "scope": "comment"}))' "$3" "$4")")
    ff_json id "$body" share
}

# ff_received_on_a <peer on a> <post URI> / ff_received_on_b <peer on b>
# <post URI>: the received post the share produced on that side, waited for.
ff_received_on_a() {
    local id="" _
    for _ in $(seq 1 30); do
        id=$(psql_a "SELECT id FROM federation_received_posts WHERE peer_id = '$1' AND object_uri = '$2'")
        [ -n "$id" ] && break
        sleep 1
    done
    [ -n "$id" ] || fail "studio-a never held the received post $2"
    printf '%s' "$id"
}
ff_received_on_b() {
    local id="" _
    for _ in $(seq 1 30); do
        id=$(psql_b "SELECT id FROM federation_received_posts WHERE peer_id = '$1' AND object_uri = '$2'")
        [ -n "$id" ] && break
        sleep 1
    done
    [ -n "$id" ] || fail "studio-b never held the received post $2"
    printf '%s' "$id"
}

# ff_like <host> <credential> <received post id>: the user's Like through
# POST /federation/received-posts/{id}/like (204).
ff_like() {
    local code
    local -a auth
    mapfile -t auth < <(ff_auth "$2")
    code=$(curl -sk "${auth[@]}" -o /dev/null -w "%{http_code}" -X POST "$1/api/v1/federation/received-posts/$3/like")
    [ "$code" = "204" ] || fail "POST /federation/received-posts/$3/like: HTTP ${code}"
}

# ff_newest_like_a / ff_newest_like_b <actor ref> <post URI>: the activity
# id of that user's newest Like of the post, as the instance recorded it.
ff_newest_like_a() {
    psql_a "SELECT activity_uri FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Like' AND object_uri = '$2'
            ORDER BY created_at DESC, id DESC LIMIT 1"
}
ff_newest_like_b() {
    psql_b "SELECT activity_uri FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Like' AND object_uri = '$2'
            ORDER BY created_at DESC, id DESC LIMIT 1"
}

# ff_user_ref_a / ff_user_ref_b <username>.
ff_user_ref_a() { psql_a "SELECT ref FROM \"user\" WHERE username = '$1'"; }
ff_user_ref_b() { psql_b "SELECT ref FROM \"user\" WHERE username = '$1'"; }

# ff_fresh_author_on_b <name>: a new local account on studio-b, exactly the
# twostack gates' userOnB (user row, Base role, API token); prints
# "<ref> <token> <username>". It has never sent anything to studio-a.
ff_fresh_author_on_b() {
    local name tok hash ref
    name="$1-$(python3 -c 'import secrets; print(secrets.token_hex(3))')"
    tok="aa_pat_$(python3 -c 'import base64, secrets; print(base64.urlsafe_b64encode(secrets.token_bytes(24)).decode().rstrip("="))')"
    hash=$(printf '%s' "$tok" | sha256sum | cut -c1-64)
    ref=$(psql_b "INSERT INTO \"user\" (username, fullname, approved) VALUES ('${name}', 'Dogfood author', 1) RETURNING ref")
    [ -n "$ref" ] || fail "could not create the studio-b author ${name}"
    psql_b "INSERT INTO user_roles (user_ref, role_id) SELECT ${ref}, id FROM roles WHERE name = 'Base'" >/dev/null
    psql_b "INSERT INTO api_tokens (user_ref, name, token_hash) VALUES (${ref}, 'dogfood scenario', decode('${hash}', 'hex'))" >/dev/null
    printf '%s %s %s' "$ref" "$tok" "$name"
}

# ff_key_hex_a / ff_key_hex_b <user ref>: that local user's current X25519
# public key and version, "<hex> <version>".
ff_key_hex_a() { psql_a "SELECT encode(public_key, 'hex') || ' ' || version FROM federation_user_keys WHERE user_ref = $1 AND is_current"; }
ff_key_hex_b() { psql_b "SELECT encode(public_key, 'hex') || ' ' || version FROM federation_user_keys WHERE user_ref = $1 AND is_current"; }

# ff_cached_key_hex_a / ff_cached_key_hex_b <actor URI>: the current key the
# other instance holds for that actor, "<hex> <version>", or "".
ff_cached_key_hex_a() {
    psql_a "SELECT encode(encryption_public_key, 'hex') || ' ' || encryption_public_key_version FROM federation_remote_actors
            WHERE actor_uri = '$1' AND encryption_public_key IS NOT NULL"
}
ff_cached_key_hex_b() {
    psql_b "SELECT encode(encryption_public_key, 'hex') || ' ' || encryption_public_key_version FROM federation_remote_actors
            WHERE actor_uri = '$1' AND encryption_public_key IS NOT NULL"
}
