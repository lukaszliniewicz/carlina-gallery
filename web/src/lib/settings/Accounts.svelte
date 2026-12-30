<script lang="ts">
  import { onMount } from 'svelte';
  import { listLibraryDirectory, listUsers, type AuthenticatedSession, type LibraryDirectory, type User } from '../auth';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Account from './Account.svelte';
  import AddAccount from './AddAccount.svelte';
  import Libraries from './Libraries.svelte';

  let { auth }: { auth: AuthenticatedSession } = $props();

  let people = $state.raw<User[]>();
  let libraries = $state.raw<LibraryDirectory[]>([]);
  let adding = $state(false);
  let message = $state('');
  let problem = $state('');
  let turns = 0;
  /** Whether the newest answer is there. */
  let latest = Promise.resolve(true);

  onMount(() => void load());

  /** Says whether the page has what is true now. If somebody asks again meanwhile, the later answer decides. */
  function load() {
    return (latest = read(++turns));
  }

  async function read(turn: number): Promise<boolean> {
    try {
      const [{ users }, directory] = await Promise.all([listUsers(), listLibraryDirectory()]);
      if (turn !== turns) return latest;
      libraries = directory.libraries;
      // Accounts that are switched off come last.
      people = users.toSorted((a, b) => Number(a.state !== 'active') - Number(b.state !== 'active') || a.display_name.localeCompare(b.display_name));
      problem = '';
      return true;
    } catch {
      if (turn !== turns) return latest;
      problem = t.common.loadProblem;
      return false;
    }
  }

  /** The change can be about the person who makes it. */
  async function changed() {
    const [seen] = await Promise.all([load(), session.refresh()]);
    return seen;
  }

  async function added(text: string) {
    adding = false;
    message = text;
    await load();
  }
</script>

<div class="settings-view">
  {#if adding}
    <AddAccount {auth} {libraries} onadded={added} oncancel={() => (adding = false)} />
  {:else}
    <div class="actions">
      <button class="primary-action" type="button" disabled={!people} onclick={() => { adding = true; message = ''; }}>{t.accounts.add}</button>
    </div>
  {/if}
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  {#if people}
    <ul>
      {#each people as person (person.id)}<Account {auth} {person} {libraries} onchanged={changed} />{/each}
    </ul>
    <Libraries {people} {libraries} onchanged={changed} />
  {:else if !problem}
    <p role="status">{t.common.loading}</p>
  {/if}
</div>

<style>
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  ul > :global(li) {
    padding: 26px 0;
    border-top: 1px solid var(--line);
  }
</style>
