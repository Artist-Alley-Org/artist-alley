// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package outbox_test

// #1776 sender through the real delivery worker: a fields Update, recorded
// for one peer by assetsend.RecordFieldsUpdate, is sent as an actor-signed
// Update carrying exactly aa:asset and aa:fields, in clear (an asset-state
// announcement is never sealed, §17.9 and §19.1), and the same logical
// Update on a retry. A change after it was recorded that makes it
// ineligible refuses it for good before any request; it is never sent as a
// flags-only Update or with an entry stripped.
//
// The peer holds the four tokens because the test writes them into its
// stored intersection (a unit fixture; the handshake that stores them is
// the two-instance gate's). A receiver that does not apply the profile
// still refuses aa:fields (profile_not_negotiated), which this file also
// shows. The receiver is the stub of delivery_asset_version_test.go.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetsend"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

const flProfiles = `["share-lifecycle-1","archival-1","original-transfer-1","asset-metadata-1","asset-fields-1"]`

// flFx is avFx with the fields (and metadata) sources wired, the peer
// holding all four fields tokens, its own field definitions, and the actor
// key the envelopes are signed with.
type flFx struct {
	*avFx
	pub    ed25519.PublicKey
	prefix string
}

func newFLFx(t *testing.T) *flFx {
	t.Helper()
	f := &flFx{avFx: newAVFx(t), prefix: "fl" + randHex(4)}
	ctx := context.Background()
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM field_definition WHERE code LIKE $1`, f.prefix+"%")
		// The work this fixture's changes queued (no processor runs here).
		_, _ = f.pool.Exec(c, `DELETE FROM federation_field_work WHERE peer_id = $1 OR asset_id IN (SELECT id FROM assets WHERE owner_user_ref = $2)`,
			f.peer, f.owner)
	})
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, f.peer, flProfiles); err != nil {
		t.Fatal(err)
	}
	f.worker.SetAssetFlagUpdateMember(assetsend.Source{Pool: f.pool}.FlagUpdateMember)
	f.worker.SetAssetMetadataUpdateMembers(assetsend.Source{Pool: f.pool}.MetadataUpdateMembers)
	f.worker.SetAssetFieldsUpdateMembers(assetsend.Source{Pool: f.pool}.FieldsUpdateMembers)
	f.pub = wireTestActorSigner(t, f.worker)
	return f
}

// flWorker is a fresh worker wired as newFLFx wires its own (fields false
// leaves the fields source unwired).
func (f *flFx) flWorker(t *testing.T, fields bool) (*outbox.Worker, ed25519.PublicKey) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	w := outbox.NewWorker(outbox.DeliveryConfig{Interval: time.Hour, BatchSize: 100, RequestTimeout: 5 * time.Second},
		f.pool, &outbox.IdentitySigner{PrivateKey: priv, KeyURL: avLocal + "/federation/instance#main-key"},
		func(_ context.Context, id uuid.UUID) (outbox.PeerInfo, error) {
			return outbox.PeerInfo{ID: id, InstanceURL: f.stub.srv.URL, Enabled: true, Connected: true}, nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	pub := wireTestActorSigner(t, w)
	w.SetAssetVersionMember(assetsend.Source{Pool: f.pool}.Member)
	w.SetAssetFlagUpdateMember(assetsend.Source{Pool: f.pool}.FlagUpdateMember)
	w.SetAssetMetadataUpdateMembers(assetsend.Source{Pool: f.pool}.MetadataUpdateMembers)
	if fields {
		w.SetAssetFieldsUpdateMembers(assetsend.Source{Pool: f.pool}.FieldsUpdateMembers)
	}
	return w, pub
}

// field is an opted-in text definition named prefix_name.
func (f *flFx) field(name string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO field_definition (code, label, type) VALUES ($1, $2, 'text') RETURNING id`,
		f.prefix+"_"+name, "Label "+name).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.mdExec(`INSERT INTO federation_field_value_sharing (field_id, shared_by_user_ref) VALUES ($1, $2)`, id, f.owner)
	return id
}

func (f *flFx) text(a avAsset, field uuid.UUID, v string) {
	f.t.Helper()
	f.mdExec(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, $3)
		ON CONFLICT (asset_id, field_id) DO UPDATE SET value_text = EXCLUDED.value_text`, a.id, field, v)
}

// recordFL records a fields Update of a to the peer, in a REPEATABLE READ
// transaction holding a's row as the fields work does, and queues it
// peer-wide as the dispatcher does. It returns the activity, its URI and
// the recorded aa:fields.
func (f *flFx) recordFL(a avAsset) (uuid.UUID, string, string) {
	f.t.Helper()
	ctx := context.Background()
	var id uuid.UUID
	if err := pgx.BeginTxFunc(ctx, f.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM assets WHERE id = $1 FOR UPDATE`, a.id); err != nil {
			return err
		}
		var err error
		id, err = assetsend.RecordFieldsUpdate(ctx, tx, f.writer, assetsend.FieldsChange{AssetID: a.id, PeerID: f.peer, BaseURL: avLocal,
			Username: func(context.Context, int64) string { return "alice" }})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	if id == uuid.Nil {
		f.t.Fatal("nothing recorded")
	}
	var uri, capture string
	if err := f.pool.QueryRow(ctx, `SELECT activity_uri, payload->>'fields_capture' FROM activities WHERE id = $1`, id).Scan(&uri, &capture); err != nil {
		f.t.Fatal(err)
	}
	var c assetsend.AssetFieldsCapture
	if err := json.Unmarshal([]byte(capture), &c); err != nil {
		f.t.Fatal(err)
	}
	f.mdExec(`INSERT INTO federation_outbox (activity_id, peer_id, sensitivity, next_attempt_at) VALUES ($1, $2, 'public', now())`, id, f.peer)
	return id, uri, c.Member
}

// fieldsApplied is a receiver that applies asset-fields-1 (none does yet):
// every token negotiated, the switch on.
func fieldsApplied(localOrigin string) federation.MemberContext {
	mc := mdReceiver(localOrigin)
	mc.AssetFields = true
	return mc
}

// checkFieldsSent checks a fields Update as it was received: in clear, its
// actor signature verifies, it carries exactly aa:asset and aa:fields (and
// the actor's inline key when the actor has one), it passes the member
// checks of a receiver applying the profile and is refused by today's
// receiver, nothing local is on it, and its aa:fields is want, the
// recorded member in its RFC 8785 form (§19.4). The envelope's JSON
// encoding escapes <, > and & as every envelope's does (the metadata
// Update's too); the signature covers the canonical form, so the received
// member is compared in that form.
func checkFieldsSent(t *testing.T, raw []byte, pub ed25519.PublicKey, localOrigin, want string) *federation.Envelope {
	t.Helper()
	env, err := federation.Unmarshal(raw)
	if err != nil {
		t.Fatalf("not an envelope: %v", err)
	}
	pubPEM, err := federation.PublicKeyToPEM(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Verify(pubPEM); err != nil {
		t.Fatalf("the actor signature does not verify: %v", err)
	}
	if env.Type != federation.ActivityUpdate || env.Encryption != nil {
		t.Fatalf("type %s, sealed %v", env.Type, env.Encryption != nil)
	}
	members := make([]string, 0, len(env.Extra))
	for k := range env.Extra {
		if k != federation.PropEncryptionPublicKey {
			members = append(members, k)
		}
	}
	slices.Sort(members)
	if !slices.Equal(members, []string{federation.MemberArchivalAsset, federation.MemberAssetFields}) {
		t.Fatalf("members %v", members)
	}
	if c, err := federation.Canonicalize([]byte(want)); err != nil || string(c) != want {
		t.Fatalf("the recorded member is not in its RFC 8785 form: %s %v", c, err)
	}
	if got, err := federation.Canonicalize(env.Extra[federation.MemberAssetFields]); err != nil || string(got) != want {
		t.Fatalf("aa:fields %s (canonical %s, %v), want %s", env.Extra[federation.MemberAssetFields], got, err, want)
	}
	if err := federation.ValidateMembers(env, fieldsApplied(localOrigin)); err != nil {
		t.Fatalf("the member checks of a receiver applying the profile: %v", err)
	}
	if err := federation.ValidateMembers(env, mdReceiver(localOrigin)); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Fatalf("a receiver not applying the profile: %v, want profile_not_negotiated", err)
	}
	for _, local := range []string{"share_id", "share_activity_id", "version_id", federation.FieldsCaptureKey, federation.AssetFieldsMemberKey,
		`"sources"`, `"withheld"`, `"owner_user_ref"`} {
		if strings.Contains(string(raw), local) {
			t.Errorf("%q is on the wire", local)
		}
	}
	tampered := *env
	tampered.Extra = map[string]json.RawMessage{federation.MemberArchivalAsset: env.Extra[federation.MemberArchivalAsset],
		federation.MemberAssetFields: json.RawMessage(`{"fields":[]}`)}
	if err := tampered.Verify(pubPEM); err == nil {
		t.Fatal("a tampered envelope verifies")
	}
	return env
}

// One request, in clear even though the peer supports sealing and the
// actor and a recipient have keys: the Update is peer-wide and has no
// recipient user. Sent before its version's announcement, which is still
// queued.
func TestDelivery_FieldsUpdate_SentInClearWithExactlyBothMembers(t *testing.T) {
	f := newFLFx(t)
	ctx := context.Background()
	seedSenderKeypair(t, ctx, f.pool, f.owner)
	recipientPub, _ := freshRecipientKeypair(t)
	wireHooks(t, f.worker, true, recipientPub)
	caption := f.field("caption")
	a, g := f.shared("", "")
	f.text(a, caption, "Harbour <at> dawn & dusk")
	id, uri, want := f.recordFL(a)
	if !strings.Contains(want, "Harbour") {
		t.Fatalf("recorded %s", want)
	}
	hits := f.stub.hits
	f.worker.RunOnce(ctx)
	raw := f.envelope(uri)
	if raw == nil {
		t.Fatalf("not sent (%v)", f.stub.types())
	}
	if f.stub.hits != hits+1 {
		t.Fatalf("%d requests", f.stub.hits-hits)
	}
	env := checkFieldsSent(t, raw, f.pub, f.stub.srv.URL, want)
	if env.Actor != avLocal+"/users/alice" || env.Object != avLocal+"/assets/"+a.id.String() {
		t.Fatalf("actor %s object %s", env.Actor, env.Object)
	}
	m, err := federation.ParseArchivalAsset(env.Extra[federation.MemberArchivalAsset])
	if err != nil || m.Version.Number != 1 || m.Description != nil || m.Files[0].ContentURI != "cas://"+a.hash {
		t.Fatalf("aa:asset %+v %v", m, err)
	}
	s, err := federation.ParseAssetFields(env.Extra[federation.MemberAssetFields])
	if err != nil || len(s.Fields) != 1 || s.Fields[0].Code != f.prefix+"_caption" || *s.Fields[0].Value.Text != "Harbour <at> dawn & dusk" {
		t.Fatalf("aa:fields %+v %v", s, err)
	}
	if st, _, _ := f.row(id); st != "sent" {
		t.Fatalf("the Update is %s", st)
	}
	if st, _, _ := f.row(g.announcement); st != "queued" {
		t.Fatalf("the announcement is %s", st)
	}
}

// A failed first request is retried by a fresh worker as the same
// activity: the same id, published and aa:fields, though the value
// changed meanwhile, and no new activity.
func TestDelivery_FieldsUpdate_ARetryIsTheSameUpdate(t *testing.T) {
	f := newFLFx(t)
	ctx := context.Background()
	caption := f.field("caption")
	a, _ := f.shared("", "")
	f.text(a, caption, "Frozen")
	id, uri, want := f.recordFL(a)
	var before int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM activities WHERE actor_user_ref = $1`, f.owner).Scan(&before)
	f.stub.mu.Lock()
	f.stub.unavailable = string(federation.ActivityUpdate)
	f.stub.mu.Unlock()
	f.worker.RunOnce(ctx)
	if st, attempts, _ := f.row(id); st != "queued" || attempts != 1 || f.envelope(uri) != nil {
		t.Fatalf("after the 503: %s, %d attempts", st, attempts)
	}
	f.text(a, caption, "Edited later")
	f.stub.mu.Lock()
	f.stub.unavailable = ""
	f.stub.mu.Unlock()
	f.mdExec(`UPDATE federation_outbox SET next_attempt_at = now() WHERE activity_id = $1`, id)
	w, pub := f.flWorker(t, true)
	w.RunOnce(ctx)
	raw := f.envelope(uri)
	if raw == nil {
		t.Fatal("not sent on the retry")
	}
	env := checkFieldsSent(t, raw, pub, f.stub.srv.URL, want)
	var published time.Time
	_ = f.pool.QueryRow(ctx, `SELECT published_at FROM activities WHERE id = $1`, id).Scan(&published)
	if !env.Published.Equal(published) {
		t.Fatalf("published %s, recorded %s", env.Published, published)
	}
	var after int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM activities WHERE actor_user_ref = $1`, f.owner).Scan(&after)
	if after != before {
		t.Fatalf("%d activities after the retry, was %d", after, before)
	}
}

// A change after recording that makes the Update ineligible refuses it for
// good before any request; the recorded error carries no value.
func TestDelivery_FieldsUpdate_RefusedWithoutARequest(t *testing.T) {
	type step struct {
		name   string
		change func(f *flFx, a avAsset, g avGrant, field, id uuid.UUID)
		cause  string
	}
	steps := []step{
		{"the share revoked", func(f *flFx, _ avAsset, g avGrant, _, _ uuid.UUID) { f.revokeShare(g) }, ""},
		{"the share expired", func(f *flFx, _ avAsset, g avGrant, _, _ uuid.UUID) {
			f.mdExec(`UPDATE federation_shares SET expires_at = now() - interval '1 hour' WHERE id = $1`, g.share)
		}, ""},
		{"the peer disabled in the database (the worker's lookup still says enabled)", func(f *flFx, _ avAsset, _ avGrant, _, _ uuid.UUID) {
			f.mdExec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peer)
		}, ""},
		{"the asset's tier changed", func(f *flFx, a avAsset, _ avGrant, _, _ uuid.UUID) {
			f.mdExec(`UPDATE assets SET sensitivity = 'team' WHERE id = $1`, a.id)
		}, ""},
		{"the asset deleted", func(f *flFx, a avAsset, _ avGrant, _, _ uuid.UUID) {
			f.mdExec(`UPDATE assets SET deleted_at = now() WHERE id = $1`, a.id)
		}, ""},
		{"the field opted out", func(f *flFx, _ avAsset, _ avGrant, field, _ uuid.UUID) {
			f.mdExec(`DELETE FROM federation_field_value_sharing WHERE field_id = $1`, field)
		}, ""},
		{"the field gated", func(f *flFx, _ avAsset, _ avGrant, field, _ uuid.UUID) {
			f.mdExec(`UPDATE field_definition SET read_capability = 'system.admin' WHERE id = $1`, field)
		}, ""},
		{"the capture malformed in the record", func(f *flFx, _ avAsset, _ avGrant, _, id uuid.UUID) {
			f.mdExec(`UPDATE activities SET payload = jsonb_set(payload, '{fields_capture}', 'null') WHERE id = $1`, id)
		}, ""},
		{"a wire aa:fields injected into the record", func(f *flFx, _ avAsset, _ avGrant, _, id uuid.UUID) {
			f.mdExec(`UPDATE activities SET payload = payload || '{"aa:fields":{"fields":[]}}'::jsonb WHERE id = $1`, id)
		}, ""},
		{"a built aa:fields injected into the record", func(f *flFx, _ avAsset, _ avGrant, _, id uuid.UUID) {
			f.mdExec(`UPDATE activities SET payload = payload || '{"asset_fields":{"fields":[]}}'::jsonb WHERE id = $1`, id)
		}, ""},
		{"a metadata capture beside the fields capture", func(f *flFx, _ avAsset, _ avGrant, _, id uuid.UUID) {
			f.mdExec(`UPDATE activities SET payload = payload || '{"metadata_capture":"x"}'::jsonb WHERE id = $1`, id)
		}, ""},
	}
	for _, token := range federation.AssetFieldsProfiles {
		token := token
		steps = append(steps, step{"the peer dropped " + token, func(f *flFx, _ avAsset, _ avGrant, _, _ uuid.UUID) {
			f.mdExec(`UPDATE federation_peers SET capabilities = capabilities - $2::text WHERE id = $1`, f.peer, token)
		}, token})
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			f := newFLFx(t)
			caption := f.field("caption")
			a, g := f.shared("", "")
			f.text(a, caption, "Secret caption")
			id, uri, _ := f.recordFL(a)
			s.change(f, a, g, caption, id)
			hits := f.stub.hits
			f.worker.RunOnce(context.Background())
			var lastErr string
			_ = f.pool.QueryRow(context.Background(), `SELECT COALESCE(last_error, '') FROM federation_outbox WHERE activity_id = $1`, id).Scan(&lastErr)
			if st, _, _ := f.row(id); st != "failed" || f.envelope(uri) != nil || f.stub.hits != hits {
				t.Fatalf("status %s, %d requests, last error %q", st, f.stub.hits-hits, lastErr)
			}
			if strings.Contains(lastErr, "Secret") {
				t.Fatalf("the error carries a value: %s", lastErr)
			}
			if s.cause != "" && (!strings.Contains(lastErr, federation.ErrProfileNotNegotiated.Error()) || !strings.Contains(lastErr, s.cause)) {
				t.Fatalf("recorded cause %q", lastErr)
			}
		})
	}

	t.Run("no fields source wired: refused, not sent as flags", func(t *testing.T) {
		f := newFLFx(t)
		caption := f.field("caption")
		a, _ := f.shared("", "")
		f.text(a, caption, "Value")
		id, uri, _ := f.recordFL(a)
		w, _ := f.flWorker(t, false)
		hits := f.stub.hits
		w.RunOnce(context.Background())
		if st, _, _ := f.row(id); st != "failed" || f.envelope(uri) != nil || f.stub.hits != hits {
			t.Fatalf("status %s, %d requests", st, f.stub.hits-hits)
		}
	})

	t.Run("the aa:Share not delivered yet waits", func(t *testing.T) {
		f := newFLFx(t)
		caption := f.field("caption")
		a, g := f.shared("", "")
		f.text(a, caption, "Value")
		id, uri, _ := f.recordFL(a)
		f.mdExec(`UPDATE federation_outbox SET status = 'queued' WHERE activity_id = $1 AND peer_id = $2`, g.shareActivity, f.peer)
		f.worker.RunOnce(context.Background())
		if st, attempts, _ := f.row(id); st != "queued" || attempts != 1 || f.envelope(uri) != nil {
			t.Fatalf("status %s, %d attempts", st, attempts)
		}
	})
}

// With the fields source wired, a metadata Update and a fields Update of
// the same asset go in one batch, each exactly as its profile says: the
// descriptive delivery is unchanged.
func TestDelivery_FieldsUpdate_BesideAnUnchangedMetadataUpdate(t *testing.T) {
	f := newFLFx(t)
	caption := f.field("caption")
	a, _ := f.shared("Harbour", "")
	f.text(a, caption, "Caption")
	_, metaURI := f.recordMD(a, "")
	_, fieldsURI, want := f.recordFL(a)
	hits := f.stub.hits
	f.worker.RunOnce(context.Background())
	if f.stub.hits != hits+1 {
		t.Fatalf("%d requests for two Updates, want one batch", f.stub.hits-hits)
	}
	checkSent(t, f.envelope(metaURI), f.pub, f.stub.srv.URL, `{"title":"Harbour","description":null,"rights":null,"requiredStatement":null}`)
	checkFieldsSent(t, f.envelope(fieldsURI), f.pub, f.stub.srv.URL, want)
}
