<!-- A small window above the page for one question. Closing it without an answer changes nothing. -->
<script lang="ts">
  import type { Snippet } from 'svelte';
  import Toast from './Toast.svelte';

  let { title, onclose, children }: { title: string; onclose: () => void; children: Snippet } = $props();

  let dialog = $state<HTMLDialogElement>();
  const id = $props.id();

  $effect(() => dialog?.showModal());
</script>

<dialog bind:this={dialog} aria-labelledby={id} {onclose} onpointerdown={(event) => { if (event.target === dialog) dialog.close(); }}>
  <div>
    <h2 {id}>{title}</h2>
    {@render children()}
  </div>
  <Toast />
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

  h2 {
    margin-bottom: 16px;
  }
</style>
