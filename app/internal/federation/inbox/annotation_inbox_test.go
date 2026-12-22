// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578: an aa:Annotation reaches the annotation receiver through the real
// dispatcher, sealed (decrypted with the recipient's key, then its members
// checked on the verified plaintext) or plain, only from a peer with
// archival-1; a member that does not fit §17.5, or the wrong profile, is
// refused before the receiver runs. The receiver itself
// (annotations.Service) is tested against PostgreSQL in its own package.

package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/annotations"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// recordingAnnotations is an AnnotationReceiver that keeps what it was
// given and answers status, err.
type recordingAnnotations struct {
	mu     sync.Mutex
	envs   []*federation.Envelope
	status federation.InboxStatus
	err    error
}

func (r *recordingAnnotations) ApplyAnnotation(_ context.Context, _ uuid.UUID, env *federation.Envelope) (federation.InboxStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.envs = append(r.envs, env)
	return r.status, r.err
}

func (r *recordingAnnotations) calls() []*federation.Envelope {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*federation.Envelope(nil), r.envs...)
}

// annotationDispatcher is newDecryptFx's dispatcher with the real
// AnnotationHandler over recv, for a peer holding caps.
func annotationDispatcher(t *testing.T, fx *decryptFx, caps []string, recv inbox.AnnotationReceiver) *inbox.Dispatcher {
	t.Helper()
	var d *inbox.Dispatcher
	handler := func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, url string, row inbox.FederationInbox) (inbox.DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		return inbox.AnnotationHandler(d)(ctx, env, peerID, url, row)
	}
	d = inbox.NewDispatcher(
		inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5},
		inbox.New(fx.pool),
		func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
			return inbox.PeerInfo{ID: id, InstanceURL: "https://studio-b.example", Enabled: true, Connected: true, Capabilities: caps}, nil
		},
		map[federation.ActivityType]inbox.HandlerFn{federation.ActivityAAAnnotation: handler},
		fx.logger,
	)
	d.SetRawPool(fx.pool)
	d.SetSenderEncKey(func(_ context.Context, actorURI string) ([]byte, int32, error) {
		if actorURI != fx.senderActor {
			return nil, 0, errors.New("synthetic: unknown sender")
		}
		return fx.senderPub, 1, nil
	})
	d.SetRecipientUserRef(exactUserRef(fx.pool, new(int)))
	d.SetLocalBaseURL(func(context.Context) string { return decryptLocalBase })
	d.SetAudit(fx.auditRec)
	d.SetAnnotationReceiver(recv)
	return d
}

// annotationMember is a §17.5 annotation on asset's canonical canvas at
// origin.
func annotationMember(origin string, asset uuid.UUID, selector string) map[string]any {
	target := map[string]any{"source": origin + "/iiif/3/asset/" + asset.String() + "/manifest.json/canvas/1"}
	if selector != "" {
		target["selector"] = map[string]any{"type": "FragmentSelector", "conformsTo": "http://www.w3.org/TR/media-frags/", "value": selector}
	}
	return map[string]any{"type": "Annotation", "motivation": "commenting",
		"body": map[string]any{"type": "TextualBody", "value": "the horizon is tilted", "format": "text/plain", "language": "en"}, "target": target}
}

// dispatchAnnotation stores an aa:Annotation about a local asset, sealed
// when sealed is set, and dispatches it.
func dispatchAnnotation(t *testing.T, caps []string, member map[string]any, asset uuid.UUID, sealed bool, recv *recordingAnnotations) inboxRowState {
	t.Helper()
	st, _ := dispatchAnnotationOutcome(t, caps, member, asset, sealed, recv)
	return st
}

// dispatchAnnotationOutcome is dispatchAnnotation with the outcome
// DispatchRow returned, read before any other dispatcher could take a row
// left pending.
func dispatchAnnotationOutcome(t *testing.T, caps []string, member map[string]any, asset uuid.UUID, sealed bool, recv *recordingAnnotations) (inboxRowState, inbox.DispatchOutcome) {
	t.Helper()
	media := map[string]any{"version": decryptLocalBase + "/assets/" + asset.String() + "/versions/1", "contentUri": "cas://" + strings.Repeat("ab", 32)}
	return dispatchMembers(t, caps, map[string]any{federation.MemberArchivalAnnotation: member, federation.MemberArchivalAnnotationMedia: media}, asset, sealed, recv)
}

// dispatchMembers stores an aa:Annotation carrying exactly members about a
// local asset, sealed when sealed is set, and dispatches it.
func dispatchMembers(t *testing.T, caps []string, members map[string]any, asset uuid.UUID, sealed bool, recv *recordingAnnotations) (inboxRowState, inbox.DispatchOutcome) {
	t.Helper()
	fx := newDecryptFx(t)
	d := annotationDispatcher(t, fx, caps, recv)
	id, row := storeMembers(t, fx, members, asset, sealed)
	outcome := d.DispatchRow(context.Background(), row)
	return fx.readRow(id), outcome
}

// storeMembers stores, in fx's inbox, an aa:Annotation carrying exactly
// members about a local asset, sealed when sealed is set.
func storeMembers(t *testing.T, fx *decryptFx, members map[string]any, asset uuid.UUID, sealed bool) (uuid.UUID, inbox.FederationInbox) {
	t.Helper()
	env := &federation.Envelope{
		Context: federation.ContextV1, Type: federation.ActivityAAAnnotation, ID: "https://studio-b.example/activities/" + uuid.NewString(),
		Actor: fx.senderActor, Object: decryptLocalBase + "/assets/" + asset.String(), Published: time.Now().UTC(),
		To:        []string{fx.recipientURI},
		Signature: &federation.Signature{Type: federation.SignatureAlgEd25519, PublicKey: fx.senderActor + "#main-key", Value: "AAAAAAAAAAAA"},
	}
	extra := map[string]json.RawMessage{}
	for k, v := range members {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		extra[k] = raw
	}
	if sealed {
		plaintext, _ := json.Marshal(extra)
		nonce, ct := fx.encryptPayload(plaintext, fetchUserCurrentPub(t, fx.pool, fx.recipientRef))
		env.Encryption = &federation.EncryptionBlock{Algorithm: federation.EncryptionAlgNaClBoxV1,
			SenderKeyID: fx.senderActor + "#encryption-key", SenderKeyVersion: 1,
			RecipientKeyID: fx.recipientURI + "#encryption-key", RecipientKeyVersion: 1,
			Nonce: federation.Base64Bytes(nonce), Ciphertext: federation.Base64Bytes(ct)}
	} else {
		env.Extra = extra
	}
	body, err := env.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return fx.insertInbox(body, "", federation.ActivityAAAnnotation)
}

func TestAnnotationInbox_SealedAndPlainReachTheReceiver(t *testing.T) {
	archival := []string{federation.ProfileArchival1}
	for _, sealed := range []bool{true, false} {
		recv := &recordingAnnotations{}
		asset := uuid.New()
		member := annotationMember(decryptLocalBase, asset, "xywh=10,20,30,40")
		st := dispatchAnnotation(t, archival, member, asset, sealed, recv)
		got := recv.calls()
		if st.status != "processed" || len(got) != 1 {
			t.Fatalf("sealed=%v: row %q, receiver called %d times", sealed, st.status, len(got))
		}
		var kept map[string]any
		if err := json.Unmarshal(got[0].Extra[federation.MemberArchivalAnnotation], &kept); err != nil ||
			kept["body"].(map[string]any)["value"] != "the horizon is tilted" || got[0].Encryption != nil {
			t.Fatalf("sealed=%v: the receiver got %v (%v)", sealed, kept, err)
		}
	}
}

func TestAnnotationInbox_RefusedBeforeTheReceiver(t *testing.T) {
	archival := []string{federation.ProfileArchival1}
	asset := uuid.New()
	cases := []struct {
		name   string
		caps   []string
		member map[string]any
		sealed bool
		want   federation.InboxStatus
	}{
		{"canvas on another origin, sealed", archival, annotationMember("https://elsewhere.example", asset, ""), true, federation.InboxStatusArchivalInvalid},
		{"canvas on another origin, plain", archival, annotationMember("https://elsewhere.example", asset, ""), false, federation.InboxStatusArchivalInvalid},
		{"no text body, sealed", archival, func() map[string]any {
			m := annotationMember(decryptLocalBase, asset, "")
			m["body"] = map[string]any{"type": "TextualBody", "value": "", "format": "text/plain"}
			return m
		}(), true, federation.InboxStatusArchivalInvalid},
		{"without archival-1, sealed", nil, annotationMember(decryptLocalBase, asset, ""), true, federation.InboxStatusUnsupportedActivity},
		{"without archival-1, plain", nil, annotationMember(decryptLocalBase, asset, ""), false, federation.InboxStatusUnsupportedActivity},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			recv := &recordingAnnotations{}
			st := dispatchAnnotation(t, c.caps, c.member, asset, c.sealed, recv)
			if n := len(recv.calls()); n != 0 {
				t.Fatalf("the receiver ran %d times", n)
			}
			if st.status != "rejected" || st.rejectReason == nil {
				t.Fatalf("row %q, want rejected %s", st.status, c.want)
			}
			if *st.rejectReason != string(c.want) && !(c.caps == nil && *st.rejectReason == string(federation.InboxStatusProfileNotNegotiated)) {
				t.Fatalf("rejected %s, want %s", *st.rejectReason, c.want)
			}
		})
	}
}

// A refusal by the receiver is the row's reason; a failure is retried.
func TestAnnotationInbox_ReceiverOutcomes(t *testing.T) {
	archival := []string{federation.ProfileArchival1}
	asset := uuid.New()
	refused := &recordingAnnotations{status: federation.InboxStatusUnsharedObject, err: errors.New("no share")}
	if st := dispatchAnnotation(t, archival, annotationMember(decryptLocalBase, asset, ""), asset, false, refused); st.status != "rejected" ||
		st.rejectReason == nil || *st.rejectReason != string(federation.InboxStatusUnsharedObject) {
		t.Fatalf("refused: %q %v", st.status, st.rejectReason)
	}
	failing := &recordingAnnotations{err: errors.New("database unavailable")}
	if _, outcome := dispatchAnnotationOutcome(t, archival, annotationMember(decryptLocalBase, asset, ""), asset, false, failing); outcome != inbox.OutcomeFailed ||
		len(failing.calls()) != 1 {
		t.Fatalf("a failure: outcome %v after %d calls, want failed (retried)", outcome, len(failing.calls()))
	}
}

// #1578: aa:annotationMedia is required beside aa:annotation, sealed or
// plain, and must name a version of the envelope's own asset; checked on the
// verified plaintext before the receiver runs.
func TestAnnotationInbox_TheMediaSiblingIsRequired(t *testing.T) {
	archival := []string{federation.ProfileArchival1}
	asset := uuid.New()
	member := annotationMember(decryptLocalBase, asset, "")
	other := map[string]any{"version": decryptLocalBase + "/assets/" + uuid.NewString() + "/versions/1", "contentUri": "cas://" + strings.Repeat("ab", 32)}
	for _, sealed := range []bool{true, false} {
		for name, members := range map[string]map[string]any{
			"without the media":          {federation.MemberArchivalAnnotation: member},
			"with another asset's media": {federation.MemberArchivalAnnotation: member, federation.MemberArchivalAnnotationMedia: other},
		} {
			recv := &recordingAnnotations{}
			st, _ := dispatchMembers(t, archival, members, asset, sealed, recv)
			if n := len(recv.calls()); n != 0 || st.status != "rejected" || st.rejectReason == nil ||
				*st.rejectReason != string(federation.InboxStatusArchivalInvalid) {
				t.Fatalf("sealed=%v %s: row %q %v, receiver %d", sealed, name, st.status, st.rejectReason, n)
			}
		}
	}
}

// #1578: a revision and a withdrawal (aa:annotationChange) reach the
// receiver plain and sealed, their closed contract checked on the verified
// content; an alternate spelling, a wrong operation or revision, a create on
// another origin, a withdrawal carrying a body and a revision without one
// are refused archival_invalid before the receiver.
func TestAnnotationInbox_ChangesReachTheReceiver(t *testing.T) {
	archival := []string{federation.ProfileArchival1}
	asset := uuid.New()
	member := annotationMember(decryptLocalBase, asset, "")
	media := map[string]any{"version": decryptLocalBase + "/assets/" + asset.String() + "/versions/1", "contentUri": "cas://" + strings.Repeat("ab", 32)}
	create := "https://studio-b.example/activities/" + uuid.NewString()
	change := func(rev any, op string) map[string]any {
		return map[string]any{"create": create, "revision": rev, "operation": op}
	}
	for _, sealed := range []bool{true, false} {
		for name, members := range map[string]map[string]any{
			"a revision": {federation.MemberArchivalAnnotation: member, federation.MemberArchivalAnnotationMedia: media,
				federation.MemberArchivalAnnotationChange: change(2, "revise")},
			"a withdrawal": {federation.MemberArchivalAnnotationMedia: media, federation.MemberArchivalAnnotationChange: change(3, "withdraw")},
		} {
			recv := &recordingAnnotations{}
			st, _ := dispatchMembers(t, archival, members, asset, sealed, recv)
			calls := recv.calls()
			if st.status != "processed" || len(calls) != 1 || len(calls[0].Extra[federation.MemberArchivalAnnotationChange]) == 0 {
				t.Fatalf("sealed=%v %s: row %q %v, receiver %d", sealed, name, st.status, st.rejectReason, len(calls))
			}
		}
		for name, members := range map[string]map[string]any{
			"a withdrawal with a body": {federation.MemberArchivalAnnotation: member, federation.MemberArchivalAnnotationMedia: media,
				federation.MemberArchivalAnnotationChange: change(2, "withdraw")},
			"a revision without a body": {federation.MemberArchivalAnnotationMedia: media, federation.MemberArchivalAnnotationChange: change(2, "revise")},
			"a change without media":    {federation.MemberArchivalAnnotationChange: change(2, "withdraw")},
			"revision 1":                {federation.MemberArchivalAnnotationMedia: media, federation.MemberArchivalAnnotationChange: change(1, "withdraw")},
			"a string revision":         {federation.MemberArchivalAnnotationMedia: media, federation.MemberArchivalAnnotationChange: change("2", "withdraw")},
			"a fractional revision":     {federation.MemberArchivalAnnotationMedia: media, federation.MemberArchivalAnnotationChange: change(2.5, "withdraw")},
			"operation delete":          {federation.MemberArchivalAnnotationMedia: media, federation.MemberArchivalAnnotationChange: change(2, "delete")},
			"a capitalised member": {federation.MemberArchivalAnnotationMedia: media,
				federation.MemberArchivalAnnotationChange: map[string]any{"Create": create, "revision": 2, "operation": "withdraw"}},
			"a create on another origin": {federation.MemberArchivalAnnotationMedia: media,
				federation.MemberArchivalAnnotationChange: map[string]any{"create": "https://studio-c.example/activities/x", "revision": 2, "operation": "withdraw"}},
			"an extra member": {federation.MemberArchivalAnnotationMedia: media,
				federation.MemberArchivalAnnotationChange: map[string]any{"create": create, "revision": 2, "operation": "withdraw", "reason": "x"}},
		} {
			recv := &recordingAnnotations{}
			st, _ := dispatchMembers(t, archival, members, asset, sealed, recv)
			if n := len(recv.calls()); n != 0 || st.status != "rejected" || st.rejectReason == nil ||
				*st.rejectReason != string(federation.InboxStatusArchivalInvalid) {
				t.Fatalf("sealed=%v %s: row %q %v, receiver %d", sealed, name, st.status, st.rejectReason, n)
			}
		}
	}
	// Without archival-1 the extension is a profile member like the others,
	// and the type itself is an archival-1 activity: profile_not_negotiated.
	recv := &recordingAnnotations{}
	st, _ := dispatchMembers(t, nil, map[string]any{federation.MemberArchivalAnnotationMedia: media,
		federation.MemberArchivalAnnotationChange: change(2, "withdraw")}, asset, false, recv)
	if n := len(recv.calls()); n != 0 || st.status != "rejected" || st.rejectReason == nil ||
		*st.rejectReason != string(federation.InboxStatusProfileNotNegotiated) {
		t.Fatalf("without archival-1: row %q %v, receiver %d", st.status, st.rejectReason, n)
	}
}

// #1578: a revision received before its create (the receiver's
// annotations.ErrCreatePending, no status) is neither processed nor
// rejected: the row stays pending, its attempt counted under the
// dispatcher's bounded retry, and the revision is decided again from the
// start when the row is taken again; once its create is kept it is
// processed. A row still pending when the attempts run out fails for good,
// never processed.
func TestAnnotationInbox_ARevisionBeforeItsCreateIsRetried(t *testing.T) {
	archival := []string{federation.ProfileArchival1}
	asset := uuid.New()
	media := map[string]any{"version": decryptLocalBase + "/assets/" + asset.String() + "/versions/1", "contentUri": "cas://" + strings.Repeat("ab", 32)}
	revision := map[string]any{federation.MemberArchivalAnnotation: annotationMember(decryptLocalBase, asset, ""),
		federation.MemberArchivalAnnotationMedia: media,
		federation.MemberArchivalAnnotationChange: map[string]any{"create": "https://studio-b.example/activities/" + uuid.NewString(),
			"revision": 2, "operation": "revise"}}
	pending := func(recv *recordingAnnotations) {
		recv.mu.Lock()
		recv.status, recv.err = "", fmt.Errorf("%w: revision 2", annotations.ErrCreatePending)
		recv.mu.Unlock()
	}
	// listed is the row as the dispatcher's own loop takes it again.
	listed := func(fx *decryptFx, id uuid.UUID) (inbox.FederationInbox, bool) {
		t.Helper()
		rows, err := inbox.New(fx.pool).ListPendingInbox(context.Background(), 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if uuid.UUID(r.ID.Bytes) == id {
				return r, true
			}
		}
		return inbox.FederationInbox{}, false
	}
	// stored is storeMembers with the row left pending, as a receipt leaves
	// one: the shared fixture stores its rows as processed so that no
	// dispatcher lists them, and this test is about the dispatcher taking
	// a pending row again (TEST-HELD; the row is deleted with the test).
	stored := func(fx *decryptFx, sealed bool) (uuid.UUID, inbox.FederationInbox) {
		t.Helper()
		id, _ := storeMembers(t, fx, revision, asset, sealed)
		if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbox SET status = 'pending' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		row, ok := listed(fx, id)
		if !ok {
			t.Fatal("the stored row is not pending")
		}
		return id, row
	}
	attempts := func(fx *decryptFx, id uuid.UUID) int {
		t.Helper()
		var n int
		if err := fx.pool.QueryRow(context.Background(), `SELECT dispatch_attempts FROM federation_inbox WHERE id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	for _, sealed := range []bool{true, false} {
		fx := newDecryptFx(t)
		recv := &recordingAnnotations{}
		pending(recv)
		d := annotationDispatcher(t, fx, archival, recv)
		id, row := stored(fx, sealed)
		for i := 1; i <= 2; i++ {
			if out := d.DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
				t.Fatalf("sealed=%v attempt %d: outcome %v, want failed (retried)", sealed, i, out)
			}
			if st := fx.readRow(id); st.status != "pending" || st.rejectReason != nil || attempts(fx, id) != i {
				t.Fatalf("sealed=%v attempt %d: row %q %v after %d attempts", sealed, i, st.status, st.rejectReason, attempts(fx, id))
			}
			var ok bool
			if row, ok = listed(fx, id); !ok {
				t.Fatalf("sealed=%v attempt %d: the pending row is not taken again", sealed, i)
			}
		}
		// The create is kept meanwhile: the same row is now applied.
		recv.mu.Lock()
		recv.status, recv.err = "", nil
		recv.mu.Unlock()
		if out := d.DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed {
			t.Fatalf("sealed=%v: outcome %v once the create is kept", sealed, out)
		}
		if st := fx.readRow(id); st.status != "processed" || len(recv.calls()) != 3 {
			t.Fatalf("sealed=%v: row %q after %d receiver calls", sealed, st.status, len(recv.calls()))
		}
	}

	// Never kept: the retries run out and the row fails, never processed.
	fx := newDecryptFx(t)
	recv := &recordingAnnotations{}
	pending(recv)
	d := annotationDispatcher(t, fx, archival, recv)
	id, row := stored(fx, false)
	for i := 1; i <= 5; i++ {
		if out := d.DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("attempt %d: outcome %v", i, out)
		}
		var ok bool
		if row, ok = listed(fx, id); !ok {
			break
		}
	}
	if st := fx.readRow(id); st.status != "failed" || st.rejectReason != nil {
		t.Fatalf("a revision whose create never came: row %q %v", st.status, st.rejectReason)
	}
}

// §16.3 (#1574): an aa:Annotation row stored sealed while the peer had
// archival-1, dispatched after the profile is gone, ends
// profile_not_negotiated before it is opened: its ciphertext is replaced by
// bytes that could not be decrypted, and the answer is still the profile's,
// with no receiver call.
func TestAnnotationInbox_ArchivalGoneSinceReceiptIsNotOpened(t *testing.T) {
	asset := uuid.New()
	media := map[string]any{"version": decryptLocalBase + "/assets/" + asset.String() + "/versions/1", "contentUri": "cas://" + strings.Repeat("ab", 32)}
	members := map[string]any{federation.MemberArchivalAnnotation: annotationMember(decryptLocalBase, asset, ""), federation.MemberArchivalAnnotationMedia: media}
	for _, caps := range [][]string{nil, {federation.ProfileOriginalTransfer1}} {
		fx := newDecryptFx(t)
		recv := &recordingAnnotations{}
		d := annotationDispatcher(t, fx, caps, recv)
		id, row := storeMembers(t, fx, members, asset, true)
		var env map[string]json.RawMessage
		if err := json.Unmarshal(row.EnvelopeJson, &env); err != nil {
			t.Fatal(err)
		}
		var enc map[string]any
		if err := json.Unmarshal(env["encryption"], &enc); err != nil {
			t.Fatal(err)
		}
		enc["ciphertext"] = "bm90LWEtY2lwaGVydGV4dA=="
		env["encryption"], _ = json.Marshal(enc)
		row.EnvelopeJson, _ = json.Marshal(env)
		if out := d.DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("%v: outcome %v", caps, out)
		}
		if st := fx.readRow(id); st.rejectReason == nil || *st.rejectReason != string(federation.InboxStatusProfileNotNegotiated) || len(recv.calls()) != 0 {
			t.Fatalf("%v: row %q %v, receiver %d", caps, st.status, st.rejectReason, len(recv.calls()))
		}
	}
}
