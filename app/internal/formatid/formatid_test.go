// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package formatid

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid/signature"
)

func byteMatch(puid string) Match {
	return Match{PUID: puid, Format: "f " + puid, Basis: "byte match at 0, 8"}
}

func TestClassify(t *testing.T) {
	unknown := Match{PUID: "UNKNOWN", Warning: "no match"}
	cases := []struct {
		name    string
		matches []Match
		size    int64
		detErr  bool
		outcome string
		reason  string
		puid    string
		cands   int
	}{
		{"one byte match", []Match{byteMatch("fmt/11")}, 10, false, Identified, ReasonUniqueByteMatch, "fmt/11", 0},
		{"x-fmt", []Match{byteMatch("x-fmt/263")}, 10, false, Identified, ReasonUniqueByteMatch, "x-fmt/263", 0},
		{"same PUID twice is one format", []Match{byteMatch("fmt/11"), byteMatch("fmt/11")}, 10, false, Identified, ReasonUniqueByteMatch, "fmt/11", 0},
		{"two formats", []Match{byteMatch("fmt/43"), byteMatch("fmt/41")}, 10, false, Ambiguous, ReasonMultipleMatches, "", 2},
		{"no match", []Match{unknown}, 10, false, Unknown, ReasonNoMatch, "", 0},
		{"nothing reported", nil, 10, false, Unknown, ReasonNoMatch, "", 0},
		{"empty input", []Match{unknown}, 0, false, Unknown, ReasonEmptyInput, "", 0},
		{"empty input wins over a detector error", nil, 0, true, Unknown, ReasonEmptyInput, "", 0},
		{"detector error voids a match", []Match{byteMatch("fmt/11")}, 10, true, Failed, ReasonDetectorError, "", 0},
		{"warning is weak", []Match{{PUID: "fmt/11", Basis: "byte match at 0, 8", Warning: "extension mismatch"}}, 10, false, Unknown, ReasonWeakMatch, "", 1},
		{"extension basis is weak", []Match{{PUID: "fmt/11", Basis: "extension match png"}}, 10, false, Unknown, ReasonWeakMatch, "", 1},
		{"malformed PUID", []Match{byteMatch("fmt/../1")}, 10, false, Failed, ReasonProtocolError, "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := Classify(c.matches, c.size, c.detErr)
			if d.Outcome != c.outcome || d.Reason != c.reason || len(d.Candidates) != c.cands {
				t.Fatalf("got %s/%s with %d candidates, want %s/%s with %d", d.Outcome, d.Reason, len(d.Candidates), c.outcome, c.reason, c.cands)
			}
			got := ""
			if d.Match != nil {
				got = d.Match.PUID
			}
			if got != c.puid {
				t.Fatalf("PUID %q, want %q", got, c.puid)
			}
			if (d.Outcome == Identified) != (d.Match != nil) {
				t.Fatal("only identified carries a match")
			}
		})
	}
}

func TestDecode_RefusesWhatIsNotExactlyOneBoundedResponse(t *testing.T) {
	ok := `{"protocol":1,"tool":"siegfried","tool_version":"1.11.9","fingerprint":"f","size":1,"outcome":"unknown","reason":"no_match","detector_error":false,"matches":[]}`
	if _, err := Decode([]byte(ok)); err != nil {
		t.Fatalf("valid response refused: %v", err)
	}
	many := `{"protocol":1,"matches":[` + strings.TrimSuffix(strings.Repeat(`{"puid":"fmt/1"},`, maxMatches+1), ",") + `]}`
	for name, in := range map[string]string{
		"unknown field": strings.Replace(ok, `"size":1`, `"size":1,"extra":true`, 1),
		"trailing data": ok + ` {}`,
		"not json":      "identified fmt/11",
		"too many":      many,
		"long field":    strings.Replace(ok, `"f"`, strconv.Quote(strings.Repeat("a", maxFieldLength+1)), 1),
	} {
		if _, err := Decode([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestPins: the constants this package checks responses against are the
// packaged signature's, and the fingerprint is the manifest's, not the
// artifact's.
func TestPins(t *testing.T) {
	if got := signature.Fingerprint(); got != ExpectedFingerprint {
		t.Fatalf("manifest fingerprint %s, ExpectedFingerprint %s", got, ExpectedFingerprint)
	}
	if got := signature.ArtifactSHA256(); got != ArtifactSHA256 {
		t.Fatalf("artifact sha256 %s, ArtifactSHA256 %s", got, ArtifactSHA256)
	}
	if n := len(signature.Artifact()); n != ArtifactSize {
		t.Fatalf("artifact size %d, ArtifactSize %d", n, ArtifactSize)
	}
	if strings.Contains(ExpectedFingerprint, ArtifactSHA256) {
		t.Fatal("the fingerprint must not be the artifact checksum")
	}
	m, err := signature.Load()
	if err != nil {
		t.Fatal(err)
	}
	if m.Tool.Name != Tool || m.Tool.Version != "v"+ToolVersion {
		t.Fatalf("manifest tool %s %s", m.Tool.Name, m.Tool.Version)
	}
	p := m.MatchingPolicy
	if p.Container || p.Filename || p.DeclaredMIME || p.Text || p.XML || p.RIFF || p.Multi != "comprehensive" || m.ContainerSignatures != nil {
		t.Fatalf("matching policy %+v", p)
	}
	if len(m.SignatureSources) != 1 || m.SignatureSources[0].SHA256 != "c7c328dd0e131947667e9b94294c5d47e0b6ec8ec3040b7fd542ac605ecc6ec5" {
		t.Fatalf("signature sources %+v", m.SignatureSources)
	}
}

// TestParserStaysInTheHelper: no package of the application links
// siegfried or the helper, except the helper and its command.
func TestParserStaysInTheHelper(t *testing.T) {
	root := filepath.Join("..", "..")
	allowed := map[string]bool{
		filepath.Join(root, "internal", "formatid", "helper"): true,
		filepath.Join(root, "cmd", "aa-format-identify"):      true,
	}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", "testdata", "static_assets":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || allowed[filepath.Dir(path)] {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if strings.HasPrefix(p, "github.com/richardlehane/") || p == "github.com/Artist-Alley-Org/artist-alley/app/internal/formatid/helper" {
				t.Errorf("%s imports %s", path, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "cmd", "aa", "main.go")); err != nil {
		t.Fatalf("walk root is not app/: %v", err)
	}
}
