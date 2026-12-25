<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<!--
  The include or exclude criteria of a sharing policy draft (#1793, ADR
  0111 section 8). Two kinds of criterion:

    - a field value: one asset custom field and one or more values, any
      of which matches;
    - a workflow state: one or more states, any of which matches.

  The state choices are every non-terminal state of every asset domain,
  whatever the asset's type: a state of `asset:1` matches an asset of any
  type that holds it (amendment of 2026-12-25 for #1813), so the picker
  is never narrowed by asset type. A terminal state is never offered: an
  include of one is refused, and an asset in one is never eligible, so
  an exclude of one would change nothing.
-->
<script lang="ts">
  import { t } from '$stores/lang.svelte';
  import {
    emptyCriterion,
    memberForFieldType,
    type CriterionDraft,
    type FieldChoice,
    type StateChoice,
  } from './sharingPolicy';

  interface Props {
    criteria: CriterionDraft[];
    role: 'include' | 'exclude';
    fields: FieldChoice[];
    states: StateChoice[];
    /** The display name of a state domain (an asset type's name). */
    domainLabel: (domain: string) => string;
    disabled?: boolean;
    idPrefix: string;
  }

  let { criteria = $bindable(), role, fields, states, domainLabel, disabled = false, idPrefix }: Props = $props();

  const fieldById = $derived.by(() => {
    const m: Record<string, FieldChoice> = {};
    for (const f of fields) m[f.id] = f;
    return m;
  });

  const offeredStates = $derived(states.filter((s) => !s.is_terminal));

  interface OptionChoice {
    value: string;
    label: string;
  }

  // The active terms of a select, multi-select or tree field, flattened.
  function optionChoices(f: FieldChoice | undefined): OptionChoice[] {
    const out: OptionChoice[] = [];
    const walk = (vals: unknown[] | undefined) => {
      for (const v of vals ?? []) {
        if (typeof v === 'string') {
          out.push({ value: v, label: v });
        } else if (v && typeof v === 'object') {
          const o = v as { value?: string; label?: string; status?: string; children?: unknown[] };
          if (o.value && (!o.status || o.status === 'active')) out.push({ value: o.value, label: o.label || o.value });
          walk(o.children);
        }
      }
    };
    if (f && ['select', 'multi_select', 'tree'].includes(f.type)) walk(f.options?.values);
    return out;
  }

  function add(kind: CriterionDraft['kind']): void {
    criteria = [...criteria, emptyCriterion(kind)];
  }

  function remove(i: number): void {
    criteria = criteria.filter((_, j) => j !== i);
  }

  function setKind(i: number, kind: CriterionDraft['kind']): void {
    criteria[i] = emptyCriterion(kind);
  }

  function setField(i: number, id: string): void {
    const f = fieldById[id];
    criteria[i] = { ...criteria[i], field_id: id, member: memberForFieldType(f?.type), values: [] };
  }

  function toggleValue(i: number, value: string, on: boolean): void {
    const cur = criteria[i].values.filter((v) => v !== value);
    criteria[i].values = on ? [...cur, value] : cur;
  }

  function toggleState(i: number, id: string, on: boolean): void {
    const cur = criteria[i].state_ids.filter((v) => v !== id);
    criteria[i].state_ids = on ? [...cur, id] : cur;
  }

  function setText(i: number, text: string): void {
    criteria[i].values = text.split('\n');
  }

  function valuesHint(c: CriterionDraft): string {
    return t(`admin.federation.policies.values_hint_${c.member}`);
  }
</script>

<div class="flex flex-col gap-2" data-testid={`policy-criteria-${role}`}>
  {#each criteria as c, i (i)}
    {@const field = fieldById[c.field_id]}
    {@const choices = optionChoices(field)}
    <fieldset class="rounded border border-border p-2" data-testid="policy-criterion">
      <legend class="px-1 text-xs text-fg-muted">
        {t(role === 'include' ? 'admin.federation.policies.include_n' : 'admin.federation.policies.exclude_n', { n: i + 1 })}
      </legend>
      <div class="flex flex-wrap items-end gap-2">
        <label class="flex flex-col text-sm">
          <span class="text-xs text-fg-muted">{t('admin.federation.policies.criterion_kind_label')}</span>
          <select
            value={c.kind}
            {disabled}
            onchange={(e) => setKind(i, (e.currentTarget as HTMLSelectElement).value as CriterionDraft['kind'])}
            class="rounded border border-border-strong bg-bg px-2 py-1 text-sm"
          >
            <option value="field_value">{t('admin.federation.policies.criterion_field_value')}</option>
            <option value="workflow_state">{t('admin.federation.policies.criterion_workflow_state')}</option>
          </select>
        </label>
        {#if c.kind === 'field_value'}
          <label class="flex min-w-0 flex-col text-sm">
            <span class="text-xs text-fg-muted">{t('admin.federation.policies.field_label')}</span>
            <select
              value={c.field_id}
              {disabled}
              onchange={(e) => setField(i, (e.currentTarget as HTMLSelectElement).value)}
              class="max-w-full rounded border border-border-strong bg-bg px-2 py-1 text-sm"
              data-testid="policy-criterion-field"
            >
              <option value="">{t('admin.federation.policies.field_pick')}</option>
              {#if c.field_id && !field}
                <option value={c.field_id}>{t('admin.federation.policies.field_unknown', { id: c.field_id.slice(0, 8) })}</option>
              {/if}
              {#each fields as f (f.id)}
                <option value={f.id}>{f.label || f.code}</option>
              {/each}
            </select>
          </label>
        {/if}
        <button
          type="button"
          class="rounded border border-border-strong px-2 py-1 text-xs hover:bg-bg-soft disabled:opacity-50"
          {disabled}
          onclick={() => remove(i)}
        >{t('admin.federation.policies.criterion_remove')}</button>
      </div>

      {#if c.kind === 'field_value' && c.field_id}
        {#if choices.length > 0}
          <div class="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-sm" role="group" aria-label={t('admin.federation.policies.values_label')}>
            {#each choices as o (o.value)}
              <label class="inline-flex items-center gap-1">
                <input
                  type="checkbox"
                  {disabled}
                  checked={c.values.includes(o.value)}
                  onchange={(e) => toggleValue(i, o.value, (e.currentTarget as HTMLInputElement).checked)}
                />
                {o.label}
              </label>
            {/each}
          </div>
        {:else if field?.type === 'boolean'}
          <div class="mt-2 flex gap-4 text-sm" role="group" aria-label={t('admin.federation.policies.values_label')}>
            <label class="inline-flex items-center gap-1">
              <input type="checkbox" {disabled} checked={c.values.includes('1')} onchange={(e) => toggleValue(i, '1', (e.currentTarget as HTMLInputElement).checked)} />
              {t('admin.federation.policies.value_yes')}
            </label>
            <label class="inline-flex items-center gap-1">
              <input type="checkbox" {disabled} checked={c.values.includes('0')} onchange={(e) => toggleValue(i, '0', (e.currentTarget as HTMLInputElement).checked)} />
              {t('admin.federation.policies.value_no')}
            </label>
          </div>
        {:else}
          <label class="mt-2 flex flex-col text-sm">
            <span class="text-xs text-fg-muted">{t('admin.federation.policies.values_label')}</span>
            <textarea
              rows="3"
              {disabled}
              value={c.values.join('\n')}
              oninput={(e) => setText(i, (e.currentTarget as HTMLTextAreaElement).value)}
              class="w-full max-w-xl rounded border border-border-strong bg-bg px-2 py-1 text-sm"
              aria-describedby={`${idPrefix}-${role}-${i}-hint`}
              data-testid="policy-criterion-values"
            ></textarea>
            <span id={`${idPrefix}-${role}-${i}-hint`} class="mt-1 text-xs text-fg-muted">{valuesHint(c)}</span>
          </label>
        {/if}
      {:else if c.kind === 'workflow_state'}
        {#if offeredStates.length === 0}
          <p class="mt-2 text-xs text-fg-muted">{t('admin.federation.policies.states_none')}</p>
        {:else}
          <div class="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-sm" role="group" aria-label={t('admin.federation.policies.states_label')}>
            {#each offeredStates as s (s.id)}
              <label class="inline-flex items-center gap-1" data-testid="policy-state-option" data-state-code={s.code} data-state-domain={s.domain}>
                <input
                  type="checkbox"
                  {disabled}
                  checked={c.state_ids.includes(s.id)}
                  onchange={(e) => toggleState(i, s.id, (e.currentTarget as HTMLInputElement).checked)}
                />
                {t('admin.federation.policies.state_option', { label: s.label || s.code, domain: domainLabel(s.domain) })}
              </label>
            {/each}
          </div>
          {#if c.state_ids.some((id) => !offeredStates.some((s) => s.id === id))}
            <p class="mt-1 text-xs text-warning">{t('admin.federation.policies.state_unknown')}</p>
          {/if}
        {/if}
      {/if}
    </fieldset>
  {/each}

  <div class="flex flex-wrap gap-2">
    <button
      type="button"
      class="rounded border border-border-strong px-2 py-1 text-xs hover:bg-bg-soft disabled:opacity-50"
      {disabled}
      onclick={() => add('field_value')}
    >{t(role === 'include' ? 'admin.federation.policies.add_include_field' : 'admin.federation.policies.add_exclude_field')}</button>
    <button
      type="button"
      class="rounded border border-border-strong px-2 py-1 text-xs hover:bg-bg-soft disabled:opacity-50"
      {disabled}
      onclick={() => add('workflow_state')}
      data-testid={`policy-add-${role}-state`}
    >{t(role === 'include' ? 'admin.federation.policies.add_include_state' : 'admin.federation.policies.add_exclude_state')}</button>
  </div>
</div>
