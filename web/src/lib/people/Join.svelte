<!-- Asks what several people are called who are the same one: any name if none of them has one, or else which of the names stays. -->
<script lang="ts">
  import { onDestroy, untrack } from 'svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { everybody, unite, type Person } from './api';
  import { alike, make } from './doing';
  import FacePicture from './FacePicture.svelte';
  import NameField from './NameField.svelte';

  let { people, onclose }: { people: Person[]; onclose: (done: boolean) => void } = $props();

  const ids = $derived(people.map(({ id }) => id));
  const named = $derived(people.filter(({ name }) => name));
  let stays = $state(untrack(() => people.find(({ name }) => name)?.id));
  let text = $state('');
  let known = $state.raw<Person[]>([]);
  let busy = $state(false);
  let done = false;
  let open = true;

  $effect(() => {
    const under = new AbortController();
    everybody(under.signal).then(({ people: all }) => (known = all.filter(({ library }) => library === people[0].library)), () => {});
    return () => under.abort();
  });
  onDestroy(() => (open = false));

  async function run(name: string, ...what: Parameters<typeof unite>) {
    if (busy) return;
    busy = true;
    done = await make(() => unite(...what), t.people.joined(name || t.people.unnamed));
    busy = false;
    if (done && open) onclose(true);
  }

  const isKnown = (person: Person) => run(person.name, [...ids, person.id], { stays: person.id });

  function save(event: SubmitEvent) {
    event.preventDefault();
    const name = text.trim();
    const chosen = named.find(({ id }) => id === stays);
    const same = known.find((person) => alike(person.name, name));
    if (chosen) void run(chosen.name, ids, { stays: chosen.id });
    else if (same) void isKnown(same);
    else if (name) void run(name, ids, { name });
  }
</script>

<Dialog title={named.length ? t.people.whichName : t.people.who} onclose={() => onclose(done)}>
  <div class="faces">{#each people.slice(0, 8) as { id, cover } (id)}<span><FacePicture face={cover} /></span>{/each}</div>
  <form onsubmit={save}>
    {#if named.length}
      <div class="names" role="radiogroup" aria-label={t.people.whichName}>
        {#each named as { id, name } (id)}
          <label class="choice"><input type="radio" name="stays" value={id} bind:group={stays} /><span>{name}</span></label>
        {/each}
      </div>
    {:else}
      <NameField bind:text people={known} onpick={isKnown} />
    {/if}
    <div class="actions">
      <button class="primary-action" disabled={busy || (!named.length && !text.trim())}>{named.length ? t.people.join : t.common.save}</button>
      {#if !named.length}<button class="secondary-action" type="button" disabled={busy} onclick={() => run('', ids)}>{t.people.nameLater}</button>{/if}
    </div>
  </form>
</Dialog>

<style>
  .faces {
    display: grid;
    grid-template-columns: repeat(8, minmax(0, 1fr));
    gap: 6px;
  }

  .faces span {
    aspect-ratio: 1;
    overflow: hidden;
    border-radius: 6px;
  }

  form {
    margin-top: 18px;
  }

  .names {
    display: grid;
    gap: 12px;
  }

  .names span {
    overflow-wrap: anywhere;
  }

  .actions {
    margin-top: 20px;
  }
</style>
