// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The sender's asset-fields-1 snapshot (#1776, ADR 0110 §4, §5; spec v1
// §19): the capture of an asset's aa:fields member for one named peer, and
// the re-check of a captured one before a delivery.
//
// # Callers
//
// The fields Update recorder (fields_update.go) captures with these, and
// the delivery worker calls the re-check last before each send
// (Source.FieldsUpdateMembers), toward a peer whose stored intersection
// holds all four tokens.
//
// # The source policy (ADR 0110 §5)
//
// The peer is not a local identity: it holds no capability and inherits
// nothing from the owner, an administrator or a team. A value enters the
// snapshot only when every one of these holds in the same snapshot:
//
//   - the asset is local (no origin server), not deleted, has an owner, and
//     is public or team;
//   - the peer is stored, enabled, connected and not blocked, and its stored
//     capability intersection is an array holding every token of
//     federation.AssetFieldsProfiles;
//   - a live (not revoked, not expired), peer-wide (no target user)
//     original-file share of the asset to that peer exists; the oldest one
//     is used and recorded, as for a metadata Update;
//   - an operator opted the field in (federation_field_value_sharing), and
//     metadata.DeclarePeerSharedField finds the definition an active,
//     unmirrored asset field of a carried type, with no read_capability,
//     that applies to the asset's type. An opt-in alone admits nothing;
//   - the asset has a stored value of the field (asset_field_value), which
//     is not empty ("" or no option).
//
// An asset, peer or grant that does not qualify refuses the capture
// (AssetFieldsRefusal); nothing is captured. A field that does not qualify
// is left out. Its value is never read into the snapshot, and the capture
// names neither the field nor the reason: it only counts the opted-in
// fields with a value that were withheld, by reason (Withheld), so the
// record discloses no local restriction.
//
// # Values (spec §19.3)
//
// Each value is taken from the one column its type stores, exactly:
// value_text for text, longtext, select and tree (a tree node's own code,
// never a path), value_num for number and boolean (0 or 1), value_date for
// date (its UTC calendar date) and datetime (UTC, microseconds), and
// value_options for multi_select (sorted in byte order). A vocabulary value
// must name terms of the field's portable projection, by their stored
// codes: never a label or a local id. Nothing is trimmed, truncated,
// normalized or coerced.
//
//   - A value row whose columns contradict its field's type (another column
//     set, the type's column NULL, a boolean other than 0 or 1) is a
//     malformed read: the capture fails (ErrAssetFieldsMalformed) and
//     nothing is captured. So does a definition whose stored data does not
//     decode, a capability intersection that is not an array, and any read
//     error. Fail closed: never an empty or partial capture.
//   - A well-formed value of an eligible field that the wire cannot carry
//     (longer than its bound, a control character other than tab or line
//     feed, a term that is retired, removed or not in the projection, a
//     repeated term, more than 64 terms, a non-finite number, a date outside
//     years 0000 to 9999) is left out, and the capture records its code with
//     a bounded reason (Unrepresentable). That field then has no shared
//     value in this snapshot. Its code is not a restriction: the field
//     passed every policy check.
//   - A snapshot over the member bounds (more than 64 entries, or more than
//     65,536 bytes as canonically encoded) is not shortened: every entry is
//     cleared at once with the reason member_over_limit, and the empty
//     snapshot is captured, as aa:metadata clears a snapshot that cannot be
//     sent whole.
//
// The member is the shared codec's output
// (federation.AssetFieldsSnapshot.MarshalCanonical, which also reparses it
// with the receiver's own ParseAssetFields), sorted strictly by code, with
// each entry's schema the declaration's PortableFieldDigest: the digest a
// schema import receipt records for that definition, so any portable change
// (a label or another presentation member included) changes it. An empty
// snapshot, {"fields":[]}, is a deliberate clear: the asset has no shared
// value for this peer now. It is distinct from a refusal.
//
// # Consistency and the calling contract
//
// The authority (asset, peer, grant), the opt-ins, the definitions and the
// values are read by two statements that must see one snapshot.
// CaptureAssetFields therefore requires the caller's transaction to be
// REPEATABLE READ or SERIALIZABLE and refuses any other (an error, nothing
// read). The caller that records the result in the same transaction should
// also hold the asset row, as every asset announcement does, so the record
// is ordered against edits of the asset. The capture writes nothing.
//
// Source.AssetFieldsMember opens its own REPEATABLE READ, READ ONLY
// transaction on the pool for the re-check. Its linearization point is that
// transaction's snapshot: a restriction committed before it refuses the
// delivery; one committed after it is seen by the next attempt. Nothing can
// recall bytes a peer already received.
//
// # Re-check
//
// AssetFieldsMember returns the recorded member, byte for byte, or refuses
// it whole. It never captures again, never substitutes current values and
// never drops an entry. It requires:
//
//   - a recognized record of this version, for exactly this asset and peer,
//     whose member is a valid, canonically encoded aa:fields member and
//     whose sources name one local definition per entry, in entry order;
//   - the asset still local, live, owned by the recorded owner, and on the
//     recorded tier, which is public or team;
//   - the peer still enabled, connected, unblocked and holding all four
//     tokens;
//   - the RECORDED grant, by id and by its granting activity, still a live,
//     peer-wide original-file share of the asset to that peer. Another share
//     granted later, even to the same peer, does not reauthorize it;
//   - for every entry: the recorded definition (by id) still opted in, with
//     the recorded code, passing DeclarePeerSharedField now, with the
//     recorded type and the recorded schema digest. A definition changed in
//     any portable member, or deleted and created again under the code,
//     refuses the member.
//
// An empty member names no field, but its asset, peer and grant are
// checked all the same. A later value edit changes nothing: the recorded
// values are what a delivery sends.
package assetsend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/metadata"
)

// assetFieldsV is the version of an AssetFieldsCapture. Another version is
// refused rather than guessed at.
const assetFieldsV = 1

// Why a capture or a re-check is refused (AssetFieldsRefusal.Reason).
// Closed set; none names a value.
const (
	FieldsRefusedRecordInvalid   = "record_invalid"         // not a recognized capture of this version
	FieldsRefusedWrongTarget     = "wrong_target"           // the record is for another asset or peer
	FieldsRefusedAssetMissing    = "asset_missing"          // no such asset
	FieldsRefusedAssetNotLive    = "asset_not_live"         // remote or deleted
	FieldsRefusedAssetUnowned    = "asset_unowned"          // no owner
	FieldsRefusedOwnerChanged    = "owner_changed"          // not the recorded owner
	FieldsRefusedTier            = "tier_refused"           // not public or team
	FieldsRefusedTierChanged     = "tier_changed"           // not the recorded tier
	FieldsRefusedPeerMissing     = "peer_missing"           // no such peer
	FieldsRefusedPeerUnavailable = "peer_unavailable"       // disabled, not connected or blocked
	FieldsRefusedProfile         = "profile_not_negotiated" // a token of AssetFieldsProfiles is missing
	FieldsRefusedNoGrant         = "no_grant"               // no live peer-wide original-file share (capture)
	FieldsRefusedGrantNotLive    = "grant_not_live"         // the recorded share no longer qualifies (re-check)
	FieldsRefusedFieldChanged    = "field_changed"          // an entry's definition changed its code, type or digest
	FieldsRefusedFieldWithheld   = "field_withheld"         // an entry's definition is no longer opted in or eligible
)

// Why an eligible field's value was left out (AssetFieldsCapture.
// Unrepresentable). Closed set.
const (
	FieldsOmitOverLimit       = "over_limit"          // longer than its bound, or more than 64 terms
	FieldsOmitNotPortable     = "option_not_portable" // a term that is not an active term of the projection
	FieldsOmitInvalid         = "invalid"             // the wire refuses the value
	FieldsOmitMemberOverLimit = "member_over_limit"   // the whole snapshot was over the member bounds
)

// ErrAssetFieldsMalformed is a stored row that cannot be read faithfully: a
// value of another type than its field, a definition whose data does not
// decode, or a capability intersection that is not an array. Its messages
// name a local id and a rule, never a value.
var ErrAssetFieldsMalformed = errors.New("assetsend: aa:fields: malformed stored data")

// ErrAssetFieldsNeedSnapshot: CaptureAssetFields was called in a
// transaction that does not read one snapshot.
var ErrAssetFieldsNeedSnapshot = errors.New("assetsend: aa:fields: the capture needs a repeatable read or serializable transaction")

// AssetFieldsRefusal is a final refusal of a capture or a re-check: it is
// federation.ErrNotFederated, and for FieldsRefusedProfile also
// federation.ErrProfileNotNegotiated. Entry is the position of the refused
// entry in the recorded member, or -1.
type AssetFieldsRefusal struct {
	Reason string
	Entry  int
}

func (e *AssetFieldsRefusal) Error() string {
	if e.Entry >= 0 {
		return fmt.Sprintf("assetsend: aa:fields: %s: fields[%d]", e.Reason, e.Entry)
	}
	return "assetsend: aa:fields: " + e.Reason
}

func (e *AssetFieldsRefusal) Unwrap() []error {
	if e.Reason == FieldsRefusedProfile {
		return []error{federation.ErrNotFederated, federation.ErrProfileNotNegotiated}
	}
	return []error{federation.ErrNotFederated}
}

func fieldsRefused(reason string) error { return &AssetFieldsRefusal{Reason: reason, Entry: -1} }

// AssetFieldSource is the local definition one entry was captured from.
type AssetFieldSource struct {
	Code    string    `json:"code"`
	FieldID uuid.UUID `json:"field_id"`
}

// AssetFieldsCapture is a captured aa:fields snapshot for one asset and one
// peer, as a local record keeps it. Member is the exact member a delivery
// sends; nothing else here is ever sent.
type AssetFieldsCapture struct {
	V               int       `json:"v"`
	AssetID         uuid.UUID `json:"asset_id"`
	PeerID          uuid.UUID `json:"peer_id"`
	ShareID         uuid.UUID `json:"share_id"`
	ShareActivityID uuid.UUID `json:"share_activity_id"`
	OwnerUserRef    int64     `json:"owner_user_ref"`
	Sensitivity     string    `json:"sensitivity"`
	// Member is the canonical aa:fields member, kept as a string so its bytes
	// come back exactly.
	Member string `json:"member"`
	// Sources has one element per member entry, in entry order.
	Sources []AssetFieldSource `json:"sources"`
	// Unrepresentable maps the code of an eligible field whose value was left
	// out to its FieldsOmit reason.
	Unrepresentable map[string]string `json:"unrepresentable,omitempty"`
	// Withheld counts, by metadata.SharingWithheld reason, the opted-in
	// fields with a value that the policy withheld. No code is kept.
	Withheld map[string]int `json:"withheld,omitempty"`
}

// fieldsAuthority is what one statement saw of an asset, a peer and a
// grant.
type fieldsAuthority struct {
	assetFound, live       bool
	owner                  *int64
	sensitivity            string
	assetType              int64
	peerFound, peerUp      bool
	capsArray              bool
	holds                  [4]bool
	shareID, shareActivity pgtype.UUID
}

// fieldsAuthoritySQL reads, in one statement, the asset ($1), the peer ($2),
// its four tokens ($3 to $6) and a live, peer-wide original-file share of
// the asset to the peer with a recorded granting activity: the oldest such
// share, or, when $7 is set, only share $7 granted by activity $8. A share
// without a granting activity is skipped before the order and the limit, as
// the metadata authority does, so it can neither authorize a capture nor
// mask an older or newer share that qualifies. (The column is NOT NULL with
// a foreign key to activities in the current schema; the filter does not
// depend on that.)
const fieldsAuthoritySQL = `
	SELECT a.id IS NOT NULL, COALESCE(a.origin_server_id IS NULL AND a.deleted_at IS NULL, FALSE), a.owner_user_ref,
	       COALESCE(a.sensitivity, ''), COALESCE(a.asset_type, 0),
	       p.id IS NOT NULL, COALESCE(p.enabled AND p.status = 'connected' AND NOT p.blocked, FALSE),
	       COALESCE(jsonb_typeof(p.capabilities) = 'array', FALSE),
	       COALESCE(p.capabilities ? $3, FALSE), COALESCE(p.capabilities ? $4, FALSE),
	       COALESCE(p.capabilities ? $5, FALSE), COALESCE(p.capabilities ? $6, FALSE),
	       s.id, s.granted_activity_id
	  FROM (SELECT 1) one
	  LEFT JOIN assets a ON a.id = $1
	  LEFT JOIN federation_peers p ON p.id = $2
	  LEFT JOIN LATERAL (
	       SELECT sh.id, sh.granted_activity_id
	         FROM federation_shares sh
	        WHERE sh.peer_id = $2 AND sh.object_kind = 'asset' AND sh.object_id = $1
	          AND sh.allow_original AND sh.target_user_url IS NULL AND sh.revoked_at IS NULL
	          AND (sh.expires_at IS NULL OR sh.expires_at > now()) AND sh.granted_activity_id IS NOT NULL
	          AND ($7::uuid IS NULL OR (sh.id = $7::uuid AND sh.granted_activity_id = $8::uuid))
	        ORDER BY sh.created_at, sh.id
	        LIMIT 1) s ON TRUE`

func readFieldsAuthority(ctx context.Context, tx pgx.Tx, assetID, peerID uuid.UUID, share, shareActivity pgtype.UUID) (fieldsAuthority, error) {
	var a fieldsAuthority
	p := federation.AssetFieldsProfiles
	err := tx.QueryRow(ctx, fieldsAuthoritySQL, assetID, peerID, p[0], p[1], p[2], p[3], share, shareActivity).
		Scan(&a.assetFound, &a.live, &a.owner, &a.sensitivity, &a.assetType, &a.peerFound, &a.peerUp, &a.capsArray,
			&a.holds[0], &a.holds[1], &a.holds[2], &a.holds[3], &a.shareID, &a.shareActivity)
	if err != nil {
		return a, fmt.Errorf("assetsend: aa:fields: read the asset, peer and grant: %w", err)
	}
	if a.peerFound && !a.capsArray {
		return a, fmt.Errorf("%w: the peer's stored capabilities are not an array", ErrAssetFieldsMalformed)
	}
	if a.shareID.Valid != a.shareActivity.Valid {
		return a, fmt.Errorf("%w: a share was read without its granting activity", ErrAssetFieldsMalformed)
	}
	return a, nil
}

// refusal is the first reason the authority does not qualify, or nil.
// recorded, at a re-check, is the record the asset must still match.
func (a fieldsAuthority) refusal(recorded *AssetFieldsCapture) error {
	switch {
	case !a.assetFound:
		return fieldsRefused(FieldsRefusedAssetMissing)
	case !a.live:
		return fieldsRefused(FieldsRefusedAssetNotLive)
	case a.owner == nil:
		return fieldsRefused(FieldsRefusedAssetUnowned)
	case recorded != nil && *a.owner != recorded.OwnerUserRef:
		return fieldsRefused(FieldsRefusedOwnerChanged)
	case a.sensitivity != "public" && a.sensitivity != "team":
		return fieldsRefused(FieldsRefusedTier)
	case recorded != nil && a.sensitivity != recorded.Sensitivity:
		return fieldsRefused(FieldsRefusedTierChanged)
	case !a.peerFound:
		return fieldsRefused(FieldsRefusedPeerMissing)
	case !a.peerUp:
		return fieldsRefused(FieldsRefusedPeerUnavailable)
	case !a.holds[0] || !a.holds[1] || !a.holds[2] || !a.holds[3]:
		return fieldsRefused(FieldsRefusedProfile)
	case !a.shareID.Valid && recorded == nil:
		return fieldsRefused(FieldsRefusedNoGrant)
	case !a.shareID.Valid:
		return fieldsRefused(FieldsRefusedGrantNotLive)
	}
	return nil
}

// requireSnapshot refuses a transaction that does not read one snapshot.
func requireSnapshot(ctx context.Context, tx pgx.Tx) error {
	var level string
	if err := tx.QueryRow(ctx, `SELECT current_setting('transaction_isolation')`).Scan(&level); err != nil {
		return fmt.Errorf("assetsend: aa:fields: read the isolation level: %w", err)
	}
	if level != "repeatable read" && level != "serializable" {
		return ErrAssetFieldsNeedSnapshot
	}
	return nil
}

// emptyFieldsMember is the canonical empty snapshot, a deliberate clear.
const emptyFieldsMember = `{"fields":[]}`

// fieldsBounds are the per-type text bounds of §19.4.
var fieldsBounds = map[string]int{
	federation.AssetFieldTypeText:     federation.AssetFieldsMaxTextBytes,
	federation.AssetFieldTypeLongtext: federation.AssetFieldsMaxLongtextBytes,
}

// fieldValue is the wire value of one eligible field's stored row: the
// value; or nil and an omit reason (FieldsOmit) when the wire cannot carry
// it; or nil and "" when the row holds no value; or an error when the row
// contradicts the field's type.
func fieldValue(row metadata.ListSharedFieldSourcesForAssetRow, d metadata.PeerFieldDeclaration) (*federation.AssetFieldValue, string, error) {
	malformed := func() error {
		return fmt.Errorf("%w: the stored value of field %s is not of its type %s", ErrAssetFieldsMalformed, d.FieldID, d.Type)
	}
	text, num, date, opts := row.ValueText != nil, row.ValueNum != nil, row.ValueDate.Valid, row.ValueOptions != nil
	only := func(want bool) bool {
		n := 0
		for _, set := range []bool{text, num, date, opts, row.ValueRef.Valid} {
			if set {
				n++
			}
		}
		return want && n == 1
	}
	portable := func(code string) bool { _, ok := d.OptionCodes[code]; return ok }
	switch d.Type {
	case federation.AssetFieldTypeText, federation.AssetFieldTypeLongtext:
		if !only(text) {
			return nil, "", malformed()
		}
		v := *row.ValueText
		switch {
		case v == "":
			return nil, "", nil
		case len(v) > fieldsBounds[d.Type]:
			return nil, FieldsOmitOverLimit, nil
		}
		return &federation.AssetFieldValue{Text: &v}, "", nil
	case federation.AssetFieldTypeSelect, federation.AssetFieldTypeTree:
		if !only(text) {
			return nil, "", malformed()
		}
		v := *row.ValueText
		switch {
		case v == "":
			return nil, "", nil
		case !portable(v):
			return nil, FieldsOmitNotPortable, nil
		}
		return &federation.AssetFieldValue{Option: &v}, "", nil
	case federation.AssetFieldTypeMultiSelect:
		if !only(opts) {
			return nil, "", malformed()
		}
		if len(row.ValueOptions) == 0 {
			return nil, "", nil
		}
		codes := slices.Clone(row.ValueOptions)
		sort.Strings(codes)
		for i, c := range codes {
			if !portable(c) {
				return nil, FieldsOmitNotPortable, nil
			}
			if i > 0 && c == codes[i-1] {
				return nil, FieldsOmitInvalid, nil
			}
		}
		if len(codes) > federation.AssetFieldsMaxOptions {
			return nil, FieldsOmitOverLimit, nil
		}
		return &federation.AssetFieldValue{Options: codes}, "", nil
	case federation.AssetFieldTypeNumber:
		if !only(num) {
			return nil, "", malformed()
		}
		v := *row.ValueNum
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, FieldsOmitInvalid, nil
		}
		return &federation.AssetFieldValue{Number: &v}, "", nil
	case federation.AssetFieldTypeBoolean:
		if !only(num) || (*row.ValueNum != 0 && *row.ValueNum != 1) {
			return nil, "", malformed()
		}
		b := *row.ValueNum == 1
		return &federation.AssetFieldValue{Bool: &b}, "", nil
	case federation.AssetFieldTypeDate, federation.AssetFieldTypeDatetime:
		if !only(date) {
			return nil, "", malformed()
		}
		if row.ValueDate.InfinityModifier != pgtype.Finite {
			return nil, FieldsOmitInvalid, nil
		}
		t := row.ValueDate.Time.UTC()
		if d.Type == federation.AssetFieldTypeDate {
			s := t.Format(time.DateOnly)
			return &federation.AssetFieldValue{Date: &s}, "", nil
		}
		return &federation.AssetFieldValue{DateTime: &t}, "", nil
	}
	return nil, "", fmt.Errorf("%w: field %s has type %s, which no value is captured for", ErrAssetFieldsMalformed, d.FieldID, d.Type)
}

// CaptureAssetFields captures assetID's aa:fields snapshot for peerID
// inside tx, which must be REPEATABLE READ or SERIALIZABLE (file header). It
// returns the capture; an AssetFieldsRefusal when the asset, the peer or the
// grant does not qualify; or an error (ErrAssetFieldsMalformed, a read
// error), never an empty or partial capture in their place. It writes
// nothing.
func CaptureAssetFields(ctx context.Context, tx pgx.Tx, assetID, peerID uuid.UUID) (*AssetFieldsCapture, error) {
	if err := requireSnapshot(ctx, tx); err != nil {
		return nil, err
	}
	a, err := readFieldsAuthority(ctx, tx, assetID, peerID, pgtype.UUID{}, pgtype.UUID{})
	if err != nil {
		return nil, err
	}
	if r := a.refusal(nil); r != nil {
		return nil, r
	}
	rows, err := metadata.New(tx).ListSharedFieldSourcesForAsset(ctx, pgtype.UUID{Bytes: assetID, Valid: true})
	if err != nil {
		return nil, fmt.Errorf("assetsend: aa:fields: read the shared fields: %w", err)
	}
	c := &AssetFieldsCapture{V: assetFieldsV, AssetID: assetID, PeerID: peerID,
		ShareID: uuid.UUID(a.shareID.Bytes), ShareActivityID: uuid.UUID(a.shareActivity.Bytes),
		OwnerUserRef: *a.owner, Sensitivity: a.sensitivity,
		Sources: []AssetFieldSource{}, Unrepresentable: map[string]string{}, Withheld: map[string]int{}}
	type candidate struct {
		entry federation.AssetFieldEntry
		src   AssetFieldSource
		size  int // the entry's canonical bytes
	}
	var cands []candidate
	for _, row := range rows {
		if !row.HasValue {
			continue
		}
		d, withheld, err := metadata.DeclarePeerSharedField(row.FieldDefinition, a.assetType)
		if err != nil {
			return nil, fmt.Errorf("%w: field %s: the stored definition does not decode", ErrAssetFieldsMalformed, uuid.UUID(row.FieldDefinition.ID.Bytes))
		}
		if withheld != "" {
			c.Withheld[withheld]++
			continue
		}
		v, omit, err := fieldValue(row, d)
		switch {
		case err != nil:
			return nil, err
		case omit != "":
			c.Unrepresentable[d.Code] = omit
			continue
		case v == nil:
			continue
		}
		e := federation.AssetFieldEntry{Code: d.Code, Type: d.Type, Schema: d.Schema, Value: *v}
		// The shared codec decides what the wire can carry: a value it
		// refuses on its own is left out, never altered.
		one, err := (federation.AssetFieldsSnapshot{Fields: []federation.AssetFieldEntry{e}}).MarshalCanonical()
		if err != nil {
			c.Unrepresentable[d.Code] = FieldsOmitInvalid
			continue
		}
		cands = append(cands, candidate{entry: e, src: AssetFieldSource{Code: d.Code, FieldID: d.FieldID}, size: len(one) - len(emptyFieldsMember)})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].entry.Code < cands[j].entry.Code })
	// The canonical member is {"fields":[E1,E2,...]} with no white space, so
	// its size is known exactly from the entries before it is encoded.
	size := len(emptyFieldsMember) + max(len(cands)-1, 0)
	for _, x := range cands {
		size += x.size
	}
	if len(cands) > federation.AssetFieldsMaxEntries || size > federation.AssetFieldsMaxMemberBytes {
		// Over the bounds: cleared whole, never shortened.
		for _, x := range cands {
			c.Unrepresentable[x.entry.Code] = FieldsOmitMemberOverLimit
		}
		cands = nil
	}
	snap := federation.AssetFieldsSnapshot{Fields: make([]federation.AssetFieldEntry, 0, len(cands))}
	for _, x := range cands {
		snap.Fields = append(snap.Fields, x.entry)
	}
	member, err := snap.MarshalCanonical()
	if err != nil || (len(cands) > 0 && len(member) != size) {
		return nil, fmt.Errorf("assetsend: aa:fields: the captured snapshot is not a valid member: %v", err)
	}
	for _, x := range cands {
		c.Sources = append(c.Sources, x.src)
	}
	c.Member = string(member)
	if len(c.Unrepresentable) == 0 {
		c.Unrepresentable = nil
	}
	if len(c.Withheld) == 0 {
		c.Withheld = nil
	}
	return c, nil
}

// recordedFields is the capture of record, when record is a recognized
// capture of this version (file header): one strict JSON object (no
// repeated name at any depth) with exactly the lower-case keys of an
// AssetFieldsCapture, the optional two included, each of its type.
func recordedFields(record json.RawMessage) (*AssetFieldsCapture, bool) {
	if _, err := federation.Canonicalize(record); err != nil {
		return nil, false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(record, &top); err != nil || top == nil {
		return nil, false
	}
	required := []string{"v", "asset_id", "peer_id", "share_id", "share_activity_id", "owner_user_ref", "sensitivity", "member", "sources"}
	for _, k := range required {
		if _, ok := top[k]; !ok {
			return nil, false
		}
	}
	for k := range top {
		if !slices.Contains(required, k) && k != "unrepresentable" && k != "withheld" {
			return nil, false
		}
	}
	dec := func(k string, into any) bool {
		d := json.NewDecoder(bytes.NewReader(top[k]))
		d.DisallowUnknownFields()
		return d.Decode(into) == nil && !d.More()
	}
	var c AssetFieldsCapture
	var member string
	ok := dec("v", &c.V) && dec("asset_id", &c.AssetID) && dec("peer_id", &c.PeerID) && dec("share_id", &c.ShareID) &&
		dec("share_activity_id", &c.ShareActivityID) && dec("owner_user_ref", &c.OwnerUserRef) &&
		dec("sensitivity", &c.Sensitivity) && dec("member", &member)
	if !ok || c.V != assetFieldsV || c.AssetID == uuid.Nil || c.PeerID == uuid.Nil || c.ShareID == uuid.Nil || c.ShareActivityID == uuid.Nil {
		return nil, false
	}
	c.Member = member
	var srcs []map[string]json.RawMessage
	if json.Unmarshal(top["sources"], &srcs) != nil || srcs == nil {
		return nil, false
	}
	for _, m := range srcs {
		var s AssetFieldSource
		if len(m) != 2 || m["code"] == nil || m["field_id"] == nil ||
			json.Unmarshal(m["code"], &s.Code) != nil || json.Unmarshal(m["field_id"], &s.FieldID) != nil || s.FieldID == uuid.Nil {
			return nil, false
		}
		c.Sources = append(c.Sources, s)
	}
	if c.Sources == nil {
		c.Sources = []AssetFieldSource{}
	}
	return &c, true
}

// AssetFieldsMember is the aa:fields member a recorded capture (record, the
// JSON of an AssetFieldsCapture) sends to peerID for assetID now: exactly
// the recorded member bytes. It is refused whole (AssetFieldsRefusal, which
// is federation.ErrNotFederated) when the record is not a recognized
// capture for this asset and peer, or when its asset, peer, grant or any
// entry's field no longer qualifies (file header); a read error or a
// malformed stored row is returned as an error. record is not modified, and
// nothing is written.
func (s Source) AssetFieldsMember(ctx context.Context, assetID, peerID uuid.UUID, record json.RawMessage) (json.RawMessage, error) {
	c, ok := recordedFields(record)
	if !ok {
		return nil, fieldsRefused(FieldsRefusedRecordInvalid)
	}
	if c.AssetID != assetID || c.PeerID != peerID {
		return nil, fieldsRefused(FieldsRefusedWrongTarget)
	}
	member := []byte(c.Member)
	snap, err := federation.ParseAssetFields(member)
	if err != nil {
		return nil, fieldsRefused(FieldsRefusedRecordInvalid)
	}
	canon, err := snap.MarshalCanonical()
	if err != nil || !bytes.Equal(canon, member) || len(c.Sources) != len(snap.Fields) {
		return nil, fieldsRefused(FieldsRefusedRecordInvalid)
	}
	for i, e := range snap.Fields {
		if c.Sources[i].Code != e.Code {
			return nil, fieldsRefused(FieldsRefusedRecordInvalid)
		}
	}
	err = pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		a, err := readFieldsAuthority(ctx, tx, assetID, peerID,
			pgtype.UUID{Bytes: c.ShareID, Valid: true}, pgtype.UUID{Bytes: c.ShareActivityID, Valid: true})
		if err != nil {
			return err
		}
		if r := a.refusal(c); r != nil {
			return r
		}
		if len(snap.Fields) == 0 {
			return nil
		}
		rows, err := metadata.New(tx).ListSharedFieldSourcesForAsset(ctx, pgtype.UUID{Bytes: assetID, Valid: true})
		if err != nil {
			return fmt.Errorf("assetsend: aa:fields: re-check the shared fields: %w", err)
		}
		byID := make(map[uuid.UUID]metadata.FieldDefinition, len(rows))
		for _, row := range rows {
			byID[uuid.UUID(row.FieldDefinition.ID.Bytes)] = row.FieldDefinition
		}
		for i, e := range snap.Fields {
			def, ok := byID[c.Sources[i].FieldID]
			if !ok {
				return &AssetFieldsRefusal{Reason: FieldsRefusedFieldWithheld, Entry: i}
			}
			if def.Code != e.Code {
				return &AssetFieldsRefusal{Reason: FieldsRefusedFieldChanged, Entry: i}
			}
			d, withheld, err := metadata.DeclarePeerSharedField(def, a.assetType)
			if err != nil {
				return fmt.Errorf("%w: field %s: the stored definition does not decode", ErrAssetFieldsMalformed, c.Sources[i].FieldID)
			}
			if withheld != "" {
				return &AssetFieldsRefusal{Reason: FieldsRefusedFieldWithheld, Entry: i}
			}
			if d.Type != e.Type || d.Schema != e.Schema {
				return &AssetFieldsRefusal{Reason: FieldsRefusedFieldChanged, Entry: i}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.Clone(member)), nil
}
