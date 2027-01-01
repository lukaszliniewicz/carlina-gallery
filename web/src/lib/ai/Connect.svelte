<!-- Connects a provider. The gallery tests it first, and saves it only if it works. -->
<script lang="ts">
  import { locale, t } from '../text';
  import { addressOf, connect, extraOf, otherModels, problemOf, type Kind, type Provider } from './api';
  import Options from './Options.svelte';

  let { onconnected, oncancel }: { onconnected: (provider: Provider) => void; oncancel: () => void } = $props();

  const choices = ['describing', 'google', 'looking', 'search'] as const;
  const examples = { describing: 'http://192.168.1.20:11434/v1', looking: 'http://192.168.1.20:8331', search: 'https://models.example.com' };
  const guide = 'https://github.com/lukaszliniewicz/carlina-gallery/blob/main/docs/second-look.md';
  const list = new Intl.ListFormat(locale, { type: 'conjunction' });
  const usualWait = 600;
  const usualTokens = 8192;

  let choice = $state<(typeof choices)[number]>('describing');
  let searchKind = $state<Kind>('openai_multimodal');
  let endpoint = $state('');
  let model = $state('');
  let credential = $state('');
  let atOnce = $state(1);
  let wait = $state(usualWait);
  let tokens = $state(usualTokens);
  let extra = $state('');
  let others = $state.raw<string[]>([]);
  let busy = $state(false);
  let problem = $state('');

  const kind = $derived<Kind>(({ describing: 'openai_compatible', google: 'vertex', looking: 'second_look', search: searchKind } as const)[choice]);

  function another() {
    endpoint = model = credential = problem = '';
    others = [];
  }

  async function readKeyFile(event: Event) {
    credential = (await (event.currentTarget as HTMLInputElement).files?.[0]?.text()) ?? '';
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    const fields = extraOf(extra);
    if (choice === 'describing' && !fields) {
      problem = t.ai.extraProblem;
      return;
    }
    busy = true;
    problem = '';
    try {
      onconnected(await connect({
        kind,
        ...(choice !== 'google' && { endpoint: addressOf(endpoint) }),
        ...(credential && { credential }),
        ...(choice !== 'google' && { model: { id: model.trim() } }),
        ...(choice === 'describing' && { at_once: atOnce, timeout_seconds: wait, answer_tokens: tokens, extra: fields })
      }));
    } catch (error) {
      others = otherModels(error);
      problem = problemOf(error, t.ai.connectProblem) + (others.length ? ` ${t.ai.itHas(list.format(others.slice(0, 8)))}` : '');
    } finally {
      busy = false;
    }
  }
</script>

<form class="settings-card settings-form" onsubmit={submit}>
  <fieldset disabled={busy}>
    <legend>{t.ai.connectTitle}</legend>
    {#each choices as name (name)}
      <label class="choice">
        <input type="radio" name="provider" value={name} bind:group={choice} onchange={another} />
        <span><strong>{t.ai.choices[name][0]}</strong><small>{t.ai.choices[name][1]}</small></span>
      </label>
    {/each}

    {#if choice === 'looking'}<p><a class="text-action" href={guide} target="_blank" rel="noreferrer">{t.ai.lookingGuide}</a></p>{/if}
    {#if choice === 'google'}
      <div class="field">
        <label for="google-key">{t.ai.keyFile}</label>
        <input id="google-key" type="file" accept=".json,application/json" onchange={readKeyFile} required aria-describedby="google-key-help" />
        <small id="google-key-help">{t.ai.keyFileHelp}</small>
      </div>
    {:else}
      <div class="field">
        <label for="new-address">{t.ai.address}</label>
        <input
          id="new-address" type="text" inputmode="url" bind:value={endpoint} required maxlength="2048" spellcheck="false" autocomplete="off"
          placeholder={examples[choice]} aria-describedby={choice === 'describing' ? 'new-address-help' : undefined}
        />
        {#if choice === 'describing'}<small id="new-address-help">{t.ai.addressHelp}</small>{/if}
      </div>
      <div class="field">
        <label for="new-model">{t.ai.model}</label>
        <input id="new-model" type="text" bind:value={model} required maxlength="200" spellcheck="false" autocomplete="off" list="new-models" />
        <datalist id="new-models">{#each others as other (other)}<option value={other}></option>{/each}</datalist>
      </div>
      {#if choice === 'search'}
        <div class="field">
          <label for="new-kind">{t.ai.interface}</label>
          <select id="new-kind" bind:value={searchKind}>
            <option value="openai_multimodal">OpenAI</option>
            <option value="llama_cpp">llama.cpp</option>
          </select>
        </div>
      {/if}
      <div class="field">
        <label for="new-key">{t.ai.key}</label>
        <input id="new-key" type="password" bind:value={credential} autocomplete="new-password" />
      </div>
      {#if choice === 'describing'}<Options bind:atOnce bind:wait bind:tokens bind:extra />{/if}
    {/if}

    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <div class="actions">
      <button class="primary-action" type="submit">{busy ? (choice === 'looking' || choice === 'search' ? t.ai.testingSpeed : t.ai.testing) : t.ai.connect}</button>
      <button class="secondary-action" type="button" onclick={oncancel}>{t.common.cancel}</button>
    </div>
  </fieldset>
</form>
