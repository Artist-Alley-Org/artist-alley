// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package updatecheck

import (
	"fmt"
	"regexp"
	"strconv"
)

// releaseRE is the only build ID shape that counts as a released version:
// a stable `vMAJOR.MINOR.PATCH` tag with no leading zeros, as release.yml
// embeds it. `dev`, edge builds (`edge-<sha>`), CI builds (a commit hash),
// prereleases (`v0.12.0-rc.1`) and anything else are not releases. Each
// part is bounded so it always fits a uint64.
var releaseRE = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

// Release is a parsed stable release version.
type Release struct {
	Major, Minor, Patch uint64
}

// ParseRelease parses a stable release version such as `v0.12.0`. It
// reports false for every other string.
func ParseRelease(s string) (Release, bool) {
	m := releaseRE.FindStringSubmatch(s)
	if m == nil {
		return Release{}, false
	}
	var parts [3]uint64
	for i := range parts {
		n, err := strconv.ParseUint(m[i+1], 10, 64)
		if err != nil {
			return Release{}, false
		}
		parts[i] = n
	}
	return Release{Major: parts[0], Minor: parts[1], Patch: parts[2]}, true
}

// Compare returns -1, 0 or +1 as r is older than, equal to or newer
// than o, comparing major, then minor, then patch numerically.
func (r Release) Compare(o Release) int {
	for _, p := range [3][2]uint64{{r.Major, o.Major}, {r.Minor, o.Minor}, {r.Patch, o.Patch}} {
		switch {
		case p[0] < p[1]:
			return -1
		case p[0] > p[1]:
			return 1
		}
	}
	return 0
}

// String renders the canonical `vMAJOR.MINOR.PATCH` form.
func (r Release) String() string {
	return fmt.Sprintf("v%d.%d.%d", r.Major, r.Minor, r.Patch)
}

// UpdateAvailable reports whether latest is a newer release than
// current. Either side failing to parse as a release means no update.
func UpdateAvailable(current, latest string) bool {
	c, ok := ParseRelease(current)
	if !ok {
		return false
	}
	l, ok := ParseRelease(latest)
	if !ok {
		return false
	}
	return l.Compare(c) > 0
}
