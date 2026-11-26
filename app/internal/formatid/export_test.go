// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

//go:build linux

package formatid

// SetTestEnv sets the helper's environment, for tests that re-execute
// the test binary as the helper. Production runs it with none.
func (rn *Runner) SetTestEnv(env []string) { rn.env = env }
