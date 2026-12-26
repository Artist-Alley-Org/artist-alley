<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<!--
  The Sharing policies section of Federation -> Shares (#1793, ADR 0111).

  A sharing policy makes ordinary per-object shares for one auto-sync peer:
  of the whole library, of one team's work, or of the assets that match a
  rule. This section lists the policies (one peer's, or every peer's), with
  each one's level, scope, expiry, byte grants and state, and says in words
  why a policy that shares nothing is suspended or its peer held. Each
  policy opens to its exclusions (with the object's title) and the shares
  it made.

  Permissions (ADR 0111 section 16), followed per control as #1788's rule
  asks: reading policies, their exclusions and their shares is
  federation.read or federation.policies.admin; creating, editing and
  revoking a policy, previewing a draft and removing an exclusion are
  federation.policies.admin, held globally (system.admin counts). The
  server checks every request; this only decides what is offered.

  Live policies are listed by default; revoked and expired ones are kept
  as history and shown on request. `reveal(id)` opens one policy (the
  Shares list's "via policy" links call it), widening the list first when
  the policy is not in it.
-->
<script lang="ts">
  import { onMount, tick } from 'svelte';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';
  import SharingPolicyForm from './SharingPolicyForm.svelte';
  import {
    stateName,
    type FieldChoice,
    type PolicyCriterion,
    type PolicyExclusion,
    type PolicyShare,
    type SharePolicy,
    type StateChoice,
  } from './sharingPolicy';

  interface PeerChoice {
    id: string;
    display_name: string;
    instance_url: string;
    trust_tier?: string;
  }

  interface Props {
    peers: PeerChoice[];
    /** The policies loaded now, for the Shares list's labels. */
    policies?: SharePolicy[];
    /** Called after a write that changes which shares exist. */
    onchanged?: () => void;
  }

  let { peers, policies = $bindable([]), onchanged }: Props = $props();

  const canManage = $derived(auth.can('federation.policies.admin'));
  const canRead = $derived(auth.can('federation.read') || canManage);

  let peerFilter = $state('');
  let showEnded = $state(false);
  let loading = $state(false);
  let error = $state('');
  let notice = $state('');
  let creating = $state(false);
  let editingId = $state('');
  let revokeBusyId = $state('');

  interface Detail {
    loading: boolean;
    error: string;
    exclusions: PolicyExclusion[];
    shares: PolicyShare[];
    removeBusy: string;
  }
  let details = $state<Record<string, Detail>>({});

  // Vocabularies: asset fields, workflow states of every asset domain (one
  // per asset type), and teams. Loaded once, when a form opens or a listed
  // policy names a field, a state or a team.
  let fields = $state<FieldChoice[]>([]);
  let states = $state<StateChoice[]>([]);
  let teams = $state<{ id: string; name: string }[]>([]);
  let teamsAvailable = $state(false);
  let vocabLoaded = false;

  // Titles of excluded and shared objects, by `kind:id`: null while asked
  // for, false when the object cannot be read by this viewer (or is gone).
  let titles = $state<Record<string, string | null | false>>({});

  // Each policy creator's username, by user ref (#1817): null while asked
  // for, false when the user cannot be read (the ref is shown instead).
  let creators = $state<Record<number, string | null | false>>({});

  const peerById = $derived.by(() => {
    const m: Record<string, PeerChoice> = {};
    for (const p of peers) m[p.id] = p;
    return m;
  });

  const fieldById = $derived.by(() => {
    const m: Record<string, FieldChoice> = {};
    for (const f of fields) m[f.id] = f;
    return m;
  });

  const stateById = $derived.by(() => {
    const m: Record<string, StateChoice> = {};
    for (const s of states) m[s.id] = s;
    return m;
  });

  onMount(() => {
    if (canRead) void load();
  });

  export async function refresh(): Promise<void> {
    await load();
    for (const id of Object.keys(details)) void loadDetail(id);
  }

  export async function reveal(id: string): Promise<void> {
    if (!policies.some((p) => p.id === id)) {
      peerFilter = '';
      showEnded = true;
      await load();
    }
    if (!details[id]) await toggleDetail(id);
    await tick();
    const el = document.getElementById(`policy-${id}`);
    el?.scrollIntoView({ block: 'start' });
    el?.focus();
  }

  async function load(): Promise<void> {
    error = '';
    loading = true;
    const query: { peer_id?: string; live_only?: boolean } = { live_only: !showEnded };
    if (peerFilter) query.peer_id = peerFilter;
    const r = await api.GET('/admin/federation/policies', { params: { query } });
    loading = false;
    if (r.error || !r.data) {
      error = t('admin.federation.policies.load_error');
      return;
    }
    policies = r.data.items;
    void loadCreators(policies);
    if (policies.some((p) => p.includes.length + p.excludes.length > 0 || p.level === 'team')) void ensureVocab();
  }

  async function ensureVocab(): Promise<void> {
    if (vocabLoaded) return;
    vocabLoaded = true;
    const [fr, tr, teamR] = await Promise.all([
      api.GET('/fields', { params: { query: { subject_kind: 'asset' } } }),
      api.GET('/asset_types', {}),
      api.GET('/teams', { params: { query: { limit: 500 } } }),
    ]);
    if (!fr.error && Array.isArray(fr.data)) {
      // A mirrored field (title, description) is a view onto an asset
      // column, not a custom value, and a criterion cannot name it.
      fields = (fr.data as (FieldChoice & { mirrors_column?: string | null; subject_kind?: string })[])
        .filter((f) => !f.mirrors_column && (f.subject_kind ?? 'asset') === 'asset')
        .map((f) => ({ id: f.id, code: f.code, label: f.label, type: f.type, options: f.options ?? null }));
    }
    const domains = ['asset:1'];
    if (!tr.error && Array.isArray(tr.data)) {
      for (const at of tr.data) {
        const d = `asset:${at.ref}`;
        if (!domains.includes(d)) domains.push(d);
      }
    }
    // One request per asset domain: /workflow/states answers one domain.
    const answers = await Promise.all(
      domains.map((domain) => api.GET('/workflow/states', { params: { query: { domain } } })),
    );
    const all: StateChoice[] = [];
    for (const a of answers) {
      if (!a.error && Array.isArray(a.data)) {
        for (const s of a.data) all.push({ id: s.id, domain: s.domain, code: s.code, label: s.label, is_terminal: s.is_terminal });
      }
    }
    states = all;
    if (!teamR.error && teamR.data) {
      teams = (teamR.data.items ?? []).map((x) => ({ id: x.id, name: x.name }));
      teamsAvailable = true;
    }
  }

  // A state's name in a criterion: its label, with no asset type name,
  // since a state of any asset domain matches an asset of any type (#1813,
  // #1817); the domain only tells apart two states of the same name.
  function stateLabel(s: StateChoice): string {
    const n = stateName(s, states);
    return n.domain ? t('admin.federation.policies.state_option', { label: n.label, domain: n.domain }) : n.label;
  }

  async function loadCreators(list: SharePolicy[]): Promise<void> {
    const refs = [...new Set(list.map((p) => p.created_by_user_ref))].filter((ref) => !(ref in creators));
    for (const ref of refs) creators[ref] = null;
    await Promise.all(
      refs.map(async (ref) => {
        const r = await api.GET('/users/{ref}', { params: { path: { ref } } });
        creators[ref] = !r.error && r.data?.username ? r.data.username : false;
      }),
    );
  }

  function creatorName(ref: number): string {
    return creators[ref] || t('admin.federation.policies.created_by_ref', { ref });
  }

  async function openCreate(): Promise<void> {
    editingId = '';
    notice = '';
    creating = true;
    await ensureVocab();
  }

  async function openEdit(p: SharePolicy): Promise<void> {
    creating = false;
    notice = '';
    await ensureVocab();
    editingId = p.id;
  }

  function saved(p: SharePolicy, wasEdit: boolean): void {
    creating = false;
    editingId = '';
    notice = wasEdit ? t('admin.federation.policies.saved_edit') : t('admin.federation.policies.saved_create');
    void load().then(() => {
      if (details[p.id]) void loadDetail(p.id);
    });
    onchanged?.();
  }

  async function revokePolicy(p: SharePolicy): Promise<void> {
    if (!confirm(t('admin.federation.policies.confirm_revoke', { peer: peerName(p.peer_id) }))) return;
    revokeBusyId = p.id;
    const r = await api.DELETE('/admin/federation/policies/{id}', { params: { path: { id: p.id } } });
    revokeBusyId = '';
    if (r.error) {
      error = t('admin.federation.policies.revoke_error', {
        error: (r.error as { error?: string }).error ?? String(r.response.status),
      });
      return;
    }
    notice = t('admin.federation.policies.revoked_notice');
    await load();
    if (details[p.id]) void loadDetail(p.id);
    onchanged?.();
  }

  async function toggleDetail(id: string): Promise<void> {
    if (details[id]) {
      const next = { ...details };
      delete next[id];
      details = next;
      return;
    }
    details[id] = { loading: true, error: '', exclusions: [], shares: [], removeBusy: '' };
    await loadDetail(id);
  }

  async function loadDetail(id: string): Promise<void> {
    if (!details[id]) return;
    details[id].loading = true;
    const [ex, sh] = await Promise.all([
      api.GET('/admin/federation/policies/{id}/exclusions', { params: { path: { id } } }),
      api.GET('/admin/federation/policies/{id}/shares', { params: { path: { id }, query: { limit: 100 } } }),
    ]);
    const d = details[id];
    if (!d) return;
    d.loading = false;
    if (ex.error || sh.error || !ex.data || !sh.data) {
      d.error = t('admin.federation.policies.detail_error');
      return;
    }
    d.error = '';
    d.exclusions = ex.data.items;
    d.shares = sh.data.items;
    void loadTitles([
      ...d.exclusions.map((x) => ({ kind: x.object_kind, id: x.object_id })),
      ...d.shares.slice(0, 50).map((x) => ({ kind: x.share.object_kind, id: x.share.object_id })),
    ]);
  }

  async function loadTitles(objs: { kind: string; id: string }[]): Promise<void> {
    const wanted = objs.filter((o) => (o.kind === 'asset' || o.kind === 'post') && !(`${o.kind}:${o.id}` in titles));
    const unique = [...new Map(wanted.map((o) => [`${o.kind}:${o.id}`, o])).values()];
    for (const o of unique) titles[`${o.kind}:${o.id}`] = null;
    await Promise.all(
      unique.map(async (o) => {
        const r =
          o.kind === 'asset'
            ? await api.GET('/assets/{id}', { params: { path: { id: o.id } } })
            : await api.GET('/posts/{id}', { params: { path: { id: o.id } } });
        // A restricted card (the viewer may not read the object) carries no
        // title: that is "not available", not "untitled".
        const d = !r.error && r.data ? (r.data as { title?: string; restricted?: boolean }) : null;
        titles[`${o.kind}:${o.id}`] = d && !d.restricted && typeof d.title === 'string' ? d.title : false;
      }),
    );
  }

  function titleOf(kind: string, id: string): string {
    const v = titles[`${kind}:${id}`];
    if (v === undefined || v === null) return t('admin.federation.policies.title_loading');
    if (v === false) return t('admin.federation.policies.title_unavailable');
    return v || t('admin.federation.policies.untitled');
  }

  async function removeExclusion(p: SharePolicy, x: PolicyExclusion): Promise<void> {
    if (!confirm(t('admin.federation.policies.confirm_remove_exclusion', { title: titleOf(x.object_kind, x.object_id) }))) return;
    const d = details[p.id];
    if (d) d.removeBusy = `${x.object_kind}:${x.object_id}`;
    const r = await api.DELETE('/admin/federation/policies/{id}/exclusions/{object_kind}/{object_id}', {
      params: { path: { id: p.id, object_kind: x.object_kind, object_id: x.object_id } },
    });
    if (details[p.id]) details[p.id].removeBusy = '';
    if (r.error) {
      if (details[p.id]) {
        details[p.id].error = t('admin.federation.policies.remove_exclusion_error', {
          error: (r.error as { error?: string }).error ?? String(r.response.status),
        });
      }
      return;
    }
    await load();
    await loadDetail(p.id);
    onchanged?.();
  }

  function peerName(id: string): string {
    const p = peerById[id];
    return p ? p.display_name || p.instance_url : id.slice(0, 8);
  }

  function teamName(id: string | null | undefined): string {
    if (!id) return '';
    return teams.find((x) => x.id === id)?.name ?? id.slice(0, 8);
  }

  function describe(p: SharePolicy): string {
    return t(`admin.federation.policies.describe_${p.level}`, { peer: peerName(p.peer_id), team: teamName(p.team_id) });
  }

  function criterionText(c: PolicyCriterion): string {
    if (c.kind === 'workflow_state') {
      const names = (c.state_ids ?? []).map((id) => {
        const s = stateById[id];
        return s ? stateLabel(s) : id.slice(0, 8);
      });
      return t('admin.federation.policies.criterion_states_text', { states: names.join(', ') });
    }
    const f = c.field_id ? fieldById[c.field_id] : undefined;
    const values = [
      ...(c.value_texts ?? []),
      ...(c.value_options ?? []),
      ...(c.value_refs ?? []),
      ...(c.value_dates ?? []),
      ...(c.value_nums ?? []).map((n) => String(n)),
    ];
    return t('admin.federation.policies.criterion_field_text', {
      field: f ? f.label || f.code : (c.field_id ?? '').slice(0, 8),
      values: values.join(', '),
    });
  }

  function stateText(p: SharePolicy): string {
    return t(`admin.federation.policies.state_${p.state}`);
  }

  function stateClass(p: SharePolicy): string {
    if (p.state === 'active') return 'bg-accent-container text-on-accent-container';
    if (p.state === 'suspended') return 'bg-warning/20 text-warning';
    return 'bg-surface-elevated text-fg-muted';
  }

  function when(iso: string | null | undefined): string {
    return iso ? new Date(iso).toLocaleString() : '';
  }

  function live(p: SharePolicy): boolean {
    return p.state === 'active' || p.state === 'suspended';
  }

  function shareStatus(s: PolicyShare): string {
    if (!s.share.revoked_at) {
      return s.linked ? t('admin.federation.policies.share_live') : t('admin.federation.policies.share_live_other');
    }
    return t('admin.federation.policies.share_ended', {
      reason: t(`admin.federation.policies.end_reason_${s.end_reason ?? 'other'}`),
    });
  }

  function kindText(kind: string): string {
    return t(`admin.federation.policies.kind_${kind}`);
  }
</script>

{#if canRead}
  <section class="mb-6 rounded border border-border bg-bg-soft p-4" aria-labelledby="sharing-policies-heading" data-testid="sharing-policies">
    <h3 id="sharing-policies-heading" class="mb-1 text-sm font-semibold uppercase tracking-wide text-fg-muted">
      {t('admin.federation.policies.heading')}
    </h3>
    <p class="mb-3 text-sm text-fg-muted">{t('admin.federation.policies.intro')}</p>

    <div class="mb-3 flex flex-wrap items-end gap-3">
      <label class="flex min-w-0 flex-col text-sm">
        <span class="text-xs text-fg-muted">{t('admin.federation.policies.filter_peer_label')}</span>
        <select
          bind:value={peerFilter}
          onchange={() => void load()}
          class="max-w-full rounded border border-border-strong bg-bg px-3 py-2"
          data-testid="policy-filter-peer"
        >
          <option value="">{t('admin.federation.policies.filter_all_peers')}</option>
          {#each peers as p (p.id)}
            <option value={p.id}>{t('admin.federation.policies.peer_option', { name: p.display_name || p.instance_url, url: p.instance_url })}</option>
          {/each}
        </select>
      </label>
      <label class="inline-flex items-center gap-2 text-sm">
        <input type="checkbox" bind:checked={showEnded} onchange={() => void load()} data-testid="policy-show-ended" />
        {t('admin.federation.policies.show_ended')}
      </label>
      {#if canManage && !creating}
        <button
          type="button"
          class="rounded bg-accent px-4 py-2 text-sm text-on-accent hover:bg-accent-strong"
          onclick={openCreate}
          data-testid="policy-new"
        >{t('admin.federation.policies.new')}</button>
      {/if}
    </div>

    {#if notice}
      <p class="mb-2 text-sm text-success" role="status">{notice}</p>
    {/if}
    {#if error}
      <p class="mb-2 text-sm text-danger" role="alert">{error}</p>
    {/if}

    {#if creating && canManage}
      <div class="mb-4">
        <SharingPolicyForm
          {peers}
          {teams}
          {teamsAvailable}
          {fields}
          {states}
          {stateLabel}
          initialPeerId={peerFilter}
          onsaved={(p) => saved(p, false)}
          oncancel={() => (creating = false)}
        />
      </div>
    {/if}

    {#if loading && policies.length === 0}
      <p class="text-sm text-fg-muted">{t('admin.federation.policies.loading')}</p>
    {:else if policies.length === 0 && !error}
      <p class="text-sm text-fg-muted" data-testid="policy-empty">
        {showEnded ? t('admin.federation.policies.empty_any') : t('admin.federation.policies.empty_live')}
      </p>
    {:else}
      <ul class="flex flex-col gap-3">
        {#each policies as p (p.id)}
          {@const d = details[p.id]}
          <li
            id={`policy-${p.id}`}
            tabindex="-1"
            class="rounded border border-border bg-bg p-3 focus:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            data-testid="policy-card"
            data-policy-id={p.id}
            data-policy-state={p.state}
          >
            <div class="flex flex-wrap items-baseline gap-2">
              <span class="font-medium">{t(`admin.federation.policies.level_${p.level}`)}</span>
              <span class="text-sm text-fg-muted">{peerName(p.peer_id)}</span>
              <span class={`rounded px-1.5 py-0.5 text-[10px] font-medium ${stateClass(p)}`} data-testid="policy-state">{stateText(p)}</span>
              {#if p.peer_held && live(p)}
                <span class="rounded bg-warning/20 px-1.5 py-0.5 text-[10px] font-medium text-warning">{t('admin.federation.policies.held_badge')}</span>
              {/if}
              <span class="font-mono text-xs text-fg-muted">{p.id.slice(0, 8)}</span>
            </div>
            <p class="mt-1 text-sm">{describe(p)}</p>
            {#if p.state === 'suspended'}
              <p class="mt-1 text-sm text-warning" data-testid="policy-suspended-reason">
                {t('admin.federation.policies.suspended_because', {
                  reason: t(`admin.federation.policies.suspended_reason_${p.suspended_reason ?? 'unknown'}`),
                })}
              </p>
            {/if}
            {#if p.peer_held && live(p)}
              <p class="mt-1 text-sm text-warning" data-testid="policy-held-reason">
                {t('admin.federation.policies.held_because', {
                  reason: t(`admin.federation.policies.held_reason_${p.peer_held_reason ?? 'unknown'}`),
                })}
              </p>
            {/if}
            {#if p.includes.length > 0 || p.excludes.length > 0}
              <ul class="mt-1 text-sm">
                {#each p.includes as c, i (i)}
                  <li>{t('admin.federation.policies.include_prefix', { text: criterionText(c) })}</li>
                {/each}
                {#each p.excludes as c, i (i)}
                  <li>{t('admin.federation.policies.exclude_prefix', { text: criterionText(c) })}</li>
                {/each}
              </ul>
            {/if}
            <dl class="mt-2 grid grid-cols-[max-content_1fr] gap-x-4 gap-y-0.5 text-xs">
              <dt class="text-fg-muted">{t('admin.federation.policies.scope_label')}</dt>
              <dd>{t(`admin.federation.shares.scope_${p.scope}`)}</dd>
              <dt class="text-fg-muted">{t('admin.federation.policies.expires_label')}</dt>
              <dd data-testid="policy-expires-text">{p.expires_at ? when(p.expires_at) : t('admin.federation.policies.expires_never')}</dd>
              <dt class="text-fg-muted">{t('admin.federation.policies.originals_label')}</dt>
              <dd>{p.allow_original ? t('admin.federation.policies.allowed') : t('admin.federation.policies.not_allowed')}</dd>
              <dt class="text-fg-muted">{t('admin.federation.policies.access_copies_label')}</dt>
              <dd>{p.allow_access_copies ? t('admin.federation.policies.allowed') : t('admin.federation.policies.not_allowed')}</dd>
              <dt class="text-fg-muted">{t('admin.federation.policies.exclusions_label')}</dt>
              <dd data-testid="policy-exclusion-count">{p.exclusion_count.toLocaleString()}</dd>
              <dt class="text-fg-muted">{t('admin.federation.policies.created_label')}</dt>
              <dd data-testid="policy-created-text">{t('admin.federation.policies.created_text', { when: when(p.created_at), user: creatorName(p.created_by_user_ref) })}</dd>
              {#if p.revoked_at}
                <dt class="text-fg-muted">{t('admin.federation.policies.revoked_label')}</dt>
                <dd>{when(p.revoked_at)}</dd>
              {/if}
            </dl>

            <div class="mt-2 flex flex-wrap gap-2">
              <button
                type="button"
                class="rounded border border-border-strong px-2 py-1 text-xs hover:bg-bg-soft"
                aria-expanded={d ? 'true' : 'false'}
                onclick={() => toggleDetail(p.id)}
                data-testid="policy-details"
              >{d ? t('admin.federation.policies.hide_details') : t('admin.federation.policies.show_details')}</button>
              {#if canManage && live(p)}
                <button
                  type="button"
                  class="rounded border border-border-strong px-2 py-1 text-xs hover:bg-bg-soft"
                  onclick={() => openEdit(p)}
                  data-testid="policy-edit"
                >{t('admin.federation.policies.edit')}</button>
                <button
                  type="button"
                  class="rounded border border-danger/40 px-2 py-1 text-xs text-danger hover:bg-danger/10 disabled:opacity-50"
                  disabled={revokeBusyId === p.id}
                  onclick={() => revokePolicy(p)}
                  data-testid="policy-revoke"
                >{revokeBusyId === p.id ? t('admin.federation.policies.revoking') : t('admin.federation.policies.revoke')}</button>
              {/if}
            </div>

            {#if editingId === p.id && canManage}
              <div class="mt-3">
                <SharingPolicyForm
                  {peers}
                  {teams}
                  {teamsAvailable}
                  {fields}
                  {states}
                  {stateLabel}
                  editing={p}
                  onsaved={(np) => saved(np, true)}
                  oncancel={() => (editingId = '')}
                />
              </div>
            {/if}

            {#if d}
              <div class="mt-3 flex flex-col gap-3 border-t border-border pt-3 text-sm" data-testid="policy-detail">
                {#if d.loading && d.exclusions.length === 0 && d.shares.length === 0}
                  <p class="text-fg-muted">{t('admin.federation.policies.loading')}</p>
                {/if}
                {#if d.error}
                  <p class="text-danger" role="alert">{d.error}</p>
                {/if}
                <div>
                  <h4 class="text-xs font-semibold uppercase tracking-wide text-fg-muted">{t('admin.federation.policies.exclusions_heading')}</h4>
                  <p class="mb-1 text-xs text-fg-muted">{t('admin.federation.policies.exclusions_hint')}</p>
                  {#if d.exclusions.length === 0}
                    <p class="text-fg-muted">{t('admin.federation.policies.exclusions_none')}</p>
                  {:else}
                    <ul class="flex flex-col gap-1" data-testid="policy-exclusions">
                      {#each d.exclusions as x (`${x.object_kind}:${x.object_id}`)}
                        <li class="flex flex-wrap items-baseline gap-2" data-testid="policy-exclusion" data-object-id={x.object_id}>
                          <span class="min-w-0 break-words font-medium" data-testid="policy-exclusion-title">{titleOf(x.object_kind, x.object_id)}</span>
                          <span class="text-xs text-fg-muted">{kindText(x.object_kind)}</span>
                          <span class="font-mono text-xs text-fg-muted">{x.object_id.slice(0, 8)}</span>
                          <span class="text-xs text-fg-muted">
                            {x.from_share_id
                              ? t('admin.federation.policies.exclusion_from_revoke', { when: when(x.created_at) })
                              : t('admin.federation.policies.exclusion_direct', { when: when(x.created_at) })}
                          </span>
                          {#if canManage && live(p)}
                            <button
                              type="button"
                              class="rounded border border-border-strong px-2 py-0.5 text-xs hover:bg-bg-soft disabled:opacity-50"
                              disabled={d.removeBusy === `${x.object_kind}:${x.object_id}`}
                              onclick={() => removeExclusion(p, x)}
                              data-testid="policy-exclusion-remove"
                            >{t('admin.federation.policies.remove_exclusion')}</button>
                          {/if}
                        </li>
                      {/each}
                    </ul>
                  {/if}
                </div>
                <div>
                  <h4 class="text-xs font-semibold uppercase tracking-wide text-fg-muted">{t('admin.federation.policies.shares_heading')}</h4>
                  {#if d.shares.length === 0}
                    <p class="text-fg-muted">{t('admin.federation.policies.shares_none')}</p>
                  {:else}
                    <ul class="flex flex-col gap-1" data-testid="policy-shares">
                      {#each d.shares as s (s.share.id)}
                        <li
                          class="flex flex-wrap items-baseline gap-2"
                          data-testid="policy-share"
                          data-share-id={s.share.id}
                          data-object-id={s.share.object_id}
                          data-live={s.share.revoked_at ? 'false' : 'true'}
                        >
                          <span class="min-w-0 break-words">{titleOf(s.share.object_kind, s.share.object_id)}</span>
                          <span class="text-xs text-fg-muted">{kindText(s.share.object_kind)}</span>
                          <span class="font-mono text-xs text-fg-muted">{s.share.object_id.slice(0, 8)}</span>
                          <span class="text-xs">{shareStatus(s)}</span>
                        </li>
                      {/each}
                    </ul>
                  {/if}
                </div>
              </div>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  </section>
{/if}
