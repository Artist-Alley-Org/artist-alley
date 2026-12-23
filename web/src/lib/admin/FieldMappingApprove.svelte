<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // Approve one peer's values for one field code (#1776, ADR 0110 §1),
  // from one reviewed schema import receipt item.
  //
  // What the server is sent is exactly what the operator reviewed here:
  //   - the receipt and the code, with the item as the server recorded it
  //     (its outcome, the local definition it named and the incoming
  //     field's digest), read from the receipt itself;
  //   - the full source definition: the one the import preview showed
  //     (`source`, from the schema exchange page), or, from the history,
  //     the definition the operator supplies again from the reviewed
  //     document. The server refuses it unless its digest is the
  //     receipt's;
  //   - the peer, chosen explicitly (MappingPeerChooser);
  //   - `expected`: the code's current decision for that peer, read just
  //     before and shown, with its approval id.
  // Nothing is sent before the operator confirms. Importing a definition
  // approves nothing; this is the separate act.
  //
  // The request is built once and frozen, as the import's apply is. An
  // answer that never arrives locks the panel on that request: only "send
  // the same request again" (the server answers a repeat with the approval
  // it recorded, `replayed`) and an acknowledged discard remain. A refusal
  // changes nothing on the server; after any definite answer the current
  // decision is read again, and a 409 says a newer decision exists. A change
  // of operator clears everything and drops every late answer.
  import { untrack } from 'svelte';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';
  import MappingPeerChooser from '$lib/admin/MappingPeerChooser.svelte';
  import { PORTABLE_KEYS, postText, type ExportField } from '$lib/admin/schemaExchange';
  import {
    MAPPING_ENDPOINTS,
    buildApproveBody,
    expectationOf,
    mappingReasonKey,
    readDecisions,
    verdictKey,
    type CodeDecisions,
    type MappingApprovalResult,
    type MappingExpectation,
    type MappingRefusal,
    type ReceiptRecord,
  } from '$lib/admin/fieldMappings';

  let {
    receiptId,
    code,
    source = null,
    initialPeer = null,
  }: { receiptId: string; code: string; source?: ExportField | null; initialPeer?: string | null } = $props();

  const x = (k: string, v?: Record<string, string | number>) => t(`admin.fields.mappings.${k}`, v);

  const allowed = $derived(auth.ready && !auth.capsUnavailable && auth.can('fields.admin'));
  const identity = $derived(allowed ? `user:${auth.user?.ref ?? 'none'}` : 'none');
  let seenIdentity: string | null = null;
  let epoch = 0;

  // ---- the receipt item, as recorded ----
  type Item = ReceiptRecord['fields'][number];
  let item = $state<Item | null>(null);
  let itemProblem = $state('');
  let itemLoading = $state(false);

  async function loadItem(): Promise<void> {
    const ep = epoch;
    itemLoading = true;
    itemProblem = '';
    item = null;
    try {
      const r = await api.GET('/fields/import/receipts/{receipt_id}', { params: { path: { receipt_id: receiptId } } });
      if (ep !== epoch) return;
      if (r.response?.status !== 200 || !r.data) {
        itemProblem = x('receipt_failed', { status: r.response?.status ?? '?' });
        return;
      }
      const matches = r.data.fields.filter((f) => f.code === code);
      if (matches.length !== 1) {
        itemProblem = x('receipt_no_item');
        return;
      }
      item = matches[0];
    } catch {
      if (ep === epoch) itemProblem = x('receipt_failed', { status: 'network' });
    } finally {
      if (ep === epoch) itemLoading = false;
    }
  }

  const adopted = $derived(item !== null && (item.outcome === 'created' || item.outcome === 'matched') && item.field_id !== null);

  // ---- the source definition ----
  let docText = $state('');
  let docProblem = $state('');
  let supplied = $state<ExportField | null>(null);
  const definition = $derived(source ?? supplied);

  function useDocument(): void {
    if (locked) return;
    supplied = null;
    docProblem = '';
    discardRequest();
    let doc: unknown;
    try {
      doc = JSON.parse(docText);
    } catch {
      docProblem = x('doc_not_json');
      return;
    }
    const fields = (doc as { fields?: unknown })?.fields;
    if (!Array.isArray(fields)) {
      docProblem = x('doc_no_fields');
      return;
    }
    const found = fields.filter((f) => typeof f === 'object' && f !== null && (f as { code?: unknown }).code === code);
    if (found.length !== 1) {
      docProblem = x('doc_no_code', { code });
      return;
    }
    supplied = found[0] as ExportField;
  }

  function onDoc(e: Event): void {
    const el = e.currentTarget as HTMLTextAreaElement;
    if (locked) {
      el.value = docText;
      return;
    }
    docText = el.value;
    supplied = null;
    docProblem = '';
    discardRequest();
  }

  // ---- the peer and its current decision ----
  // Only the initial choice: the operator's own choice replaces it.
  let peer = $state<string | null>(untrack(() => initialPeer));
  // The chosen peer's stored display name, when it was picked from the list.
  let peerLabel = $state<string | null>(null);
  let decisionSeq = 0;
  let decisions = $state<CodeDecisions | undefined>(undefined);
  let decisionsRead = $state(false);
  let decisionProblem = $state('');
  const expected = $derived<MappingExpectation | null>(decisionsRead ? expectationOf(decisions) : null);

  async function loadDecisions(): Promise<void> {
    const p = peer;
    const mine = ++decisionSeq;
    const ep = epoch;
    decisionsRead = false;
    decisions = undefined;
    decisionProblem = '';
    if (p === null) return;
    const r = await readDecisions(p, () => mine === decisionSeq && ep === epoch && peer === p);
    if (r === null || mine !== decisionSeq || ep !== epoch) return;
    if (r.kind === 'ok') {
      decisions = r.byCode.get(code);
      decisionsRead = true;
      if (expectationOf(decisions) === null) decisionProblem = x('decision_unclear');
      return;
    }
    decisionProblem =
      r.kind === 'no_peer' ? x('reason.peer_not_found') : r.kind === 'incomplete' ? x('decisions_incomplete') : x('decisions_failed', { status: r.status ?? 'network' });
  }

  function choosePeer(p: string | null, label: string | null): void {
    if (locked) return;
    peer = p;
    peerLabel = p === null ? null : label;
    discardRequest();
    void loadDecisions();
  }

  // ---- consent and the one request ----
  let confirmed = $state(false);
  let frozen = $state<{ body: string; operator: string; peer: string; expected: MappingExpectation } | null>(null);
  let sending = $state(false);
  let unknown = $state(false);
  let ackDiscard = $state(false);
  let result = $state<MappingApprovalResult | null>(null);
  let refusal = $state<{ status: number; body: Partial<MappingRefusal> } | null>(null);
  let sendError = $state('');
  const locked = $derived(unknown || sending);

  const canApprove = $derived(
    allowed && adopted && definition !== null && peer !== null && expected !== null && decisionProblem === '' && confirmed && !locked,
  );

  function discardRequest(): void {
    frozen = null;
    unknown = false;
    ackDiscard = false;
    result = null;
    refusal = null;
    sendError = '';
    confirmed = false;
  }

  async function approve(): Promise<void> {
    if (sending) return;
    if (!frozen) {
      if (!canApprove || definition === null || peer === null || expected === null) return;
      frozen = {
        body: buildApproveBody(peer, receiptId, code, definition, expected),
        operator: auth.user?.username ?? String(auth.user?.ref ?? ''),
        peer,
        expected,
      };
    }
    const ep = epoch;
    const sent = frozen;
    sending = true;
    result = null;
    refusal = null;
    sendError = '';
    const r = await postText(MAPPING_ENDPOINTS.approve, sent.body);
    if (ep !== epoch) return;
    sending = false;
    if (r.kind === 'ambiguous') {
      unknown = true;
      sendError = x('approve_unknown', { status: r.status ?? 'network', detail: r.detail });
      return;
    }
    if (r.status === 200 || r.status === 201) {
      result = r.body as MappingApprovalResult;
      frozen = null;
      unknown = false;
      confirmed = false;
      void loadDecisions();
      return;
    }
    const body = (r.body ?? {}) as Partial<MappingRefusal>;
    refusal = { status: r.status, body };
    if (r.status === 401 || r.status === 403 || r.status === 429 || !body.reason) {
      // Not processed: the same request stays ready, and an unknown outcome stays unknown.
      return;
    }
    // A definite refusal: nothing changed on the server.
    unknown = false;
    frozen = null;
    confirmed = false;
    if (body.reason === 'approval_changed' || body.reason === 'peer_not_found') void loadDecisions();
  }

  function discard(): void {
    if (!ackDiscard || sending) return;
    discardRequest();
    void loadDecisions();
  }

  function resetForIdentity(): void {
    epoch++;
    decisionSeq++;
    item = null;
    itemProblem = '';
    itemLoading = false;
    docText = '';
    docProblem = '';
    supplied = null;
    peer = null;
    peerLabel = null;
    decisions = undefined;
    decisionsRead = false;
    decisionProblem = '';
    sending = false;
    discardRequest();
  }

  $effect.pre(() => {
    const id = identity;
    if (seenIdentity !== null && id !== seenIdentity) untrack(resetForIdentity);
    seenIdentity = id;
  });

  $effect(() => {
    void identity;
    if (allowed) untrack(() => {
      void loadItem();
      if (peer !== null) void loadDecisions();
    });
  });

  function valueText(v: unknown): string {
    return JSON.stringify(v);
  }

  function short(id: string | null | undefined): string {
    return id ?? x('none');
  }
</script>

<div class="mt-2 space-y-3 rounded border border-border bg-bg p-3 text-sm" data-testid="mapping-approve" data-code={code}>
  <p class="text-xs text-fg-muted">{x('approve_intro')}</p>

  <section data-testid="mapping-approve-item" aria-busy={itemLoading}>
    <h4 class="font-semibold">{x('receipt_item')}</h4>
    {#if itemLoading}
      <p role="status" class="text-fg-muted">{t('common.loading')}</p>
    {:else if itemProblem}
      <p role="alert" class="text-danger" data-testid="mapping-approve-item-problem">{itemProblem}</p>
    {:else if item}
      <dl class="grid gap-x-4 gap-y-1 text-xs sm:grid-cols-[max-content_1fr]">
        <dt class="text-fg-muted">{x('receipt')}</dt><dd><code class="break-all">{receiptId}</code></dd>
        <dt class="text-fg-muted">{x('code')}</dt><dd><code>{item.code}</code></dd>
        <dt class="text-fg-muted">{x('outcome')}</dt><dd><code data-testid="mapping-approve-outcome">{item.outcome}</code></dd>
        <dt class="text-fg-muted">{x('local_field')}</dt><dd><code class="break-all">{short(item.field_id)}</code></dd>
        <dt class="text-fg-muted">{x('recorded_digest')}</dt><dd><code class="break-all" data-testid="mapping-approve-digest">{item.incoming_field_digest}</code></dd>
      </dl>
      {#if !adopted}
        <p role="alert" class="mt-1 text-danger" data-testid="mapping-approve-not-adopted">{x('reason.receipt_not_adopted')}</p>
      {/if}
    {/if}
  </section>

  {#if item && adopted}
    <section data-testid="mapping-approve-source">
      <h4 class="font-semibold">{x('source_definition')}</h4>
      {#if source === null}
        <p class="mb-1 text-xs text-fg-muted">{x('source_supply_help', { code })}</p>
        <textarea
          class="h-28 w-full rounded border border-border-strong bg-bg p-2 font-mono text-xs text-fg"
          value={docText}
          oninput={onDoc}
          disabled={locked}
          aria-label={x('source_document')}
          data-testid="mapping-approve-document"
        ></textarea>
        <button type="button" class="mt-1 rounded border border-border px-2 py-1 text-xs hover:bg-bg-soft disabled:opacity-50" disabled={locked || docText === ''} onclick={useDocument} data-testid="mapping-approve-use-document">{x('source_use')}</button>
        {#if docProblem}<p role="alert" class="text-xs text-danger" data-testid="mapping-approve-document-problem">{docProblem}</p>{/if}
      {:else}
        <p class="mb-1 text-xs text-fg-muted">{x('source_from_preview')}</p>
      {/if}
      {#if definition}
        <dl class="mt-2 grid gap-x-4 gap-y-0.5 text-xs sm:grid-cols-[max-content_1fr]" data-testid="mapping-approve-definition">
          {#each PORTABLE_KEYS as k (k)}
            <dt class="text-fg-muted"><code>{k}</code></dt>
            <dd><code class="break-all whitespace-pre-wrap">{valueText((definition as Record<string, unknown>)[k])}</code></dd>
          {/each}
        </dl>
      {/if}
    </section>

    <section data-testid="mapping-approve-peer">
      <MappingPeerChooser value={peer} disabled={locked} onchoose={choosePeer} testid="mapping-approve-peer-choice" />
      {#if peer !== null}
        <div class="mt-2 text-xs" data-testid="mapping-approve-current">
          {#if decisionProblem}
            <p role="alert" class="text-danger" data-testid="mapping-approve-decision-problem">{decisionProblem}</p>
          {:else if !decisionsRead}
            <p role="status" class="text-fg-muted">{t('common.loading')}</p>
          {:else if expected}
            <p data-testid="mapping-approve-expected" data-state={expected.state} data-approval={expected.approval_id ?? ''}>
              {#if expected.state === 'none'}
                {x('current_none')}
              {:else if expected.state === 'active'}
                {x('current_active', { id: expected.approval_id ?? '' })}
              {:else}
                {x('current_revoked', { id: expected.approval_id ?? '' })}
              {/if}
            </p>
          {/if}
        </div>
      {/if}
    </section>

    {#if definition && peer !== null && expected}
      <label class="flex items-start gap-2 text-sm">
        <input type="checkbox" bind:checked={confirmed} disabled={locked || frozen !== null} data-testid="mapping-approve-confirm" />
        <span data-testid="mapping-approve-confirm-text">{x('confirm', { code, peer: peerLabel ? `${peerLabel} (${peer})` : peer })}</span>
      </label>
    {/if}
    <div class="flex flex-wrap gap-2">
      {#if unknown}
        <button type="button" class="rounded border border-border px-3 py-1.5 hover:bg-bg-soft disabled:opacity-50" disabled={sending} onclick={approve} data-testid="mapping-approve-retry">{x('approve_retry')}</button>
        <label class="flex items-center gap-1 text-xs">
          <input type="checkbox" bind:checked={ackDiscard} data-testid="mapping-approve-ack-discard" />
          {x('discard_ack')}
        </label>
        <button type="button" class="rounded border border-border px-3 py-1.5 text-xs disabled:opacity-50" disabled={!ackDiscard || sending} onclick={discard} data-testid="mapping-approve-discard">{x('discard')}</button>
      {:else}
        <button type="button" class="rounded border border-border bg-surface px-3 py-1.5 hover:bg-bg-soft disabled:opacity-50" disabled={!canApprove && !frozen} onclick={approve} data-testid="mapping-approve-submit">
          {sending ? x('approving') : x('approve')}
        </button>
      {/if}
    </div>
    {#if sendError}<p role="alert" class="text-danger" data-testid="mapping-approve-unknown">{sendError}</p>{/if}
    {#if result}
      <p role="status" class="rounded border border-border px-3 py-2" data-testid="mapping-approve-result" data-replayed={result.replayed ? 'true' : 'false'} data-approval={result.approval.approval_id}>
        {result.replayed ? x('approve_replayed', { id: result.approval.approval_id }) : x('approve_recorded', { id: result.approval.approval_id })}
      </p>
    {/if}
    {#if refusal}
      <div role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-danger" data-testid="mapping-approve-refusal" data-reason={refusal.body.reason ?? ''}>
        <p>{refusal.body.reason ? t(mappingReasonKey(refusal.body.reason)) : x('refused_status', { status: refusal.status })} <code>({refusal.body.reason ?? 'HTTP ' + refusal.status})</code></p>
        {#if refusal.body.classification}
          {@const vk = verdictKey(refusal.body.classification)}
          <p class="mt-1" data-testid="mapping-approve-classification" data-classification={refusal.body.classification}>
            <code>{refusal.body.classification}</code>{#if vk}: {t(vk)}{/if}
          </p>
        {/if}
        {#if refusal.body.problems?.length}
          <ul class="mt-1 list-disc pl-5 text-xs">
            {#each refusal.body.problems as p, i (i)}<li><code>{p.path}</code> {p.problem}</li>{/each}
          </ul>
        {/if}
      </div>
    {/if}
  {/if}
</div>
