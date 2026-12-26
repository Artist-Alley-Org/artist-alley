<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // Admin federation peers — Phase 1.22.B-a + 1.22.B-b.
  //
  // Three sections (top to bottom):
  //
  //   1. This instance's identity panel — shows our public key
  //      fingerprint + URL + display name so the operator can
  //      relay them out-of-band to the peer's operator.
  //
  //   2. Pending inbound requests — pairings the peer initiated
  //      that need our admin's accept/reject. Hidden when empty.
  //
  //   3. Add/pair peer — two paths:
  //        a) "Pair by URL" (1.22.B-b automated handshake): admin
  //           enters peer URL, system POSTs an offer envelope, the
  //           peer's admin accepts on their side.
  //        b) "Manual entry" (1.22.B-a): paste both URL + PEM
  //           pubkey, status lands as connected immediately.
  //           Useful for air-gapped or DNS-less coordination.
  //
  //   4. Paired peers table — every row regardless of status, with
  //      status badges + inline tier picker + enabled toggle +
  //      defederate.
  //
  // #1788: the page follows the viewer's capabilities (ADR 0061: a
  // control whose endpoint refuses the viewer is a bug). The lists are
  // federation.read reads. Every write here (create, initiate, accept,
  // renegotiate, every PATCH and DELETE in federation/peer/admin.go, and
  // the suggestions refresh in federation/p2p/admin.go) is system.admin,
  // so without it those controls are absent and each value they would
  // have edited is shown as text.
  //
  // #1793: the per-peer opt-in to sharing policies is the existing tier
  // control (ADR 0111 section 12). Choosing `auto-sync` is what allows
  // sharing policies with the peer, and the control says so. Moving a
  // peer OFF auto-sync suspends every live policy of that peer and
  // withdraws the shares they alone made, so when the peer has live
  // policies (GET /admin/federation/policies?peer_id=&live_only=true) the
  // change waits for a confirmation that names how many; with none it is
  // made at once, as before.

  import { onMount } from 'svelte';
  import { site } from '$stores/site.svelte';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';
  import Modal from '$lib/components/Modal.svelte';

  interface Peer {
    id: string;
    instance_url: string;
    display_name: string;
    instance_public_key: string;
    trust_tier: 'connected' | 'directory-listed' | 'auto-sync';
    encryption_policy: 'plaintext' | 'e2e-encrypted';
    enabled: boolean;
    // #73: an administrator's block; a blocked peer is never enabled.
    blocked: boolean;
    // #73: the inbound policy: a social mute and content filters, in
    // catalogue order. Absent from an older server: read as neither.
    inbound_muted?: boolean;
    inbound_filters?: InboundFilter[];
    status: 'pending_outbound' | 'pending_inbound' | 'connected';
    handshake_at: string;
    handshake_by_user_ref: number;
    last_seen_at?: string | null;
    notes: string;
    share_in_visible_list?: boolean;
    created_at: string;
    updated_at: string;
  }

  // #73: the closed catalogue of inbound content filters, in its order.
  type InboundFilter =
    | 'post_snapshots'
    | 'comments'
    | 'reactions'
    | 'annotations'
    | 'asset_versions'
    | 'mature_asset_versions';
  const INBOUND_FILTERS: InboundFilter[] = [
    'post_snapshots',
    'comments',
    'reactions',
    'annotations',
    'asset_versions',
    'mature_asset_versions',
  ];

  interface PeerSuggestion {
    id: string;
    source_peer_id: string;
    source_display_name: string;
    source_url: string;
    suggested_url: string;
    suggested_display_name: string;
    suggested_public_key: string;
    suggested_fingerprint: string;
    cached_at: string;
  }

  interface InstanceDoc {
    instance_url: string;
    display_name: string;
    public_key_pem: string;
    fingerprint: string;
    protocol_version: string;
  }

  let peers = $state<Peer[]>([]);
  let pendingInbound = $state<Peer[]>([]);
  let suggestions = $state<PeerSuggestion[]>([]);
  let instance = $state<InstanceDoc | null>(null);
  let loading = $state(true);
  let error = $state<string | null>(null);
  let refreshingSuggestions = $state(false);

  // #1788: system.admin is the capability every write on this page
  // needs. The server checks each request regardless.
  const canAdmin = $derived(auth.can('system.admin'));

  // Pair-by-URL form state.
  let showPair = $state(false);
  let pairURL = $state('');
  let pairDisplay = $state('');
  let pairError = $state<string | null>(null);
  let pairSubmitting = $state(false);

  // Manual-entry form state (1.22.B-a path, kept as the
  // "advanced" alternative when DNS / network coordination
  // doesn't work).
  let showManual = $state(false);
  let manualURL = $state('');
  let manualDisplay = $state('');
  let manualPubKey = $state('');
  let manualTier = $state<Peer['trust_tier']>('connected');
  let manualEncryption = $state<Peer['encryption_policy']>('plaintext');
  let manualNotes = $state('');
  let manualError = $state<string | null>(null);
  let manualSubmitting = $state(false);

  onMount(() => {
    void load();
    prefillPairFromHash(window.location.hash);
  });

  // #1797: the Directories page sends an administrator here to pair
  // with a listed instance as #pair=<url>&name=<name>, each value
  // encodeURIComponent-encoded (directories/+page.svelte pairFromEntry).
  // Opening the page that way opens Pair by URL with both fields
  // filled in. It never submits: the administrator still sends the
  // handshake from the form.
  // The form is system.admin only, so for anyone else the hash is
  // ignored. Parsed by hand rather than with URLSearchParams, which
  // would read a literal '+' as a space.
  function prefillPairFromHash(hash: string): void {
    if (!canAdmin) return;
    const fields = new Map<string, string>();
    for (const part of hash.replace(/^#/, '').split('&')) {
      const eq = part.indexOf('=');
      if (eq <= 0) continue;
      try {
        fields.set(part.slice(0, eq), decodeURIComponent(part.slice(eq + 1)));
      } catch {
        // A malformed escape: leave that field out rather than guess.
      }
    }
    const url = fields.get('pair');
    if (!url) return;
    openPair(url, fields.get('name') ?? '');
  }

  async function load(): Promise<void> {
    loading = true;
    error = null;
    try {
      const [peersR, pendingR, instanceR, suggestionsR] = await Promise.all([
        api.GET('/admin/federation/peers'),
        api.GET('/admin/federation/peers/pending-inbound'),
        api.GET('/federation/instance'),
        api.GET('/admin/federation/suggestions'),
      ]);
      if (peersR.error) {
        error = (peersR.error as { error?: string } | undefined)?.error ?? t('admin.federation.load_error');
        return;
      }
      peers = (peersR.data?.items ?? []) as Peer[];
      pendingInbound = (pendingR.data?.items ?? []) as Peer[];
      if (instanceR.data) instance = instanceR.data as InstanceDoc;
      suggestions = (suggestionsR.data?.items ?? []) as PeerSuggestion[];
    } finally {
      loading = false;
    }
  }

  async function refreshSuggestions(): Promise<void> {
    refreshingSuggestions = true;
    try {
      await api.POST('/admin/federation/suggestions/refresh');
      await load();
    } finally {
      refreshingSuggestions = false;
    }
  }

  async function toggleShareInVisible(p: Peer): Promise<void> {
    const r = await api.PATCH('/admin/federation/peers/{id}', {
      params: { path: { id: p.id } },
      body: { share_in_visible_list: !p.share_in_visible_list },
    });
    if (!r.error) await load();
  }

  function pairFromSuggestion(s: PeerSuggestion): void {
    openPair(s.suggested_url, s.suggested_display_name);
  }

  // Open the Pair-by-URL form on this page with its fields filled in.
  function openPair(url: string, name: string): void {
    showManual = false;
    showPair = true;
    pairURL = url;
    pairDisplay = name;
    // Scroll the form into view.
    setTimeout(() => {
      const form = document.querySelector('form input[type=url]') as HTMLInputElement | null;
      form?.focus();
    }, 200);
  }

  async function submitPair(): Promise<void> {
    pairError = null;
    pairSubmitting = true;
    try {
      const body: Record<string, string> = { instance_url: pairURL.trim() };
      if (pairDisplay.trim()) body.display_name = pairDisplay.trim();
      const r = await api.POST('/admin/federation/peers/initiate', { body: body as never });
      if (r.error) {
        pairError = (r.error as { error?: string } | undefined)?.error ?? t('admin.federation.pair_error');
        return;
      }
      pairURL = '';
      pairDisplay = '';
      showPair = false;
      await load();
    } finally {
      pairSubmitting = false;
    }
  }

  async function submitManual(): Promise<void> {
    manualError = null;
    manualSubmitting = true;
    try {
      const r = await api.POST('/admin/federation/peers', {
        body: {
          instance_url: manualURL.trim(),
          display_name: manualDisplay.trim(),
          instance_public_key: manualPubKey,
          trust_tier: manualTier,
          encryption_policy: manualEncryption,
          enabled: true,
          notes: manualNotes.trim(),
        },
      });
      if (r.error) {
        manualError = (r.error as { error?: string } | undefined)?.error ?? t('admin.federation.add_error');
        return;
      }
      manualURL = '';
      manualDisplay = '';
      manualPubKey = '';
      manualNotes = '';
      showManual = false;
      await load();
    } finally {
      manualSubmitting = false;
    }
  }

  // #1592: a confirm the other instance did not accept leaves the
  // request pending; say so on that request instead of doing nothing.
  let acceptError = $state<{ id: string; detail: string } | null>(null);

  async function acceptInbound(p: Peer): Promise<void> {
    acceptError = null;
    const r = await api.POST('/admin/federation/peers/{id}/accept', {
      params: { path: { id: p.id } },
    });
    if (r.error) {
      acceptError = { id: p.id, detail: (r.error as { error?: string } | undefined)?.error ?? '' };
    }
    await load();
  }

  async function rejectInbound(p: Peer): Promise<void> {
    if (!confirm(t('admin.federation.confirm_reject', { name: p.display_name }))) return;
    const r = await api.DELETE('/admin/federation/peers/{id}', {
      params: { path: { id: p.id } },
    });
    if (!r.error) await load();
  }

  // #73: pausing or resuming a peer goes through a confirmation with an
  // optional note, sent in the SAME PATCH that changes `enabled`, so the
  // server records it on the peer and in that change's
  // federation.peer.enabled_changed audit row. A blank note sends no
  // `notes` member, which keeps the peer's current note. Cancel sends
  // nothing; a failure stays in the dialog with the note kept. On success
  // the PATCH answers the updated peer (FederationPeer): that one keyed row
  // is replaced with the server's values and the dialog closes, with no
  // list reload, so the row's Status button stays in place for the Modal
  // to return focus to. An answer that is not that peer with the requested
  // state is never shown as saved.
  let pauseFor = $state<Peer | null>(null);
  let pauseNote = $state('');
  let pauseBusy = $state(false);
  let pauseError = $state<string | null>(null);

  function openPauseDialog(p: Peer): void {
    pauseFor = p;
    pauseNote = '';
    pauseError = null;
    pauseBusy = false;
  }

  function closePauseDialog(): void {
    if (pauseBusy) return;
    pauseFor = null;
    pauseNote = '';
    pauseError = null;
  }

  // updatedPeer returns the PATCH answer as the row to show, only when it is
  // the peer the request was for, in the state it asked for (each of
  // `want`'s members), with every field the row renders; otherwise null.
  function updatedPeer(data: unknown, id: string, want: { enabled?: boolean; blocked?: boolean }): Peer | null {
    if (!data || typeof data !== 'object') return null;
    const d = data as Record<string, unknown>;
    const strings = ['id', 'instance_url', 'display_name', 'instance_public_key', 'trust_tier', 'encryption_policy', 'status', 'notes'];
    if (!strings.every((k) => typeof d[k] === 'string') || typeof d.enabled !== 'boolean') return null;
    if (d.id !== id || (want.enabled !== undefined && d.enabled !== want.enabled)) return null;
    if (want.blocked !== undefined && d.blocked !== want.blocked) return null;
    return d as unknown as Peer;
  }

  async function confirmPause(): Promise<void> {
    if (!pauseFor || pauseBusy) return;
    const p = pauseFor;
    pauseBusy = true;
    pauseError = null;
    const body: { enabled: boolean; notes?: string } = { enabled: !p.enabled };
    const note = pauseNote.trim();
    if (note) body.notes = note;
    try {
      const r = await api.PATCH('/admin/federation/peers/{id}', {
        params: { path: { id: p.id } },
        body,
      });
      if (r.error) {
        const detail = (r.error as { error?: string } | undefined)?.error ?? t('common.error_generic');
        pauseError = `${t('admin.federation.pause_error')} ${detail}`;
        return;
      }
      const updated = updatedPeer(r.data, p.id, { enabled: body.enabled });
      if (!updated) {
        // The request may or may not have been applied: say only that
        // something went wrong, keep the dialog and the note, and leave
        // the row as it was.
        pauseError = t('common.error_generic');
        return;
      }
      peers = peers.map((x) => (x.id === updated.id ? updated : x));
      pauseFor = null;
      pauseNote = '';
    } catch {
      pauseError = t('common.error_generic');
    } finally {
      pauseBusy = false;
    }
  }

  // #73: blocking or unblocking a peer, the same way: a confirmation with an
  // optional note, sent in the one PATCH that changes `blocked`, and the
  // returned row shown in place. A block also pauses the peer; an unblock
  // leaves it paused, so the answer is the peer with the requested block and
  // enabled false either way. The server refuses what cannot be done while
  // a peer is blocked (resume, defederate, renegotiate); the row hides or
  // disables those controls too, and shows the server's reason for any
  // refusal in the dialog.
  let blockFor = $state<Peer | null>(null);
  let blockNote = $state('');
  let blockBusy = $state(false);
  let blockError = $state<string | null>(null);

  function openBlockDialog(p: Peer): void {
    blockFor = p;
    blockNote = '';
    blockError = null;
    blockBusy = false;
  }

  function closeBlockDialog(): void {
    if (blockBusy) return;
    blockFor = null;
    blockNote = '';
    blockError = null;
  }

  async function confirmBlock(): Promise<void> {
    if (!blockFor || blockBusy) return;
    const p = blockFor;
    blockBusy = true;
    blockError = null;
    const body: { blocked: boolean; notes?: string } = { blocked: !p.blocked };
    const note = blockNote.trim();
    if (note) body.notes = note;
    try {
      const r = await api.PATCH('/admin/federation/peers/{id}', {
        params: { path: { id: p.id } },
        body,
      });
      if (r.error) {
        const detail = (r.error as { error?: string } | undefined)?.error ?? t('common.error_generic');
        blockError = `${t('admin.federation.block_error')} ${detail}`;
        return;
      }
      const updated = updatedPeer(r.data, p.id, { blocked: body.blocked, enabled: false });
      if (!updated) {
        blockError = t('common.error_generic');
        return;
      }
      peers = peers.map((x) => (x.id === updated.id ? updated : x));
      blockFor = null;
      blockNote = '';
    } catch {
      blockError = t('common.error_generic');
    } finally {
      blockBusy = false;
    }
  }

  // #73: the inbound policy for one peer: a mute of its incoming social
  // activity and filters by kind, set in one PATCH with an optional note,
  // the returned row shown in place. Lifecycle work (Undo, deletion,
  // withdrawal, share revocation) is never refused, and a block still
  // refuses everything; the dialog says so. The answer counts only when it
  // is the peer asked for, with exactly the policy sent.
  let policyFor = $state<Peer | null>(null);
  let policyMuted = $state(false);
  let policyFilters = $state<InboundFilter[]>([]);
  let policyNote = $state('');
  let policyBusy = $state(false);
  let policyError = $state<string | null>(null);

  function openPolicyDialog(p: Peer): void {
    policyFor = p;
    policyMuted = p.inbound_muted ?? false;
    policyFilters = INBOUND_FILTERS.filter((f) => (p.inbound_filters ?? []).includes(f));
    policyNote = '';
    policyError = null;
    policyBusy = false;
  }

  function closePolicyDialog(): void {
    if (policyBusy) return;
    policyFor = null;
    policyNote = '';
    policyError = null;
  }

  function togglePolicyFilter(f: InboundFilter, on: boolean): void {
    const set = new Set(policyFilters);
    if (on) set.add(f);
    else set.delete(f);
    policyFilters = INBOUND_FILTERS.filter((x) => set.has(x));
  }

  async function confirmPolicy(): Promise<void> {
    if (!policyFor || policyBusy) return;
    const p = policyFor;
    policyBusy = true;
    policyError = null;
    const body: { inbound_muted: boolean; inbound_filters: InboundFilter[]; notes?: string } = {
      inbound_muted: policyMuted,
      inbound_filters: [...policyFilters],
    };
    const note = policyNote.trim();
    if (note) body.notes = note;
    try {
      const r = await api.PATCH('/admin/federation/peers/{id}', {
        params: { path: { id: p.id } },
        body,
      });
      if (r.error) {
        const detail = (r.error as { error?: string } | undefined)?.error ?? t('common.error_generic');
        policyError = `${t('admin.federation.incoming_error')} ${detail}`;
        return;
      }
      const updated = updatedPeer(r.data, p.id, {});
      const got = updated?.inbound_filters;
      if (
        !updated ||
        updated.inbound_muted !== body.inbound_muted ||
        !Array.isArray(got) ||
        got.length !== body.inbound_filters.length ||
        got.some((f, i) => f !== body.inbound_filters[i])
      ) {
        policyError = t('common.error_generic');
        return;
      }
      peers = peers.map((x) => (x.id === updated.id ? updated : x));
      policyFor = null;
      policyNote = '';
    } catch {
      policyError = t('common.error_generic');
    } finally {
      policyBusy = false;
    }
  }

  // #1574, spec v1 §16.2: negotiate a connected peer's capabilities
  // again, without re-pairing. One result per row; the list reloads so
  // the row's notes and status are current.
  type Renegotiation = {
    id: string;
    kind: 'changed' | 'unchanged' | 'error';
    added: string[];
    removed: string[];
    partial: boolean;
    detail: string;
  };
  let renegotiating = $state<string | null>(null);
  let renegotiation = $state<Renegotiation | null>(null);

  async function renegotiate(p: Peer): Promise<void> {
    renegotiating = p.id;
    renegotiation = null;
    try {
      const r = await api.POST('/admin/federation/peers/{id}/renegotiate', {
        params: { path: { id: p.id } },
      });
      const body = (r.data ?? r.error) as
        | { previous_capabilities?: string[]; capabilities?: string[]; error?: string }
        | undefined;
      const before = body?.previous_capabilities ?? [];
      const after = body?.capabilities ?? [];
      const added = after.filter((c) => !before.includes(c));
      const removed = before.filter((c) => !after.includes(c));
      if (r.error) {
        renegotiation = {
          id: p.id, kind: 'error', added, removed,
          partial: added.length > 0 || removed.length > 0,
          detail: body?.error ?? '',
        };
      } else {
        renegotiation = {
          id: p.id, kind: added.length || removed.length ? 'changed' : 'unchanged',
          added, removed, partial: false, detail: '',
        };
      }
      await load();
    } finally {
      renegotiating = null;
    }
  }

  // #1793: the tier change waiting for its confirmation, and the select it
  // came from (put back to the stored tier on cancel or failure).
  let tierChange = $state<{ peer: Peer; tier: Peer['trust_tier']; count: number | null } | null>(null);
  let tierSelect: HTMLSelectElement | null = null;
  let tierBusy = $state(false);
  let tierError = $state<string | null>(null);

  async function chooseTier(p: Peer, select: HTMLSelectElement): Promise<void> {
    const tier = select.value as Peer['trust_tier'];
    tierError = null;
    if (tier === p.trust_tier) return;
    if (p.trust_tier === 'auto-sync') {
      const r = await api.GET('/admin/federation/policies', {
        params: { query: { peer_id: p.id, live_only: true } },
      });
      // An unreadable count still asks: the change suspends whatever there is.
      const count = r.error || !r.data ? null : r.data.items.length;
      if (count !== 0) {
        tierSelect = select;
        tierChange = { peer: p, tier, count };
        return;
      }
    }
    await setTier(p, tier, select);
  }

  function cancelTierChange(): void {
    if (tierBusy) return;
    if (tierSelect && tierChange) tierSelect.value = tierChange.peer.trust_tier;
    tierChange = null;
    tierSelect = null;
  }

  async function confirmTierChange(): Promise<void> {
    if (!tierChange) return;
    tierBusy = true;
    const ok = await setTier(tierChange.peer, tierChange.tier, tierSelect);
    tierBusy = false;
    if (ok) {
      tierChange = null;
      tierSelect = null;
    }
  }

  async function setTier(p: Peer, tier: Peer['trust_tier'], select: HTMLSelectElement | null): Promise<boolean> {
    const r = await api.PATCH('/admin/federation/peers/{id}', {
      params: { path: { id: p.id } },
      body: { trust_tier: tier },
    });
    if (r.error) {
      if (select) select.value = p.trust_tier;
      tierError = t('admin.federation.tier_change_error', {
        name: p.display_name,
        error: (r.error as { error?: string }).error ?? '',
      });
      return false;
    }
    await load();
    return true;
  }

  // Defederation cascade preview state (1.22.C-e). Backed by
  // GET /admin/federation/peers/{id}/defederation-preview from
  // 1.22.C-d. Replaces the old browser-confirm() with a real
  // modal showing exact impact (per-object-kind breakdown,
  // pending handshakes, suggestions to drop).
  let cascadeOpenFor = $state<Peer | null>(null);
  let cascadePreview = $state<{
    peer_id: string;
    peer_display_name: string;
    peer_url: string;
    total_active_shares: number;
    shares_by_kind: Record<string, number>;
    pending_handshakes: number;
    cached_suggestions: number;
  } | null>(null);
  let cascadeLoading = $state(false);
  let cascadeBusy = $state(false);
  let cascadeError = $state('');

  async function openDefederateModal(p: Peer): Promise<void> {
    cascadeOpenFor = p;
    cascadePreview = null;
    cascadeError = '';
    cascadeLoading = true;
    const r = await api.GET('/admin/federation/peers/{id}/defederation-preview', {
      params: { path: { id: p.id } },
    });
    cascadeLoading = false;
    if (r.error || !r.data) {
      cascadeError = t('admin.federation.cascade_preview_error');
      return;
    }
    cascadePreview = r.data;
  }

  function closeDefederateModal(): void {
    cascadeOpenFor = null;
    cascadePreview = null;
    cascadeError = '';
    cascadeBusy = false;
  }

  async function confirmDefederate(): Promise<void> {
    if (!cascadeOpenFor) return;
    cascadeBusy = true;
    const r = await api.DELETE('/admin/federation/peers/{id}', {
      params: { path: { id: cascadeOpenFor.id } },
    });
    cascadeBusy = false;
    if (!r.error) {
      closeDefederateModal();
      await load();
    } else {
      cascadeError = t('admin.federation.cascade_delete_error');
    }
  }

  // Pretty-print the object_kind keys from shares_by_kind. The
  // backend uses internal catalogue names (post, collection,
  // brand_kit, etc.); the modal renders them as i18n labels.
  function kindLabel(kind: string): string {
    const key = `admin.federation.cascade_kind_${kind}`;
    const lit = t(key);
    return lit === key ? kind : lit;
  }

  function fingerprintFromPEM(pem: string): string {
    // Lightweight client-side hint — we don't reparse the PEM,
    // just show the first 16 hex chars of the SHA-256 of the
    // base64 body. Server returns the proper fingerprint on
    // the instance doc; for other peers we'd need a per-peer
    // endpoint. Placeholder.
    const lines = pem.split('\n').filter((l) => l && !l.startsWith('---'));
    const body = lines.join('').slice(0, 32);
    return body || '—';
  }

  function tierLabel(tier: Peer['trust_tier']): string {
    if (tier === 'directory-listed') return t('admin.federation.tier_directory_listed');
    if (tier === 'auto-sync') return t('admin.federation.tier_auto_sync');
    return t('admin.federation.tier_connected');
  }

  function statusLabel(s: Peer['status']): string {
    if (s === 'pending_outbound') return t('admin.federation.status_pending_outbound');
    if (s === 'pending_inbound') return t('admin.federation.status_pending_inbound');
    return t('admin.federation.status_connected');
  }
</script>

<svelte:head><title>{t('admin.federation.title')} — {site.name}</title></svelte:head>

<header class="mb-4">
  <h2 class="text-2xl font-semibold">{t('admin.federation.title')}</h2>
  <p class="text-sm text-fg-muted">{t('admin.federation.intro')}</p>
  <p class="mt-2 rounded border border-warning/40 bg-warning/10 px-3 py-2 text-xs text-warning">
    <strong>{t('admin.federation.banner_no_content_yet_label')}</strong>
    {t('admin.federation.banner_no_content_yet')}
  </p>
</header>

<!-- This instance's identity (out-of-band verification) -->
{#if instance}
  <section class="mb-6 rounded-lg border border-border bg-surface p-4">
    <h3 class="mb-2 text-sm font-semibold">{t('admin.federation.this_instance')}</h3>
    <dl class="grid grid-cols-1 gap-1 text-xs sm:grid-cols-2">
      <div><dt class="inline font-medium">{t('admin.federation.this_url')}</dt> <dd class="inline font-mono">{instance.instance_url || t('admin.federation.this_url_unset')}</dd></div>
      <div><dt class="inline font-medium">{t('admin.federation.this_display_name')}</dt> <dd class="inline">{instance.display_name || t('admin.federation.this_display_unset')}</dd></div>
      <div class="sm:col-span-2"><dt class="inline font-medium">{t('admin.federation.this_fingerprint')}</dt> <dd class="inline font-mono">{instance.fingerprint}</dd></div>
    </dl>
    <p class="mt-2 text-xs text-fg-muted">{t('admin.federation.this_help')}</p>
  </section>
{/if}

<!-- Pending inbound requests -->
{#if pendingInbound.length > 0}
  <section class="mb-6 rounded-lg border border-accent/40 bg-accent-container/40 p-4">
    <h3 class="mb-2 text-sm font-semibold">{t('admin.federation.pending_inbound_title', { count: pendingInbound.length })}</h3>
    <p class="mb-3 text-xs text-fg-muted">{canAdmin ? t('admin.federation.pending_inbound_help') : t('admin.federation.pending_inbound_help_reader')}</p>
    <ul class="space-y-2">
      {#each pendingInbound as p (p.id)}
        <li class="rounded border border-border bg-surface p-3">
          <div class="flex items-start justify-between gap-3">
            <div class="min-w-0 flex-1">
              <div class="font-medium">{p.display_name}</div>
              <div class="font-mono text-xs">{p.instance_url}</div>
              <div class="mt-1 text-[11px] text-fg-muted">
                {t('admin.federation.pending_fingerprint_hint')}: <span class="font-mono">{fingerprintFromPEM(p.instance_public_key)}…</span>
              </div>
            </div>
            {#if canAdmin}
              <div class="flex flex-shrink-0 gap-2">
                <button
                  type="button"
                  class="rounded-md bg-accent px-3 py-1 text-xs font-medium text-on-accent hover:bg-accent/90"
                  onclick={() => acceptInbound(p)}
                >{t('admin.federation.accept')}</button>
                <button
                  type="button"
                  class="rounded-md border border-danger/40 bg-danger/10 px-3 py-1 text-xs text-danger hover:bg-danger/20"
                  onclick={() => rejectInbound(p)}
                >{t('admin.federation.reject')}</button>
              </div>
            {/if}
          </div>
          {#if acceptError?.id === p.id}
            <div role="alert" data-testid="accept-error" class="mt-2 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-xs text-danger">
              <p>{t('admin.federation.accept_error')}</p>
              {#if acceptError.detail}
                <p class="mt-1 break-all font-mono text-[11px]">{acceptError.detail}</p>
              {/if}
            </div>
          {/if}
        </li>
      {/each}
    </ul>
  </section>
{/if}

<!-- Add / pair -->
<section class="mb-4 flex items-center justify-between gap-2">
  <h3 class="text-lg font-semibold">{t('admin.federation.paired_peers')}</h3>
  {#if canAdmin}
    <div class="flex gap-2">
      <button
        type="button"
        class="rounded-md bg-accent px-3 py-1.5 text-sm font-medium text-on-accent hover:bg-accent/90"
        onclick={() => { showPair = !showPair; showManual = false; }}
      >{showPair ? t('admin.federation.add_cancel') : t('admin.federation.pair_peer')}</button>
      <button
        type="button"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        onclick={() => { showManual = !showManual; showPair = false; }}
      >{showManual ? t('admin.federation.add_cancel') : t('admin.federation.manual_entry')}</button>
    </div>
  {/if}
</section>

{#if canAdmin && showPair}
  <form
    class="mb-6 space-y-3 rounded-lg border border-border bg-surface p-4"
    onsubmit={(e) => { e.preventDefault(); void submitPair(); }}
  >
    <h4 class="text-sm font-semibold">{t('admin.federation.pair_peer')}</h4>
    <p class="text-xs text-fg-muted">{t('admin.federation.pair_help')}</p>
    <label class="block">
      <span class="text-xs font-medium">{t('admin.federation.form_instance_url')}</span>
      <input
        bind:value={pairURL}
        type="url"
        required
        placeholder={t('admin.federation.form_instance_url_placeholder')}
        class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
      />
    </label>
    <label class="block">
      <span class="text-xs font-medium">{t('admin.federation.form_display_name_optional')}</span>
      <input
        bind:value={pairDisplay}
        type="text"
        maxlength="200"
        class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
      />
    </label>
    {#if pairError}
      <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">{pairError}</p>
    {/if}
    <div class="flex justify-end gap-2">
      <button
        type="button"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        onclick={() => (showPair = false)}
      >{t('admin.federation.add_cancel')}</button>
      <button
        type="submit"
        class="rounded-md bg-accent px-3 py-1.5 text-sm font-medium text-on-accent hover:bg-accent/90 disabled:opacity-50"
        disabled={pairSubmitting}
      >{pairSubmitting ? t('common.loading') : t('admin.federation.pair_submit')}</button>
    </div>
  </form>
{/if}

{#if canAdmin && showManual}
  <form
    class="mb-6 space-y-3 rounded-lg border border-border bg-surface p-4"
    onsubmit={(e) => { e.preventDefault(); void submitManual(); }}
  >
    <h4 class="text-sm font-semibold">{t('admin.federation.manual_entry')}</h4>
    <p class="text-xs text-fg-muted">{t('admin.federation.manual_help')}</p>
    <label class="block">
      <span class="text-xs font-medium">{t('admin.federation.form_instance_url')}</span>
      <input
        bind:value={manualURL}
        type="url"
        required
        placeholder={t('admin.federation.form_instance_url_placeholder')}
        class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
      />
    </label>
    <label class="block">
      <span class="text-xs font-medium">{t('admin.federation.form_display_name')}</span>
      <input
        bind:value={manualDisplay}
        type="text"
        required
        maxlength="200"
        class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
      />
    </label>
    <label class="block">
      <span class="text-xs font-medium">{t('admin.federation.form_public_key')}</span>
      <textarea
        bind:value={manualPubKey}
        required
        rows="6"
        placeholder={t('admin.federation.form_public_key_placeholder')}
        class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 font-mono text-xs"
      ></textarea>
    </label>
    <div class="flex gap-3">
      <label class="flex-1">
        <span class="text-xs font-medium">{t('admin.federation.form_trust_tier')}</span>
        <select bind:value={manualTier} class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-2 py-1.5 text-sm">
          <option value="connected">{t('admin.federation.tier_connected')}</option>
          <option value="directory-listed">{t('admin.federation.tier_directory_listed')}</option>
          <option value="auto-sync">{t('admin.federation.tier_auto_sync_option')}</option>
        </select>
        {#if manualTier === 'auto-sync'}
          <span class="mt-1 block text-xs text-fg-muted">{t('admin.federation.tier_auto_sync_manual_hint')}</span>
        {/if}
      </label>
      <label class="flex-1">
        <span class="text-xs font-medium">{t('admin.federation.form_encryption_policy')}</span>
        <select bind:value={manualEncryption} class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-2 py-1.5 text-sm">
          <option value="plaintext">{t('admin.federation.encryption_plaintext')}</option>
          <option value="e2e-encrypted">{t('admin.federation.encryption_e2e')}</option>
        </select>
      </label>
    </div>
    <label class="block">
      <span class="text-xs font-medium">{t('admin.federation.form_notes')}</span>
      <input
        bind:value={manualNotes}
        type="text"
        class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
      />
    </label>
    {#if manualError}
      <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">{manualError}</p>
    {/if}
    <div class="flex justify-end gap-2">
      <button
        type="button"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        onclick={() => (showManual = false)}
      >{t('admin.federation.add_cancel')}</button>
      <button
        type="submit"
        class="rounded-md bg-accent px-3 py-1.5 text-sm font-medium text-on-accent hover:bg-accent/90 disabled:opacity-50"
        disabled={manualSubmitting}
      >{manualSubmitting ? t('common.loading') : t('admin.federation.add_submit')}</button>
    </div>
  </form>
{/if}

{#if loading}
  <p class="text-sm text-fg-muted">{t('common.loading')}</p>
{:else if error}
  <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">{error}</p>
{:else if peers.length === 0}
  <p class="rounded-md border border-border bg-surface px-4 py-8 text-center text-sm text-fg-muted">
    {canAdmin
      ? t('admin.federation.empty', { pair: t('admin.federation.pair_peer'), manual: t('admin.federation.manual_entry') })
      : t('admin.federation.empty_reader')}
  </p>
{:else}
  {#if tierError}
    <p role="alert" data-testid="peer-tier-error" class="mb-2 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">{tierError}</p>
  {/if}
  <div class="overflow-hidden rounded-lg border border-border bg-surface">
    <table class="w-full text-sm">
      <thead class="bg-surface-elevated text-xs uppercase tracking-wider text-fg-muted">
        <tr>
          <th class="px-3 py-2 text-left font-medium">{t('admin.federation.col_name')}</th>
          <th class="px-3 py-2 text-left font-medium">{t('admin.federation.col_url')}</th>
          <th class="px-3 py-2 text-left font-medium">{t('admin.federation.col_status')}</th>
          <th class="px-3 py-2 text-left font-medium">{t('admin.federation.col_tier')}</th>
          <th class="px-3 py-2 text-left font-medium">{t('admin.federation.col_enc')}</th>
          <th class="px-3 py-2 text-left font-medium">{t('admin.federation.col_enabled')}</th>
          <th class="px-3 py-2 text-left font-medium">{t('admin.federation.col_share')}</th>
          <th class="px-3 py-2 text-left font-medium">{t('admin.federation.col_seen')}</th>
          {#if canAdmin}
            <th class="px-3 py-2 text-right font-medium">{t('admin.federation.col_actions')}</th>
          {/if}
        </tr>
      </thead>
      <tbody>
        {#each peers as p (p.id)}
          <tr class="border-t border-border">
            <td class="px-3 py-2">
              <div class="font-medium">{p.display_name}</div>
              {#if p.notes}
                <div class="text-xs text-fg-muted">{p.notes}</div>
              {/if}
            </td>
            <td class="px-3 py-2 font-mono text-xs">{p.instance_url}</td>
            <td class="px-3 py-2">
              {#if p.status === 'connected'}
                <span class="rounded bg-accent-container px-1.5 py-0.5 text-[10px] font-medium text-on-accent-container">{statusLabel(p.status)}</span>
              {:else}
                <span class="rounded bg-warning/20 px-1.5 py-0.5 text-[10px] font-medium text-warning">{statusLabel(p.status)}</span>
              {/if}
              {#if p.blocked}
                <span
                  data-testid="peer-blocked-badge"
                  class="ml-1 rounded bg-danger/15 px-1.5 py-0.5 text-[10px] font-medium text-danger"
                >{t('admin.federation.blocked_badge')}</span>
              {/if}
              {#if p.inbound_muted}
                <span
                  data-testid="peer-muted-badge"
                  class="ml-1 rounded bg-warning/20 px-1.5 py-0.5 text-[10px] font-medium text-warning"
                >{t('admin.federation.muted_badge')}</span>
              {/if}
              {#if (p.inbound_filters ?? []).length > 0}
                <span
                  data-testid="peer-filtered-badge"
                  class="ml-1 rounded bg-warning/20 px-1.5 py-0.5 text-[10px] font-medium text-warning"
                  title={(p.inbound_filters ?? []).map((f) => t(`admin.federation.incoming_filter_${f}`)).join(', ')}
                >{t('admin.federation.filtered_badge')}</span>
              {/if}
            </td>
            <td class="px-3 py-2">
              {#if canAdmin}
                <select
                  value={p.trust_tier}
                  onchange={(e) => chooseTier(p, e.currentTarget as HTMLSelectElement)}
                  class="rounded border border-border-strong bg-surface px-1.5 py-0.5 text-xs"
                  aria-label={t('admin.federation.tier_select_label', { name: p.display_name })}
                  aria-describedby={`peer-tier-hint-${p.id}`}
                  data-testid="peer-tier-select"
                >
                  <option value="connected">{t('admin.federation.tier_connected')}</option>
                  <option value="directory-listed">{t('admin.federation.tier_directory_listed')}</option>
                  <option value="auto-sync">{t('admin.federation.tier_auto_sync_option')}</option>
                </select>
              {:else}
                <span class="text-xs" data-testid="peer-tier">{tierLabel(p.trust_tier)}</span>
              {/if}
              <span id={`peer-tier-hint-${p.id}`} class="mt-0.5 block max-w-[16rem] text-[11px] text-fg-muted" data-testid="peer-tier-hint">
                {#if p.trust_tier === 'auto-sync'}
                  {t('admin.federation.tier_auto_sync_on')}
                  <a href="/admin/federation/shares#sharing-policies-heading" class="underline hover:no-underline">{t('admin.federation.tier_policies_link')}</a>
                {:else}
                  {t('admin.federation.tier_auto_sync_off')}
                {/if}
              </span>
            </td>
            <td class="px-3 py-2 text-xs">
              {#if p.encryption_policy === 'e2e-encrypted'}
                <span class="rounded bg-accent-container px-1.5 py-0.5 text-on-accent-container">{t('admin.federation.encryption_e2e_short')}</span>
              {:else}
                <span class="text-fg-muted">{t('admin.federation.encryption_plaintext_short')}</span>
              {/if}
            </td>
            <td class="px-3 py-2">
              {#if p.blocked}
                <!-- #73: a blocked peer cannot be resumed; unblock it first. -->
                <span
                  data-testid="peer-enabled-blocked"
                  class="rounded bg-surface-elevated px-2 py-0.5 text-xs text-fg-muted"
                  title={t('admin.federation.resume_blocked_help')}
                >{t('admin.federation.enabled_no')}</span>
              {:else if !canAdmin}
                <span
                  data-testid="peer-enabled-state"
                  class={p.enabled
                    ? 'rounded bg-accent-container px-2 py-0.5 text-xs text-on-accent-container'
                    : 'rounded bg-surface-elevated px-2 py-0.5 text-xs text-fg-muted'}
                >{p.enabled ? t('admin.federation.enabled_yes') : t('admin.federation.enabled_no')}</span>
              {:else}
                <button
                  type="button"
                  class={p.enabled
                    ? 'rounded bg-accent-container px-2 py-0.5 text-xs text-on-accent-container'
                    : 'rounded bg-surface-elevated px-2 py-0.5 text-xs text-fg-muted'}
                  data-testid="peer-enabled"
                  aria-haspopup="dialog"
                  title={p.enabled ? t('admin.federation.pause_action_help') : t('admin.federation.resume_action_help')}
                  onclick={() => openPauseDialog(p)}
                >{p.enabled ? t('admin.federation.enabled_yes') : t('admin.federation.enabled_no')}</button>
              {/if}
            </td>
            <td class="px-3 py-2">
              {#if p.status === 'connected' && !canAdmin}
                <span
                  data-testid="peer-share-state"
                  class={p.share_in_visible_list
                    ? 'rounded bg-accent-container px-2 py-0.5 text-xs text-on-accent-container'
                    : 'rounded bg-surface-elevated px-2 py-0.5 text-xs text-fg-muted'}
                  title={t('admin.federation.col_share_help')}
                >{p.share_in_visible_list ? t('admin.federation.share_yes') : t('admin.federation.share_no')}</span>
              {:else if p.status === 'connected'}
                <button
                  type="button"
                  data-testid="peer-share-toggle"
                  class={p.share_in_visible_list
                    ? 'rounded bg-accent-container px-2 py-0.5 text-xs text-on-accent-container'
                    : 'rounded bg-surface-elevated px-2 py-0.5 text-xs text-fg-muted'}
                  onclick={() => toggleShareInVisible(p)}
                  title={t('admin.federation.col_share_help')}
                >{p.share_in_visible_list ? t('admin.federation.share_yes') : t('admin.federation.share_no')}</button>
              {:else}
                <span class="text-xs text-fg-muted">—</span>
              {/if}
            </td>
            <td class="px-3 py-2 text-xs text-fg-muted">
              {p.last_seen_at ? new Date(p.last_seen_at).toLocaleString() : t('admin.federation.never_seen')}
            </td>
            {#if canAdmin}
              <td class="px-3 py-2 text-right">
                <div class="flex flex-wrap justify-end gap-1">
                  {#if p.status === 'connected'}
                    <button
                      type="button"
                      data-testid="renegotiate"
                      class="rounded-md border border-border bg-surface px-2 py-0.5 text-xs hover:bg-state-hover disabled:opacity-50"
                      onclick={() => renegotiate(p)}
                      disabled={!p.enabled || p.blocked || renegotiating !== null}
                      title={p.blocked
                        ? t('admin.federation.renegotiate_blocked_help')
                        : p.enabled ? t('admin.federation.renegotiate_help') : t('admin.federation.renegotiate_disabled_help')}
                    >{renegotiating === p.id ? t('common.loading') : t('admin.federation.renegotiate')}</button>
                  {/if}
                  <button
                    type="button"
                    data-testid="peer-inbound-policy"
                    aria-haspopup="dialog"
                    class="rounded-md border border-border bg-surface px-2 py-0.5 text-xs hover:bg-state-hover"
                    title={t('admin.federation.incoming_action_help')}
                    onclick={() => openPolicyDialog(p)}
                  >{t('admin.federation.incoming')}</button>
                  <button
                    type="button"
                    data-testid="peer-block"
                    aria-haspopup="dialog"
                    class="rounded-md border border-danger/40 bg-surface px-2 py-0.5 text-xs text-danger hover:bg-danger/10"
                    title={p.blocked ? t('admin.federation.unblock_action_help') : t('admin.federation.block_action_help')}
                    onclick={() => openBlockDialog(p)}
                  >{p.blocked ? t('admin.federation.unblock') : t('admin.federation.block')}</button>
                  {#if !p.blocked}
                    <!-- #73: a blocked peer is not removed; unblock it first. -->
                    <button
                      type="button"
                      class="rounded-md border border-danger/40 bg-danger/10 px-2 py-0.5 text-xs text-danger hover:bg-danger/20"
                      onclick={() => openDefederateModal(p)}
                    >{t('admin.federation.defederate')}</button>
                  {/if}
                </div>
                {#if renegotiation?.id === p.id}
                  <div
                    role={renegotiation.kind === 'error' ? 'alert' : 'status'}
                    data-testid="renegotiate-result"
                    class={renegotiation.kind === 'error'
                      ? 'mt-2 rounded border border-danger/40 bg-danger/10 px-2 py-1 text-left text-xs text-danger'
                      : 'mt-2 rounded border border-border bg-surface-elevated px-2 py-1 text-left text-xs'}
                  >
                    {#if renegotiation.kind === 'changed'}
                      <p>{t('admin.federation.renegotiate_changed')}</p>
                    {:else if renegotiation.kind === 'unchanged'}
                      <p>{t('admin.federation.renegotiate_unchanged')}</p>
                    {:else}
                      <p>{t('admin.federation.renegotiate_error')}</p>
                      {#if renegotiation.partial}
                        <p class="mt-1">{t('admin.federation.renegotiate_partial')}</p>
                      {/if}
                      {#if renegotiation.detail}
                        <p class="mt-1 break-all font-mono text-[11px]">{renegotiation.detail}</p>
                      {/if}
                    {/if}
                    {#if renegotiation.added.length}
                      <p class="mt-1 font-mono text-[11px]">{t('admin.federation.renegotiate_added', { list: renegotiation.added.join(', ') })}</p>
                    {/if}
                    {#if renegotiation.removed.length}
                      <p class="mt-1 font-mono text-[11px]">{t('admin.federation.renegotiate_removed', { list: renegotiation.removed.join(', ') })}</p>
                    {/if}
                  </div>
                {/if}
              </td>
            {/if}
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
{/if}

<!-- Suggested peers (peer-of-peer discovery, Phase 1.22.B-d) -->
<section class="mt-8 rounded-lg border border-border bg-surface">
  <header class="flex items-center justify-between border-b border-border p-3">
    <div>
      <h3 class="text-sm font-semibold">{t('admin.federation.suggestions_title', { count: suggestions.length })}</h3>
      <p class="text-xs text-fg-muted">{t('admin.federation.suggestions_help')}</p>
    </div>
    {#if canAdmin}
      <button
        type="button"
        class="rounded-md border border-border bg-surface px-3 py-1 text-xs hover:bg-state-hover disabled:opacity-50"
        onclick={refreshSuggestions}
        disabled={refreshingSuggestions}
      >{refreshingSuggestions ? t('common.loading') : t('admin.federation.suggestions_refresh')}</button>
    {/if}
  </header>
  {#if suggestions.length === 0}
    <p class="p-4 text-center text-sm text-fg-muted">{canAdmin
      ? t('admin.federation.suggestions_empty', { button: t('admin.federation.suggestions_refresh') })
      : t('admin.federation.suggestions_empty_reader')}</p>
  {:else}
    <ul class="divide-y divide-border">
      {#each suggestions as s (s.id)}
        <li class="flex items-start justify-between gap-3 p-3">
          <div class="min-w-0 flex-1">
            <div class="font-medium">{s.suggested_display_name}</div>
            <div class="font-mono text-xs">{s.suggested_url}</div>
            <div class="mt-1 text-[11px] text-fg-muted">
              {t('admin.federation.suggestions_via')}: <span class="font-mono">{s.source_display_name}</span> ({s.source_url})
            </div>
            <div class="mt-1 text-[11px] text-fg-muted">
              {t('admin.federation.dir_fingerprint')}: <span class="font-mono">{s.suggested_fingerprint}</span>
            </div>
          </div>
          {#if canAdmin}
            <button
              type="button"
              class="flex-shrink-0 rounded-md bg-accent px-3 py-1.5 text-xs font-medium text-on-accent hover:bg-accent/90"
              onclick={() => pairFromSuggestion(s)}
            >{t('admin.federation.suggestions_pair')}</button>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</section>

<!-- Defederation cascade modal (1.22.C-e). Backed by the
     /admin/federation/peers/{id}/defederation-preview endpoint
     from 1.22.C-d. Shows exact impact before the destructive
     DELETE: per-object-kind breakdown, pending handshakes that
     would be cancelled, suggestions that would be dropped, the
     "best-effort aa:Unshare per row" caveat. -->
{#if cascadeOpenFor}
  <div
    class="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4"
    role="presentation"
    onclick={(e) => { if (e.target === e.currentTarget) closeDefederateModal(); }}
    onkeydown={(e) => { if (e.key === 'Escape') closeDefederateModal(); }}
  >
    <div
      class="w-full max-w-2xl rounded-lg border border-border bg-bg p-6 shadow-xl"
      role="dialog"
      aria-modal="true"
      aria-labelledby="cascade-title"
    >
      <h3 id="cascade-title" class="text-lg font-semibold">
        {t('admin.federation.cascade_title', { name: cascadeOpenFor.display_name })}
      </h3>
      <p class="mt-1 text-sm text-fg-muted">
        {t('admin.federation.cascade_intro', { url: cascadeOpenFor.instance_url })}
      </p>

      {#if cascadeLoading}
        <p class="mt-4 text-sm text-fg-muted">{t('admin.federation.cascade_loading')}</p>
      {:else if cascadeError}
        <p class="mt-4 text-sm text-danger">{cascadeError}</p>
      {:else if cascadePreview}
        <div class="mt-4 space-y-3 rounded border border-border bg-bg-soft p-4 text-sm">
          <p class="font-medium">
            {t('admin.federation.cascade_summary_intro')}
          </p>
          <ul class="ml-4 list-disc space-y-1">
            <li>
              <strong>{cascadePreview.total_active_shares}</strong>
              {t('admin.federation.cascade_total_shares')}
              {#if Object.keys(cascadePreview.shares_by_kind || {}).length > 0}
                <ul class="ml-4 mt-1 list-[circle] text-xs text-fg-muted">
                  {#each Object.entries(cascadePreview.shares_by_kind) as [kind, count] (kind)}
                    <li>{count} {kindLabel(kind)}</li>
                  {/each}
                </ul>
              {/if}
            </li>
            <li>
              <strong>{cascadePreview.pending_handshakes}</strong>
              {t('admin.federation.cascade_pending_handshakes')}
            </li>
            <li>
              <strong>{cascadePreview.cached_suggestions}</strong>
              {t('admin.federation.cascade_cached_suggestions')}
            </li>
            <li class="text-fg-muted">{t('admin.federation.cascade_aa_unshare_note')}</li>
          </ul>
          <p class="text-xs text-fg-muted">
            {t('admin.federation.cascade_irreversible_note')}
          </p>
        </div>
      {/if}

      <div class="mt-6 flex justify-end gap-2">
        <button
          type="button"
          class="rounded border border-border px-4 py-2 text-sm hover:bg-bg-soft disabled:opacity-50"
          disabled={cascadeBusy}
          onclick={closeDefederateModal}
        >{t('common.cancel')}</button>
        <button
          type="button"
          class="rounded bg-danger px-4 py-2 text-sm text-white hover:bg-danger-strong disabled:opacity-50"
          disabled={cascadeLoading || cascadeBusy || !!cascadeError}
          onclick={confirmDefederate}
        >
          {cascadeBusy ? t('admin.federation.cascade_defederating') : t('admin.federation.defederate')}
        </button>
      </div>
    </div>
  </div>
{/if}

<!-- #73: pause or resume one peer, with an optional note recorded by the
     same PATCH (see confirmPause). The shared Modal handles focus,
     Escape and the backdrop. -->
<Modal
  title={pauseFor
    ? t(pauseFor.enabled ? 'admin.federation.pause_title' : 'admin.federation.resume_title', { name: pauseFor.display_name })
    : ''}
  open={pauseFor !== null}
  onclose={closePauseDialog}
>
  {#if pauseFor}
    <form
      id="peer-pause-form"
      class="space-y-3 text-sm"
      data-testid="peer-pause-dialog"
      onsubmit={(e) => { e.preventDefault(); void confirmPause(); }}
    >
      <p class="text-fg">
        {t(pauseFor.enabled ? 'admin.federation.pause_intro' : 'admin.federation.resume_intro', { name: pauseFor.display_name })}
      </p>
      <p class="font-mono text-xs text-fg-muted">{pauseFor.instance_url}</p>
      <label class="block">
        <span class="mb-1 block text-xs font-medium text-fg-muted">{t('admin.federation.pause_note_label')}</span>
        <textarea
          bind:value={pauseNote}
          rows="3"
          data-testid="peer-pause-note"
          disabled={pauseBusy}
          placeholder={t('common.optional_note_placeholder')}
          class="w-full rounded-md border border-border bg-surface px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-ring"
        ></textarea>
        <span class="mt-1 block text-xs text-fg-muted">{t('admin.federation.pause_note_help')}</span>
      </label>
      {#if pauseError}
        <p role="alert" data-testid="peer-pause-error" class="rounded border border-danger/40 bg-danger/10 px-2 py-1 text-xs text-danger">
          {pauseError}
        </p>
      {/if}
    </form>
  {/if}
  {#snippet footer()}
    <button
      type="button"
      class="rounded border border-border px-4 py-2 text-sm hover:bg-bg-soft disabled:opacity-50"
      disabled={pauseBusy}
      onclick={closePauseDialog}
    >{t('common.cancel')}</button>
    <button
      type="submit"
      form="peer-pause-form"
      data-testid="peer-pause-confirm"
      class="rounded bg-accent px-4 py-2 text-sm text-on-accent hover:bg-accent/90 disabled:opacity-50"
      disabled={pauseBusy}
    >{pauseBusy ? t('common.saving') : pauseFor?.enabled ? t('common.pause') : t('common.resume')}</button>
  {/snippet}
</Modal>

<!-- #73: block or unblock one peer, with an optional note recorded by the
     same PATCH (see confirmBlock). The shared Modal handles focus, Escape
     and the backdrop. -->
<Modal
  title={blockFor
    ? t(blockFor.blocked ? 'admin.federation.unblock_title' : 'admin.federation.block_title', { name: blockFor.display_name })
    : ''}
  open={blockFor !== null}
  onclose={closeBlockDialog}
>
  {#if blockFor}
    <form
      id="peer-block-form"
      class="space-y-3 text-sm"
      data-testid="peer-block-dialog"
      onsubmit={(e) => { e.preventDefault(); void confirmBlock(); }}
    >
      <p class="text-fg">
        {t(blockFor.blocked ? 'admin.federation.unblock_intro' : 'admin.federation.block_intro', { name: blockFor.display_name })}
      </p>
      <p class="font-mono text-xs text-fg-muted">{blockFor.instance_url}</p>
      <label class="block">
        <span class="mb-1 block text-xs font-medium text-fg-muted">{t('admin.federation.block_note_label')}</span>
        <textarea
          bind:value={blockNote}
          rows="3"
          data-testid="peer-block-note"
          disabled={blockBusy}
          placeholder={t('common.optional_note_placeholder')}
          class="w-full rounded-md border border-border bg-surface px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-ring"
        ></textarea>
        <span class="mt-1 block text-xs text-fg-muted">{t('admin.federation.block_note_help')}</span>
      </label>
      {#if blockError}
        <p role="alert" data-testid="peer-block-error" class="rounded border border-danger/40 bg-danger/10 px-2 py-1 text-xs text-danger">
          {blockError}
        </p>
      {/if}
    </form>
  {/if}
  {#snippet footer()}
    <button
      type="button"
      class="rounded border border-border px-4 py-2 text-sm hover:bg-bg-soft disabled:opacity-50"
      disabled={blockBusy}
      onclick={closeBlockDialog}
    >{t('common.cancel')}</button>
    <button
      type="submit"
      form="peer-block-form"
      data-testid="peer-block-confirm"
      class="rounded bg-danger px-4 py-2 text-sm text-white hover:bg-danger-strong disabled:opacity-50"
      disabled={blockBusy}
    >{blockBusy ? t('common.saving') : blockFor?.blocked ? t('admin.federation.unblock') : t('admin.federation.block')}</button>
  {/snippet}
</Modal>

<!-- #73: the inbound policy dialog: the mute and the filters, with an
     optional note, sent in one PATCH (see confirmPolicy). -->
<Modal
  title={policyFor ? t('admin.federation.incoming_title', { name: policyFor.display_name }) : ''}
  open={policyFor !== null}
  onclose={closePolicyDialog}
>
  {#if policyFor}
    <form
      id="peer-policy-form"
      class="space-y-3 text-sm"
      data-testid="peer-policy-dialog"
      onsubmit={(e) => { e.preventDefault(); void confirmPolicy(); }}
    >
      <p class="text-fg">{t('admin.federation.incoming_intro', { name: policyFor.display_name })}</p>
      <p class="font-mono text-xs text-fg-muted">{policyFor.instance_url}</p>
      <label class="flex items-start gap-2">
        <input
          type="checkbox"
          class="mt-0.5"
          data-testid="peer-policy-mute"
          bind:checked={policyMuted}
          disabled={policyBusy}
        />
        <span>
          <span class="block font-medium">{t('admin.federation.incoming_mute_label')}</span>
          <span class="block text-xs text-fg-muted">{t('admin.federation.incoming_mute_help')}</span>
        </span>
      </label>
      <fieldset class="space-y-1">
        <legend class="mb-1 text-xs font-medium text-fg-muted">{t('admin.federation.incoming_filters_label')}</legend>
        {#each INBOUND_FILTERS as f (f)}
          <label class="flex items-center gap-2">
            <input
              type="checkbox"
              data-testid={`peer-policy-filter-${f}`}
              checked={policyFilters.includes(f)}
              disabled={policyBusy}
              onchange={(e) => togglePolicyFilter(f, (e.currentTarget as HTMLInputElement).checked)}
            />
            <span>{t(`admin.federation.incoming_filter_${f}`)}</span>
          </label>
        {/each}
      </fieldset>
      <label class="block">
        <span class="mb-1 block text-xs font-medium text-fg-muted">{t('admin.federation.incoming_note_label')}</span>
        <textarea
          bind:value={policyNote}
          rows="2"
          data-testid="peer-policy-note"
          disabled={policyBusy}
          placeholder={t('common.optional_note_placeholder')}
          class="w-full rounded-md border border-border bg-surface px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-ring"
        ></textarea>
        <span class="mt-1 block text-xs text-fg-muted">{t('admin.federation.incoming_note_help')}</span>
      </label>
      {#if policyError}
        <p role="alert" data-testid="peer-policy-error" class="rounded border border-danger/40 bg-danger/10 px-2 py-1 text-xs text-danger">
          {policyError}
        </p>
      {/if}
    </form>
  {/if}
  {#snippet footer()}
    <button
      type="button"
      class="rounded border border-border px-4 py-2 text-sm hover:bg-bg-soft disabled:opacity-50"
      disabled={policyBusy}
      onclick={closePolicyDialog}
    >{t('common.cancel')}</button>
    <button
      type="submit"
      form="peer-policy-form"
      data-testid="peer-policy-confirm"
      class="rounded bg-accent px-4 py-2 text-sm text-on-accent hover:bg-accent-strong disabled:opacity-50"
      disabled={policyBusy}
    >{policyBusy ? t('common.saving') : t('common.save')}</button>
  {/snippet}
</Modal>

<!-- #1793: moving a peer off auto-sync while it has live sharing
     policies suspends them and withdraws the shares they alone made, so
     the change waits for this confirmation, which names how many. Cancel
     puts the row's select back. -->
<Modal
  title={tierChange ? t('admin.federation.tier_off_title', { name: tierChange.peer.display_name }) : ''}
  open={tierChange !== null}
  onclose={cancelTierChange}
>
  {#if tierChange}
    <div class="space-y-3 text-sm" data-testid="peer-tier-confirm-dialog">
      <p class="text-fg" data-testid="peer-tier-confirm-count">
        {tierChange.count === null
          ? t('admin.federation.tier_off_unknown')
          : tierChange.count === 1
            ? t('admin.federation.tier_off_count_one')
            : t('admin.federation.tier_off_count_other', { count: tierChange.count })}
      </p>
      <p class="text-fg-muted">{t('admin.federation.tier_off_effect', { tier: tierLabel(tierChange.tier) })}</p>
      <p class="font-mono text-xs text-fg-muted">{tierChange.peer.instance_url}</p>
    </div>
  {/if}
  {#snippet footer()}
    <button
      type="button"
      class="rounded border border-border px-4 py-2 text-sm hover:bg-bg-soft disabled:opacity-50"
      disabled={tierBusy}
      onclick={cancelTierChange}
    >{t('common.cancel')}</button>
    <button
      type="button"
      data-testid="peer-tier-confirm"
      class="rounded bg-danger px-4 py-2 text-sm text-white hover:bg-danger-strong disabled:opacity-50"
      disabled={tierBusy}
      onclick={() => void confirmTierChange()}
    >{tierBusy ? t('common.saving') : t('admin.federation.tier_off_confirm')}</button>
  {/snippet}
</Modal>
