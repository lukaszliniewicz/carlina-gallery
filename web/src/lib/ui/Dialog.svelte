<!-- A small window above the page for one question. Closing it without an answer changes nothing. -->
<script lang="ts">
  import type { Snippet } from 'svelte';
  import { t } from '../text';
  import Icon from './Icon.svelte';
  import Toast from './Toast.svelte';

  let { title, wide = false, onclose, children }: {
    title: string;
    /** For more than one question. It is below the bar then, and does not jump when something comes or goes in it. */
    wide?: boolean;
    onclose: () => void;
    children: Snippet;
  } = $props();

  let dialog = $state<HTMLDialogElement>();
  const id = $props.id();

  $effect(() => dialog?.showModal());
</script>

<dialog bind:this={dialog} class={{ wide }} aria-labelledby={id} {onclose} onpointerdown={(event) => { if (event.target === dialog) dialog.close(); }}>
  <div>
    <header>
      <h2 {id}>{title}</h2>
      <button type="button" aria-label={t.common.close} title={t.common.close} onclick={() => dialog?.close()}><Icon name="close" /></button>
    </header>
    {@render children()}
  </div>
  <!-- The answers are at the lower end, so nothing may lie on them. -->
  <Toast above />
</dialog>

<style>
  dialog {
    width: min(440px, calc(100vw - 24px));
    max-height: calc(100dvh - 24px);
    padding: 0;
    overflow-y: auto;
    border: 0;
    border-radius: 12px;
    color: var(--ink);
    background: var(--ground);
    box-shadow: 0 20px 60px #0007;
    overscroll-behavior: contain;
  }

  .wide {
    width: min(720px, calc(100vw - 24px));
    margin-top: 12px;
  }

  /* It has the focus itself when there is nothing to fill in. */
  dialog:focus-visible {
    outline: 0;
  }

  dialog::backdrop {
    background: #0008;
  }

  div {
    padding: 20px;
  }

  /* A form in it has distances of its own. */
  div > :global(.actions) {
    margin-top: 20px;
  }

  header {
    display: flex;
    align-items: start;
    justify-content: space-between;
    margin-bottom: 16px;
    gap: 8px;
  }

  h2 {
    overflow-wrap: anywhere;
  }

  button {
    display: grid;
    flex: none;
    width: 44px;
    height: 44px;
    margin: -9px -10px -9px 0;
    border-radius: 8px;
    place-items: center;
  }

  button:hover {
    background: var(--panel);
  }
</style>
