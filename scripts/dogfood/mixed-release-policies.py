#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 Kenneth Blossom
"""The mixed-release sharing policy check (#1794), driven by
scripts/dogfood/run-mixed-release-policies.sh. Not meant to be run alone.

Two fresh instances: studio-a runs the candidate (with sharing policies),
studio-b runs the previous release (v0.12.0 by default, which has none).
Every step drives each instance through its own API as its bootstrap
admin. What studio-b holds is read the way TestTwoStack_SharingPolicy
reads it in-process: its received posts and received assets through its
own API, and its inbound grant record (no release has an API that lists
it) through a read-only database session (default_transaction_read_only),
so nothing is written into studio-b's database by the check. Nothing
tells studio-b that a policy exists: on the wire the shares are ordinary
(ADR 0111 decision 9).

Phase `origins` signs in on both and sets each site.base_url to its https
origin; the runner then restarts both apps. Phase `check` runs the steps:

 1. pairing initiated from studio-b, accepted on studio-a; both records
    connected, with the same stored intersection holding
    share-lifecycle-1. Both records are removed again through the API;
 2. pairing initiated from studio-a, accepted on studio-b, checked the
    same way. The rest runs on this pairing;
 3. a library on studio-a: public, team-tier, restricted and embargoed
    assets, a public post, a public post carrying the restricted asset and
    an org-only post. The three tiers other than public are the one
    database write of the check (studio-a's own fixture, labelled): no API
    sets an asset's tier;
 4. a library policy with original files: studio-b's live inbound grants
    from studio-a's admin equal studio-a's preview count, for assets and
    for posts; the public post is in studio-b's received posts; studio-b
    fetched and verified each original (its received asset records are
    complete, and a public one's original downloads byte for byte); no
    grant of any state names the restricted or embargoed asset, or the
    two posts a policy never shares;
 5. revoking one policy-made share makes an exclusion: studio-b's grant
    ends, and the full pass of the next step does not grant it again;
 6. a scope edit re-issues every share: at every sample studio-b holds
    exactly one live grant for each object, and each old grant ends as
    superseded;
 7. revoking the policy ends every grant it made, and the received post
    leaves studio-b's list;
 8. a rule policy with two includes and an exclude: of three assets, the
    one matching both includes and not the exclude is granted, the one
    failing an include and the one the exclude matches are not; then a
    value change takes it out of the rule and its grant ends;
 9. two overlapping policies of one grantor (a team policy and a rule)
    cover one asset: studio-b holds one live grant; revoking one policy
    re-issues it (it stays granted, with no gap), revoking the second ends
    it;
10. one manual post share from studio-b arrives on studio-a, as before.

A JSON report of every count and identity goes to MR_REPORT.
"""

import hashlib
import http.cookiejar
import json
import os
import secrets
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.request
import zlib

A_URL = "https://studio-a.local:8443"
B_URL = "https://studio-b.local:9443"
ADMIN = ("admin", "ArtistAlleyMogul")
SLC = "share-lifecycle-1"

REPORT = {"steps": {}}


def log(msg):
    print(msg, flush=True)


def fail(msg):
    print(f"FAIL: {msg}", file=sys.stderr, flush=True)
    write_report(False)
    sys.exit(1)


def write_report(passed):
    REPORT["passed"] = passed
    path = os.environ.get("MR_REPORT")
    if path:
        with open(path, "w", encoding="utf-8") as f:
            json.dump(REPORT, f, indent=2, sort_keys=True)


def docker_env():
    env = {}
    for line in os.environ.get("MR_DOCKER_ENV", "").splitlines():
        if "=" in line:
            k, v = line.split("=", 1)
            env[k] = v
    return env


class API:
    """One instance's API, signed in as its admin (a session cookie)."""

    def __init__(self, name, base):
        self.name = name
        self.base = base.rstrip("/")
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar))

    def call(self, method, path, body=None, raw=None, headers=None, want=None):
        url = self.base + "/api/v1" + path if not path.startswith("/healthz") else self.base + path
        data, hdrs = None, dict(headers or {})
        if raw is not None:
            data = raw
        elif body is not None:
            data = json.dumps(body).encode()
            hdrs["Content-Type"] = "application/json"
        req = urllib.request.Request(url, data=data, method=method, headers=hdrs)
        try:
            with self.opener.open(req, timeout=60) as r:
                status, payload = r.status, r.read()
        except urllib.error.HTTPError as e:
            status, payload = e.code, e.read()
        except (urllib.error.URLError, ConnectionError, TimeoutError) as e:
            status, payload = 0, str(e).encode()
        if want is not None and status not in want:
            fail(f"{self.name} {method} {path} answered {status}: {payload[:400]!r}")
        try:
            return status, json.loads(payload) if payload else None
        except ValueError:
            return status, payload

    def get(self, path, want=(200,)):
        return self.call("GET", path, want=want)[1]

    def login(self):
        st, _ = self.call("POST", "/auth/login", {"username": ADMIN[0], "password": ADMIN[1]})
        return st == 200


class ReadOnlyPG:
    """A long-lived psql session in a read-only transaction mode: every
    statement it runs is refused if it would write."""

    SEP = "\x1f"
    END = "__mixed_release_end__"

    def __init__(self, container, read_only=True):
        cmd = ["docker", "exec", "-i"]
        if read_only:
            cmd += ["-e", "PGOPTIONS=-c default_transaction_read_only=on"]
        cmd += [container, "psql", "-U", "artist_alley", "-d", "artist_alley", "-qtAX",
                "-v", "ON_ERROR_STOP=1", "-F", self.SEP]
        self.p = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                  text=True, env=docker_env(), bufsize=1)

    def rows(self, sql):
        self.p.stdin.write(sql.strip().rstrip(";") + ";\n\\echo " + self.END + "\n")
        self.p.stdin.flush()
        out = []
        while True:
            line = self.p.stdout.readline()
            if line == "":
                fail(f"psql ended: {self.p.stderr.read()}")
            line = line.rstrip("\n")
            if line == self.END:
                return out
            out.append(line.split(self.SEP))

    def value(self, sql):
        r = self.rows(sql)
        return r[0][0] if r and r[0] else None


def q(s):
    """A SQL string literal (the check builds only its own literals)."""
    return "'" + str(s).replace("'", "''") + "'"


def wait(what, probe, timeout=240, every=0.5):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        ok, last = probe()
        if ok:
            return last
        time.sleep(every)
    fail(f"{what}: still {last!r} after {timeout}s")


def png_bytes():
    """A small, valid PNG with random pixels, so every asset is distinct."""
    w = h = 48
    raw = b"".join(b"\x00" + secrets.token_bytes(w * 3) for _ in range(h))

    def chunk(kind, data):
        c = struct.pack(">I", len(data)) + kind + data
        return c + struct.pack(">I", zlib.crc32(kind + data) & 0xFFFFFFFF)

    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(raw)) + chunk(b"IEND", b""))


def new_asset(api, title, team_id=None):
    body = png_bytes()
    _, up = api.call("POST", "/storage/objects", raw=body, want=(201,), headers={
        "Content-Type": "application/octet-stream", "X-Content-Type": "image/png",
        "X-Original-Filename": title.lower().replace(" ", "-") + ".png"})
    req = {"title": title, "asset_type": 1, "file_hash": up["hash"], "upload_receipt": up["upload_receipt"],
           "file_extension": "png"}
    if team_id:
        req["team_id"] = team_id
    _, a = api.call("POST", "/assets", req, want=(201,))
    return {"id": a["id"], "title": title, "sha256": hashlib.sha256(body).hexdigest()}


def new_post(api, title, visibility, asset_id):
    _, p = api.call("POST", "/posts", {"title": title, "description": "Mixed-release check.", "visibility": visibility,
                                       "draft": False, "comments_enabled": True, "members": [{"asset_id": asset_id}]},
                    want=(201,))
    return {"id": p["id"], "title": title}


# --- the instances ----------------------------------------------------------

A = API("studio-a", os.environ["MR_A_API"])
B = API("studio-b", os.environ["MR_B_API"])


def up_and_signed_in(api):
    wait(f"{api.name} /healthz", lambda: (api.call("GET", "/healthz")[0] == 200, "down"), timeout=240, every=1)
    wait(f"{api.name} admin sign-in", lambda: (api.login(), "refused"), timeout=120, every=1)


def phase_origins():
    for api, origin in ((A, A_URL), (B, B_URL)):
        up_and_signed_in(api)
        site = api.get("/admin/system/site")
        api.call("PATCH", "/admin/system/site", {"name": site["name"], "base_url": origin}, want=(200, 204))
        log(f"{api.name}: site.base_url = {origin}")


# --- pairing -----------------------------------------------------------------

def peer_on(api, url):
    for p in api.get("/admin/federation/peers").get("items", []):
        if p["instance_url"] == url:
            return p
    return None


def stored_caps(pg, url):
    return sorted(r[0] for r in pg.rows(
        f"SELECT t FROM federation_peers p, jsonb_array_elements_text(p.capabilities) t "
        f"WHERE p.instance_url = {q(url)} AND p.status = 'connected' AND p.enabled AND NOT p.blocked "
        f"AND p.capabilities_negotiated_at IS NOT NULL"))


def pair(initiator, init_url, acceptor, acc_url, pg_init, pg_acc):
    """initiator dials acceptor's origin; acceptor's admin accepts."""
    st, body = initiator.call("POST", "/admin/federation/peers/initiate",
                              {"instance_url": acc_url, "display_name": acceptor.name})
    if st != 201:
        fail(f"{initiator.name} initiate answered {st}: {body}")

    def pending():
        for p in acceptor.get("/admin/federation/peers/pending-inbound").get("items", []):
            if p.get("instance_url") == init_url:
                return True, p["id"]
        return False, "no pending request"

    pid = wait(f"{acceptor.name} holds the pending request", pending, timeout=60)
    acceptor.call("POST", f"/admin/federation/peers/{pid}/accept", want=(200, 201))

    def connected():
        a, b = peer_on(initiator, acc_url), peer_on(acceptor, init_url)
        ok = bool(a and b and a["status"] == "connected" and b["status"] == "connected" and a["enabled"] and b["enabled"])
        return ok, (a and a["status"], b and b["status"])

    wait("both records connected", connected, timeout=60)
    ci, ca = stored_caps(pg_init, acc_url), stored_caps(pg_acc, init_url)
    if not ci or ci != ca or SLC not in ci:
        fail(f"stored intersections differ or lack {SLC}: {initiator.name}={ci} {acceptor.name}={ca}")
    log(f"  {initiator.name} initiated, {acceptor.name} accepted: both connected; intersection {ci}")
    return {"initiator": initiator.name, "acceptor": acceptor.name, "status": "connected", "intersection": ci}


# --- what studio-b holds -------------------------------------------------------

class Holder:
    def __init__(self, pg, peer_id):
        self.pg, self.peer = pg, peer_id

    def history(self, uri):
        """Every grant for uri, newest first: 'live' or 'ended/<reason>'."""
        return [r[0] for r in self.pg.rows(
            f"SELECT state || COALESCE('/' || end_reason, '') FROM federation_inbound_grants "
            f"WHERE peer_id = {q(self.peer)} AND object_uri = {q(uri)} ORDER BY received_at DESC, id DESC")]

    def live(self, uris):
        """{uri: (live count, scope of the live grant)} in one statement."""
        arr = "ARRAY[" + ",".join(q(u) for u in uris) + "]::text[]"
        got = {u: (0, "") for u in uris}
        for uri, n, scope in self.pg.rows(
                f"SELECT u, count(g.id), COALESCE(max(g.scope), '') FROM unnest({arr}) u "
                f"LEFT JOIN federation_inbound_grants g ON g.peer_id = {q(self.peer)} AND g.object_uri = u AND g.state = 'live' "
                f"GROUP BY u"):
            got[uri] = (int(n), scope)
        return got

    def live_by_kind(self, grantor):
        out = {"asset": 0, "post": 0}
        for kind, n in self.pg.rows(
                f"SELECT object_kind, count(*) FROM federation_inbound_grants WHERE peer_id = {q(self.peer)} "
                f"AND state = 'live' AND grantor_actor_uri = {q(grantor)} GROUP BY object_kind"):
            out[kind] = int(n)
        return out

    def grantors(self):
        return [r[0] for r in self.pg.rows(
            f"SELECT DISTINCT grantor_actor_uri FROM federation_inbound_grants WHERE peer_id = {q(self.peer)}")]

    def wait_history(self, uri, want, timeout=240):
        return wait(f"studio-b's grants for {uri}", lambda: ((h := self.history(uri)) == want, h), timeout=timeout)


def asset_uri(a):
    return f"{A_URL}/assets/{a['id']}"


def post_uri(p):
    return f"{A_URL}/posts/{p['id']}"


def received_titles(api):
    return [p.get("title") for p in api.get("/federation/received-posts").get("items", [])]


def policy_shares(pid):
    return A.get(f"/admin/federation/policies/{pid}/shares").get("items", [])


def no_gap(holder, uris, change, done, what, timeout=240):
    """Sample studio-b from before change() until done(live) holds; every
    sample, the first one included, must show exactly one live grant for
    each uri. Returns (samples, seconds sampled)."""
    start = time.time()
    deadline, samples, changed = start + timeout, 0, False
    while True:
        live = holder.live(uris)
        samples += 1
        bad = {u: v for u, v in live.items() if v[0] != 1}
        if bad:
            fail(f"{what}: a sample without exactly one live grant: {bad}")
        if not changed:
            change()
            changed = True
        elif done(live):
            return samples, round(time.time() - start, 1)
        if time.time() > deadline:
            fail(f"{what}: not finished after {timeout}s: {live}")


def phase_check():
    for api in (A, B):
        up_and_signed_in(api)
        REPORT.setdefault("instances", {})[api.name] = api.get("/healthz")
    REPORT["images"] = {"candidate": os.environ.get("MR_CANDIDATE"), "peer": os.environ.get("MR_PEER")}
    log(f"studio-a reports {REPORT['instances']['studio-a']}")
    log(f"studio-b reports {REPORT['instances']['studio-b']}")
    pg_a = ReadOnlyPG(os.environ["MR_A_PG"])
    pg_b = ReadOnlyPG(os.environ["MR_B_PG"])

    log("== 1. pairing initiated from studio-b")
    REPORT["steps"]["pair_from_b"] = pair(B, B_URL, A, A_URL, pg_b, pg_a)
    for api, url in ((A, B_URL), (B, A_URL)):
        api.call("DELETE", f"/admin/federation/peers/{peer_on(api, url)['id']}", want=(200, 204))
        if peer_on(api, url):
            fail(f"{api.name} still lists {url} after the delete")
    log("  both records removed through the API")

    log("== 2. pairing initiated from studio-a")
    REPORT["steps"]["pair_from_a"] = pair(A, A_URL, B, B_URL, pg_a, pg_b)
    b_on_a = peer_on(A, B_URL)["id"]
    a_on_b = peer_on(B, A_URL)["id"]
    hold = Holder(pg_b, a_on_b)

    log("== 3. studio-a's library")
    p1, p2, t1 = new_asset(A, "Harbour plate"), new_asset(A, "Lighthouse study"), new_asset(A, "Team tier sketch")
    r1, e1 = new_asset(A, "Restricted board"), new_asset(A, "Embargoed key art")
    post_pub = new_post(A, "Harbour at dusk", "public", p1["id"])
    post_restricted = new_post(A, "Board review", "public", r1["id"])
    post_org = new_post(A, "Studio notes", "org-only", p2["id"])
    # FIXTURE (the check's one database write, studio-a's own content): no
    # API sets an asset's tier. The same UPDATE the scheduled-action
    # executor runs (app/internal/scheduledactions/queries.sql).
    fixture = ReadOnlyPG(os.environ["MR_A_PG"], read_only=False)
    for a, tier in ((t1, "team"), (r1, "restricted"), (e1, "embargo")):
        fixture.rows(f"UPDATE assets SET sensitivity = {q(tier)}, updated_at = now() WHERE id = {q(a['id'])} RETURNING id")
        a["tier"] = tier
    fixture.p.stdin.close()
    fixture.p.wait()
    log("  5 assets (2 public, 1 team, 1 restricted, 1 embargo), 3 posts (public, public with the restricted asset, org-only)")

    log("== 4. a library policy with original files")
    A.call("PATCH", f"/admin/federation/peers/{b_on_a}", {"trust_tier": "auto-sync"}, want=(200,))
    lib_body = {"peer_id": b_on_a, "level": "library", "scope": "view", "allow_original": True}
    _, pv = A.call("POST", "/admin/federation/policies/preview?limit=500", lib_body, want=(200,))
    if pv["state"] != "active" or pv["peer_held"]:
        fail(f"the preview is not active: {pv}")
    prev_assets = {i["id"] for i in pv["assets"]["items"]}
    prev_posts = {i["id"] for i in pv["posts"]["items"]}
    want_assets = {p1["id"], p2["id"], t1["id"]}
    if prev_assets != want_assets or prev_posts != {post_pub["id"]}:
        fail(f"the preview covers assets {prev_assets} and posts {prev_posts}, want {want_assets} and {post_pub['id']}")
    log(f"  preview: {pv['assets']['count']} assets, {pv['posts']['count']} posts")
    _, lib = A.call("POST", "/admin/federation/policies", lib_body, want=(201,))
    covered = [asset_uri(p1), asset_uri(p2), asset_uri(t1), post_uri(post_pub)]
    for uri in covered:
        hold.wait_history(uri, ["live"])
    grantors = hold.grantors()
    if len(grantors) != 1:
        fail(f"studio-b holds grants from {grantors}, want one grantor")
    held = hold.live_by_kind(grantors[0])
    if held["asset"] != pv["assets"]["count"] or held["post"] != pv["posts"]["count"]:
        fail(f"studio-b holds {held} live grants, the preview counted {pv['assets']['count']} assets and {pv['posts']['count']} posts")
    log(f"  studio-b live grants from {grantors[0]}: {held['asset']} assets, {held['post']} posts (preview {pv['assets']['count']}, {pv['posts']['count']})")
    never = [asset_uri(r1), asset_uri(e1), post_uri(post_restricted), post_uri(post_org)]
    for uri in never:
        if hold.history(uri):
            fail(f"studio-b holds a grant for {uri}, which a policy never shares")
    log("  no grant of any state for the restricted asset, the embargoed asset, the public post carrying the restricted asset, or the org-only post")
    wait("the public post is in studio-b's received posts", lambda: ((t := received_titles(B)).count("Harbour at dusk") == 1, t))
    for a in (p1, p2, t1):
        def complete(a=a):
            recs = [r for r in B.get(f"/admin/federation/received-assets?peer_id={a_on_b}").get("items", [])
                    if r["origin_asset_uri"] == asset_uri(a)]
            return any(r["state"] == "complete" for r in recs), [(r["state"], r.get("reason")) for r in recs]
        wait(f"studio-b verified and completed {a['title']}", complete, timeout=420, every=2)
    mine = {r["origin_asset_uri"]: r for r in B.get("/federation/received-assets").get("items", [])}
    for a in (p1, p2):
        rec = mine.get(asset_uri(a))
        if not rec:
            fail(f"{a['title']} is not in studio-b's received assets list")
        req = urllib.request.Request(f"{B.base}/api/v1/federation/received-assets/{rec['id']}/original")
        with B.opener.open(req, timeout=60) as r:
            got = hashlib.sha256(r.read()).hexdigest()
        if got != a["sha256"]:
            fail(f"{a['title']}'s original on studio-b is {got}, studio-a stored {a['sha256']}")
    if asset_uri(t1) in mine:
        fail("the team-tier record is listed to studio-b's users")
    log("  studio-b fetched and verified 3 originals (records complete); 2 public originals download byte for byte; the team-tier record is held, not listed")
    REPORT["steps"]["library"] = {"preview": {"assets": pv["assets"]["count"], "posts": pv["posts"]["count"]},
                                  "studio_b_live": held, "grantor": grantors[0], "originals_complete": 3,
                                  "originals_byte_equal": 2, "never_granted": len(never)}

    log("== 5. revoking one policy-made share makes an exclusion")
    share = next(s["share"] for s in policy_shares(lib["id"]) if s["share"]["object_id"] == p2["id"] and not s["share"].get("revoked_at"))
    A.call("DELETE", f"/admin/federation/shares/{share['id']}", want=(204,))
    hold.wait_history(asset_uri(p2), ["ended/revoked"])
    excl = [e["object_id"] for e in A.get(f"/admin/federation/policies/{lib['id']}/exclusions").get("items", [])]
    if excl != [p2["id"]]:
        fail(f"the policy's exclusions are {excl}, want {p2['id']}")
    log("  studio-b's grant for the asset ended (revoked); the policy now excludes it")

    log("== 6. a scope edit re-issues every share with no gap (and the full pass skips the exclusion)")
    still = [asset_uri(p1), asset_uri(t1), post_uri(post_pub)]
    samples, secs = no_gap(hold, still, lambda: A.call("PUT", f"/admin/federation/policies/{lib['id']}", {
        "scope": "comment", "allow_original": True, "allow_access_copies": False}, want=(200,)),
        lambda live: all(s == "comment" for _, s in live.values()), "the scope edit")
    for uri in still:
        hold.wait_history(uri, ["live", "ended/superseded"])
    # The full pass is done when no live policy-made share is left to
    # re-issue on studio-a; the excluded asset is still not granted.
    wait("studio-a finished the pass", lambda: (all(s["share"]["scope"] == "comment" for s in policy_shares(lib["id"]) if not s["share"].get("revoked_at")), "re-issuing"))
    time.sleep(10)
    if hold.history(asset_uri(p2)) != ["ended/revoked"]:
        fail(f"the excluded asset was granted again: {hold.history(asset_uri(p2))}")
    log(f"  {samples} samples over {secs}s, each with exactly one live grant per object; old grants ended as superseded; the excluded asset stayed ungranted")
    REPORT["steps"]["scope_edit"] = {"samples": samples, "seconds": secs, "objects": len(still), "excluded_regranted": False}

    log("== 7. revoking the policy")
    A.call("DELETE", f"/admin/federation/policies/{lib['id']}", want=(204,))
    for uri in still:
        hold.wait_history(uri, ["ended/revoked", "ended/superseded"])
    wait("the received post leaves studio-b's list", lambda: ("Harbour at dusk" not in (t := received_titles(B)), t))
    left = hold.live_by_kind(grantors[0])
    if left != {"asset": 0, "post": 0}:
        fail(f"studio-b still holds live grants after the revoke: {left}")
    log("  every grant ended (revoked); the post left studio-b's received posts; 0 live grants")
    REPORT["steps"]["revoke_policy"] = {"studio_b_live_after": left}

    log("== 8. a rule with two includes and an exclude")
    fields = {}
    for code in ("stage", "region", "confidential", "overlap"):
        _, f = A.call("POST", "/fields", {"code": f"mr_{code}_{secrets.token_hex(3)}", "label": f"MR {code}", "type": "text"}, want=(201,))
        fields[code] = f["id"]

    def set_value(a, code, v):
        A.call("PUT", f"/assets/{a['id']}/fields/{fields[code]}", {"value_text": v}, want=(200,))

    x1, x2, x3 = new_asset(A, "Rule match"), new_asset(A, "Rule miss"), new_asset(A, "Rule excluded")
    for a, stage, conf in ((x1, "Final", None), (x2, "Draft", None), (x3, "Final", "yes")):
        set_value(a, "stage", stage)
        set_value(a, "region", "North")
        if conf:
            set_value(a, "confidential", conf)
    rule_body = {"peer_id": b_on_a, "level": "rule", "scope": "view",
                 "includes": [{"kind": "field_value", "field_id": fields["stage"], "value_texts": ["Final"]},
                              {"kind": "field_value", "field_id": fields["region"], "value_texts": ["North"]}],
                 "excludes": [{"kind": "field_value", "field_id": fields["confidential"], "value_texts": ["yes"]}]}
    _, rp = A.call("POST", "/admin/federation/policies/preview", rule_body, want=(200,))
    if rp["assets"]["count"] != 1 or [i["id"] for i in rp["assets"]["items"]] != [x1["id"]] or rp["posts"]["count"] != 0:
        fail(f"the rule's preview: {rp}")
    _, rule = A.call("POST", "/admin/federation/policies", rule_body, want=(201,))
    hold.wait_history(asset_uri(x1), ["live"])
    time.sleep(10)
    for a in (x2, x3):
        if hold.history(asset_uri(a)):
            fail(f"studio-b holds a grant for {a['title']}: {hold.history(asset_uri(a))}")
    log("  preview 1 asset; studio-b holds a grant for the match only, none for the miss or the excluded asset")
    set_value(x1, "stage", "Draft")
    hold.wait_history(asset_uri(x1), ["ended/revoked"])
    log("  a value change took the match out of the rule: its grant ended (revoked)")
    A.call("DELETE", f"/admin/federation/policies/{rule['id']}", want=(204,))
    REPORT["steps"]["rule"] = {"includes": 2, "excludes": 1, "preview_assets": rp["assets"]["count"],
                               "granted": 1, "not_granted": 2, "ended_by_value_change": True}

    log("== 9. two overlapping policies of one grantor")
    _, team = A.call("POST", "/teams", {"slug": f"mr-{secrets.token_hex(3)}", "name": "Mixed-release team"}, want=(201,))
    y1 = new_asset(A, "Overlap plate", team_id=team["id"])
    set_value(y1, "overlap", "yes")
    _, by_rule = A.call("POST", "/admin/federation/policies", {"peer_id": b_on_a, "level": "rule", "scope": "view",
                        "includes": [{"kind": "field_value", "field_id": fields["overlap"], "value_texts": ["yes"]}]}, want=(201,))
    hold.wait_history(asset_uri(y1), ["live"])
    made = {}
    s1, t1s = no_gap(hold, [asset_uri(y1)], lambda: made.update(A.call("POST", "/admin/federation/policies", {
        "peer_id": b_on_a, "level": "team", "team_id": team["id"], "scope": "comment"}, want=(201,))[1]),
        lambda live: live[asset_uri(y1)][1] == "comment", "the second policy")
    by_team = made
    hold.wait_history(asset_uri(y1), ["live", "ended/superseded"])
    log(f"  both policies cover it: studio-b holds 1 live grant (the merge, scope comment); {s1} samples over {t1s}s, none without it")
    s2, t2s = no_gap(hold, [asset_uri(y1)], lambda: A.call("DELETE", f"/admin/federation/policies/{by_team['id']}", want=(204,)),
                     lambda live: live[asset_uri(y1)][1] == "view", "revoking one policy")
    hold.wait_history(asset_uri(y1), ["live", "ended/superseded", "ended/superseded"])
    log(f"  revoking the team policy re-issued it from the rule: still 1 live grant (scope view); {s2} samples over {t2s}s, none without it")
    A.call("DELETE", f"/admin/federation/policies/{by_rule['id']}", want=(204,))
    hold.wait_history(asset_uri(y1), ["ended/revoked", "ended/superseded", "ended/superseded"])
    log("  revoking the second policy ended it (revoked)")
    REPORT["steps"]["overlap"] = {"live_with_both": 1, "live_after_first_revoke": 1, "live_after_second_revoke": 0,
                                  "samples": s1 + s2}

    log("== 10. one manual share from studio-b to studio-a")
    pb = new_asset(B, "Studio B harbour")
    post_b = new_post(B, "Studio B at dawn", "public", pb["id"])
    B.call("POST", "/admin/federation/shares", {"object_kind": "post", "object_id": post_b["id"], "peer_id": a_on_b,
                                                "scope": "view"}, want=(201,))
    wait("studio-a lists studio-b's post", lambda: ((t := received_titles(A)).count("Studio B at dawn") == 1, t))
    log("  studio-a's received posts list the post")
    REPORT["steps"]["reverse_manual_share"] = {"received_on_studio_a": True}
    pg_a.p.stdin.close()
    pg_b.p.stdin.close()


def main():
    if len(sys.argv) != 2 or sys.argv[1] not in ("origins", "check"):
        print("usage: mixed-release-policies.py origins|check (run by run-mixed-release-policies.sh)", file=sys.stderr)
        sys.exit(2)
    if sys.argv[1] == "origins":
        phase_origins()
        return
    phase_check()
    write_report(True)
    log(json.dumps(REPORT["steps"], sort_keys=True))


if __name__ == "__main__":
    main()
