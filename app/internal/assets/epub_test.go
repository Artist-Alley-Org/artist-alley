// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package assets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi/strictservershim"
)

// #856: a chapter's resource references are rewritten to
// /api/v1/assets/{id}/epub/resources/{path}, and the generated route
// captures {path} as ONE segment. These tests pin the URL the rewriter
// emits; TestEpubResourceURLReachesHandler proves the generated router
// actually dispatches it, and handler_test.go's
// TestEpubChapterCoverResourceRoundTrip runs a real chapter then its
// cover through the stack.

const epubTestAsset = "9bb0a1af-fe82-1fcf-1aae-31db7a7f4c21"

func TestRewriteURL(t *testing.T) {
	pre := "/api/v1/assets/" + epubTestAsset + "/epub/resources/"
	cases := []struct {
		name, chapterDir, raw, want string
	}{
		{"sibling image in the OPF directory", "OEBPS", "8198593471176243974_6130-cover.png", pre + "OEBPS%2F8198593471176243974_6130-cover.png"},
		{"nested chapter, parent-relative image", "OEBPS/text", "../images/cover.png", pre + "OEBPS%2Fimages%2Fcover.png"},
		{"nested chapter, child-relative stylesheet", "OEBPS/text", "css/book.css", pre + "OEBPS%2Ftext%2Fcss%2Fbook.css"},
		{"dot-relative", "OEBPS/text", "./img/a.png", pre + "OEBPS%2Ftext%2Fimg%2Fa.png"},
		{"OPF at the archive root", ".", "cover.png", pre + "cover.png"},
		// The original filename is percent-encoded in the XHTML; it is
		// decoded once by url.Parse and escaped once as a whole here.
		{"encoded original filename", "OEBPS/text", "../images/my%20cover%20%C3%A9%23.png", pre + "OEBPS%2Fimages%2Fmy%20cover%20%C3%A9%23.png"},
		{"query and fragment kept", "OEBPS/text", "notes.xhtml?v=2#n3", pre + "OEBPS%2Ftext%2Fnotes.xhtml?v=2#n3"},
		{"fragment-only left alone", "OEBPS/text", "#n3", "#n3"},
		{"absolute URL left alone", "OEBPS/text", "https://example.org/a.png", "https://example.org/a.png"},
		{"root-absolute path left alone", "OEBPS/text", "/a.png", "/a.png"},
		{"data URI left alone", "OEBPS/text", "data:image/png;base64,AAAA", "data:image/png;base64,AAAA"},
		{"mailto left alone", "OEBPS/text", "mailto:a@example.org", "mailto:a@example.org"},
		{"empty left alone", "OEBPS/text", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := rewriteURL(c.raw, epubTestAsset, c.chapterDir)
			if got != c.want {
				t.Fatalf("rewriteURL(%q, %q)\n got %q\nwant %q", c.raw, c.chapterDir, got, c.want)
			}
			if !strings.HasPrefix(got, pre) {
				return
			}
			// Exactly one route segment after /resources/.
			seg := strings.TrimPrefix(got, pre)
			if i := strings.IndexAny(seg, "?#"); i >= 0 {
				seg = seg[:i]
			}
			if strings.Contains(seg, "/") {
				t.Fatalf("resource segment %q carries a literal slash", seg)
			}
		})
	}
}

func TestRewriteSrcsetAndChapter(t *testing.T) {
	pre := "/api/v1/assets/" + epubTestAsset + "/epub/resources/"
	if got, want := rewriteSrcset("a.png 1x, ../b.png 2x", epubTestAsset, "OEBPS/text"),
		pre+"OEBPS%2Ftext%2Fa.png 1x, "+pre+"OEBPS%2Fb.png 2x"; got != want {
		t.Fatalf("srcset\n got %q\nwant %q", got, want)
	}
	raw := []byte(`<html><head><link rel="stylesheet" href="../css/s.css"/></head>` +
		`<body><img src="../images/cover.png" alt="Cover"/><a href="#top">top</a></body></html>`)
	out, err := rewriteChapter(raw, epubTestAsset, "OEBPS/text")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`href="` + pre + `OEBPS%2Fcss%2Fs.css"`,
		`src="` + pre + `OEBPS%2Fimages%2Fcover.png"`,
		`href="#top"`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("chapter missing %s\n%s", want, out)
		}
	}
}

// resourcePathRecorder answers only GetEpubResource, recording the path
// the generated wrapper bound.
type resourcePathRecorder struct {
	*strictservershim.PanicShim
	got *string
}

func (r resourcePathRecorder) GetEpubResource(_ context.Context, req openapi.GetEpubResourceRequestObject) (openapi.GetEpubResourceResponseObject, error) {
	*r.got = req.Path
	return openapi.GetEpubResource404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "recorded"}}, nil
}

// TestEpubResourceURLReachesHandler sends the URL the rewriter emits
// through the GENERATED router and asserts the handler receives the
// exact zip path, and that the old segment-by-segment form never
// reaches the handler at all (the #856 404).
func TestEpubResourceURLReachesHandler(t *testing.T) {
	var got string
	router := chi.NewRouter()
	openapi.HandlerFromMuxWithBaseURL(
		openapi.NewStrictHandler(resourcePathRecorder{PanicShim: &strictservershim.PanicShim{}, got: &got}, nil),
		router, "/api/v1",
	)
	for _, c := range []struct{ chapterDir, raw, zipPath string }{
		{"OEBPS", "8198593471176243974_6130-cover.png", "OEBPS/8198593471176243974_6130-cover.png"},
		{"OEBPS/text", "../images/cover.png", "OEBPS/images/cover.png"},
		{"OEBPS/text", "../images/my%20cover%20%C3%A9%23.png", "OEBPS/images/my cover é#.png"},
		{".", "cover.png", "cover.png"},
	} {
		got = ""
		emitted := rewriteURL(c.raw, epubTestAsset, c.chapterDir)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, emitted, nil))
		if got != c.zipPath {
			t.Errorf("%s: handler bound path %q, want %q (status %d %q)", emitted, got, c.zipPath, rr.Code, rr.Body.String())
		}
	}

	// The pre-#856 form: each segment escaped, literal slashes kept.
	got = ""
	parts := strings.Split("OEBPS/images/cover.png", "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	old := "/api/v1/assets/" + epubTestAsset + "/epub/resources/" + strings.Join(parts, "/")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, old, nil))
	if rr.Code != http.StatusNotFound || got != "" {
		t.Errorf("segment-escaped URL: status %d, handler saw %q; want a router 404 that never reaches the handler", rr.Code, got)
	}
}
