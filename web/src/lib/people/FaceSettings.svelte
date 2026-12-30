<!-- Whether the gallery looks for faces and with which model, how far it is, and deleting all of it. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import type { AuthenticatedSession } from '../auth';
  import { LiveSetting } from '../live-setting.svelte';
  import { session } from '../session.svelte';
  import { t } from '../text';

  /** `searched`, `waiting` and `failed` count photos. */
  type Status = {
    enabled: boolean; searched: number; waiting: number; failed: number; faces: number; by_hand: number;
    model: {
      name: 'sface' | 'buffalo_l';
      /** While the chosen model is fetched or looks at the faces, the other one is in use. */
      state: 'fetching' | 'learning' | 'in_use';
      /** The size of its download, and how much of that is here */
      bytes: number;
      fetched_bytes: number;
      /** Empty, or a key of the texts about problems */
      problem: string;
    };
  };
  type Choice = 'off' | Status['model']['name'];

  let { auth }: { auth: AuthenticatedSession } = $props();

  const choices: Choice[] = ['off', 'sface', 'buffalo_l'];
  const terms = 'https://github.com/deepinsight/insightface#license';

  let choice = $state<Choice>();
  /** Somebody wants the stronger model and has not accepted its terms yet. */
  let asking = $state(false);
  let sure = $state(false);
  const setting = new LiveSetting<Status>('faces', t.faceSettings.loadProblem, (current) => {
    if (!asking) choice = current.enabled ? current.model.name : 'off';
  });
  const status = $derived(setting.status);
  const model = $derived(status?.model);
  const problem = $derived(model?.problem ? t.ai.own.problems[model.problem === 'not_possible' ? 'not_saved' : model.problem] : '');

  const megabytes = (bytes: number) => Math.round(bytes / 1000 ** 2);

  onMount(() => setting.follow(5));

  /** The page "People" comes and goes with this. */
  async function change(method: 'PUT' | 'POST' | 'DELETE', below: string, failure: string, body?: unknown) {
    asking = false;
    if (await setting.change(auth.csrf_token, method, below, failure, { body })) await session.refreshConfig();
  }

  const save = (name: Choice) =>
    change('PUT', '', t.faceSettings.problem,
      name === 'off' ? { enabled: false } : { enabled: true, model: name, ...(name === 'buffalo_l' && { terms_accepted: true }) });

  function choose(name: Choice) {
    // Whoever has accepted the terms before and only switches the search on again knows them.
    if (name === 'buffalo_l' && model?.name !== name) asking = true;
    else void save(name);
  }

  function cancel() {
    asking = false;
    if (status) choice = status.enabled ? status.model.name : 'off';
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

      <div class="choices" role="radiogroup" aria-label={t.faceSettings.question}>
        {#each choices as name (name)}
          {@const { title, help } = t.faceSettings.choices[name]}
          <label class="choice">
            <input type="radio" name="faces" value={name} bind:group={choice} onchange={() => choose(name)} />
            <span>
              <strong>{title}</strong>
              <small>{help}</small>
            </span>
          </label>
        {/each}
      </div>

      {#if asking && model}
        <div class="question" role="group" aria-label={t.faceSettings.termsTitle}>
          <p><strong>{t.faceSettings.termsTitle}</strong> {t.faceSettings.terms} <a href={terms} target="_blank" rel="noreferrer">{t.faceSettings.readTerms}</a></p>
          <p>{t.faceSettings.size(megabytes(model.bytes))}</p>
          <div class="actions">
            <button class="primary-action" type="button" onclick={() => save('buffalo_l')}>{t.faceSettings.accept}</button>
            <button class="secondary-action" type="button" onclick={cancel}>{t.common.cancel}</button>
          </div>
        </div>
      {:else if status?.enabled && model}
        <div class="progress" role="status">
          {#if model.state === 'fetching'}
            <p>{problem || t.ai.own.onTheWay(megabytes(model.fetched_bytes), megabytes(model.bytes))} {t.faceSettings.meanwhile}</p>
            {#if problem}
              <p><button class="text-action" type="button" onclick={() => save('buffalo_l')}>{t.common.tryAgain}</button></p>
            {:else}
              <progress value={model.fetched_bytes} max={model.bytes} aria-label={t.ai.own.progress}></progress>
            {/if}
          {:else if model.state === 'learning'}
            <p>{status.waiting ? t.faceSettings.learning[model.name](status.waiting) : status.failed ? t.faceSettings.notAll : t.faceSettings.almost}</p>
          {:else}
            <p>{status.waiting ? t.faceSettings.waiting(status.waiting) : t.faceSettings.ready}</p>
          {/if}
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

<style>
  .choices {
    display: grid;
    gap: 14px;
  }

  progress {
    width: 100%;
    height: 6px;
    margin-block: 8px 4px;
    accent-color: var(--thistle);
  }
</style>
