<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { settingsProblem, settingsRequest } from './settings-api';
  import { t } from './text';

  type Limits = { largest_file_bytes: number; temporary_space_bytes: number; rescan_minutes: number; pace: Pace };
  const paces = ['full', 'background'] as const;
  type Pace = (typeof paces)[number];
  /** How many photos this computer reads at a time with each choice. */
  type Computer = { at_once: Record<Pace, number> };

  let { auth }: { auth: AuthenticatedSession } = $props();

  const MB = 1024 ** 2;
  const GB = 1024 ** 3;

  let limits = $state<Limits>({ largest_file_bytes: 2 * GB, temporary_space_bytes: 4 * GB, rescan_minutes: 15, pace: 'full' });
  let computer = $state.raw<Computer>();
  /** What the gallery goes by at present */
  let current = $state.raw<Limits>();
  let loaded = $state(false);
  let saving = $state(false);
  let saved = $state(false);
  let problem = $state('');

  // A value that somebody saved in another way is on the list as well.
  const choices = (usual: number[], what: Exclude<keyof Limits, 'pace'>) => [...new Set([...usual, current?.[what] ?? limits[what], limits[what]])].sort((a, b) => a - b);
  const files = $derived(choices([100 * MB, 500 * MB, 2 * GB, 10 * GB], 'largest_file_bytes'));
  const spaces = $derived(choices([4, 10, 20, 50, 100].map((size) => size * GB), 'temporary_space_bytes').filter((size) => size >= limits.largest_file_bytes));
  const intervals = $derived(choices([5, 15, 60, 360, 1440], 'rescan_minutes'));

  onMount(async () => {
    try {
      show(await settingsRequest<Limits & { computer: Computer }>('importing'));
      loaded = true;
    } catch {
      problem = t.importSettings.loadProblem;
    }
  });

  function show({ computer: found, ...rest }: Limits & { computer: Computer }) {
    computer = found;
    current = rest;
    limits = { ...rest };
  }

  function size(bytes: number) {
    return bytes >= GB ? `${Number((bytes / GB).toFixed(1))} GB` : `${Math.round(bytes / MB)} MB`;
  }

  const interval = (minutes: number) =>
    minutes % 60 ? t.importSettings.everyMinutes(minutes) : t.importSettings.everyHours(minutes / 60);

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
      show(await settingsRequest('importing', { method: 'PUT', csrfToken: auth.csrf_token, body: limits }));
      saved = true;
    } catch (error) {
      problem = settingsProblem(error, { invalid_import_limits: t.importSettings.invalid }, t.importSettings.problem);
    } finally {
      saving = false;
    }
  }
</script>

<div class="settings-view">
  <form class="settings-card settings-form" onsubmit={save} onchange={() => (saved = false)}>
    <fieldset disabled={!loaded || saving}>
      <legend>{t.importSettings.question}</legend>

      <div class="choices" role="radiogroup" aria-labelledby="pace">
        <h3 id="pace">{t.importSettings.pace}</h3>
        {#each paces as pace (pace)}
          {@const { name, help } = t.importSettings.paces[pace]}
          <label class="choice">
            <input type="radio" name="pace" value={pace} bind:group={limits.pace} />
            <span><strong>{name}</strong>{#if computer}<small>{help(computer.at_once[pace])}</small>{/if}</span>
          </label>
        {/each}
      </div>

      <div class="field">
        <label for="rescan">{t.importSettings.look}</label>
        <select id="rescan" bind:value={limits.rescan_minutes} aria-describedby="rescan-help">
          {#each intervals as minutes (minutes)}<option value={minutes}>{interval(minutes)}</option>{/each}
        </select>
        <small id="rescan-help">{t.importSettings.lookHelp}</small>
      </div>

      <div class="field">
        <label for="largest-file">{t.importSettings.largest}</label>
        <select id="largest-file" bind:value={limits.largest_file_bytes} onchange={keepRoom} aria-describedby="largest-file-help">
          {#each files as bytes (bytes)}<option value={bytes}>{size(bytes)}</option>{/each}
        </select>
        <small id="largest-file-help">{t.importSettings.largestHelp}</small>
      </div>

      <div class="field">
        <label for="temporary-space">{t.importSettings.space}</label>
        <select id="temporary-space" bind:value={limits.temporary_space_bytes} aria-describedby="temporary-space-help">
          {#each spaces as bytes (bytes)}<option value={bytes}>{size(bytes)}</option>{/each}
        </select>
        <small id="temporary-space-help">{t.importSettings.spaceHelp}</small>
      </div>

      <div class="actions"><button class="primary-action" type="submit">{saving ? t.common.saving : t.common.save}</button></div>
    </fieldset>

    {#if saved}<p class="form-message success" role="status">{t.common.saved}</p>{/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </form>
</div>

<style>
  .choices {
    display: grid;
    gap: 14px;
  }

  h3 {
    font-size: 16px;
  }
</style>
