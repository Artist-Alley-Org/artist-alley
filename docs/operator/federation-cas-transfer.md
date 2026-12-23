# Federation file transfer accounting: operator guide

This guide is for administrators who want to know how many file bytes
this instance has received from peers, and how many it avoided receiving
because it already held them.

**Status by version.** v0.11.1 transfers no files between instances: it
records no fetch events, and the queries below return nothing for it.
From v0.12.0, two v0.12.0 instances that have negotiated the
`archival-1` and `original-transfer-1` profiles transfer original files
(#72, #1574); a pairing made before both were upgraded picks the
profiles up with **Negotiate again**. Every fetch is a signed request,
and each one is checked against the receiving instance's peer record
and its own record of grants, and authorised again by the origin for
that exact file. The receiver keeps the bytes only once their size and
SHA-256 match. Deduplication is local and independent: bytes it already
holds are reused, which is what `avoided_bytes` counts, only after the
same checks pass and the bytes are verified again.

## What is recorded

Each successful fetch of a file from a peer writes one
`federation.cas.fetched` audit row on the receiving instance. From
v0.12.0 the row carries three accounting fields:

| Field | Meaning |
|---|---|
| `fetched_bytes` | Payload bytes this fetch downloaded from the peer and verified. This includes a download whose bytes turned out to be stored already when they were saved (`deduped` is `true` on such a row). |
| `avoided_bytes` | Payload bytes this instance already held. They were re-verified and reused after the peer authorised the request, so no download was made. |
| `reused` | `true` when the fetch reused held bytes, `false` when it downloaded them. Useful for zero-byte files, where both counts are 0. |

On every row exactly one of `fetched_bytes` and `avoided_bytes` equals
the file's verified size, and the other is 0.

The existing `deduped` field keeps its old meaning: no new object was
stored. It is `true` both for a reuse and for a download that was then
found already stored, so it should not be used to count avoided
downloads.

A failed fetch writes a `federation.cas.fetch_failed` row with a reason
and no accounting fields, so failed, refused or revoked fetches never
count.

## How to total the fields

Read the rows through the admin audit API. This needs the
`system.audit.read` capability.

```
GET /api/v1/admin/audit?event_type=federation.cas.fetched&since=2026-12-01T00:00:00Z&until=2026-12-31T23:59:59Z&limit=500
```

- **Filters.** Use `event_type=federation.cas.fetched`, with `since` and
  `until` (both inclusive) for the period you want.
- **Pagination.** At most 500 rows come back per page, newest first. If
  `next_cursor` is not null, pass it back as `cursor` with the same
  filters, and keep going until it is null. `total` is the number of
  matching rows.
- **Totalling.** Add up `metadata.fetched_bytes` and
  `metadata.avoided_bytes` across all pages, and count the rows with
  `metadata.reused` true and false.
- **Older rows.** Rows written before v0.12.0 have no accounting fields.
  Leave them out of the totals; do not count them as zero. Start `since`
  at or after your upgrade to avoid them.
- **Retention.** Audit rows are removed by the audit retention purge
  once they pass their category's retention (the `federation` category
  keeps the 7-year default unless an administrator sets a shorter
  policy). Rows under a legal hold are kept. Totals can only cover rows
  that still exist.

## What the numbers do and do not mean

- They count **recorded successful fetches**, not unique files. If the
  same file is fetched for several assets, or by several callers at
  once, each success is its own row: in the second case one row counts
  `fetched_bytes` and the others count `avoided_bytes`.
- They count **file payload bytes only**: not HTTP headers, request
  signatures, the authorisation checks (`HEAD` requests), retries, or
  bytes from downloads that failed.
- They are the receiving instance's view. The sending instance records
  its own `federation.cas.served` rows separately.
