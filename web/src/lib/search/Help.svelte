<!-- How the search works, for everybody who uses it: what it looks through, what can be typed, and which models get their photos. -->
<script module lang="ts">
  let open = $state(false);

  export const showSearchHelp = () => void (open = true);
</script>

<script lang="ts">
  import { usedModels, type UsedModel } from '../photos/looks';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { inQuotes, words } from './line';

  let models = $state<UsedModel[]>();
  let unknown = $state(false);

  const first = $derived(models?.filter((model) => model.for === 'search') ?? []);
  const second = $derived(models?.filter((model) => model.for === 'second_look') ?? []);
  /** Until the answer is there, the help reads as in a gallery that has both. */
  const sees = $derived(!models || first.length > 0);

  // Whoever signs in next has not asked for it.
  $effect(() => () => void (open = false));

  $effect(() => {
    if (!open) return;
    const under = new AbortController();
    unknown = false;
    usedModels(under.signal).then((found) => (models = found), () => (unknown = !under.signal.aborted));
    return () => under.abort();
  });
</script>

{#snippet by(models: UsedModel[])}
  {#each models as model (model)}<p class="by">{t.searchHelp.runs[model.where](model.name, model.service)}</p>{/each}
{/snippet}

{#if open}
  <Dialog title={t.searchHelp.title} wide onclose={() => (open = false)}>
    <div class="parts">
      <section>
        <h3>{t.panel.words}</h3>
        <p>{t.searchHelp.words}</p>
      </section>
      <section class="beside">
        <h3>{t.panel.meaning}</h3>
        <p>{t.searchHelp.meaning}</p>
        {@render by(first)}
        {#if !sees}<p class="by">{t.searchHelp.none}</p>{/if}
        {#if second.length}
          <p>{t.searchHelp.again}</p>
          {@render by(second)}
        {/if}
        {#if unknown}<p class="by" role="alert">{t.searchHelp.unknown}</p>{/if}
      </section>
      <section class="typing">
        <h3>{t.searchHelp.typing}</h3>
        <dl>
          {#each words as word (word)}
            {@const [value, finds] = t.searchHelp.examples[word]}
            <div><dt>{t.search.typed[word]}:{value.includes(' ') ? inQuotes(value) : value}</dt><dd>{finds}</dd></div>
          {/each}
          <div><dt>-{t.search.typed.tag}:{t.searchHelp.without[0]}</dt><dd>{t.searchHelp.without[1]}</dd></div>
        </dl>
        <p>{t.searchHelp.together}</p>
      </section>
      <section class="missing">
        <h3>{t.searchHelp.missing}</h3>
        <ul>
          {#each [...(sees ? t.searchHelp.unseen : []), ...t.searchHelp.reasons] as reason (reason)}<li>{reason}</li>{/each}
        </ul>
      </section>
    </div>
  </Dialog>
{/if}

<style>
  .parts {
    display: grid;
    gap: 14px 32px;
  }

  h3 {
    margin: 0 0 4px;
    font: 600 16px/1.4 var(--text);
  }

  p {
    margin: 0 0 6px;
  }

  .by {
    color: var(--quiet);
  }

  dl {
    display: grid;
    margin: 0 0 8px;
    gap: 0 32px;
  }

  dl div {
    display: grid;
    align-items: baseline;
    grid-template-columns: 148px 1fr;
    padding: 3px 0;
    gap: 12px;
  }

  dt {
    overflow-wrap: anywhere;
    color: var(--thistle);
    font-weight: 600;
  }

  dd {
    margin: 0;
  }

  ul {
    margin: 0;
    padding-left: 18px;
  }

  li {
    padding: 2px 0;
  }

  /* With room for two columns, all of it is there at a glance. */
  @media (min-width: 701px) {
    .parts,
    dl {
      grid-template-columns: 1fr 1fr;
    }

    .parts {
      grid-template-rows: auto 1fr auto;
    }

    .beside {
      grid-area: 1 / 2 / 3 / 3;
    }

    .missing {
      grid-area: 2 / 1;
    }

    .typing {
      grid-area: 3 / 1 / 4 / 3;
    }
  }
</style>
