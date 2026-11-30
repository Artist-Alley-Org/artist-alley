// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package emit

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

// #1594: an aa:AssetVersion records the identification snapshot it was
// given, as "identification", beside its other references; with none it
// records no such member at all, so the delivery sends none.
func TestAssetVersion_RecordsTheIdentificationSnapshotOnlyWhenGiven(t *testing.T) {
	actor := ActorContext{UserRef: 7, Username: "alice", BaseURL: "https://studio-a.example"}
	ref := AssetVersionRef{AssetID: uuid.New(), VersionID: uuid.New(), ShareID: uuid.New(), ShareActivityID: uuid.New(),
		PeerURL: "https://peer.example", Flags: &AssetFlags{Mature: true, AIProvenance: "none"}}

	none := AssetVersion(actor, ref).Activity.Payload
	if _, ok := none["identification"]; ok {
		t.Fatalf("recorded an identification without one: %v", none)
	}

	snap := map[string]any{"v": 1, "role": "original", "object_hash": "ab", "size_bytes": 3, "puid": "fmt/43"}
	ref.Identification = snap
	with := AssetVersion(actor, ref).Activity.Payload
	got, _ := json.Marshal(with["identification"])
	want, _ := json.Marshal(snap)
	if string(got) != string(want) {
		t.Fatalf("identification %s, want %s", got, want)
	}
	for _, k := range []string{"share_id", "share_activity_id", "asset_id", "version_id", "mature", "ai_provenance"} {
		if a, b := with[k], none[k]; a != b {
			t.Fatalf("%s changed with an identification: %v vs %v", k, a, b)
		}
	}
	if _, ok := with["descriptive"]; ok {
		t.Fatal("an identification added a descriptive member")
	}
}
