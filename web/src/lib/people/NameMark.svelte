<!-- Asks who it is that somebody has marked in a photo. -->
<script lang="ts">
  import type { Photo } from '../photos/api';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { everybody, mark, type Area, type Person } from './api';
  import CutOut from './CutOut.svelte';
  import { alike, make } from './doing';
  import NameField from './NameField.svelte';

  let { photo, area, onclose }: { photo: Photo; area: Area; onclose: (done?: boolean) => void } = $props();

  let known = $state.raw<Person[]>([]);
  const people = $derived(known.filter(({ library }) => library === photo.library));
  let text = $state('');
  let busy = $state(false);
  const name = $derived(text.trim());

  /** They have gone on meanwhile, maybe to another face. */
  let gone = false;
  $effect(() => () => { gone = true; });
  $effect(() => void everybody().then(({ people }) => (known = people), () => {}));

  async function save(who: { name: string; id?: string }) {
    if (busy) return;
    busy = true;
    const done = await make(() => mark(photo.id, area, who.id ? { person: who.id } : { name: who.name }), t.people.marked(who.name));
    busy = false;
    if (done && !gone) onclose(true);
  }
</script>

<Dialog title={t.people.who} onclose={() => onclose()}>
  <div class="face"><CutOut {photo} {area} /></div>
  <form onsubmit={(event) => { event.preventDefault(); if (name) void save(people.find((person) => alike(person.name, name)) ?? { name }); }}>
    <NameField bind:text {people} onpick={save} />
    <div class="actions"><button class="primary-action" disabled={busy || !name}>{t.common.save}</button></div>
  </form>
</Dialog>

<style>
  .face {
    width: 120px;
    height: 120px;
    margin-bottom: 18px;
    overflow: hidden;
    border-radius: 8px;
  }

  .actions {
    margin-top: 20px;
  }
</style>
