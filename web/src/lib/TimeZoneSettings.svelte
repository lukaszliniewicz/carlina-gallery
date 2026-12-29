<script lang="ts">
  import { onMount } from 'svelte';
  import type { Membership } from './auth';
  import { t } from './text';
  import { getTimeZone, setTimeZone, type LibraryTimeZone } from './time-zone';

  let { membership, csrfToken }: { membership: Membership; csrfToken: string } = $props();

  let saved = $state<LibraryTimeZone | null>(null);
  let chosen = $state('');
  let saving = $state(false);
  let message = $state('');
  let errorMessage = $state('');

  onMount(async () => {
    try {
      saved = await getTimeZone(membership.library_id);
      chosen = saved.time_zone;
    } catch {
      errorMessage = t.timeZone.loadProblem;
    }
  });

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (!saved || saving) return;
    saving = true;
    message = errorMessage = '';
    try {
      await setTimeZone(membership.library_id, chosen, csrfToken);
      saved.time_zone = chosen;
      message = t.timeZone.saved;
    } catch {
      errorMessage = t.timeZone.problem;
    } finally {
      saving = false;
    }
  }
</script>

<article class="settings-card" aria-labelledby={`time-zone-${membership.library_id}`}>
  <h2 id={`time-zone-${membership.library_id}`}>{t.timeZone.title(membership.library_name)}</h2>
  <p class="settings-note">{t.timeZone.help}</p>
  {#if saved}
    <form class="settings-form" onsubmit={save}>
      <div class="field">
        <label for={`zone-${membership.library_id}`}>{t.timeZone.label}</label>
        <select id={`zone-${membership.library_id}`} bind:value={chosen} disabled={saving}>
          {#each saved.choices as zone (zone)}<option value={zone}>{zone}</option>{/each}
        </select>
      </div>
      <div class="actions">
        <button class="primary-action" type="submit" disabled={saving || chosen === saved.time_zone}>{saving ? t.common.saving : t.common.save}</button>
      </div>
    </form>
  {/if}
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if errorMessage}<p class="form-message error" role="alert">{errorMessage}</p>{/if}
</article>
