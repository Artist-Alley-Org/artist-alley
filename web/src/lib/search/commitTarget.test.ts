// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1077 — WHERE A COMMIT LANDS, ASSERTED ON THE URL.
//
// The acceptance for #1077 is deliberately not about the dropdown: a
// suggestion that RENDERS its kind as a chip and then commits as free
// text is exactly the bug, and the chip has been there since the
// dropdown was built. What changed is the destination, so the
// destination is what is asserted.
//
// The measured fact underneath: a tag-only word is in NO search
// document. `fantasy`, `kit` and `lowpoly` are each FALSE against their
// own asset's `assets.search_text`, because a tag is not indexed into an
// asset's document. So `?q=<tag>` returns nothing for exactly the values
// #1077 is about, and only the structured filter can answer them.

import { describe, it, expect } from 'vitest';

import {
  commitTarget,
  commitIsCurrent,
  commitIsInPlace,
  commitStep,
  consumesGlobalQuery,
} from './commitTarget';

const at = (path: string, search = '') => new URL(`https://alley.test${path}${search}`);
const tag = (value: string) => ({ dimension: 'tag' as const, value });

describe('commitTarget — free text (unchanged)', () => {
  it('refines in place on a result surface', () => {
    expect(commitTarget(at('/'), 'dragon').search).toBe('?q=dragon');
    expect(commitTarget(at('/search', '?q=old'), 'dragon').search).toBe('?q=dragon');
  });

  it('lands on browse from a surface that renders no feed', () => {
    const target = commitTarget(at('/account/settings'), 'dragon');
    expect(target.pathname).toBe('/');
    expect(target.search).toBe('?q=dragon');
  });

  it('an empty commit clears the query rather than searching for ""', () => {
    expect(commitTarget(at('/', '?q=dragon'), '').search).toBe('');
    expect(commitTarget(at('/', '?q=dragon'), '   ').search).toBe('');
  });

  it('keeps the other parameters of the surface it is refining', () => {
    const target = commitTarget(at('/', '?tag=fantasy&team=7'), 'dragon');
    expect(target.searchParams.get('tag')).toBe('fantasy');
    expect(target.searchParams.get('team')).toBe('7');
    expect(target.searchParams.get('q')).toBe('dragon');
  });
});

describe('commitTarget — a picked TAG applies the structured filter (#1077)', () => {
  it('on /search it becomes filter=tag:<value>, NOT q', () => {
    const target = commitTarget(at('/search'), 'lowpoly', tag('lowpoly'));
    expect(target.pathname).toBe('/search');
    expect(target.searchParams.getAll('filter')).toEqual(['tag:lowpoly']);
    // ⛔ The half that matters. `q=lowpoly` beside the filter would AND
    // with a TSVECTOR match the word cannot satisfy, so the page would be
    // empty for a different reason than before — the same defect, one
    // conjunct later.
    expect(target.searchParams.has('q')).toBe(false);
  });

  it('on browse it becomes ?tag=<value>, NOT q', () => {
    const target = commitTarget(at('/'), 'lowpoly', tag('lowpoly'));
    expect(target.pathname).toBe('/');
    expect(target.searchParams.get('tag')).toBe('lowpoly');
    expect(target.searchParams.has('q')).toBe(false);
  });

  it('from a non-feed surface it lands on browse with the tag applied', () => {
    const target = commitTarget(at('/admin/users'), 'lowpoly', tag('lowpoly'));
    expect(target.pathname).toBe('/');
    expect(target.searchParams.get('tag')).toBe('lowpoly');
  });

  it('drops the typed prefix that produced the suggestion', () => {
    // The user typed "lowp" and picked "lowpoly". Leaving `q=lowp` in
    // place is the free-text commit wearing the filter's clothes.
    const target = commitTarget(at('/search', '?q=lowp'), 'lowpoly', tag('lowpoly'));
    expect(target.searchParams.has('q')).toBe(false);
    expect(target.searchParams.getAll('filter')).toEqual(['tag:lowpoly']);
  });

  it('REFINES an existing selection rather than replacing it', () => {
    const target = commitTarget(
      at('/search', '?filter=extension%3Apng'),
      'lowpoly',
      tag('lowpoly'),
    );
    expect(target.searchParams.getAll('filter')).toEqual(['extension:png', 'tag:lowpoly']);
  });

  it('picking the same tag twice does not double the token', () => {
    const target = commitTarget(at('/search', '?filter=tag%3Alowpoly'), 'lowpoly', tag('lowpoly'));
    expect(target.searchParams.getAll('filter')).toEqual(['tag:lowpoly']);
  });

  it('replaces the browse tag rather than stacking an unreadable one', () => {
    // Browse's control is single-select and its heading renders ONE
    // `#tag`, so a second pick means "that one instead".
    const target = commitTarget(at('/', '?tag=fantasy'), 'lowpoly', tag('lowpoly'));
    expect(target.searchParams.getAll('tag')).toEqual(['lowpoly']);
  });

  it('a tag whose value needs escaping survives the round trip', () => {
    const target = commitTarget(at('/search'), 'a:b c', tag('a:b c'));
    // Encoded on the wire, exact on the way out — the grammar cuts a
    // `filter=` token at its FIRST colon, so `tag:a:b c` is the `tag`
    // dimension with the value `a:b c`.
    expect(target.search).toContain('filter=tag%3Aa%3Ab+c');
    expect(target.searchParams.getAll('filter')).toEqual(['tag:a:b c']);
  });

  it('an empty term value falls back to the free-text commit', () => {
    // Nothing produces this, and the fallback is the safe direction: a
    // `filter=tag:` token would be a 400 out of ParseSelection.
    const target = commitTarget(at('/'), 'lowpoly', tag(''));
    expect(target.searchParams.get('q')).toBe('lowpoly');
    expect(target.searchParams.has('tag')).toBe(false);
  });
});

describe('commitTarget: a search closes the open post (`?post=`)', () => {
  it('a query on browse drops the post and keeps the other parameters', () => {
    const target = commitTarget(at('/', '?tag=fantasy&team=7&post=p1&q=old'), 'dragon');
    expect(target.pathname).toBe('/');
    expect(target.search).toBe('?tag=fantasy&team=7&q=dragon');
  });

  it('a query on /search drops the post and keeps every filter', () => {
    const target = commitTarget(
      at('/search', '?q=old&kind=image&filter=extension%3Apng&filter=tag%3Akit&post=p1'),
      'dragon',
    );
    expect(target.pathname).toBe('/search');
    expect(target.searchParams.has('post')).toBe(false);
    expect(target.searchParams.get('q')).toBe('dragon');
    expect(target.searchParams.get('kind')).toBe('image');
    expect(target.searchParams.getAll('filter')).toEqual(['extension:png', 'tag:kit']);
  });

  it('a picked tag drops the post on both surfaces', () => {
    const search = commitTarget(
      at('/search', '?q=lowp&filter=extension%3Apng&post=p1'),
      'lowpoly',
      tag('lowpoly'),
    );
    expect(search.searchParams.has('post')).toBe(false);
    expect(search.searchParams.getAll('filter')).toEqual(['extension:png', 'tag:lowpoly']);
    expect(commitTarget(at('/', '?q=lowp&post=p1'), 'lowpoly', tag('lowpoly')).search).toBe('?tag=lowpoly');
  });

  it('a tag that is already selected still closes the post', () => {
    const target = commitTarget(
      at('/search', '?filter=tag%3Alowpoly&post=p1'),
      'lowpoly',
      tag('lowpoly'),
    );
    expect(target.search).toBe('?filter=tag%3Alowpoly');
  });

  it('a post open over another surface does not follow the search to browse', () => {
    expect(commitTarget(at('/collections/c1', '?post=p1'), 'dragon').href).toBe('https://alley.test/?q=dragon');
  });

  it('CLEARING the box resets the query and leaves the post open', () => {
    expect(commitTarget(at('/', '?q=dragon&post=p1'), '').search).toBe('?post=p1');
    expect(commitTarget(at('/search', '?q=dragon&filter=tag%3Akit&post=p1'), '  ').search).toBe('?filter=tag%3Akit&post=p1');
  });

  it('does not change the URL it was given', () => {
    const current = at('/', '?post=p1');
    commitTarget(current, 'dragon');
    expect(current.search).toBe('?post=p1');
  });
});

describe('commitIsCurrent: a commit that changes nothing does not navigate', () => {
  const same = (current: URL, q: string, term?: ReturnType<typeof tag>) =>
    commitIsCurrent(current, commitTarget(current, q, term));

  it('the query already showing is current, however the address spells it', () => {
    expect(same(at('/', '?q=dragon'), 'dragon')).toBe(true);
    expect(same(at('/', '?q=dragon&tag=kit'), ' dragon ')).toBe(true);
    expect(same(at('/search', '?q=red%20dragon&filter=tag:kit'), 'red dragon')).toBe(true);
  });

  it('the same query over an open post is not: the post has to close', () => {
    expect(same(at('/', '?q=dragon&post=p1'), 'dragon')).toBe(false);
    expect(same(at('/search', '?filter=tag%3Akit&post=p1'), 'kit', tag('kit'))).toBe(false);
  });

  it('the same query from an address without it is not', () => {
    expect(same(at('/'), 'dragon')).toBe(false);
    expect(same(at('/account', '?q=dragon'), 'dragon')).toBe(false);
  });

  it('a tag that is already applied is current', () => {
    expect(same(at('/', '?tag=kit'), 'kit', tag('kit'))).toBe(true);
    expect(same(at('/search', '?filter=tag%3Akit'), 'kit', tag('kit'))).toBe(true);
  });

  it('clearing an active query is not current', () => {
    expect(same(at('/', '?q=dragon'), '')).toBe(false);
    expect(same(at('/search', '?q=dragon&post=p1'), '')).toBe(false);
  });

  it('clearing a draft is current, with or without a post open', () => {
    expect(same(at('/'), '')).toBe(true);
    expect(same(at('/', '?post=p1&tag=kit'), '  ')).toBe(true);
    expect(same(at('/search', '?q=&filter=tag%3Akit'), '')).toBe(true);
  });

  it('clearing a draft on a page with no feed stays on that page', () => {
    expect(commitTarget(at('/account/settings'), '').href).toBe('https://alley.test/account/settings');
    // `q` here belongs to the page, not to the global search.
    expect(same(at('/collections', '?q=props'), '')).toBe(true);
  });
});

describe('commitStep: a commit while an earlier search is still loading', () => {
  const step = (shown: URL, searching: URL | null, q: string, term?: ReturnType<typeof tag>) => {
    const s = commitStep(shown, searching, q, term);
    return s && { to: s.target.pathname + s.target.search, replace: s.replace };
  };

  it('Clear cancels the search and keeps the post that is still open', () => {
    expect(step(at('/', '?post=p1'), at('/', '?q=window'), '')).toEqual({ to: '/?post=p1', replace: true });
    expect(step(at('/search', '?filter=tag%3Akit&post=p1'), at('/search', '?filter=tag%3Akit&q=window'), '')).toEqual({
      to: '/search?filter=tag%3Akit&post=p1',
      replace: true,
    });
  });

  it('Clear resets the query on screen, and keeps the post and the filter', () => {
    expect(step(at('/', '?tag=kit&post=p1&q=old'), at('/', '?tag=kit&q=window'), '')).toEqual({
      to: '/?tag=kit&post=p1',
      replace: false,
    });
  });

  it('Clear stays on a page that has no feed', () => {
    expect(step(at('/account/settings'), at('/', '?q=window'), '')).toEqual({ to: '/account/settings', replace: true });
  });

  it('a second Clear does not repeat the first', () => {
    expect(step(at('/', '?q=old&post=p1'), at('/', '?post=p1'), '')).toBeNull();
    expect(step(at('/', '?post=p1'), at('/', '?post=p1'), '')).toBeNull();
  });

  it('a second Enter does not repeat the first, and a new query replaces it', () => {
    expect(step(at('/', '?post=p1'), at('/', '?q=window'), 'window')).toBeNull();
    expect(step(at('/', '?post=p1'), at('/', '?q=window'), 'door')).toEqual({ to: '/?q=door', replace: false });
  });

  it('a second tag keeps the first', () => {
    expect(step(at('/search'), at('/search', '?filter=tag%3Akit'), 'lowpoly', tag('lowpoly'))).toEqual({
      to: '/search?filter=tag%3Akit&filter=tag%3Alowpoly',
      replace: false,
    });
  });

  it('with nothing loading, it is decided by the address on screen', () => {
    expect(step(at('/', '?q=window'), null, 'window')).toBeNull();
    expect(step(at('/', '?post=p1'), null, '')).toBeNull();
    expect(step(at('/', '?q=window&post=p1'), null, 'window')).toEqual({ to: '/?q=window', replace: false });
    expect(step(at('/', '?q=window&post=p1'), null, '')).toEqual({ to: '/?post=p1', replace: false });
  });
});

describe('commitIsInPlace + consumesGlobalQuery', () => {
  it('keeps focus when the surface does not change', () => {
    expect(commitIsInPlace(at('/'), commitTarget(at('/'), 'dragon'))).toBe(true);
    expect(commitIsInPlace(at('/search'), commitTarget(at('/search'), 'x', tag('x')))).toBe(true);
  });

  it('does NOT keep focus when the commit moves the user to browse', () => {
    const current = at('/account');
    expect(commitIsInPlace(current, commitTarget(current, 'dragon'))).toBe(false);
    expect(commitIsInPlace(current, commitTarget(current, 'x', tag('x')))).toBe(false);
  });

  it('names the two surfaces that render a feed keyed off q', () => {
    expect(consumesGlobalQuery('/')).toBe(true);
    expect(consumesGlobalQuery('/search')).toBe(true);
    expect(consumesGlobalQuery('/search/advanced')).toBe(false);
    expect(consumesGlobalQuery('/collections')).toBe(false);
  });
});
