<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts" module>
  /** The attribute on an open menu's panel naming its trigger's id.
   *
   *  It exists for ONE reader, Modal (#1287). A menu item that opens a
   *  dialog is unmounted the moment the menu closes, so the element the
   *  dialog captured as its opener is gone by the time the dialog wants
   *  to give focus back. The control the user actually came from, and
   *  the one that is still there, is this menu's trigger. The panel
   *  carries the trigger's id so that relationship is explicit and per
   *  instance: no "last menu clicked" state, and no guessing from the
   *  DOM's shape. */
  const TRIGGER_ATTR = 'data-aa-menu-trigger';

  /** The trigger of the Menu whose panel contains `el`, or null when
   *  `el` is not inside an open Menu or that trigger is not in the
   *  document. Read it while `el` is still mounted: once the menu closes
   *  the panel is gone and so is the answer. */
  export function menuTriggerFor(el: Element | null | undefined): HTMLElement | null {
    const id = el?.closest?.(`[${TRIGGER_ATTR}]`)?.getAttribute(TRIGGER_ATTR);
    if (!id) return null;
    const trigger = document.getElementById(id);
    return trigger instanceof HTMLElement && trigger.isConnected ? trigger : null;
  }
</script>

<script lang="ts">
  // Accessible dropdown menu primitive.
  //
  // Usage:
  //   <Menu triggerClass="inline-flex rounded-md ...">
  //     {#snippet trigger({ open })}
  //       <span class="...chip styling...">{open ? '▾' : '▸'}</span>
  //     {/snippet}
  //     <a href="..." role="menuitem">Item</a>
  //   </Menu>
  //
  // THE TRIGGER SNIPPET IS NOT A BUTTON. This component renders the
  // `<button aria-haspopup="menu">` itself and the snippet fills it, so
  // the snippet's outermost element is a `<span>` carrying the chip's
  // padding, background and hover treatment. Putting a real `<button>`
  // in there nests a control inside a control: invalid markup, two tab
  // stops on one affordance, and a second thing in the accessibility
  // tree claiming to be the trigger. The example above used to show a
  // nested button and three call sites copied it (#1109).
  //
  // Behaviour:
  //   * The trigger button is inline-level and shrink-wraps the
  //     snippet; on click it opens/closes.
  //   * Default-slot content renders inside the popup div with
  //     role="menu". Caller is responsible for marking each item
  //     with role="menuitem".
  //   * Closes on Escape, on outside click, and on activating any
  //     <a> / <button> inside (via the click bubbling up).
  //   * Focus returns to the trigger on close. A dialog opened FROM an
  //     item returns focus to the trigger when it closes, too: the item
  //     is gone by then, and Modal resolves the trigger through
  //     `menuTriggerFor` (#1287).
  //   * Arrow-key navigation moves focus between items.

  import { onDestroy } from 'svelte';

  interface Props {
    /** Trigger content. Receives `open` so the trigger can render
        a state-aware icon. */
    trigger: import('svelte').Snippet<[{ open: boolean }]>;
    /** Menu content. */
    children: import('svelte').Snippet;
    /** Where to anchor the popup, relative to the trigger. */
    align?: 'left' | 'right';
    /** Extra class to apply to the popup container. */
    panelClass?: string;
    /** `data-testid` for the trigger button — pin one when the
        dropdown is meant to be a stable target for Playwright /
        UI dogfood. Optional; menus without it still work, they're
        just not reachable by testid. See helpers/testids.ts. */
    triggerTestId?: string;
    /** `data-testid` for the dropdown panel (rendered when open). */
    panelTestId?: string;
    /** Class for the wrapping trigger BUTTON. It MUST generate a box.
     *
     *  The default used to be `contents`, and that was the #1109
     *  defect: an element with `display: contents` generates no box,
     *  browsers stopped making an exception for form controls, and the
     *  button became styling scaffolding that no longer existed at
     *  layout time. Measured in Chromium on `/` (#1097): every
     *  `button[aria-haspopup="menu"]` carrying `class="contents"`
     *  reported `getClientRects().length === 0`, refused `.focus()`,
     *  and was skipped by Tab. The visible chip inside it is a
     *  `<span>`, which is not focusable either, so there was nothing
     *  left to land on — a keyboard user could not open the user menu,
     *  which meant they could not sign out.
     *
     *  The default is now `inline-flex`, and every call site in the
     *  tree passes an explicit value that shrink-wraps its own chip.
     *  The rule for a new one: the CHIP keeps its padding, background
     *  and hover treatment; this class carries only the box (usually
     *  `inline-flex`), the matching corner radius so the focus ring
     *  traces the chip's shape, and the ring itself. Never `contents`,
     *  and never anything with `display: none` behind a breakpoint —
     *  the trigger is the only focusable thing in this component until
     *  the panel opens.
     *
     *  Focusability is pinned by
     *  `scripts/dogfood/ui/tests/standalone/menu-trigger-focus-1109.spec.ts`. */
    triggerClass?: string;
    /** Opt-in phone fit (#1837) for a wide panel anchored to a trigger
     *  near the screen edge. Below the `md` breakpoint the wrapper is
     *  left unpositioned, so the panel is placed against the nearest
     *  positioned ancestor (the full-width chrome layer for the header),
     *  spanning it with a 1rem gutter each side, at most 24rem wide and
     *  pushed to the inline end. The vertical inset stays automatic, so
     *  the panel still opens directly under its own trigger, even when
     *  the header wraps. From `md` up nothing changes. Off by default:
     *  every other menu keeps its trigger-aligned placement. */
    fitNarrow?: boolean;
  }

  let {
    trigger,
    children,
    align = 'right',
    panelClass = '',
    triggerTestId,
    panelTestId,
    triggerClass = 'inline-flex',
    fitNarrow = false,
  }: Props = $props();

  let open = $state(false);
  // A stable per-instance id: the panel names its trigger by it, both
  // for assistive technology (aria-labelledby) and for Modal (#1287).
  const uid = $props.id();
  const triggerId = `aa-menu-${uid}`;
  let triggerEl: HTMLElement | undefined = $state();
  let panelEl: HTMLDivElement | undefined = $state();

  function toggle(e: MouseEvent) {
    if (e.currentTarget instanceof HTMLElement) {
      triggerEl = e.currentTarget;
    }
    open = !open;
  }

  function close() {
    if (!open) return;
    open = false;
    triggerEl?.focus();
  }

  function handleKeydown(e: KeyboardEvent) {
    if (!open) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      close();
      return;
    }
    if (!panelEl) return;
    const items = Array.from(
      panelEl.querySelectorAll<HTMLElement>('[role="menuitem"], a, button'),
    ).filter((el) => !el.hasAttribute('disabled'));
    if (items.length === 0) return;
    const idx = items.indexOf(document.activeElement as HTMLElement);
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      items[(idx + 1 + items.length) % items.length]?.focus();
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      items[(idx - 1 + items.length) % items.length]?.focus();
    } else if (e.key === 'Home') {
      e.preventDefault();
      items[0]?.focus();
    } else if (e.key === 'End') {
      e.preventDefault();
      items[items.length - 1]?.focus();
    }
  }

  function handleDocClick(e: MouseEvent) {
    if (!open) return;
    const t = e.target as Node;
    if (panelEl?.contains(t) || triggerEl?.contains(t)) return;
    close();
  }

  function handlePanelClick(e: MouseEvent) {
    // Auto-close when the user picks an item.
    const t = e.target as HTMLElement;
    if (t.closest('a, button[role="menuitem"], [role="menuitem"]')) {
      // Allow the click to navigate first, then close on the next tick.
      queueMicrotask(close);
    }
  }

  $effect(() => {
    if (open) {
      document.addEventListener('click', handleDocClick, true);
      window.addEventListener('keydown', handleKeydown);
      // Move focus into the first menu item once the panel renders.
      queueMicrotask(() => {
        const first = panelEl?.querySelector<HTMLElement>('a, button, [role="menuitem"]');
        first?.focus();
      });
      return () => {
        document.removeEventListener('click', handleDocClick, true);
        window.removeEventListener('keydown', handleKeydown);
      };
    }
  });

  onDestroy(() => {
    document.removeEventListener('click', handleDocClick, true);
    window.removeEventListener('keydown', handleKeydown);
  });
</script>

<div class={fitNarrow ? 'inline-block md:relative' : 'relative inline-block'}>
  <button
    type="button"
    id={triggerId}
    onclick={toggle}
    aria-haspopup="menu"
    aria-expanded={open}
    data-testid={triggerTestId}
    class={triggerClass}
  >
    {@render trigger({ open })}
  </button>

  {#if open}
    <div
      bind:this={panelEl}
      role="menu"
      aria-labelledby={triggerId}
      data-aa-menu-trigger={triggerId}
      onclick={handlePanelClick}
      data-testid={panelTestId}
      class={`absolute z-40 mt-1 min-w-[12rem] rounded-md border border-border bg-surface py-1 shadow-lg focus:outline-none ${align === 'right' ? 'right-0' : 'left-0'} ${panelClass} ${fitNarrow ? 'max-md:inset-x-4 max-md:ms-auto max-md:w-auto max-md:min-w-0 max-md:max-w-[24rem]' : ''}`}
      data-fit-narrow={fitNarrow ? '' : undefined}
    >
      {@render children()}
    </div>
  {/if}
</div>
