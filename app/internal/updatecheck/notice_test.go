// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package updatecheck

import (
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
)

const noticeNotes = "https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.13.0"

// TestNotice pins the admin notice rule: only a valid, newer, undismissed
// release with a safe link, on a release build, and fail closed for
// anything missing or malformed.
func TestNotice(t *testing.T) {
	state := func(latest, notes, dismissed string) sysconfig.UpdateCheckState {
		return sysconfig.UpdateCheckState{
			LastAttemptDay: "2026-12-06", LatestVersion: latest, ReleaseNotesURL: notes,
			CheckedAt: "2026-12-06T09:30:00Z", DismissedVersion: dismissed,
		}
	}
	cases := []struct {
		name    string
		current string
		st      sysconfig.UpdateCheckState
		want    bool
	}{
		{"newer release", "v0.12.0", state("v0.13.0", noticeNotes, ""), true},
		{"newer patch", "v0.12.0", state("v0.12.1", noticeNotes, ""), true},
		{"numeric not lexical", "v0.9.0", state("v0.10.0", noticeNotes, ""), true},
		{"equal release", "v0.13.0", state("v0.13.0", noticeNotes, ""), false},
		{"older release", "v0.14.0", state("v0.13.0", noticeNotes, ""), false},
		{"no answer yet", "v0.12.0", sysconfig.UpdateCheckState{LastAttemptDay: "2026-12-06"}, false},
		{"malformed latest", "v0.12.0", state("latest", noticeNotes, ""), false},
		{"prerelease latest", "v0.12.0", state("v0.13.0-rc.1", noticeNotes, ""), false},
		{"dev build", "dev", state("v0.13.0", noticeNotes, ""), false},
		{"edge build", "edge-8563798abad4", state("v0.13.0", noticeNotes, ""), false},
		{"unsafe stored link", "v0.12.0", state("v0.13.0", "http://evil.example/x", ""), false},
		{"missing stored link", "v0.12.0", state("v0.13.0", "", ""), false},
		{"this release dismissed", "v0.12.0", state("v0.13.0", noticeNotes, "v0.13.0"), false},
		{"an older release dismissed", "v0.12.0", state("v0.13.0", noticeNotes, "v0.12.5"), true},
		{"malformed dismissal", "v0.12.0", state("v0.13.0", noticeNotes, "whatever"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			latest, notes, ok := Notice(tc.current, tc.st)
			if ok != tc.want {
				t.Fatalf("Notice(%q, %+v) ok = %v; want %v", tc.current, tc.st, ok, tc.want)
			}
			if ok && (latest != tc.st.LatestVersion || notes != tc.st.ReleaseNotesURL) {
				t.Fatalf("Notice = %q, %q; want the stored %q, %q", latest, notes, tc.st.LatestVersion, tc.st.ReleaseNotesURL)
			}
			if !ok && (latest != "" || notes != "") {
				t.Fatalf("no notice but returned %q, %q", latest, notes)
			}
		})
	}
}

// TestRules pins what the admin endpoints receive.
func TestRules(t *testing.T) {
	r := Rules()
	if r.Notice == nil || r.IsRelease == nil || r.Newer == nil {
		t.Fatalf("Rules() has a nil function: %+v", r)
	}
	if !r.IsRelease("v1.2.3") || r.IsRelease("dev") || r.IsRelease("v1.2.3-rc.1") {
		t.Fatal("IsRelease does not match ParseRelease")
	}
	if !r.Newer("v0.12.0", "v0.13.0") || r.Newer("v0.13.0", "v0.13.0") || r.Newer("v0.13.0", "v0.12.0") {
		t.Fatal("Newer does not compare releases")
	}
}
