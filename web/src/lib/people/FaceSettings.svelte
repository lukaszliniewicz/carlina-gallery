<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from '../auth';
  import { LiveSetting } from '../live-setting.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';

  /** `searched`, `waiting` and `failed` count photos. */
  type Status = { enabled: boolean; searched: number; waiting: number; failed: number; faces: number; by_hand: number };

  let { auth }: { auth: AuthenticatedSession } = $props();

  let enabled = $state(false);
  let sure = $state(false);
  const setting = new LiveSetting<Status>('faces', t.faceSettings.loadProblem, (current) => (enabled = current.enabled));
  const status = $derived(setting.status);

  onMount(() => setting.follow(5));

  /** The page "People" comes and goes with this. */
  async function change(method: 'PUT' | 'POST' | 'DELETE', below: string, failure: string, body?: unknown) {
    if (await setting.change(auth.csrf_token, method, below, failure, { body })) await session.refreshConfig();
  }

  async function remove() {
    await change('DELETE', '', t.faceSettings.removeProblem);
    sure = false;
  }
</script>

<div class="settings-view">
  <div class="settings-card settings-form">
    <fieldset disabled={!status || setting.busy}>
      <legend>{t.faceSettings.question}</legend>

      <p>{t.faceSettings.help}</p>

      <label class="choice">
        <input type="checkbox" bind:checked={enabled} onchange={() => change('PUT', '', t.faceSettings.problem, { enabled })} />
        <span>
          <strong>{t.faceSettings.find}</strong>
          <small>{t.faceSettings.findHelp}</small>
        </span>
      </label>

      {#if status?.enabled}
        <div class="progress" role="status">
          <p>{status.waiting ? t.faceSettings.waiting(status.waiting) : t.faceSettings.ready}</p>
          {#if status.faces}<p>{t.faceSettings.faces(status.faces)}</p>{/if}
          {#if status.failed}
            <p>
              {t.faceSettings.failed(status.failed)}
              <button class="text-action" type="button" onclick={() => change('POST', '/retry', t.faceSettings.retryProblem)}>{t.common.tryAgain}</button>
            </p>
          {/if}
        </div>
      {:else if status?.faces}
        <div class="progress" role="status"><p>{t.faceSettings.kept(status.faces)}</p></div>
      {/if}

      {#if sure}
        <div class="question" role="group" aria-label={t.faceSettings.removeQuestion}>
          <p><strong>{t.faceSettings.removeQuestion}</strong> {t.faceSettings.removeHelp}</p>
          {#if status?.by_hand}<p>{t.faceSettings.removeMarked(status.by_hand)}</p>{/if}
          <div class="actions">
            <button class="danger-action" type="button" onclick={remove}>{t.faceSettings.removeAnswer}</button>
            <button class="secondary-action" type="button" onclick={() => (sure = false)}>{t.common.cancel}</button>
          </div>
        </div>
      {:else if status?.faces || status?.searched || status?.by_hand}
        <div class="actions"><button class="secondary-action" type="button" onclick={() => (sure = true)}>{t.faceSettings.remove}</button></div>
      {/if}
    </fieldset>
    {#if setting.problem}<p class="form-message error" role="alert">{setting.problem}</p>{/if}
  </div>
</div>
