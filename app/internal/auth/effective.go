// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package auth

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ResolveEffectiveIdentity re-derives a caller's EFFECTIVE capabilities
// — global holdings and closure-expanded team-scoped grants — straight
// from the given handle, bypassing every cache.
//
// # Why an operation would ever want this
//
// The Identity a handler receives was resolved when the request
// arrived, and its capability sets come from the per-user LRU that
// [Resolver.loadCapabilities] reads. That is exactly right for the
// ordinary case: a capability check is a question about the caller, and
// a few seconds of cache staleness on an operation that changes one row
// is a cost nobody would pay to remove.
//
// A BULK mutation is the case where that stops being true. It reaches
// up to a thousand records under one authorisation decision, it commits
// them as one outcome, and its authority checks are the only thing
// standing between an operator whose grant was revoked and a thousand
// writes they may no longer make. Re-reading the grants inside the
// transaction that performs the writes is what makes "the caller's
// effective verdict and the mutation it authorises are atomic" a
// statement about the database rather than about a cache.
//
// Pass the transaction handle, not the pool. That much is necessary —
// it is what makes a revocation committed BEFORE this read visible.
//
// ⛔ IT IS NOT SUFFICIENT, and an earlier version of this comment said
// otherwise. At READ COMMITTED each statement takes a fresh snapshot,
// so a revocation committing AFTER this read is NOT ordered after the
// transaction: it lands while the verdict drawn here is still being
// relied upon, and the writes it authorized go through anyway. Nothing
// about being "in the transaction" prevents that.
//
// Callers that go on to MUTATE under the verdict must therefore hold
// [LockAuthorityShared] across the read and those mutations. This
// function deliberately does not take it itself: a pure reader — one
// that answers a question and writes nothing — has no reason to
// serialize against administrators.
//
// # Effective, never raw
//
// This is deliberately the same derivation the resolver performs and
// not a hand-rolled read of `user_capability_grants`: a team-scoped
// ROLE assignment produces ZERO rows in that table, so any comparison
// built on it would miss precisely the path that matters, and a caller
// who lost one direct grant while a role still confers the capability
// would be wrongly refused. The question is "does this caller hold it
// now", never "is their grant set byte-identical to before".
//
// The returned Identity carries the ORIGINAL's user ref, username and
// auth method — this re-resolves authority, not who the caller is.
func ResolveEffectiveIdentity(ctx context.Context, db DBTX, base *Identity) (*Identity, error) {
	if base == nil {
		return nil, nil
	}
	fresh := &Identity{
		UserRef:    base.UserRef,
		Username:   base.Username,
		AuthMethod: base.AuthMethod,
	}
	rows, err := New(db).EffectiveScopedCapabilitiesForUser(ctx, base.UserRef)
	if err != nil {
		// Deliberately an ERROR rather than the resolver's log-and-
		// continue. The resolver degrades to an unprivileged identity
		// because a transient failure must not fail an ordinary page
		// load; here the caller is about to commit a batch, and
		// silently downgrading their authority mid-transaction would
		// turn a database blip into a partial-looking result that
		// nobody could explain. The batch refuses instead.
		return nil, fmt.Errorf("auth: re-resolve effective capabilities: %w", err)
	}

	globalSet := make(map[string]struct{}, len(rows))
	scoped := make(map[string]map[uuid.UUID]struct{})
	for _, row := range rows {
		if !row.TeamID.Valid {
			globalSet[row.Code] = struct{}{}
			continue
		}
		team := uuid.UUID(row.TeamID.Bytes)
		set, ok := scoped[row.Code]
		if !ok {
			set = make(map[uuid.UUID]struct{})
			scoped[row.Code] = set
		}
		set[team] = struct{}{}
	}
	caps := make([]string, 0, len(globalSet))
	for code := range globalSet {
		caps = append(caps, code)
	}
	sort.Strings(caps)
	fresh.Capabilities = caps
	fresh.scopedCaps = scoped
	return fresh, nil
}

// ResolveActiveUserIdentity is the authority of a user who is not the
// caller, read now through db: the effective capabilities
// [ResolveEffectiveIdentity] derives, for a user who exists and is active
// (`approved = 1`), and nil for anyone else. A nil Identity is never
// authorised, so `ResolveActiveUserIdentity(...).Can(code)` asks "does
// this user, as an active user, hold code now", with the system.admin
// wildcard and the license gate [Identity.Can] applies.
//
// It is the one place a stored actor's authority is resolved, so no
// other package writes its own role, grant and revoke SQL: the sharing
// policy creator (ADR 0111 sections 2 and 8) and the grantor of a
// policy-made share at byte-fetch time (section 16) both read it.
func ResolveActiveUserIdentity(ctx context.Context, db DBTX, userRef int64) (*Identity, error) {
	u, err := New(db).FindUserByRef(ctx, userRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("auth: read user %d: %w", userRef, err)
	}
	if u.Approved != 1 {
		return nil, nil
	}
	name := ""
	if u.Username != nil {
		name = *u.Username
	}
	return ResolveEffectiveIdentity(ctx, db, &Identity{UserRef: userRef, Username: name})
}
