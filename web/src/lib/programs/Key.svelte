<!-- The key of a program, which the gallery shows only once, and what to do with it. -->
<script lang="ts">
  import { t } from '../text';
  import type { Program } from './api';
  import { instructions } from './choices';

  let { program, onclose }: { program: Program & { key: string }; onclose: () => void } = $props();

  const address = `${location.origin}/mcp`;
  const clients = ['claude', 'opencode', 'codex', 'other'] as const;
  let client = $state<(typeof clients)[number]>('claude');
  let copied = $state('');

  const known = $derived(instructions(address, program.key));
  const texts = $derived(client === 'other' ? [address, program.key] : [known[client].text]);
  const unprotected = location.protocol === 'http:' && !['localhost', '127.0.0.1', '[::1]'].includes(location.hostname);

  async function copy(text: string) {
    await navigator.clipboard.writeText(text);
    copied = text;
  }

  let title = $state<HTMLElement>();
  $effect(() => title?.focus());
</script>

<section class="settings-card" aria-labelledby="program-key">
  <h2 id="program-key" tabindex="-1" bind:this={title}>{t.programs.ready(program.name)}</h2>
  <p>{t.programs.once}</p>
  {#if unprotected}<p class="form-message error">{t.programs.unprotected}</p>{/if}
  <div class="field">
    <label for="program-client">{t.programs.client}</label>
    <select id="program-client" bind:value={client}>
      {#each clients as one (one)}<option value={one}>{t.programs.clients[one]}</option>{/each}
    </select>
  </div>
  {#if client === 'other'}<p>{t.programs.other}</p>
  {:else if 'file' in known[client]}<p>{t.programs.file((known[client] as { file: string }).file)}</p>
  {:else}<p>{t.programs.run}</p>{/if}
  {#each texts as text, index (text)}
    <div class="text">
      {#if client === 'other'}<b>{index ? t.programs.key : t.programs.address}</b>{/if}
      <!-- A click chooses all of it, for browsers that do not let a page copy. -->
      <pre><code>{text}</code></pre>
      {#if navigator.clipboard}
        <button class="secondary-action" type="button" onclick={() => copy(text)}>{copied === text ? t.programs.copied : t.programs.copy}</button>
      {/if}
    </div>
  {/each}
  <span class="sr-only" role="status">{copied ? t.programs.copied : ''}</span>
  <div class="actions"><button class="primary-action" type="button" onclick={onclose}>{t.programs.finished}</button></div>
</section>

<style>
  h2:focus {
    outline: 0;
  }

  select {
    max-width: 260px;
  }

  .text {
    display: grid;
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
