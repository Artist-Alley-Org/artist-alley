// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// aa:Annotation handed to the annotation receiver (#1578, spec v1 §17.5).
//
// Reached only for a peer whose stored intersection holds archival-1
// (registry.go profileGated, checked at receipt and again at dispatch),
// after federation.ValidateMembers on the verified plaintext: aa:annotation
// matches §17.5, its canvas is on the object's origin, and the object is
// not on the actor's origin. The actor's envelope signature was verified
// against that peer's actor at receipt.
//
// The receiver keeps a new immutable annotation on the canonical canvas of
// a local asset, in one transaction with the share, peer and asset checks
// (annotations.Service.Apply). Nothing is fetched. An annotation kept, or
// the same one already kept, marks the row processed; a refusal marks it
// rejected with its §12.1 reason; a database failure is retried, and so is
// a valid revision received before its create (annotations.ErrCreatePending,
// no status): the row stays pending under the dispatcher's bounded retry
// and is decided again from the start, never marked processed for it. An
// aa:Annotation carrying aa:annotationChange (a revision or a withdrawal of
// the same author's earlier annotation, its closed contract checked on the
// verified plaintext like the rest) reaches the same receiver
// (annotations lifecycle.go). A comment Update or Delete never reaches this
// storage.

package inbox

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// AnnotationReceiver keeps one aa:Annotation. Production wires
// annotations.Service. A refusal returns its status; "" with an error is
// retryable.
type AnnotationReceiver interface {
	ApplyAnnotation(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (federation.InboxStatus, error)
}

// SetAnnotationReceiver wires the annotation receiver. Unwired, every
// aa:Annotation fails (retried, then terminal): nothing is recorded as
// processed without its row.
func (d *Dispatcher) SetAnnotationReceiver(r AnnotationReceiver) { d.annotations = r }

// AnnotationHandler keeps one aa:Annotation; see the file header.
func AnnotationHandler(d *Dispatcher) HandlerFn {
	return func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, _ string, _ FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		if d.annotations == nil {
			return OutcomeFailed, "", uuid.Nil, errors.New("inbox: no annotation receiver wired for aa:Annotation")
		}
		status, err := d.annotations.ApplyAnnotation(ctx, peerID, env)
		switch {
		case err == nil:
			return OutcomeProcessed, "", uuid.Nil, nil
		case status == "":
			return OutcomeFailed, "", uuid.Nil, err
		}
		return OutcomeRejected, status, uuid.Nil, fmt.Errorf("annotation receiver %s: %w", status, err)
	}
}
