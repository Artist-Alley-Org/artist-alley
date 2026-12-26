# Upgrading federation peers: operator guide

This guide is for administrators of Artist Alley instances that pair
with other instances. It explains which releases can pair, how to pair
again after both instances are upgraded, and how to read a pairing that
did not complete.

It applies to v0.12.0, released on 2026-12-24, and to v0.12.1. Spec §11
in [the federation spec](../spec/federation/v1.md) records the release
floor and the rehearsals behind it; this guide changes no protocol rule.
The checks that verify a release candidate are in
[Federation release verification](federation-release-verification.md).

## Which releases can pair

v0.12.0 is the minimum supported peer release: both instances must be
upgraded to v0.12.0 or later before they pair.

- **v0.11.1 and earlier are outside support.** Upgrade them first.
  v0.11.1 was tested and could not pair with a v0.12.0 build in either
  direction (see below). Earlier releases were not tested.
- **A newer release is not automatically compatible.** A pairing
  between two different releases is supported only where there is
  explicit support evidence for that pair, for example in a release's
  notes. Do not assume that two different releases pair because each is
  at or above v0.12.0.
- **v0.12.0 and v0.12.1 pair.** This pair has support evidence: the
  mixed-release check
  (`scripts/dogfood/run-mixed-release-policies.sh`), run on the v0.12.1
  release candidate against the published v0.12.0 image, pairs the two
  from each side, shares from v0.12.1 to v0.12.0 through sharing
  policies, and makes one manual share from v0.12.0 to v0.12.1. The
  v0.12.0 instance received every policy-made share, its re-issue and its
  end through its normal flows, as it receives a manual share. The
  release-prep pull request for v0.12.1 records the run.
  - Sharing policies run only on v0.12.1, the sending side. A v0.12.0
    instance can be set to `auto-sync`, but on v0.12.0 the tier does
    nothing, and it receives policy-made shares without knowing they
    came from a policy. See
    [Sharing policies](federation-sharing-policies.md).
  - A v0.12.0 and v0.12.1 pairing negotiates the same capabilities as
    two v0.12.0 instances: v0.12.1 adds none.

## Upgrade both instances, then pair again

1. **Upgrade both instances** to a supported release. An ordinary
   upgrade keeps the existing database and master key, so the instance
   keeps the identity its peers already know. Do not re-key the instance
   or defederate connected peers as part of the upgrade.
2. **Pair by URL again** from one instance: Admin, Federation, Peers,
   "Pair by URL" (`POST /admin/federation/peers/initiate`), with the
   other instance's URL. The usual rules still apply: the other
   instance's TLS certificate must verify, and the offer is signed and
   verified as before.
   - If this instance holds an **outbound** record for that URL from a
     failed attempt, pairing by URL again re-sends the offer on the same
     record. You can also remove that outbound record (Defederate on its
     row) and pair anew.
   - A **connected** peer is left as it is. Pairing by URL does not
     re-pair it.
3. **Accept on the other instance.** Its administrator opens Admin,
   Federation, Peers, checks the offered key's fingerprint with you out
   of band, and accepts the pending request
   (`POST /admin/federation/peers/{id}/accept`), or rejects it if the
   fingerprint does not match.
4. **Compare both instances' status before calling it connected.**
   Each instance must show the other as **connected** in its Paired
   peers table (`GET /admin/federation/peers`). If only one side shows
   connected, or either side still shows **outbound** or **inbound**, the
   pairing is not complete.

## A connected peer after both instances upgrade

A connected pairing keeps the capabilities the two instances agreed on
when they paired. Upgrading does not change them, so a pairing made before
both instances supported a newer capability does not gain it by itself.
v0.12.0 adds `share-lifecycle-1`, `conversation-1`, `archival-1`,
`original-transfer-1`, `asset-metadata-1` and `asset-fields-1` to the
capabilities it offers. A pairing made before both instances ran v0.12.0
holds none of them until it negotiates again, and so does not exchange
grants, post conversations, archived assets, their descriptive claims or
their custom field values.

1. **Upgrade both instances.** A capability is used only when both
   instances support it.
2. **Negotiate again from one instance:** Admin, Federation, Peers,
   "Negotiate again" on the peer's row
   (`POST /admin/federation/peers/{id}/renegotiate`). The button is on
   a connected peer's row and works only while that peer is enabled; a
   paused peer's button is unavailable, with the hint "Enable this peer
   before negotiating again." It keeps the pairing: the same peer record
   and key, its grants and the assets already received from it. Only the
   stored list of capabilities changes.
3. **Read the result on the row.**
   - "Capabilities updated on both instances." lists what was added and
     what was removed.
   - "No change: both instances already have the same capabilities in
     common." means nothing changed on either instance.
   - "The other instance did not complete the negotiation." means the
     negotiation failed. When it is followed by "This instance already
     recorded the new capabilities but the other instance may not have.
     Negotiate again so both match.", this instance changed its stored
     list (the added and removed lists show how) and the other instance
     may still hold the old one. Choose "Negotiate again" on the same
     row until the result is "Capabilities updated on both instances."
     or "No change".

   The answer to "Negotiate again" carries the list this instance
   stored (`capabilities`, with `previous_capabilities`);
   `GET /admin/federation/peers` does not include it. A capability one
   instance does not support is not in the
   list, and nothing that needs it is sent.

Do not defederate and pair again to pick up a new capability: that ends
the pairing and its grants.

## Reading the status of a pairing

| What you see | What it means |
|---|---|
| **outbound** on the instance that paired by URL | A local record of its request only. The other instance may have recorded nothing. Read the record's notes for the other instance's answer. |
| **inbound** in Pending requests on the other instance | The request arrived and waits for that administrator to accept or reject it. |
| **connected** on both instances | The pairing is complete. |

A pairing request that is answered `201` means only that the local
record was created. It does not mean the other instance accepted, or
even received, the offer.

The two kinds of pending record need different handling:

- **An outbound record** on the instance that paired by URL holds no
  trust. Its key is a placeholder until the other instance confirms,
  and nothing has been exchanged with it. After a failed attempt, it is
  safe to pair by URL again once both instances are upgraded, or to
  remove it and pair anew.
- **An inbound request** already contains the key the other instance
  offered. Treat it as any pairing request: verify that key's
  fingerprint with the other administrator out of band before
  accepting, and reject it if it does not match.

## When one side still runs v0.11.1

These outcomes were observed in a rehearsal on 2026-12-10 (UTC) between the
published v0.11.1 image and a v0.12.0 development build (edge-5d985f15a7fb).
Each direction was tried once, and the receiving instance recorded no
peer both times.

- **v0.11.1 pairs with a newer instance.** v0.11.1 answers `201` with an
  outbound record whose notes say the offer was sent. The newer
  instance refuses the offer with `400` and the error
  `legacy_handshake_path`, and v0.11.1 adds that refusal to the record's
  notes. The message reads "This instance receives handshakes at
  /api/v1/federation/peers/handshake. Upgrade the sending instance, then
  retry pairing." The newer instance shows nothing.
- **A newer instance pairs with v0.11.1.** The newer instance answers
  `201` with an outbound record. v0.11.1 refuses the offer with `400`
  because the signature does not verify. The newer instance's notes
  give that reason and add: "Check the instance URL. If the peer runs
  Artist Alley v0.11.1 or earlier, upgrade it before retrying."
  v0.11.1 shows nothing.

In both cases the fix is the same: upgrade the v0.11.1 instance, then
pair by URL again as described above.
