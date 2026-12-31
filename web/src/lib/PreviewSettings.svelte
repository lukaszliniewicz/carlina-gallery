<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from './auth';
  import { roughSize } from './preview-choice/api';
  import Choices from './preview-choice/Choices.svelte';
  import { Previews } from './preview-choice/choosing.svelte';
  import { t } from './text';

  let { auth }: { auth: AuthenticatedSession } = $props();

  const previews = new Previews();
  const { status, meanings, busy, changed } = $derived(previews);
  let saved = $state(false);

  /** What it takes to make previews again, because the files from before stay for another week. */
  const again = $derived.by(() => {
    const present = previews.now && previews.meaningOf(previews.now);
    return present && meanings?.photos && status ? present.again_bytes * Math.min(1, (status.others || meanings.photos) / meanings.photos) : 0;
  });

  onMount(() => previews.follow());

  async function save(event: SubmitEvent) {
    event.preventDefault();
    saved = await previews.save(auth.csrf_token);
  }
</script>

<div class="settings-view">
  <form class="settings-card settings-form" onsubmit={save}>
    <fieldset disabled={!status || busy}>
      <legend>{t.previewSettings.question}</legend>
      <p>{t.previewSettings.help}</p>
      <Choices {auth} {previews} />
      <div class="actions"><button class="primary-action" type="submit" disabled={!changed}>{t.common.save}</button></div>
    </fieldset>
    {#if saved && !changed}<p class="form-message success" role="status">{t.previewSettings.saved}</p>{/if}
    {#if previews.problem}<p class="form-message error" role="alert">{previews.problem}</p>{/if}
  </form>

  {#if status}
    <div class="settings-card settings-form">
      <div class="progress" role="status">
        <p>{status.waiting ? t.previewSettings.waiting(status.waiting) : t.previewSettings.ready}</p>
        {#if status.failed}
          <p>
            {t.previewSettings.failed(status.failed)}
            <button class="text-action" type="button" onclick={() => previews.retry(auth.csrf_token)}>{t.common.tryAgain}</button>
          </p>
        {/if}
      </div>

      <div class="again">
        <p id="make-again-help">{status.others ? t.previewSettings.others(status.others) : t.previewSettings.againHelp}</p>
        {#if meanings && !changed && again > meanings.free_bytes}
          <p class="form-message error">{t.previewSettings.againSpace(roughSize(again), roughSize(meanings.free_bytes))}</p>
        {/if}
        <div class="actions">
          <button
            class="secondary-action" type="button" aria-describedby="make-again-help" disabled={busy || changed}
            onclick={() => previews.remake(auth.csrf_token)}
          >{status.others ? t.previewSettings.againOthers : t.previewSettings.again}</button>
        </div>
      </div>
    </div>
  {/if}
</div>

<style>
  .again {
    display: grid;
    gap: 14px;
  }

  .again p {
    max-width: 62ch;
    color: var(--quiet);
  }
</style>
