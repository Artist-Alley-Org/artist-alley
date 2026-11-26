// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package helper

import "github.com/richardlehane/siegfried"

// SetLimitsForTest replaces the helper's self-limits (the race detector
// reserves more address space than any RLIMIT_AS a real run would set).
func SetLimitsForTest(f func(cpuSeconds int, memoryBytes int64) error) { applyLimits = f }

// LimitsWithoutAddressSpace is setLimits without RLIMIT_AS.
var LimitsWithoutAddressSpace = setLimitsExceptAS

// Load exposes load.
func Load() (*siegfried.Siegfried, error) { return load() }
