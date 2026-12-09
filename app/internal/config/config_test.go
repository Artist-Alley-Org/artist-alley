// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package config

import "testing"

// TestUpdateCheckLocked pins the AA_UPDATE_CHECK contract (#1518, ADR
// 0107): the variable can only lock the update check off. Unset, empty
// and on values never grant consent (they defer to the admin setting),
// and an unrecognised value fails closed.
func TestUpdateCheckLocked(t *testing.T) {
	cases := []struct {
		name   string
		value  string
		set    bool
		locked bool
	}{
		{"unset defers to the admin setting", "", false, false},
		{"empty defers to the admin setting", "", true, false},
		{"on does not grant consent", "on", true, false},
		{"true does not grant consent", "true", true, false},
		{"1 does not grant consent", "1", true, false},
		{"yes does not grant consent", "YES", true, false},
		{"off locks", "off", true, true},
		{"OFF locks", "OFF", true, true},
		{"padded off locks", " off ", true, true},
		{"false locks", "false", true, true},
		{"0 locks", "0", true, true},
		{"no locks", "no", true, true},
		{"n locks", "n", true, true},
		{"a typo fails closed", "of", true, true},
		{"an unknown word fails closed", "maybe", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := updateCheckLocked(tc.value, tc.set); got != tc.locked {
				t.Fatalf("updateCheckLocked(%q, %v) = %v, want %v", tc.value, tc.set, got, tc.locked)
			}
		})
	}
}

// TestLoad_UpdateCheckLocked proves Load reads AA_UPDATE_CHECK through
// the same parser, so the lock is centralised in config.
func TestLoad_UpdateCheckLocked(t *testing.T) {
	t.Setenv("AA_DB_PASSWORD", "test-only")
	t.Setenv("AA_SCRAMBLE_KEY", "test-only")

	t.Setenv("AA_UPDATE_CHECK", "off")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.UpdateCheckLocked {
		t.Fatal("AA_UPDATE_CHECK=off: UpdateCheckLocked = false, want true")
	}

	t.Setenv("AA_UPDATE_CHECK", "on")
	c, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.UpdateCheckLocked {
		t.Fatal("AA_UPDATE_CHECK=on: UpdateCheckLocked = true, want false")
	}
}

// TestLoad_DirectorySuggestedURL pins AA_FEDERATION_DIRECTORY_SUGGESTED_URL
// (#1520): unset means no suggested directory, and a set value is read as
// the one place the suggestion comes from, trimmed of surrounding space.
func TestLoad_DirectorySuggestedURL(t *testing.T) {
	t.Setenv("AA_DB_PASSWORD", "test-only")
	t.Setenv("AA_SCRAMBLE_KEY", "test-only")

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DirectorySuggestedURL != "" {
		t.Fatalf("unset: DirectorySuggestedURL = %q, want empty (no suggestion by default)", c.DirectorySuggestedURL)
	}

	t.Setenv("AA_FEDERATION_DIRECTORY_SUGGESTED_URL", "  https://directory.example  ")
	c, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DirectorySuggestedURL != "https://directory.example" {
		t.Fatalf("set: DirectorySuggestedURL = %q, want %q", c.DirectorySuggestedURL, "https://directory.example")
	}
}
