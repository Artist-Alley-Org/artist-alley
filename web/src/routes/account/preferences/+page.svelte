<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { site } from '$stores/site.svelte';
  import { theme } from '$stores/theme.svelte';
  import { lang, t } from '$stores/lang.svelte';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { browseView, type ViewMode } from '$stores/browseView.svelte';
  import type { components } from '$api/schema';

  // Local types mirror the openapi UserPreferencesResponse shape.
  // We don't pull from schema.d.ts directly because the openapi-fetch
  // client returns loosely-typed Records on the maps, and the UI is
  // easier to write against narrow shapes.
  //
  // The view selections are the exception: they ARE pulled from the
  // schema, because they are now closed enums and a hand-written
  // `string` here would let a value the server rejects typecheck all
  // the way to the PATCH (which is how `trending` survived so long —
  // #736). Widening them means widening openapi.yaml first.
  type ViewSelections = NonNullable<
    components['schemas']['UserPreferencesRequest']['default_views']
  >;
  // Same reasoning as ViewSelections: typed from the schema so a key
  // this build's server does not know about cannot typecheck its way
  // into a PATCH.
  type FeedFilters = NonNullable<
    components['schemas']['UserPreferencesRequest']['feed_filters']
  >;
  type BrowseRail = NonNullable<
    components['schemas']['UserPreferencesRequest']['browse_rail']
  >;
  type MatureContent = NonNullable<
    components['schemas']['UserPreferencesRequest']['mature_content']
  >;
  // ⚠️ EVERY member of UserPreferencesRequest must appear here, and the
  // reason is not tidiness — see savePrefs. The PATCH is a FULL-OBJECT
  // REPLACEMENT, so a field this interface does not declare is a field
  // savePrefs cannot echo back, and an un-echoed field is RESET on every
  // save. `browse_rail` was missing until #1116 and every toggle on this
  // page silently wiped the reader's rail curation (hidden teams, team
  // order, hidden tags, tag order) — invisible because TypeScript had
  // never been told the field existed.
  interface PrefsResponse {
    notification_channels: Record<string, string[]>;
    email_cadence?: Record<string, string>;
    default_views: ViewSelections;
    feed_filters: FeedFilters;
    browse_rail: BrowseRail;
    mature_content: MatureContent;
    known_event_types: string[];
    known_channels: string[];
    default_channels_by_event: Record<string, string[]>;
  }

  // Email cadence options (Phase 1.55.Y). "off" is a UI value that
  // drops the email channel; the other four are real cadence values.
  const CADENCE_OPTIONS = ['off', 'immediate', 'hourly', 'daily', 'weekly'] as const;

  // Events delivered in the app only (#1608; userprefs.InAppOnlyEventTypes
  // on the server, which refuses email and a cadence for them): their row
  // offers the in-app toggle alone and says so where the email control
  // would be.
  const IN_APP_ONLY_EVENTS: ReadonlySet<string> = new Set(['received_post_comment']);

  // The select-options for the three view knobs. These mirror the
  // enums on UserPreferencesViews in openapi.yaml, which the server
  // now enforces on write and sanitizes on read (userprefs/prefs.go) —
  // so this list is no longer the only thing standing between a typo
  // and a persisted value.
  //
  // Every option here is a state the app can reach. Four were removed
  // because they were not: `trending` + `for_you` on the home tab
  // (#736) named feed segments that `GET /posts` has never accepted,
  // and `popular` + `trending` on the sort (#706) named orderings that
  // no endpoint can produce. Picking one saved a durable preference,
  // showed a confirmation, and changed nothing. `feed` was added for
  // the opposite reason: it is a real layout — the one phones land on
  // — that no user could ask for.
  //
  // Adding an option means first shipping the thing it names.
  //
  // Typed from the schema rather than left as `string[]` so a member
  // that openapi.yaml does not declare fails the build here instead of
  // rendering an option nobody can honour.
  const HOME_TAB_OPTIONS: NonNullable<ViewSelections['home_tab']>[] =
    ['', 'latest', 'following'];
  const BROWSE_LAYOUT_OPTIONS: NonNullable<ViewSelections['browse_layout']>[] =
    ['', 'grid', 'masonry', 'thumbnail', 'list', 'feed'];

  // ...and then narrowed to what THIS install offers (#709). An
  // operator can disable a layout instance-wide, and offering it here
  // would be the same "picking it changes nothing" bug the comment
  // above describes, arriving from the operator's side instead of from
  // a missing endpoint: the preference would save, and every resolve
  // would filter it straight back out.
  //
  // `''` (use default) always survives — it names no layout, so there
  // is nothing for the operator to have disabled.
  const offeredLayoutOptions = $derived(
    BROWSE_LAYOUT_OPTIONS.filter((o) => o === '' || browseView.isEnabled(o as ViewMode)));
  const BROWSE_SORT_OPTIONS: NonNullable<ViewSelections['browse_sort']>[] =
    ['', 'newest', 'oldest'];

  let saved = $state(false);
  let savingPrefs = $state(false);
  let loadError = $state<string | null>(null);
  let prefs = $state<PrefsResponse | null>(null);

  onMount(() => {
    void load();
  });

  async function load(): Promise<void> {
    try {
      const r = await api.GET('/account/preferences');
      if (r.data) {
        prefs = r.data as unknown as PrefsResponse;
      }
    } catch (err) {
      loadError = err instanceof Error ? err.message : t('account.preferences.notif_load_error');
    }
  }

  function pickTheme(p: 'light' | 'dark' | 'system') {
    theme.set(p);
    flashSaved();
  }

  async function pickLocale(code: string) {
    await lang.set(code);
    flashSaved();
  }

  function flashSaved() {
    saved = true;
    setTimeout(() => (saved = false), 2000);
  }

  // Channel pref toggles call this directly — flips the channel on/off
  // for the event in local state, then PATCHes. Server is authoritative
  // (returns the resolved response) and we replace local state from
  // its response so we never drift.
  async function toggleChannel(event: string, channel: string): Promise<void> {
    if (!prefs) return;
    const existing = prefs.notification_channels[event] ?? resolvedChannelsFor(event);
    const next = existing.includes(channel)
      ? existing.filter((c) => c !== channel)
      : [...existing, channel];
    const patch = {
      ...prefs.notification_channels,
      [event]: next,
    };
    await savePrefs({ notification_channels: patch });
  }

  // The current email-cadence selection for an event's dropdown.
  // "off" when the email channel isn't enabled; otherwise the stored
  // cadence, defaulting to immediate (Phase 1.55.Y).
  function cadenceFor(event: string): string {
    if (!resolvedChannelsFor(event).includes('email')) return 'off';
    return prefs?.email_cadence?.[event] ?? 'immediate';
  }

  // Cadence dropdown handler. "off" drops the email channel for the
  // topic; any real cadence ensures email is on + records the cadence.
  async function setCadence(event: string, value: string): Promise<void> {
    if (!prefs) return;
    const existing = prefs.notification_channels[event] ?? resolvedChannelsFor(event);
    const withoutEmail = existing.filter((c) => c !== 'email');
    const cadencePatch = { ...(prefs.email_cadence ?? {}) };
    let channels: string[];
    if (value === 'off') {
      channels = withoutEmail;
      delete cadencePatch[event];
    } else {
      channels = [...withoutEmail, 'email'];
      cadencePatch[event] = value;
    }
    await savePrefs({
      notification_channels: { ...prefs.notification_channels, [event]: channels },
      email_cadence: cadencePatch,
    });
  }

  // View-knob change handler — sends just the views section. Empty
  // string means "fall back to default" — we send it explicitly so
  // the server can clear any previously-set value.
  async function setView(key: keyof ViewSelections, value: string): Promise<void> {
    if (!prefs) return;
    await savePrefs({
      default_views: { ...prefs.default_views, [key]: value },
    });
  }

  // Feed-filter toggle (#891). Same shape as setView — send the whole
  // filter object with one key flipped.
  async function setFeedFilter(key: keyof FeedFilters, value: boolean): Promise<void> {
    if (!prefs) return;
    await savePrefs({
      feed_filters: { ...prefs.feed_filters, [key]: value },
    });
  }

  // Mature-content opt-in (#1116, ADR 0090 §2). Same shape as the two
  // setters above: send the whole sub-object with the one key set.
  async function setMatureContent(show: boolean): Promise<void> {
    if (!prefs) return;
    await savePrefs({ mature_content: { show } });
  }

  // ⚠️ THIS IS A FULL-OBJECT REPLACEMENT, NOT A MERGE (#1116).
  //
  // `UserPreferencesRequest` says so in as many words: an absent member
  // RESETS that preference, and an absent key inside a present member
  // resets that key. So this function's job is to re-send the ENTIRE
  // document with one member swapped — every member, every time.
  //
  // Two of them were missing. `browse_rail` had been absent since the
  // rail shipped, so every theme-independent toggle on this page wiped
  // the reader's curation; `mature_content` would have joined it the
  // moment #1116 added the checkbox below, and the symptom would have
  // been the worst kind: a reader opts in, changes a notification
  // channel an hour later, and is silently opted back out of content
  // they had consented to see.
  //
  // It re-GETs first rather than echoing the in-memory `prefs`. That
  // snapshot is as old as the page, and this is not a hypothetical
  // window: browseRail.svelte.ts writes the SAME row from the rail's own
  // drag handlers, so a reader who reorders a chip and then ticks a box
  // here would have had the reorder reverted by a stale echo. The extra
  // round trip costs one read on a settings page; the alternative costs
  // data the reader entered by hand.
  async function savePrefs(patch: Partial<PrefsResponse>): Promise<void> {
    if (!prefs || savingPrefs) return;
    savingPrefs = true;
    try {
      const fresh = await api.GET('/account/preferences', {});
      const base = (fresh.data as unknown as PrefsResponse | undefined) ?? prefs;
      const body = {
        notification_channels: patch.notification_channels ?? base.notification_channels,
        email_cadence: patch.email_cadence ?? base.email_cadence ?? {},
        default_views: patch.default_views ?? base.default_views,
        feed_filters: patch.feed_filters ?? base.feed_filters,
        browse_rail: patch.browse_rail ?? base.browse_rail ?? {},
        mature_content: patch.mature_content ?? base.mature_content ?? {},
      };
      const r = await api.PATCH('/account/preferences', { body });
      if (r.data) {
        prefs = r.data as unknown as PrefsResponse;
        // The feed filter also rides the SESSION (#891), because browse
        // reads it on first paint to explain a shorter feed. Re-pull
        // /auth/me so the banner agrees with the toggle without a
        // reload — the same refresh the theme + language pickers get
        // for free by writing through their own stores.
        void auth.refresh();
        flashSaved();
      } else if (r.error) {
        loadError = (r.error as { error?: string } | undefined)?.error ?? t('account.preferences.notif_save_error');
      }
    } finally {
      savingPrefs = false;
    }
  }

  // The effective channel list for an event — explicit user override
  // wins, otherwise falls back to system defaults. Used to render the
  // toggle state in the UI.
  function resolvedChannelsFor(event: string): string[] {
    if (!prefs) return [];
    const override = prefs.notification_channels[event];
    if (override !== undefined) return override;
    return prefs.default_channels_by_event[event] ?? [];
  }

  // True when the user has an explicit override for this event (vs
  // falling back to defaults). Used to render the "follows system
  // default" hint next to each row.
  function hasOverride(event: string): boolean {
    return prefs?.notification_channels[event] !== undefined;
  }
</script>

<svelte:head><title>{t('account.preferences.title')} — {site.name}</title></svelte:head>

<div class="mb-6 flex flex-wrap items-baseline justify-between gap-3">
  <div>
    <h2 class="text-2xl font-semibold">{t('account.preferences.title')}</h2>
    <p class="text-sm text-fg-muted">{t('account.preferences.intro')}</p>
  </div>
  {#if saved}
    <p role="status" class="rounded border border-success/40 bg-success-container px-3 py-1.5 text-sm text-on-success-container">
      {t('account.preferences.saved')}
    </p>
  {/if}
</div>

<!-- Top row: theme + language sit side-by-side on wider screens since
     each is a single button row that fits comfortably in its half. -->
<div class="mb-6 grid grid-cols-1 gap-6 lg:grid-cols-2">
  <section class="rounded-lg border border-border bg-surface p-4">
    <h3 class="mb-2 text-sm font-medium text-fg">{t('account.preferences.theme_label')}</h3>
    <div class="flex flex-wrap gap-2">
      {#each [
        { code: 'system' as const, label: t('user_menu.theme_system') },
        { code: 'light' as const,  label: t('user_menu.theme_light') },
        { code: 'dark' as const,   label: t('user_menu.theme_dark') },
      ] as opt (opt.code)}
        <button
          type="button"
          onclick={() => pickTheme(opt.code)}
          class={`rounded-md border px-3 py-1.5 text-sm ${theme.pref === opt.code ? 'border-accent bg-accent/10 text-on-accent-container' : 'border-border bg-surface text-fg-muted hover:text-fg'}`}
          aria-pressed={theme.pref === opt.code}
        >
          {opt.label}
        </button>
      {/each}
    </div>
    <p class="mt-2 text-xs text-fg-muted">{t('account.preferences.theme_system_help')}</p>
  </section>

  <section class="rounded-lg border border-border bg-surface p-4">
    <h3 class="mb-2 text-sm font-medium text-fg">{t('account.preferences.language_label')}</h3>
    <div class="flex flex-wrap gap-2">
      <button
        type="button"
        onclick={() => pickLocale('')}
        class={`rounded-md border px-3 py-1.5 text-sm ${lang.pref === '' ? 'border-accent bg-accent/10 text-on-accent-container' : 'border-border bg-surface text-fg-muted hover:text-fg'}`}
        aria-pressed={lang.pref === ''}
      >
        {t('user_menu.theme_system')}
      </button>
      {#each lang.locales as l (l.code)}
        <button
          type="button"
          onclick={() => pickLocale(l.code)}
          class={`rounded-md border px-3 py-1.5 text-sm ${lang.pref === l.code ? 'border-accent bg-accent/10 text-on-accent-container' : 'border-border bg-surface text-fg-muted hover:text-fg'}`}
          aria-pressed={lang.pref === l.code}
        >
          {l.nativeName}
          {#if l.completionPct < 100}
            <span class="text-xs text-fg-muted">({l.completionPct}%)</span>
          {/if}
        </button>
      {/each}
    </div>
    <p class="mt-2 text-xs text-fg-muted">{t('account.preferences.language_system_help')}</p>
  </section>
</div>

<!-- Bottom row: notifications grid takes the wide column (3 of 4 cols
     on xl); default views sit beside it on a single column. On
     smaller screens they stack. -->
<div class="mb-6 grid grid-cols-1 gap-6 xl:grid-cols-4">
  <section class="rounded-lg border border-border bg-surface p-4 xl:col-span-3">
    <header class="mb-3">
      <h3 class="text-sm font-medium text-fg">{t('account.preferences.notif_title')}</h3>
      <p class="text-xs text-fg-muted">{t('account.preferences.notif_intro')}</p>
    </header>

    {#if loadError}
      <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-on-danger-container">{loadError}</p>
    {:else if !prefs}
      <p class="text-xs text-fg-muted">{t('common.loading')}</p>
    {:else}
      <div class="overflow-hidden rounded-lg border border-border">
        <table class="w-full text-sm">
          <thead class="bg-surface text-fg-muted">
            <tr>
              <th class="w-full px-4 py-2 text-left font-medium">{t('account.preferences.notif_event_col')}</th>
              {#each prefs.known_channels as ch (ch)}
                <th class="whitespace-nowrap px-6 py-2 text-center font-medium">{t(`account.preferences.notif_channel_${ch}`)}</th>
              {/each}
            </tr>
          </thead>
          <tbody>
            {#each prefs.known_event_types as event (event)}
              {@const channels = resolvedChannelsFor(event)}
              {@const overridden = hasOverride(event)}
              <tr class="border-t border-border hover:bg-surface/50">
                <td class="px-4 py-2.5">
                  <div class="font-medium">{t(`account.preferences.notif_event_${event}`)}</div>
                  {#if !overridden}
                    <div class="text-xs text-fg-muted">{t('account.preferences.notif_default_hint')}</div>
                  {/if}
                </td>
                {#each prefs.known_channels as ch (ch)}
                  <td class="whitespace-nowrap px-6 py-2.5 text-center">
                    {#if ch !== 'in_app' && IN_APP_ONLY_EVENTS.has(event)}
                      <span class="text-xs text-fg-muted" data-testid="notif-in-app-only">{t('account.preferences.notif_in_app_only')}</span>
                    {:else if ch === 'email'}
                      <select
                        class="rounded border border-border-strong bg-bg px-2 py-1 text-sm"
                        value={cadenceFor(event)}
                        onchange={(e) => setCadence(event, (e.target as HTMLSelectElement).value)}
                        disabled={savingPrefs}
                        aria-label={t('account.preferences.cadence_aria', { event: t(`account.preferences.notif_event_${event}`) })}
                      >
                        {#each CADENCE_OPTIONS as opt (opt)}
                          <option value={opt}>{t(`account.preferences.cadence_${opt}`)}</option>
                        {/each}
                      </select>
                    {:else}
                      <input
                        type="checkbox"
                        class="h-4 w-4"
                        checked={channels.includes(ch)}
                        onchange={() => toggleChannel(event, ch)}
                        disabled={savingPrefs}
                        aria-label={t(`account.preferences.notif_aria_${ch}`, { event: t(`account.preferences.notif_event_${event}`) })}
                      />
                    {/if}
                  </td>
                {/each}
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
  </section>

  <section class="rounded-lg border border-border bg-surface p-4 xl:col-span-1">
    <header class="mb-3">
      <h3 class="text-sm font-medium text-fg">{t('account.preferences.views_title')}</h3>
      <p class="text-xs text-fg-muted">{t('account.preferences.views_intro')}</p>
    </header>

    {#if prefs}
      <div class="space-y-3">
        <label class="block text-sm">
          <span class="mb-1 block font-medium text-fg">{t('account.preferences.views_home_tab')}</span>
          <select
            class="w-full rounded border border-border-strong bg-bg px-2 py-1.5"
            value={prefs.default_views.home_tab ?? ''}
            onchange={(e) => setView('home_tab', (e.target as HTMLSelectElement).value)}
            disabled={savingPrefs}
          >
            {#each HOME_TAB_OPTIONS as opt (opt)}
              <option value={opt}>{opt === '' ? t('account.preferences.views_use_default') : t(`account.preferences.views_home_tab_${opt}`)}</option>
            {/each}
          </select>
        </label>

        <label class="block text-sm">
          <span class="mb-1 block font-medium text-fg">{t('account.preferences.views_browse_layout')}</span>
          <select
            class="w-full rounded border border-border-strong bg-bg px-2 py-1.5"
            value={prefs.default_views.browse_layout ?? ''}
            onchange={(e) => setView('browse_layout', (e.target as HTMLSelectElement).value)}
            disabled={savingPrefs}
          >
            {#each offeredLayoutOptions as opt (opt)}
              <option value={opt}>{opt === '' ? t('account.preferences.views_use_default') : t(`account.preferences.views_browse_layout_${opt}`)}</option>
            {/each}
          </select>
        </label>

        <label class="block text-sm">
          <span class="mb-1 block font-medium text-fg">{t('account.preferences.views_browse_sort')}</span>
          <select
            class="w-full rounded border border-border-strong bg-bg px-2 py-1.5"
            value={prefs.default_views.browse_sort ?? ''}
            onchange={(e) => setView('browse_sort', (e.target as HTMLSelectElement).value)}
            disabled={savingPrefs}
          >
            {#each BROWSE_SORT_OPTIONS as opt (opt)}
              <option value={opt}>{opt === '' ? t('account.preferences.views_use_default') : t(`account.preferences.views_browse_sort_${opt}`)}</option>
            {/each}
          </select>
        </label>
      </div>

      <!-- #891 — a separate block from the view knobs above, because
           they rearrange the same set of posts and this changes which
           posts are in it. The help text spells out the consequence the
           issue flagged: hiding the placeholder also hides #913's
           "Request access" button on the browse grid, so the trade is
           stated up front rather than discovered. -->
      <div class="mt-4 border-t border-border pt-4">
        <h4 class="mb-2 text-sm font-medium text-fg">{t('account.preferences.filters_title')}</h4>
        <label class="flex items-start gap-2 text-sm">
          <input
            type="checkbox"
            class="mt-0.5 h-4 w-4 shrink-0"
            data-testid="pref-show-restricted"
            checked={prefs.feed_filters?.show_restricted ?? false}
            onchange={(e) => setFeedFilter('show_restricted', (e.target as HTMLInputElement).checked)}
            disabled={savingPrefs}
          />
          <span class="font-medium text-fg">{t('account.preferences.filters_show_restricted')}</span>
        </label>
        <p class="mt-1 text-xs text-fg-muted">{t('account.preferences.filters_show_restricted_help')}</p>
      </div>

      <!-- #1116, ADR 0090 — the mature-content opt-in.
           A SIBLING of the feed filters above, not a key inside them,
           and the difference is not filing: those decide how the feed
           arranges content this reader is entitled to either way, this
           decides whether they have consented to be shown a class of
           content at all. It is also composed on the picture plane, so
           it changes deep links and not just the feed.

           HIDDEN ENTIRELY — not disabled — when the operator has
           switched mature content off for this install. A toggle the
           server will not honour is a control that lies: the reader
           would tick it, the PATCH would succeed (the preference is
           storable on any install), and nothing would change. Absence is
           the honest rendering of "this install does not offer that".

           The instance answer rides the session response because it is
           one of three conjuncts and this page only knows one of them;
           see CurrentUser.mature_content_allowed. -->
      {#if auth.user?.matureContentAllowed}
        <div class="mt-4 border-t border-border pt-4">
          <h4 class="mb-2 text-sm font-medium text-fg">{t('account.preferences.mature_title')}</h4>
          <label class="flex items-start gap-2 text-sm">
            <input
              type="checkbox"
              class="mt-0.5 h-4 w-4 shrink-0"
              data-testid="pref-show-mature"
              checked={prefs.mature_content?.show ?? false}
              onchange={(e) => setMatureContent((e.target as HTMLInputElement).checked)}
              disabled={savingPrefs}
            />
            <span class="font-medium text-fg">{t('account.preferences.mature_show')}</span>
          </label>
          <p class="mt-1 text-xs text-fg-muted">{t('account.preferences.mature_show_help')}</p>
        </div>
      {/if}
    {/if}
  </section>
</div>
