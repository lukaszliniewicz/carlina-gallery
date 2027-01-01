<!-- Lets a model look more closely at the photos that fit some words best, and puts them in its order. -->
<script lang="ts">
  import { onMount, tick, untrack } from 'svelte';
  import { shortly } from '../arrivals/duration';
  import { t } from '../text';
  import type { Selection } from './api';
  import type { Looked, PhotoList } from './list.svelte';
  import { lookAgain, lookingModels, type Level, type LookingModel } from './looks';

  let { list, selection, resting = false, wanted, engaged }: {
    list: PhotoList;
    selection?: Selection;
    /** The photos are in another order now, so there is nothing to offer. What a model has said is still good for it. */
    resting?: boolean;
    /** What the address of the page asks for. Then nobody has to press a button. */
    wanted?: { look?: number; with?: string };
    /** Somebody is in the middle of these photos, so they must not change their places now. */
    engaged: () => boolean;
  } = $props();

  let models = $state.raw<LookingModel[]>([]);
  let chosen = $state('');
  let done = $state(0);
  let all = $state(0);
  let problem = $state('');
  /** For those who do not see the photos change their places. */
  let said = $state('');
  let under = $state.raw<AbortController>();
  type Result = Looked & { key: string; leftOut: number };
  let result = $state.raw<Result>();
  /** The one whose order the photos have now. Without one it is the first order. */
  let shown = $state.raw<Result>();
  let stop = $state<HTMLButtonElement>();
  let row = $state<HTMLElement>();

  const id = $props.id();
  const model = $derived(models.find(({ key }) => key === chosen) ?? models[0]);
  /** With fewer photos than a level has, it takes less time, and the next one would be the same. */
  const levels = $derived.by(() => {
    const known = result && result.key === model?.key ? result.numbers.size + result.leftOut : 0;
    return (model?.levels ?? [])
      .filter((_, index, every) => index === 0 || every[index - 1].photos < list.total)
      .map(({ photos, seconds }) => (photos < list.total ? { photos, seconds } : { photos: list.total, seconds: Math.ceil((seconds * list.total) / photos) }))
      .filter(({ photos }) => photos > known);
  });

  onMount(() => {
    const asking = new AbortController();
    // Without an answer, the page is as it would be without such a model.
    lookingModels(asking.signal).then((found) => (models = found.filter(({ levels }) => levels.length)), () => undefined);
    return () => {
      asking.abort();
      under?.abort();
    };
  });

  let begun = '';
  $effect(() => {
    // The order of the photos can change without another look.
    const asked = `${wanted?.look} ${wanted?.with}`;
    if (!wanted?.look || !models.length || !list.total || asked === begun) return;
    begun = asked;
    const photos = wanted.look;
    untrack(() => {
      under?.abort();
      chosen = wanted.with ?? '';
      void look({ photos }, false);
    });
  });

  async function look({ photos }: Pick<Level, 'photos'>, pressed = true) {
    const { key, name, fits } = model;
    const mine = (under = new AbortController());
    problem = '';
    done = 0;
    all = photos;
    said = t.look.begun(name);
    if (pressed) void tick().then(() => stop?.focus());
    try {
      const { numbers, leftOut, problem: trouble } = await lookAgain(selection, key, photos, mine.signal, (now, of) => { done = now; all = of; });
      if (mine.signal.aborted) return;
      if (trouble) problem = said = trouble === 'second_look_no_answer' ? t.look.silent(name) : t.look.problem;
      else {
        result = { key, model: name, numbers, leftOut, fits };
        if (engaged()) said = t.look.found(name);
        else void show(result);
      }
    } catch {
      if (!mine.signal.aborted) problem = said = t.look.problem;
    } finally {
      if (under === mine) await finish();
    }
  }

  /** The button that somebody has used is gone, so the next one gets the focus. */
  async function finish() {
    const here = document.activeElement === stop;
    under = undefined;
    await tick();
    if (here) row?.querySelector('button')?.focus({ preventScroll: true });
  }

  function cancel() {
    under?.abort();
    said = '';
    void finish();
  }

  /** Puts the photos in the order of a look, or in the first one. */
  async function show(next?: Result, top = false) {
    shown = next;
    list.arrange(next);
    said = next ? t.look.arranged(next.model, next.numbers.size) : t.look.first;
    if (!top) return;
    // The page first follows the photo that was on the screen to its new place.
    await tick();
    window.scrollTo({ top: 0 });
  }
</script>

{#if model && (under || !resting)}
  <div class="look" role="group" aria-labelledby="{id}-title">
    {#if under}
      <p id="{id}-title">{done || !model.loading_seconds ? t.look.looking(model.name, done, all) : t.look.starting(model.name, shortly(model.loading_seconds))}</p>
      <div class="row">
        <progress value={done} max={all} aria-label={t.look.progress}></progress>
        <button bind:this={stop} class="quiet-action" type="button" onclick={cancel}>{t.look.stop}</button>
      </div>
    {:else}
      <p id="{id}-title">
        {#if !result}{t.look.offer(model.name)}
        {:else if shown === result}{[t.look.arranged(result.model, result.numbers.size), ...(result.leftOut ? [t.look.leftOut(result.leftOut)] : [])].join(' ')}
        {:else}{t.look.found(result.model)}{/if}
      </p>
      <div class="row" bind:this={row}>
        {#if shown !== result}<button class="secondary-action" type="button" onclick={() => void show(result, true)}>{t.look.showNew}</button>{/if}
        {#if shown}<button class="secondary-action" type="button" onclick={() => void show(undefined, true)}>{t.look.showFirst}</button>{/if}
        {#each levels as level (level.photos)}
          <button class="secondary-action" type="button" onclick={() => look(level)}>{t.look.at(level.photos, level.photos === list.total, shortly(level.seconds))}</button>
        {/each}
        {#if models.length > 1}
          <label class="field">
            <span>{t.look.with}</span>
            <select value={model.key} onchange={(event) => (chosen = event.currentTarget.value)}>
              {#each models as { key, name } (key)}<option value={key}>{name}</option>{/each}
            </select>
          </label>
        {/if}
      </div>
      {#if problem}<p class="form-message error">{problem}</p>{/if}
    {/if}
    <p class="sr-only" role="status">{said}</p>
  </div>
{/if}

<style>
  .look {
    display: grid;
    padding: 0 8px 18px;
    gap: 8px;
  }

  p {
    max-width: 70ch;
    color: var(--quiet);
  }

  p.error {
    color: var(--bad);
  }

  .row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    min-height: 44px;
    gap: 8px;
  }

  label {
    display: inline-flex;
    align-items: center;
    margin-left: 6px;
    gap: 8px;
    color: var(--quiet);
  }

  .field select {
    width: auto;
    min-height: 44px;
    color: var(--ink);
  }

  progress {
    width: min(340px, 60vw);
    height: 6px;
    accent-color: var(--thistle);
  }

  @media (max-width: 700px) {
    .look {
      padding-inline: 12px;
    }

    .row button {
      padding-inline: 12px;
    }
  }
</style>
