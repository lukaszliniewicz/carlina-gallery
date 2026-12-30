<!-- What a model should write about some photos, and which one. -->
<script module lang="ts">
  import { goto } from '$app/navigation';
  import { message } from '../ui/message.svelte';

  export const sayBegun = ({ name }: Entry) =>
    message.say(t.descriptions.begun(name), { label: t.descriptions.show, run: () => void goto('/settings/descriptions') });
</script>

<script lang="ts">
  import { onDestroy, untrack } from 'svelte';
  import { APIError } from '../auth';
  import { keepTrying } from '../keep-trying';
  import type { Which } from '../photos/changes';
  import { session } from '../session.svelte';
  import { locale, t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import Icon from '../ui/Icon.svelte';
  import { details, estimate, facts, queue, selectionOf, start, type Detail, type Entry, type Fact, type Order, type Provider } from './api';

  let { which, title, onstarted, onclose }: {
    which: Which;
    /** What the photos are called on the page from which somebody comes. */
    title: string;
    onstarted: (entry: Entry) => void;
    onclose: () => void;
  } = $props();

  const trialSize = 50;
  const languages = ['en', 'pl', 'de', 'fr', 'es', 'it', 'nl', 'pt', 'cs', 'uk'];
  const languageName = new Intl.DisplayNames(locale, { type: 'language' });

  // svelte-ignore state_referenced_locally (a proposal, which belongs to whoever types from then on)
  let name = $state(title);
  let wanted = $state<Detail[]>(['caption', 'tags']);
  let writer = $state('programs');
  let trial = $state(true);
  let live = $state(false);
  let language = $state(locale.slice(0, 2));
  let instructions = $state('');
  let condition = $state('');
  let told = $state<Fact[]>(['date', 'place']);
  let large = $state(false);
  let again = $state(false);

  let providers = $state.raw<Provider[]>([]);
  let found = $state.raw<{ photos: number; finished: number; of: string }>();
  /** How often the server has said that the number is another one. Then it is asked for again. */
  let others = $state(0);
  let busy = $state(false);
  let closed = false;
  let problem = $state('');

  const selection = $derived(selectionOf(which));
  const provider = $derived(providers.find(({ provider }) => writer.startsWith(`${provider}/`)));
  const allowed = $derived(!provider || (session.current?.memberships ?? []).some(({ library_id }) => provider.allowed[library_id]));
  const left = $derived(found && found.photos - found.finished);
  /** How many photos are left depends on what is to be written about them. */
  const question = $derived(JSON.stringify([wanted, again, selection, others]));
  const current = $derived(found?.of === question);
  const trying = $derived(trial && (left ?? 0) > trialSize);

  const order = (): Order => ({
    name: name.trim(), selection, details: details.filter((detail) => wanted.includes(detail)),
    writer: provider ? { provider: provider.provider, model: writer.slice(provider.provider.length + 1) } : 'programs',
    language, facts: facts.filter((fact) => told.includes(fact)), size: large ? 'large' : 'medium', trial: trying ? trialSize : null, live, again,
    ...(instructions.trim() && { instructions: instructions.trim() }), ...(condition.trim() && { condition: condition.trim() })
  });

  $effect(() => {
    queue().then(({ writers }) => (providers = writers), () => {});
  });

  onDestroy(() => (closed = true));

  $effect(() => {
    if (!wanted.length) return;
    const of = question;
    const asked: Order = { ...untrack(order), details: wanted, again, selection };
    let stop = () => {};
    const soon = setTimeout(() => {
      stop = keepTrying((signal) => estimate(asked, signal), (answer) => {
        found = { ...answer, of };
        if (problem === t.common.tryingAgain) problem = '';
      }, (why) => (problem = why === 'gone' ? t.descriptions.problem : t.common.tryingAgain));
    }, 150);
    return () => {
      clearTimeout(soon);
      stop();
    };
  });

  async function begin(event: SubmitEvent) {
    event.preventDefault();
    if (busy || !found || !current) return;
    busy = true;
    problem = '';
    try {
      const entry = await start(order(), found.photos);
      // Somebody can have closed this meanwhile, and be busy with other photos.
      if (closed) sayBegun(entry);
      else onstarted(entry);
    } catch (error) {
      const other = error instanceof APIError && error.code === 'other_number';
      problem = other ? t.descriptions.otherNumber : t.descriptions.problem;
      if (other) others += 1;
    } finally {
      busy = false;
    }
  }
</script>

<Dialog title={found ? t.descriptions.title(t.photos.count(found.photos)) : t.descriptions.titleOpen} {onclose}>
  <form onsubmit={begin}>
    <div class="field">
      <label for="order-name">{t.descriptions.name}</label>
      <input id="order-name" bind:value={name} required maxlength="200" autocomplete="off" />
    </div>
    <fieldset>
      <legend>{t.descriptions.what}</legend>
      {#each details as detail (detail)}
        <label class="choice"><input type="checkbox" value={detail} bind:group={wanted} /><span>{t.descriptions.details[detail]}</span></label>
      {/each}
    </fieldset>
    <div class="field">
      <label for="order-writer">{t.descriptions.who}</label>
      <select id="order-writer" bind:value={writer} aria-describedby="order-writer-help">
        <option value="programs">{t.descriptions.programs}</option>
        {#each providers as { provider, name, models } (provider)}
          {#each models as model (model)}<option value="{provider}/{model}">{t.descriptions.provider(model, name)}</option>{/each}
        {/each}
      </select>
      <small id="order-writer-help">{provider ? (allowed ? '' : t.descriptions.notAllowed) : t.descriptions.programsHelp}</small>
    </div>
    {#if (left ?? 0) > trialSize}
      <label class="choice">
        <input type="checkbox" bind:checked={trial} /><span><strong>{t.descriptions.trial(trialSize)}</strong><small>{t.descriptions.trialHelp}</small></span>
      </label>
    {/if}
    {#if !('photos' in which)}<label class="choice"><input type="checkbox" bind:checked={live} /><span>{t.descriptions.live}</span></label>{/if}
    <details>
      <summary><Icon name="right" />{t.descriptions.more}</summary>
      <div>
        <div class="field">
          <label for="order-language">{t.descriptions.language}</label>
          <select id="order-language" bind:value={language}>
            {#each languages as code (code)}<option value={code}>{languageName.of(code)}</option>{/each}
          </select>
        </div>
        <div class="field">
          <label for="order-instructions">{t.descriptions.instructions}</label>
          <textarea id="order-instructions" rows="3" maxlength="2000" bind:value={instructions} aria-describedby="order-instructions-help"></textarea>
          <small id="order-instructions-help">{t.descriptions.instructionsHelp}</small>
        </div>
        <div class="field">
          <label for="order-condition">{t.descriptions.condition}</label>
          <input id="order-condition" maxlength="500" autocomplete="off" bind:value={condition} aria-describedby="order-condition-help" />
          <small id="order-condition-help">{t.descriptions.conditionHelp}</small>
        </div>
        <fieldset>
          <legend>{t.descriptions.facts}</legend>
          {#each facts as fact (fact)}
            <label class="choice"><input type="checkbox" value={fact} bind:group={told} /><span>{t.descriptions.factNames[fact]}</span></label>
          {/each}
        </fieldset>
        <label class="choice">
          <input type="checkbox" bind:checked={large} /><span><strong>{t.descriptions.large}</strong><small>{t.descriptions.largeHelp}</small></span>
        </label>
        <label class="choice">
          <input type="checkbox" bind:checked={again} /><span><strong>{t.descriptions.again}</strong><small>{t.descriptions.againHelp}</small></span>
        </label>
      </div>
    </details>
    {#if found?.finished}<p class="settings-note">{left ? t.descriptions.finished(t.photos.count(found.finished)) : t.descriptions.nothingLeft}</p>{/if}
    {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
    <div class="actions">
      <button class="primary-action" type="submit" disabled={busy || !current || !wanted.length || !allowed || (!left && !live)}>{t.descriptions.begin}</button>
      <button class="quiet-action" type="button" onclick={onclose}>{t.common.cancel}</button>
    </div>
  </form>
</Dialog>

<style>
  form,
  details > div {
    display: grid;
    gap: 20px;
  }

  fieldset {
    display: grid;
    gap: 12px;
  }

  legend {
    margin-bottom: 10px;
    padding: 0;
  }

  details > div {
    padding-top: 10px;
  }

  p {
    color: var(--quiet);
  }

  .error {
    color: var(--bad);
  }
</style>
