// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1418 — which host the default (`ancestor`) scope adopts.
//
// A node declared inside a dialog in the TOP LAYER (showModal(), the
// maximized asset viewer) must move into that dialog, or it renders
// beneath it. A node declared inside a show()n dialog (the windowed
// viewer) must move to the body: that dialog is an ordinary stacking
// context at z-40, below the navbar's chrome layer, so a modal parented
// into it painted under the navbar.
//
// happy-dom implements showModal() but answers `false` to `:modal` for
// every dialog, so left alone the top-layer case could never be told
// from the windowed one. The pseudo-class is filled in the way
// ToastHost.test.ts does it: showModal() marks the element and
// `matches(':modal')` reads the mark.

import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { portal } from './portal';

const MODAL_ATTR = 'data-test-modal';
let realShowModal: typeof HTMLDialogElement.prototype.showModal;
let realClose: typeof HTMLDialogElement.prototype.close;
let realMatches: typeof Element.prototype.matches;

function installModalShim({ throws = false } = {}) {
  realShowModal = HTMLDialogElement.prototype.showModal;
  realClose = HTMLDialogElement.prototype.close;
  realMatches = Element.prototype.matches;
  HTMLDialogElement.prototype.showModal = function showModal(this: HTMLDialogElement) {
    this.setAttribute(MODAL_ATTR, '');
    realShowModal.call(this);
  };
  HTMLDialogElement.prototype.close = function close(this: HTMLDialogElement, rv?: string) {
    this.removeAttribute(MODAL_ATTR);
    realClose.call(this, rv as string);
  };
  Element.prototype.matches = function matches(this: Element, selector: string) {
    if (selector === ':modal') {
      if (throws) throw new SyntaxError(`'${selector}' is not a valid selector`);
      return this.hasAttribute(MODAL_ATTR);
    }
    return realMatches.call(this, selector);
  } as typeof Element.prototype.matches;
}

function removeModalShim() {
  HTMLDialogElement.prototype.showModal = realShowModal;
  HTMLDialogElement.prototype.close = realClose;
  Element.prototype.matches = realMatches;
}

/** A dialog opened in `mode`, holding a node about to be portalled. */
function declaredIn(mode: 'modal' | 'windowed') {
  const dialog = document.createElement('dialog');
  document.body.appendChild(dialog);
  if (mode === 'modal') dialog.showModal();
  else dialog.show();
  const node = document.createElement('div');
  dialog.appendChild(node);
  return { dialog, node };
}

describe('portal: the default scope adopts only a top-layer dialog (#1418)', () => {
  afterEach(() => {
    removeModalShim();
    document.body.innerHTML = '';
  });

  describe('with an engine that knows :modal', () => {
    beforeEach(() => installModalShim());

    it('moves a node declared in a showModal() dialog into that dialog', () => {
      const { dialog, node } = declaredIn('modal');
      const handle = portal(node, { rehome: false });
      expect(node.parentNode).toBe(dialog);
      handle.destroy();
    });

    it('moves a node declared in a show()n dialog to the body', () => {
      const { dialog, node } = declaredIn('windowed');
      const handle = portal(node, { rehome: false });
      expect(node.parentNode).toBe(document.body);
      expect(dialog.contains(node)).toBe(false);
      handle.destroy();
      expect(node.isConnected).toBe(false);
    });

    it('moves a node with no dialog above it to the body', () => {
      const node = document.createElement('div');
      document.body.appendChild(document.createElement('section')).appendChild(node);
      const handle = portal(node);
      expect(node.parentNode).toBe(document.body);
      handle.destroy();
    });
  });

  describe('with an engine that throws on :modal', () => {
    beforeEach(() => installModalShim({ throws: true }));

    // Wrongly skipping a top-layer dialog would hide the overlay, so an
    // engine that cannot answer keeps the pre-#1418 adoption.
    it('still adopts the enclosing open dialog', () => {
      const { dialog, node } = declaredIn('windowed');
      const handle = portal(node, { rehome: false });
      expect(node.parentNode).toBe(dialog);
      handle.destroy();
    });
  });
});
