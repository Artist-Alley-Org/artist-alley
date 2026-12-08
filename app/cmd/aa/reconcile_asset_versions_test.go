// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package main

import (
	"strings"
	"testing"
)

// #1639: the -preview-retry flag rules, checked before any configuration or
// database is touched. The default (terminal) mode's rules are unchanged.
func TestReconcileAssetVersions_PreviewRetryFlags(t *testing.T) {
	asset := "00000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-preview-retry"}, "-preview-retry needs -asset"},
		{[]string{"-asset", asset, "-preview-retry", "-overdue", "0s"}, "-overdue must be positive"},
		{[]string{"-asset", asset, "-preview-retry", "-apply"}, "-apply with -asset needs -version"},
		{[]string{"-asset", asset, "-preview-retry", "-limit", "3"}, "-limit applies to backfilled drafts only"},
		{[]string{"-version", asset}, "-version is only used with -asset"},
	} {
		err := runReconcileAssetVersions(tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: got %v, want %q", tc.args, err, tc.want)
		}
	}
}
