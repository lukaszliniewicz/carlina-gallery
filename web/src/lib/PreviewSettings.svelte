<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { LiveSetting } from './live-setting.svelte';
  import { t } from './text';

  /** `waiting` counts the photos that lack a picture, `failed` those whose file cannot be read. */
  type Status = { format: string; quality: string; large_in_advance: boolean; waiting: number; failed: number };

  let { auth }: { auth: AuthenticatedSession } = $props();

  let inAdvance = $state(false);
  const setting = new LiveSetting<Status>('previews', t.previewSettings.loadProblem, (current) => (inAdvance = current.large_in_advance));
  const status = $derived(setting.status);

  onMount(() => setting.follow(5));

  const change = (method: 'PUT' | 'POST', below: string, failure: string, body?: unknown) =>
    setting.change(auth.csrf_token, method, below, failure, { body });
</script>

<div class="settings-view">
  <div class="settings-card settings-form">
    <fieldset disabled={!status || setting.busy}>
      <legend>{t.previewSettings.question}</legend>

      <p>{t.previewSettings.help}</p>

      <label class="choice">
        <input
          type="checkbox" bind:checked={inAdvance}
          onchange={() => change('PUT', '', t.previewSettings.problem, { format: status?.format, quality: status?.quality, large_in_advance: inAdvance })}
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
              <button class="text-action" type="button" onclick={() => change('POST', '/retry', t.previewSettings.retryProblem)}>{t.common.tryAgain}</button>
            </p>
          {/if}
        </div>
      {/if}

      <div class="actions">
        <button
          class="secondary-action" type="button" aria-describedby="make-again-help"
          onclick={() => change('POST', '/remake', t.previewSettings.againProblem)}
        >{t.previewSettings.again}</button>
      </div>
      <small id="make-again-help">{t.previewSettings.againHelp}</small>
    </fieldset>
    {#if setting.problem}<p class="form-message error" role="alert">{setting.problem}</p>{/if}
  </div>
</div>
