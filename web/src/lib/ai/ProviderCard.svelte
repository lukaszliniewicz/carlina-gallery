<!-- One connected provider: what it is for, whether it works, and how to change it. -->
<script lang="ts">
  import { t } from '../text';
  import { addressOf, change, check, extraOf, problemOf, remove, type Provider } from './api';
  import Options from './Options.svelte';

  let { provider, searches, onchanged, onremoved }: {
    provider: Provider;
    /** Whether its model answers the searches now */
    searches: boolean;
    onchanged: (provider: Provider) => void;
    onremoved: () => void;
  } = $props();

  let open = $state<'change' | 'remove'>();
  let edited = $state({ name: '', endpoint: '', credential: '', wait: 0, atOnce: 1, tokens: 0, extra: '' });
  let busy = $state(false);
  let message = $state('');
  let problem = $state('');

  const id = $props.id();
  /** Everything that it does, with what is wrong */
  const uses = $derived([
    ...provider.models.map(({ space_id, name, state, problem }) => ({ id: space_id, text: t.ai.forSearch(name), state, problem })),
    ...(provider.describes
      ? [{
          id: 'describes', text: t.ai.forDescriptions(provider.describes.model),
          state: provider.describes.problem ? 'unavailable' as const : 'ready' as const, problem: provider.describes.problem
        }]
      : [])
  ]);

  async function act(what: () => Promise<string>, failure: string) {
    busy = true;
    message = problem = '';
    try {
      message = await what();
      open = undefined;
    } catch (error) {
      problem = problemOf(error, failure);
    } finally {
      busy = false;
    }
  }

  const checkNow = () => act(async () => {
    const checked = await check(provider.key);
    onchanged(checked);
    return checked.models.every(({ state }) => state === 'ready') && !checked.describes?.problem ? t.ai.works(checked.name) : '';
  }, t.ai.checkProblem);

  function edit() {
    edited = {
      name: provider.name, endpoint: provider.endpoint, credential: '', wait: provider.timeout_seconds, atOnce: provider.describes?.at_once ?? 1,
      tokens: provider.describes?.answer_tokens ?? 0, extra: provider.describes?.extra ? JSON.stringify(provider.describes.extra) : ''
    };
    message = problem = '';
    open = 'change';
  }

  function save(event: SubmitEvent) {
    event.preventDefault();
    const extra = extraOf(edited.extra);
    if (!extra) {
      problem = t.ai.extraProblem;
      return;
    }
    return act(async () => {
      onchanged(await change(provider.key, {
        name: edited.name.trim(), endpoint: addressOf(edited.endpoint), timeout_seconds: edited.wait,
        ...(edited.credential && { credential: edited.credential }),
        ...(provider.describes && { at_once: edited.atOnce, answer_tokens: edited.tokens, extra })
      }));
      return t.common.saved;
    }, t.ai.changeProblem);
  }

  const removeNow = () => act(async () => {
    await remove(provider.key);
    onremoved();
    return '';
  }, t.ai.removeProblem);
</script>

<article class="settings-card settings-form" aria-labelledby="{id}-name">
  <div>
    <h2 id="{id}-name">{provider.name}</h2>
    {#if provider.endpoint}<p class="settings-note">{provider.endpoint}</p>{/if}
  </div>
  <ul>
    {#each uses as use (use.id)}
      <li>
        <span class={['state', use.state]}>{t.ai.states[use.state]}</span> {use.text}
        {#if use.problem}<small>{t.ai.problems[use.problem] ?? t.ai.problems.provider_failed}</small>{/if}
      </li>
    {/each}
    {#if provider.can_describe && !provider.describes}<li>{t.ai.describesToo}</li>{/if}
  </ul>
  {#if message}<p class="form-message success" role="status">{message}</p>{/if}
  {#if problem && open !== 'change'}<p class="form-message error" role="alert">{problem}</p>{/if}

  {#if open === 'change'}
    <form onsubmit={save}>
      <fieldset disabled={busy}>
        <div class="field"><label for="{id}-label">{t.ai.name}</label><input id="{id}-label" bind:value={edited.name} required maxlength="100" autocomplete="off" /></div>
        {#if provider.kind !== 'vertex'}
          <div class="field"><label for="{id}-address">{t.ai.address}</label><input id="{id}-address" inputmode="url" bind:value={edited.endpoint} required maxlength="2048" spellcheck="false" autocomplete="off" /></div>
        {/if}
        <div class="field">
          <label for="{id}-key">{t.ai.newKey}</label>
          <input id="{id}-key" type="password" bind:value={edited.credential} autocomplete="new-password" placeholder={provider.has_credential ? t.ai.keepKey : ''} />
        </div>
        {#if provider.describes}
          <Options bind:atOnce={edited.atOnce} bind:wait={edited.wait} bind:tokens={edited.tokens} bind:extra={edited.extra} />
        {:else}
          <div class="field"><label for="{id}-wait">{t.ai.wait}</label><input id="{id}-wait" type="number" bind:value={edited.wait} min="1" max="300" required /></div>
        {/if}
        {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
        <div class="actions">
          <button class="primary-action" type="submit">{busy ? t.ai.testing : t.common.save}</button>
          <button class="secondary-action" type="button" onclick={() => { open = undefined; problem = ''; }}>{t.common.cancel}</button>
        </div>
      </fieldset>
    </form>
  {:else if open === 'remove'}
    <div class="question" role="group" aria-label={t.ai.removeQuestion(provider.name)}>
      <p><strong>{t.ai.removeQuestion(provider.name)}</strong> {searches ? t.ai.removeSearchHelp : t.ai.removeHelp}</p>
      <div class="actions">
        <button class="danger-action" type="button" disabled={busy} onclick={removeNow}>{t.ai.remove}</button>
        <button class="secondary-action" type="button" disabled={busy} onclick={() => (open = undefined)}>{t.common.cancel}</button>
      </div>
    </div>
  {:else}
    <div class="actions">
      <button class="secondary-action" type="button" disabled={busy} onclick={checkNow}>{busy ? t.ai.checking : t.ai.check}</button>
      <button class="secondary-action" type="button" disabled={busy} onclick={edit}>{t.ai.change}</button>
      <button class="secondary-action" type="button" disabled={busy} onclick={() => { open = 'remove'; message = problem = ''; }}>{t.ai.remove}</button>
    </div>
  {/if}
</article>

<style>
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 6px;
    list-style: none;
  }

  li small {
    display: block;
    color: var(--quiet);
  }

  .settings-note {
    margin-top: 4px;
    overflow-wrap: anywhere;
  }

  .state {
    margin-right: 8px;
    color: var(--quiet);
    font-weight: 600;
  }

  .state.ready {
    color: var(--good);
  }

  .state.unavailable {
    color: var(--bad);
  }
</style>
