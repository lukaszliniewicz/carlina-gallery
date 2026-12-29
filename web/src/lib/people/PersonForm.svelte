<!-- The name of somebody, and whether they are on the page with all people. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { change, everybody, join, type Person } from './api';
  import { alike, make } from './doing';
  import NameField from './NameField.svelte';

  let { person, onchange, onjoin, onclose }: {
    person: Person;
    onchange: () => unknown;
    /** All photos are now with another one. */
    onjoin: (other: Person) => void;
    onclose: () => void;
  } = $props();

  let text = $state(untrack(() => person.name));
  let hidden = $state(untrack(() => person.hidden));
  let others = $state.raw<Person[]>([]);
  let busy = $state(false);
  const name = $derived(text.trim());
  /** The same name means the same person, so the two become one. */
  const same = $derived(others.find((other) => alike(other.name, name)));

  $effect(() => {
    const under = new AbortController();
    everybody(under.signal).then(({ people }) => (others = people.filter(({ id, library }) => id !== person.id && library === person.library)), () => {});
    return () => under.abort();
  });

  async function save(event: SubmitEvent) {
    event.preventDefault();
    busy = true;
    const other = same;
    const what = { ...(name !== person.name && { name }), ...(hidden !== person.hidden && { hidden }) };
    if (other) {
      if (await make(() => join(person.id, other.id), t.people.joined(other.name))) onjoin(other);
    } else if (!Object.keys(what).length || (await make(() => change(person.id, what), t.common.saved, onchange))) onclose();
    busy = false;
  }
</script>

<Dialog title={person.name ? t.people.edit : t.people.who} {onclose}>
  <form onsubmit={save}>
    <NameField bind:text people={name === person.name ? [] : others} onpick={(other) => (text = other.name)} />
    {#if same}<p>{t.people.sameName(same.name)}</p>
    {:else}<label class="choice"><input type="checkbox" bind:checked={hidden} /><span>{t.people.hideLong}</span></label>{/if}
    <div class="actions">
      <button class="primary-action" disabled={busy || (!name && !!person.name)}>{same ? t.people.join : t.common.save}</button>
      <button class="secondary-action" type="button" onclick={onclose}>{t.common.cancel}</button>
    </div>
  </form>
</Dialog>

<style>
  p,
  .choice {
    margin-top: 16px;
  }

  .actions {
    margin-top: 22px;
  }
</style>
