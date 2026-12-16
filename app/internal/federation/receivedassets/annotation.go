// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// A signed-in holder's new canvas annotation of a received asset, sent back
// to the asset's origin (#1578, spec v1 §17.5): the archival-1 aa:Annotation
// carrying a W3C Web Annotation on the origin's canonical IIIF canvas and
// the exact media it was made on (aa:annotationMedia). It is recorded by the
// activities writer in the transaction that authorises it and sent by the
// outbox to the record's own peer only, sealed or not at all, after the
// delivery worker has checked everything again (AnnotationSendCheck). There
// is no local copy. Its author's revision or withdrawal of it is a later
// activity of its own (annotation_lifecycle.go). The user-facing route is
// annotation_http.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/iiif/presentation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// AnnotationInput is what a caller asks to say about a received asset's
// canvas. Nothing in it names the target: the asset, its media, the canvas,
// the peer and the recipient are all bound from the received record.
type AnnotationInput struct {
	// Motivation is commenting (the default), highlighting, describing or
	// tagging.
	Motivation string
	// Text is the plain-text body (surrounding whitespace is dropped),
	// Language its optional BCP 47 tag.
	Text     string
	Language string
	// Region, when set, is a rectangle in the original's pixels; nil is
	// the whole canvas.
	Region *AnnotationRegion
	// Time is a media-fragments time range. Any value is refused: no
	// verified duration is held for a received original yet.
	Time string
}

// AnnotationRegion is an xywh= rectangle in the original's pixels.
type AnnotationRegion struct{ X, Y, W, H int64 }

var (
	// ErrAnnotationUnauthenticated: no signed-in caller.
	ErrAnnotationUnauthenticated = errors.New("receivedassets: annotation: authentication required")
	// ErrAnnotationForbidden: the caller lacks posts.comment (or
	// system.admin).
	ErrAnnotationForbidden = errors.New("receivedassets: annotation: posts.comment capability required")
	// ErrAnnotationNotFound is the one opaque refusal for every reason the
	// record cannot be annotated by this caller now: not viewable, no live
	// direct grant at annotate scope or above, the peer unusable or
	// without archival-1, the media not the current complete verified
	// original, its identity ambiguous, or mature content the caller may
	// not see. Nothing is recorded.
	ErrAnnotationNotFound = errors.New("receivedassets: annotation: received asset not found")
	// ErrAnnotationInvalid: the request itself cannot be sent (no text, an
	// unknown motivation, a time selector, a region outside the
	// original's measured size or on an unmeasured original). Nothing is
	// recorded.
	ErrAnnotationInvalid = errors.New("receivedassets: annotation: invalid annotation")
)

// AnnotationMatureKey is the local payload key recording whether the asset
// was mature when the annotation was authorised (the caller was then
// checked against it). Never projected onto the wire.
const AnnotationMatureKey = "target_mature"

// AnnotationTarget is a received asset a caller may annotate now, bound
// from the record: its Like target (peer, origin asset URI, announcing
// actor) and the exact media an annotation is made on.
type AnnotationTarget struct {
	LikeTarget
	// originBase is the origin's base URL, originAssetID the asset's id
	// there: the canonical canvas is built from them.
	originBase    string
	originAssetID uuid.UUID
	versionURI    string
	versionNumber int64
	originalHash  string
	// width and height are this instance's measurement of the verified
	// original (nil when unmeasured); a region must lie inside them.
	width, height *int32
	mature        bool
}

// annotationFactsSQL reads, for record $1, what an annotation's binding
// needs: the origin asset id, the signed version, the peer's usability with
// archival-1, how many originals the record lists, its one original (by
// position) with its state, hash and measured size, whether the asset is
// mature now (the newest flags revision from the peer, else the record's own
// claim), and whether a tombstone of it is held.
const annotationFactsSQL = `SELECT r.origin_asset_id, r.version_uri, r.version_number, r.state, r.sensitivity,
	       (p.enabled AND p.status = 'connected' AND p.capabilities ? 'archival-1'),
	       (SELECT count(*) FROM federation_received_asset_files f WHERE f.received_asset_id = r.id AND f.role = 'original'),
	       o.object_hash, o.state, o.pixel_width, o.pixel_height,
	       COALESCE((SELECT v.mature FROM federation_received_asset_revisions v
	                  WHERE v.peer_id = r.peer_id AND v.origin_asset_uri = r.origin_asset_uri
	                  ORDER BY v.published DESC, v.activity_uri DESC LIMIT 1),
	                r.record->'mature' = 'true'::jsonb, FALSE),
	       NOT ` + noTombstoneSQL + `
	  FROM federation_received_assets r
	  JOIN federation_peers p ON p.id = r.peer_id
	  LEFT JOIN LATERAL (SELECT f.object_hash, f.state, f.pixel_width, f.pixel_height FROM federation_received_asset_files f
	                      WHERE f.received_asset_id = r.id AND f.role = 'original' ORDER BY f.position LIMIT 1) o ON TRUE
	 WHERE r.id = $1`

// bindMedia reads record id's media facts inside tx and binds them onto t,
// the record's target as the viewing rule read it. ok false, failing
// closed, unless the record is complete at a held tier (public or team), its
// peer is enabled and connected with archival-1, no tombstone of it is
// held, it lists exactly one original and that original is verified with a
// bare sha256, its signed version is exactly the asset's URI, /versions/ and
// its number, and that asset URI is exactly the origin's base URL, /assets/
// and the asset's id.
func bindMedia(ctx context.Context, tx pgx.Tx, id uuid.UUID, t LikeTarget) (AnnotationTarget, bool, error) {
	a := AnnotationTarget{LikeTarget: t}
	var state, sensitivity string
	var usable, tombstoned bool
	var originals int64
	var hash, fileState *string
	err := tx.QueryRow(ctx, annotationFactsSQL, id).Scan(&a.originAssetID, &a.versionURI, &a.versionNumber, &state, &sensitivity,
		&usable, &originals, &hash, &fileState, &a.width, &a.height, &a.mature, &tombstoned)
	if errors.Is(err, pgx.ErrNoRows) {
		return AnnotationTarget{}, false, nil
	}
	if err != nil {
		return AnnotationTarget{}, false, fmt.Errorf("receivedassets: annotation media: %w", err)
	}
	if state != "complete" || (sensitivity != "public" && sensitivity != "team") || !usable || tombstoned ||
		originals != 1 || hash == nil || fileState == nil || *fileState != "verified" || !sha256Hex(*hash) {
		return AnnotationTarget{}, false, nil
	}
	a.originalHash = *hash
	base := federation.OriginOf(t.OriginAssetURI)
	if base == "" || t.OriginAssetURI != base+"/assets/"+a.originAssetID.String() ||
		a.versionNumber < 1 || a.versionURI != t.OriginAssetURI+"/versions/"+strconv.FormatInt(a.versionNumber, 10) {
		return AnnotationTarget{}, false, nil
	}
	a.originBase = base
	return a, true, nil
}

func sha256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// AuthorizeAnnotation decides, inside tx (the transaction that records the
// annotation), whether caller may annotate received record id now, and
// binds the annotation's target and media from the record.
//
// It takes the locks AuthorizeLike and AuthorizeComment take, in the same
// order (lockViewable: the peer, every grant of the asset from it, the
// record FOR SHARE, then the viewing rule again), and decides over only the
// grant rows it holds (heldScope): one must be live, direct, unexpired by
// clock_timestamp(), cover the caller (peer-wide or bound to the caller)
// and be at annotate scope or above (annotate or remix). The record, its
// announcing actor and the peer must share one origin and that actor be a
// canonical actor of it (boundToItsOrigin). Then the media is bound
// (bindMedia), and mature content is refused unless the caller may see it
// (visibility.MatureItemVisible, with the request's viewer; never the
// owner path, the asset is not the caller's). ok false for every refusal.
func AuthorizeAnnotation(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID, viewer visibility.MatureViewer, admin bool) (AnnotationTarget, bool, error) {
	t, held, instanceURL, ok, err := lockViewable(ctx, tx, caller, id)
	if err != nil || !ok {
		return AnnotationTarget{}, false, err
	}
	live, _, annotate, err := heldScope(ctx, tx, t, caller, held)
	if err != nil {
		return AnnotationTarget{}, false, err
	}
	if !live || !annotate || !boundToItsOrigin(t, instanceURL) {
		return AnnotationTarget{}, false, nil
	}
	a, ok, err := bindMedia(ctx, tx, id, t)
	if err != nil || !ok {
		return AnnotationTarget{}, false, err
	}
	if !visibility.MatureItemVisible(viewer, a.mature, false, admin) {
		return AnnotationTarget{}, false, nil
	}
	return a, true, nil
}

// ReadableAnnotationTarget is AuthorizeAnnotation for a read, inside a
// read-only transaction (#1578, the detail's can_annotate): the same record,
// rule and binding, taking no lock. The record must be viewable by caller
// now; one of the direct asset grants of it from its peer must be live,
// cover the caller (peer-wide or bound to the caller), be unexpired by
// clock_timestamp() and be at annotate scope or above; the record, its
// announcing actor and the peer share one origin and the actor is canonical
// (boundToItsOrigin); the media binds (bindMedia); and mature content is
// refused unless viewer may see it. ok false for every refusal. Its answer
// holds for the transaction's snapshot; anything recorded uses
// AuthorizeAnnotation.
func ReadableAnnotationTarget(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID, viewer visibility.MatureViewer, admin bool) (AnnotationTarget, bool, error) {
	if caller <= 0 {
		return AnnotationTarget{}, false, nil
	}
	t, ok, err := readViewable(ctx, tx, caller, id)
	if err != nil || !ok {
		return AnnotationTarget{}, false, err
	}
	var instanceURL string
	var annotate bool
	err = tx.QueryRow(ctx, `SELECT p.instance_url, EXISTS (SELECT 1 FROM federation_inbound_grants g
		         WHERE g.peer_id = $1 AND g.object_kind = 'asset' AND g.object_uri = $2 AND g.state = 'live'
		           AND (g.expires_at IS NULL OR g.expires_at > clock_timestamp())
		           AND ((g.recipient_user_ref IS NULL AND g.target_user_uri IS NULL) OR g.recipient_user_ref = $3)
		           AND g.scope IN ('annotate', 'remix'))
		  FROM federation_peers p WHERE p.id = $1`, t.PeerID, t.OriginAssetURI, caller).Scan(&instanceURL, &annotate)
	if errors.Is(err, pgx.ErrNoRows) {
		return AnnotationTarget{}, false, nil
	}
	if err != nil {
		return AnnotationTarget{}, false, fmt.Errorf("receivedassets: readable annotation target: %w", err)
	}
	if !annotate || !boundToItsOrigin(t, instanceURL) {
		return AnnotationTarget{}, false, nil
	}
	a, ok, err := bindMedia(ctx, tx, id, t)
	if err != nil || !ok {
		return AnnotationTarget{}, false, err
	}
	if !visibility.MatureItemVisible(viewer, a.mature, false, admin) {
		return AnnotationTarget{}, false, nil
	}
	return a, true, nil
}

// annotationBody is a request validated without the record.
type annotationBody struct {
	motivation, text, language string
	region                     *AnnotationRegion
}

// normalized validates in without the record: no time selector, a known
// motivation (commenting by default), a non-empty text, a region of
// positive size at non-negative offsets.
func (in AnnotationInput) normalized() (annotationBody, error) {
	if in.Time != "" {
		return annotationBody{}, fmt.Errorf("%w: a time selector is not sent (no verified duration)", ErrAnnotationInvalid)
	}
	b := annotationBody{motivation: in.Motivation, text: strings.TrimSpace(in.Text), language: in.Language, region: in.Region}
	if b.motivation == "" {
		b.motivation = "commenting"
	}
	switch b.motivation {
	case "commenting", "highlighting", "describing", "tagging":
	default:
		return annotationBody{}, fmt.Errorf("%w: unknown motivation", ErrAnnotationInvalid)
	}
	if b.text == "" {
		return annotationBody{}, fmt.Errorf("%w: no text", ErrAnnotationInvalid)
	}
	if r := b.region; r != nil && (r.X < 0 || r.Y < 0 || r.W <= 0 || r.H <= 0) {
		return annotationBody{}, fmt.Errorf("%w: a region needs non-negative offsets and a positive size", ErrAnnotationInvalid)
	}
	return b, nil
}

// canvas is the origin's canonical canvas of the asset, as its IIIF
// manifest names it (presentation.AssetCanvasURI on the origin's base).
func (a AnnotationTarget) canvas() string {
	return presentation.AssetCanvasURI(a.originBase, a.originAssetID)
}

// members builds the aa:annotation and aa:annotationMedia for body on a.
// A region must lie inside the verified original's measured size; an
// unmeasured original takes only a whole-canvas annotation
// (ErrAnnotationInvalid). Both members are then held to the receiver's own
// pure checks (§17.5: the annotation, the media against the asset URI, and
// the pair on an aa:Annotation of that asset); a binding that fails them is
// a record this instance cannot vouch for (ErrAnnotationNotFound).
func (a AnnotationTarget) members(b annotationBody) (annotation, media json.RawMessage, err error) {
	ann := federation.ArchivalAnnotation{
		Type:       "Annotation",
		Motivation: b.motivation,
		Body:       federation.ArchivalAnnotationBody{Type: "TextualBody", Value: b.text, Format: "text/plain", Language: b.language},
		Target:     federation.ArchivalAnnotationTarget{Source: a.canvas()},
	}
	if r := b.region; r != nil {
		if a.width == nil || a.height == nil || *a.width <= 0 || *a.height <= 0 {
			return nil, nil, fmt.Errorf("%w: a region needs the original's measured size", ErrAnnotationInvalid)
		}
		if r.X+r.W > int64(*a.width) || r.Y+r.H > int64(*a.height) {
			return nil, nil, fmt.Errorf("%w: the region lies outside the original", ErrAnnotationInvalid)
		}
		ann.Target.Selector = &federation.ArchivalAnnotationSelector{
			Type:       "FragmentSelector",
			ConformsTo: "http://www.w3.org/TR/media-frags/",
			Value:      "xywh=" + strconv.FormatInt(r.X, 10) + "," + strconv.FormatInt(r.Y, 10) + "," + strconv.FormatInt(r.W, 10) + "," + strconv.FormatInt(r.H, 10),
		}
	}
	if annotation, err = json.Marshal(ann); err != nil {
		return nil, nil, err
	}
	if _, err := federation.ParseArchivalAnnotation(annotation); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrAnnotationInvalid, err)
	}
	if media, err = json.Marshal(map[string]string{"version": a.versionURI, "contentUri": "cas://" + a.originalHash}); err != nil {
		return nil, nil, err
	}
	n, h, err := federation.ParseArchivalAnnotationMedia(media, a.OriginAssetURI)
	if err != nil || n != a.versionNumber || h != a.originalHash {
		return nil, nil, ErrAnnotationNotFound
	}
	if err := federation.ValidateArchivalMembers(&federation.Envelope{Type: federation.ActivityAAAnnotation, Object: a.OriginAssetURI,
		Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotation: annotation, federation.MemberArchivalAnnotationMedia: media}}, true); err != nil {
		return nil, nil, ErrAnnotationNotFound
	}
	return annotation, media, nil
}

// AnnotateReceivedAsset records the signed-in caller's new canvas
// annotation of the asset received record id is a version of and leaves it
// to the outbox to send to the record's own peer (#1578). It answers the
// activity's id.
//
// The gate order is CreateReceivedAssetComment's: ErrAnnotationUnauthenticated,
// ErrAnnotationForbidden without posts.comment (or system.admin), the
// request's own checks (ErrAnnotationInvalid), then, in the recording
// transaction, AuthorizeAnnotation (ErrAnnotationNotFound for every
// refusal) and the members (ErrAnnotationInvalid for a region the
// original's measured size does not hold). The author is the session's
// user, as this instance's canonical actor; the asset, its exact version and
// original, the canvas, the peer and the recipient are the record's.
//
// The activity is emit.ReceivedAssetAnnotation: object the asset's URI on
// its origin (kind asset, no local id: the dispatcher stamps it unresolved,
// so the delivery worker seals it to the recipient or refuses it), `to` the
// record's announcing actor, target_peer_id the record's peer, and the two
// members recorded once, sent unchanged on every attempt of its one id. The
// outbox queues it for that peer only while it is enabled, connected, the
// asset's origin and has archival-1, and a live direct grant from it covers
// the caller at annotate scope or above (outbox Resolver), and the delivery
// worker checks the record, grant and media again before every attempt
// (AnnotationSendCheck).
func (h *Handler) AnnotateReceivedAsset(ctx context.Context, id uuid.UUID, in AnnotationInput) (string, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return "", ErrAnnotationUnauthenticated
	}
	admin := caller.Can(capSystemAdmin)
	if !caller.Can(capPostsComment) && !admin {
		return "", ErrAnnotationForbidden
	}
	body, err := in.normalized()
	if err != nil {
		return "", err
	}
	if h.Activities == nil || h.SiteBaseURL == nil {
		return "", errRecorderNotWired
	}
	base := h.SiteBaseURL(ctx)
	if base == "" {
		return "", errNoBaseURL
	}
	viewer := visibility.MatureFromContext(ctx)
	var uri string
	var refusal error
	err = h.Activities.WithEmissionFn(ctx, func(tx pgx.Tx) (activities.EmissionInput, error) {
		target, ok, err := AuthorizeAnnotation(ctx, tx, caller.UserRef, id, viewer, admin)
		if err != nil {
			return activities.EmissionInput{}, err
		}
		if !ok {
			refusal = ErrAnnotationNotFound
			return activities.EmissionInput{}, refusal
		}
		annotation, media, err := target.members(body)
		if err != nil {
			refusal = err
			return activities.EmissionInput{}, err
		}
		em := emit.ReceivedAssetAnnotation(emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base},
			emit.ReceivedAssetAnnotationRef{
				ReceivedAssetID: id.String(),
				OriginAssetURI:  target.OriginAssetURI,
				OwnerPeerID:     target.PeerID.String(),
				OwnerActorURI:   target.RecipientURI,
				Annotation:      annotation,
				Media:           media,
			})
		em.Activity.Payload[AnnotationMatureKey] = target.mature
		uri = em.Activity.ActivityURI
		return activities.EmissionInput{Activity: em.Activity}, nil
	})
	if refusal != nil {
		return "", refusal
	}
	if err != nil {
		return "", err
	}
	return uri, nil
}

// AnnotationSendCheck checks a holder's canvas annotation, or its author's
// revision or withdrawal of one, again before each delivery attempt
// (#1578), in its own read-only snapshot: the delivery worker's
// outbox.CanvasAnnotationCheckFunc. A record moved on, access tightened, a
// grant ended or the annotation withdrawn after the activity was queued
// refuses the attempt for good (federation.ErrNotFederated); a revision
// whose create is still queued to that recipient waits for it
// (federation.ErrWaitingForDelivery, no attempt counted). Nothing is
// rebuilt from the record now, so an attempt is either the recorded
// activity and binding, still current, or nothing.
type AnnotationSendCheck struct{ Pool *pgxpool.Pool }

// annotationRecord is the local record of a canvas annotation, as the
// emitter wrote it.
type annotationRecord struct {
	TargetURI    string          `json:"target_uri"`
	TargetPeerID string          `json:"target_peer_id"`
	ReceivedID   string          `json:"target_received_asset_id"` // emit.ReceivedAssetIDKey
	Mature       *bool           `json:"target_mature"`            // AnnotationMatureKey
	Annotation   json.RawMessage `json:"canvas_annotation"`        // federation.CanvasAnnotationMemberKey
	Media        json.RawMessage `json:"canvas_annotation_media"`  // federation.CanvasAnnotationMediaKey
	Change       json.RawMessage `json:"canvas_annotation_change"` // federation.CanvasAnnotationChangeKey
}

// Check refuses unless all of these hold now, for the attempt to peerID of
// the activity activityURI by actorUserRef (actorURI), of object, to `to`,
// recorded with payload:
//
//   - the record names this peer, this object and the received record, and
//     the activity has exactly one recipient;
//   - the author is a local user whose canonical actor is actorURI;
//   - no withdrawal of the annotation (this create, or the create a
//     revision names) is recorded by its author, unless this activity is
//     that withdrawal: a withdrawal is terminal to the sender, and nothing
//     queued before it is sent after it;
//   - for a revision or a withdrawal: the create it names is the author's
//     own recorded create of the same received record, peer, object,
//     recipient and media (readOwnCreate), and that create has a delivery
//     row to exactly this peer and recipient (a create never queued there
//     refuses it);
//   - for a revision: that create's delivery was admitted (sent); while it
//     is still queued the attempt waits (federation.ErrWaitingForDelivery),
//     and a create given up refuses it;
//   - for a withdrawal, the delivery row is enough, in any state: a local
//     row that is queued or failed is not evidence that the origin did not
//     apply the create (an acknowledgment can be lost after the origin kept
//     it), so the author's withdrawal is sent to that exact peer and
//     recipient. Where the create never arrived, the origin keeps at most a
//     marker for a withdrawal it could have accepted, or refuses it under its
//     own rules, and the create itself is never sent after the withdrawal;
//   - for a withdrawal, only: the peer enabled, connected and holding
//     archival-1, the object and the recipient on its origin, the recipient
//     a canonical actor there; no grant, viewable record or current media
//     (an author's withdrawal goes to the create's recipient even when the
//     author can no longer see the asset);
//
// and, for a create or a revision:
//
//   - the received record is viewable by the author (ViewableSQL), its
//     announcing actor is that one recipient and a canonical actor of the
//     peer's origin, and a live, direct, unexpired grant of the asset from
//     its peer covers the author at annotate scope or above;
//   - the media is bound as it was (bindMedia): complete, the same signed
//     version and number, the one verified original with the same hash, the
//     peer enabled, connected and with archival-1, no tombstone;
//   - the recorded annotation targets the canonical canvas of that asset,
//     and a region still lies inside the original's measured size;
//   - the asset is not mature now unless it was when the author was checked.
//
// A database error is returned as is (a transient failure: retried).
func (s AnnotationSendCheck) Check(ctx context.Context, peerID uuid.UUID, activityURI string, actorUserRef *int64, actorURI, object string, to []string, payload []byte) error {
	refuse := func(why string) error {
		return fmt.Errorf("%w: canvas annotation: %s", federation.ErrNotFederated, why)
	}
	var rec annotationRecord
	if err := json.Unmarshal(payload, &rec); err != nil {
		return refuse("the local record is not an object")
	}
	id, err := uuid.Parse(rec.ReceivedID)
	if err != nil || rec.TargetPeerID != peerID.String() || rec.TargetURI == "" || rec.TargetURI != object || len(to) != 1 ||
		actorUserRef == nil || *actorUserRef <= 0 || rec.Mature == nil {
		return refuse("the record does not name this peer, object, received record and one recipient")
	}
	number, hash, err := federation.ParseArchivalAnnotationMedia(rec.Media, object)
	if err != nil {
		return refuse("the recorded media")
	}
	change, isChange, err := federation.LocalAnnotationChange(payload, actorURI, activityURI)
	if err != nil {
		return refuse("the recorded change")
	}
	withdrawal := isChange && change.Operation == federation.AnnotationChangeWithdraw
	var ann *federation.ArchivalAnnotation
	if withdrawal {
		if rec.Annotation != nil {
			return refuse("a withdrawal's record holds a body")
		}
	} else if ann, err = federation.ParseArchivalAnnotation(rec.Annotation); err != nil {
		return refuse("the recorded annotation")
	}
	create := activityURI
	if isChange {
		create = change.Create
	}
	caller := *actorUserRef
	var refusal error
	err = pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var username string
		if err := tx.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, caller).Scan(&username); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				refusal = refuse("the author is gone")
				return nil
			}
			return err
		}
		if !strings.HasSuffix(actorURI, "/users/"+username) || federation.OriginOf(actorURI)+"/users/"+username != actorURI {
			refusal = refuse("the author is not the activity's actor")
			return nil
		}
		if !withdrawal {
			changes, err := recordedChanges(ctx, tx, caller, create)
			if err != nil {
				return err
			}
			if _, w := latestOf(changes); w != nil {
				refusal = refuse("the annotation is withdrawn by its author")
				return nil
			}
		}
		if isChange {
			c, ok, err := readOwnCreate(ctx, tx, caller, actorURI, create, id, false)
			if err != nil {
				return err
			}
			cn, ch, cerr := federation.ParseArchivalAnnotationMedia(c.media, object)
			if !ok || c.peerID != peerID || c.object != object || c.recipient != to[0] || cerr != nil || cn != number || ch != hash {
				refusal = refuse("the change does not name the author's own create of this record, peer, recipient and media")
				return nil
			}
			var status string
			err = tx.QueryRow(ctx, `SELECT o.status FROM federation_outbox o
				 WHERE o.activity_id = $1 AND o.peer_id = $2 AND o.target_user_url = $3
				 ORDER BY (o.status = 'sent') DESC, (o.status = 'queued') DESC LIMIT 1`, c.id, peerID, to[0]).Scan(&status)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				refusal = refuse("the create was never queued to this recipient")
				return nil
			case err != nil:
				return err
			case withdrawal:
				// The exact delivery association is enough (above): a queued
				// or failed row can hide a create the origin applied.
			case status == "queued":
				refusal = fmt.Errorf("%w: canvas annotation: the create is not yet delivered", federation.ErrWaitingForDelivery)
				return nil
			case status != "sent":
				refusal = refuse("the create was not delivered (" + status + ")")
				return nil
			}
		}
		if withdrawal {
			var instanceURL string
			var usable bool
			err := tx.QueryRow(ctx, `SELECT instance_url, (enabled AND status = 'connected' AND capabilities ? $2)
				  FROM federation_peers WHERE id = $1`, peerID, federation.ProfileArchival1).Scan(&instanceURL, &usable)
			if errors.Is(err, pgx.ErrNoRows) {
				refusal = refuse("the peer is gone")
				return nil
			}
			if err != nil {
				return err
			}
			origin := federation.OriginOf(instanceURL)
			if _, canonical := federation.LocalUsername(to[0], origin); !usable || origin == "" || federation.OriginOf(object) != origin || !canonical {
				refusal = refuse("the peer is not enabled and connected with archival-1, or the recipient is not its own")
				return nil
			}
			return nil
		}
		t, ok, err := readViewable(ctx, tx, caller, id)
		if err != nil {
			return err
		}
		if !ok || t.PeerID != peerID || t.OriginAssetURI != object || t.RecipientURI != to[0] {
			refusal = refuse("the received record is not viewable by the author, or names another peer, asset or recipient")
			return nil
		}
		var instanceURL string
		var annotate bool
		if err := tx.QueryRow(ctx, `SELECT p.instance_url, EXISTS (SELECT 1 FROM federation_inbound_grants g
			         WHERE g.peer_id = $1 AND g.object_kind = 'asset' AND g.object_uri = $2 AND g.state = 'live'
			           AND (g.expires_at IS NULL OR g.expires_at > clock_timestamp())
			           AND ((g.recipient_user_ref IS NULL AND g.target_user_uri IS NULL) OR g.recipient_user_ref = $3)
			           AND g.scope IN ('annotate', 'remix'))
			  FROM federation_peers p WHERE p.id = $1`, peerID, object, caller).Scan(&instanceURL, &annotate); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				refusal = refuse("the peer is gone")
				return nil
			}
			return err
		}
		if !annotate || !boundToItsOrigin(t, instanceURL) {
			refusal = refuse("no live direct grant at annotate scope covers the author, or the recipient is not the origin's")
			return nil
		}
		a, ok, err := bindMedia(ctx, tx, id, t)
		if err != nil {
			return err
		}
		if !ok || a.versionNumber != number || a.originalHash != hash {
			refusal = refuse("the media is no longer the record's current complete verified original")
			return nil
		}
		if ann.Target.Source != a.canvas() {
			refusal = refuse("the annotation is not on the asset's canonical canvas")
			return nil
		}
		if sel := ann.Target.Selector; sel != nil {
			if !strings.HasPrefix(sel.Value, "xywh=") || !insideRegion(sel.Value, a.width, a.height) {
				refusal = refuse("the region is not inside the original's measured size")
				return nil
			}
		}
		if a.mature && !*rec.Mature {
			refusal = refuse("the asset became mature after the author was checked")
			return nil
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("receivedassets: annotation send check: %w", err)
	}
	return refusal
}

// insideRegion reports whether an xywh=x,y,w,h value lies inside a
// measured width and height (false when either is unknown).
func insideRegion(value string, width, height *int32) bool {
	if width == nil || height == nil {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(value, "xywh="), ",")
	if len(parts) != 4 {
		return false
	}
	var n [4]int64
	for i, p := range parts {
		v, err := strconv.ParseInt(p, 10, 64)
		if err != nil || v < 0 {
			return false
		}
		n[i] = v
	}
	return n[2] > 0 && n[3] > 0 && n[0]+n[2] <= int64(*width) && n[1]+n[3] <= int64(*height)
}
