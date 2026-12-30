<!-- Asks for photos and where to put them. -->
<script lang="ts">
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { destinations, type Destination, type Destinations } from './api';
  import { uploads } from './uploads.svelte';

  let { files, destination }: { files: File[]; destination?: Destination } = $props();

  let known = $state.raw<Destinations>();
  let problem = $state(false);
  const remembered = 'upload-to';
  const keyOf = ({ library, folder }: Destination) => folder ?? library;
  let to = $state('');

  $effect(() => {
    const under = new AbortController();
    destinations(under.signal).then((found) => {
      known = found;
      let last: string | null = null;
      try {
        last = localStorage.getItem(remembered);
      } catch {
        // Without storage nobody remembers.
      }
      to = keyOf(found.destinations.find((one) => keyOf(one) === last) ?? found.destinations[0] ?? { library: '' });
    }, () => (problem = !under.signal.aborted));
    return () => under.abort();
  });

  const choices = $derived(known?.destinations ?? []);
  const chosen = $derived(destination ?? choices.find((one) => keyOf(one) === to));
  const libraries = $derived(new Set(choices.map(({ library }) => library)).size);

  function nameOf({ library, name, kind = 'nextcloud' }: Destination) {
    const its = libraries > 1 ? session.current?.memberships.find(({ library_id }) => library_id === library)?.library_name : undefined;
    return t.uploads.destination(name && `${name}, ${t.folders.kinds[kind]}`, its);
  }

  function start(given: File[]) {
    if (!known || !chosen || !given.length) return;
    uploads.add(given, chosen, known.limits);
    if (!destination) {
      try {
        localStorage.setItem(remembered, to);
      } catch {
        // The next time, somebody has to choose again.
      }
    }
    uploads.asking = undefined;
  }
</script>

<Dialog title={files.length ? t.uploads.some(files.length) : t.uploads.title} onclose={() => (uploads.asking = undefined)}>
  {#if problem}
    <p class="form-message error" role="alert">{t.common.loadProblem}</p>
  {:else if known && !chosen}
    <p>{t.uploads.nowhere}</p>
  {:else if known && chosen}
    {#if destination || choices.length === 1}
      <p>{t.uploads.goesTo(nameOf(chosen))}</p>
    {:else}
      <div class="field">
        <label for="to">{t.uploads.where}</label>
        <select id="to" bind:value={to}>
          {#each choices as choice (keyOf(choice))}<option value={keyOf(choice)}>{nameOf(choice)}</option>{/each}
        </select>
        {#if choices.some(({ folder }) => folder)}<p class="hint">{t.uploads.whereHelp}</p>{/if}
      </div>
    {/if}
    {#if files.length}
      <button class="primary-action" type="button" onclick={() => start(files)}>{t.uploads.start}</button>
    {:else}
      <!-- Browsers choose from pictures only, unless they are told the endings of RAW files. -->
      <label class="primary-action">
        {t.uploads.choose}
        <input
          class="sr-only" type="file" multiple accept="image/*,.arw,.cr2,.cr3,.dng,.nef,.orf,.raf,.raw,.rw2"
          onchange={({ currentTarget }) => start([...(currentTarget.files ?? [])])}
        />
      </label>
      <p class="hint drop">{t.uploads.drop}</p>
    {/if}
  {/if}
</Dialog>

<style>
  p {
    margin-bottom: 16px;
  }

  .hint {
    margin: 10px 0 0;
    color: var(--quiet);
    font-size: 15px;
  }

  @media (hover: none) {
    .drop {
      display: none;
    }
  }

  .field {
    margin-bottom: 20px;
  }

  label.primary-action {
    cursor: pointer;
  }

  label.primary-action:focus-within {
    outline: 3px solid var(--thistle);
    outline-offset: 2px;
  }
</style>
