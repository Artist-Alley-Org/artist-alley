// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Integration tests for the Phase 1.22.I-f stage-4 decrypt
// branch in Dispatcher.dispatchOne. Drives RunOnce against a real
// Postgres + seeds federation_inbox rows directly so we can
// exercise the decrypt path without the HTTP-Sig / handler layer
// (the dispatcher_e2e_test.go file covers that wider integration
// for the plaintext path).
//
// What this file proves:
//
//   - Encrypted envelopes decrypt, env.Extra is restored, the row
//     transitions processed with was_encrypted=true +
//     decrypted_with_key_version=<the recipient key that worked>.
//   - The federation.inbox.decrypted audit row fires with the
//     right metadata shape.
//   - After a local rotation, an in-flight envelope naming the
//     now-retained recipient key version and a new one naming the
//     current version each open with exactly that version in one
//     attempt (#1581); once the retained version's grace window has
//     ended, the in-flight envelope is rejected without trying the
//     current key, and later deliveries still apply.
//   - Plaintext envelopes still flow through with
//     was_encrypted=false + no decrypted audit row.
//   - Corrupt ciphertext rejects with reject_reason=decrypt_failed
//     + a federation.inbox.decrypt_failed audit row.
//   - Dispatcher missing senderEncKey OR recipientUserRef hook
//     rejects with a distinct audit reason — the boot-config
//     defence-in-depth invariant.
//   - The single cached sender key opens only the sender version it
//     is cached at (#1581): after the sender's newer version has been
//     cached, an in-flight envelope declaring the older version is
//     rejected as decrypt_failed with the internal reason
//     sender_key_version_unavailable, distinct from a sender key
//     lookup that finds nothing (sender_key_missing).
//   - The sealed block's sender_key_id must be exactly the envelope
//     actor followed by "#encryption-key" (ADR 0105 O5a, #1581). A
//     missing, empty or other value is rejected as decrypt_failed
//     with the internal reason sender_key_id_mismatch before the
//     sender key is looked up, with fixed diagnostics; recipient
//     resolution keeps its precedence, and a canonical id opens a
//     row that has no stored verified key pair, as before.
//
// Skips without AA_DB_PASSWORD.

package inbox_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mscrnt/artist-alley/app/internal/audit"
	"github.com/mscrnt/artist-alley/app/internal/federation"
	"github.com/mscrnt/artist-alley/app/internal/federation/inbox"
	"github.com/mscrnt/artist-alley/app/internal/federation/userkeys"
)

// --- shared fixtures -----------------------------------------------------

// decryptFx is the per-test fixture set the dispatcher decrypt
// suite needs: a recipient user with a current encryption key, a
// peer, a sender pubkey (synthetic — we never look it up via
// remote.Handler in these tests; the hook returns the fixture's
// senderPub at senderVersion, the pair the remote-actor cache would
// hold), and a dispatcher wired with all three hooks.
type decryptFx struct {
	t             *testing.T
	pool          *pgxpool.Pool
	logger        *slog.Logger
	logs          *lockedBuffer
	recipientRef  int64
	recipientURI  string
	senderActor   string
	senderPub     []byte
	senderPriv    []byte
	senderVersion int32
	peerID        uuid.UUID
	dispatcher    *inbox.Dispatcher
	auditRec      *audit.Recorder
}

func newDecryptFx(t *testing.T) *decryptFx {
	t.Helper()
	pool := openPool(t)
	t.Cleanup(pool.Close)
	// The dispatcher's log lines are kept so a test can check what its
	// diagnostics contain.
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	ctx := context.Background()

	recipientRef := fixtureUser(t, ctx, pool)

	// The recipient actor URI mirrors the production shape
	// (<base>/users/<username>). The recipientUserRef hook
	// parses the trailing username segment + queries the user
	// table — same code path production uses.
	var username string
	if err := pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, recipientRef).Scan(&username); err != nil {
		t.Fatalf("read recipient username: %v", err)
	}
	recipientURI := "https://studio-a.example/users/" + username

	// Seed the recipient's current encryption key.
	_, _ = seedUserKey(t, ctx, pool, recipientRef, 1, true, time.Time{})

	// Synthetic sender — we don't go through remote.Handler in
	// these tests; the hook just returns the pubkey we generated
	// here, at version 1. Production wires the hook to
	// remote.Handler.GetEncryptionKey; both paths run through
	// the same downstream DecryptForUser walk.
	initAtrestForDecryptTest(t)
	senderActor := "https://studio-b.example/users/bob-" + randHex4()
	senderPub, senderPriv := mintSenderKeypair(t)

	// Peer row — the dispatcher's lookupPeer hook reads
	// federation_peers; we need a real row so dispatchOne's
	// stage-2 peer lookup succeeds.
	peerID := seedPeer(t, ctx, pool, recipientRef, "https://studio-b.example")

	auditRec := audit.NewRecorder(pool, logger)

	disp := inbox.NewDispatcher(
		inbox.DispatcherConfig{
			Interval:    time.Hour, // test drives RunOnce directly
			BatchSize:   100,
			MaxAttempts: 5,
		},
		inbox.New(pool),
		func(ctx context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
			return inbox.PeerInfo{
				ID:          id,
				InstanceURL: "https://studio-b.example",
				Enabled:     true,
				Connected:   true,
			}, nil
		},
		// An explicit stand-in Like handler: these tests exercise the
		// stage-4 decrypt branch, not the social write. A missing
		// handler is NOT processed any more — the dispatcher rejects
		// it as unsupported_activity (#1569) — so the fixture must
		// register one for the verb it dispatches.
		map[federation.ActivityType]inbox.HandlerFn{
			federation.ActivityLike: func(context.Context, *federation.Envelope, uuid.UUID, string, inbox.FederationInbox) (inbox.DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
				return inbox.OutcomeProcessed, "", uuid.UUID{}, nil
			},
		},
		logger,
	)
	disp.SetRawPool(pool)
	disp.SetRecipientUserRef(func(ctx context.Context, actorURI string) (int64, error) {
		// Parse trailing /users/<username> segment — mirrors api.go's
		// usernameFromActorURI helper.
		const marker = "/users/"
		idx := -1
		for i := len(actorURI) - len(marker); i >= 0; i-- {
			if actorURI[i:i+len(marker)] == marker {
				idx = i
				break
			}
		}
		if idx < 0 {
			return 0, errors.New("no users segment")
		}
		uname := actorURI[idx+len(marker):]
		var ref int64
		err := pool.QueryRow(ctx, `SELECT ref FROM "user" WHERE username = $1`, uname).Scan(&ref)
		return ref, err
	})
	disp.SetAudit(auditRec)

	fx := &decryptFx{
		t:             t,
		pool:          pool,
		logger:        logger,
		logs:          logs,
		recipientRef:  recipientRef,
		recipientURI:  recipientURI,
		senderActor:   senderActor,
		senderPub:     senderPub,
		senderPriv:    senderPriv,
		senderVersion: 1,
		peerID:        peerID,
		dispatcher:    disp,
		auditRec:      auditRec,
	}
	// The sender-key hook reads the fixture at call time, so a test
	// that rotates the sender (rotateSender) changes what the "cache"
	// returns, as a stored newer key would in production.
	disp.SetSenderEncKey(func(_ context.Context, actorURI string) ([]byte, int32, error) {
		if actorURI != fx.senderActor {
			return nil, 0, errors.New("synthetic: unknown sender")
		}
		return fx.senderPub, fx.senderVersion, nil
	})
	return fx
}

func seedPeer(t *testing.T, ctx context.Context, pool *pgxpool.Pool, handshakeRef int64, baseURL string) uuid.UUID {
	t.Helper()
	pub := make([]byte, 32)
	_, _ = rand.Read(pub)
	// federation_peers wants PEM for instance_public_key but the
	// dispatcher's peer lookup doesn't read it for the decrypt
	// branch (handler-side stage 8 verifies). We pass a stub PEM
	// string that satisfies the NOT NULL constraint.
	stubPEM := "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----"
	suffix := randHex4()
	var peerID uuid.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		VALUES ($1, $2, $3, 'connected', 'plaintext', TRUE, 'connected', $4)
		RETURNING id`,
		baseURL+"-"+suffix, "Studio B "+suffix, stubPEM, handshakeRef,
	).Scan(&peerID); err != nil {
		t.Fatalf("seed peer: %v", err)
	}
	t.Cleanup(func() {
		// Cleanup runs after the test's context is cancelled, so this
		// keeps its own deadline — t.Context() here would be dead on
		// arrival and the cleanup a silent no-op (#622).
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, peerID)
	})
	return peerID
}

// mintSenderKeypair mints a fresh X25519 keypair via the same
// userkeys.Generate path the recipient side uses. Returns the raw
// 32-byte pub + 32-byte priv scalar — exactly the bytes the
// EncryptActivityPayload primitive expects. The wrapped priv blob
// is unwrapped here so the test can hand the raw scalar to the
// seal primitive without going through the federation_user_keys
// table (the sender is synthetic; we don't model it in the DB).
func mintSenderKeypair(t *testing.T) (pub, priv []byte) {
	t.Helper()
	initAtrestForDecryptTest(t)
	p, wrapped, err := userkeys.Generate()
	if err != nil {
		t.Fatalf("userkeys.Generate: %v", err)
	}
	pk, err := userkeys.Unwrap(wrapped)
	if err != nil {
		t.Fatalf("userkeys.Unwrap: %v", err)
	}
	return p, pk.Bytes()
}

func randHex4() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// encryptPayload seals plaintext with the fixture's sender priv
// against a target recipient public key. Returns the wire-shape
// EncryptionBlock pieces ready to drop into the envelope.
func (fx *decryptFx) encryptPayload(plaintext, recipientPub []byte) (nonce, ciphertext []byte) {
	fx.t.Helper()
	n, ct, err := federation.EncryptActivityPayload(plaintext, fx.senderPriv, recipientPub)
	if err != nil {
		fx.t.Fatalf("EncryptActivityPayload: %v", err)
	}
	return n, ct
}

// buildEnvelope assembles the envelope shape the inbox dispatcher
// re-parses. encryption is optional — pass nil to build the
// plaintext path.
func (fx *decryptFx) buildEnvelope(verb federation.ActivityType, extra map[string]any, enc *federation.EncryptionBlock) (envelopeJSON []byte, activityID string) {
	fx.t.Helper()
	activityID = "https://studio-b.example/activities/" + uuid.NewString()
	env := &federation.Envelope{
		Context:   federation.ContextV1,
		Type:      verb,
		ID:        activityID,
		Actor:     fx.senderActor,
		Object:    "https://studio-a.example/posts/" + uuid.NewString(),
		Published: time.Now().UTC(),
		To:        []string{fx.recipientURI},
		Signature: &federation.Signature{
			Type:      federation.SignatureAlgEd25519,
			PublicKey: fx.senderActor + "#main-key",
			Value:     "AAAAAAAAAAAA",
		},
		Encryption: enc,
	}
	if enc == nil && extra != nil {
		raw := map[string]json.RawMessage{}
		for k, v := range extra {
			b, _ := json.Marshal(v)
			raw[k] = b
		}
		env.Extra = raw
	}
	b, err := env.Marshal()
	if err != nil {
		fx.t.Fatalf("envelope.Marshal: %v", err)
	}
	return b, activityID
}

// insertInbox writes the row + immediately flips status to
// 'processed' in a single transaction, then returns the row + ID.
// The two writes commit together, so the LISTEN/NOTIFY trigger on
// federation_inbox fires AFTER the status flip — the live app
// container's dispatcher (which polls + LISTENs on the same DB)
// sees the row as already-processed + skips it on its
// ListPendingInbox WHERE status='pending' query. The test then
// calls Dispatcher.DispatchRow directly so the stage-4 decrypt
// branch runs against the row WITHOUT a concurrent dispatcher
// fighting for the same MarkInbox* UPDATE.
//
// Without this isolation, scripts/test.sh's `go test` container
// (which connects to the same docker postgres the live app uses)
// would race the live app's dispatcher on every encrypted row +
// the test's terminal-state assertion would be non-deterministic.
//
// The activityID param is for traceability only; the row's
// activity_uri always gets a fresh UUID-suffixed URL so per-test
// rows never collide on the table's UNIQUE constraint.
func (fx *decryptFx) insertInbox(envelopeJSON []byte, activityID string, verb federation.ActivityType) (uuid.UUID, inbox.FederationInbox) {
	fx.t.Helper()
	ctx := context.Background()
	if activityID == "" {
		activityID = "https://studio-b.example/activities/" + uuid.NewString()
	}

	tx, err := fx.pool.Begin(ctx)
	if err != nil {
		fx.t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	q := inbox.New(tx)
	row, err := q.InsertInbox(ctx, inbox.InsertInboxParams{
		ActivityUri:  activityID,
		PeerID:       pgtype.UUID{Bytes: fx.peerID, Valid: true},
		ActorUri:     fx.senderActor,
		ActivityType: string(verb),
		ObjectKind:   ptrStr("post"),
		ObjectID:     pgtype.UUID{Bytes: uuid.New(), Valid: true},
		EnvelopeJson: envelopeJSON,
		HttpSigKey:   fx.senderActor + "#main-key",
	})
	if err != nil {
		fx.t.Fatalf("InsertInbox: %v", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE federation_inbox SET status = 'processed' WHERE id = $1`, row.ID,
	); err != nil {
		fx.t.Fatalf("flip status to processed: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		fx.t.Fatalf("commit: %v", err)
	}

	id := uuid.UUID(row.ID.Bytes)
	fx.t.Cleanup(func() {
		// Deliberately NOT t.Context() (#622): by the time Cleanup
		// callbacks run the test's context is already cancelled, so this
		// DELETE needs its own bound or it would be dead on arrival.
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = fx.pool.Exec(c, `DELETE FROM federation_inbox WHERE id = $1`, id)
	})
	// The returned `row` carries status='pending' (the InsertInbox
	// RETURNING clause is pre-UPDATE). Refresh from DB so the
	// row's status reflects the committed 'processed' value — the
	// dispatcher branches don't read status (it filters via
	// ListPendingInbox upstream) so this is purely diagnostic
	// hygiene.
	fresh, err := inbox.New(fx.pool).GetInboxByID(ctx, row.ID)
	if err != nil {
		fx.t.Fatalf("re-read row: %v", err)
	}
	return id, fresh
}

func ptrStr(s string) *string { return &s }

// readRowState fetches the columns the tests care about so each
// assertion is a single line at the call site.
type inboxRowState struct {
	status                  string
	rejectReason            *string
	wasEncrypted            bool
	decryptedWithKeyVersion *int32
}

func (fx *decryptFx) readRow(id uuid.UUID) inboxRowState {
	fx.t.Helper()
	var st inboxRowState
	if err := fx.pool.QueryRow(context.Background(),
		`SELECT status, reject_reason, was_encrypted, decrypted_with_key_version
		   FROM federation_inbox WHERE id = $1`, id,
	).Scan(&st.status, &st.rejectReason, &st.wasEncrypted, &st.decryptedWithKeyVersion); err != nil {
		fx.t.Fatalf("readRow: %v", err)
	}
	return st
}

// auditCount returns how many audit_events rows have the given
// event_type AND a metadata field matching key=value as a string.
func (fx *decryptFx) auditCount(eventType, metaKey, metaValue string) int {
	fx.t.Helper()
	var n int
	if err := fx.pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM audit_events
		WHERE event_type = $1
		  AND metadata->>$2 = $3`,
		eventType, metaKey, metaValue,
	).Scan(&n); err != nil {
		fx.t.Fatalf("auditCount: %v", err)
	}
	return n
}

// --- tests ---------------------------------------------------------------

// EncryptedEnvelope_DispatchesAndMarksRow proves the happy path:
// a sealed envelope flows through stage-4 decryption, env.Extra
// is restored, the fixture's stand-in Like handler records the row
// as processed with was_encrypted=true +
// decrypted_with_key_version=1.
func TestDispatcher_EncryptedEnvelope_DispatchesAndMarksRow(t *testing.T) {
	fx := newDecryptFx(t)

	recipientPub := fetchUserCurrentPub(t, fx.pool, fx.recipientRef)
	payload := map[string]any{} // a Like carries no activity members (§7.5)
	pt, _ := json.Marshal(payload)
	nonce, ct := fx.encryptPayload(pt, recipientPub)
	enc := &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         fx.senderActor + "#encryption-key",
		SenderKeyVersion:    1,
		RecipientKeyID:      fx.recipientURI + "#encryption-key",
		RecipientKeyVersion: 1,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ct),
	}

	envelope, _ := fx.buildEnvelope(federation.ActivityLike, nil, enc)
	id, row := fx.insertInbox(envelope, "", federation.ActivityLike)

	outcome := fx.dispatcher.DispatchRow(context.Background(), row)
	if outcome != inbox.OutcomeProcessed {
		t.Fatalf("DispatchRow: got %v want OutcomeProcessed", outcome)
	}

	st := fx.readRow(id)
	if st.status != "processed" {
		t.Errorf("status: got %q want processed", st.status)
	}
	if !st.wasEncrypted {
		t.Error("was_encrypted: got false want true (envelope was encrypted)")
	}
	if st.decryptedWithKeyVersion == nil || *st.decryptedWithKeyVersion != 1 {
		t.Errorf("decrypted_with_key_version: got %v want 1", st.decryptedWithKeyVersion)
	}
}

// EncryptedEnvelope_FiresDecryptedAuditEvent proves the audit
// recorder gets the happy-path event + the metadata shape carries
// peer + activity-type + the key versions an operator filter
// would group on.
func TestDispatcher_EncryptedEnvelope_FiresDecryptedAuditEvent(t *testing.T) {
	fx := newDecryptFx(t)
	// The sender's key is cached at version 2, so the envelope names
	// sender_key_version 2, a value distinct from the recipient's v1.
	fx.senderVersion = 2

	recipientPub := fetchUserCurrentPub(t, fx.pool, fx.recipientRef)
	pt := []byte(`{"content":"audit me"}`)
	nonce, ct := fx.encryptPayload(pt, recipientPub)
	enc := &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         fx.senderActor + "#encryption-key",
		SenderKeyVersion:    2, // the cached sender version; proves the sender_key_version metadata propagates
		RecipientKeyVersion: 1,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ct),
	}
	envelope, _ := fx.buildEnvelope(federation.ActivityLike, nil, enc)
	_, row := fx.insertInbox(envelope, "", federation.ActivityLike)

	beforeOK := fx.auditCount(audit.EventFederationInboxDecrypted, "peer_id", fx.peerID.String())
	fx.dispatcher.DispatchRow(context.Background(), row)
	afterOK := fx.auditCount(audit.EventFederationInboxDecrypted, "peer_id", fx.peerID.String())
	if afterOK != beforeOK+1 {
		t.Errorf("federation.inbox.decrypted count: before=%d after=%d want +1", beforeOK, afterOK)
	}

	// sender_key_version metadata = 2 (the sender version the
	// envelope declared and the cache holds), not 1 (the recipient's
	// local key version). Pivot on the activity-type to find this run's row.
	var senderVer int
	if err := fx.pool.QueryRow(context.Background(), `
		SELECT (metadata->>'sender_key_version')::int
		FROM audit_events
		WHERE event_type = $1 AND metadata->>'peer_id' = $2
		ORDER BY occurred_at DESC LIMIT 1`,
		audit.EventFederationInboxDecrypted, fx.peerID.String(),
	).Scan(&senderVer); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if senderVer != 2 {
		t.Errorf("audit sender_key_version: got %d want 2", senderVer)
	}
}

// rotateRecipient rotates the fixture recipient's key with the
// production primitive (the same call the self-service and admin
// rotation endpoints make), so v1 becomes retained under the default
// grace window and v2 becomes current.
func (fx *decryptFx) rotateRecipient() {
	fx.t.Helper()
	res, err := userkeys.RotateForUser(context.Background(), fx.pool,
		fx.recipientRef, fx.recipientRef, userkeys.DefaultRetentionDays, nil)
	if err != nil {
		fx.t.Fatalf("RotateForUser: %v", err)
	}
	if res.PreviousVersion != 1 || res.NewVersion != 2 {
		fx.t.Fatalf("rotation: got v%d -> v%d, want v1 -> v2", res.PreviousVersion, res.NewVersion)
	}
}

// sealedLike builds an encrypted Like sealed to the recipient's key
// at recipientVersion, naming that version, as the reference sender
// does (delivery.go sets recipient_key_version from the recipient key
// it sealed to).
func (fx *decryptFx) sealedLike(recipientVersion int32) (envelope []byte, activityID string) {
	fx.t.Helper()
	pub := fetchUserPubByVersion(fx.t, fx.pool, fx.recipientRef, recipientVersion)
	pt := []byte(`{}`) // a Like carries no activity members (§7.5)
	nonce, ct := fx.encryptPayload(pt, pub)
	return fx.buildEnvelope(federation.ActivityLike, nil, &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         fx.senderActor + "#encryption-key",
		SenderKeyVersion:    1,
		RecipientKeyID:      fx.recipientURI + "#encryption-key",
		RecipientKeyVersion: recipientVersion,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ct),
	})
}

// decryptedAttempts reads the attempt_count of the
// federation.inbox.decrypted audit row for one activity.
func (fx *decryptFx) decryptedAttempts(activityID string) int {
	fx.t.Helper()
	var n int
	if err := fx.pool.QueryRow(context.Background(), `
		SELECT (metadata->>'attempt_count')::int FROM audit_events
		WHERE event_type = $1 AND metadata->>'activity_id' = $2`,
		audit.EventFederationInboxDecrypted, activityID,
	).Scan(&n); err != nil {
		fx.t.Fatalf("read decrypted audit for %s: %v", activityID, err)
	}
	return n
}

// RotatedRecipient_RetainedAndCurrentVersions proves exact version
// selection through the dispatcher (#1581). After a local rotation an
// envelope sealed to v1 while it was current (in flight) opens with
// the retained v1, and a new envelope sealed to the current v2 opens
// with v2; each in exactly one attempt.
func TestDispatcher_RotatedRecipient_RetainedAndCurrentVersions(t *testing.T) {
	fx := newDecryptFx(t)
	ctx := context.Background()

	inFlight, inFlightID := fx.sealedLike(1) // sealed before the rotation
	fx.rotateRecipient()
	current, currentID := fx.sealedLike(2)

	for _, tc := range []struct {
		name       string
		envelope   []byte
		activityID string
		want       int32
	}{
		{"in-flight, retained v1", inFlight, inFlightID, 1},
		{"after rotation, current v2", current, currentID, 2},
	} {
		id, row := fx.insertInbox(tc.envelope, "", federation.ActivityLike)
		if got := fx.dispatcher.DispatchRow(ctx, row); got != inbox.OutcomeProcessed {
			t.Fatalf("%s: DispatchRow got %v want OutcomeProcessed", tc.name, got)
		}
		st := fx.readRow(id)
		if st.status != "processed" || !st.wasEncrypted {
			t.Errorf("%s: status %q was_encrypted %v, want processed and true", tc.name, st.status, st.wasEncrypted)
		}
		if st.decryptedWithKeyVersion == nil || *st.decryptedWithKeyVersion != tc.want {
			t.Errorf("%s: decrypted_with_key_version got %v want %d", tc.name, st.decryptedWithKeyVersion, tc.want)
		}
		if n := fx.decryptedAttempts(tc.activityID); n != 1 {
			t.Errorf("%s: audit attempt_count got %d want 1", tc.name, n)
		}
	}
}

// RotatedRecipient_ExpiredRetainedVersion proves the existing grace
// window is honoured at read time: once the retained v1's
// retained_until has passed (as the configured window ending would
// leave it, before the sweeper runs), an in-flight envelope sealed to
// v1 is rejected as decrypt_failed with the internal reason
// recipient_key_version_unavailable, without trying the current v2,
// and a later envelope to v2 still applies normally.
func TestDispatcher_RotatedRecipient_ExpiredRetainedVersion(t *testing.T) {
	fx := newDecryptFx(t)
	ctx := context.Background()

	inFlight, inFlightID := fx.sealedLike(1)
	fx.rotateRecipient()
	if _, err := fx.pool.Exec(ctx,
		`UPDATE federation_user_keys SET retained_until = NOW() - INTERVAL '1 minute'
		   WHERE user_ref = $1 AND version = 1 AND is_current = FALSE`,
		fx.recipientRef,
	); err != nil {
		t.Fatalf("end v1 grace window: %v", err)
	}

	id, row := fx.insertInbox(inFlight, "", federation.ActivityLike)
	if got := fx.dispatcher.DispatchRow(ctx, row); got != inbox.OutcomeRejected {
		t.Fatalf("expired in-flight: DispatchRow got %v want OutcomeRejected", got)
	}
	st := fx.readRow(id)
	if st.status != "rejected" || st.rejectReason == nil || *st.rejectReason != string(federation.InboxStatusDecryptFailed) {
		t.Errorf("expired in-flight: status %q reject_reason %v, want rejected/%s", st.status, st.rejectReason, federation.InboxStatusDecryptFailed)
	}
	if st.decryptedWithKeyVersion != nil {
		t.Errorf("expired in-flight: decrypted_with_key_version got %v want nil", st.decryptedWithKeyVersion)
	}
	var reason string
	var attempted int
	if err := fx.pool.QueryRow(ctx, `
		SELECT metadata->>'reason', (metadata->>'recipient_key_version_attempted')::int
		FROM audit_events
		WHERE event_type = $1 AND metadata->>'activity_id' = $2`,
		audit.EventFederationInboxDecryptFailed, inFlightID,
	).Scan(&reason, &attempted); err != nil {
		t.Fatalf("read decrypt_failed audit: %v", err)
	}
	if reason != "recipient_key_version_unavailable" || attempted != 1 {
		t.Errorf("audit: reason %q attempted v%d, want recipient_key_version_unavailable v1", reason, attempted)
	}
	if n := fx.auditCount(audit.EventFederationInboxDecrypted, "activity_id", inFlightID); n != 0 {
		t.Errorf("expired in-flight: federation.inbox.decrypted rows got %d want 0", n)
	}

	// Later deliveries to the current key are unaffected.
	next, nextID := fx.sealedLike(2)
	id2, row2 := fx.insertInbox(next, "", federation.ActivityLike)
	if got := fx.dispatcher.DispatchRow(ctx, row2); got != inbox.OutcomeProcessed {
		t.Fatalf("current after expiry: DispatchRow got %v want OutcomeProcessed", got)
	}
	st2 := fx.readRow(id2)
	if st2.status != "processed" || st2.decryptedWithKeyVersion == nil || *st2.decryptedWithKeyVersion != 2 {
		t.Errorf("current after expiry: status %q version %v, want processed v2", st2.status, st2.decryptedWithKeyVersion)
	}
	if n := fx.decryptedAttempts(nextID); n != 1 {
		t.Errorf("current after expiry: audit attempt_count got %d want 1", n)
	}
}

// rotateSender gives the synthetic sender a newly generated key at the
// next version and makes it what the sender-key hook returns, as the
// remote-actor cache does once a newer sender key has been stored.
// Envelopes sealed before the call keep the older key and version.
func (fx *decryptFx) rotateSender() {
	fx.t.Helper()
	fx.senderPub, fx.senderPriv = mintSenderKeypair(fx.t)
	fx.senderVersion++
}

// sealedFromSender builds an encrypted Like sealed with the sender's
// current key to the recipient's current v1 key, declaring the sender
// version it was sealed at, as delivery.go does.
func (fx *decryptFx) sealedFromSender() (envelope []byte, activityID string) {
	fx.t.Helper()
	pub := fetchUserPubByVersion(fx.t, fx.pool, fx.recipientRef, 1)
	nonce, ct := fx.encryptPayload([]byte(`{}`), pub)
	return fx.buildEnvelope(federation.ActivityLike, nil, &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         fx.senderActor + "#encryption-key",
		SenderKeyVersion:    fx.senderVersion,
		RecipientKeyID:      fx.recipientURI + "#encryption-key",
		RecipientKeyVersion: 1,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ct),
	})
}

// decryptFailure is what one rejected encrypted delivery left behind:
// the row's public status and stored error text, and its
// federation.inbox.decrypt_failed audit row.
type decryptFailure struct {
	status, rejectReason, lastError string
	decryptedWithKeyVersion         *int32
	auditReason                     string
	auditSenderVersion              int32
	auditRecipientAttempted         int32
	decryptedAudits                 int
}

func (fx *decryptFx) readDecryptFailure(id uuid.UUID, activityID string) decryptFailure {
	fx.t.Helper()
	ctx := context.Background()
	var f decryptFailure
	var reject *string
	if err := fx.pool.QueryRow(ctx,
		`SELECT status, reject_reason, last_error, decrypted_with_key_version
		   FROM federation_inbox WHERE id = $1`, id,
	).Scan(&f.status, &reject, &f.lastError, &f.decryptedWithKeyVersion); err != nil {
		fx.t.Fatalf("read rejected row: %v", err)
	}
	if reject != nil {
		f.rejectReason = *reject
	}
	if err := fx.pool.QueryRow(ctx, `
		SELECT metadata->>'reason', (metadata->>'sender_key_version')::int,
		       (metadata->>'recipient_key_version_attempted')::int
		  FROM audit_events
		 WHERE event_type = $1 AND metadata->>'activity_id' = $2`,
		audit.EventFederationInboxDecryptFailed, activityID,
	).Scan(&f.auditReason, &f.auditSenderVersion, &f.auditRecipientAttempted); err != nil {
		fx.t.Fatalf("read decrypt_failed audit for %s: %v", activityID, err)
	}
	f.decryptedAudits = fx.auditCount(audit.EventFederationInboxDecrypted, "activity_id", activityID)
	return f
}

// SenderKeyVersion_OnlyTheCachedVersionOpens proves the cached sender
// key is used only for the exact sender version it is cached at
// (#1581). An envelope sealed with the sender's v1 key is in flight
// when the sender rotates and its v2 key is cached. A new envelope
// declaring v2 opens with the cached key; the in-flight envelope
// declaring v1 is rejected with the public decrypt_failed status and
// the internal reason sender_key_version_unavailable, without trying
// the cached v2 key and without any key or lookup detail in the row.
// An envelope declaring a sender version newer than the cached one is
// rejected the same way: nothing is fetched or retried here.
func TestDispatcher_SenderKeyVersion_OnlyTheCachedVersionOpens(t *testing.T) {
	fx := newDecryptFx(t)
	ctx := context.Background()

	inFlight, inFlightID := fx.sealedFromSender() // sender v1, sealed before the rotation
	fx.rotateSender()                             // v2 is now the cached sender key
	current, currentID := fx.sealedFromSender()

	id, row := fx.insertInbox(current, "", federation.ActivityLike)
	if got := fx.dispatcher.DispatchRow(ctx, row); got != inbox.OutcomeProcessed {
		t.Fatalf("matching v2: DispatchRow got %v want OutcomeProcessed", got)
	}
	if st := fx.readRow(id); st.status != "processed" || !st.wasEncrypted || st.decryptedWithKeyVersion == nil || *st.decryptedWithKeyVersion != 1 {
		t.Errorf("matching v2: status %q was_encrypted %v recipient version %v, want processed, true, 1", st.status, st.wasEncrypted, st.decryptedWithKeyVersion)
	}
	if n := fx.decryptedAttempts(currentID); n != 1 {
		t.Errorf("matching v2: audit attempt_count got %d want 1", n)
	}

	// The sender then rotates to v3 and seals with it, but this
	// receiver has not learned v3: its cache still holds the v2 pair.
	cachedPub, cachedPriv := fx.senderPub, fx.senderPriv
	fx.rotateSender()
	newer, newerID := fx.sealedFromSender()
	fx.senderPub, fx.senderPriv, fx.senderVersion = cachedPub, cachedPriv, 2

	for _, tc := range []struct {
		name       string
		envelope   []byte
		activityID string
		declared   int32
	}{
		{"in-flight older v1", inFlight, inFlightID, 1},
		{"not yet cached newer v3", newer, newerID, 3},
	} {
		id, row := fx.insertInbox(tc.envelope, "", federation.ActivityLike)
		if got := fx.dispatcher.DispatchRow(ctx, row); got != inbox.OutcomeRejected {
			t.Fatalf("%s: DispatchRow got %v want OutcomeRejected", tc.name, got)
		}
		f := fx.readDecryptFailure(id, tc.activityID)
		if f.status != "rejected" || f.rejectReason != string(federation.InboxStatusDecryptFailed) {
			t.Errorf("%s: status %q reject_reason %q, want rejected/%s", tc.name, f.status, f.rejectReason, federation.InboxStatusDecryptFailed)
		}
		if f.lastError != "sender key version unavailable" {
			t.Errorf("%s: last_error %q, want the fixed text", tc.name, f.lastError)
		}
		if f.decryptedWithKeyVersion != nil {
			t.Errorf("%s: decrypted_with_key_version got %v want nil", tc.name, f.decryptedWithKeyVersion)
		}
		if f.auditReason != "sender_key_version_unavailable" || f.auditSenderVersion != tc.declared || f.auditRecipientAttempted != 0 {
			t.Errorf("%s: audit reason %q sender v%d recipient attempted v%d, want sender_key_version_unavailable v%d v0",
				tc.name, f.auditReason, f.auditSenderVersion, f.auditRecipientAttempted, tc.declared)
		}
		if f.decryptedAudits != 0 {
			t.Errorf("%s: federation.inbox.decrypted rows got %d want 0", tc.name, f.decryptedAudits)
		}
	}
}

// countSenderLookups wraps the fixture's sender-key hook with a call
// counter.
func (fx *decryptFx) countSenderLookups() *int {
	n := new(int)
	fx.dispatcher.SetSenderEncKey(func(_ context.Context, actorURI string) ([]byte, int32, error) {
		*n++
		if actorURI != fx.senderActor {
			return nil, 0, errors.New("synthetic: unknown sender")
		}
		return fx.senderPub, fx.senderVersion, nil
	})
	return n
}

// withoutEnvelopeMember removes member (inside object, when object is
// not "") from an envelope's JSON, as a sender that never wrote it.
func withoutEnvelopeMember(t *testing.T, envelope []byte, object, member string) []byte {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(envelope, &top); err != nil {
		t.Fatal(err)
	}
	if object == "" {
		delete(top, member)
	} else {
		var inner map[string]json.RawMessage
		if err := json.Unmarshal(top[object], &inner); err != nil {
			t.Fatal(err)
		}
		delete(inner, member)
		b, err := json.Marshal(inner)
		if err != nil {
			t.Fatal(err)
		}
		top[object] = b
	}
	out, err := json.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// sealedWithSenderKeyID builds an encrypted Like sealed with the
// sender's current key to the recipient's v1 key, carrying plaintext,
// whose block names senderKeyID. With drop the member is left out of
// the stored JSON entirely. It returns the nonce and ciphertext too.
func (fx *decryptFx) sealedWithSenderKeyID(senderKeyID string, drop bool, plaintext string) (envelope []byte, activityID string, nonce, ciphertext []byte) {
	fx.t.Helper()
	pub := fetchUserPubByVersion(fx.t, fx.pool, fx.recipientRef, 1)
	nonce, ciphertext = fx.encryptPayload([]byte(plaintext), pub)
	envelope, activityID = fx.buildEnvelope(federation.ActivityLike, nil, &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         senderKeyID,
		SenderKeyVersion:    fx.senderVersion,
		RecipientKeyID:      fx.recipientURI + "#encryption-key",
		RecipientKeyVersion: 1,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ciphertext),
	})
	if drop {
		envelope = withoutEnvelopeMember(fx.t, envelope, "encryption", "sender_key_id")
	}
	return envelope, activityID, nonce, ciphertext
}

// SenderKeyID_CanonicalOpensRowWithoutVerifiedPair proves the canonical
// sender key id (the envelope actor followed by "#encryption-key", as
// the reference sender writes it) passes the O5a check unchanged on a
// row stored without a verified key pair, the legacy shape: the sender
// key is looked up once and the row is processed encrypted, exactly as
// before the check existed.
func TestDispatcher_SenderKeyID_CanonicalOpensRowWithoutVerifiedPair(t *testing.T) {
	fx := newDecryptFx(t)
	ctx := context.Background()
	lookups := fx.countSenderLookups()

	envelope, activityID := fx.sealedFromSender()
	id, row := fx.insertInbox(envelope, "", federation.ActivityLike)
	if row.VerifiedKeyLifetime != nil || row.VerifiedSigningKey != nil {
		t.Fatalf("setup: the row has a verified pair (%v, %d bytes); want the legacy shape", row.VerifiedKeyLifetime, len(row.VerifiedSigningKey))
	}
	if got := fx.dispatcher.DispatchRow(ctx, row); got != inbox.OutcomeProcessed {
		t.Fatalf("DispatchRow got %v want OutcomeProcessed", got)
	}
	if st := fx.readRow(id); st.status != "processed" || !st.wasEncrypted || st.decryptedWithKeyVersion == nil || *st.decryptedWithKeyVersion != 1 {
		t.Errorf("status %q was_encrypted %v recipient version %v, want processed, true, 1", st.status, st.wasEncrypted, st.decryptedWithKeyVersion)
	}
	if *lookups != 1 {
		t.Errorf("sender key lookups %d, want 1", *lookups)
	}
	if n := fx.decryptedAttempts(activityID); n != 1 {
		t.Errorf("decrypted audit attempt_count %d, want 1", n)
	}
	if n := fx.auditCount(audit.EventFederationInboxDecryptFailed, "activity_id", activityID); n != 0 {
		t.Errorf("decrypt_failed audits %d, want 0", n)
	}
}

// SenderKeyID_MismatchRejectedBeforeKeyLookup proves O5a's refusal
// (ADR 0105, #1581): a sender_key_id that is missing, empty or anything
// but the envelope actor followed by "#encryption-key", compared
// literally, is rejected as decrypt_failed with the internal reason
// sender_key_id_mismatch, before any sender key lookup or decryption.
// The row text and the audit are fixed (recipient version attempted 0),
// no decrypted audit is written, and no diagnostic carries the
// submitted id, the sender key, the nonce, the ciphertext or the
// plaintext. The stored envelope keeps what the sender sent.
func TestDispatcher_SenderKeyID_MismatchRejectedBeforeKeyLookup(t *testing.T) {
	ctx := context.Background()
	actorPath := func(fx *decryptFx) string { return fx.senderActor[len("https://studio-b.example"):] }

	for _, tc := range []struct {
		name string
		id   func(fx *decryptFx) string
		drop bool
	}{
		{"missing", func(*decryptFx) string { return "" }, true},
		{"empty", func(*decryptFx) string { return "" }, false},
		{"main-key fragment", func(fx *decryptFx) string { return fx.senderActor + "#main-key" }, false},
		{"no fragment", func(fx *decryptFx) string { return fx.senderActor }, false},
		{"another actor of the peer", func(*decryptFx) string { return "https://studio-b.example/users/carol#encryption-key" }, false},
		{"the same path on another origin", func(fx *decryptFx) string { return "https://studio-c.example" + actorPath(fx) + "#encryption-key" }, false},
		{"upper-case host", func(fx *decryptFx) string { return "https://STUDIO-B.example" + actorPath(fx) + "#encryption-key" }, false},
		{"trailing slash", func(fx *decryptFx) string { return fx.senderActor + "/#encryption-key" }, false},
		{"the recipient's id", func(fx *decryptFx) string { return fx.recipientURI + "#encryption-key" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each case gets its own fixture so the fixture helpers
			// fail this subtest, not the parent, and every case runs.
			fx := newDecryptFx(t)
			lookups := fx.countSenderLookups()
			submitted := tc.id(fx)
			before := *lookups
			marker := "plain-" + randHex4() + randHex4()
			envelope, activityID, nonce, ct := fx.sealedWithSenderKeyID(submitted, tc.drop, `{"aa:probe":"`+marker+`"}`)
			id, row := fx.insertInbox(envelope, "", federation.ActivityLike)
			if got := fx.dispatcher.DispatchRow(ctx, row); got != inbox.OutcomeRejected {
				t.Fatalf("DispatchRow got %v want OutcomeRejected", got)
			}
			if n := *lookups - before; n != 0 {
				t.Errorf("sender key lookups %d, want 0", n)
			}
			f := fx.readDecryptFailure(id, activityID)
			if f.status != "rejected" || f.rejectReason != string(federation.InboxStatusDecryptFailed) {
				t.Errorf("status %q reject_reason %q, want rejected/%s", f.status, f.rejectReason, federation.InboxStatusDecryptFailed)
			}
			if f.lastError != "sender key id mismatch" {
				t.Errorf("last_error %q, want the fixed text", f.lastError)
			}
			if f.decryptedWithKeyVersion != nil || f.decryptedAudits != 0 {
				t.Errorf("decrypted_with_key_version %v, decrypted audits %d; want nil, 0", f.decryptedWithKeyVersion, f.decryptedAudits)
			}
			if f.auditReason != "sender_key_id_mismatch" || f.auditSenderVersion != fx.senderVersion || f.auditRecipientAttempted != 0 {
				t.Errorf("audit reason %q sender v%d recipient attempted v%d, want sender_key_id_mismatch v%d v0",
					f.auditReason, f.auditSenderVersion, f.auditRecipientAttempted, fx.senderVersion)
			}
			var meta, stored string
			if err := fx.pool.QueryRow(ctx, `SELECT metadata::text FROM audit_events WHERE event_type = $1 AND metadata->>'activity_id' = $2`,
				audit.EventFederationInboxDecryptFailed, activityID).Scan(&meta); err != nil {
				t.Fatal(err)
			}
			var logLines []string
			for _, l := range strings.Split(fx.logs.String(), "\n") {
				if strings.Contains(l, activityID) {
					logLines = append(logLines, l)
				}
			}
			if len(logLines) == 0 {
				t.Fatal("no dispatcher log line for the rejection")
			}
			diagnostics := f.lastError + "\n" + meta + "\n" + strings.Join(logLines, "\n")
			leaks := []string{marker, base64.StdEncoding.EncodeToString(nonce), base64.StdEncoding.EncodeToString(ct),
				base64.StdEncoding.EncodeToString(fx.senderPub), hex.EncodeToString(fx.senderPub), "#encryption-key", "#main-key", "studio-c.example", "STUDIO-B"}
			if submitted != "" {
				leaks = append(leaks, submitted)
			}
			for _, leak := range leaks {
				if strings.Contains(diagnostics, leak) {
					t.Errorf("diagnostics carry %q: %s", leak, diagnostics)
				}
			}
			// The stored envelope is left as the sender sent it.
			if err := fx.pool.QueryRow(ctx, `SELECT COALESCE(envelope_json->'encryption'->>'sender_key_id', '<absent>') FROM federation_inbox WHERE id = $1`, id).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			want := submitted
			if tc.drop {
				want = "<absent>"
			}
			if stored != want {
				t.Errorf("stored sender_key_id %q, want %q (unchanged)", stored, want)
			}
		})
	}
}

// SenderKeyID_RecipientResolutionKeepsPrecedence proves the O5a check
// runs after recipient resolution: an envelope with no recipient and a
// mismatched sender key id keeps the earlier reason,
// recipient_unresolvable, and no sender key is looked up.
func TestDispatcher_SenderKeyID_RecipientResolutionKeepsPrecedence(t *testing.T) {
	fx := newDecryptFx(t)
	ctx := context.Background()
	lookups := fx.countSenderLookups()

	envelope, activityID, _, _ := fx.sealedWithSenderKeyID("https://studio-b.example/users/carol#encryption-key", false, `{}`)
	envelope = withoutEnvelopeMember(t, envelope, "", "to")
	id, row := fx.insertInbox(envelope, "", federation.ActivityLike)
	if got := fx.dispatcher.DispatchRow(ctx, row); got != inbox.OutcomeRejected {
		t.Fatalf("DispatchRow got %v want OutcomeRejected", got)
	}
	f := fx.readDecryptFailure(id, activityID)
	if f.auditReason != "recipient_unresolvable" || f.lastError != "envelope.to is empty" {
		t.Errorf("audit reason %q last_error %q, want recipient_unresolvable / envelope.to is empty", f.auditReason, f.lastError)
	}
	if *lookups != 0 {
		t.Errorf("sender key lookups %d, want 0", *lookups)
	}
}

// SenderKeyLookupMiss_StaysSenderKeyMissing proves a sender key lookup
// that finds nothing keeps its own reason, sender_key_missing, and is
// not reported as a version mismatch.
func TestDispatcher_SenderKeyLookupMiss_StaysSenderKeyMissing(t *testing.T) {
	fx := newDecryptFx(t)
	ctx := context.Background()
	fx.dispatcher.SetSenderEncKey(func(context.Context, string) ([]byte, int32, error) {
		return nil, 0, errors.New("synthetic: no cached key")
	})

	envelope, activityID := fx.sealedFromSender()
	id, row := fx.insertInbox(envelope, "", federation.ActivityLike)
	if got := fx.dispatcher.DispatchRow(ctx, row); got != inbox.OutcomeRejected {
		t.Fatalf("DispatchRow got %v want OutcomeRejected", got)
	}
	f := fx.readDecryptFailure(id, activityID)
	if f.status != "rejected" || f.rejectReason != string(federation.InboxStatusDecryptFailed) {
		t.Errorf("status %q reject_reason %q, want rejected/%s", f.status, f.rejectReason, federation.InboxStatusDecryptFailed)
	}
	if f.auditReason != "sender_key_missing" || f.auditSenderVersion != 1 {
		t.Errorf("audit reason %q sender v%d, want sender_key_missing v1", f.auditReason, f.auditSenderVersion)
	}
}

// PlaintextEnvelope_StillWorks proves the 1.22.D legacy path is
// unaffected: env.Encryption is nil → stage 4 is skipped →
// was_encrypted=false → no decrypted audit event.
func TestDispatcher_PlaintextEnvelope_StillWorks_NoEncryptionMetadata(t *testing.T) {
	fx := newDecryptFx(t)

	envelope, _ := fx.buildEnvelope(federation.ActivityLike,
		map[string]any{}, nil)
	id, row := fx.insertInbox(envelope, "", federation.ActivityLike)

	beforeOK := fx.auditCount(audit.EventFederationInboxDecrypted, "peer_id", fx.peerID.String())
	fx.dispatcher.DispatchRow(context.Background(), row)
	afterOK := fx.auditCount(audit.EventFederationInboxDecrypted, "peer_id", fx.peerID.String())

	st := fx.readRow(id)
	if st.status != "processed" {
		t.Errorf("status: got %q want processed", st.status)
	}
	if st.wasEncrypted {
		t.Error("was_encrypted: got true want false (plaintext envelope)")
	}
	if st.decryptedWithKeyVersion != nil {
		t.Errorf("decrypted_with_key_version: got %v want nil", st.decryptedWithKeyVersion)
	}
	if afterOK != beforeOK {
		t.Errorf("federation.inbox.decrypted should not fire for plaintext; before=%d after=%d",
			beforeOK, afterOK)
	}
}

// CorruptCiphertext_RejectsWithDecryptFailed proves the
// rejection path: a tampered ciphertext rejects with
// reject_reason=decrypt_failed + the audit row carries reason
// "no_key_worked".
func TestDispatcher_CorruptCiphertext_RejectsWithDecryptFailed(t *testing.T) {
	fx := newDecryptFx(t)

	recipientPub := fetchUserCurrentPub(t, fx.pool, fx.recipientRef)
	pt := []byte(`{"content":"will be tampered"}`)
	nonce, ct := fx.encryptPayload(pt, recipientPub)
	// Flip one byte in the ciphertext — nacl/box auth tag fails.
	ct[0] ^= 0xff
	enc := &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         fx.senderActor + "#encryption-key",
		SenderKeyVersion:    1,
		RecipientKeyVersion: 1,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ct),
	}
	envelope, _ := fx.buildEnvelope(federation.ActivityLike, nil, enc)
	id, row := fx.insertInbox(envelope, "", federation.ActivityLike)

	beforeBad := fx.auditCount(audit.EventFederationInboxDecryptFailed, "peer_id", fx.peerID.String())
	outcome := fx.dispatcher.DispatchRow(context.Background(), row)
	afterBad := fx.auditCount(audit.EventFederationInboxDecryptFailed, "peer_id", fx.peerID.String())
	if outcome != inbox.OutcomeRejected {
		t.Errorf("DispatchRow: got %v want OutcomeRejected", outcome)
	}

	st := fx.readRow(id)
	if st.status != "rejected" {
		t.Errorf("status: got %q want rejected", st.status)
	}
	if st.rejectReason == nil || *st.rejectReason != string(federation.InboxStatusDecryptFailed) {
		got := "<nil>"
		if st.rejectReason != nil {
			got = *st.rejectReason
		}
		t.Errorf("reject_reason: got %q want %q", got, federation.InboxStatusDecryptFailed)
	}
	if afterBad != beforeBad+1 {
		t.Errorf("federation.inbox.decrypt_failed count: before=%d after=%d want +1", beforeBad, afterBad)
	}

	// reason metadata should be "no_key_worked" (the
	// ErrEncryptionDecryptFailed branch).
	var reason string
	if err := fx.pool.QueryRow(context.Background(), `
		SELECT metadata->>'reason'
		FROM audit_events
		WHERE event_type = $1 AND metadata->>'peer_id' = $2
		ORDER BY occurred_at DESC LIMIT 1`,
		audit.EventFederationInboxDecryptFailed, fx.peerID.String(),
	).Scan(&reason); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if reason != "no_key_worked" {
		t.Errorf("audit reason: got %q want no_key_worked", reason)
	}
}

// MissingSenderKeyHook_RejectsWithSenderKeyMissing proves the
// defence-in-depth boot-config check: a dispatcher missing the
// senderEncKey hook rejects encrypted envelopes immediately,
// without consulting the receiver-key set.
func TestDispatcher_MissingSenderKeyHook_RejectsWithSenderKeyMissing(t *testing.T) {
	fx := newDecryptFx(t)
	// Unwire the sender-key hook AFTER fixture construction so
	// the rest of the wiring matches production.
	fx.dispatcher.SetSenderEncKey(nil)

	recipientPub := fetchUserCurrentPub(t, fx.pool, fx.recipientRef)
	pt := []byte(`{"content":"no sender key for you"}`)
	nonce, ct := fx.encryptPayload(pt, recipientPub)
	enc := &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         fx.senderActor + "#encryption-key",
		SenderKeyVersion:    1,
		RecipientKeyVersion: 1,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ct),
	}
	envelope, _ := fx.buildEnvelope(federation.ActivityLike, nil, enc)
	id, row := fx.insertInbox(envelope, "", federation.ActivityLike)

	fx.dispatcher.DispatchRow(context.Background(), row)

	st := fx.readRow(id)
	if st.status != "rejected" {
		t.Errorf("status: got %q want rejected", st.status)
	}
	if st.rejectReason == nil || *st.rejectReason != string(federation.InboxStatusDecryptFailed) {
		got := "<nil>"
		if st.rejectReason != nil {
			got = *st.rejectReason
		}
		t.Errorf("reject_reason: got %q want %q", got, federation.InboxStatusDecryptFailed)
	}

	var reason string
	_ = fx.pool.QueryRow(context.Background(), `
		SELECT metadata->>'reason' FROM audit_events
		WHERE event_type = $1 AND metadata->>'peer_id' = $2
		ORDER BY occurred_at DESC LIMIT 1`,
		audit.EventFederationInboxDecryptFailed, fx.peerID.String(),
	).Scan(&reason)
	if reason != "sender_key_missing" {
		t.Errorf("audit reason: got %q want sender_key_missing", reason)
	}
}

// MissingRecipientResolver_RejectsWithRecipientUnresolvable
// proves the symmetric defence-in-depth path: dispatcher without
// the user-ref resolver rejects with the matching audit reason.
func TestDispatcher_MissingRecipientResolver_RejectsWithRecipientUnresolvable(t *testing.T) {
	fx := newDecryptFx(t)
	fx.dispatcher.SetRecipientUserRef(nil)

	recipientPub := fetchUserCurrentPub(t, fx.pool, fx.recipientRef)
	pt := []byte(`{"content":"no recipient resolver"}`)
	nonce, ct := fx.encryptPayload(pt, recipientPub)
	enc := &federation.EncryptionBlock{
		Algorithm:           federation.EncryptionAlgNaClBoxV1,
		SenderKeyID:         fx.senderActor + "#encryption-key",
		SenderKeyVersion:    1,
		RecipientKeyVersion: 1,
		Nonce:               federation.Base64Bytes(nonce),
		Ciphertext:          federation.Base64Bytes(ct),
	}
	envelope, _ := fx.buildEnvelope(federation.ActivityLike, nil, enc)
	id, row := fx.insertInbox(envelope, "", federation.ActivityLike)

	fx.dispatcher.DispatchRow(context.Background(), row)

	st := fx.readRow(id)
	if st.status != "rejected" {
		t.Errorf("status: got %q want rejected", st.status)
	}

	var reason string
	_ = fx.pool.QueryRow(context.Background(), `
		SELECT metadata->>'reason' FROM audit_events
		WHERE event_type = $1 AND metadata->>'peer_id' = $2
		ORDER BY occurred_at DESC LIMIT 1`,
		audit.EventFederationInboxDecryptFailed, fx.peerID.String(),
	).Scan(&reason)
	if reason != "recipient_unresolvable" {
		t.Errorf("audit reason: got %q want recipient_unresolvable", reason)
	}
}

// --- small DB helpers -----------------------------------------------------

func fetchUserCurrentPub(t *testing.T, pool *pgxpool.Pool, userRef int64) []byte {
	t.Helper()
	var pub []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT public_key FROM federation_user_keys WHERE user_ref = $1 AND is_current = TRUE LIMIT 1`,
		userRef,
	).Scan(&pub); err != nil {
		t.Fatalf("fetch current pub: %v", err)
	}
	return pub
}

func fetchUserPubByVersion(t *testing.T, pool *pgxpool.Pool, userRef int64, version int32) []byte {
	t.Helper()
	var pub []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT public_key FROM federation_user_keys WHERE user_ref = $1 AND version = $2`,
		userRef, version,
	).Scan(&pub); err != nil {
		t.Fatalf("fetch v%d pub: %v", version, err)
	}
	return pub
}
