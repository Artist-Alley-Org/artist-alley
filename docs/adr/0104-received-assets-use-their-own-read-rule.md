---
id: "0104"
title: Received assets use their own read rule
status: proposed
date: 2026-11-30
area: architecture
phases:
  - "1.22"
supersedes: []
related:
  - "0043"
  - "0053"
  - "0102"
  - "0103"
tags:
  - federation
  - received-assets
  - iiif
  - geometry
excerpt: >-
  Every view of an asset received from a peer is decided per request by
  the received read rule, with no-store answers and no cached positive
  decision, and never on the anonymous IIIF surface. Its pixel size is
  measured by the receiver from the original it verified, recorded with
  that verification, and never defaulted. Its IIIF manifest is served under
  the same rule, with one canvas per measured original.
---

# ADR 0104: Received assets use their own read rule

## Context

A received asset record (#1574) is never a local asset. It has no
`assets` row, and it is shown only through
`/api/v1/federation/received-assets` and the account's "Received" page.
Who may see it is decided by the received read rule
(`app/internal/federation/receivedassets/rule.go`). Spec v1 §16.6
("Authorising", "Ending") requires the receiver to decide from current
state on every use and never to cache a positive answer.

#1575 asks for derived views of a received version (IIIF manifests,
collection references, search, thumbnails) that change only after the
accepted version commits. Two facts stand in the way of the first of
them:

- Local IIIF (ADR 0053) is anonymous-first: no IIIF Auth API, anonymous
  callers gated at the IIIF layer, and a manifest cache keyed by the
  entity. Received records may never be shown to an anonymous caller,
  and the received rule forbids caching a positive decision.
- Nothing on the wire carries dimensions (spec v1 §17.2.2), and a
  received original never runs through the local preview pipeline,
  which is the only writer of local pixel sizes (`asset/pixeldims`). A
  received canvas would need the 1200 x 900 placeholder, which places
  annotations wrongly (#1578, spec v1 §17.5) and is a fabricated
  dimension.

## Decision

### The read rule

Every view of a received record, and every view later derived from one,
is decided per request by the received read rule, evaluated in the query
that reads the record:

- **Viewing:** a signed-in caller, a complete record, the origin's
  `public` tier, a sending peer that is enabled and connected, and a
  live, unexpired grant of the asset from that peer that names no
  recipient or names the caller.
- **Bytes:** the same rule, with the SAME grant also carrying the
  original-file permission. It is evaluated live on every read; a held
  access copy is not served under this ADR.
- **Withdrawal:** a withdrawn record answers its notice only to a caller
  who could view it, and 404 to anyone else.

Every answer carries `Cache-Control: no-store`, and no server-side cache
keeps a positive decision. A received record is never served on the
anonymous IIIF mount (`/iiif/*`, `/api/v1/iiif/*`); a received
IIIF document, when one exists, is served under the received routes and
this rule.

### Measured geometry

The receiver measures each original it verified, from the held bytes:

- **The probe.** The media type identification reads the first 512
  bytes of every original, as before. Any content that does not begin
  with the signature of PNG, JPEG, GIF or WebP is never read further and
  never reaches an image decoder. For those four the 512 bytes are
  measured first, and only when they do not settle the size and
  orientation does the same read continue, to at most 1 MiB.
- **The size.** The size the format's own header declares, read by that
  format's header decoder (`DecodeConfig`), chosen by the signature and
  never by the declared media type. For a GIF this is the logical screen
  size.
- **The orientation.** Width and height are swapped for an EXIF
  orientation of 5 to 8, the after-rotation definition the local preview
  uses. The orientation is taken only from the container's own EXIF
  payload, found by walking the container's structure inside the probe:
  - JPEG segments up to the start of scan;
  - PNG chunks, where an eXIf chunk is used only with a matching CRC, and
    its absence is shown only by an empty IEND chunk with a matching CRC;
  - RIFF chunks for WebP, kept, padding included, inside both the extent
    the RIFF header declares and the bytes read.

  A container clipped before that structure settles the orientation, or
  whose metadata is damaged or ambiguous, is not measured.
- **Bounds.** Sizes are bounded to 1..65535, a local bound enforced by
  both the measurement and the table.

The measurement follows the local preview's definition but is not
promised to equal every size the preview records. A GIF's logical screen
can differ from the first frame's bounds the preview renders, and a file
the preview cannot decode can still have a valid header.

The measurement is written with the original's verification, in the
transaction that completes the version and supersedes its predecessor:

- a pending version has none;
- the predecessor's measurement is the one shown until the commit;
- it never changes afterwards, and a withdrawal keeps it as retained
  data;
- an original that cannot be measured keeps none;
- no default size is stored, and nothing is backfilled.

A header is a measurement, not a proof that the image decodes or
displays. Fixity is established separately (spec v1 §17.6). The fields
are exposed on `ReceivedAssetFile`, under the rule above, as
`pixel_width`, `pixel_height` and `geometry_by`, present together or
absent together.

### The received IIIF manifest

`GET /api/v1/federation/received-assets/{id}/manifest` answers a IIIF
Presentation 3.0 Manifest of the version, under the viewing rule above:

- **Who.** Exactly who may see the detail. The rule is evaluated for the
  signed-in caller in the one statement that reads the canvases, which
  also refuses a record whose asset has a tombstone kept, as the detail's
  current-metadata recheck does. The answer is `no-store`, refusals and
  route errors included, and nothing caches it.
- **What.** One embedded Canvas per verified original of the current
  version that this instance measured, in file-position order, with the
  measured width and height. An unmeasured original has no canvas. A
  Manifest needs at least one canvas (IIIF Presentation 3.0 §3.6, §5.3),
  so a record with none answers the same 404 as a refusal.
- **Refusals.** A pending or rejected record, a superseded version, an
  anonymous caller, another user's targeted grant, a revoked or expired
  grant, a disabled peer and a `team` record all answer 404. A withdrawn
  record answers the detail's 410 notice to a caller who could view it,
  and 404 to anyone else.
- **Identity.** Ids are absolute under this instance's configured site
  base URL (`site.base_url`), never a value taken from the request or its
  forwarding headers. With no valid base configured the manifest is not
  served. The manifest is `{base}/api/v1/federation/received-assets/{id}/manifest`
  and a canvas `{base}/api/v1/federation/received-assets/{id}/canvas/{position}`:
  scoped to the version's record id and the original's file position,
  both immutable, so an omitted file or a later version never renumbers
  one. A canvas is embedded and its id is not served separately.
- **Content.** Identity and bounds only, for later rendering and
  annotation work: generic labels, no painting annotation, image service
  or byte link, and none of the sender's claims (title, file name, media
  type, hash). The response is `application/json`, like the other
  received routes. The size is the header measurement above, not a
  promise that the image renders.

The version's detail and manifest cut over together: until a successor
commits, the predecessor's manifest is served and the successor's id
answers 404; afterwards the predecessor's id answers 404.

### Not decided here

- Painting bodies and image delivery on a received canvas, which need
  their own display support and byte authorization.
- Display compatibility of a format.
- Authored collection links to received assets, and any search index of
  them.
- Thumbnails, and whether a caller whose grant lacks the original
  permission may see a rendition this instance makes from the original.
- Any wire change, and capability advertisement (spec v1 §16.2).

## Consequences

### Positive

- One authorization point for every received view: later views reuse
  the rule instead of re-deriving it.
- A received version carries a real size, measured from bytes this
  instance verified, with the same orientation semantics as local
  assets, and cutover is atomic with the version.
- No fabricated dimension can reach a canvas or an annotation bound.

### Negative

- Some received originals have no size: unsupported formats, a PNG
  whose eXIf or IEND lies beyond the 1 MiB probe, a WebP whose EXIF does,
  and damaged metadata. A view that needs a size must handle its
  absence: such an original has no canvas, and a version with no
  measured original has no manifest.
- Received records stay out of anonymous IIIF clients' reach. They need
  the received routes and an authenticated caller.
- A completion can read up to 1 MiB of a PNG, JPEG, GIF or WebP
  original instead of 512 bytes, when its first 512 bytes do not settle
  the measurement. Other originals are still read for 512 bytes only.

## Alternatives considered

- **Use the 1200 x 900 placeholder.** Rejected: a fabricated size breaks
  annotation bounds (#1578) and cannot be told apart from a real one.
- **Decode every pixel to measure.** Rejected: a full decode is costly
  and adds nothing to a header measurement for this purpose.
- **Take dimensions from the sender.** Rejected: a wire change, and
  still a claim rather than a measurement.
- **Serve received records on the IIIF mount.** Rejected: that surface
  is anonymous-first and cached, and the received rule forbids both.
- **Backfill records completed before this ADR.** Rejected for now:
  completion is the only point where a measurement is tied to the
  commit; a later measurement would be a separate decision.

## Implementation

- `app/internal/db/migrations/00108_federation_received_asset_geometry.sql`:
  the three columns, their check, and the update check that sets them
  only with verification and keeps them on withdrawal.
- `app/internal/federation/assetingest/geometry.go`: the bounded probe
  and measurement. `ingest.go` reads it in the identification's open,
  before the completing transaction, and writes it in that transaction.
- `app/internal/federation/receivedassets/handler.go` and
  `app/api/openapi.yaml`: the optional fields on list and detail.
- `app/internal/federation/receivedassets/manifest.go`: the manifest
  route, its read and its ids. `handler.go` carries the configured site
  base URL, wired from sysconfig in `app/internal/http/api.go`;
  `app/api/openapi.yaml` declares the route and its
  `ReceivedAssetManifest` and `ReceivedAssetCanvas` schemas.
