<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<!--
  Create or edit one sharing policy (#1793, ADR 0111 sections 10, 12, 17).

  Preview before save. Save stays unavailable until a preview has run for
  the draft exactly as it is now: the preview is kept with the key of the
  draft it answered (sharingPolicy.ts draftKey), and any change to the
  draft gives a different key, so the old answer stops counting and is
  hidden. A late answer for an earlier draft is dropped. The preview shows
  the counts, the first page, how many objects a live manual share
  already covers, and the would-be state, in words: a draft that would be
  suspended, or whose peer is held, says so, and is not offered Save,
  because the server refuses a create or an edit for exactly those peers.

  An edit replaces the policy as a whole (FederationSharePolicyUpdate):
  the form starts from the stored policy and sends every editable value,
  the stored expiry included unless the person changed it (omitting it
  would clear it). The peer, level and team are not editable and are
  shown as text. The preview of an edit is the create-shaped body built
  from the policy plus the edit; its manual-share count is the viewer's,
  since a preview's would-be creator is the caller.
-->
<script lang="ts">
  import { api } from '$api/client';
  import { t } from '$stores/lang.svelte';
  import PolicyCriteriaEditor from './PolicyCriteriaEditor.svelte';
  import {
    createBody,
    draftFromPolicy,
    draftKey,
    draftProblem,
    emptyDraft,
    keptExpiry,
    previewBody,
    saveBlock,
    updateBody,
    type FieldChoice,
    type PolicyDraft,
    type PolicyPreview,
    type SharePolicy,
    type StateChoice,
  } from './sharingPolicy';

  interface PeerChoice {
    id: string;
    display_name: string;
    instance_url: string;
    trust_tier?: string;
  }

  interface TeamChoice {
    id: string;
    name: string;
  }

  interface Props {
    peers: PeerChoice[];
    teams: TeamChoice[];
    teamsAvailable: boolean;
    fields: FieldChoice[];
    states: StateChoice[];
    /** A state's name in a criterion (#1817). */
    stateLabel: (s: StateChoice) => string;
    editing?: SharePolicy | null;
    initialPeerId?: string;
    onsaved: (p: SharePolicy) => void;
    oncancel: () => void;
  }

  let {
    peers,
    teams,
    teamsAvailable,
    fields,
    states,
    stateLabel,
    editing = null,
    initialPeerId = '',
    onsaved,
    oncancel,
  }: Props = $props();

  // The form is mounted once per policy (or per create), so reading the
  // props once here is the intent: the draft is the person's from now on.
  // svelte-ignore state_referenced_locally
  const kept = editing ? keptExpiry(editing) : null;
  // svelte-ignore state_referenced_locally
  let draft = $state<PolicyDraft>(editing ? draftFromPolicy(editing) : emptyDraft(initialPeerId));
  // svelte-ignore state_referenced_locally
  const formId = editing ? `policy-edit-${editing.id.slice(0, 8)}` : 'policy-create';

  const currentKey = $derived(draftKey(draft, editing, kept));
  const problem = $derived(draftProblem(draft));

  let preview = $state<PolicyPreview | null>(null);
  let previewKey = $state('');
  let previewBusy = $state(false);
  let previewError = $state('');
  let previewGeneration = 0;

  let saveBusy = $state(false);
  let saveError = $state('');

  const previewCurrent = $derived(preview !== null && previewKey === currentKey);
  const block = $derived(problem ? 'no_preview' : saveBlock(preview, previewKey, currentKey));

  const peerById = $derived.by(() => {
    const m: Record<string, PeerChoice> = {};
    for (const p of peers) m[p.id] = p;
    return m;
  });

  function peerName(id: string): string {
    const p = peerById[id];
    return p ? p.display_name || p.instance_url : id.slice(0, 8);
  }

  function teamName(id: string): string {
    return teams.find((x) => x.id === id)?.name ?? id.slice(0, 8);
  }

  function errorText(r: { error?: unknown; response: Response }): string {
    return (r.error as { error?: string } | undefined)?.error ?? String(r.response.status);
  }

  async function runPreview(): Promise<void> {
    previewError = '';
    if (problem) {
      previewError = t(`admin.federation.policies.problem_${problem}`);
      return;
    }
    const key = currentKey;
    const generation = ++previewGeneration;
    previewBusy = true;
    const r = await api.POST('/admin/federation/policies/preview', {
      params: { query: { limit: 20 } },
      body: previewBody(draft, editing, kept),
    });
    // Stale: a newer preview started, or the draft changed meanwhile.
    if (generation !== previewGeneration) return;
    previewBusy = false;
    if (key !== currentKey) return;
    if (r.error || !r.data) {
      preview = null;
      previewKey = '';
      previewError = t('admin.federation.policies.preview_error', { error: errorText(r) });
      return;
    }
    preview = r.data as PolicyPreview;
    previewKey = key;
  }

  async function save(e: SubmitEvent): Promise<void> {
    e.preventDefault();
    if (block !== '' || saveBusy) return;
    saveError = '';
    saveBusy = true;
    const r = editing
      ? await api.PUT('/admin/federation/policies/{id}', {
          params: { path: { id: editing.id } },
          body: updateBody(draft, editing, kept),
        })
      : await api.POST('/admin/federation/policies', { body: createBody(draft) });
    saveBusy = false;
    if (r.error || !r.data) {
      saveError = t('admin.federation.policies.save_error', { error: errorText(r) });
      return;
    }
    onsaved(r.data as SharePolicy);
  }

  function countText(n: number, kind: 'assets' | 'posts'): string {
    return t(`admin.federation.policies.count_${kind}_${n === 1 ? 'one' : 'other'}`, { n: n.toLocaleString() });
  }

  // The sentence that says what the draft shares, with its counts (#1793:
  // a whole-library policy is described as exactly that).
  function coverageSentence(p: PolicyPreview): string {
    const vars = {
      peer: peerName(editing?.peer_id ?? draft.peer_id),
      assets: countText(p.assets.count, 'assets'),
      posts: countText(p.posts.count, 'posts'),
      team: teamName(editing?.team_id ?? draft.team_id),
    };
    const level = editing?.level ?? draft.level;
    return t(`admin.federation.policies.preview_sentence_${level}`, vars);
  }

  function manualSentence(p: PolicyPreview): string {
    const a = p.assets.manual_share_count;
    const s = p.posts.manual_share_count;
    if (a + s === 0) return t('admin.federation.policies.preview_manual_none');
    return t('admin.federation.policies.preview_manual', {
      assets: countText(a, 'assets'),
      posts: countText(s, 'posts'),
    });
  }

  const BLOCK_KEYS: Record<string, string> = {
    no_preview: 'admin.federation.policies.save_needs_preview',
    stale_preview: 'admin.federation.policies.save_stale_preview',
    suspended: 'admin.federation.policies.save_suspended',
    held: 'admin.federation.policies.save_held',
  };
</script>

<form
  class="flex flex-col gap-3 rounded border border-border bg-bg p-3"
  onsubmit={save}
  data-testid={editing ? 'policy-edit-form' : 'policy-create-form'}
  aria-labelledby={`${formId}-heading`}
>
  <h4 id={`${formId}-heading`} class="text-sm font-semibold">
    {editing ? t('admin.federation.policies.edit_heading') : t('admin.federation.policies.create_heading')}
  </h4>

  {#if editing}
    <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
      <dt class="text-fg-muted">{t('admin.federation.policies.peer_label')}</dt>
      <dd>{peerName(editing.peer_id)}</dd>
      <dt class="text-fg-muted">{t('admin.federation.policies.level_label')}</dt>
      <dd>{t(`admin.federation.policies.level_${editing.level}`)}</dd>
      {#if editing.level === 'team' && editing.team_id}
        <dt class="text-fg-muted">{t('admin.federation.policies.team_label')}</dt>
        <dd>{teamName(editing.team_id)}</dd>
      {/if}
    </dl>
    <p class="text-xs text-fg-muted">{t('admin.federation.policies.edit_fixed_note')}</p>
  {:else}
    <div class="flex flex-wrap items-end gap-3">
      <label class="flex min-w-0 flex-col text-sm">
        <span class="text-xs text-fg-muted">{t('admin.federation.policies.peer_label')}</span>
        <select
          bind:value={draft.peer_id}
          class="max-w-full rounded border border-border-strong bg-bg px-3 py-2"
          name="policy_peer"
          data-testid="policy-peer"
        >
          <option value="">{t('admin.federation.policies.peer_pick')}</option>
          {#each peers as p (p.id)}
            <option value={p.id}>
              {p.trust_tier === 'auto-sync'
                ? t('admin.federation.policies.peer_option_ready', { name: p.display_name || p.instance_url })
                : t('admin.federation.policies.peer_option_not_auto_sync', { name: p.display_name || p.instance_url })}
            </option>
          {/each}
        </select>
      </label>
      <label class="flex flex-col text-sm">
        <span class="text-xs text-fg-muted">{t('admin.federation.policies.level_label')}</span>
        <select bind:value={draft.level} class="rounded border border-border-strong bg-bg px-3 py-2" name="policy_level" data-testid="policy-level">
          <option value="library">{t('admin.federation.policies.level_library')}</option>
          <option value="team">{t('admin.federation.policies.level_team')}</option>
          <option value="rule">{t('admin.federation.policies.level_rule')}</option>
        </select>
      </label>
      {#if draft.level === 'team'}
        {#if teamsAvailable}
          <label class="flex min-w-0 flex-col text-sm">
            <span class="text-xs text-fg-muted">{t('admin.federation.policies.team_label')}</span>
            <select bind:value={draft.team_id} class="max-w-full rounded border border-border-strong bg-bg px-3 py-2" name="policy_team">
              <option value="">{t('admin.federation.policies.team_pick')}</option>
              {#each teams as tm (tm.id)}
                <option value={tm.id}>{tm.name}</option>
              {/each}
            </select>
          </label>
        {:else}
          <label class="flex min-w-0 flex-col text-sm">
            <span class="text-xs text-fg-muted">{t('admin.federation.policies.team_id_label')}</span>
            <input
              type="text"
              bind:value={draft.team_id}
              class="w-80 max-w-full rounded border border-border-strong bg-bg px-3 py-2 font-mono text-xs"
              placeholder="00000000-0000-0000-0000-000000000000"
              autocomplete="off"
            />
          </label>
        {/if}
      {/if}
    </div>
    <p class="text-xs text-fg-muted">{t(`admin.federation.policies.level_${draft.level}_hint`)}</p>
  {/if}

  {#if (editing?.level ?? draft.level) === 'rule'}
    <div>
      <h5 class="mb-1 text-xs font-semibold uppercase tracking-wide text-fg-muted">{t('admin.federation.policies.includes_heading')}</h5>
      <p class="mb-2 text-xs text-fg-muted">{t('admin.federation.policies.includes_hint')}</p>
      <PolicyCriteriaEditor bind:criteria={draft.includes} role="include" {fields} {states} {stateLabel} idPrefix={formId} />
    </div>
  {/if}

  <div>
    <h5 class="mb-1 text-xs font-semibold uppercase tracking-wide text-fg-muted">{t('admin.federation.policies.excludes_heading')}</h5>
    <p class="mb-2 text-xs text-fg-muted">{t('admin.federation.policies.excludes_hint')}</p>
    <PolicyCriteriaEditor bind:criteria={draft.excludes} role="exclude" {fields} {states} {stateLabel} idPrefix={formId} />
  </div>

  <div class="flex flex-wrap items-end gap-3">
    <label class="flex flex-col text-sm">
      <span class="text-xs text-fg-muted">{t('admin.federation.policies.scope_label')}</span>
      <select bind:value={draft.scope} class="rounded border border-border-strong bg-bg px-3 py-2" name="policy_scope">
        <option value="view">{t('admin.federation.shares.scope_view')}</option>
        <option value="comment">{t('admin.federation.shares.scope_comment')}</option>
        <option value="annotate">{t('admin.federation.shares.scope_annotate')}</option>
        <option value="remix">{t('admin.federation.shares.scope_remix')}</option>
      </select>
    </label>
    <label class="flex flex-col text-sm">
      <span class="text-xs text-fg-muted">{t('admin.federation.policies.expires_label')}</span>
      <input
        type="datetime-local"
        bind:value={draft.expires}
        class="rounded border border-border-strong bg-bg px-3 py-2"
        name="policy_expires"
        aria-describedby={`${formId}-expires-hint`}
        data-testid="policy-expires"
      />
    </label>
  </div>
  <p id={`${formId}-expires-hint`} class="-mt-2 text-xs text-fg-muted">
    {editing && kept ? t('admin.federation.policies.expires_hint_edit') : t('admin.federation.policies.expires_hint')}
  </p>

  <div class="flex flex-col gap-2 rounded border border-border p-3 text-sm">
    <label class="inline-flex items-start gap-2">
      <input type="checkbox" bind:checked={draft.allow_original} class="mt-1" name="policy_allow_original" />
      <span>
        <span class="font-medium">{t('admin.federation.policies.allow_original_label')}</span>
        <span class="block text-xs text-fg-muted">{t('admin.federation.policies.allow_original_hint')}</span>
      </span>
    </label>
    <label class="inline-flex items-start gap-2">
      <input type="checkbox" bind:checked={draft.allow_access_copies} class="mt-1" name="policy_allow_access_copies" />
      <span>
        <span class="font-medium">{t('admin.federation.policies.allow_access_copies_label')}</span>
        <span class="block text-xs text-fg-muted">{t('admin.federation.policies.allow_access_copies_hint')}</span>
      </span>
    </label>
  </div>

  <div class="rounded border border-border p-3" data-testid="policy-preview">
    <div class="flex flex-wrap items-center gap-3">
      <span class="text-sm font-medium">{t('admin.federation.policies.preview_heading')}</span>
      <button
        type="button"
        class="rounded border border-border-strong px-3 py-1 text-sm hover:bg-bg-soft disabled:opacity-50"
        disabled={previewBusy}
        onclick={runPreview}
        data-testid="policy-preview-run"
      >{previewBusy ? t('admin.federation.policies.previewing') : t('admin.federation.policies.preview_run')}</button>
    </div>
    <div role="status" aria-live="polite" class="mt-2 flex flex-col gap-2 text-sm">
      {#if previewCurrent && preview}
        <p class="font-medium" data-testid="policy-preview-sentence">{coverageSentence(preview)}</p>
        <p class="text-fg-muted" data-testid="policy-preview-manual">{manualSentence(preview)}</p>
        {#if preview.peer_held}
          <p class="text-warning" data-testid="policy-preview-held">
            {t('admin.federation.policies.preview_held', {
              reason: t(`admin.federation.policies.held_reason_${preview.peer_held_reason ?? 'unknown'}`),
            })}
          </p>
        {/if}
        {#if preview.state === 'suspended'}
          <p class="text-warning" data-testid="policy-preview-suspended">
            {t('admin.federation.policies.preview_suspended', {
              reason: t(`admin.federation.policies.suspended_reason_${preview.suspended_reason ?? 'unknown'}`),
            })}
          </p>
        {:else if !preview.peer_held}
          <p class="text-success" data-testid="policy-preview-active">{t('admin.federation.policies.preview_active')}</p>
        {/if}
        {#each [{ kind: 'assets' as const, part: preview.assets }, { kind: 'posts' as const, part: preview.posts }] as section (section.kind)}
          {#if section.part.items.length > 0}
            <div>
              <h6 class="text-xs font-semibold uppercase tracking-wide text-fg-muted">
                {t(`admin.federation.policies.preview_first_${section.kind}`, {
                  shown: section.part.items.length.toLocaleString(),
                  count: section.part.count.toLocaleString(),
                })}
              </h6>
              <ul class="mt-1 flex flex-col gap-0.5" data-testid={`policy-preview-${section.kind}`}>
                {#each section.part.items as item (item.id)}
                  <li class="flex flex-wrap items-baseline gap-2">
                    <span class="min-w-0 break-words">{item.title || t('admin.federation.policies.untitled')}</span>
                    <span class="font-mono text-xs text-fg-muted">{item.id.slice(0, 8)}</span>
                    {#if item.manual_share}
                      <span class="rounded bg-surface-elevated px-1.5 py-0.5 text-[10px] text-fg-muted">{t('admin.federation.policies.preview_item_manual')}</span>
                    {/if}
                  </li>
                {/each}
              </ul>
            </div>
          {/if}
        {/each}
      {:else if preview}
        <p class="text-fg-muted" data-testid="policy-preview-stale">{t('admin.federation.policies.preview_stale')}</p>
      {/if}
      {#if previewError}
        <p class="text-danger" role="alert">{previewError}</p>
      {/if}
    </div>
  </div>

  <div class="flex flex-wrap items-center gap-3">
    <button
      type="submit"
      class="rounded bg-accent px-4 py-2 text-sm text-on-accent hover:bg-accent-strong disabled:opacity-50"
      disabled={block !== '' || saveBusy}
      aria-describedby={block ? `${formId}-save-block` : undefined}
      data-testid="policy-save"
    >{saveBusy ? t('admin.federation.policies.saving') : editing ? t('admin.federation.policies.save_edit') : t('admin.federation.policies.save_create')}</button>
    <button
      type="button"
      class="rounded border border-border-strong px-4 py-2 text-sm hover:bg-bg-soft"
      onclick={oncancel}
    >{t('common.cancel')}</button>
    {#if block}
      <span id={`${formId}-save-block`} class="text-xs text-fg-muted" data-testid="policy-save-block">{t(BLOCK_KEYS[block])}</span>
    {/if}
  </div>
  {#if saveError}
    <p class="text-sm text-danger" role="alert">{saveError}</p>
  {/if}
</form>
