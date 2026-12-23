// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package presentation

import (
	"math"
	"testing"

	"github.com/google/uuid"
)

// TestCanvasDims_Boundaries pins the pair rule at its edges (#196). The
// route-level cases in dimensions_test.go show the fallback reaching the
// manifest; this shows exactly where valid stops.
func TestCanvasDims_Boundaries(t *testing.T) {
	p := func(v float64) *float64 { return &v }
	cases := []struct {
		name   string
		w, h   *float64
		ok     bool
		ww, hh int
	}{
		{"both present", p(1080), p(1920), true, 1080, 1920},
		{"smallest", p(1), p(1), true, 1, 1},
		{"largest", p(maxCanvasDimension), p(maxCanvasDimension), true, maxCanvasDimension, maxCanvasDimension},
		{"one over the cap", p(maxCanvasDimension + 1), p(10), false, 0, 0},
		{"zero", p(0), p(10), false, 0, 0},
		{"negative", p(10), p(-1), false, 0, 0},
		{"fraction", p(10.25), p(10), false, 0, 0},
		{"NaN", p(math.NaN()), p(10), false, 0, 0},
		{"+Inf", p(10), p(math.Inf(1)), false, 0, 0},
		{"-Inf", p(math.Inf(-1)), p(10), false, 0, 0},
		{"width missing", nil, p(10), false, 0, 0},
		{"height missing", p(10), nil, false, 0, 0},
		{"both missing", nil, nil, false, 0, 0},
	}
	for _, tc := range cases {
		w, h, ok := canvasDims(tc.w, tc.h)
		if ok != tc.ok || w != tc.ww || h != tc.hh {
			t.Errorf("%s: got (%d, %d, %v), want (%d, %d, %v)", tc.name, w, h, ok, tc.ww, tc.hh, tc.ok)
		}
	}
}

// #1578: AssetCanvasURI names exactly the canvas the manifest of a local
// asset carries.
func TestAssetCanvasURI_IsTheManifestCanvas(t *testing.T) {
	id := uuid.New()
	b := NewBuilder(BuilderConfig{SiteBaseURL: "https://studio-a.example/"})
	m, err := b.BuildAssetManifest(EntityRef{ID: id, Title: "Harbour"}, false)
	if err != nil || len(m.Items) != 1 {
		t.Fatalf("manifest: %v", err)
	}
	if got := AssetCanvasURI("https://studio-a.example/", id); got != m.Items[0].ID ||
		got != "https://studio-a.example/iiif/3/asset/"+id.String()+"/manifest.json/canvas/1" {
		t.Fatalf("AssetCanvasURI %s, manifest canvas %s", got, m.Items[0].ID)
	}
}
