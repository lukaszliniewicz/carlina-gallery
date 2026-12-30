<!-- The libraries of this gallery with the people in them, and a way to add one. -->
<script lang="ts">
  import { APIError, type LibraryDirectory, type User } from '../auth';
  import { t } from '../text';
  import { createLibrary } from './accounts';

  let { people, libraries, onchanged }: { people: User[]; libraries: LibraryDirectory[]; onchanged: () => Promise<unknown> } = $props();

  const id = $props.id();
  const owners = $derived(people.filter(({ state }) => state === 'active'));
  let adding = $state(false);
  let name = $state('');
  let owner = $state('');
  let busy = $state(false);
  let message = $state('');
  let problem = $state('');

  function start() {
    // Most likely it is for somebody who has none yet.
    owner = (owners.find((person) => !libraries.some(({ members }) => members.some(({ user_id, role }) => user_id === person.id && role === 'owner'))) ?? owners[0]).id;
    name = message = '';
    adding = true;
  }

  async function add(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    problem = '';
    const called = name.trim();
    try {
      await createLibrary(called, owner);
      adding = false;
      message = t.libraries.added(called);
      await onchanged();
    } catch (error) {
      problem = error instanceof APIError && error.code === 'identity_conflict' ? t.libraries.taken : t.libraries.addProblem;
    } finally {
      busy = false;
    }
  }
</script>

<section class="settings-card" aria-labelledby="{id}-title">
  <h2 id="{id}-title">{t.libraries.title}</h2>
  <p class="settings-note">{t.libraries.help}</p>
  <dl class="facts">
    {#each libraries as { library_id, name, members } (library_id)}
      <div><dt>{name}</dt><dd>{members.map(({ display_name }) => display_name).join(', ')}</dd></div>
    {/each}
  </dl>
  {#if adding}
    <form class="settings-form" onsubmit={add}>
      <div class="field">
        <label for="{id}-name">{t.libraries.name}</label>
        <!-- svelte-ignore a11y_autofocus (somebody has just asked for this field) -->
        <input id="{id}-name" bind:value={name} required maxlength="200" autocomplete="off" autofocus />
      </div>
      <div class="field">
        <label for="{id}-owner">{t.libraries.owner}</label>
        <select id="{id}-owner" bind:value={owner} aria-describedby="{id}-help">
          {#each owners as person (person.id)}<option value={person.id}>{person.display_name}</option>{/each}
        </select>
        <small id="{id}-help">{t.libraries.ownHelp}</small>
      </div>
      <div class="actions">
        <button class="primary-action" disabled={busy || !name.trim()}>{t.libraries.add}</button>
        <button class="quiet-action" type="button" disabled={busy} onclick={() => { adding = false; problem = ''; }}>{t.common.cancel}</button>
      </div>
    </form>
  {:else}
    <div class="actions"><button class="secondary-action" type="button" onclick={start}>{t.libraries.add}</button></div>
  {/if}
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</section>
