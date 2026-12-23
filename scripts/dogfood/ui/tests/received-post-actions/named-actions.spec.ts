// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The named received-post action gate (#1608): the received-post page
// (/account/received-posts/{id}) through the application's real
// authenticated API. Nothing is intercepted or mocked; the page's own
// requests are only observed.
//
// Run ONLY by scripts/dogfood/run-received-post-actions.sh with
// playwright.received-post-actions.config.ts, against its disposable stack
// and the synthetic fixture ui/fixtures/received-post-actions.sql: two
// received posts of one public post from a reserved .invalid peer, each
// bound to one local account (rpa_alice at comment scope, rpa_bob at view
// scope), and rpa_carol with nothing. The runner passes the record ids and
// account refs, and the phase, in RECEIVED_POST_ACTIONS_* variables.
//
// Phase 1: rpa_alice sees the conversation Like count and a working comment
// form whose submit is recorded, and the Like action; rpa_bob sees no count
// and no comment form, and likes; rpa_carol, and each named account on the
// other's record, get not available. Phase 2 (after the runner revoked
// rpa_alice's grant and expired rpa_bob's): both records answer not
// available with no action left; then rpa_bob, whose post is gone, finds
// his recorded Like from the Received posts list's "My likes" link
// (/account/received-posts/my-likes, the author's own list) and withdraws
// it there, which needs no grant; and rpa_alice, whose grant was revoked,
// finds her recorded comment from the "My comments" link
// (/account/received-posts/my-comments), can no longer open its editor,
// and retracts it there. In phase 1, while her comment share is live,
// rpa_alice also opens that comment's editor on My comments, sees the text
// she posted, records an edit, and a fresh editor read shows the new text.
// Then, on her record, she replies to the comment the peer delivered under
// her grant (the fixture's synthetic parent): the request names that
// comment's exact Create id, the reply is recorded (it is listed on My
// comments with its text) and is not added to the conversation; the case
// retracts it again through the same session so the later cases see only
// her first comment. rpa_bob's view record, and every other account, shows
// no Reply. Also in phase 1, on the received-asset page of the fixture's one
// received asset (a named direct asset grant to rpa_alice at comment scope
// and one to rpa_bob at view scope, #1608): each of them likes it there
// through the real API, each sees only their own state, rpa_bob withdraws
// his Like while rpa_alice's stays, and rpa_carol, with no grant, gets not
// available and every Like endpoint refused. Then rpa_alice, the detail
// saying she may comment, posts one comment from the asset page's form (the
// comment is recorded) and edits it from My comments of received assets
// (/account/received/my-comments, reached by its link on Received); rpa_bob
// sees the asset with no form and none of her comment, and rpa_carol gets
// not available. Before phase 2 the runner also ends rpa_alice's asset grant
// (rpa_bob's stays). In phase 2 rpa_alice gets not available on the asset
// with no form, can no longer read or edit the comment's text, and still
// finds it on that list and retracts it there, after which the list is
// empty; rpa_bob still sees the asset, with no form. Also in phase 2,
// rpa_alice's phase-1 Like of the asset is still hers on My likes of
// received assets (/account/received/my-likes, reached by its link on
// Received), listed by its Like record id and time only, with no asset
// detail or received-post request; she withdraws it there by that id and a
// reload lists none. rpa_bob, who withdrew his on the asset page in phase 1,
// lists none before or after, and his own Like state stays not liked.
//
// Each account signs in with a one-shot password the bootstrap admin
// issues through POST /admin/users/{ref}/password-reset; no password is
// logged.
import { test, expect, request as pwRequest, type Browser, type BrowserContext } from '@playwright/test';
import { loginAsAdminViaAPI } from '../../helpers/auth';

const BASE = process.env.STUDIO_A_HOST ?? 'http://app.aa:8080';
const PHASE = process.env.RECEIVED_POST_ACTIONS_PHASE ?? '';
const REC_ALICE = process.env.RECEIVED_POST_ACTIONS_REC_ALICE ?? '';
const REC_BOB = process.env.RECEIVED_POST_ACTIONS_REC_BOB ?? '';
const REC_ASSET = process.env.RECEIVED_POST_ACTIONS_REC_ASSET ?? '';
const REF: Record<string, string> = {
  alice: process.env.RECEIVED_POST_ACTIONS_REF_ALICE ?? '',
  bob: process.env.RECEIVED_POST_ACTIONS_REF_BOB ?? '',
  carol: process.env.RECEIVED_POST_ACTIONS_REF_CAROL ?? '',
};
const NAME: Record<string, string> = { alice: 'rpa_alice', bob: 'rpa_bob', carol: 'rpa_carol' };
// The comment the fixture's peer delivered under rpa_alice's grant.
const PARENT = 'https://received-post-actions.invalid/activities/comment-owner-1';

function summary(what: string, o: Record<string, unknown>): void {
  console.log('RECEIVED_POST_ACTIONS ' + JSON.stringify({ what, ...o }));
}

async function adminContext() {
  const admin = await pwRequest.newContext({ baseURL: BASE });
  await loginAsAdminViaAPI(admin);
  return admin;
}

async function signedIn(browser: Browser, who: string): Promise<BrowserContext> {
  const admin = await adminContext();
  const rs = await admin.post(`/api/v1/admin/users/${REF[who]}/password-reset`, {
    data: { reason: 'received-post action gate (disposable stack)' },
  });
  expect(rs.ok(), `one-shot password for ${NAME[who]}: HTTP ${rs.status()}`).toBeTruthy();
  const pass = (await rs.json()).temporary_password as string;
  await admin.dispose();
  const ctx = await browser.newContext({ baseURL: BASE, locale: 'en-US' });
  const li = await ctx.request.post('/api/v1/auth/login', { data: { username: NAME[who], password: pass } });
  expect(li.ok(), `${NAME[who]} login: HTTP ${li.status()}`).toBeTruthy();
  return ctx;
}

async function open(ctx: BrowserContext, id: string) {
  const page = await ctx.newPage();
  const respP = page.waitForResponse(
    (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === `/api/v1/federation/received-posts/${id}`,
  );
  await page.goto(`/account/received-posts/${id}`);
  const resp = await respP;
  let body: any = null;
  try {
    body = await resp.json();
  } catch {
    body = null;
  }
  return { page, status: resp.status(), body };
}

async function gone(ctx: BrowserContext, id: string, label: string): Promise<number> {
  const { page, status } = await open(ctx, id);
  expect(status, label).toBe(404);
  await expect(page.getByTestId('received-post-missing')).toBeVisible();
  await expect(page.getByTestId('received-post')).toHaveCount(0);
  await expect(page.getByTestId('received-post-comment-form')).toHaveCount(0);
  await expect(page.getByTestId('received-post-like')).toHaveCount(0);
  await expect(page.getByTestId('received-post-reply')).toHaveCount(0);
  return status;
}

test.describe('named received-post actions', () => {
  test.describe.configure({ mode: 'serial' });

  test.beforeAll(async () => {
    // The runner sets these; without them this gate is not being run by it.
    for (const [k, v] of Object.entries({ PHASE, REC_ALICE, REC_BOB, REC_ASSET, ...REF })) {
      if (!v) throw new Error(`RECEIVED_POST_ACTIONS ${k} is not set: run scripts/dogfood/run-received-post-actions.sh`);
    }
    if (PHASE !== '1') return;
    // The disposable stack is unseeded, so its site has no public base URL,
    // which a comment, a Like and an Undo are minted under. The bootstrap
    // admin sets it through the real admin API (read-modify-write).
    const admin = await adminContext();
    const cur = await admin.get('/api/v1/admin/system/site');
    const site = cur.ok() ? await cur.json() : {};
    const patched = await admin.patch('/api/v1/admin/system/site', {
      data: { ...site, base_url: BASE },
      headers: { 'Content-Type': 'application/json' },
    });
    expect(patched.ok(), `set base_url: HTTP ${patched.status()}`).toBeTruthy();
    await admin.dispose();
  });

  test('rpa_alice (named, comment scope) sees the count, comments (recorded) and is offered the Like', async ({ browser }) => {
    test.skip(PHASE !== '1', 'phase 1 only');
    const ctx = await signedIn(browser, 'alice');
    const { page, status, body } = await open(ctx, REC_ALICE);
    expect(status).toBe(200);
    expect(body.conversation_visible).toBe(true);
    expect(typeof body.conversation_like_count).toBe('number');
    await expect(page.getByTestId('received-post')).toBeVisible();
    const likes = page.getByTestId('received-post-conversation-likes');
    await expect(likes).toBeVisible();
    await expect(likes).toHaveAttribute('data-count', String(body.conversation_like_count));
    await expect(page.getByTestId('received-post-like-submit')).toBeVisible();
    await expect(page.getByTestId('received-post-comment-form')).toBeVisible();
    await page.getByTestId('received-post-comment-body').fill('A named browser check.');
    const postP = page.waitForResponse(
      (r) => r.request().method() === 'POST' && new URL(r.url()).pathname === `/api/v1/federation/received-posts/${REC_ALICE}/comments`,
    );
    await page.getByTestId('received-post-comment-submit').click();
    const post = await postP;
    expect(post.status()).toBe(201);
    await expect(page.getByTestId('received-post-comment-recorded')).toBeVisible();
    summary('rpa_alice on her record', {
      get: status, conversation_like_count: body.conversation_like_count, form: true, like_offered: true, comment_post: post.status(),
    });
    await ctx.close();
  });

  test('rpa_alice edits her recorded comment on My comments while her share is live', async ({ browser }) => {
    test.skip(PHASE !== '1', 'phase 1 only');
    const ctx = await signedIn(browser, 'alice');
    const page = await ctx.newPage();
    const listP = page.waitForResponse(
      (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === '/api/v1/federation/received-post-contributions/comments',
    );
    await page.goto('/account/received-posts/my-comments');
    const list = await listP;
    expect(list.status()).toBe(200);
    const items = (await list.json()).items as { id: string }[];
    expect(items.length).toBe(1);
    const commentID = items[0].id;
    const row = page.getByTestId('own-received-comment');
    await expect(row).toHaveCount(1);
    await expect(row).toHaveAttribute('data-id', commentID);
    const readPath = `/api/v1/federation/received-post-contributions/comments/${commentID}`;
    // openEditor opens the editor and returns the text the real GET answered.
    const openEditor = async (): Promise<string> => {
      const readP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === readPath);
      await row.getByRole('button', { name: 'Edit comment' }).click();
      const read = await readP;
      expect(read.status()).toBe(200);
      expect(read.headers()['cache-control']).toBe('no-store');
      const body = await read.json();
      expect(Object.keys(body)).toEqual(['body']);
      return body.body as string;
    };
    // The text she posted in the case before.
    expect(await openEditor()).toBe('A named browser check.');
    const area = row.getByRole('textbox', { name: 'Your comment' });
    await expect(area).toHaveValue('A named browser check.');
    await area.fill('  A named browser check, edited.  ');
    const patchP = page.waitForResponse((r) => r.request().method() === 'PATCH' && new URL(r.url()).pathname === readPath);
    await row.getByRole('button', { name: 'Save edit' }).click();
    const patch = await patchP;
    expect(patch.status()).toBe(204);
    expect(patch.request().postDataJSON()).toEqual({ body: 'A named browser check, edited.' });
    await expect(page.getByTestId('own-received-comment-edit-recorded')).toBeVisible();
    await expect(page.getByTestId('own-received-comment-edit-body')).toHaveCount(0);
    // A fresh editor read sees the edit.
    expect(await openEditor()).toBe('A named browser check, edited.');
    await expect(row.getByRole('textbox', { name: 'Your comment' })).toHaveValue('A named browser check, edited.');
    await row.getByRole('button', { name: 'Cancel' }).click();
    await expect(page.getByTestId('own-received-comment-edit-body')).toHaveCount(0);
    summary('rpa_alice edits on My comments', { read: 200, patch: patch.status(), reread: 'edited' });
    await ctx.close();
  });

  test('rpa_alice replies to the delivered comment on her record; the request names its exact parent and the reply is recorded', async ({ browser }) => {
    test.skip(PHASE !== '1', 'phase 1 only');
    const ctx = await signedIn(browser, 'alice');
    const OWN = '/api/v1/federation/received-post-contributions/comments';
    const before = await ctx.request.get(OWN);
    expect(before.status()).toBe(200);
    const earlier = ((await before.json()).items as { id: string }[]).map((i) => i.id);
    expect(earlier.length).toBe(1);
    const { page, status, body } = await open(ctx, REC_ALICE);
    expect(status).toBe(200);
    expect(body.conversation_visible).toBe(true);
    expect((body.comments as { activity_uri: string }[]).map((c) => c.activity_uri)).toEqual([PARENT]);
    await expect(page.getByTestId('received-post-comment')).toHaveCount(1);
    const reply = page.getByTestId('received-post-reply');
    await expect(reply).toHaveCount(1);
    await expect(reply).toHaveAttribute('data-parent', PARENT);
    await reply.click();
    const box = page.getByTestId('received-post-comment-body');
    await expect(box).toBeFocused();
    const context = page.getByTestId('received-post-reply-context');
    await expect(context).toContainText('Replying to');
    await expect(context).toContainText('A note from the owner (synthetic fixture).');
    await expect(page.getByRole('textbox', { name: 'Your reply' })).toBeVisible();
    await box.fill('  A named browser reply.  ');
    const postP = page.waitForResponse(
      (r) => r.request().method() === 'POST' && new URL(r.url()).pathname === `/api/v1/federation/received-posts/${REC_ALICE}/comments`,
    );
    await page.getByRole('button', { name: 'Post reply' }).click();
    const post = await postP;
    expect(post.status()).toBe(201);
    expect(post.request().postDataJSON()).toEqual({ body: 'A named browser reply.', in_reply_to: PARENT });
    const recorded = page.getByTestId('received-post-comment-recorded');
    await expect(recorded).toHaveAttribute('data-kind', 'reply');
    await expect(page.getByTestId('received-post-reply-context')).toHaveCount(0);
    await expect(page.getByTestId('received-post-comment-form')).toHaveAttribute('data-mode', 'comment');
    await expect(reply).toBeFocused();
    // Recorded, not shown: the conversation still holds only the parent.
    await expect(page.getByTestId('received-post-comment')).toHaveCount(1);
    await expect(page.getByText('A named browser reply.')).toHaveCount(0);
    // The server recorded it: her own list now holds it, with its text.
    const after = await ctx.request.get(OWN);
    expect(after.status()).toBe(200);
    const added = ((await after.json()).items as { id: string }[]).map((i) => i.id).filter((id) => !earlier.includes(id));
    expect(added.length).toBe(1);
    const text = await ctx.request.get(`${OWN}/${added[0]}`);
    expect(text.status()).toBe(200);
    expect(await text.json()).toEqual({ body: 'A named browser reply.' });
    // Retracted again through the same session, so the later cases see only her first comment.
    const del = await ctx.request.delete(`${OWN}/${added[0]}`);
    expect(del.status()).toBe(204);
    const left = await ctx.request.get(OWN);
    expect(((await left.json()).items as { id: string }[]).map((i) => i.id)).toEqual(earlier);
    summary('rpa_alice replies on her record', {
      post: post.status(), in_reply_to: 'exact', recorded: 'listed', conversation_unchanged: true, retracted_after: del.status(),
    });
    await ctx.close();
  });

  test('rpa_bob (named, view scope) likes, with no count and no comment form', async ({ browser }) => {
    test.skip(PHASE !== '1', 'phase 1 only');
    const ctx = await signedIn(browser, 'bob');
    const { page, status, body } = await open(ctx, REC_BOB);
    expect(status).toBe(200);
    expect(body.conversation_visible).toBe(false);
    expect('conversation_like_count' in body).toBe(false);
    await expect(page.getByTestId('received-post')).toBeVisible();
    await expect(page.getByTestId('received-post-comment-form')).toHaveCount(0);
    await expect(page.getByTestId('received-post-commenting')).toHaveCount(0);
    await expect(page.getByTestId('received-post-conversation-likes')).toHaveCount(0);
    await expect(page.getByTestId('received-post-reply')).toHaveCount(0);
    const likeP = page.waitForResponse(
      (r) => r.request().method() === 'POST' && new URL(r.url()).pathname === `/api/v1/federation/received-posts/${REC_BOB}/like`,
    );
    await page.getByTestId('received-post-like-submit').click();
    const like = await likeP;
    expect(like.status()).toBe(204);
    await expect(page.getByTestId('received-post-unlike')).toBeVisible();
    summary('rpa_bob on his record', { get: status, count_in_body: false, form: false, like_post: like.status() });
    await ctx.close();
  });

  test('another account, and each named account on the other record, get not available', async ({ browser }) => {
    test.skip(PHASE !== '1', 'phase 1 only');
    for (const [who, id, rec] of [
      ['carol', REC_ALICE, 'alice'], ['carol', REC_BOB, 'bob'], ['alice', REC_BOB, 'bob'], ['bob', REC_ALICE, 'alice'],
    ] as const) {
      const ctx = await signedIn(browser, who);
      const status = await gone(ctx, id, `${NAME[who]} on rpa_${rec}'s record`);
      summary(`${NAME[who]} on rpa_${rec}'s record`, { get: status, actions: 0 });
      await ctx.close();
    }
  });

  test('rpa_alice and rpa_bob each like the received asset on its page with their own state; rpa_carol gets not available', async ({ browser }) => {
    test.skip(PHASE !== '1', 'phase 1 only');
    const ASSET = `/api/v1/federation/received-assets/${REC_ASSET}`;
    const LIKE = `${ASSET}/like`;
    // openAsset opens the asset page and returns the real detail and Like state answers.
    const openAsset = async (ctx: BrowserContext) => {
      const page = await ctx.newPage();
      const detailP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === ASSET);
      await page.goto(`/account/received/${REC_ASSET}`);
      const detail = await detailP;
      return { page, detail };
    };
    const state = async (ctx: BrowserContext) => {
      const r = await ctx.request.get(LIKE);
      return { status: r.status(), cache: r.headers()['cache-control'], body: r.ok() ? await r.json() : null };
    };
    const alice = await signedIn(browser, 'alice');
    const bob = await signedIn(browser, 'bob');
    const out: Record<string, unknown> = {};
    for (const [who, ctx] of [['alice', alice], ['bob', bob]] as const) {
      const before = await state(ctx);
      expect(before.status, `${NAME[who]} state before`).toBe(200);
      expect(before.cache).toBe('no-store');
      expect(before.body).toEqual({ liked: false });
      const likeReadP = (p: import('@playwright/test').Page) =>
        p.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === LIKE);
      const page = await ctx.newPage();
      const detailP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === ASSET);
      const readP = likeReadP(page);
      await page.goto(`/account/received/${REC_ASSET}`);
      expect((await detailP).status()).toBe(200);
      expect((await readP).status()).toBe(200);
      await expect(page.getByTestId('received-title')).toContainText('harbour-print.png');
      const button = page.getByTestId('received-like-submit');
      await expect(button).toBeVisible();
      const postP = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === LIKE);
      await button.click();
      const post = await postP;
      expect(post.status()).toBe(204);
      expect(post.headers()['cache-control']).toBe('no-store');
      await expect(page.getByTestId('received-like-notice')).toHaveAttribute('data-notice', 'liked');
      await expect(page.getByTestId('received-unlike')).toBeVisible();
      // No count is shown anywhere in the Like section.
      await expect(page.getByTestId('received-like')).not.toContainText(/\d/);
      const after = await state(ctx);
      expect(after.body, `${NAME[who]} state after the Like`).toEqual({ liked: true });
      out[`${who}_post`] = post.status();
      if (who === 'alice') {
        // rpa_bob's own state is still not liked: the state is the caller's alone.
        expect((await state(bob)).body).toEqual({ liked: false });
      }
      await page.close();
    }
    // rpa_bob withdraws on the page; rpa_alice's Like stays.
    const { page: bp, detail } = await openAsset(bob);
    expect(detail.status()).toBe(200);
    await expect(bp.getByTestId('received-unlike')).toBeVisible();
    const delP = bp.waitForResponse((r) => r.request().method() === 'DELETE' && new URL(r.url()).pathname === LIKE);
    await bp.getByTestId('received-unlike').click();
    const del = await delP;
    expect(del.status()).toBe(204);
    await expect(bp.getByTestId('received-like-notice')).toHaveAttribute('data-notice', 'withdrawn');
    await expect(bp.getByTestId('received-like-submit')).toBeVisible();
    expect((await state(bob)).body).toEqual({ liked: false });
    expect((await state(alice)).body).toEqual({ liked: true });
    await alice.close();
    await bob.close();
    // rpa_carol, with no grant: not available, no Like action, every Like endpoint refused.
    const carol = await signedIn(browser, 'carol');
    const { page: cp, detail: cd } = await openAsset(carol);
    expect(cd.status()).toBe(404);
    await expect(cp.getByTestId('received-missing')).toBeVisible();
    await expect(cp.getByTestId('received-like')).toHaveCount(0);
    const cs = await state(carol);
    expect(cs.status).toBe(404);
    expect(cs.cache).toBe('no-store');
    const cpost = await carol.request.post(LIKE);
    expect(cpost.status()).toBe(404);
    expect(await cpost.json()).toEqual({ error: 'received asset not found' });
    await carol.close();
    summary('received asset Likes', { ...out, bob_delete: del.status(), alice_after: 'liked', bob_after: 'not liked', carol: [cd.status(), cs.status, cpost.status()] });
  });

  test('rpa_alice comments on the received asset and edits it from My comments of received assets; rpa_bob sees no form and none of it; rpa_carol gets not available', async ({ browser }) => {
    test.skip(PHASE !== '1', 'phase 1 only');
    const ASSET = `/api/v1/federation/received-assets/${REC_ASSET}`;
    const COMMENTS = `${ASSET}/comments`;
    const MINE = '/api/v1/federation/received-asset-contributions/comments';
    const text = 'A comment on the harbour print.';
    const openAsset = async (ctx: BrowserContext) => {
      const page = await ctx.newPage();
      const detailP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === ASSET);
      await page.goto(`/account/received/${REC_ASSET}`);
      const detail = await detailP;
      return { page, detail, body: detail.ok() ? await detail.json() : null };
    };
    // rpa_alice, at comment scope: the form, one recorded comment.
    const alice = await signedIn(browser, 'alice');
    const a = await openAsset(alice);
    expect(a.detail.status()).toBe(200);
    expect(a.body.can_comment).toBe(true);
    const form = a.page.getByTestId('received-comment-form');
    await expect(form).toBeVisible();
    await form.getByRole('textbox', { name: 'Your comment' }).fill(`  ${text}  `);
    const postP = a.page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === COMMENTS);
    await form.getByRole('button', { name: 'Post comment' }).click();
    const post = await postP;
    expect(post.status()).toBe(201);
    expect(post.headers()['cache-control']).toBe('no-store');
    expect(post.request().postDataJSON()).toEqual({ body: text });
    expect((await post.json()).content).toBe(text);
    await expect(a.page.getByTestId('received-comment-recorded')).toBeVisible();
    await expect(form.getByRole('textbox', { name: 'Your comment' })).toHaveValue('');
    await a.page.close();
    // Her own list of comments on received assets, from Received.
    const page = await alice.newPage();
    await page.goto('/account/received');
    const link = page.getByTestId('received-my-comments-link');
    await expect(link).toHaveAttribute('href', '/account/received/my-comments');
    const listP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === MINE);
    await link.click();
    const list = await listP;
    expect(list.status()).toBe(200);
    expect(list.headers()['cache-control']).toBe('no-store');
    const items = (await list.json()).items as { id: string; recorded_at: string }[];
    expect(items.length).toBe(1);
    expect(Object.keys(items[0]).sort()).toEqual(['id', 'recorded_at']);
    const commentID = items[0].id;
    const row = page.getByTestId('own-asset-comment');
    await expect(row).toHaveCount(1);
    await expect(row).toHaveAttribute('data-id', commentID);
    await expect(page.getByText(text)).toHaveCount(0);
    const onePath = `${MINE}/${commentID}`;
    const openEditor = async (): Promise<string> => {
      const readP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === onePath);
      await row.getByRole('button', { name: 'Edit comment' }).click();
      const read = await readP;
      expect(read.status()).toBe(200);
      expect(read.headers()['cache-control']).toBe('no-store');
      const body = await read.json();
      expect(Object.keys(body)).toEqual(['body']);
      return body.body as string;
    };
    expect(await openEditor()).toBe(text);
    await row.getByRole('textbox', { name: 'Your comment' }).fill(`  ${text} Edited.  `);
    const patchP = page.waitForResponse((r) => r.request().method() === 'PATCH' && new URL(r.url()).pathname === onePath);
    await row.getByRole('button', { name: 'Save edit' }).click();
    const patch = await patchP;
    expect(patch.status()).toBe(204);
    expect(patch.request().postDataJSON()).toEqual({ body: `${text} Edited.` });
    await expect(page.getByTestId('own-received-comment-edit-recorded')).toBeVisible();
    expect(await openEditor()).toBe(`${text} Edited.`);
    await row.getByRole('button', { name: 'Cancel' }).click();
    await expect(page.getByTestId('own-received-comment-edit-body')).toHaveCount(0);
    // The post and asset lists stay apart: her received-post comment list does not hold it.
    const posts = await alice.request.get('/api/v1/federation/received-post-contributions/comments');
    expect(((await posts.json()).items as { id: string }[]).map((c) => c.id)).not.toContain(commentID);
    await alice.close();
    // rpa_bob, at view scope: the asset, no form, none of her comment, an empty own list.
    const bob = await signedIn(browser, 'bob');
    const b = await openAsset(bob);
    expect(b.detail.status()).toBe(200);
    expect(b.body.can_comment).toBe(false);
    await expect(b.page.getByTestId('received-title')).toBeVisible();
    await expect(b.page.getByTestId('received-comment-form')).toHaveCount(0);
    await expect(b.page.getByText(text)).toHaveCount(0);
    const bobList = await bob.request.get(MINE);
    expect(bobList.status()).toBe(200);
    expect((await bobList.json()).items).toEqual([]);
    await bob.close();
    // rpa_carol, with no grant: not available, no form.
    const carol = await signedIn(browser, 'carol');
    const c = await openAsset(carol);
    expect(c.detail.status()).toBe(404);
    await expect(c.page.getByTestId('received-missing')).toBeVisible();
    await expect(c.page.getByTestId('received-comment-form')).toHaveCount(0);
    await carol.close();
    summary('received asset comment', { alice_detail: a.detail.status(), alice_post: post.status(), listed: 1, read: 200, patch: patch.status(), bob_detail: b.detail.status(), bob_form: false, carol_detail: c.detail.status() });
  });

  test('after the revoke and the expiry both records are gone with their actions', async ({ browser }) => {
    test.skip(PHASE !== '2', 'phase 2 only');
    for (const [who, id, why] of [['alice', REC_ALICE, 'revoked'], ['bob', REC_BOB, 'expired']] as const) {
      const ctx = await signedIn(browser, who);
      const status = await gone(ctx, id, `${NAME[who]} after the grant ${why}`);
      summary(`${NAME[who]} after the grant ${why}`, { get: status, actions: 0 });
      await ctx.close();
    }
  });

  test('rpa_bob finds his recorded Like in My likes after the expiry and withdraws it', async ({ browser }) => {
    test.skip(PHASE !== '2', 'phase 2 only');
    const ctx = await signedIn(browser, 'bob');
    // The shared post is gone for rpa_bob: his grant expired.
    const status = await gone(ctx, REC_BOB, 'rpa_bob after the grant expired, before My likes');
    const page = await ctx.newPage();
    await page.goto('/account/received-posts');
    const link = page.getByTestId('received-posts-my-likes-link');
    await expect(link).toBeVisible();
    await expect(link).toHaveAttribute('href', '/account/received-posts/my-likes');
    const listP = page.waitForResponse(
      (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === '/api/v1/federation/received-post-contributions/likes',
    );
    await link.click();
    const list = await listP;
    expect(list.status()).toBe(200);
    expect(list.headers()['cache-control']).toBe('no-store');
    const body = await list.json();
    // His one Like of the gone post, as only its record id and time.
    expect(body.items.length).toBe(1);
    expect(Object.keys(body.items[0]).sort()).toEqual(['id', 'liked_at']);
    const likeID = body.items[0].id as string;
    await expect(page).toHaveURL(/\/account\/received-posts\/my-likes$/);
    const row = page.getByTestId('own-received-like');
    await expect(row).toHaveCount(1);
    await expect(row).toHaveAttribute('data-id', likeID);
    await expect(row.locator('time')).toHaveAttribute('datetime', body.items[0].liked_at);
    // Nothing of the post or its studio: no link to the sending peer anywhere on the page.
    await expect(page.locator('a[href*=".invalid"]')).toHaveCount(0);
    const delP = page.waitForResponse(
      (r) => r.request().method() === 'DELETE' && new URL(r.url()).pathname === `/api/v1/federation/received-post-contributions/likes/${likeID}`,
    );
    await row.getByRole('button', { name: 'Withdraw like' }).click();
    const del = await delP;
    expect(del.status()).toBe(204);
    await expect(page.getByTestId('own-received-like-withdrawn')).toBeVisible();
    await expect(page.getByTestId('own-received-like')).toHaveCount(0);
    await expect(page.getByTestId('own-received-likes-empty')).toBeVisible();
    // A fresh load lists nothing: the withdrawal is recorded.
    const againP = page.waitForResponse(
      (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === '/api/v1/federation/received-post-contributions/likes',
    );
    await page.reload();
    const again = await againP;
    expect(again.status()).toBe(200);
    expect((await again.json()).items).toEqual([]);
    await expect(page.getByTestId('own-received-likes-empty')).toBeVisible();
    summary('rpa_bob withdraws from My likes after the expiry', { get: status, listed: 1, delete: del.status(), listed_after: 0 });
    await ctx.close();
  });

  test('rpa_alice finds her recorded comment in My comments after the revoke and retracts it', async ({ browser }) => {
    test.skip(PHASE !== '2', 'phase 2 only');
    const ctx = await signedIn(browser, 'alice');
    // The shared post is gone for rpa_alice: her grant was revoked.
    const status = await gone(ctx, REC_ALICE, 'rpa_alice after the grant revoked, before My comments');
    const page = await ctx.newPage();
    await page.goto('/account/received-posts');
    const link = page.getByTestId('received-posts-my-comments-link');
    await expect(link).toBeVisible();
    await expect(link).toHaveAttribute('href', '/account/received-posts/my-comments');
    const listP = page.waitForResponse(
      (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === '/api/v1/federation/received-post-contributions/comments',
    );
    await link.click();
    const list = await listP;
    expect(list.status()).toBe(200);
    expect(list.headers()['cache-control']).toBe('no-store');
    const body = await list.json();
    // Her one comment from phase 1, as only its record id and time.
    expect(body.items.length).toBe(1);
    expect(Object.keys(body.items[0]).sort()).toEqual(['id', 'recorded_at']);
    const commentID = body.items[0].id as string;
    await expect(page).toHaveURL(/\/account\/received-posts\/my-comments$/);
    const row = page.getByTestId('own-received-comment');
    await expect(row).toHaveCount(1);
    await expect(row).toHaveAttribute('data-id', commentID);
    await expect(row.locator('time')).toHaveAttribute('datetime', body.items[0].recorded_at);
    // Nothing of the comment, the post or its studio.
    await expect(page.getByText('A named browser check.')).toHaveCount(0);
    await expect(page.getByText('A named browser check, edited.')).toHaveCount(0);
    await expect(page.locator('a[href*=".invalid"]')).toHaveCount(0);
    // After the revoke the editor can no longer fetch the text: the same 404,
    // no textarea, and the retraction stays offered.
    const readP = page.waitForResponse(
      (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === `/api/v1/federation/received-post-contributions/comments/${commentID}`,
    );
    await row.getByRole('button', { name: 'Edit comment' }).click();
    expect((await readP).status()).toBe(404);
    await expect(page.getByTestId('own-received-comment-edit-unavailable')).toBeVisible();
    await expect(page.getByTestId('own-received-comment-edit-body')).toHaveCount(0);
    await expect(page.getByText('A named browser check, edited.')).toHaveCount(0);
    const delP = page.waitForResponse(
      (r) => r.request().method() === 'DELETE' && new URL(r.url()).pathname === `/api/v1/federation/received-post-contributions/comments/${commentID}`,
    );
    await row.getByRole('button', { name: 'Retract comment' }).click();
    const del = await delP;
    expect(del.status()).toBe(204);
    await expect(page.getByTestId('own-received-comment-withdrawn')).toBeVisible();
    await expect(page.getByTestId('own-received-comment')).toHaveCount(0);
    await expect(page.getByTestId('own-received-comments-empty')).toBeVisible();
    // A fresh load lists nothing: the retraction is recorded.
    const againP = page.waitForResponse(
      (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === '/api/v1/federation/received-post-contributions/comments',
    );
    await page.reload();
    const again = await againP;
    expect(again.status()).toBe(200);
    expect((await again.json()).items).toEqual([]);
    await expect(page.getByTestId('own-received-comments-empty')).toBeVisible();
    summary('rpa_alice retracts from My comments after the revoke', { get: status, listed: 1, delete: del.status(), listed_after: 0 });
    await ctx.close();
  });

  test('after rpa_alice\'s asset grant ended: no asset or form, no text, still listed and retracted; rpa_bob still sees the asset', async ({ browser }) => {
    test.skip(PHASE !== '2', 'phase 2 only');
    const ASSET = `/api/v1/federation/received-assets/${REC_ASSET}`;
    const MINE = '/api/v1/federation/received-asset-contributions/comments';
    const alice = await signedIn(browser, 'alice');
    const ap = await alice.newPage();
    const detailP = ap.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === ASSET);
    await ap.goto(`/account/received/${REC_ASSET}`);
    const detail = await detailP;
    expect(detail.status()).toBe(404);
    await expect(ap.getByTestId('received-missing')).toBeVisible();
    await expect(ap.getByTestId('received-comment-form')).toHaveCount(0);
    await ap.close();
    const page = await alice.newPage();
    await page.goto('/account/received');
    const listP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === MINE);
    await page.getByTestId('received-my-comments-link').click();
    const list = await listP;
    expect(list.status()).toBe(200);
    const items = (await list.json()).items as { id: string }[];
    expect(items.length).toBe(1);
    const commentID = items[0].id;
    const row = page.getByTestId('own-asset-comment');
    await expect(row).toHaveAttribute('data-id', commentID);
    // The text can no longer be read or edited: the editor closes with none of it.
    const onePath = `${MINE}/${commentID}`;
    const readP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === onePath);
    await row.getByRole('button', { name: 'Edit comment' }).click();
    const read = await readP;
    expect(read.status()).toBe(404);
    expect(read.headers()['cache-control']).toBe('no-store');
    await expect(page.getByTestId('own-received-comment-edit-unavailable')).toBeVisible();
    await expect(page.getByTestId('own-received-comment-edit-body')).toHaveCount(0);
    await expect(page.getByText('A comment on the harbour print.')).toHaveCount(0);
    const patch = await alice.request.patch(onePath, { data: { body: 'Too late.' } });
    expect(patch.status()).toBe(404);
    expect(await patch.json()).toEqual({ error: 'comment not found' });
    // Still hers to retract.
    const delP = page.waitForResponse((r) => r.request().method() === 'DELETE' && new URL(r.url()).pathname === onePath);
    await row.getByRole('button', { name: 'Retract comment' }).click();
    const del = await delP;
    expect(del.status()).toBe(204);
    await expect(page.getByTestId('own-asset-comment-withdrawn')).toBeVisible();
    await expect(page.getByTestId('own-asset-comment')).toHaveCount(0);
    await expect(page.getByTestId('own-asset-comments-empty')).toBeVisible();
    const againP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === MINE);
    await page.reload();
    const again = await againP;
    expect((await again.json()).items).toEqual([]);
    await alice.close();
    // rpa_bob's view grant remains: the asset, still with no form.
    const bob = await signedIn(browser, 'bob');
    const bp = await bob.newPage();
    const bobDetailP = bp.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === ASSET);
    await bp.goto(`/account/received/${REC_ASSET}`);
    const bobDetail = await bobDetailP;
    expect(bobDetail.status()).toBe(200);
    expect((await bobDetail.json()).can_comment).toBe(false);
    await expect(bp.getByTestId('received-comment-form')).toHaveCount(0);
    await bob.close();
    summary('rpa_alice after her asset grant ended', { detail: detail.status(), listed: 1, read: read.status(), patch: patch.status(), delete: del.status(), listed_after: 0, bob_detail: bobDetail.status() });
  });

  test('after rpa_alice\'s asset grant ended: her phase-1 asset Like is listed only for her on My likes and withdrawn there; rpa_bob\'s state is unchanged', async ({ browser }) => {
    test.skip(PHASE !== '2', 'phase 2 only');
    const ASSET = `/api/v1/federation/received-assets/${REC_ASSET}`;
    const LIKE = `${ASSET}/like`;
    const MINE = '/api/v1/federation/received-asset-contributions/likes';
    const ownList = async (ctx: BrowserContext) => {
      const r = await ctx.request.get(MINE);
      expect(r.status()).toBe(200);
      expect(r.headers()['cache-control']).toBe('no-store');
      return (await r.json()).items as { id: string; liked_at: string }[];
    };
    const bob = await signedIn(browser, 'bob');
    // rpa_bob withdrew his on the asset page in phase 1: none listed, not liked.
    expect(await ownList(bob)).toEqual([]);
    const bobState = await bob.request.get(LIKE);
    expect(bobState.status()).toBe(200);
    expect(await bobState.json()).toEqual({ liked: false });

    const alice = await signedIn(browser, 'alice');
    // Her asset is gone from view: the asset and its Like state are not available.
    expect((await alice.request.get(ASSET)).status()).toBe(404);
    expect((await alice.request.get(LIKE)).status()).toBe(404);
    const page = await alice.newPage();
    const seen: string[] = [];
    page.on('request', (r) => {
      const path = new URL(r.url()).pathname;
      if (path.startsWith('/api/v1/federation/')) seen.push(`${r.method()} ${path}`);
    });
    await page.goto('/account/received');
    const link = page.getByTestId('received-my-likes-link');
    await expect(link).toBeVisible();
    await expect(link).toHaveAttribute('href', '/account/received/my-likes');
    const listP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === MINE);
    await link.click();
    const list = await listP;
    expect(list.status()).toBe(200);
    expect(list.headers()['cache-control']).toBe('no-store');
    const items = (await list.json()).items as Record<string, string>[];
    // Her one Like from phase 1, as only its record id and time.
    expect(items.length).toBe(1);
    expect(Object.keys(items[0]).sort()).toEqual(['id', 'liked_at']);
    const likeID = items[0].id;
    expect(likeID).not.toBe(REC_ASSET);
    await expect(page).toHaveURL(/\/account\/received\/my-likes$/);
    const row = page.getByTestId('own-asset-like');
    await expect(row).toHaveCount(1);
    await expect(row).toHaveAttribute('data-id', likeID);
    await expect(row.locator('time')).toHaveAttribute('datetime', items[0].liked_at);
    await expect(page.locator('a[href*=".invalid"]')).toHaveCount(0);
    await expect(page.getByText('harbour-print.png')).toHaveCount(0);
    // Hers only: rpa_bob's list does not hold it.
    expect((await ownList(bob)).map((l) => l.id)).not.toContain(likeID);
    const onePath = `${MINE}/${likeID}`;
    const delP = page.waitForResponse((r) => r.request().method() === 'DELETE' && new URL(r.url()).pathname === onePath);
    await row.getByRole('button', { name: 'Withdraw like' }).click();
    const del = await delP;
    expect(del.status()).toBe(204);
    expect(del.headers()['cache-control']).toBe('no-store');
    await expect(page.getByTestId('own-asset-like-withdrawn')).toBeVisible();
    await expect(page.getByTestId('own-asset-like')).toHaveCount(0);
    await expect(page.getByTestId('own-asset-likes-empty')).toBeVisible();
    // A fresh load lists nothing: the withdrawal is recorded.
    const againP = page.waitForResponse((r) => r.request().method() === 'GET' && new URL(r.url()).pathname === MINE);
    await page.reload();
    const again = await againP;
    expect(again.status()).toBe(200);
    expect((await again.json()).items).toEqual([]);
    await expect(page.getByTestId('own-asset-likes-empty')).toBeVisible();
    // The page read only the Received list and the asset Like contributions:
    // no asset detail or Like state, and no received-post endpoint.
    const onMyLikes = seen.filter((r) => r !== 'GET /api/v1/federation/received-assets');
    for (const r of onMyLikes) expect(r.split(' ')[1].startsWith(MINE), r).toBe(true);
    expect(seen.some((r) => r.includes('/received-post'))).toBe(false);
    await alice.close();
    // rpa_bob's own state is as it was.
    expect(await ownList(bob)).toEqual([]);
    expect(await (await bob.request.get(LIKE)).json()).toEqual({ liked: false });
    await bob.close();
    summary('rpa_alice withdraws her asset Like from My likes after her grant ended', { listed: 1, delete: del.status(), listed_after: 0, bob_listed: 0, bob_state: 'not liked' });
  });
});
