<!-- Gives names to groups of faces, one after the other. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { change, everybody, join, type Group, type Person } from './api';
  import { alike, make } from './doing';
  import FacePicture from './FacePicture.svelte';
  import NameField from './NameField.svelte';

  let { groups, onchange, onclose }: { groups: Group[]; onchange: () => unknown; onclose: () => void } = $props();

  // The page below changes with every name. The order here stays.
  const all = untrack(() => groups);
  let at = $state(0);
  const group = $derived(all[at]);
  let known = $state.raw<Person[]>([]);
  const people = $derived(known.filter(({ library }) => library === group.library));
  let text = $state('');
  /** Faces of somebody else */
  let out = $state.raw<string[]>([]);
  let busy = $state(false);

  const seen = $derived({ are: group.sample.map(({ id }) => id).filter((id) => !out.includes(id)), are_not: out });

  const name = $derived(text.trim());

  const learn = () => everybody().then(({ people }) => (known = people), () => {});
  $effect(() => void learn());

  function next() {
    if (at + 1 === all.length) return onclose();
    at++;
    text = '';
    out = [];
  }

  async function run(...[work, said]: Parameters<typeof make>) {
    if (busy) return;
    busy = true;
    const done = await make(work, said, () => Promise.all([learn(), onchange()]));
    busy = false;
    if (done) next();
  }

  const isKnown = (person: Person) => run(() => join(group.id, person.id, seen), t.people.joined(person.name));

  function save(event: SubmitEvent) {
    event.preventDefault();
    if (!name) return;
    const same = people.find((person) => alike(person.name, name));
    if (same) void isKnown(same);
    else void run(() => change(group.id, { name, ...seen }), t.people.named(name));
  }
</script>

<Dialog title={t.people.who} {onclose}>
  <div class="faces">
    {#each group.sample as face, index (face.id)}
      {@const gone = out.includes(face.id)}
      <button
        class={{ gone }} type="button" aria-label={t.people.face(index + 1)} aria-pressed={!gone} disabled={!gone && out.length + 1 === group.sample.length}
        onclick={() => (out = gone ? out.filter((id) => id !== face.id) : [...out, face.id])}
      ><FacePicture {face} /></button>
    {/each}
  </div>
  {#if group.sample.length > 1}<p>{t.people.takeOut}</p>{/if}
  {#key at}
    <form onsubmit={save}>
      <NameField bind:text {people} onpick={isKnown} />
      <div class="actions">
        <button class="primary-action" disabled={busy || !name}>{t.common.save}</button>
        <button class="secondary-action" type="button" disabled={busy} onclick={() => run(() => change(group.id, { hidden: true }), t.people.hid)}>{t.people.hide}</button>
        {#if all.length > at + 1}<button class="quiet-action" type="button" disabled={busy} onclick={next}>{t.people.skip}</button>{/if}
      </div>
    </form>
  {/key}
</Dialog>

<style>
  .faces {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    gap: 6px;
  }

  .faces button {
    position: relative;
    aspect-ratio: 1;
    overflow: hidden;
    border-radius: 8px;
  }

  .faces .gone :global(*) {
    opacity: 0.35;
    filter: grayscale(1);
  }

  .gone::after {
    position: absolute;
    inset: 0;
    background: linear-gradient(to top right, #0000 calc(50% - 1.5px), var(--ink) calc(50% - 1.5px), var(--ink) calc(50% + 1.5px), #0000 calc(50% + 1.5px));
    content: '';
  }

  p {
    margin-top: 8px;
    color: var(--quiet);
    font-size: 15px;
  }

  form {
    margin-top: 18px;
  }

  .actions {
    margin-top: 20px;
  }
</style>
