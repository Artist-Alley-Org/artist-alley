// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/remote"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/userkeys"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/users"
)

// actorDocumentHandler serves the actor document (#1526; spec §5.2,
// §8.3) at ROOT GET /users/{username}, the actor URI every envelope
// names. Receivers fetch it once to pin the actor's Ed25519 key.
//
// Only paired peers get it. A request without a Signature header is
// handed to the web app's fallback (the SPA in production, a plain
// 404 in dev), so a browser at /users/<name> sees exactly what it saw
// before and an anonymous client learns nothing about which users or
// keys exist. A request with a Signature header must carry a valid
// instance HTTP signature of an enabled, connected peer
// (inbox.AuthenticatePeerRequest); otherwise 401. An invalid or
// reserved username, an unknown user or a user without a key is 404.
//
// Not under /api/v1 and not in the OpenAPI document, like
// /federation/inbox: it is a federation endpoint authenticated by
// HTTP signature, not a session API.
//
// Since #1581 the document may also carry the optional
// aa:encryptionPublicKeys member: the actor's public X25519 keys
// (ADR 0049 Decision 2). It is added only after every check above, and
// never changes the signing members or this endpoint's errors.
type actorDocumentHandler struct {
	pool    *pgxpool.Pool
	lookup  inbox.PeerLookup
	baseURL func(ctx context.Context) string
	clock   func() time.Time
	logger  *slog.Logger
	// fallback returns the handler for a request this endpoint does
	// not answer. Resolved per request so it is whatever the router's
	// not-found handler is once every route is mounted.
	fallback func() http.Handler
	// listEncryptionKeys reads the optional aa:encryptionPublicKeys
	// rows. Nil (production) uses userkeys ListActorProfileEncryptionKeys
	// on pool; tests set it to observe the bounded context and to make
	// the optional lookup fail.
	listEncryptionKeys func(ctx context.Context, arg userkeys.ListActorProfileEncryptionKeysParams) ([]userkeys.ListActorProfileEncryptionKeysRow, error)
}

// actorDocumentMaxRequestBody caps the (expected empty) GET body the
// HTTP signature digest is computed over.
const actorDocumentMaxRequestBody = 4 << 10

func (h *actorDocumentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Signature") == "" {
		if h.fallback != nil {
			h.fallback().ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, actorDocumentMaxRequestBody+1))
		if err != nil || len(b) > actorDocumentMaxRequestBody {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		body = b
	}
	now := time.Now
	if h.clock != nil {
		now = h.clock
	}
	if _, err := inbox.AuthenticatePeerRequest(ctx, r, body, h.lookup, now()); err != nil {
		if errors.Is(err, inbox.ErrPeerUnauthenticated) {
			http.Error(w, "not signed by a paired peer", http.StatusUnauthorized)
			return
		}
		if h.logger != nil {
			h.logger.LogAttrs(ctx, slog.LevelError, "federation.actor_document.peer_lookup.error",
				slog.String("err", err.Error()))
		}
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	username := chi.URLParam(r, "username")
	if !inbox.ValidActorSegment(username) {
		http.NotFound(w, r)
		return
	}
	row, err := users.New(h.pool).GetActorSigningKeyByUsername(ctx, &username)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.SigningPublicKeyPem == nil) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		if h.logger != nil {
			h.logger.LogAttrs(ctx, slog.LevelError, "federation.actor_document.lookup.error",
				slog.String("err", err.Error()))
		}
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	base := ""
	if h.baseURL != nil {
		base = strings.TrimRight(h.baseURL(ctx), "/")
	}
	if base == "" {
		http.Error(w, "instance base URL not configured", http.StatusServiceUnavailable)
		return
	}
	// The actor URI is derived from the CURRENT base URL, the same way
	// activities/emit derives it for every envelope; the stored
	// "user".actor_uri is informational and not used.
	actorURI := base + "/users/" + username
	doc := actorDocumentResponse{ActorDocument: remote.ActorDocument{
		ID:                actorURI,
		Type:              "Person",
		PreferredUsername: username,
		PublicKey: remote.ActorDocumentPubKey{
			ID:           actorURI + "#main-key",
			Owner:        actorURI,
			PublicKeyPEM: *row.SigningPublicKeyPem,
		},
	}}
	doc.EncryptionPublicKeys = h.encryptionPublicKeys(ctx, row.Ref)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(doc)
}

// actorDocumentEncryptionKeysMember is the optional actor-document
// member that publishes the actor's public X25519 encryption keys
// (#1581, ADR 0049 Decision 2; spec §8.3). It is the plural of the
// envelope member federation.PropEncryptionPublicKey, and each entry
// has exactly that member's shape.
const actorDocumentEncryptionKeysMember = "aa:encryptionPublicKeys"

// actorDocumentMaxEncryptionKeys is the most entries the member
// carries: the current key plus at most 31 retained versions. It is the
// SQL LIMIT of userkeys ListActorProfileEncryptionKeys (max_entries),
// the only place the bound is applied.
const actorDocumentMaxEncryptionKeys = 32

// actorDocumentEncryptionKeysTimeout bounds the optional encryption-key
// lookup. It runs in its own child context of the request, so an
// earlier request deadline still applies; when it is exceeded the
// signing-only document is served at once. The signing-key lookup has
// no such limit.
const actorDocumentEncryptionKeysTimeout = 250 * time.Millisecond

// actorDocumentResponse is what this producer serves: the actor
// document every consumer reads (remote.ActorDocument, unchanged,
// embedded so its members stay at the top level) plus the optional
// aa:encryptionPublicKeys member. The member lives only here, not in
// remote.ActorDocument, so a consumer decoding a peer's document never
// depends on it: a missing or malformed list can never affect
// signing-key discovery.
type actorDocumentResponse struct {
	remote.ActorDocument
	EncryptionPublicKeys []actorDocumentEncryptionKey `json:"aa:encryptionPublicKeys,omitempty"`
}

// actorDocumentEncryptionKey is one aa:encryptionPublicKeys entry:
// exactly the federation.PropEncryptionPublicKey object.
type actorDocumentEncryptionKey struct {
	Type            string `json:"type"`
	PublicKeyBase64 string `json:"publicKeyBase64"`
	Version         int32  `json:"version"`
}

// encryptionPublicKeys returns the aa:encryptionPublicKeys entries for
// the local user userRef: the current key first, then retained keys
// still inside their stored window, newest first, at most
// actorDocumentMaxEncryptionKeys (bounded by the query). Only the first
// entry may be used to seal new messages; later entries identify
// versions this actor used before. It returns nil, so the member is
// left out, when the user has no eligible current key of the supported
// algorithm, or when the lookup fails or takes longer than
// actorDocumentEncryptionKeysTimeout; then the signing-only document is
// served, exactly as before. A failure is logged with a fixed message
// and no key or query detail.
func (h *actorDocumentHandler) encryptionPublicKeys(ctx context.Context, userRef int64) []actorDocumentEncryptionKey {
	list := h.listEncryptionKeys
	if list == nil {
		list = userkeys.New(h.pool).ListActorProfileEncryptionKeys
	}
	lctx, cancel := context.WithTimeout(ctx, actorDocumentEncryptionKeysTimeout)
	defer cancel()
	rows, err := list(lctx, userkeys.ListActorProfileEncryptionKeysParams{
		UserRef:    userRef,
		Algorithm:  userkeys.Algorithm,
		MaxEntries: actorDocumentMaxEncryptionKeys,
	})
	if err != nil {
		if h.logger != nil {
			h.logger.LogAttrs(ctx, slog.LevelWarn, "federation.actor_document.encryption_keys.unavailable")
		}
		return nil
	}
	// The query orders the actual current key first; never present a
	// retained key as current.
	if len(rows) == 0 || !rows[0].IsCurrent {
		return nil
	}
	out := make([]actorDocumentEncryptionKey, 0, len(rows))
	for i, r := range rows {
		if (i > 0 && r.IsCurrent) || len(r.PublicKey) != federation.NaClBoxKeyLen || r.Version < 1 {
			if i == 0 {
				return nil
			}
			continue
		}
		out = append(out, actorDocumentEncryptionKey{
			Type:            federation.TypeX25519PublicKey,
			PublicKeyBase64: base64.StdEncoding.EncodeToString(r.PublicKey),
			Version:         r.Version,
		})
	}
	return out
}
