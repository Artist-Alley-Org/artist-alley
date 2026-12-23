// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The format identification claim of an announced version's original
// (#1594, spec v1 §17.2.4).
//
// # What is claimed
//
// An aa:AssetVersion's original file carries `identification` ({puid,
// tool: {name, version}}) only when this instance identified exactly
// those bytes itself: the sealed version of a LOCAL asset has, as its
// one original (asset_version_files, role original), an object whose
// stored original row is verified for that address and size, and whose
// format identification under the fingerprint this server's worker uses
// (formatid.ExpectedFingerprint) is `identified`, with a PUID, from a
// complete read whose observed hash and size are that address and size.
// Nothing else is ever claimed: no access or preview copy, no ambiguous,
// unknown or failed attempt, no result under another fingerprint, no
// unsealed version, no remote or received asset. The declared mediaType,
// the checksums, the filename and the rest of the member are unchanged:
// the identification sits beside the declared type and never replaces
// it. Only the PUID and the tool's name and version go on the wire; the
// observed hashes, the reason, the result's id, its basis, the signature
// details and the fingerprint stay local.
//
// # When it is decided (capture), and replay
//
// The claim is captured when the announcement is recorded (announce),
// in the same transaction and under the same lock of the asset row as
// its flags and descriptive snapshot, and recorded in its local record
// as "identification" (an identificationSnapshot). The delivery worker
// never looks the result up: it sends exactly what was captured, after
// checking that the snapshot still names the version's sealed original
// (its role, address and size; a sealed file set never changes), and
// refuses the delivery for good if it does not. A record without the
// member (captured as nothing to claim, or recorded before #1594) sends
// no identification. So a result that arrives after the announcement was
// recorded, a later tool or signature version, and any retry never make
// an already recorded activity gain, change or lose the claim. Sealing
// and sharing never wait for an identification; a later announcement of
// the version (a new share, or the catch-up of a later seal) captures
// what is eligible then. Flag and metadata Updates never carry one.
package assetsend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// identificationV is the version of a recorded identificationSnapshot.
const identificationV = 1

// identificationSnapshot is an announcement's recorded identification
// claim: the bytes it is about and what is said about them. Local only;
// the wire carries the PUID and tool alone (claim).
type identificationSnapshot struct {
	V           int    `json:"v"`
	Role        string `json:"role"` // always "original"
	ObjectHash  string `json:"object_hash"`
	SizeBytes   int64  `json:"size_bytes"`
	PUID        string `json:"puid"`
	ToolName    string `json:"tool_name"`
	ToolVersion string `json:"tool_version"`
	// Fingerprint is the identifier fingerprint the result was recorded
	// under (formatid), kept for the record; never sent.
	Fingerprint string `json:"fingerprint"`
}

// puidPattern is §17.2.4's PUID shape, as federation.ParseArchivalAsset
// checks it.
var puidPattern = regexp.MustCompile(`^(x-)?fmt/[0-9]{1,6}$`)

// wellFormed reports whether the snapshot can be sent as §17.2.4 asks.
func (s identificationSnapshot) wellFormed() bool {
	return s.V == identificationV && s.Role == "original" && sha256Hex(s.ObjectHash) && s.SizeBytes >= 0 &&
		puidPattern.MatchString(s.PUID) && shortText(s.ToolName) && shortText(s.ToolVersion) && s.Fingerprint != ""
}

func sha256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// shortText is a non-empty single-line value within §17's short-text
// bound.
func shortText(s string) bool {
	if s == "" || len(s) > federation.ArchivalMaxShortText || !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// claim is the wire member (§17.2.4).
func (s identificationSnapshot) claim() *federation.ArchivalIdentification {
	return &federation.ArchivalIdentification{PUID: s.PUID, Tool: federation.ArchivalTool{Name: s.ToolName, Version: s.ToolVersion}}
}

// captureIdentification is the identification claim of versionID's
// sealed original under fingerprint, or nil when there is nothing this
// instance may claim (see the file header). It runs in the recording
// transaction, under the caller's lock of the asset row.
func captureIdentification(ctx context.Context, tx pgx.Tx, assetID, versionID uuid.UUID, fingerprint string) (*identificationSnapshot, error) {
	snap := identificationSnapshot{V: identificationV, Role: "original", Fingerprint: fingerprint}
	err := tx.QueryRow(ctx, `
		SELECT f.object_hash, f.size_bytes, fi.puid, fi.tool, fi.tool_version
		  FROM asset_versions v
		  JOIN assets a ON a.id = v.asset_id AND a.origin_server_id IS NULL
		  JOIN asset_version_files f ON f.version_id = v.id AND f.role = 'original'
		                            AND f.object_hash = v.original_hash AND f.size_bytes = v.original_size_bytes
		  JOIN storage_variants sv ON sv.object_hash = f.object_hash AND sv.variant_key = 'original'
		                          AND sv.fixity_status = 'verified' AND sv.content_sha256 = f.object_hash
		                          AND sv.content_size_bytes = f.size_bytes
		  JOIN storage_format_identifications fi ON fi.object_hash = f.object_hash AND fi.fingerprint = $3
		                          AND fi.outcome = 'identified' AND fi.puid IS NOT NULL
		                          AND fi.observed_sha256 = f.object_hash AND fi.observed_size_bytes = f.size_bytes
		 WHERE v.id = $2 AND v.asset_id = $1 AND v.sealed_at IS NOT NULL`,
		assetID, versionID, fingerprint).Scan(&snap.ObjectHash, &snap.SizeBytes, &snap.PUID, &snap.ToolName, &snap.ToolVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("assetsend: read the original's format identification: %w", err)
	}
	if !snap.wellFormed() {
		return nil, nil
	}
	return &snap, nil
}

// materializeIdentification is the wire claim of a recorded snapshot for
// the version whose sealed file set is sealed: nil when none was
// recorded; a final refusal when the record is malformed or does not
// name exactly that set's original.
func materializeIdentification(raw json.RawMessage, sealed []versionFile) (*federation.ArchivalIdentification, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var snap identificationSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil || !snap.wellFormed() {
		return nil, refused("the recorded format identification is not a version %d claim", identificationV)
	}
	originals := 0
	matches := false
	for _, f := range sealed {
		if f.role != "original" {
			continue
		}
		originals++
		matches = f.hash == snap.ObjectHash && f.size == snap.SizeBytes
	}
	if originals != 1 || !matches {
		return nil, refused("the recorded format identification does not name the version's sealed original")
	}
	return snap.claim(), nil
}
