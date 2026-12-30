<!-- Those who may be the same person as somebody, to tick. -->
<script lang="ts">
  import { onDestroy } from 'svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { mayBe, unite, type Alike, type Person } from './api';
  import { make } from './doing';
  import FacePicture from './FacePicture.svelte';
  import Tick from './Tick.svelte';

  let { person, onclose }: {
    person: Person;
    /** With whoever stays, if some of them are the same person */
    onclose: (stays?: Person) => void;
  } = $props();

  let found = $state.raw<Alike[]>();
  let failed = $state(false);
  let ids = $state.raw<string[]>([]);
  let busy = $state(false);
  let open = true;

  /** Whoever is not in the list any more, after it has been loaded again, is not chosen either. */
  const picked = $derived(found?.filter(({ id }) => ids.includes(id)) ?? []);

  $effect(() => {
    const under = new AbortController();
    mayBe(person.id, under.signal).then(({ people }) => (found = people), () => {
      if (!under.signal.aborted) failed = true;
    });
    return () => under.abort();
  });
  onDestroy(() => (open = false));

  /** Nobody is two people with different names. */
  function pick(one: Alike) {
    if (picked.includes(one)) ids = ids.filter((id) => id !== one.id);
    else ids = [...picked.filter(({ name }) => !name || !one.name), one].map(({ id }) => id);
  }

  const years = ({ first = '', last = '' }: Alike) => [...new Set([first.slice(0, 4), last.slice(0, 4)])].filter(Boolean).join('–');

  async function save() {
    const stays = picked.find(({ name }) => name) ?? person;
    busy = true;
    const done = await make(() => unite([person.id, ...picked.map(({ id }) => id)], { stays: stays.id }), t.people.joined(stays.name || t.people.unnamed));
    busy = false;
    if (done && open) onclose(stays); // Whoever has closed it is somewhere else by now.
  }
</script>

<Dialog title={person.name ? t.people.alsoThis(person.name) : t.people.same} onclose={() => onclose()}>
  {#if failed}<p role="alert">{t.common.loadProblem}</p>
  {:else if found && !found.length}<p>{t.people.nobodyAlike}</p>
  {:else if found}
    <p>{t.people.tickThem}</p>
    <ul>
      {#each found as one (one.id)}
        {@const about = [t.photos.count(one.photos), years(one), one.places?.[0]].filter(Boolean).join(', ')}
        {@const faces = one.sample.slice(0, 4)}
        <li style:--faces={faces.length || 1}>
          <button type="button" aria-pressed={picked.includes(one)} aria-label={[one.name || t.people.unnamed, about].join(', ')} onclick={() => pick(one)}>
            <span class="tick"><Tick on={picked.includes(one)} /></span>
            <span class="faces">{#each faces as face (face.id)}<span><FacePicture {face} /></span>{/each}</span>
            <span class="about">{#if one.name}<b>{one.name}</b>{/if}{about}</span>
          </button>
        </li>
      {/each}
    </ul>
    <div class="actions">
      <button class="primary-action" type="button" disabled={busy || !picked.length} onclick={save}>{t.people.join}</button>
      <button class="secondary-action" type="button" onclick={() => onclose()}>{t.common.cancel}</button>
    </div>
  {/if}
</Dialog>

<style>
  p {
    color: var(--quiet);
  }

  /* Whoever has more faces is wider. Many have only one, and four of these are beside each other. */
  ul {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    margin: 14px -6px 0;
    padding: 0;
    gap: 6px 0;
    list-style: none;
  }

  li {
    grid-column: span var(--faces);
  }

  li button {
    position: relative;
    display: grid;
    align-content: start;
    width: 100%;
    height: 100%;
    padding: 6px;
    gap: 5px;
    border-radius: 10px;
    text-align: start;
  }

  li button:hover {
    background: var(--panel);
  }

  li button[aria-pressed='true'] {
    background: var(--press);
  }

  .tick {
    position: absolute;
    top: 0;
    left: 0;
  }

  .faces {
    display: grid;
    grid-template-columns: repeat(var(--faces), minmax(0, 1fr));
    gap: 4px;
  }

  .faces > span {
    aspect-ratio: 1;
    overflow: hidden;
    border-radius: 6px;
  }

  .about {
    color: var(--quiet);
    font-size: 14px;
    line-height: 1.3;
    overflow-wrap: anywhere;
  }

  b {
    display: block;
    color: var(--ink);
  }

  /* The answer stays in sight while somebody looks through the list. */
  .actions {
    position: sticky;
    bottom: 0;
    margin: 12px -20px -20px;
    padding: 12px 20px 20px;
    background: var(--ground);
  }
</style>
