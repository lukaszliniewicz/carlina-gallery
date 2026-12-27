<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { settingsProblem, settingsRequest } from './settings-api';
  import { t } from './text';

  /** `waiting` counts the photos that lack a picture, `failed` those whose file cannot be read. */
  type Status = { large_in_advance: boolean; waiting: number; failed: number };

  let { auth }: { auth: AuthenticatedSession } = $props();

  let status = $state<Status | null>(null);
  let inAdvance = $state(false);
  let busy = $state(false);
  let problem = $state('');

  const refreshAfter = 5_000;
  // An answer that was already under way when something changed is out of date.
  let changes = 0;

  onMount(() => {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let left = false;
    async function refresh() {
      try {
        if (document.visibilityState !== 'hidden') {
          const before = changes;
          const current = await settingsRequest<Status>('previews');
          if (before === changes && !left) {
            if (!status) problem = '';
            show(current);
          }
        }
      } catch {
        if (!status) problem = t.previewSettings.loadProblem;
      }
      if (!left) timer = setTimeout(refresh, refreshAfter);
    }
    void refresh();
    return () => {
      left = true;
      clearTimeout(timer);
    };
  });

  function show(current: Status) {
    status = current;
    inAdvance = current.large_in_advance;
  }

  async function change(path: string, method: 'PUT' | 'POST', failure: string, body?: unknown) {
    busy = true;
    changes += 1;
    problem = '';
    try {
      show(await settingsRequest<Status>(path, { method, csrfToken: auth.csrf_token, body }));
    } catch (error) {
      if (status) inAdvance = status.large_in_advance;
      problem = settingsProblem(error, {}, failure);
    } finally {
      changes += 1;
      busy = false;
    }
  }
</script>

<div class="settings-view">
  <div class="settings-card settings-form">
    <fieldset disabled={!status || busy}>
      <legend>{t.previewSettings.question}</legend>

      <p>{t.previewSettings.help}</p>

      <label class="choice">
        <input
          type="checkbox" bind:checked={inAdvance}
          onchange={() => change('previews', 'PUT', t.previewSettings.problem, { large_in_advance: inAdvance })}
        />
        <span>
          <strong>{t.previewSettings.inAdvance}</strong>
          <small>{t.previewSettings.inAdvanceHelp}</small>
        </span>
      </label>

      {#if status}
        <div class="progress" role="status">
          <p>{status.waiting ? t.previewSettings.waiting(status.waiting) : t.previewSettings.ready}</p>
          {#if status.failed}
            <p>
              {t.previewSettings.failed(status.failed)}
              <button class="text-action" type="button" onclick={() => change('previews/retry', 'POST', t.previewSettings.retryProblem)}>{t.common.tryAgain}</button>
            </p>
          {/if}
        </div>
      {/if}

      <div class="actions">
        <button
          class="secondary-action" type="button" aria-describedby="make-again-help"
          onclick={() => change('previews/remake', 'POST', t.previewSettings.againProblem)}
        >{t.previewSettings.again}</button>
      </div>
      <small id="make-again-help">{t.previewSettings.againHelp}</small>
    </fieldset>
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
  </div>
</div>
