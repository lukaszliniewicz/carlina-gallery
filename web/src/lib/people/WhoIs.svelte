<!-- Asks who somebody in a photo is. -->
<script lang="ts">
  import type { Snippet } from 'svelte';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { everybody, type Done, type Person, type Who } from './api';
  import { alike, make } from './doing';
  import NameField from './NameField.svelte';

  let { title = t.people.who, library, except, save, said, picture, help, otherwise, onsaved, onclose }: {
    title?: string;
    library?: string;
    /** Whoever it is not */
    except?: string;
    save: (who: Who) => Promise<Done>;
    /** What came of it, with the name */
    said: (name: string) => string;
    picture?: Snippet;
    help?: string;
    /** Another answer than a name */
    otherwise?: { label: string; run: () => Promise<Done>; said: string };
    /** Also after somebody has closed the window */
    onsaved?: () => void;
    onclose: (done: boolean) => void;
  } = $props();

  let known = $state.raw<Person[]>([]);
  const people = $derived(known.filter((person) => person.library === library && person.id !== except));
  let text = $state('');
  let busy = $state(false);
  const name = $derived(text.trim());

  /** They have gone on meanwhile, maybe to another face. */
  let gone = false;
  $effect(() => () => { gone = true; });
  $effect(() => void everybody().then(({ people }) => (known = people), () => {}));

  async function run(...what: Parameters<typeof make>) {
    if (busy) return;
    busy = true;
    const done = await make(...what);
    busy = false;
    if (done) onsaved?.();
    if (done && !gone) onclose(true);
  }

  const isKnown = (person: Person) => run(() => save({ person: person.id }), said(person.name));

  function enter(event: SubmitEvent) {
    event.preventDefault();
    if (!name) return;
    const same = people.find((person) => alike(person.name, name));
    if (same) void isKnown(same);
    else void run(() => save({ name }), said(name));
  }
</script>

<Dialog {title} onclose={() => onclose(false)}>
  {#if picture}<div class="face">{@render picture()}</div>{/if}
  {#if help}<p>{help}</p>{/if}
  <form onsubmit={enter}>
    <NameField bind:text {people} onpick={isKnown} />
    <div class="actions">
      <button class="primary-action" disabled={busy || !name}>{t.common.save}</button>
      {#if otherwise}
        <button class="secondary-action" type="button" disabled={busy} onclick={() => run(otherwise.run, otherwise.said)}>{otherwise.label}</button>
      {/if}
    </div>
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

  p {
    margin-bottom: 18px;
    color: var(--quiet);
  }

  .actions {
    margin-top: 20px;
  }
</style>
