// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/config"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/metadata"
)

// #1577: the shipped title and description definitions are views onto
// assets.title / assets.description (migration 00044). Those columns
// leave through surfaces that consult no per-field gate (GET
// /assets/{id}, the IIIF manifest label and summary, browse, search,
// collections and more), so a read capability on a mirrored definition
// would be honoured by GET /assets/{id}/fields alone and promise a
// protection nothing else keeps. Gating a mirrored definition is
// therefore refused at configuration:
//
//   - PATCH /fields/{id} answers 400 to a non-empty read_capability on a
//     mirrored definition, show_on_card cleared in the same request or
//     not, and the stored gate stays empty;
//   - clearing a gate (read_capability "") stays legal, so a gate set
//     before this rule can be taken off through the API;
//   - metadata.CheckMirroredFieldGates, run by the server at boot,
//     refuses to start while a mirrored definition already carries a
//     gate, without changing the row.
//
// The invariant is asserted, not only the status code: whenever a
// mirrored definition holds a gate, a signed-in nonholder who can open
// the asset must see the column on no surface. With the refusal removed
// the PATCH lands and that assertion reports the leak.
func TestMirroredFieldGate_RefusedAtConfiguration(t *testing.T) {
	pool, _ := openServerPool(t)
	initAtrestForOutboxWiring(t)
	ctx := context.Background()
	s, err := New(config.Config{StorageBackend: "fs", StorageFSRoot: t.TempDir(), HTTPAddr: "127.0.0.1:0"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), pool, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	marker := "mfg" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	user := func(name string, caps ...string) (int64, string) {
		t.Helper()
		var ref int64
		if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, $1, 1) RETURNING ref`,
			name+"-"+marker[:10]).Scan(&ref); err != nil {
			t.Fatal(err)
		}
		tok, _ := auth.NewAPIToken()
		exec(`INSERT INTO api_tokens (user_ref, name, token_hash) VALUES ($1, 'mirror gate', $2)`, ref, auth.HashAPIToken(tok))
		for _, c := range caps {
			exec(`INSERT INTO user_capability_grants (user_ref, capability_code) VALUES ($1, $2)`, ref, c)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, ref) })
		return ref, tok
	}
	owner, _ := user("mfg-owner")
	_, strangerTok := user("mfg-stranger")
	_, holderTok := user("mfg-holder", "fields.admin")
	_, adminTok := user("mfg-fieldadmin", "fields.admin")

	// The two shipped mirrored definitions, restored exactly after.
	type def struct {
		id     uuid.UUID
		column string
		gate   *string
		card   bool
	}
	var defs []def
	rows, err := pool.Query(ctx, `SELECT id, mirrors_column, read_capability, show_on_card
		FROM field_definition WHERE mirrors_column IS NOT NULL ORDER BY mirrors_column`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var d def
		if err := rows.Scan(&d.id, &d.column, &d.gate, &d.card); err != nil {
			t.Fatal(err)
		}
		defs = append(defs, d)
	}
	rows.Close()
	if len(defs) != 2 || defs[0].column != "description" || defs[1].column != "title" {
		t.Fatalf("fixture: want the shipped description and title mirrors, got %+v", defs)
	}
	for _, d := range defs {
		if d.gate != nil && *d.gate != "" {
			t.Fatalf("fixture: mirrored %s starts gated (%q)", d.column, *d.gate)
		}
	}
	t.Cleanup(func() {
		for _, d := range defs {
			_, _ = pool.Exec(context.Background(), `UPDATE field_definition SET read_capability = $2, show_on_card = $3 WHERE id = $1`,
				d.id, d.gate, d.card)
		}
	})

	// A public, active, ready asset: a signed-in stranger can open it.
	asset := uuid.New()
	hash := fmt.Sprintf("%064x", asset[:])
	exec(`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 1024, 'image/png', 'fs')
		ON CONFLICT (hash) DO NOTHING`, hash)
	title, desc := "MTITLE-"+marker, "MDESC-"+marker
	exec(`INSERT INTO assets (id, title, description, asset_type, owner_user_ref, sensitivity, status, processing_status, file_hash, file_extension)
		VALUES ($1, $2, $3, 1, $4, 'public', 'active', 'ready', $5, 'png')`, asset, title, desc, owner, hash)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, asset) })
	value := map[string]string{"title": title, "description": desc}

	do := func(method, tok, path string, body any) (int, string) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rd)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// The surfaces that carry each column. The asset manifest's label is
	// the title; it emits no description.
	record, fieldsList := "/api/v1/assets/"+asset.String(), "/api/v1/assets/"+asset.String()+"/fields"
	surfaces := map[string][]string{
		"title":       {record, fieldsList, "/iiif/3/asset/" + asset.String() + "/manifest.json"},
		"description": {record, fieldsList},
	}
	storedGate := func(id uuid.UUID) string {
		t.Helper()
		var g *string
		if err := pool.QueryRow(ctx, `SELECT read_capability FROM field_definition WHERE id = $1`, id).Scan(&g); err != nil {
			t.Fatal(err)
		}
		if g == nil {
			return ""
		}
		return *g
	}
	// The invariant: a mirrored definition holding a gate means a
	// nonholder sees its column nowhere. The holder always sees it.
	invariant := func(label string, d def) {
		t.Helper()
		gated := storedGate(d.id) != ""
		for _, path := range surfaces[d.column] {
			code, b := do(http.MethodGet, strangerTok, path, nil)
			if code != http.StatusOK {
				t.Fatalf("%s: fixture: the stranger must be able to open the asset, %s answered %d:\n%s", label, path, code, b)
			}
			if gated && strings.Contains(b, value[d.column]) {
				t.Errorf("%s: LEAK: mirrored %s carries a read gate, yet %s hands assets.%s to a nonholder", label, d.column, path, d.column)
			}
			if code, b := do(http.MethodGet, holderTok, path, nil); code != http.StatusOK || !strings.Contains(b, value[d.column]) {
				t.Errorf("%s: the capability holder must see assets.%s on %s (status %d)", label, d.column, path, code)
			}
		}
	}

	for _, d := range defs {
		path := "/api/v1/fields/" + d.id.String()
		invariant("before any PATCH, "+d.column, d)
		for _, body := range []map[string]any{
			{"read_capability": "fields.admin"},
			{"read_capability": "fields.admin", "show_on_card": false},
		} {
			code, b := do(http.MethodPatch, adminTok, path, body)
			if code != http.StatusBadRequest || !strings.Contains(b, "cannot carry a read capability") {
				t.Errorf("PATCH %s %v: want 400 refusing the gate, got %d %s", d.column, body, code, b)
			}
			if g := storedGate(d.id); g != "" {
				t.Errorf("PATCH %s %v: the stored gate must stay empty, it is %q", d.column, body, g)
			}
			invariant(fmt.Sprintf("after PATCH %s %v", d.column, body), d)
		}
		// Taking a gate off is always legal.
		if code, b := do(http.MethodPatch, adminTok, path, map[string]any{"read_capability": ""}); code != http.StatusOK {
			t.Errorf("PATCH %s clearing the gate: want 200, got %d %s", d.column, code, b)
		}
		invariant("after clearing, "+d.column, d)
	}
	// A control on an ordinary definition: the same PATCH lands, so the
	// refusal above is the mirror rule, not a broken request.
	{
		var ordinary uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO field_definition (code, label, type) VALUES ($1, 'mirror gate control', 'text') RETURNING id`,
			marker+"_ctl").Scan(&ordinary); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM field_definition WHERE id = $1`, ordinary) })
		if code, b := do(http.MethodPatch, adminTok, "/api/v1/fields/"+ordinary.String(), map[string]any{"read_capability": "fields.admin"}); code != http.StatusOK {
			t.Fatalf("control: gating an ordinary definition must succeed, got %d %s", code, b)
		}
	}

	// A gate that predates the rule (written out of band here, as an
	// upgrade from a release that accepted the PATCH would find it): the
	// boot check refuses, names the definition, and leaves the row alone.
	if err := metadata.CheckMirroredFieldGates(ctx, pool); err != nil {
		t.Fatalf("boot check on an ungated catalogue: %v", err)
	}
	title0 := defs[1]
	exec(`UPDATE field_definition SET read_capability = 'fields.admin' WHERE id = $1`, title0.id)
	err = metadata.CheckMirroredFieldGates(ctx, pool)
	if err == nil || !strings.Contains(err.Error(), title0.id.String()) || !strings.Contains(err.Error(), "assets.title") {
		t.Errorf("boot check with a gated mirrored title: want a refusal naming %s and assets.title, got %v", title0.id, err)
	}
	if g := storedGate(title0.id); g != "fields.admin" {
		t.Errorf("boot check must leave the stored gate for the operator to clear; stored %q", g)
	}
	exec(`UPDATE field_definition SET read_capability = NULL WHERE id = $1`, title0.id)
	if err := metadata.CheckMirroredFieldGates(ctx, pool); err != nil {
		t.Errorf("boot check after the gate is cleared: %v", err)
	}
}
