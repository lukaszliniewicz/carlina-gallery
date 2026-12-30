<!-- Photos that models describe: what is going on, and what they have proposed. -->
<script lang="ts">
  import { t } from '../text';
  import { queue, type Entry, type Queue } from './api';
  import OneEntry from './Entry.svelte';
  import Proposals from './Proposals.svelte';
  import Start from './Start.svelte';

  let known = $state.raw<Queue>();
  let problem = $state(false);
  let starting = $state(false);
  /** How often the queue has been asked for. Only the latest answer counts. */
  let asked = 0;

  $effect(() => {
    const under = new AbortController();
    void load(under.signal);
    const again = setInterval(() => document.visibilityState === 'visible' && load(under.signal), 5000);
    return () => {
      clearInterval(again);
      under.abort();
    };
  });

  async function load(signal?: AbortSignal) {
    const turn = ++asked;
    try {
      const latest = await queue(signal);
      if (turn !== asked) return;
      known = latest;
      problem = false;
    } catch {
      if (turn === asked) problem = !signal?.aborted;
    }
  }

  const replace = (entry: Entry) => {
    if (known) known = { ...known, entries: known.entries.map((other) => (other.id === entry.id ? entry : other)) };
    void load();
  };
</script>

<div class="settings-view">
  <section class="settings-card">
    <p>{t.descriptions.help}</p>
    <div class="actions"><button class="primary-action" type="button" onclick={() => (starting = true)}>{t.descriptions.all}</button></div>
    {#if problem}<p class="form-message error" role="alert">{t.common.tryingAgain}</p>{/if}
    {#if known && !known.entries.length}<p class="settings-note">{t.descriptions.none}</p>{/if}
  </section>
  {#if known?.entries.length}
    <ul>
      {#each known.entries as entry, index (entry.id)}<OneEntry {entry} first={index === 0} onchanged={replace} onremoved={() => load()} />{/each}
    </ul>
  {/if}
  {#if known}<Proposals results={known.entries.reduce((sum, { done }) => sum + done, 0)} />{/if}
</div>
{#if starting}
  <Start which={{ selection: {}, expected: 0 }} title={t.descriptions.allPhotos} onstarted={() => { starting = false; void load(); }} onclose={() => (starting = false)} />
{/if}

<style>
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  ul > :global(li) {
    padding: 26px 0;
    border-top: 1px solid var(--line);
  }
</style>
