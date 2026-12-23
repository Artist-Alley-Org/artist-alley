// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1594: the §17.2.4 identification of an announced version's original,
// against a live database: captured when the announcement is recorded,
// only from this instance's own identified result for exactly the sealed
// original's bytes under the current fingerprint, and replayed exactly
// as recorded. Skips without AA_DB_PASSWORD.

package assetsend_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

const earlierFingerprint = "formatid-v1:1111111111111111111111111111111111111111111111111111111111111111"

// firstGeneration gives hash's original row generation 1, as a real
// write does (fx inserts it at the column default, 0, which no result
// can be observed at), and removes the identification request that the
// change makes (migration 00107).
func (f *fx) firstGeneration(hash string) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE storage_variants SET generation = 1
		WHERE object_hash = $1 AND variant_key = 'original' AND generation = 0`, hash); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM jobs WHERE type = 'storage.format_identify' AND payload->>'object_hash' = $1`, hash)
	})
}

// identify records a result for hash (3 bytes, as fx stores) under
// fingerprint, straight into storage_format_identifications so every
// outcome can be set up exactly; the table's own guard still requires a
// verified local original of that size and generation.
func (f *fx) identify(hash, outcome, fingerprint string) {
	f.t.Helper()
	var (
		reason                                     string
		puid, name, version, mime, basis, observed *string
		size                                       *int64
		candidates                                 = []string{}
	)
	three := int64(3)
	f.firstGeneration(hash)
	switch outcome {
	case formatid.Identified:
		reason, puid, name, version, mime, basis = formatid.ReasonUniqueByteMatch, ptr("fmt/43"), ptr("JPEG File Interchange Format"), ptr("1.01"), ptr("image/jpeg"), ptr("byte match at [[0 3]] SECRET-BASIS")
		observed, size = &hash, &three
	case formatid.Ambiguous:
		reason, candidates, observed, size = formatid.ReasonMultipleMatches, []string{"fmt/41", "fmt/43"}, &hash, &three
	case formatid.Unknown:
		reason, observed, size = formatid.ReasonNoMatch, &hash, &three
	case formatid.Failed:
		reason = formatid.ReasonTimeout
	}
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO storage_format_identifications (object_hash, observed_sha256, observed_size_bytes,
		    observed_generation, tool, tool_version, fingerprint, signature_sha256, outcome, reason, puid, format_name, format_version, mime, basis,
		    candidate_puids)
		SELECT $1, $2, $3, sv.generation, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15
		  FROM storage_variants sv WHERE sv.object_hash = $1 AND sv.variant_key = 'original'`,
		hash, observed, size, formatid.Tool, formatid.ToolVersion, fingerprint, formatid.ArtifactSHA256, outcome, reason, puid, name, version, mime, basis,
		candidates); err != nil {
		f.t.Fatalf("identify %s: %v", outcome, err)
	}
}

// recorded is the identification snapshot a grant's announcement holds.
func recorded(t *testing.T, g grant) map[string]any {
	t.Helper()
	var p map[string]json.RawMessage
	if err := json.Unmarshal(g.payload, &p); err != nil {
		t.Fatal(err)
	}
	raw, ok := p["identification"]
	if !ok {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// newPeer is another connected peer with both asset profiles, so one
// asset can be granted twice (one live share per peer).
func (f *fx) newPeer() uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status,
		    handshake_by_user_ref, capabilities)
		VALUES ($1, 'receiver 2', 'k', TRUE, 'connected', $2, '["share-lifecycle-1","archival-1","original-transfer-1"]'::jsonb)
		RETURNING id`, "https://receiver-"+uuid.NewString()[:8]+".example", f.owner).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id) })
	return id
}

// onPeer runs fn with the fixture aimed at peer, then restores it.
func (f *fx) onPeer(peer uuid.UUID, fn func()) {
	saved := f.peer
	f.peer = peer
	defer func() { f.peer = saved }()
	fn()
}

// rawOriginal is the original file object of a built member, as sent.
func (f *fx) rawOriginal(g grant) map[string]json.RawMessage {
	f.t.Helper()
	raw, err := f.src.Member(context.Background(), g.announcement, f.peer, g.objectURI, g.payload)
	if err != nil {
		f.t.Fatal(err)
	}
	var m struct {
		Files []map[string]json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		f.t.Fatal(err)
	}
	for _, file := range m.Files {
		if string(file["role"]) == `"original"` {
			return file
		}
	}
	f.t.Fatal("no original file")
	return nil
}

func TestIdentification_ClaimedFromTheVerifiedLocalResultOnly(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.newAsset("public", true)
	f.firstGeneration(a.hash)
	// The real persistence path, as the worker records it.
	if _, err := storage.NewService(nil, f.pool).RecordFormatIdentification(ctx, storage.FormatIdentification{
		ObjectHash: a.hash, Observed: &storage.ObservedBytes{SHA256: a.hash, Size: 3}, Tool: formatid.Tool, ToolVersion: formatid.ToolVersion,
		Fingerprint: formatid.ExpectedFingerprint, SignatureSHA256: formatid.ArtifactSHA256, Outcome: formatid.Identified,
		Reason: formatid.ReasonUniqueByteMatch, PUID: "fmt/43", FormatName: "JPEG File Interchange Format", MIME: "image/jpeg",
		Basis: "byte match at [[0 3]] SECRET-BASIS", ObservedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	g := f.grantAndRecord(a, nil)
	f.shareDelivered(g, "sent")

	snap := recorded(t, g)
	if snap == nil || snap["object_hash"] != a.hash || snap["size_bytes"] != float64(3) || snap["role"] != "original" ||
		snap["puid"] != "fmt/43" || snap["fingerprint"] != formatid.ExpectedFingerprint {
		t.Fatalf("recorded snapshot %v", snap)
	}
	m, err := f.member(g)
	if err != nil {
		t.Fatal(err)
	}
	orig := m.Files[0]
	if orig.Identification == nil || orig.Identification.PUID != "fmt/43" || orig.Identification.Tool.Name != formatid.Tool ||
		orig.Identification.Tool.Version != formatid.ToolVersion {
		t.Fatalf("identification %+v", orig.Identification)
	}
	// The declared type, checksums and size are the sealed file's own.
	if orig.MediaType != "image/png" || orig.ContentURI != "cas://"+a.hash || len(orig.Checksums) != 1 || orig.Checksums[0].Value != a.hash || *orig.Size != 3 {
		t.Fatalf("original %+v", orig)
	}
	// On the wire: puid and tool {name, version}, nothing else.
	file := f.rawOriginal(g)
	var ident map[string]json.RawMessage
	if err := json.Unmarshal(file["identification"], &ident); err != nil || len(ident) != 2 {
		t.Fatalf("identification on the wire %s", file["identification"])
	}
	var tool map[string]json.RawMessage
	if err := json.Unmarshal(ident["tool"], &tool); err != nil || len(tool) != 2 || string(tool["name"]) != `"siegfried"` {
		t.Fatalf("tool on the wire %s", ident["tool"])
	}
	raw, _ := f.src.Member(ctx, g.announcement, f.peer, g.objectURI, g.payload)
	for _, leak := range []string{"SECRET-BASIS", "byte match", formatid.ExpectedFingerprint, formatid.ArtifactSHA256, "unique_byte_match", "image/jpeg",
		"JPEG File Interchange", "observed", "fingerprint"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("the member carries %q: %s", leak, raw)
		}
	}
}

func TestIdentification_NothingIsClaimedWithoutExactEvidence(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fx, a asset)
	}{
		{"no result", func(*fx, asset) {}},
		{"ambiguous", func(f *fx, a asset) { f.identify(a.hash, formatid.Ambiguous, formatid.ExpectedFingerprint) }},
		{"unknown", func(f *fx, a asset) { f.identify(a.hash, formatid.Unknown, formatid.ExpectedFingerprint) }},
		{"failed", func(f *fx, a asset) { f.identify(a.hash, formatid.Failed, formatid.ExpectedFingerprint) }},
		{"identified under an earlier fingerprint", func(f *fx, a asset) { f.identify(a.hash, formatid.Identified, earlierFingerprint) }},
		{"identified, but the original is no longer verified", func(f *fx, a asset) {
			f.identify(a.hash, formatid.Identified, formatid.ExpectedFingerprint)
			if _, err := f.pool.Exec(context.Background(), `UPDATE storage_variants SET fixity_status = 'mismatch' WHERE object_hash = $1 AND variant_key = 'original'`, a.hash); err != nil {
				f.t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			a := f.newAsset("public", true)
			c.setup(f, a)
			g := f.grantAndRecord(a, nil)
			f.shareDelivered(g, "sent")
			if snap := recorded(t, g); snap != nil {
				t.Fatalf("recorded %v", snap)
			}
			raw, err := f.src.Member(context.Background(), g.announcement, f.peer, g.objectURI, g.payload)
			if err == nil && strings.Contains(string(raw), "identification") {
				t.Fatalf("sent %s", raw)
			}
		})
	}

	// A version that is still a draft when the share is granted records
	// none, and keeps none after it is sealed and identified.
	t.Run("unsealed at recording", func(t *testing.T) {
		f := newFx(t)
		a := f.newAsset("public", false)
		g := f.grantAndRecord(a, nil)
		f.shareDelivered(g, "sent")
		f.seal(a)
		f.identify(a.hash, formatid.Identified, formatid.ExpectedFingerprint)
		if snap := recorded(t, g); snap != nil {
			t.Fatalf("recorded %v", snap)
		}
		if file := f.rawOriginal(g); file["identification"] != nil {
			t.Fatalf("sent %s", file["identification"])
		}
	})
}

// What an activity was recorded to claim is what every delivery of it
// sends: a result that appears later, a later fingerprint's result, and
// retries change nothing; a later announcement captures what is eligible
// then.
func TestIdentification_ReplaySendsWhatWasRecorded(t *testing.T) {
	f := newFx(t)
	a := f.newAsset("public", true)
	before := f.grantAndRecord(a, nil)
	f.shareDelivered(before, "sent")
	if file := f.rawOriginal(before); file["identification"] != nil {
		t.Fatal("claimed before any result")
	}
	f.identify(a.hash, formatid.Identified, formatid.ExpectedFingerprint)
	if file := f.rawOriginal(before); file["identification"] != nil {
		t.Fatal("a result recorded after the announcement was added to it")
	}

	// A later share of the same version, to another peer, is a later
	// announcement: it captures the result.
	f.onPeer(f.newPeer(), func() {
		after := f.grantAndRecord(a, nil)
		f.shareDelivered(after, "sent")
		first := f.rawOriginal(after)
		if first["identification"] == nil {
			t.Fatal("a later announcement did not capture the result")
		}
		// A later tool or signature version's result for the same bytes.
		f.identify(a.hash, formatid.Identified, "formatid-v1:"+strings.Repeat("2", 64))
		again := f.rawOriginal(after)
		if string(first["identification"]) != string(again["identification"]) {
			t.Fatalf("a retry changed the claim: %s then %s", first["identification"], again["identification"])
		}
		raw1, _ := f.src.Member(context.Background(), after.announcement, f.peer, after.objectURI, after.payload)
		raw2, _ := f.src.Member(context.Background(), after.announcement, f.peer, after.objectURI, after.payload)
		if string(raw1) != string(raw2) {
			t.Fatal("two deliveries of one activity differ")
		}
	})
	if file := f.rawOriginal(before); file["identification"] != nil {
		t.Fatal("the earlier announcement gained the claim")
	}
}

// A record from before #1594 has no identification and sends none; a
// recorded snapshot that is malformed or does not name the sealed
// original refuses the delivery rather than sending a different claim.
func TestIdentification_LegacyAndInconsistentRecords(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.newAsset("public", true)
	f.identify(a.hash, formatid.Identified, formatid.ExpectedFingerprint)
	g := f.grantAndRecord(a, nil)
	f.shareDelivered(g, "sent")
	var p map[string]json.RawMessage
	if err := json.Unmarshal(g.payload, &p); err != nil || p["identification"] == nil {
		t.Fatalf("payload %s", g.payload)
	}
	with := func(edit func(m map[string]any)) []byte {
		var snap map[string]any
		_ = json.Unmarshal(p["identification"], &snap)
		edit(snap)
		q := map[string]json.RawMessage{}
		for k, v := range p {
			q[k] = v
		}
		raw, _ := json.Marshal(snap)
		q["identification"] = raw
		out, _ := json.Marshal(q)
		return out
	}
	legacy := map[string]json.RawMessage{}
	for k, v := range p {
		if k != "identification" {
			legacy[k] = v
		}
	}
	legacyRaw, _ := json.Marshal(legacy)
	raw, err := f.src.Member(ctx, g.announcement, f.peer, g.objectURI, legacyRaw)
	if err != nil || strings.Contains(string(raw), "identification") {
		t.Fatalf("legacy record: %v %s", err, raw)
	}
	nullRaw := with(func(map[string]any) {})
	var asNull map[string]json.RawMessage
	_ = json.Unmarshal(nullRaw, &asNull)
	asNull["identification"] = json.RawMessage("null")
	nullRaw, _ = json.Marshal(asNull)
	if raw, err := f.src.Member(ctx, g.announcement, f.peer, g.objectURI, nullRaw); err != nil || strings.Contains(string(raw), "identification") {
		t.Fatalf("null identification: %v %s", err, raw)
	}
	for name, edit := range map[string]func(m map[string]any){
		"another object":   func(m map[string]any) { m["object_hash"] = strings.Repeat("e", 64) },
		"another size":     func(m map[string]any) { m["size_bytes"] = 4 },
		"an access role":   func(m map[string]any) { m["role"] = "access" },
		"another version":  func(m map[string]any) { m["v"] = 2 },
		"no tool":          func(m map[string]any) { m["tool_name"] = "" },
		"a malformed PUID": func(m map[string]any) { m["puid"] = "fmt/one" },
		"no fingerprint":   func(m map[string]any) { delete(m, "fingerprint") },
		"a non-text tool":  func(m map[string]any) { m["tool_version"] = "1.11\n9" },
	} {
		if _, err := f.src.Member(ctx, g.announcement, f.peer, g.objectURI, with(edit)); !errors.Is(err, federation.ErrNotFederated) {
			t.Fatalf("%s: %v, want a final refusal", name, err)
		}
	}
}

// The claim is about bytes: an access copy never carries one, even when
// its object is identified as another asset's original; a later version
// over other bytes is not claimed from an earlier version's result; two
// local assets over the same identified bytes both carry it; a remote
// asset over those bytes is not announced at all.
func TestIdentification_AccessCopiesOtherVersionsAndRemoteAssets(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()

	// Bytes identified as a local asset's original, then used as another
	// version's access copy.
	donor := f.newAsset("public", true)
	f.identify(donor.hash, formatid.Identified, formatid.ExpectedFingerprint)
	a := f.newAsset("public", false)
	if _, err := f.pool.Exec(ctx, `INSERT INTO storage_variants (object_hash, variant_key, size_bytes, content_type, content_sha256, content_size_bytes,
		    digest_source, fixity_status) VALUES ($1, 'hires', 3, 'image/webp', $2, 3, 'write', 'verified')`, a.hash, donor.hash); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id) VALUES ($1, 'version_promote', $2)`,
		donor.hash, "identification-test-"+a.id.String()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE pin_subject_id = $1`, "identification-test-"+a.id.String())
		_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1 AND variant_key = 'hires'`, a.hash)
	})
	entry := `[{"role":"access","object_hash":"` + donor.hash + `","size_bytes":3,"media_type":"image/webp","derived_from_hash":"` + a.hash + `","derived_variant_key":"hires"}]`
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT asset_version_seal($1, $2::jsonb)`, a.version, entry)
		return err
	}); err != nil {
		t.Fatalf("seal with an access copy: %v", err)
	}
	g := f.grantAndRecord(a, nil)
	f.shareDelivered(g, "sent")
	m, err := f.member(g)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 2 {
		t.Fatalf("files %+v", m.Files)
	}
	for _, file := range m.Files {
		if file.Identification != nil {
			t.Fatalf("%s file carries %+v", file.Role, file.Identification)
		}
	}

	// v1 identified; v2 over new bytes, announced by the seal's catch-up,
	// claims nothing.
	b := f.newAsset("public", true)
	f.identify(b.hash, formatid.Identified, formatid.ExpectedFingerprint)
	gb := f.grantAndRecord(b, nil)
	f.shareDelivered(gb, "sent")
	if file := f.rawOriginal(gb); file["identification"] == nil {
		t.Fatal("v1 not claimed")
	}
	ids, err := f.sealNext(&b, 2, true, nil)
	if err != nil || len(ids) != 1 {
		t.Fatalf("seal v2: %v %v", ids, err)
	}
	var objectURI string
	var payload []byte
	if err := f.pool.QueryRow(ctx, `SELECT object_uri, payload FROM activities WHERE id = $1`, ids[0]).Scan(&objectURI, &payload); err != nil {
		t.Fatal(err)
	}
	v2 := grant{share: gb.share, shareActivity: gb.shareActivity, announcement: ids[0], objectURI: objectURI, payload: payload}
	if snap := recorded(t, v2); snap != nil {
		t.Fatalf("v2 recorded %v", snap)
	}
	if file := f.rawOriginal(v2); file["identification"] != nil {
		t.Fatal("v2 claimed v1's result")
	}

	// Two local assets over the same identified bytes both claim it (an
	// owner holds one asset per hash, so the twin has its own owner).
	var twinOwner int64
	if err := f.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Twin owner', 1) RETURNING ref`,
		"as-"+uuid.NewString()[:8]).Scan(&twinOwner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref = $1`, twinOwner)
		_, _ = f.pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, twinOwner)
	})
	twinID := uuid.New()
	if _, err := f.pool.Exec(ctx, `INSERT INTO assets (id, title, asset_type, owner_user_ref, file_hash, file_size_bytes, sensitivity)
		VALUES ($1, 'Twin', 1, $2, $3, 3, 'public')`, twinID, twinOwner, donor.hash); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, twinID) })
	var twinVersion uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT current_version_id FROM assets WHERE id = $1`, twinID).Scan(&twinVersion); err != nil {
		t.Fatal(err)
	}
	twin := asset{id: twinID, version: twinVersion, hash: donor.hash, uri: base + "/assets/" + twinID.String()}
	f.seal(twin)
	gt := f.grantAndRecord(twin, nil)
	f.shareDelivered(gt, "sent")
	if file := f.rawOriginal(gt); file["identification"] == nil {
		t.Fatal("the second local asset over the identified bytes is not claimed")
	}

	// A remote asset over the identified bytes is never announced.
	remoteID := uuid.New()
	if _, err := f.pool.Exec(ctx, `INSERT INTO assets (id, title, asset_type, owner_user_ref, file_hash, file_size_bytes, sensitivity, origin_server_id)
		VALUES ($1, 'Remote', 1, NULL, $2, 3, 'public', $3)`, remoteID, donor.hash, uuid.New()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, remoteID) })
	if gr := f.grantAndRecord(asset{id: remoteID, hash: donor.hash}, nil); gr.announcement != uuid.Nil {
		t.Fatal("a remote asset was announced")
	}
}
