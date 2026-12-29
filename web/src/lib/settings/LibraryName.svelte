<script lang="ts">
  import { untrack } from 'svelte';
  import { APIError, type Membership } from '../auth';
  import { session } from '../session.svelte';
  import { t } from '../text';
  import { renameLibrary } from './accounts';

  let { membership }: { membership: Membership } = $props();

  const id = $props.id();
  // What somebody is writing stays when the session is read again.
  let name = $state(untrack(() => membership.library_name));
  let busy = $state(false);
  let message = $state('');
  let problem = $state('');

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    message = problem = '';
    try {
      await renameLibrary(membership.library_id, name.trim());
      await session.refresh();
      message = t.libraries.renamed;
    } catch (error) {
      problem = error instanceof APIError && error.code === 'identity_conflict' ? t.libraries.taken : t.libraries.renameProblem;
    } finally {
      busy = false;
    }
  }
</script>

<form class="settings-card settings-form" onsubmit={save}>
  <div class="field">
    <label for={id}>{t.libraries.name}</label>
    <input {id} bind:value={name} required maxlength="200" autocomplete="off" />
  </div>
  <div class="actions">
    <button class="primary-action" disabled={busy || !name.trim() || name.trim() === membership.library_name}>{busy ? t.common.saving : t.common.save}</button>
  </div>
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</form>
