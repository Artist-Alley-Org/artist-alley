// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package signature holds the one reviewed siegfried signature file the
// format identification helper loads (#1594), and the manifest that
// describes it semantically.
//
// The two are deliberately separate identities:
//
//   - The manifest (manifest.json) pins the tool version, the exact
//     signature sources and their SHA-256, the roy build arguments, the
//     matching policy and the classification policy. Its SHA-256 is the
//     identifier fingerprint (formatid.ExpectedFingerprint), the key a
//     later re-identification compares. Anything that can change a
//     result changes the manifest.
//   - The artifact (formats.sig) is the serialised build of those inputs.
//     roy writes a timestamp and iterates a map while serialising, so two
//     builds of the same inputs differ in bytes; its SHA-256
//     (formatid.ArtifactSHA256) is packaging evidence only, never a
//     re-identification key. This file is the one reviewed build and is
//     committed, not rebuilt by the image.
//
// Only the helper (cmd/aa-format-identify) embeds this package; the web
// process never links the signature or the parser.
package signature

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

//go:embed formats.sig
var artifact []byte

//go:embed manifest.json
var manifest []byte

// FingerprintPrefix versions the fingerprint scheme itself.
const FingerprintPrefix = "formatid-v1:"

// Artifact returns a copy of the packaged signature file.
func Artifact() []byte { return bytes.Clone(artifact) }

// ArtifactSHA256 is the hex SHA-256 of the packaged signature file.
func ArtifactSHA256() string {
	sum := sha256.Sum256(artifact)
	return hex.EncodeToString(sum[:])
}

// ManifestBytes returns a copy of the committed manifest.
func ManifestBytes() []byte { return bytes.Clone(manifest) }

// Fingerprint is the semantic identifier fingerprint: the scheme prefix
// and the SHA-256 of the committed manifest bytes.
func Fingerprint() string {
	sum := sha256.Sum256(manifest)
	return FingerprintPrefix + hex.EncodeToString(sum[:])
}

// Manifest is the parsed manifest, for the fields code checks.
type Manifest struct {
	Schema string `json:"schema"`
	Tool   struct {
		Name    string `json:"name"`
		Module  string `json:"module"`
		Version string `json:"version"`
	} `json:"tool"`
	SignatureSources []struct {
		File                         string `json:"file"`
		From                         string `json:"from"`
		PronomBinarySignatureVersion int    `json:"pronom_binary_signature_version"`
		SHA256                       string `json:"sha256"`
	} `json:"signature_sources"`
	ContainerSignatures any `json:"container_signatures"`
	Build               struct {
		Tool string   `json:"tool"`
		Args []string `json:"args"`
	} `json:"build"`
	IdentifierDetails string `json:"identifier_details"`
	MatchingPolicy    struct {
		Evidence     string `json:"evidence"`
		Multi        string `json:"multi"`
		MaxBOFBytes  int    `json:"max_bof_bytes"`
		MaxEOFBytes  int    `json:"max_eof_bytes"`
		Container    bool   `json:"container"`
		Filename     bool   `json:"filename"`
		DeclaredMIME bool   `json:"declared_mime"`
		Text         bool   `json:"text"`
		XML          bool   `json:"xml"`
		RIFF         bool   `json:"riff"`
	} `json:"matching_policy"`
	ClassificationPolicy string `json:"classification_policy"`
}

// Load parses the committed manifest strictly.
func Load() (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(manifest))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("signature: manifest: %w", err)
	}
	return m, nil
}
