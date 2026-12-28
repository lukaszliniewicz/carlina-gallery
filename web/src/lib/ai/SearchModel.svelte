<!-- Which model answers searches, if there is a choice, and how far a change is. -->
<script lang="ts">
  import { t } from '../text';
  import { problemOf, searchWith, type Provider, type SearchModels } from './api';

  let { providers, search, onchanged }: { providers: Provider[]; search: SearchModels; onchanged: (search: SearchModels) => void } = $props();

  let chosen = $state<string>();
  let busy = $state(false);
  let problem = $state('');

  const models = $derived(providers.flatMap(({ kind, name, models }) =>
    models.map((model) => ({ id: model.space_id, name, model: kind === 'own' ? t.ai.own.here : model.name }))));
  const wanted = $derived(search.next_space_id || search.space_id);
  // Also when the only one left has never been chosen, because the former model was removed.
  const choice = $derived(!!search.next_space_id || models.some(({ id }) => id !== search.space_id));
  const nameOf = (id: string) => models.find((model) => model.id === id)?.name ?? t.ai.former;

  async function choose(id: string) {
    busy = true;
    problem = '';
    try {
      onchanged(await searchWith(id));
      chosen = undefined;
    } catch (error) {
      problem = problemOf(error, t.ai.searchProblem);
    } finally {
      busy = false;
    }
  }
</script>

{#if choice}
  <form class="settings-card settings-form" onsubmit={(event) => { event.preventDefault(); void choose(chosen!); }}>
    <fieldset disabled={busy}>
      <legend>{t.ai.searchTitle}</legend>
      {#each models as model (model.id)}
        <label class="choice">
          <input type="radio" name="search-model" value={model.id} checked={model.id === (chosen ?? wanted)} onchange={() => (chosen = model.id)} />
          <span><strong>{model.name}</strong><small>{model.id === search.space_id ? t.ai.inUse(model.model) : model.model}</small></span>
        </label>
      {/each}
      {#if search.next_space_id}
        <div class="progress" role="status">
          <p>{t.ai.changing(nameOf(search.next_space_id), search)} {t.ai.until(nameOf(search.space_id))}</p>
          {#if search.libraries_to_allow}<p>{t.ai.toAllow(search.libraries_to_allow)}</p>{/if}
        </div>
      {/if}
      {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
      <div class="actions">
        <button class="primary-action" type="submit" disabled={!chosen || chosen === wanted}>{t.ai.changeModel}</button>
        {#if search.next_space_id}<button class="secondary-action" type="button" onclick={() => choose(search.space_id)}>{t.ai.stay(nameOf(search.space_id))}</button>{/if}
      </div>
    </fieldset>
  </form>
{/if}
