<!-- One connected provider: what it is for, whether it works, and how to change it. -->
<script lang="ts">
  import { roughly, shortly } from '../arrivals/duration';
  import { t } from '../text';
  import { addressOf, change, check, extraOf, problemOf, remove, testSpeed, type Provider } from './api';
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
      : []),
    ...(provider.judges
      ? [{
          id: 'judges', text: t.ai.forLooking(provider.judges.model),
          state: provider.judges.problem ? 'unavailable' as const : 'ready' as const, problem: provider.judges.problem
        }]
      : [])
  ]);
  const speed = $derived(provider.speed);
  /** About as long as somebody waits for very good results */
  const patience = 40;
  const many = $derived((speed?.per_second ?? 0) * patience);
  /** As on the page with the results, where whole tens are enough. */
  const most = $derived(many < 20 ? Math.max(1, Math.floor(many)) : Math.floor(many / 10) * 10);
  /** Google and the models that describe photos have no test of their own. */
  const canTest = $derived(provider.kind !== 'vertex' && !provider.describes);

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
    return checked.models.every(({ state }) => state === 'ready') && !checked.describes?.problem && !checked.judges?.problem ? t.ai.works(checked.name) : '';
  }, t.ai.checkProblem);

  let testing = $state(false);

  async function testNow() {
    testing = true;
    await act(async () => {
      onchanged(await testSpeed(provider.key));
      return '';
    }, t.ai.speed.problem);
    testing = false;
  }

  function edit() {
    edited = {
      name: provider.name, endpoint: provider.endpoint, credential: '', wait: provider.timeout_seconds, atOnce: (provider.describes ?? provider.judges)?.at_once ?? 1,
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
        ...(provider.describes && { at_once: edited.atOnce, answer_tokens: edited.tokens, extra }),
        ...(provider.judges && { at_once: edited.atOnce })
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
    {#if speed}
      <li class="speed">
        {provider.judges
          ? t.ai.speed.looks(speed.per_second, most, shortly(patience))
          : t.ai.speed.search(speed.per_second, speed.all_seconds ? roughly(speed.all_seconds / 60) : undefined)}
        {#if speed.loading_seconds}{t.ai.speed.loading(shortly(speed.loading_seconds))}{/if}
      </li>
    {:else if provider.judges}<li>{t.ai.speed.unknown}</li>{/if}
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
          {#if provider.judges}
            <div class="field">
              <label for="{id}-at-once">{t.ai.atOnce}</label>
              <input id="{id}-at-once" type="number" bind:value={edited.atOnce} min="1" max="16" required aria-describedby="{id}-at-once-help" />
              <small id="{id}-at-once-help">{t.ai.lookAtOnceHelp}</small>
            </div>
          {/if}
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
      <button class="secondary-action" type="button" disabled={busy} onclick={checkNow}>{busy && !testing ? t.ai.checking : t.ai.check}</button>
      {#if canTest}<button class="secondary-action" type="button" disabled={busy} onclick={testNow}>{testing ? t.ai.speed.testing : t.ai.speed.test}</button>{/if}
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

  .speed {
    max-width: 70ch;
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
