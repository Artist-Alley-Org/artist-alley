// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package updatecheck

import "github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"

// Notice decides the admin update notice (#1518, ADR 0107) from the
// running build's version and the stored state. It returns the latest
// release and its release-notes link, and true, only when:
//   - current is a stable release (dev, edge and CI builds see none);
//   - the stored latest_version is a stable release newer than current;
//   - the stored release-notes link still passes the same safety rules
//     the checker applied before storing it;
//   - the admins have not dismissed exactly that release.
//
// It fails closed: any missing or malformed stored field, including a
// malformed dismissed_version, means no notice. Whether the check is
// enabled and unlocked is the caller's question.
func Notice(current string, st sysconfig.UpdateCheckState) (latestVersion, releaseNotesURL string, ok bool) {
	cur, ok := ParseRelease(current)
	if !ok {
		return "", "", false
	}
	latest, ok := ParseRelease(st.LatestVersion)
	if !ok || latest.Compare(cur) <= 0 {
		return "", "", false
	}
	notes, ok := safeNotesURL(st.ReleaseNotesURL)
	if !ok {
		return "", "", false
	}
	if st.DismissedVersion != "" {
		dismissed, ok := ParseRelease(st.DismissedVersion)
		if !ok || dismissed.Compare(latest) == 0 {
			return "", "", false
		}
	}
	return latest.String(), notes, true
}

// IsRelease reports whether v is a stable release version.
func IsRelease(v string) bool {
	_, ok := ParseRelease(v)
	return ok
}

// Rules returns the release rules the admin endpoints in package
// sysconfig need. They are passed in because this package imports
// sysconfig.
func Rules() sysconfig.UpdateCheckRules {
	return sysconfig.UpdateCheckRules{
		Notice:    Notice,
		IsRelease: IsRelease,
		Newer:     UpdateAvailable,
	}
}
