<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { settingsProblem, settingsRequest } from './settings-api';

  type Limits = { largest_file_bytes: number; temporary_space_bytes: number; rescan_minutes: number };

  let { auth }: { auth: AuthenticatedSession } = $props();

  const MB = 1024 ** 2;
  const GB = 1024 ** 3;

  let limits = $state<Limits>({ largest_file_bytes: 2 * GB, temporary_space_bytes: 4 * GB, rescan_minutes: 15 });
  let loaded = $state(false);
  let saving = $state(false);
  let saved = $state(false);
  let problem = $state('');

  // A value that somebody saved in another way stays on the list.
  const withSaved = (choices: number[], current: number) => [...choices.filter((choice) => choice !== current), current].sort((a, b) => a - b);
  const files = $derived(withSaved([100 * MB, 500 * MB, 2 * GB, 10 * GB], limits.largest_file_bytes));
  const spaces = $derived(
    withSaved([4, 10, 20, 50, 100].map((size) => size * GB), limits.temporary_space_bytes).filter((size) => size >= limits.largest_file_bytes)
  );
  const intervals = $derived(withSaved([5, 15, 60, 360, 1440], limits.rescan_minutes));

  onMount(async () => {
    try {
      limits = await settingsRequest<Limits>('importing');
      loaded = true;
    } catch {
      problem = 'The import settings could not be loaded. Reload the page to try again.';
    }
  });

  function size(bytes: number) {
    return bytes >= GB ? `${Number((bytes / GB).toFixed(1))} GB` : `${Math.round(bytes / MB)} MB`;
  }

  function interval(minutes: number) {
    if (minutes === 1440) return 'once a day';
    if (minutes === 60) return 'every hour';
    return minutes % 60 === 0 ? `every ${minutes / 60} hours` : `every ${minutes} minutes`;
  }

  function keepRoom() {
    if (limits.temporary_space_bytes < limits.largest_file_bytes) limits.temporary_space_bytes = limits.largest_file_bytes;
  }

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (saving) return;
    saving = true;
    saved = false;
    problem = '';
    try {
      limits = await settingsRequest<Limits>('importing', { method: 'PUT', csrfToken: auth.csrf_token, body: limits });
      saved = true;
    } catch (error) {
      problem = settingsProblem(error, { invalid_import_limits: 'These limits do not fit together.' }, 'The limits could not be saved. Try again.');
    } finally {
      saving = false;
    }
  }
</script>

<section class="settings-view" aria-labelledby="import-settings-title">
  <header class="settings-heading"><h1 id="import-settings-title">Importing</h1></header>

  <form class="settings-card settings-form" onsubmit={save} onchange={() => (saved = false)}>
    <fieldset disabled={!loaded || saving}>
      <legend>How should new photos come in?</legend>

      <div class="field">
        <label for="rescan">Look for new photos</label>
        <select id="rescan" bind:value={limits.rescan_minutes} aria-describedby="rescan-help">
          {#each intervals as minutes (minutes)}<option value={minutes}>{interval(minutes)}</option>{/each}
        </select>
        <small id="rescan-help">In the folders of Nextcloud and of this server. Uploads in the browser appear at once.</small>
      </div>

      <div class="field">
        <label for="largest-file">Largest file</label>
        <select id="largest-file" bind:value={limits.largest_file_bytes} onchange={keepRoom} aria-describedby="largest-file-help">
          {#each files as bytes (bytes)}<option value={bytes}>{size(bytes)}</option>{/each}
        </select>
        <small id="largest-file-help">The gallery leaves larger files out. When you raise this, the next look finds them.</small>
      </div>

      <div class="field">
        <label for="temporary-space">Space for files on their way</label>
        <select id="temporary-space" bind:value={limits.temporary_space_bytes} aria-describedby="temporary-space-help">
          {#each spaces as bytes (bytes)}<option value={bytes}>{size(bytes)}</option>{/each}
        </select>
        <small id="temporary-space-help">
          Photos from Nextcloud are copied to this server for a moment while previews are made. More space helps when many large files arrive together.
        </small>
      </div>

      <div class="actions"><button class="primary-action" type="submit">{saving ? 'Saving…' : 'Save'}</button></div>
    </fieldset>

    {#if saved}<p class="form-message success" role="status">Saved.</p>{/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </form>
</section>
