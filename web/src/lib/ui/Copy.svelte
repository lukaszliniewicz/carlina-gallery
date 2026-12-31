<!-- Text for a file or a terminal, with a button that copies it. -->
<script lang="ts">
  import { t } from '../text';

  let { text }: { text: string } = $props();

  let copied = $state('');

  async function copy() {
    const written = text; // Somebody can go on typing meanwhile.
    await navigator.clipboard.writeText(written);
    copied = written;
  }
</script>

<div>
  <!-- A click chooses all of it, for browsers that do not let a page copy. -->
  <pre><code>{text}</code></pre>
  {#if navigator.clipboard}
    <button class="secondary-action" type="button" onclick={copy}>{copied === text ? t.common.copied : t.common.copy}</button>
  {/if}
  <span class="sr-only" role="status">{copied === text ? t.common.copied : ''}</span>
</div>

<style>
  div {
    position: relative;
    display: grid;
    width: 100%;
    justify-items: start;
    gap: 8px;
  }

  pre {
    width: 100%;
    margin: 0;
    padding: 14px 16px;
    border-radius: 8px;
    background: var(--panel);
    font: 15px/1.5 ui-monospace, 'Cascadia Mono', Menlo, monospace;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    user-select: all;
  }

  code {
    font: inherit;
  }
</style>
