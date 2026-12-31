<!-- A small question mark beside a heading. It opens the background, for those who want it. -->
<script lang="ts">
  import type { Snippet } from 'svelte';
  import { t } from '../text';

  let { about, children }: { /** What it explains, for those who hear the page. */ about: string; children: Snippet } = $props();

  const id = $props.id();
</script>

<button type="button" popovertarget={id} aria-label={t.common.explain(about)} title={t.common.explain(about)}>?</button>
<div {id} popover role="note" aria-label={about}>{@render children()}</div>

<style>
  button {
    position: relative;
    display: inline-grid;
    width: 24px;
    height: 24px;
    border-radius: 50%;
    color: var(--quiet);
    font: 600 14px/1 var(--text);
    vertical-align: middle;
    box-shadow: inset 0 0 0 1px var(--edge);
    place-items: center;
  }

  /* Small to look at, and large enough for a finger. */
  button::after {
    position: absolute;
    inset: -10px;
    content: '';
  }

  button:hover {
    color: var(--ink);
    background: var(--panel);
  }

  [popover] {
    position: fixed;
    inset: auto 12px 12px auto;
    width: min(460px, calc(100vw - 24px));
    max-height: min(70dvh, 560px);
    margin: 0;
    padding: 18px 20px;
    overflow: auto;
    border: 1px solid var(--line);
    border-radius: 10px;
    color: var(--ink);
    background: var(--ground);
    font: 400 16px/1.5 var(--text);
    letter-spacing: normal;
    box-shadow: var(--shade);
  }

  [popover] > :global(* + *) {
    margin-top: 12px;
  }

  /* Beside its question mark where the browser can do that, otherwise in the corner. */
  @supports (position-area: bottom) {
    [popover] {
      inset: auto;
      margin: 8px 12px;
      position-area: bottom span-right;
      position-try-fallbacks: flip-block, flip-inline, flip-block flip-inline, bottom, top;
    }
  }
</style>
