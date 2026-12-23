// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Command aa-format-identify is the format identification helper
// (#1594). The server starts it once per identification through
// formatid.Runner; it is not meant to be run by hand. See package
// formatid/helper for its contract and formatid/protocol.go for its
// protocol.
package main

import (
	"os"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid/helper"
)

func main() {
	os.Exit(helper.Main(os.Args[1:], os.Stdout, os.Stderr))
}
