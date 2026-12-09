// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// HTTP admin surface for the directory subscriber — Phase
// 1.22.B-c. Five endpoints; all gated on system.admin.

package directory

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/identity"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

const (
	capAdmin = "system.admin"
	// capRead gates the directory READ surfaces (#356). Subscribe,
	// unsubscribe, poll, and publish-listing stay on capAdmin.
	capRead = "federation.read"
)

// AdminHandler is the openapi-strict adapter.
type AdminHandler struct {
	registry *Registry
	client   *Client

	// Publish-side dependencies (1.22.B-c-bis). Wired post-
	// construction via SetPublishDeps; nil-safe so subscribe-only
	// installs (no AA_MASTER_KEY, no instance identity) still get
	// list/subscribe/unsubscribe/poll working.
	identity      *identity.Manager
	instanceURLFn func(ctx context.Context) string

	// suggestedURL is the operator-configured directory the list
	// offers an admin as a one-click subscription (#1520), already
	// normalized. Empty means none. Holding it contacts nothing; only
	// an admin's subscribe request reaches the directory.
	suggestedURL string
}

// NewAdminHandler wires the admin surface.
func NewAdminHandler(r *Registry, c *Client) *AdminHandler {
	return &AdminHandler{registry: r, client: c}
}

// SetPublishDeps wires the identity manager + instance URL
// resolver needed for the publish flow. Boot calls this once.
func (h *AdminHandler) SetPublishDeps(id *identity.Manager, instanceURL func(ctx context.Context) string) {
	h.identity = id
	h.instanceURLFn = instanceURL
}

// SetSuggestedURL sets the directory offered as a suggestion
// (AA_FEDERATION_DIRECTORY_SUGGESTED_URL). An empty value offers none.
// A non-empty value must be an absolute https origin (see
// suggestedDirectoryOrigin); otherwise an error wrapping ErrInvalidURL
// is returned and no suggestion is offered. It makes no request: the
// suggestion is local configuration until an admin subscribes.
func (h *AdminHandler) SetSuggestedURL(raw string) error {
	h.suggestedURL = ""
	if raw == "" {
		return nil
	}
	u, err := suggestedDirectoryOrigin(raw)
	if err != nil {
		return err
	}
	h.suggestedURL = u
	return nil
}

// suggestedDirectoryOrigin checks the operator's suggested directory more
// strictly than a custom subscription URL (#1520). The page presents it
// as the operator's suggestion and submits it with one click, so after
// the subscription rule (normalizeDirectoryURL: https, no path, trailing
// slash removed) it must also parse as an absolute https origin: a
// well-formed host name or IP literal, an optional numeric port, and no
// credentials, query or fragment. Custom URLs typed by an admin keep the
// existing subscription rule unchanged.
func suggestedDirectoryOrigin(raw string) (string, error) {
	norm, err := normalizeDirectoryURL(raw)
	if err != nil {
		return "", err
	}
	invalid := func(why string) (string, error) {
		return "", fmt.Errorf("%w: the suggested directory must be an https origin: %s", ErrInvalidURL, why)
	}
	u, err := url.Parse(norm)
	if err != nil {
		return invalid("it does not parse")
	}
	switch {
	case u.Scheme != "https" || u.Opaque != "":
		return invalid("not an absolute https URL")
	case u.User != nil:
		return invalid("it carries credentials")
	case u.RawQuery != "" || u.ForceQuery:
		return invalid("it carries a query")
	case u.Fragment != "" || u.RawFragment != "" || strings.Contains(norm, "#"):
		return invalid("it carries a fragment")
	case u.Path != "" || u.RawPath != "":
		return invalid("it carries a path")
	}
	host := u.Hostname()
	if host == "" {
		return invalid("it has no host")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return invalid("its port is not a number from 1 to 65535")
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return invalid("its port is empty")
	}
	if strings.HasPrefix(u.Host, "[") {
		if net.ParseIP(host) == nil || !strings.Contains(host, ":") {
			return invalid("its host is not a valid IP literal")
		}
	} else if net.ParseIP(host) == nil && !validDNSName(host) {
		return invalid("its host is not a valid host name")
	}
	return norm, nil
}

// validDNSName reports whether s is a syntactically valid DNS host name:
// at most 253 characters, dot-separated labels of 1 to 63 letters,
// digits or hyphens, no label starting or ending with a hyphen.
func validDNSName(s string) bool {
	s = strings.TrimSuffix(s, ".")
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// ListFederationDirectories — GET /admin/federation/directories.
func (h *AdminHandler) ListFederationDirectories(
	ctx context.Context,
	_ openapi.ListFederationDirectoriesRequestObject,
) (openapi.ListFederationDirectoriesResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ListFederationDirectories401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capRead) && !id.Can(capAdmin) {
		return openapi.ListFederationDirectories403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: capRead + " capability required"},
		}, nil
	}
	dirs, err := h.registry.List(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]openapi.FederationDirectory, len(dirs))
	subscribed := make(map[string]bool, len(dirs))
	for i, d := range dirs {
		items[i] = directoryToAPI(d)
		subscribed[d.URL] = true
	}
	out := openapi.FederationDirectoryList{Items: items}
	// The suggestion is an action only an admin can take, and it is
	// never offered again once that URL is subscribed. Reading it
	// sends nothing to the suggested directory.
	if h.suggestedURL != "" && id.Can(capAdmin) && !subscribed[h.suggestedURL] {
		u := h.suggestedURL
		out.SuggestedDirectoryUrl = &u
	}
	return openapi.ListFederationDirectories200JSONResponse(out), nil
}

// SubscribeFederationDirectory — POST /admin/federation/directories.
func (h *AdminHandler) SubscribeFederationDirectory(
	ctx context.Context,
	req openapi.SubscribeFederationDirectoryRequestObject,
) (openapi.SubscribeFederationDirectoryResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.SubscribeFederationDirectory401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.SubscribeFederationDirectory403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.SubscribeFederationDirectory400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "request body required"},
		}, nil
	}
	// Fetch /v1/operator first so we have a pubkey to pin.
	op, err := h.client.FetchOperator(ctx, req.Body.DirectoryUrl)
	if err != nil {
		return openapi.SubscribeFederationDirectory400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
		}, nil
	}
	notes := ""
	if req.Body.Notes != nil {
		notes = *req.Body.Notes
	}
	d, err := h.registry.Subscribe(ctx, SubscribeInput{
		URL:                 req.Body.DirectoryUrl,
		OperatorName:        op.Name,
		OperatorPublicKey:   op.PublicKeyPEM,
		OperatorFingerprint: op.Fingerprint,
		OperatorContact:     op.Contact,
		SubscribedByUserRef: id.UserRef,
		Notes:               notes,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidURL):
			return openapi.SubscribeFederationDirectory400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
			}, nil
		case errors.Is(err, ErrAlreadySubscribed):
			return openapi.SubscribeFederationDirectory409JSONResponse{Error: err.Error()}, nil
		}
		return nil, err
	}
	return openapi.SubscribeFederationDirectory201JSONResponse(directoryToAPI(*d)), nil
}

// UnsubscribeFederationDirectory — DELETE /admin/federation/directories/{id}.
func (h *AdminHandler) UnsubscribeFederationDirectory(
	ctx context.Context,
	req openapi.UnsubscribeFederationDirectoryRequestObject,
) (openapi.UnsubscribeFederationDirectoryResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.UnsubscribeFederationDirectory401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.UnsubscribeFederationDirectory403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	if err := h.registry.Unsubscribe(ctx, uuid.UUID(req.Id)); err != nil {
		if errors.Is(err, ErrDirectoryNotFound) {
			return openapi.UnsubscribeFederationDirectory404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "directory not found"},
			}, nil
		}
		return nil, err
	}
	return openapi.UnsubscribeFederationDirectory204Response{}, nil
}

// PollFederationDirectory — POST /admin/federation/directories/{id}/poll.
func (h *AdminHandler) PollFederationDirectory(
	ctx context.Context,
	req openapi.PollFederationDirectoryRequestObject,
) (openapi.PollFederationDirectoryResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.PollFederationDirectory401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.PollFederationDirectory403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	d, err := h.registry.ByID(ctx, uuid.UUID(req.Id))
	if err != nil {
		if errors.Is(err, ErrDirectoryNotFound) {
			return openapi.PollFederationDirectory404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "directory not found"},
			}, nil
		}
		return nil, err
	}
	// Best-effort poll. Errors land on the directory row's notes
	// (the engine already recorded them); we still return 200
	// with the post-poll directory so the UI can refresh.
	_ = h.client.Poll(ctx, h.registry, d)
	updated, err := h.registry.ByID(ctx, uuid.UUID(req.Id))
	if err != nil {
		return nil, err
	}
	entries, err := h.registry.ListEntries(ctx, uuid.UUID(req.Id), 0)
	if err != nil {
		return nil, err
	}
	return openapi.PollFederationDirectory200JSONResponse(openapi.FederationDirectoryPollResult{
		Directory:  directoryToAPI(*updated),
		EntryCount: len(entries),
	}), nil
}

// ListFederationDirectoryEntries — GET /admin/federation/directories/{id}/entries.
func (h *AdminHandler) ListFederationDirectoryEntries(
	ctx context.Context,
	req openapi.ListFederationDirectoryEntriesRequestObject,
) (openapi.ListFederationDirectoryEntriesResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ListFederationDirectoryEntries401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capRead) && !id.Can(capAdmin) {
		return openapi.ListFederationDirectoryEntries403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: capRead + " capability required"},
		}, nil
	}
	if _, err := h.registry.ByID(ctx, uuid.UUID(req.Id)); err != nil {
		if errors.Is(err, ErrDirectoryNotFound) {
			return openapi.ListFederationDirectoryEntries404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "directory not found"},
			}, nil
		}
		return nil, err
	}
	limit := int32(200)
	if req.Params.Limit != nil {
		limit = int32(*req.Params.Limit)
	}
	entries, err := h.registry.ListEntries(ctx, uuid.UUID(req.Id), limit)
	if err != nil {
		return nil, err
	}
	items := make([]openapi.FederationDirectoryEntry, len(entries))
	for i, e := range entries {
		items[i] = entryToAPI(e)
	}
	return openapi.ListFederationDirectoryEntries200JSONResponse(openapi.FederationDirectoryEntryList{
		Items: items,
	}), nil
}

// --- publish admin endpoints (Phase 1.22.B-c-bis) -----------------------

// RequestFederationDirectoryPublishChallenge — POST /admin/federation/
// directories/{id}/publish/challenge.
func (h *AdminHandler) RequestFederationDirectoryPublishChallenge(
	ctx context.Context,
	req openapi.RequestFederationDirectoryPublishChallengeRequestObject,
) (openapi.RequestFederationDirectoryPublishChallengeResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.RequestFederationDirectoryPublishChallenge401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.RequestFederationDirectoryPublishChallenge403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	if h.instanceURLFn == nil {
		return openapi.RequestFederationDirectoryPublishChallenge503JSONResponse{
			Error: "instance base URL not configured (set System → Site → Base URL)",
		}, nil
	}
	instanceURL := h.instanceURLFn(ctx)
	if instanceURL == "" {
		return openapi.RequestFederationDirectoryPublishChallenge503JSONResponse{
			Error: "instance base URL not configured (set System → Site → Base URL)",
		}, nil
	}
	d, err := h.registry.ByID(ctx, uuid.UUID(req.Id))
	if err != nil {
		if errors.Is(err, ErrDirectoryNotFound) {
			return openapi.RequestFederationDirectoryPublishChallenge404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "directory not found"},
			}, nil
		}
		return nil, err
	}
	updated, err := h.client.RequestChallenge(ctx, h.registry, d, instanceURL)
	if err != nil {
		return openapi.RequestFederationDirectoryPublishChallenge503JSONResponse{
			Error: err.Error(),
		}, nil
	}
	return openapi.RequestFederationDirectoryPublishChallenge200JSONResponse(directoryToAPI(*updated)), nil
}

// RegisterFederationDirectoryPublishListing — POST /admin/federation/
// directories/{id}/publish/register.
func (h *AdminHandler) RegisterFederationDirectoryPublishListing(
	ctx context.Context,
	req openapi.RegisterFederationDirectoryPublishListingRequestObject,
) (openapi.RegisterFederationDirectoryPublishListingResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.RegisterFederationDirectoryPublishListing401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !id.Can(capAdmin) {
		return openapi.RegisterFederationDirectoryPublishListing403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "system.admin capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.RegisterFederationDirectoryPublishListing400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "request body required"},
		}, nil
	}
	if h.identity == nil || h.instanceURLFn == nil {
		return openapi.RegisterFederationDirectoryPublishListing400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "publish flow not configured (set System → Site → Base URL + ensure AA_MASTER_KEY is set)"},
		}, nil
	}
	instanceURL := h.instanceURLFn(ctx)
	if instanceURL == "" {
		return openapi.RegisterFederationDirectoryPublishListing400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "instance base URL not configured"},
		}, nil
	}
	dir, err := h.registry.ByID(ctx, uuid.UUID(req.Id))
	if err != nil {
		if errors.Is(err, ErrDirectoryNotFound) {
			return openapi.RegisterFederationDirectoryPublishListing404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "directory not found"},
			}, nil
		}
		return nil, err
	}

	// Persist the operator-chosen metadata FIRST so it sticks even
	// if the register POST fails (operator's typing isn't lost on
	// retry).
	meta := PublishMetadata{DisplayName: req.Body.DisplayName}
	if req.Body.Region != nil {
		meta.Region = *req.Body.Region
	}
	if req.Body.Description != nil {
		meta.Description = *req.Body.Description
	}
	if req.Body.Tags != nil {
		meta.Tags = *req.Body.Tags
	}
	if _, err := h.registry.SetPublishMetadata(ctx, dir.ID, meta); err != nil {
		return nil, err
	}
	dir, err = h.registry.ByID(ctx, dir.ID)
	if err != nil {
		return nil, err
	}

	updated, regErr := h.client.RegisterListing(ctx, h.registry, dir, h.identity, instanceURL, meta)
	if regErr != nil {
		// Best-effort response — `updated` carries the row state
		// even on failure (Client.RegisterListing flips to failed
		// + populates publish_last_error before returning). The UI
		// reads publish_last_error to show the user.
		if updated == nil {
			return openapi.RegisterFederationDirectoryPublishListing400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: regErr.Error()},
			}, nil
		}
		return openapi.RegisterFederationDirectoryPublishListing200JSONResponse(directoryToAPI(*updated)), nil
	}
	// Successful registration — defensive type-checked log so
	// future drift in the federation typed catalogue surfaces.
	_ = federation.PublishStatusListed
	return openapi.RegisterFederationDirectoryPublishListing200JSONResponse(directoryToAPI(*updated)), nil
}

// --- adapters -----------------------------------------------------------

func directoryToAPI(d Directory) openapi.FederationDirectory {
	out := openapi.FederationDirectory{
		Id:                  d.ID,
		DirectoryUrl:        d.URL,
		OperatorName:        d.OperatorName,
		OperatorPublicKey:   d.OperatorPublicKey,
		OperatorFingerprint: d.OperatorFingerprint,
		Enabled:             d.Enabled,
		SubscribedByUserRef: d.SubscribedByUserRef,
		LastPollStatus:      openapi.FederationDirectoryLastPollStatus(d.LastPollStatus),
		LastPollError:       d.LastPollError,
		PollIntervalSeconds: int(d.PollIntervalSeconds),
		Notes:               d.Notes,
		PublishStatus:       ptrFederationDirectoryPublishStatus(d.PublishStatus),
		PublishPendingToken: strPtr(d.PublishPendingToken),
		PublishRecordName:   strPtr(d.PublishRecordName),
		PublishRecordValue:  strPtr(d.PublishRecordValue),
		PublishListingId:    strPtr(d.PublishListingID),
		PublishLastError:    strPtr(d.PublishLastError),
		PublishDisplayName:  strPtr(d.PublishDisplayName),
		PublishRegion:       strPtr(d.PublishRegion),
		PublishDescription:  strPtr(d.PublishDescription),
		PublishTags:         &d.PublishTags,
	}
	if d.OperatorContact != "" {
		c := d.OperatorContact
		out.OperatorContact = &c
	}
	if d.SubscribedAt.Valid {
		out.SubscribedAt = d.SubscribedAt.Time
	}
	if d.LastPolledAt.Valid {
		t := d.LastPolledAt.Time
		out.LastPolledAt = &t
	}
	if d.PublishTokenExpiresAt.Valid {
		t := d.PublishTokenExpiresAt.Time
		out.PublishTokenExpiresAt = &t
	}
	if d.PublishLastAttemptAt.Valid {
		t := d.PublishLastAttemptAt.Time
		out.PublishLastAttemptAt = &t
	}
	return out
}

// strPtr returns nil for empty strings, a pointer otherwise.
// Lets the JSON omit empty fields when the publish state isn't
// engaged for a directory.
func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func ptrFederationDirectoryPublishStatus(s federation.PublishStatus) *openapi.FederationDirectoryPublishStatus {
	v := openapi.FederationDirectoryPublishStatus(s)
	return &v
}

func entryToAPI(e Entry) openapi.FederationDirectoryEntry {
	out := openapi.FederationDirectoryEntry{
		Id:                e.ID,
		DirectoryId:       e.DirectoryID,
		InstanceUrl:       e.InstanceURL,
		DisplayName:       e.DisplayName,
		InstancePublicKey: e.InstancePublicKey,
		Fingerprint:       e.Fingerprint,
		VerifiedVia:       e.VerifiedVia,
	}
	if e.Region != "" {
		r := e.Region
		out.Region = &r
	}
	if e.Description != "" {
		d := e.Description
		out.Description = &d
	}
	if len(e.Tags) > 0 {
		out.Tags = &e.Tags
	}
	if e.ListingID != "" {
		l := e.ListingID
		out.ListingId = &l
	}
	if e.VerifiedAt.Valid {
		out.VerifiedAt = e.VerifiedAt.Time
	}
	if e.CachedAt.Valid {
		out.CachedAt = e.CachedAt.Time
	}
	return out
}
