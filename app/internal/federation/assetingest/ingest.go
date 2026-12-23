// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package assetingest is the receiver core of #1574: it turns one
// version announcement carrying an archival-1 aa:asset member (spec v1
// §17.2), an aa:AssetVersion or a Create of the asset (§17.1, received
// the same way, its signed type kept on its revision), into a received
// asset record whose original files are
// held and verified here (§17.6, §8.5), or into a recorded refusal.
//
// # What a record is
//
// The sender's claims, kept as data and never trusted (the aa:asset
// member, its declared media types, file names, identifications, rights
// and description), plus what THIS instance established: which grant
// authorised it, and that every original file it lists arrived with the
// listed size and checksums. A complete record is held, not shown: no
// assets row is created and nothing reads the tables yet (materialising
// it as a visible asset, with its visibility rules, is a later slice).
//
// # Receive, step by step
//
//  1. Validate, without writing anything: the receiver's own peer row
//     is enabled, connected, and has both archival-1 and
//     original-transfer-1 in its stored intersection
//     (profile_not_negotiated otherwise; §16.2, §16.3). The envelope is
//     aa:AssetVersion, the one activity that requires aa:asset, or a
//     Create carrying it (§17.1);
//     federation.ValidateArchivalMembers checks the member strictly
//     (archival_invalid). Its actor and object are on the peer's own
//     origin and the object is /assets/<uuid> (foreign_origin).
//  2. Bind, in one short transaction serialised per (peer, asset):
//     the same activity finds its own record (a repeated delivery),
//     which must be the identical announcement (activity_conflict
//     otherwise; foreign_signer for another signer). The version is then
//     placed among the versions of the asset this instance holds or is
//     receiving (versions.go, #1575): the same version id and file set is
//     a duplicate; a version id or number already taken by other bytes
//     is version_conflict (§17.2.1, fail closed); an older version than
//     the first one held is version_stale; a later one must follow the
//     version its predecessor names (a lower number, possibly more than
//     one lower, with nothing held between them) and waits, pending, until
//     that version is complete (awaiting_predecessor). A restricted or embargoed tier
//     (sensitivity_refused, §7.5.7.4), a file set over the size budget
//     (too_large) and no live inbound grant for (peer, signer, asset,
//     original) (no_inbound_grant, #1571) are recorded as rejected. Only
//     then is a pending record written with its file set.
//  3. Fetch every distinct original through casfetch, which asks both
//     authorities, streams through the fixity check (at most size + 1
//     bytes) and holds the bytes under an ingest pin. Preservation and
//     access entries are claims only (§8.5 serves the original class;
//     derivatives are #1597).
//  4. Complete, in ONE transaction: the record is locked and still
//     pending, under the asset's lock; no tombstone is kept for the
//     asset; the peer row (FOR SHARE) and the grant (AllowsTx, its row
//     held FOR SHARE) are checked again; a successor's predecessor is
//     still the asset's complete version; every object row is locked and
//     taken off pending GC; the record pins each original and the ingest
//     pins go; the originals are marked verified, the predecessor (if
//     any) becomes superseded, keeping its pins, and the record complete,
//     with the grant's id. The database refuses a commit that leaves a
//     complete or superseded record with an unpinned or unverified
//     original, a superseded one without its successor, or a pending or
//     rejected one holding a pin (migrations 00086, 00092).
//
// # Failure
//
// A final failure (fixity or length mismatch, an origin refusal, no
// grant, a revoke during the transfer, too large) marks the record
// rejected with that reason. A transient one (timeout, transport,
// a 5xx or 429 answer, a lost lease, storage) leaves it pending, due
// again after a capped backoff, up to Config.MaxAttempts, after which it
// is rejected with the last reason. Either way every ingest pin the
// attempt obtained is released, so nothing it fetched stays pinned and
// unpinned bytes go to GC. A crash between fetch and commit leaves
// ingest pins that casfetch.Reconcile releases. A rejected record never
// blocks a new announcement.
//
// # In production
//
// Steps 1 and 2 are Schedule, which the inbox dispatcher calls (through
// Worker.ScheduleAsset) for an aa:AssetVersion from a peer that
// negotiated both profiles; steps 3 and 4 are Process, which the Worker
// runs in the background for every pending record (worker.go). Receive
// is both in one call. A peer reaches it only when both instances
// advertise archival-1 and original-transfer-1 (peer.KnownCapabilities)
// and negotiated them; a complete record is shown only through the
// grant-gated received-asset view (receivedassets).
package assetingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/casfetch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// PinSubjectType is the pin a complete record holds each original under.
const PinSubjectType = "federation_received_asset"

// Record states (federation_received_assets.state).
const (
	StatePending  = "pending"
	StateComplete = "complete"
	StateRejected = "rejected"
	// StateSuperseded (#1575): a complete version a verified successor
	// replaced. It keeps its originals verified and pinned (§17.2.1).
	StateSuperseded = "superseded"
)

// Reasons this package adds to casfetch's (which pass through unchanged).
const (
	ReasonUnsupportedActivity = "unsupported_activity"
	ReasonArchivalInvalid     = "archival_invalid"
	ReasonVersionConflict     = "version_conflict"
	// ReasonVersionUnsupported was every other version id before #1575
	// received later versions. Nothing records it now; stored records
	// keep it.
	ReasonVersionUnsupported = "version_unsupported"
	// ReasonVersionStale (#1575): a version older than the first one this
	// instance holds of the asset. Never received, so no record goes
	// back to an older version.
	ReasonVersionStale = "version_stale"
	// ReasonAwaitingPredecessor (#1575): a successor whose predecessor is
	// not complete here yet (still arriving, or not announced yet). It
	// waits, pending, fetching nothing and using no attempt, until that
	// version completes (which wakes it) or Config.PredecessorWait from
	// received_at runs out (rejected predecessor_missing).
	ReasonAwaitingPredecessor = "awaiting_predecessor"
	ReasonPredecessorMissing  = "predecessor_missing"
	// ReasonMetadataInvalid (#1577): an Update's aa:metadata member, or its
	// placement, does not match asset-metadata-1 (spec v1 §18). A domain
	// reason only: no running inbox status maps to it yet.
	ReasonMetadataInvalid = "metadata_invalid"
	// ReasonFieldsInvalid (#1776): an Update's aa:fields member, or its
	// placement, does not match asset-fields-1 (spec v1 §19). The inbox
	// maps it to its own fields_invalid status.
	ReasonFieldsInvalid = "fields_invalid"
	// ReasonActivityConflict: an activity id already recorded arrived
	// with another actor, object, version, file set or claim. Nothing is
	// written; the record of the first delivery stands.
	ReasonActivityConflict = "activity_conflict"
	// ReasonAwaitingGrant (#1574 slice 3): a pending record no grant yet
	// authorises (neither a peer-wide asset grant nor a peer-wide collection
	// grant whose recorded membership lists the asset), and whose peer has
	// no direct row of the peer-wide asset tuple for it yet. It waits, fetching
	// nothing and using no attempt, until a grant arrives (which wakes it)
	// or Config.GrantWait from received_at runs out (rejected
	// no_inbound_grant). See awaitGrant.
	ReasonAwaitingGrant = "awaiting_grant"
)

// Error is a typed refusal or failure. Retryable means the record (if
// any) is still pending and a later delivery may complete it.
type Error struct {
	Reason    string
	Retryable bool
	Err       error
}

func (e *Error) Error() string {
	s := "assetingest: " + e.Reason
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// ReasonOf returns the typed reason of a Receive error, or "".
func ReasonOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

// Retryable reports whether err left the record pending.
func Retryable(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Retryable
}

// Grants is the receiver's inbound grant record (#1571). The production
// implementation is *inboundgrants.Store.
type Grants interface {
	Allows(ctx context.Context, q inboundgrants.Query) (uuid.UUID, error)
	AllowsTx(ctx context.Context, tx pgx.Tx, q inboundgrants.Query) (uuid.UUID, error)
}

var _ Grants = (*inboundgrants.Store)(nil)

// Fetcher receives one original file. The production implementation is
// *casfetch.Client, wired with casfetch.DatabaseGrants over the same
// inbound grant record.
type Fetcher interface {
	Fetch(ctx context.Context, req casfetch.Request) (*casfetch.Result, error)
}

var _ Fetcher = (*casfetch.Client)(nil)

// Auditor records federation.asset_ingest.* events.
type Auditor interface {
	FederationAssetIngest(ctx context.Context, eventType string, meta map[string]any)
}

// Config bounds one record.
type Config struct {
	// MaxTotalBytes caps the sum of a record's original file sizes
	// (too_large above it). casfetch caps each file on its own.
	MaxTotalBytes int64
	// MaxAttempts is how many fetch attempts a record gets before a
	// transient failure becomes its rejection.
	MaxAttempts int32
	// Lease is how long an attempt holds its record: while it runs, its
	// next_attempt_at is kept this far ahead (Worker heartbeat), so no
	// other worker starts it; a crashed attempt's record is due again
	// once the lease lapses.
	Lease time.Duration
	// RetryBase and RetryMax bound the wait before a transient failure is
	// retried: RetryBase doubled per attempt, at most RetryMax.
	RetryBase time.Duration
	RetryMax  time.Duration
	// GrantWait bounds how long a record announced before its grant waits
	// for it, from received_at (#1574 slice 3, ReasonAwaitingGrant).
	GrantWait time.Duration
	// PredecessorWait bounds how long a successor announced before its
	// predecessor completed waits for it, from received_at (#1575,
	// ReasonAwaitingPredecessor).
	PredecessorWait time.Duration
}

// DefaultConfig returns production bounds.
func DefaultConfig() Config {
	return Config{MaxTotalBytes: 32 << 30, MaxAttempts: 5, Lease: 10 * time.Minute,
		RetryBase: 30 * time.Second, RetryMax: 30 * time.Minute, GrantWait: 24 * time.Hour,
		PredecessorWait: 24 * time.Hour}
}

// Deps wires the service.
type Deps struct {
	Pool    *pgxpool.Pool
	Storage *storage.Service
	Peers   casfetch.PeerLookup
	Grants  Grants
	Fetcher Fetcher
	Audit   Auditor
	Logger  *slog.Logger
	Config  Config
	// AgentVersion is the software version recorded on ledger events
	// (federation_transfer_events.agent_version).
	AgentVersion string
}

// Service receives asset records.
type Service struct {
	d   Deps
	cfg Config
	// Test hooks (export_test.go).
	afterFetch func()
	inComplete func(ctx context.Context, tx pgx.Tx) error
	// inAwait runs inside awaitGrant's transaction, after it found no
	// grant row and before it records the wait.
	inAwait func()
}

// New builds a service. Zero Config fields take DefaultConfig values.
func New(d Deps) *Service {
	cfg := d.Config
	def := DefaultConfig()
	if cfg.MaxTotalBytes <= 0 {
		cfg.MaxTotalBytes = def.MaxTotalBytes
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = def.MaxAttempts
	}
	if cfg.Lease <= 0 {
		cfg.Lease = def.Lease
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = def.RetryBase
	}
	if cfg.RetryMax < cfg.RetryBase {
		cfg.RetryMax = max(def.RetryMax, cfg.RetryBase)
	}
	if cfg.GrantWait <= 0 {
		cfg.GrantWait = def.GrantWait
	}
	if cfg.PredecessorWait <= 0 {
		cfg.PredecessorWait = def.PredecessorWait
	}
	return &Service{d: d, cfg: cfg}
}

// retryDelay is the wait before attempt attempts+1 of a transient
// failure: RetryBase doubled per attempt made, at most RetryMax.
func (s *Service) retryDelay(attempts int32) time.Duration {
	d := s.cfg.RetryBase
	for i := int32(1); i < attempts && d < s.cfg.RetryMax; i++ {
		d *= 2
	}
	return min(d, s.cfg.RetryMax)
}

// Announcement is one received aa:AssetVersion: the authenticated,
// member-validated envelope, the peer it came from, and the local
// identity the files are fetched as. The signer is the recipient the
// grant must cover: a local actor for a grant to that user, or the
// instance for a peer-wide grant (§8.5).
type Announcement struct {
	PeerID   uuid.UUID
	Envelope *federation.Envelope
	Signer   casfetch.Signer
}

// Outcome is what Receive established.
type Outcome struct {
	RecordID  uuid.UUID // uuid.Nil when refused before a record exists
	State     string
	Reason    string
	Duplicate bool // the activity, or the same version and file set, was already recorded
	GrantID   uuid.UUID
}

// file is one validated entry of the announced file set.
type file struct {
	pos       int
	role      string
	hash      string
	size      int64
	checksums []federation.ArchivalChecksum
	mediaType string
	filename  string
}

// announced is a validated announcement.
type announced struct {
	peer          casfetch.Peer
	env           *federation.Envelope
	asset         *federation.ArchivalAsset
	raw           json.RawMessage
	originAssetID uuid.UUID
	files         []file
	originals     []file // distinct originals, by hash
	total         int64
	digest        string
	signer        casfetch.Signer
	// predecessorURI is the version this record must follow (#1575): the
	// version id below it when it was bound as a successor, "" for the
	// first version received of the asset.
	predecessorURI string
}

// record is the stored state Receive works from.
type record struct {
	id       uuid.UUID
	state    string
	reason   string
	attempts int32
	grantID  uuid.UUID
}

// Receive schedules one announcement and runs its first attempt at once
// (see the package header): Schedule, then Process with the delivery's
// own signer. It is idempotent per activity: a repeated delivery returns
// the stored outcome, or resumes a pending record. The production path
// is Schedule from the inbox and Process from the Worker; Receive is
// that path in one call.
func (s *Service) Receive(ctx context.Context, a Announcement) (Outcome, error) {
	out, err := s.Schedule(ctx, a)
	if err != nil || out.State != StatePending {
		return out, err
	}
	res, err := s.process(ctx, out.RecordID, func(keyID, actorURI string) (casfetch.Signer, error) {
		if keyID != a.Signer.KeyID || actorURI != a.Signer.ActorURI {
			return casfetch.Signer{}, errOtherSigner
		}
		return a.Signer, nil
	})
	res.Duplicate = res.Duplicate || out.Duplicate
	return res, err
}

// Schedule validates one announcement and binds it to its record (steps
// 1 and 2 of the package header), without any network transfer. A
// pending outcome means an import is scheduled: the record is the
// durable task, which Process (the Worker) runs. A complete record is
// returned as it is, never fetched again; a refusal is recorded on a
// rejected record where step 2 says so, or returned with no record.
//
// An announcement is an aa:AssetVersion or a Create of an asset (#1574,
// §17.1: a Create carrying aa:asset): the same version announcement,
// received the same way. Its signed type is kept on its revision, so a
// later attempt rebuilds it as the same type (Process) and an activity id
// kept as one type is never taken as the other.
func (s *Service) Schedule(ctx context.Context, a Announcement) (Outcome, error) {
	an, err := s.validate(ctx, a, announcedType(a.Envelope))
	if err != nil {
		meta := map[string]any{"peer_id": a.PeerID.String(), "reason": ReasonOf(err), "error": err.Error()}
		if a.Envelope != nil {
			meta["activity_uri"] = a.Envelope.ID
			meta["origin_asset_uri"] = a.Envelope.Object
		}
		s.audit(ctx, audit.EventFederationAssetIngestRejected, meta)
		return Outcome{State: StateRejected, Reason: ReasonOf(err)}, err
	}
	rec, dup, err := s.bind(ctx, an, initialCandidate(an))
	if err != nil {
		if !Retryable(err) {
			s.auditRecord(ctx, audit.EventFederationAssetIngestRejected, an.ref(), uuid.Nil, ReasonOf(err), map[string]any{"error": err.Error()})
			return Outcome{State: StateRejected, Reason: ReasonOf(err)}, err
		}
		return Outcome{State: StatePending, Reason: ReasonOf(err)}, err
	}
	switch rec.state {
	case StateComplete, StateSuperseded:
		return Outcome{RecordID: rec.id, State: rec.state, Duplicate: dup, GrantID: rec.grantID}, nil
	case StateWithdrawn:
		return Outcome{RecordID: rec.id, State: rec.state, Reason: rec.reason, Duplicate: dup}, &Error{Reason: rec.reason}
	case StateRejected:
		if !dup {
			s.auditRecord(ctx, audit.EventFederationAssetIngestRejected, an.ref(), rec.id, rec.reason, nil)
		}
		return Outcome{RecordID: rec.id, State: rec.state, Reason: rec.reason, Duplicate: dup},
			&Error{Reason: rec.reason}
	}
	return Outcome{RecordID: rec.id, State: StatePending, Duplicate: dup}, nil
}

// --- validate ---------------------------------------------------------------

// validate checks one aa:asset announcement of type want (an
// aa:AssetVersion, or an Update of the asset's flags, update.go) from its
// peer and builds what bind and Process work from.
func (s *Service) validate(ctx context.Context, a Announcement, want federation.ActivityType) (*announced, error) {
	env := a.Envelope
	if env == nil || a.PeerID == uuid.Nil {
		return nil, &Error{Reason: casfetch.ReasonInvalidRequest, Err: errors.New("no envelope or peer")}
	}
	p, err := s.d.Peers.ByID(ctx, a.PeerID)
	if err != nil {
		return nil, &Error{Reason: casfetch.ReasonPeerUnavailable, Err: err}
	}
	if !p.Enabled || !p.Connected {
		return nil, &Error{Reason: casfetch.ReasonPeerUnavailable}
	}
	if !profilesInEffect(p.Capabilities) {
		return nil, &Error{Reason: casfetch.ReasonProfile,
			Err: fmt.Errorf("%w: archival-1 and original-transfer-1 are not both negotiated", federation.ErrProfileNotNegotiated)}
	}
	if env.Type != want {
		return nil, &Error{Reason: ReasonUnsupportedActivity, Err: fmt.Errorf("%s is not received as an asset %s", env.Type, want)}
	}
	if err := federation.ValidateArchivalMembers(env, true); err != nil {
		reason := ReasonArchivalInvalid
		if errors.Is(err, federation.ErrProfileNotNegotiated) {
			reason = casfetch.ReasonProfile
		}
		return nil, &Error{Reason: reason, Err: err}
	}
	raw := env.Extra[federation.MemberArchivalAsset]
	asset, err := federation.ParseArchivalAsset(raw)
	if err != nil {
		return nil, &Error{Reason: ReasonArchivalInvalid, Err: err}
	}
	peerOrigin := federation.OriginOf(p.InstanceURL)
	if peerOrigin == "" || federation.OriginOf(env.Actor) != peerOrigin {
		return nil, &Error{Reason: casfetch.ReasonForeignOrigin, Err: errors.New("the actor is not on the peer's origin")}
	}
	assetID, err := originAssetID(env.Object, peerOrigin)
	if err != nil {
		return nil, &Error{Reason: casfetch.ReasonForeignOrigin, Err: err}
	}
	if a.Signer.KeyID == "" {
		return nil, &Error{Reason: casfetch.ReasonInvalidRequest, Err: errors.New("no signer")}
	}
	an := &announced{peer: p, env: env, asset: asset, raw: raw, originAssetID: assetID, signer: a.Signer}
	seen := map[string]bool{}
	for i, f := range asset.Files {
		// A file is identified by the bare hash of its content URI
		// (§8.5, §17.2.2). Query parameters on that URI are advisory
		// metadata: they never name the file, a destination, a size or a
		// media type. The signed member itself is kept as received (raw).
		hash, err := federation.ArchivalContentHash(f.ContentURI)
		if err != nil {
			return nil, &Error{Reason: ReasonArchivalInvalid, Err: err}
		}
		fl := file{pos: i, role: f.Role, hash: hash, size: *f.Size, checksums: f.Checksums,
			mediaType: f.MediaType, filename: f.OriginalFilename}
		an.files = append(an.files, fl)
		if f.Role == "original" && !seen[hash] {
			seen[hash] = true
			an.originals = append(an.originals, fl)
			an.total += fl.size
		}
	}
	sort.Slice(an.originals, func(i, j int) bool { return an.originals[i].hash < an.originals[j].hash })
	an.digest = fileSetDigest(an.files)
	return an, nil
}

// announcedType is the type Schedule receives an announcement as: a Create
// of an asset as Create, anything else as aa:AssetVersion (validate refuses
// an envelope of another type, unsupported_activity).
func announcedType(env *federation.Envelope) federation.ActivityType {
	if federation.IsAssetCreate(env) {
		return federation.ActivityCreate
	}
	return federation.ActivityAAAssetVersion
}

func profilesInEffect(caps []string) bool {
	return slices.Contains(caps, federation.ProfileArchival1) && slices.Contains(caps, string(peer.CapOriginalTransfer1))
}

// originAssetID returns the asset id of an object URI on peerOrigin of
// the form <origin>/assets/<uuid>, with no query or fragment.
func originAssetID(objectURI, peerOrigin string) (uuid.UUID, error) {
	u, err := url.Parse(objectURI)
	if err != nil || federation.OriginOf(objectURI) != peerOrigin || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return uuid.Nil, errors.New("the asset is not on the peer's own origin")
	}
	rest, ok := strings.CutPrefix(u.Path, "/assets/")
	if !ok {
		return uuid.Nil, errors.New("the object is not an asset URI")
	}
	id, err := uuid.Parse(rest)
	if err != nil || id.String() != rest {
		return uuid.Nil, errors.New("the object is not an asset URI")
	}
	return id, nil
}

// fileSetDigest identifies a version's bytes: each entry's role, hash,
// size and checksums, order-independent. Declared media types and file
// names are claims about the bytes, not the bytes, so they are not part
// of it (§17.2.1: changed bytes make a new version).
func fileSetDigest(files []file) string {
	type entry struct {
		Role      string                        `json:"role"`
		Hash      string                        `json:"hash"`
		Size      int64                         `json:"size"`
		Checksums []federation.ArchivalChecksum `json:"checksums"`
	}
	entries := make([]entry, 0, len(files))
	for _, f := range files {
		cs := slices.Clone(f.checksums)
		sort.Slice(cs, func(i, j int) bool { return cs[i].Algorithm < cs[j].Algorithm })
		entries = append(entries, entry{Role: f.role, Hash: f.hash, Size: f.size, Checksums: cs})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Role != entries[j].Role {
			return entries[i].Role < entries[j].Role
		}
		return entries[i].Hash < entries[j].Hash
	})
	b, _ := json.Marshal(entries)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// --- bind -------------------------------------------------------------------

const recordCols = `id, state, COALESCE(reason, ''), attempts, COALESCE(authorizing_grant_id, '00000000-0000-0000-0000-000000000000'::uuid)`

func scanRecord(row pgx.Row, extra ...any) (record, error) {
	var r record
	err := row.Scan(append([]any{&r.id, &r.state, &r.reason, &r.attempts, &r.grantID}, extra...)...)
	return r, err
}

// bind returns the record this announcement is decided by, writing a
// pending or rejected one when none exists. dup is true when the record
// was already there. init, when the peer negotiated asset-metadata-1, is
// the initial snapshot a new revision of this activity keeps (#1577,
// metadata.go).
func (s *Service) bind(ctx context.Context, an *announced, init *initialCapture) (record, bool, error) {
	var rec record
	var dup bool
	err := pgx.BeginFunc(ctx, s.d.Pool, func(tx pgx.Tx) error {
		// The activity first, then the asset: every caller takes them in
		// this order, so two announcements cannot deadlock. The activity
		// lock serialises deliveries of one activity id whatever object
		// they name; the asset lock serialises announcements of one asset.
		for _, key := range []string{"activity " + an.peer.ID.String() + " " + an.env.ID,
			"asset " + an.peer.ID.String() + " " + an.env.Object} {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 1574))`, key); err != nil {
				return err
			}
		}
		var same bool
		var storedSigner string
		r, err := scanRecord(tx.QueryRow(ctx, `SELECT `+recordCols+`,
			    (actor_uri = $3 AND origin_asset_uri = $4 AND version_uri = $5 AND version_number = $6
			     AND file_set_sha256 = $7 AND sensitivity = $8 AND record = $9::jsonb),
			    signer_key_id
			  FROM federation_received_assets
			 WHERE peer_id = $1 AND activity_uri = $2`,
			an.peer.ID, an.env.ID, an.env.Actor, an.env.Object, an.asset.Version.ID, an.asset.Version.Number,
			an.digest, an.asset.Sensitivity, []byte(an.raw)),
			&same, &storedSigner)
		if err == nil {
			// A redelivery of an activity is the same announcement: same
			// actor, object, version, file set, tier and every aa:asset
			// claim (jsonb equality, so member order and whitespace do
			// not matter), fetched as the same signer. Anything else
			// under that id is refused, and the stored record and its
			// pins are left as they are.
			if !same {
				return &Error{Reason: ReasonActivityConflict, Err: errors.New("the activity id was recorded with another payload")}
			}
			if storedSigner != an.signer.KeyID {
				return &Error{Reason: casfetch.ReasonForeignSigner, Err: errors.New("the activity was recorded for another signer")}
			}
			// #1577: a kept initial snapshot also fixes the published time,
			// to the nanosecond.
			if _, err := keptAnnouncementRevision(ctx, tx, an); err != nil {
				return err
			}
			rec, dup = r, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// An activity id kept as an Update (of the flags, or with metadata,
		// #1577) is not an announcement: refused, and no record is written.
		var asUpdate bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_asset_revisions
			WHERE peer_id = $1 AND activity_uri = $2 AND activity_type = 'Update')`, an.peer.ID, an.env.ID).Scan(&asUpdate); err != nil {
			return err
		}
		if asUpdate {
			return &Error{Reason: ReasonActivityConflict, Err: errors.New("the activity id was recorded as an Update")}
		}
		// #1577: a reannouncement of a held version keeps a revision but no
		// record, so its repeated delivery is found here. One kept with an
		// initial snapshot must be the same activity; one kept without is
		// never given a snapshot later.
		kept, err := keptAnnouncementRevision(ctx, tx, an)
		if err != nil {
			return err
		}
		if kept {
			// A historical delivery: decided as before, and given no
			// snapshot (nor refused for a signature it never needed).
			init = nil
		}
		// #1575: the origin withdrew this asset (§17.3), before or after
		// an earlier announcement. A new announcement of it, delayed or
		// replayed, is refused and never resurrects it; only a redelivery
		// of an activity already recorded (above) finds its record.
		if tomb, err := tombstoneOf(ctx, tx, an.peer.ID, an.env.Object); err != nil {
			return err
		} else if tomb != nil {
			rec, err = s.insert(ctx, tx, an, StateRejected, ReasonWithdrawn)
			return err
		}
		// #1575 (§17.2.1): where this version stands among the versions of
		// the asset held or being received here.
		pl, err := s.place(ctx, tx, an)
		if err != nil {
			return err
		}
		switch {
		case pl.duplicate != nil:
			// A version held here, announced again under a new activity:
			// the same version, and its flags as of that activity (#1575).
			rec, dup = *pl.duplicate, true
			// #1577: a new activity's snapshot of a held version would be
			// current at once, so under asset-metadata-1 it needs a live
			// original grant now (a historical duplicate does not).
			if init != nil {
				if init.err != nil {
					return init.err
				}
				if err := inboundgrants.LockPeerTx(ctx, tx, an.peer.ID); err != nil {
					return err
				}
				if err := recheckMetadataPeer(ctx, tx, an); err != nil {
					return err
				}
				if _, err := s.d.Grants.AllowsTx(ctx, tx, s.grantQuery(an)); err != nil {
					if errors.Is(err, inboundgrants.ErrNoGrant) {
						return &Error{Reason: casfetch.ReasonNoInboundGrant, Err: err}
					}
					return err
				}
			}
			return keepRevision(ctx, tx, an, init)
		case pl.refusal != "":
			rec, err = s.insert(ctx, tx, an, StateRejected, pl.refusal)
			return err
		}
		an.predecessorURI = pl.predecessorURI
		switch {
		case an.asset.Sensitivity != "public" && an.asset.Sensitivity != "team":
			rec, err = s.insert(ctx, tx, an, StateRejected, casfetch.ReasonSensitivity)
			return err
		case an.total > s.cfg.MaxTotalBytes:
			rec, err = s.insert(ctx, tx, an, StateRejected, casfetch.ReasonTooLarge)
			return err
		}
		// The peer's grants cannot change under this decision (the lock
		// ApplyShare holds), so a grant committed meanwhile is either seen
		// here or wakes the record it finds waiting.
		if err := inboundgrants.LockPeerTx(ctx, tx, an.peer.ID); err != nil {
			return err
		}
		// #1577: an announcement that keeps an initial snapshot is decided
		// with the peer as it is now: no silent downgrade to legacy.
		if init != nil {
			if err := recheckMetadataPeer(ctx, tx, an); err != nil {
				return err
			}
		}
		if _, err := s.d.Grants.AllowsTx(ctx, tx, s.grantQuery(an)); err != nil {
			if !errors.Is(err, inboundgrants.ErrNoGrant) {
				return err
			}
			// AllowsTx authorised neither a peer-wide asset grant nor a
			// peer-wide collection grant through a recorded membership.
			// With no direct row of the peer-wide asset tuple for this
			// peer and asset, the aa:Share may not be applied yet (the
			// inbox dispatches the two independently): wait for it. A
			// direct row of that tuple (live without the original,
			// revoked, superseded, expired) is a decision the origin
			// already made: refuse. A grant to one local user, or a direct
			// row of another kind, neither refuses nor ends the wait.
			exists, err := grantRowExists(ctx, tx, an.peer.ID, an.env.Object)
			if err != nil {
				return err
			}
			if !exists {
				rec, err = s.insert(ctx, tx, an, StatePending, ReasonAwaitingGrant)
				if err != nil {
					return err
				}
				if _, err = tx.Exec(ctx, `UPDATE federation_received_assets SET next_attempt_at = `+awaitNextSQL+`
					WHERE id = $1`, rec.id, s.cfg.GrantWait.Seconds()); err != nil {
					return err
				}
				return keepRevision(ctx, tx, an, init)
			}
			rec, err = s.insert(ctx, tx, an, StateRejected, casfetch.ReasonNoInboundGrant)
			return err
		}
		if !pl.predecessorReady {
			rec, err = s.insert(ctx, tx, an, StatePending, ReasonAwaitingPredecessor)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE federation_received_assets SET next_attempt_at = `+awaitNextSQL+`
				WHERE id = $1`, rec.id, s.cfg.PredecessorWait.Seconds()); err != nil {
				return err
			}
			return keepRevision(ctx, tx, an, init)
		}
		if rec, err = s.insert(ctx, tx, an, StatePending, ""); err != nil {
			return err
		}
		return keepRevision(ctx, tx, an, init)
	})
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			return record{}, false, e
		}
		return record{}, false, &Error{Reason: casfetch.ReasonStorage, Retryable: true, Err: err}
	}
	return rec, dup, nil
}

func (s *Service) grantQuery(an *announced) inboundgrants.Query {
	return inboundgrants.Query{PeerID: an.peer.ID, ActorURI: an.signer.ActorURI, ObjectURI: an.env.Object,
		Class: inboundgrants.ClassOriginal}
}

// insert writes the record and its file set.
func (s *Service) insert(ctx context.Context, tx pgx.Tx, an *announced, state, reason string) (record, error) {
	var reasonArg, actorArg *string
	if reason != "" {
		reasonArg = &reason
	}
	if an.signer.ActorURI != "" {
		actorArg = &an.signer.ActorURI
	}
	// A refusal is not a version of the chain: only a pending record names
	// the version it must follow.
	var predArg *string
	if state == StatePending && an.predecessorURI != "" {
		predArg = &an.predecessorURI
	}
	r, err := scanRecord(tx.QueryRow(ctx, `INSERT INTO federation_received_assets
		(peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
		 file_set_sha256, record, sensitivity, signer_key_id, signer_actor_uri, state, reason, predecessor_version_uri)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		RETURNING `+recordCols,
		an.peer.ID, an.env.ID, an.env.Actor, an.env.Object, an.originAssetID, an.asset.Version.ID,
		an.asset.Version.Number, an.digest, []byte(an.raw), an.asset.Sensitivity, an.signer.KeyID, actorArg,
		state, reasonArg, predArg))
	if err != nil {
		return record{}, err
	}
	for _, f := range an.files {
		cs, err := json.Marshal(f.checksums)
		if err != nil {
			return record{}, err
		}
		fstate := "pending"
		if f.role != "original" {
			fstate = "not_transferred"
		}
		var name *string
		if f.filename != "" {
			name = &f.filename
		}
		if _, err := tx.Exec(ctx, `INSERT INTO federation_received_asset_files
			(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type,
			 declared_original_filename, state)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			r.id, f.pos, f.role, f.hash, f.size, cs, f.mediaType, name, fstate); err != nil {
			return record{}, err
		}
	}
	// A record refused as it is bound, or bound to wait for its grant:
	// its ledger row, in the same transaction (#1574 slices 2 and 3).
	switch {
	case state == StateRejected:
		if err := s.writeEvents(ctx, tx, r.id, 0, StateRejected,
			event{typ: EventIngestion, outcome: OutcomeFailure, reason: reason}); err != nil {
			return record{}, err
		}
	case reason == ReasonAwaitingGrant || reason == ReasonAwaitingPredecessor:
		if err := s.writeEvents(ctx, tx, r.id, 0, StatePending,
			event{typ: EventIngestion, outcome: OutcomeWarning, reason: reason}); err != nil {
			return record{}, err
		}
	}
	return r, nil
}

// --- process ----------------------------------------------------------------

// heldPin is an ingest pin an attempt obtained.
type heldPin struct {
	pin  storage.PinRef
	hash string
	size int64
	// basis says where the verified bytes came from (the ledger's
	// observed_basis): received from the origin, or already stored here.
	basis string
	// detected is this instance's identification of the verified bytes
	// (#1574 view: declared vs detected media type).
	detected string
	// geometry is this instance's measurement of the verified bytes'
	// pixel size (#1575, geometry.go); not ok when not measured.
	geometry geometry
	// displayValidated is true when the whole original decoded, here, to
	// exactly that size (#1575, jpeg_display.go); false when it was not
	// validated, which changes nothing else.
	displayValidated bool
}

// DetectedBy names the identification recorded as detected_by.
const DetectedBy = "net/http.DetectContentType"

// identify reads the head of a held original's verified bytes and names
// their media type, and, from the same open, measures the pixel geometry
// of a PNG, JPEG, GIF or WebP original (#1575, probe in geometry.go). The
// sender's declared type is never consulted. The media type is read
// exactly as before (#1574): a failure to read the first 512 bytes is the
// error; any other content is never read past them.
//
// An untransformed JPEG within the display budgets, and within what is
// left of its record's budget, is then decoded from the same open, on
// from the bytes the probe read (jpeg_display.go); validated reports
// whether it decoded to exactly its measured size. Only a cancelled ctx
// makes that step an error.
func (s *Service) identify(ctx context.Context, hash string, size int64, budget *displayBudget) (detected string, g geometry, validated bool, err error) {
	body, _, err := s.d.Storage.Download(ctx, hash, storage.VariantOriginal)
	if err != nil {
		return "", geometry{}, false, err
	}
	defer body.Close()
	detected, g, prefix, err := probe(body)
	if err != nil {
		return "", geometry{}, false, err
	}
	if prefix != nil && displayEligible(detected, g, size) && budget.take(size, int64(g.width)*int64(g.height)) {
		validated, err = validateJPEGDisplay(ctx, prefix, body, size, g)
		if err != nil {
			return "", geometry{}, false, err
		}
	}
	return detected, g, validated, nil
}

var errNotPending = errors.New("assetingest: the record is no longer pending")

// errOtherSigner: Receive's delivery is not the signer the record was
// bound for; the record is left to its own signer.
var errOtherSigner = errors.New("assetingest: not the record's signer")

// SignerResolver returns the local identity a record's files are fetched
// as, from the key id and actor URI it was bound with ("" for the
// instance). An error rejects the record (foreign_signer): nothing is
// fetched as anyone else.
type SignerResolver func(keyID, actorURI string) (casfetch.Signer, error)

// stored is a pending record as bound, the source of every later attempt.
type stored struct {
	ref                 recordRef
	actorURI, digest    string
	record              []byte
	signerKey, signerAs string
	versionNumber       int64
	predecessorURI      string
	// activityType is the announcement's signed type, from its revision
	// (#1574): aa:AssetVersion, or Create for a Create of an asset. A
	// record bound before revisions were kept is an aa:AssetVersion.
	activityType federation.ActivityType
}

// announcement rebuilds the announcement the record was bound from, as the
// type it was signed as.
func (st stored) announcement(signer casfetch.Signer) Announcement {
	return Announcement{PeerID: st.ref.peerID, Signer: signer, Envelope: &federation.Envelope{
		Context: federation.ContextV1, Type: st.activityType, ID: st.ref.activityURI,
		Actor: st.actorURI, Object: st.ref.originAssetURI,
		Extra: map[string]json.RawMessage{federation.MemberArchivalAsset: st.record},
	}}
}

// Process runs one attempt for a pending record (step 3 and 4 of the
// package header): the Worker's entry. The attempt starts from the
// record as bound, never from a later delivery, and checks everything
// again first: the peer row and its profiles, the actor and object
// origins, the aa:asset member, the signer, and the live inbound grant
// (no_inbound_grant, nothing asked of the origin). A record that is no
// longer pending is returned as it is.
func (s *Service) Process(ctx context.Context, id uuid.UUID, signers SignerResolver) (Outcome, error) {
	return s.process(ctx, id, signers)
}

func (s *Service) process(ctx context.Context, id uuid.UUID, signers SignerResolver) (Outcome, error) {
	var st stored
	var activityType string
	// The signed type is the revision's (one per peer and activity, kept in
	// the binding transaction); a record without one predates revisions and
	// is an aa:AssetVersion.
	err := s.d.Pool.QueryRow(ctx, `SELECT a.peer_id, a.activity_uri, a.actor_uri, a.origin_asset_uri, a.version_uri,
		    a.file_set_sha256, a.record, a.signer_key_id, COALESCE(a.signer_actor_uri, ''),
		    a.version_number, COALESCE(a.predecessor_version_uri, ''),
		    COALESCE((SELECT r.activity_type FROM federation_received_asset_revisions r
		               WHERE r.peer_id = a.peer_id AND r.activity_uri = a.activity_uri), $2)
		  FROM federation_received_assets a WHERE a.id = $1 AND a.state = 'pending'`, id, string(federation.ActivityAAAssetVersion)).
		Scan(&st.ref.peerID, &st.ref.activityURI, &st.actorURI, &st.ref.originAssetURI, &st.ref.versionURI,
			&st.digest, &st.record, &st.signerKey, &st.signerAs, &st.versionNumber, &st.predecessorURI, &activityType)
	st.activityType = federation.ActivityType(activityType)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.current(ctx, id)
	}
	if err != nil {
		return Outcome{RecordID: id, State: StatePending}, &Error{Reason: casfetch.ReasonStorage, Retryable: true, Err: err}
	}
	signer, serr := signers(st.signerKey, st.signerAs)
	if errors.Is(serr, errOtherSigner) {
		return s.current(ctx, id)
	}
	// A record whose grant has not arrived waits here, before an attempt
	// is counted and before anything is fetched (#1574 slice 3).
	if serr == nil {
		if out, decided, err := s.awaitGrant(ctx, st, id, signer); decided {
			return out, err
		}
		// A successor fetches nothing until its predecessor is complete
		// here (#1575, versions.go).
		if st.predecessorURI != "" {
			if out, decided, err := s.awaitPredecessor(ctx, st, id); decided {
				return out, err
			}
		}
	}
	// The attempt holds the record for a lease, so no worker starts it
	// meanwhile; the Worker heartbeat keeps the lease while it runs.
	var attempts int32
	err = s.d.Pool.QueryRow(ctx, `UPDATE federation_received_assets
		SET attempts = attempts + 1, next_attempt_at = now() + make_interval(secs => $2), updated_at = now()
		WHERE id = $1 AND state = 'pending' RETURNING attempts`, id, s.cfg.Lease.Seconds()).Scan(&attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.current(ctx, id)
	}
	if err != nil {
		return Outcome{RecordID: id, State: StatePending}, &Error{Reason: casfetch.ReasonStorage, Retryable: true, Err: err}
	}
	if serr != nil {
		return s.fail(ctx, st.ref, id, attempts, casfetch.ReasonForeignSigner, false, serr, nil)
	}
	// The rebuilt announcement keeps its signed type; only the two
	// announcement types are received (anything else is refused here).
	again := st.announcement(signer)
	an, err := s.validate(ctx, again, announcedType(again.Envelope))
	if err != nil {
		reason := ReasonOf(err)
		return s.fail(ctx, st.ref, id, attempts, reason, reason == casfetch.ReasonPeerUnavailable, err, nil)
	}
	if an.digest != st.digest {
		return s.fail(ctx, st.ref, id, attempts, ReasonArchivalInvalid, false, errors.New("the stored file set does not match its digest"), nil)
	}
	an.predecessorURI = st.predecessorURI
	if _, err := s.d.Grants.Allows(ctx, s.grantQuery(an)); err != nil {
		if errors.Is(err, inboundgrants.ErrNoGrant) {
			return s.fail(ctx, st.ref, id, attempts, casfetch.ReasonNoInboundGrant, false, err, nil)
		}
		return s.fail(ctx, st.ref, id, attempts, casfetch.ReasonStorage, true, err, nil)
	}
	return s.transfer(ctx, an, id, attempts)
}

// transfer fetches every original of a started attempt and completes the
// record.
func (s *Service) transfer(ctx context.Context, an *announced, id uuid.UUID, attempts int32) (Outcome, error) {
	var held []heldPin
	release := func() {
		for _, h := range held {
			if err := s.d.Storage.RemovePin(context.WithoutCancel(ctx), h.pin, h.hash); err != nil && s.d.Logger != nil {
				s.d.Logger.WarnContext(ctx, "assetingest: release ingest pin", "hash", h.hash, "error", err)
			}
		}
	}
	for _, f := range an.originals {
		res, err := s.d.Fetcher.Fetch(ctx, casfetch.Request{
			PeerID: an.peer.ID, OriginAssetURI: an.env.Object, AssetID: an.originAssetID,
			SHA256: f.hash, Size: f.size, ContentType: f.mediaType, Checksums: extraChecksums(f.checksums),
			AnnouncedSensitivity: an.asset.Sensitivity, Signer: an.signer,
		})
		if err != nil {
			release()
			return s.fail(ctx, an.ref(), id, attempts, casfetch.ReasonOf(err), retryableFetch(err), err, fileOf(f))
		}
		basis := casfetch.ObservedReceived
		if res.Reused {
			basis = casfetch.ObservedStored
		}
		held = append(held, heldPin{pin: res.Pin, hash: res.Hash, size: res.Size, basis: basis})
	}
	// Identify each verified original from its stored bytes, before the
	// completing transaction writes it (a failure here is a storage
	// failure: retried, and the ingest pins are released). The display
	// validation shares one budget across the record's originals.
	budget := newDisplayBudget()
	for i := range held {
		d, g, v, err := s.identify(ctx, held[i].hash, held[i].size, budget)
		if err != nil {
			release()
			return s.fail(ctx, an.ref(), id, attempts, casfetch.ReasonStorage, true, fmt.Errorf("identify %s: %w", held[i].hash, err), nil)
		}
		held[i].detected, held[i].geometry, held[i].displayValidated = d, g, v
	}
	if s.afterFetch != nil {
		s.afterFetch()
	}
	grantID, superseded, err := s.complete(ctx, an, id, attempts, held)
	release() // the ingest pins: removed in the commit, or released here
	if err != nil {
		var e *Error
		switch {
		case errors.Is(err, errNotPending):
			return s.current(ctx, id)
		case errors.As(err, &e):
			return s.fail(ctx, an.ref(), id, attempts, e.Reason, e.Retryable, err, nil)
		}
		return s.fail(ctx, an.ref(), id, attempts, casfetch.ReasonStorage, true, err, nil)
	}
	meta := map[string]any{"grant_id": grantID.String(), "files": len(an.originals), "version_number": an.asset.Version.Number}
	if superseded != uuid.Nil {
		meta["supersedes"] = superseded.String()
	}
	s.auditRecord(ctx, audit.EventFederationAssetIngestCompleted, an.ref(), id, "", meta)
	return Outcome{RecordID: id, State: StateComplete, GrantID: grantID}, nil
}

func extraChecksums(cs []federation.ArchivalChecksum) []federation.ArchivalChecksum {
	var out []federation.ArchivalChecksum
	for _, c := range cs {
		if c.Algorithm != "sha256" {
			out = append(out, c)
		}
	}
	return out
}

// retryableFetch is true for a casfetch failure a later attempt may not
// repeat: the transfer did not finish, rather than being refused or
// failing verification.
func retryableFetch(err error) bool {
	var e *casfetch.Error
	if !errors.As(err, &e) {
		return true
	}
	switch e.Reason {
	case casfetch.ReasonTimeout, casfetch.ReasonTransport, casfetch.ReasonLeaseLost,
		casfetch.ReasonStorage, casfetch.ReasonPeerUnavailable:
		return true
	case casfetch.ReasonHTTPStatus:
		return e.Status >= 500 || e.Status == 429
	}
	return false
}

// complete records the held originals under the record in one
// transaction, after checking the record, the withdrawal, the peer, the
// grant and (for a successor) the predecessor again. A successor
// becomes the asset's complete version in the same transaction as its
// predecessor becomes superseded; superseded is that predecessor's id.
func (s *Service) complete(ctx context.Context, an *announced, id uuid.UUID, attempts int32, held []heldPin) (grantID, superseded uuid.UUID, err error) {
	err = pgx.BeginFunc(ctx, s.d.Pool, func(tx pgx.Tx) error {
		// The asset's lock first, as bind and Withdraw take it: an
		// announcement, a withdrawal and an activation of one asset never
		// interleave.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 1574))`,
			"asset "+an.peer.ID.String()+" "+an.env.Object); err != nil {
			return err
		}
		var state string
		if err := tx.QueryRow(ctx, `SELECT state FROM federation_received_assets WHERE id = $1 FOR UPDATE`, id).Scan(&state); err != nil {
			return err
		}
		if state != StatePending {
			return errNotPending
		}
		// A withdrawal moves every pending record of the asset out of
		// pending in its own transaction; the kept tombstone is checked too.
		if tomb, err := tombstoneOf(ctx, tx, an.peer.ID, an.env.Object); err != nil {
			return err
		} else if tomb != nil {
			return &Error{Reason: ReasonWithdrawn, Err: errors.New("the origin withdrew the asset")}
		}
		// The receiver's peer record, as it is now (§8.5: re-read as the
		// bytes are recorded).
		var instanceURL, status string
		var enabled bool
		var caps []string
		if err := tx.QueryRow(ctx, `SELECT instance_url, enabled, status,
			    ARRAY(SELECT jsonb_array_elements_text(capabilities))
			  FROM federation_peers WHERE id = $1 FOR SHARE`, an.peer.ID).Scan(&instanceURL, &enabled, &status, &caps); err != nil {
			return &Error{Reason: casfetch.ReasonRevokedDuringFetch, Err: fmt.Errorf("peer: %w", err)}
		}
		if !enabled || status != "connected" || !profilesInEffect(caps) ||
			federation.OriginOf(instanceURL) != federation.OriginOf(an.peer.InstanceURL) {
			return &Error{Reason: casfetch.ReasonRevokedDuringFetch, Err: errors.New("the peer was disabled, disconnected, downgraded or moved")}
		}
		g, err := s.d.Grants.AllowsTx(ctx, tx, s.grantQuery(an))
		if err != nil {
			if errors.Is(err, inboundgrants.ErrNoGrant) {
				return &Error{Reason: casfetch.ReasonRevokedDuringFetch, Err: err}
			}
			return err
		}
		grantID = g
		if an.predecessorURI != "" {
			p, err := lockPredecessor(ctx, tx, an)
			if err != nil {
				return err
			}
			superseded = p
		}
		pin := storage.PinRef{SubjectType: PinSubjectType, SubjectID: id.String()}
		q := storage.New(tx)
		byHash := map[string]heldPin{}
		for _, h := range held {
			byHash[h.hash] = h
		}
		for _, f := range an.originals { // hash order: concurrent commits lock objects alike
			h, ok := byHash[f.hash]
			if !ok || h.size != f.size {
				return &Error{Reason: casfetch.ReasonStorage, Retryable: true, Err: fmt.Errorf("original %s was not held", f.hash)}
			}
			// Lock the object, which must still exist at this size, and
			// take it off any pending GC, before changing its pins.
			tag, err := tx.Exec(ctx, `UPDATE storage_objects SET gc_eligible_at = NULL
				WHERE hash = $1 AND size_bytes = $2`, f.hash, f.size)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return &Error{Reason: casfetch.ReasonStorage, Retryable: true, Err: fmt.Errorf("original %s is no longer stored", f.hash)}
			}
			if err := q.AddPin(ctx, storage.AddPinParams{ObjectHash: f.hash, PinSubjectType: pin.SubjectType, PinSubjectID: pin.SubjectID}); err != nil {
				return err
			}
			if err := q.RemovePin(ctx, storage.RemovePinParams{ObjectHash: f.hash, PinSubjectType: h.pin.SubjectType, PinSubjectID: h.pin.SubjectID}); err != nil {
				return err
			}
		}
		// Verified, with this instance's identification of the bytes, in
		// the same transaction that pins them (migration 00088: a complete
		// record's originals are identified), and with their measured
		// geometry when there is one (00108: set only here, never changed).
		for _, h := range held {
			var w, ht *int
			var by, shown *string
			if h.geometry.ok {
				gw, gh, gb := h.geometry.width, h.geometry.height, GeometryBy
				w, ht, by = &gw, &gh, &gb
				if h.displayValidated {
					dv := DisplayValidatedBy
					shown = &dv
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE federation_received_asset_files
				SET state = 'verified', verified_at = now(), detected_media_type = $3, detected_by = $4,
				    pixel_width = $5, pixel_height = $6, geometry_by = $7, display_validated_by = $8
				WHERE received_asset_id = $1 AND role = 'original' AND object_hash = $2`, id, h.hash, h.detected, DetectedBy, w, ht, by, shown); err != nil {
				return err
			}
		}
		if s.inComplete != nil {
			if err := s.inComplete(ctx, tx); err != nil {
				return err
			}
		}
		// The predecessor first: one complete version per asset
		// (federation_received_assets_current_key).
		var predArg *uuid.UUID
		if superseded != uuid.Nil {
			if _, err := tx.Exec(ctx, `UPDATE federation_received_assets
				SET state = 'superseded', superseded_at = now(), updated_at = now()
				WHERE id = $1`, superseded); err != nil {
				return err
			}
			predArg = &superseded
		}
		if _, err := tx.Exec(ctx, `UPDATE federation_received_assets
			SET state = 'complete', reason = NULL, completed_at = now(), authorizing_grant_id = $2,
			    predecessor_id = $3, updated_at = now()
			WHERE id = $1`, id, grantID, predArg); err != nil {
			return err
		}
		// The successor waiting for this version, if one was announced.
		if err := wakeSuccessor(ctx, tx, an); err != nil {
			return err
		}
		// The ledger (#1574 slice 2), in this transaction: each original's
		// verified size and digest, then the completion.
		evs := make([]event, 0, len(an.originals)+1)
		for _, f := range an.originals {
			h := byHash[f.hash]
			evs = append(evs, event{typ: EventFixityCheck, outcome: OutcomeSuccess, file: fileOf(f),
				observed: &casfetch.Observation{Basis: h.basis, SHA256: h.hash, Size: h.size, HasSize: true}})
		}
		evs = append(evs, event{typ: EventIngestion, outcome: OutcomeSuccess})
		return s.writeEvents(ctx, tx, id, attempts, StateComplete, evs...)
	})
	return grantID, superseded, err
}

// fail records a failed attempt: pending (retryable, attempts left),
// due again after retryDelay, or rejected. An attempt whose own context
// ended (the process is stopping) decides nothing: the record stays
// pending and is due again at once, for the next process. The attempt's
// ingest pins are already released.
func (s *Service) fail(ctx context.Context, ref recordRef, id uuid.UUID, attempts int32, reason string, retryable bool, cause error, at *ledgerFile) (Outcome, error) {
	if reason == "" {
		reason = casfetch.ReasonStorage
	}
	stopping := ctx.Err() != nil
	state := StateRejected
	if stopping || (retryable && attempts < s.cfg.MaxAttempts) {
		state = StatePending
	}
	delay := s.retryDelay(attempts)
	if stopping {
		delay = 0
	}
	// The ledger row says what this attempt saw (#1574 slice 2): a warning
	// while the record stays pending, a failure once it is rejected, with
	// the expected and observed size and digest of a mismatched file. It is
	// written in the same transaction as the state change.
	ev := event{typ: eventTypeOf(reason, at != nil), outcome: OutcomeFailure, reason: reason, detail: cause.Error()}
	if state == StatePending {
		ev.outcome = OutcomeWarning
	}
	if ev.typ != EventIngestion {
		ev.file = at
	}
	if ev.typ == EventFixityCheck {
		var ce *casfetch.Error
		if errors.As(cause, &ce) && ce.Observed != nil {
			ev.observed = ce.Observed
		} else {
			ev.observed = &casfetch.Observation{Basis: casfetch.ObservedUnavailable}
		}
	}
	// Not the attempt's own context: a stopping process still records
	// its deferral.
	wctx := context.WithoutCancel(ctx)
	changed := false
	err := pgx.BeginFunc(wctx, s.d.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(wctx, `UPDATE federation_received_assets
			SET state = $2, reason = $3, next_attempt_at = now() + make_interval(secs => $4), updated_at = now()
			WHERE id = $1 AND state = 'pending'`, id, state, reason, delay.Seconds())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		changed = true
		return s.writeEvents(wctx, tx, id, attempts, state, ev)
	})
	if err != nil {
		return Outcome{RecordID: id, State: StatePending, Reason: reason},
			&Error{Reason: reason, Retryable: true, Err: errors.Join(cause, err)}
	}
	if !changed {
		return s.current(ctx, id)
	}
	auditEvent := audit.EventFederationAssetIngestRejected
	if state == StatePending {
		auditEvent = audit.EventFederationAssetIngestDeferred
	}
	s.auditRecord(ctx, auditEvent, ref, id, reason, map[string]any{"attempts": attempts, "error": cause.Error()})
	return Outcome{RecordID: id, State: state, Reason: reason}, &Error{Reason: reason, Retryable: state == StatePending, Err: cause}
}

// current returns the stored outcome of a record another attempt
// decided.
func (s *Service) current(ctx context.Context, id uuid.UUID) (Outcome, error) {
	r, err := scanRecord(s.d.Pool.QueryRow(ctx, `SELECT `+recordCols+` FROM federation_received_assets WHERE id = $1`, id))
	if err != nil {
		return Outcome{RecordID: id}, &Error{Reason: casfetch.ReasonStorage, Retryable: true, Err: err}
	}
	out := Outcome{RecordID: r.id, State: r.state, Reason: r.reason, Duplicate: true, GrantID: r.grantID}
	switch r.state {
	case StateComplete, StateSuperseded:
		return out, nil
	case StateRejected, StateWithdrawn:
		return out, &Error{Reason: r.reason}
	}
	return out, &Error{Reason: r.reason, Retryable: true}
}

// recordRef identifies a record in its audit events.
type recordRef struct {
	peerID                                  uuid.UUID
	activityURI, originAssetURI, versionURI string
}

func (an *announced) ref() recordRef {
	return recordRef{peerID: an.peer.ID, activityURI: an.env.ID, originAssetURI: an.env.Object, versionURI: an.asset.Version.ID}
}

func (s *Service) auditRecord(ctx context.Context, event string, ref recordRef, id uuid.UUID, reason string, extra map[string]any) {
	meta := map[string]any{
		"peer_id": ref.peerID.String(), "record_id": id.String(), "activity_uri": ref.activityURI,
		"origin_asset_uri": ref.originAssetURI, "version_uri": ref.versionURI,
	}
	if reason != "" {
		meta["reason"] = reason
	}
	for k, v := range extra {
		meta[k] = v
	}
	s.audit(ctx, event, meta)
}

func (s *Service) audit(ctx context.Context, event string, meta map[string]any) {
	if s.d.Audit != nil {
		s.d.Audit.FederationAssetIngest(context.WithoutCancel(ctx), event, meta)
	}
	if s.d.Logger != nil {
		s.d.Logger.InfoContext(ctx, event, "reason", meta["reason"], "record_id", meta["record_id"])
	}
}
