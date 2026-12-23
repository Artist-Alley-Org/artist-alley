// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Unit tests for the archival-1 validators (#1513) that the
// conformance vectors under testdata/conformance/archival-1 do not
// reach: bounded reads, member placement and per-type requirements.

package federation_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

type endless struct{ n int64 }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	e.n += int64(len(p))
	return len(p), nil
}

func listedFile(content string) federation.ArchivalFile {
	sum := sha256.Sum256([]byte(content))
	h := hex.EncodeToString(sum[:])
	size := int64(len(content))
	return federation.ArchivalFile{
		Role: "original", ContentURI: "cas://" + h, Size: &size, MediaType: "text/plain",
		Checksums: []federation.ArchivalChecksum{{Algorithm: "sha256", Value: h}},
	}
}

// An endless stream is a mismatch after size+1 bytes, never read to
// its end.
func TestVerifyFileFixity_BoundedRead(t *testing.T) {
	f := listedFile("aaaa")
	src := &endless{}
	err := federation.VerifyFileFixity(f, src)
	if !errors.Is(err, federation.ErrFixityMismatch) {
		t.Fatalf("err = %v, want ErrFixityMismatch", err)
	}
	if src.n > 64*1024 {
		t.Errorf("read %d bytes from an endless stream; the read must stop after size+1", src.n)
	}
}

func TestVerifyFileFixity_ExactAndShort(t *testing.T) {
	f := listedFile("payload")
	if err := federation.VerifyFileFixity(f, strings.NewReader("payload")); err != nil {
		t.Fatalf("exact bytes: %v", err)
	}
	if err := federation.VerifyFileFixity(f, strings.NewReader("paylo")); !errors.Is(err, federation.ErrFixityMismatch) {
		t.Errorf("short bytes: %v, want ErrFixityMismatch", err)
	}
	noSHA := f
	noSHA.Checksums = []federation.ArchivalChecksum{{Algorithm: "md5", Value: strings.Repeat("0", 32)}}
	if err := federation.VerifyFileFixity(noSHA, strings.NewReader("payload")); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("md5-only fixity: %v, want ErrArchivalInvalid (sha256 is required)", err)
	}
}

func envelopeWith(t *testing.T, typ federation.ActivityType, member, raw string) *federation.Envelope {
	t.Helper()
	env := &federation.Envelope{Type: typ, Object: "https://studio-a.example/assets/x", Extra: map[string]json.RawMessage{}}
	if member != "" {
		env.Extra[member] = json.RawMessage(raw)
	}
	return env
}

func TestValidateArchivalMembers_Placement(t *testing.T) {
	// A member on an activity that carries none.
	if err := federation.ValidateArchivalMembers(envelopeWith(t, federation.ActivityLike, federation.MemberArchivalAsset, `{}`), true); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("aa:asset on Like: %v, want ErrArchivalInvalid", err)
	}
	// A tombstone on Create.
	if err := federation.ValidateArchivalMembers(envelopeWith(t, federation.ActivityCreate, federation.MemberArchivalTombstone, `{}`), true); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("aa:tombstone on Create: %v, want ErrArchivalInvalid", err)
	}
	// Under the profile, aa:AssetVersion and aa:Provenance require their member.
	if err := federation.ValidateArchivalMembers(envelopeWith(t, federation.ActivityAAAssetVersion, "", ""), true); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("bare aa:AssetVersion under archival-1: %v, want ErrArchivalInvalid", err)
	}
	if err := federation.ValidateArchivalMembers(envelopeWith(t, federation.ActivityAAProvenance, "", ""), true); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("bare aa:Provenance under archival-1: %v, want ErrArchivalInvalid", err)
	}
	// Without the profile: an envelope with no archival members is
	// untouched (today's traffic), any member is refused.
	if err := federation.ValidateArchivalMembers(envelopeWith(t, federation.ActivityLike, "", ""), false); err != nil {
		t.Errorf("plain Like without the profile: %v", err)
	}
	if err := federation.ValidateArchivalMembers(envelopeWith(t, federation.ActivityCreate, federation.MemberArchivalAsset, `{}`), false); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Errorf("aa:asset without the profile: %v, want ErrProfileNotNegotiated", err)
	}
	// Trailing data after the member object is rejected.
	if _, err := federation.ParseArchivalAsset(json.RawMessage(`{} {}`)); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("trailing data: %v", err)
	}
}

// countingReader records how many bytes were read from it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// #1513 correction A: VerifyFileFixity validates the complete listed
// file BEFORE reading any byte. Malformed metadata is ErrArchivalInvalid
// and the stream is not touched; it is never a pass, never a fixity
// result.
func TestVerifyFileFixity_RejectsMalformedMetadataWithoutReading(t *testing.T) {
	const content = "payload"
	other := sha256.Sum256([]byte("different bytes"))
	matching := sha256.Sum256([]byte(content))

	cases := map[string]func(f *federation.ArchivalFile){
		// The listed sha256 matches the received bytes but not the
		// CAS URI: the bytes are not the object the URI names.
		"sha256 claim differs from the CAS URI": func(f *federation.ArchivalFile) {
			f.ContentURI = "cas://" + hex.EncodeToString(other[:])
			f.Checksums = []federation.ArchivalChecksum{{Algorithm: "sha256", Value: hex.EncodeToString(matching[:])}}
		},
		"negative size": func(f *federation.ArchivalFile) {
			n := int64(-1)
			f.Size = &n
		},
		"size above 2^53-1": func(f *federation.ArchivalFile) {
			n := int64(federation.ArchivalMaxSafeInteger) + 1
			f.Size = &n
		},
		"size at max int64 (size+1 would overflow)": func(f *federation.ArchivalFile) {
			n := int64(math.MaxInt64)
			f.Size = &n
		},
		"duplicate algorithm": func(f *federation.ArchivalFile) {
			f.Checksums = append(f.Checksums, f.Checksums[0])
		},
		"uppercase hex": func(f *federation.ArchivalFile) {
			f.Checksums[0].Value = strings.ToUpper(f.Checksums[0].Value)
		},
		"unknown role": func(f *federation.ArchivalFile) {
			f.Role = "thumbnail"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := listedFile(content)
			mutate(&f)
			src := &countingReader{r: strings.NewReader(content)}
			err := federation.VerifyFileFixity(f, src)
			if !errors.Is(err, federation.ErrArchivalInvalid) {
				t.Fatalf("err = %v, want ErrArchivalInvalid", err)
			}
			if src.n != 0 {
				t.Errorf("read %d bytes before rejecting malformed metadata; want 0", src.n)
			}
		})
	}
}

// #1594: the sender's identification shape is exactly §17.2.4's: the
// conformance vector's original carries {puid, tool: {name, version}}
// beside its declared mediaType, and the validator refuses any other
// identification member (an observed hash, a reason, a basis, a
// fingerprint), a tool without its version and a malformed PUID, so no
// such detail can be announced by mistake.
func TestArchivalIdentification_OnlyTheDefinedMembers(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(conformanceDir, "archival-1", "asset_identification_original_valid.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Envelope map[string]json.RawMessage `json:"envelope"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	member := v.Envelope[federation.MemberArchivalAsset]
	a, err := federation.ParseArchivalAsset(member)
	if err != nil {
		t.Fatalf("the sender's shape is refused: %v", err)
	}
	if a.Files[0].Role != "original" || a.Files[0].MediaType != "image/png" || a.Files[0].Identification == nil ||
		a.Files[0].Identification.PUID != "fmt/43" || a.Files[0].Identification.Tool.Name != "siegfried" || a.Files[1].Identification != nil {
		t.Fatalf("files %+v", a.Files)
	}
	edit := func(f func(ident map[string]any)) json.RawMessage {
		var m map[string]any
		_ = json.Unmarshal(member, &m)
		f(m["files"].([]any)[0].(map[string]any)["identification"].(map[string]any))
		out, _ := json.Marshal(m)
		return out
	}
	for name, f := range map[string]func(map[string]any){
		"an observed hash": func(i map[string]any) { i["observed_sha256"] = strings.Repeat("a", 64) },
		"a reason":         func(i map[string]any) { i["reason"] = "unique_byte_match" },
		"a basis":          func(i map[string]any) { i["basis"] = "byte match at [[0 4]]" },
		"a fingerprint": func(i map[string]any) {
			i["tool"].(map[string]any)["fingerprint"] = "formatid-v1:" + strings.Repeat("1", 64)
		},
		"no tool version":  func(i map[string]any) { delete(i["tool"].(map[string]any), "version") },
		"no tool":          func(i map[string]any) { delete(i, "tool") },
		"a malformed PUID": func(i map[string]any) { i["puid"] = "fmt/one" },
	} {
		if _, err := federation.ParseArchivalAsset(edit(f)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestArchivalContentHash (#1577): the hash of a cas:// content URI, the
// same rule the members apply (§17.2); anything else is archival_invalid.
func TestArchivalContentHash(t *testing.T) {
	h := strings.Repeat("ab", 32)
	if got, err := federation.ArchivalContentHash("cas://" + h); err != nil || got != h {
		t.Fatalf("cas URI: %q %v", got, err)
	}
	for _, bad := range []string{"", "cas://" + strings.ToUpper(h), "cas://" + h[:62], "https://example.org/" + h, "cas://" + h + "/x"} {
		if _, err := federation.ArchivalContentHash(bad); !errors.Is(err, federation.ErrArchivalInvalid) {
			t.Errorf("%q: %v, want ErrArchivalInvalid", bad, err)
		}
	}
}

// #1578: aa:annotationMedia, the exact media an annotation was made on:
// strict, required beside aa:annotation on aa:Annotation, and legal nowhere
// else.
func TestArchivalAnnotationMedia(t *testing.T) {
	object := "https://studio-a.example/assets/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c"
	hash := strings.Repeat("0f", 32)
	media := func(version, content string) json.RawMessage {
		return json.RawMessage(`{"version":"` + version + `","contentUri":"` + content + `"}`)
	}
	n, h, err := federation.ParseArchivalAnnotationMedia(media(object+"/versions/12", "cas://"+hash), object)
	if err != nil || n != 12 || h != hash {
		t.Fatalf("conforming: %d %s %v", n, h, err)
	}
	if n, _, err := federation.ParseArchivalAnnotationMedia(media(object+"/versions/9223372036854775807", "cas://"+hash), object); err != nil || n != math.MaxInt64 {
		t.Fatalf("the largest version: %d %v", n, err)
	}
	// The exact names in either order, with whitespace, decode to their
	// fields.
	reordered := json.RawMessage("{ \"contentUri\" : \"cas://" + strings.Repeat("ab", 32) + "\",\n \"version\" : \"" + object + "/versions/3\" }")
	if n, h, err := federation.ParseArchivalAnnotationMedia(reordered, object); err != nil || n != 3 || h != strings.Repeat("ab", 32) {
		t.Fatalf("the exact names reordered: %d %s %v", n, h, err)
	}
	for name, raw := range map[string]json.RawMessage{
		"another asset's version":   media("https://studio-a.example/assets/0b8f3e2a-1c4d-4e5f-8a9b-0c1d2e3f4a5b/versions/12", "cas://"+hash),
		"another origin":            media("https://studio-b.example/assets/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c/versions/12", "cas://"+hash),
		"a query":                   media(object+"/versions/12?x=1", "cas://"+hash),
		"a fragment":                media(object+"/versions/12#v", "cas://"+hash),
		"a trailing slash":          media(object+"/versions/12/", "cas://"+hash),
		"an alias path":             media(object+"/version/12", "cas://"+hash),
		"a leading zero":            media(object+"/versions/012", "cas://"+hash),
		"version zero":              media(object+"/versions/0", "cas://"+hash),
		"a signed number":           media(object+"/versions/+12", "cas://"+hash),
		"beyond signed 64-bit":      media(object+"/versions/9223372036854775808", "cas://"+hash),
		"no number":                 media(object+"/versions/", "cas://"+hash),
		"an uppercase hash":         media(object+"/versions/12", "cas://"+strings.ToUpper(hash)),
		"a short hash":              media(object+"/versions/12", "cas://"+hash[:62]),
		"a cas qualifier":           media(object+"/versions/12", "cas://"+hash+"?role=original"),
		"not cas":                   media(object+"/versions/12", "https://studio-a.example/blob/"+hash),
		"no version":                json.RawMessage(`{"contentUri":"cas://` + hash + `"}`),
		"no content":                json.RawMessage(`{"version":"` + object + `/versions/12"}`),
		"an extra key":              json.RawMessage(`{"version":"` + object + `/versions/12","contentUri":"cas://` + hash + `","size":1}`),
		"not an object":             json.RawMessage(`"` + object + `/versions/12"`),
		"trailing data":             json.RawMessage(`{"version":"` + object + `/versions/12","contentUri":"cas://` + hash + `"} {}`),
		"a version, not a number":   media(object+"/versions/latest", "cas://"+hash),
		"a number with a space":     media(object+"/versions/1 2", "cas://"+hash),
		"the object itself":         media(object, "cas://"+hash),
		"an object with a trailing": media(object+"x/versions/12", "cas://"+hash),
		// The names are literal and case-sensitive (Go's struct decoder
		// would fold these), each exactly once.
		"Version":                json.RawMessage(`{"Version":"` + object + `/versions/12","contentUri":"cas://` + hash + `"}`),
		"contentURI":             json.RawMessage(`{"version":"` + object + `/versions/12","contentURI":"cas://` + hash + `"}`),
		"ContentUri":             json.RawMessage(`{"version":"` + object + `/versions/12","ContentUri":"cas://` + hash + `"}`),
		"VERSION and CONTENTURI": json.RawMessage(`{"VERSION":"` + object + `/versions/12","CONTENTURI":"cas://` + hash + `"}`),
		"a folded duplicate":     json.RawMessage(`{"version":"` + object + `/versions/12","Version":"` + object + `/versions/12","contentUri":"cas://` + hash + `"}`),
		"a repeated version":     json.RawMessage(`{"version":"` + object + `/versions/12","version":"` + object + `/versions/12","contentUri":"cas://` + hash + `"}`),
		"a repeated contentUri":  json.RawMessage(`{"version":"` + object + `/versions/12","contentUri":"cas://` + strings.Repeat("ab", 32) + `","contentUri":"cas://` + hash + `"}`),
		"a null version":         json.RawMessage(`{"version":null,"contentUri":"cas://` + hash + `"}`),
		"a numeric version":      json.RawMessage(`{"version":12,"contentUri":"cas://` + hash + `"}`),
		"an object contentUri":   json.RawMessage(`{"version":"` + object + `/versions/12","contentUri":{"cas":"` + hash + `"}}`),
	} {
		if _, _, err := federation.ParseArchivalAnnotationMedia(raw, object); !errors.Is(err, federation.ErrArchivalInvalid) {
			t.Errorf("%s: %v, want archival_invalid", name, err)
		}
	}
	annotation := json.RawMessage(`{"type":"Annotation","motivation":"commenting","body":{"type":"TextualBody","value":"x","format":"text/plain"},` +
		`"target":{"source":"https://studio-a.example/iiif/3/asset/x/manifest.json/canvas/1"}}`)
	good := media(object+"/versions/12", "cas://"+hash)
	env := func(typ federation.ActivityType, members map[string]json.RawMessage) *federation.Envelope {
		return &federation.Envelope{Type: typ, Object: object, Extra: members}
	}
	if err := federation.ValidateArchivalMembers(env(federation.ActivityAAAnnotation,
		map[string]json.RawMessage{federation.MemberArchivalAnnotation: annotation, federation.MemberArchivalAnnotationMedia: good}), true); err != nil {
		t.Fatalf("the pair on aa:Annotation: %v", err)
	}
	for name, e := range map[string]*federation.Envelope{
		"the annotation alone": env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotation: annotation}),
		"the media alone":      env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: good}),
		"the pair on Create": env(federation.ActivityCreate,
			map[string]json.RawMessage{federation.MemberArchivalAnnotation: annotation, federation.MemberArchivalAnnotationMedia: good}),
		"media on Update":          env(federation.ActivityUpdate, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: good}),
		"media on aa:Provenance":   env(federation.ActivityAAProvenance, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: good}),
		"media on aa:AssetVersion": env(federation.ActivityAAAssetVersion, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: good}),
		"media on Like":            env(federation.ActivityLike, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: good}),
		"case-folded media names": env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotation: annotation,
			federation.MemberArchivalAnnotationMedia: json.RawMessage(`{"Version":"` + object + `/versions/12","ContentURI":"cas://` + hash + `"}`)}),
	} {
		if err := federation.ValidateArchivalMembers(e, true); !errors.Is(err, federation.ErrArchivalInvalid) {
			t.Errorf("%s: %v, want archival_invalid", name, err)
		}
	}
	// Without archival-1 the sibling is a profile member like the others.
	if err := federation.ValidateArchivalMembers(env(federation.ActivityLike, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: good}), false); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Errorf("media without the profile: %v", err)
	}
}

// #1578: aa:annotationChange is a closed object of exactly create (an
// https activity on the actor's origin, not this one), revision (a
// canonical JSON integer from 2 to 2^53-1) and operation (revise or
// withdraw); a revision carries the whole new aa:annotation and a
// withdrawal none, both with aa:annotationMedia, on aa:Annotation only.
func TestArchivalAnnotationChange(t *testing.T) {
	actor := "https://studio-b.example/users/bea"
	id := "https://studio-b.example/activities/change-1"
	create := "https://studio-b.example/activities/create-1"
	c, err := federation.ParseArchivalAnnotationChange(json.RawMessage(`{"create":"`+create+`","revision":2,"operation":"revise"}`), actor, id)
	if err != nil || c.Create != create || c.Revision != 2 || c.Operation != "revise" {
		t.Fatalf("conforming: %+v %v", c, err)
	}
	if c, err := federation.ParseArchivalAnnotationChange(json.RawMessage(` { "operation" : "withdraw", "revision" : 9007199254740991, "create" : "`+create+`" } `), actor, id); err != nil ||
		c.Revision != federation.AnnotationChangeMaxRevision || c.Operation != "withdraw" {
		t.Fatalf("the largest revision, reordered: %+v %v", c, err)
	}
	for name, raw := range map[string]string{
		"revision 1":           `{"create":"` + create + `","revision":1,"operation":"revise"}`,
		"revision 0":           `{"create":"` + create + `","revision":0,"operation":"revise"}`,
		"beyond 2^53-1":        `{"create":"` + create + `","revision":9007199254740992,"operation":"revise"}`,
		"a leading zero":       `{"create":"` + create + `","revision":02,"operation":"revise"}`,
		"a negative revision":  `{"create":"` + create + `","revision":-2,"operation":"revise"}`,
		"a fraction":           `{"create":"` + create + `","revision":2.0,"operation":"revise"}`,
		"an exponent":          `{"create":"` + create + `","revision":2e0,"operation":"revise"}`,
		"a string revision":    `{"create":"` + create + `","revision":"2","operation":"revise"}`,
		"operation edit":       `{"create":"` + create + `","revision":2,"operation":"edit"}`,
		"operation Withdraw":   `{"create":"` + create + `","revision":2,"operation":"Withdraw"}`,
		"a capitalised member": `{"Create":"` + create + `","revision":2,"operation":"revise"}`,
		"a repeated member":    `{"create":"` + create + `","revision":2,"revision":3,"operation":"revise"}`,
		"an extra member":      `{"create":"` + create + `","revision":2,"operation":"revise","body":"x"}`,
		"a missing member":     `{"create":"` + create + `","revision":2}`,
		"another origin":       `{"create":"https://studio-c.example/activities/create-1","revision":2,"operation":"revise"}`,
		"http":                 `{"create":"http://studio-b.example/activities/create-1","revision":2,"operation":"revise"}`,
		"a fragment":           `{"create":"` + create + `#x","revision":2,"operation":"revise"}`,
		"this activity":        `{"create":"` + id + `","revision":2,"operation":"revise"}`,
		"not an object":        `"` + create + `"`,
		"trailing data":        `{"create":"` + create + `","revision":2,"operation":"revise"} {}`,
	} {
		if _, err := federation.ParseArchivalAnnotationChange(json.RawMessage(raw), actor, id); !errors.Is(err, federation.ErrArchivalInvalid) {
			t.Errorf("%s: %v, want archival_invalid", name, err)
		}
	}
	object := "https://studio-a.example/assets/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c"
	annotation := json.RawMessage(`{"type":"Annotation","motivation":"commenting","body":{"type":"TextualBody","value":"x","format":"text/plain"},` +
		`"target":{"source":"https://studio-a.example/iiif/3/asset/7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c/manifest.json/canvas/1"}}`)
	media := json.RawMessage(`{"version":"` + object + `/versions/1","contentUri":"cas://` + strings.Repeat("0f", 32) + `"}`)
	revise := json.RawMessage(`{"create":"` + create + `","revision":2,"operation":"revise"}`)
	withdraw := json.RawMessage(`{"create":"` + create + `","revision":3,"operation":"withdraw"}`)
	env := func(typ federation.ActivityType, members map[string]json.RawMessage) *federation.Envelope {
		return &federation.Envelope{Type: typ, ID: id, Actor: actor, Object: object, Extra: members}
	}
	for name, e := range map[string]*federation.Envelope{
		"a revision": env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotation: annotation,
			federation.MemberArchivalAnnotationMedia: media, federation.MemberArchivalAnnotationChange: revise}),
		"a withdrawal": env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: media,
			federation.MemberArchivalAnnotationChange: withdraw}),
	} {
		if err := federation.ValidateArchivalMembers(e, true); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, e := range map[string]*federation.Envelope{
		"a withdrawal with a body": env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotation: annotation,
			federation.MemberArchivalAnnotationMedia: media, federation.MemberArchivalAnnotationChange: withdraw}),
		"a revision without a body": env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: media,
			federation.MemberArchivalAnnotationChange: revise}),
		"a withdrawal without media": env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotationChange: withdraw}),
		"a revision without media": env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotation: annotation,
			federation.MemberArchivalAnnotationChange: revise}),
		"on Update":   env(federation.ActivityUpdate, map[string]json.RawMessage{federation.MemberArchivalAnnotationChange: withdraw}),
		"on Delete":   env(federation.ActivityDelete, map[string]json.RawMessage{federation.MemberArchivalAnnotationChange: withdraw}),
		"on a Create": env(federation.ActivityCreate, map[string]json.RawMessage{federation.MemberArchivalAnnotationChange: revise}),
	} {
		if err := federation.ValidateArchivalMembers(e, true); !errors.Is(err, federation.ErrArchivalInvalid) {
			t.Errorf("%s: %v, want archival_invalid", name, err)
		}
	}
	if err := federation.ValidateArchivalMembers(env(federation.ActivityAAAnnotation, map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: media,
		federation.MemberArchivalAnnotationChange: withdraw}), false); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Errorf("without the profile: %v", err)
	}
}
