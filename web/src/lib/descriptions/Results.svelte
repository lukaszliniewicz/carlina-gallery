<!-- What a model has written about the photos of one entry of the queue. -->
<script lang="ts">
  import { locale, t } from '../text';
  import Picture from '../ui/Picture.svelte';
  import { queue, results, retry, type Entry, type Result } from './api';

  let { id }: { id: string } = $props();

  const states = ['done', 'skipped', 'failed'] as const;
  let shown = $state<Result['state']>('done');
  let entry = $state.raw<Entry>();
  let known = $state.raw<Result[]>();
  let next = $state<string>();
  let busy = $state(false);
  let loading = $state(false);
  let problem = $state('');
  /** How often results have been asked for. Only the latest answer counts. */
  let asked = 0;

  const time = new Intl.DateTimeFormat(locale, { dateStyle: 'medium', timeStyle: 'short' });

  $effect(() => {
    const under = new AbortController();
    void load(shown, undefined, under.signal);
    queue(under.signal).then(({ entries }) => (entry = entries.find((other) => other.id === id)), () => {});
    return () => under.abort();
  });

  async function load(wanted: Result['state'], after?: string, signal?: AbortSignal) {
    const turn = ++asked;
    loading = true;
    problem = '';
    try {
      const answer = await results(id, wanted, after, signal);
      if (turn !== asked) return;
      known = after ? [...(known ?? []), ...answer.photos] : answer.photos;
      next = answer.next;
    } catch {
      if (turn === asked && !signal?.aborted) problem = t.common.loadProblem;
    } finally {
      if (turn === asked) loading = false;
    }
  }

  function show(state: Result['state']) {
    if (state === shown) return;
    known = next = undefined;
    shown = state;
  }

  async function again() {
    busy = true;
    try {
      entry = await retry(id);
      if (shown === 'failed') await load('failed');
    } catch {
      problem = t.descriptions.problem;
    } finally {
      busy = false;
    }
  }
</script>

<div class="settings-view">
  <section class="settings-card">
    <p><a href="/settings/descriptions">{t.descriptions.back}</a></p>
    {#if entry}<h2>{entry.name}</h2>{/if}
    <div class="states" role="group" aria-label={t.descriptions.results}>
      {#each states as one (one)}
        <button type="button" aria-pressed={shown === one} onclick={() => show(one)}>{t.descriptions.states[one]} {#if entry}<span>{entry[one].toLocaleString(locale)}</span>{/if}</button>
      {/each}
    </div>
    {#if known && !known.length}<p class="settings-note">{t.descriptions.noResults[shown]}</p>{/if}
    {#if shown === 'failed' && known?.length && entry?.may.change}
      <div class="actions"><button class="secondary-action" type="button" disabled={busy} onclick={again}>{t.descriptions.retry}</button></div>
    {/if}
    {#if known?.length}
      <ul>
        {#each known as { photo, reason, caption, tags, proposed, text, landmarks, model, at } (photo.id)}
          <li>
            <a href="/photo/{photo.id}"><Picture {photo} width={150} alt={photo.name} /></a>
            <div>
              {#if caption}<p>{caption}</p>{/if}
              {#if tags.length || proposed.length}
                <p class="tags">{#each tags as tag (tag.id)}<span>{tag.name}</span>{/each}{#each proposed as name, index (index)}<span class="proposed">{name}</span>{/each}</p>
              {/if}
              {#if landmarks.length}<p>{t.descriptions.details.landmarks}: {landmarks.join(', ')}</p>{/if}
              {#if text}<p class="text">{t.descriptions.textIn}: {text}</p>{/if}
              {#if reason}<p>{Object.hasOwn(t.descriptions.reasons, reason) ? t.descriptions.reasons[reason] : reason}</p>{/if}
              {#if model && at}<p class="quiet">{model}, {time.format(new Date(at))}</p>{/if}
            </div>
          </li>
        {/each}
      </ul>
    {/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    {#if next}<div class="actions"><button class="secondary-action" type="button" disabled={loading} onclick={() => load(shown, next)}>{t.descriptions.earlier}</button></div>{/if}
  </section>
</div>

<style>
  .states {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }

  .states button {
    min-height: 44px;
    padding: 6px 14px;
    border-radius: 8px;
    background: var(--panel);
  }

  .states [aria-pressed='true'] {
    color: var(--thistle);
    background: var(--thistle-soft);
    font-weight: 600;
  }

  .states span {
    margin-left: 4px;
    opacity: 0.8;
  }

  ul {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    display: grid;
    grid-template-columns: 150px minmax(0, 1fr);
    align-items: start;
    padding: 18px 0;
    gap: 18px;
    border-top: 1px solid var(--line);
  }

  li > a {
    height: 150px;
    overflow: hidden;
    border-radius: 8px;
  }

  li > div {
    display: grid;
    gap: 8px;
  }

  .tags {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }

  .tags span {
    padding: 2px 10px;
    border-radius: 14px;
    background: var(--panel);
  }

  .tags .proposed {
    border: 1px dashed var(--edge);
    background: none;
  }

  .text {
    overflow-wrap: anywhere;
    white-space: pre-line;
  }

  .quiet {
    color: var(--quiet);
  }

  @media (max-width: 700px) {
    li {
      grid-template-columns: 96px minmax(0, 1fr);
      gap: 14px;
    }

    li > a {
      height: 96px;
    }
  }
</style>
