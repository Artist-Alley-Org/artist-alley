// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Opening a notification's local post target (the navbar bell and the
// full inbox share this).
//
// A notification outlives what it points at: the notice is kept as
// history, but its post can be deleted or stop being readable to this
// account. Navigating to the saved id unconditionally landed the reader
// on an error viewer. So, only when the reader actually selects a post
// target, this makes the SAME authorized read the viewer makes
// (GET /posts/{id}) and then:
//
//   - readable: open /posts/{id}, as before;
//   - not found or not readable (404, 403, 410): stay put and say "This
//     post is no longer available." One message for every refusal, so
//     nothing about the post's access rules leaks;
//   - anything else (network, 5xx, an expired session): stay put and say
//     a generic "couldn't open" message, because the post may be fine.
//
// Single flight, latest wins. A repeated click on the same post while
// its read is in flight shares that read. Any later selection, of any
// kind, supersedes an earlier pending one, and so does navigating away:
// a superseded read neither navigates nor toasts. Callers keep their own
// mark-read behaviour; this does not touch notification records.

import { goto } from '$app/navigation';
import { api } from '$api/client';
import { t } from '$stores/lang.svelte';
import { toasts } from '$stores/toasts.svelte';

export type PostTargetOutcome = 'opened' | 'unavailable' | 'failed' | 'superseded';
type ReadVerdict = 'readable' | 'unavailable' | 'failed';

const UNAVAILABLE_STATUSES = new Set([403, 404, 410]);

let generation = 0;
let inFlight: { postId: string; read: Promise<ReadVerdict> } | null = null;

async function readPost(postId: string): Promise<ReadVerdict> {
  try {
    const { data, error, response } = await api.GET('/posts/{id}', { params: { path: { id: postId } } });
    if (data && !error) return 'readable';
    return UNAVAILABLE_STATUSES.has(response.status) ? 'unavailable' : 'failed';
  } catch {
    return 'failed';
  }
}

/** Cancel any pending post selection: it will neither navigate nor
 *  toast. Call when the reader picks a different (non-post) target, and
 *  when the surface holding the list goes away. */
export function supersedeNotificationPost(): void {
  generation += 1;
}

/** Act on a selected notification post target. See the file comment. */
export async function openNotificationPost(postId: string): Promise<PostTargetOutcome> {
  const mine = ++generation;
  const from = typeof location === 'undefined' ? '' : location.href;
  if (!inFlight || inFlight.postId !== postId) {
    inFlight = { postId, read: readPost(postId) };
  }
  const flight = inFlight;
  const verdict = await flight.read;
  if (inFlight === flight) inFlight = null;
  // A later selection, or the reader moving on, makes this answer stale.
  if (mine !== generation || (typeof location !== 'undefined' && location.href !== from)) {
    return 'superseded';
  }
  if (verdict === 'readable') {
    void goto(`/posts/${postId}`);
    return 'opened';
  }
  if (verdict === 'unavailable') {
    toasts.push({ message: t('notifications.post_unavailable') });
    return 'unavailable';
  }
  toasts.push({ message: t('notifications.open_failed'), tone: 'error' });
  return 'failed';
}
