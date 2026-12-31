<!-- The person is signed in but has no library: an administrator creates the first one, anybody else has to ask. -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { APIError, canCreateInitialLibrary, createInitialLibrary, getSession } from '../auth';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import Welcome from './Welcome.svelte';

  const mayCreate = $derived(session.current ? canCreateInitialLibrary(session.current) : false);

  let name = $state(t.welcome.libraryNameSuggestion);
  let busy = $state(false);
  let problem = $state('');

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (busy || !session.current) return;
    busy = true;
    problem = '';
    try {
      await createInitialLibrary(name.trim(), session.current.csrf_token);
      const updated = await getSession();
      if (!updated.authenticated) return;
      session.signedIn(updated);
      await goto('/setup');
    } catch (error) {
      problem = error instanceof APIError && error.status === 409 ? t.welcome.libraryTaken : t.welcome.libraryProblem;
    } finally {
      busy = false;
    }
  }

  async function leave() {
    problem = '';
    await session.signOut().catch(() => (problem = t.account.signOutProblem));
  }
</script>

<Welcome title={mayCreate ? t.welcome.firstLibrary : t.welcome.noLibrary}>
  <p>{mayCreate ? t.welcome.firstLibraryHelp : t.welcome.noLibraryHelp}</p>
  <form onsubmit={submit}>
    {#if mayCreate}
      <div class="field">
        <label for="library-name">{t.welcome.libraryName}</label>
        <input id="library-name" name="library-name" bind:value={name} required maxlength="200" pattern=".*\S.*" autocomplete="off" />
      </div>
    {/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <div class="actions">
      {#if mayCreate}<button class="primary-action" type="submit" disabled={busy}>{busy ? t.welcome.creatingLibrary : t.welcome.createLibrary}</button>{/if}
      {#if problem && session.current?.user.system_role === 'admin'}<a class="secondary-action" href="/settings">{t.settings.title}</a>{/if}
      <button class="quiet-action" type="button" onclick={leave}>{t.account.signOut}</button>
    </div>
  </form>
</Welcome>

<style>
  form {
    display: grid;
    gap: 18px;
  }
</style>
