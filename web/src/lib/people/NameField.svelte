<!-- A field for a name. It offers the people who are there already, so that nobody gets two entries. -->
<script lang="ts">
  import { t } from '../text';
  import type { Person } from './api';
  import FacePicture from './FacePicture.svelte';

  let { text = $bindable(), people, onpick }: { text: string; people: Person[]; onpick: (person: Person) => void } = $props();

  const folded = (words: string) => words.normalize('NFD').replace(/\p{Mn}/gu, '').toLowerCase();
  const wanted = $derived(folded(text.trim()));
  /** Whoever has a name that begins like this comes first. Without any letters, these are the people with the most photos. */
  const fitting = $derived(people.filter(({ name }) => folded(name).includes(wanted))
    .toSorted((one, other) => Number(folded(other.name).startsWith(wanted)) - Number(folded(one.name).startsWith(wanted))).slice(0, 6));
</script>

<div class="field">
  <label for="person-name">{t.people.name}</label>
  <!-- svelte-ignore a11y_autofocus (the name is what this window is for) -->
  <input id="person-name" bind:value={text} maxlength="120" autocomplete="off" autocapitalize="words" enterkeyhint="done" autofocus />
</div>
{#if fitting.length}
  <div class="known">
    {#each fitting as person (person.id)}
      <button type="button" onclick={() => onpick(person)}><span><FacePicture face={person.cover} /></span>{person.name}</button>
    {/each}
  </div>
{/if}

<style>
  .known {
    display: flex;
    flex-wrap: wrap;
    margin-top: 10px;
    gap: 8px;
  }

  button {
    display: inline-flex;
    align-items: center;
    min-height: 44px;
    padding: 3px 14px 3px 4px;
    gap: 8px;
    border-radius: 22px;
    background: var(--panel);
    overflow-wrap: anywhere;
    text-align: start;
  }

  button:hover {
    background: var(--press);
  }

  span {
    flex: none;
    width: 36px;
    height: 36px;
    overflow: hidden;
    border-radius: 50%;
  }

  /* One row, so that the button for saving stays on the screen above the keyboard. */
  @media (max-width: 700px) {
    .known {
      flex-wrap: nowrap;
      margin-inline: -20px;
      padding-inline: 20px;
      overflow-x: auto;
    }

    button {
      flex: none;
    }
  }
</style>
