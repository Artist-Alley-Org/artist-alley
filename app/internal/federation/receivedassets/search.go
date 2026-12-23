// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Search of the received list (#1575, ADR 0104 "Searching the received
// list"): GET /federation/received-assets?q=...
//
// It is a filter of the list the caller already gets, evaluated in the
// list's own statement, after the viewing rule and before the limit and
// the cursor: no index, no cache, no new table, nothing kept between
// requests. A record matches when q is in one of the two texts the
// caller is already shown for it:
//
//   - the file name of its first original, as the list shows it (the
//     sender's declared name);
//   - the title of its current metadata snapshot, chosen exactly as the
//     detail's current_metadata is: assetingest.CurrentSnapshotFrom (the
//     newest snapshot bound to a version held as complete or superseded,
//     with no tombstone kept) and boundPublicSQL (that version is held as
//     public). A null title matches nothing, and when the newest snapshot
//     is withheld no older snapshot and no declared claim stands in for
//     it.
//
// The declared description in the record (`declared`) is never matched:
// the detail never shows it as current (it is the original record's
// claims, which current_metadata never replaces). A record whose asset
// has a tombstone kept never matches.
//
// q is trimmed of surrounding white space and must then be 1 to 200
// characters of valid UTF-8 without a NUL. Matching is a literal,
// case-insensitive substring: strpos over lower() under the database's
// collation, so `%`, `_` and `\` are ordinary characters, and q is always
// a bound parameter.
package receivedassets

import (
	"strings"
	"unicode/utf8"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetingest"
)

// searchMaxRunes is the longest q, in characters, after trimming.
const searchMaxRunes = 200

// searchTerm is the trimmed q, or the reason it is refused. A nil q is
// no search (ok, term "").
func searchTerm(q *string) (term string, refusal string) {
	if q == nil {
		return "", ""
	}
	if !utf8.ValidString(*q) || strings.ContainsRune(*q, 0) {
		return "", "q must be valid text"
	}
	t := strings.TrimSpace(*q)
	if n := utf8.RuneCountInString(t); n < 1 || n > searchMaxRunes {
		return "", "q must be 1 to 200 characters"
	}
	return t, ""
}

// searchSQL is the list's search conjunct (it starts with " AND ") for the
// record r, its first original f (the list's summary join) and the bound
// term p. The record's peer and asset are taken into o first, because
// inside the shared snapshot selection r names the revision.
func searchSQL(p string) string {
	return ` AND ` + noTombstoneSQL + `
		   AND (strpos(lower(f.declared_original_filename), lower(` + p + `::text)) > 0
		        OR EXISTS (SELECT 1 FROM (SELECT r.peer_id AS peer_id, r.origin_asset_uri AS asset_uri) o
		                   CROSS JOIN LATERAL (SELECT m.snapshot->>'title' AS title, r.version_uri, r.file_set_sha256` +
		assetingest.CurrentSnapshotFrom("o.peer_id", "o.asset_uri") + `) cs
		                    WHERE strpos(lower(cs.title), lower(` + p + `::text)) > 0
		                      AND ` + boundPublicSQL("cs.version_uri", "cs.file_set_sha256") + `))`
}
