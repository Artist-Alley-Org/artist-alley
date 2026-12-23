// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

//go:build !linux

package helper

import (
	"errors"
	"os"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
)

// CheckInput refuses outside Linux.
func CheckInput(*os.File, formatid.InputIdentity) error { return errNotLinux }

var errNotLinux = errors.New("aa-format-identify runs only on Linux, where its resource limits are enforced")

// setLimits refuses to run unbounded outside Linux.
func setLimits(int, int64) error { return errNotLinux }

func setLimitsExceptAS(int, int64) error { return errNotLinux }
