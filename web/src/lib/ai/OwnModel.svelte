<!-- The model for search by meaning that the gallery runs itself: getting it, how far that is, and removing it. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { roughly } from '../arrivals/duration';
  import type { AuthenticatedSession } from '../auth';
  import { LiveSetting } from '../live-setting.svelte';
  import { t } from '../text';

  type Status = {
    state: 'absent' | 'fetching' | 'ready';
    /** The size of its files, and how much of them is here */
    bytes: number;
    fetched_bytes: number;
    /** Empty, or a key of the texts about problems */
    problem: string;
    photos: number;
    /** How long it takes for all of these photos */
    seconds: number;
  };

  let { auth, searches, other, onchanged }: {
    auth: AuthenticatedSession;
    /** Whether it answers the searches now */
    searches: boolean;
    /** The name of another model that does */
    other?: string;
    /** Hears that the model has come or gone. */
    onchanged: () => void;
  } = $props();

  const id = $props.id();
  const words = t.ai.own;
  const setting = new LiveSetting<Status>('ai/search/own', words.loadProblem, ({ state }) => {
    if (known && known !== state) onchanged();
    known = state;
  });
  const status = $derived(setting.status);
  const libraries = $derived(auth.memberships.filter(({ role }) => role === 'owner' || role === 'manager'));
  /** The program runs here if the files are on their way, so then something is wrong with their folder. */
  const reason = $derived(status?.state === 'fetching' && status.problem === 'not_possible' ? 'not_saved' : status?.problem);
  const problem = $derived(reason ? (words.problems[reason] ?? words.startProblem) : '');

  let known: Status['state'] | undefined;
  let without = $state.raw<string[]>([]);
  let sure = $state(false);

  const megabytes = (bytes: number) => Math.round(bytes / 1000 ** 2);

  onMount(() => setting.follow(3));

  /** Search is switched on in these libraries. The others stay as they are. */
  const start = (library_ids: string[]) =>
    setting.change(auth.csrf_token, 'POST', '', words.startProblem, { body: { library_ids }, texts: { invalid_library: words.libraryProblem } });
  const startChosen = () => start(libraries.map(({ library_id }) => library_id).filter((library) => !without.includes(library)));
  /** What somebody has chosen at the start is saved. */
  const tryAgain = () => start([]);

  async function remove() {
    await setting.change(auth.csrf_token, 'DELETE', '', words.removeProblem);
    sure = false;
  }
</script>

<article class="settings-card settings-form" aria-labelledby="{id}-title">
  <h2 id="{id}-title">{words.title}</h2>

  {#if status?.state === 'fetching'}
    <div class="progress" role="status">
      <p>{problem || words.onTheWay(megabytes(status.fetched_bytes), megabytes(status.bytes))}</p>
      {#if !problem}<p>{words.goesOn}</p>{/if}
      <progress value={status.fetched_bytes} max={status.bytes} aria-label={words.progress}></progress>
    </div>
    <div class="actions">
      {#if problem}<button class="primary-action" type="button" disabled={setting.busy} onclick={tryAgain}>{t.common.tryAgain}</button>{/if}
      <button class="secondary-action" type="button" disabled={setting.busy} onclick={remove}>{words.stop}</button>
    </div>
  {:else if status?.state === 'ready'}
    <p>{words.ready}</p>
    {#if sure}
      <div class="question" role="group" aria-label={words.removeQuestion}>
        <p><strong>{words.removeQuestion}</strong> {searches ? t.ai.removeSearchHelp : ''} {words.removeHelp}</p>
        <div class="actions">
          <button class="danger-action" type="button" disabled={setting.busy} onclick={remove}>{t.ai.remove}</button>
          <button class="secondary-action" type="button" disabled={setting.busy} onclick={() => (sure = false)}>{t.common.cancel}</button>
        </div>
      </div>
    {:else}
      <div class="actions"><button class="secondary-action" type="button" onclick={() => (sure = true)}>{t.ai.remove}</button></div>
    {/if}
  {:else}
    <p>{words.help}</p>
    <fieldset disabled={!status || setting.busy}>
      {#if libraries.length > 1}
        <div class="libraries" role="group" aria-labelledby="{id}-libraries">
          <p id="{id}-libraries"><strong>{words.which}</strong></p>
          {#each libraries as { library_id, library_name } (library_id)}
            <label class="choice">
              <input
                type="checkbox" checked={!without.includes(library_id)}
                onchange={({ currentTarget }) => (without = currentTarget.checked ? without.filter((one) => one !== library_id) : [...without, library_id])}
              />
              <span>{library_name}</span>
            </label>
          {/each}
        </div>
      {/if}
      {#if status}
        <p>
          {words.size(megabytes(status.bytes))}
          {#if status.photos}{words.time(status.photos, roughly(status.seconds / 60))}{/if}
          {#if other}{words.other(other)}{/if}
        </p>
      {/if}
      {#if !libraries.length}<p>{words.noLibrary}</p>{/if}
      {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
      <div class="actions"><button class="primary-action" type="button" onclick={startChosen}>{setting.busy ? words.starting : words.start}</button></div>
    </fieldset>
  {/if}
  {#if setting.problem}<p class="form-message error" role="alert">{setting.problem}</p>{/if}
</article>

<style>
  .libraries {
    display: grid;
    gap: 10px;
  }

  progress {
    width: 100%;
    height: 6px;
    margin-block: 8px 4px;
    accent-color: var(--thistle);
  }
</style>
