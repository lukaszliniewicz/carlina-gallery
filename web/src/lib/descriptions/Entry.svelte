<!-- Some photos in the queue: how far they are, who is at work, and what a person can do about it. -->
<script lang="ts">
  import { locale, t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { change, remove, type Entry } from './api';

  let { entry, first, onchanged, onremoved }: {
    entry: Entry;
    /** Nothing is before it in the queue. */
    first: boolean;
    onchanged: (entry: Entry) => void;
    onremoved: () => void;
  } = $props();

  let busy = $state(false);
  let problem = $state(false);
  let removing = $state(false);

  const id = $props.id();
  const time = new Intl.DateTimeFormat(locale, { dateStyle: 'medium', timeStyle: 'short' });
  const over = $derived(entry.done + entry.skipped + entry.failed);
  const tried = $derived(entry.trial !== null && over >= entry.trial && over < entry.photos);
  const finished = $derived(entry.state === 'finished');
  const numbers = $derived([
    t.descriptions.progress(entry.done, entry.photos),
    entry.skipped ? t.descriptions.skipped(entry.skipped) : '',
    entry.failed ? t.descriptions.failed(entry.failed) : '',
    entry.state === 'running' && entry.minutes_left ? t.descriptions.left(entry.minutes_left) : ''
  ].filter(Boolean).join(', '));

  async function run<T>(what: () => Promise<T>, then: (answer: T) => void) {
    busy = true;
    problem = false;
    try {
      then(await what());
    } catch {
      problem = true;
    } finally {
      busy = false;
      removing = false;
    }
  }

  const set = (what: Parameters<typeof change>[1]) => run(() => change(entry.id, what), onchanged);
  const end = (results: 'keep' | 'discard') => run(() => remove(entry.id, results), onremoved);
</script>

<li aria-labelledby={id}>
  <h2 {id}>{entry.name}</h2>
  <progress value={over} max={Math.max(entry.photos, 1)} aria-labelledby={id}></progress>
  <p>{numbers}</p>
  {#if tried}<p class="progress" role="status">{t.descriptions.tried(t.photos.count(entry.photos - over))}</p>
  {:else if entry.problem}<p class="form-message error" role="alert">{t.descriptions.problems[entry.problem.code]}</p>
  {:else if entry.state === 'paused'}<p class="quiet">{t.descriptions.paused}</p>
  {:else if finished}<p class="quiet">{t.descriptions.complete}</p>
  {:else if entry.working.length}
    {#each entry.working as { model, program }, index (index)}<p class="quiet">{t.descriptions.working(model, program)}</p>{/each}
  {:else if entry.state === 'waiting' && entry.writer === 'programs'}
    <p class="quiet">{t.descriptions.waiting} <a href="/settings/programs">{t.descriptions.connect}</a></p>
  {/if}
  {#if entry.last && !entry.working.length}<p class="quiet">{t.descriptions.last(time.format(new Date(entry.last.at)), entry.last.model)}</p>{/if}
  <div class="actions">
    {#if tried && entry.may.change}<button class="primary-action" type="button" disabled={busy} onclick={() => set({ trial: null })}>{t.descriptions.goOnWithAll}</button>{/if}
    {#if over}<a class="secondary-action" href="/settings/descriptions/{entry.id}">{t.descriptions.results}</a>{/if}
    {#if entry.may.change}
      {#if !finished && !tried}
        <button class="secondary-action" type="button" disabled={busy} onclick={() => set({ state: entry.state === 'paused' ? 'running' : 'paused' })}>
          {entry.state === 'paused' ? t.descriptions.goOn : t.descriptions.pause}
        </button>
        {#if !first}<button class="secondary-action" type="button" disabled={busy} onclick={() => set({ place: 'first' })}>{t.descriptions.first}</button>{/if}
      {/if}
      <button class="quiet-action" type="button" disabled={busy} onclick={() => (removing = true)}>{t.descriptions.remove}</button>
    {/if}
  </div>
  {#if problem}<p class="form-message error" role="alert">{t.descriptions.problem}</p>{/if}
</li>
{#if removing}
  <Dialog title={t.descriptions.removeTitle(entry.name)} onclose={() => (removing = false)}>
    <div class="ask">
      {#if !finished}<p>{t.descriptions.removeHelp}</p>{/if}
      <button class="primary-action" type="button" disabled={busy} onclick={() => end('keep')}>{t.descriptions.keep}</button>
      {#if entry.done}
        <button class="danger-action" type="button" disabled={busy} onclick={() => end('discard')}>{t.descriptions.discard}</button>
        <small>{t.descriptions.discardHelp}</small>
      {/if}
      <button class="quiet-action" type="button" onclick={() => (removing = false)}>{t.common.cancel}</button>
    </div>
  </Dialog>
{/if}

<style>
  li,
  .ask {
    display: grid;
    gap: 12px;
  }

  h2 {
    overflow-wrap: anywhere;
  }

  progress {
    width: 100%;
    height: 8px;
    overflow: hidden;
    border: 0;
    border-radius: 4px;
    appearance: none;
    background: var(--panel);
  }

  progress::-webkit-progress-bar {
    background: var(--panel);
  }

  progress::-webkit-progress-value {
    border-radius: 4px;
    background: var(--thistle);
  }

  progress::-moz-progress-bar {
    border-radius: 4px;
    background: var(--thistle);
  }

  .quiet,
  small {
    color: var(--quiet);
  }

  .actions {
    margin-top: 6px;
  }
</style>
