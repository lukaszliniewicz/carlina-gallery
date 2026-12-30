<!-- Which folders below a source come in, are searched by meaning, and are described by AI. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { APIError } from './auth';
  import { choiceFrom, definitionOf, everything, isSame, mostRules, ruleProblem, rulesFrom, takesAway, type Choice, type Rules } from './folder-choice';
  import LeaveOut from './LeaveOut.svelte';
  import {
    activateSourceSelectionPolicy, cancelSourceSelectionActivation, createSourceSelectionPolicy, followGeneralSourceSelection,
    getSourceSelectionState, previewSourceSelection, type SourceBinding, type SourceProcessingPurpose, type SourceSelectionState
  } from './sources';
  import { t } from './text';
  import Dialog from './ui/Dialog.svelte';

  let { source, name, csrfToken, onchanged }: {
    source: SourceBinding;
    name: string;
    csrfToken: string;
    /** Photos come or go because of it. */
    onchanged: () => void;
  } = $props();

  type Part = 'gallery' | SourceProcessingPurpose;
  const parts: Part[] = ['gallery', 'embedding', 'visual_analysis'];

  let part = $state<Part>('gallery');
  let saved = $state.raw<SourceSelectionState | null>(null);
  /** What is in the gallery, for the other two parts. They can only leave out more. */
  let gallery = $state.raw<Choice>();
  let draft = $state.raw<Rules>(rulesFrom(everything));
  /** Everything that is in the gallery, without a choice of its own. */
  let follows = $state(false);
  let busy = $state(false);
  let problem = $state('');
  /** Somebody else has changed them, and the page has not shown yet how they are now. */
  let overtaken = false;
  /** What came of saving. It goes with the next change. */
  let outcome = $state('');
  let leaving = $state.raw<{ photos: number; examples: string[] }>();

  const id = $props.id();
  const purpose = $derived(part === 'gallery' ? undefined : part);
  const before = $derived<Rules>(saved?.active_policy ?? rulesFrom(everything));
  const working = $derived(saved?.activation?.state === 'queued' || saved?.activation?.state === 'running');
  const changed = $derived(
    saved !== null && (follows ? saved.active_policy !== null : (purpose && !saved.active_policy) || !isSame(before, draft))
  );
  const origin = $derived(source.kind === 'nextcloud_dav' ? { account: source.connector_account_id } : { server: source.root_reference });
  let latest = 0;

  $effect(() => {
    void part;
    untrack(() => {
      overtaken = false;
      void load();
    });
    return () => (latest += 1);
  });

  // While photos are gone through, this looks from time to time how far it is.
  $effect(() => {
    if (!working) return;
    const timer = setInterval(() => void look(), 2_500);
    return () => clearInterval(timer);
  });

  async function load() {
    const turn = ++latest;
    const asked = purpose;
    saved = null;
    problem = '';
    outcome = '';
    try {
      const [general, own] = await Promise.all([
        getSourceSelectionState(source.id),
        asked ? getSourceSelectionState(source.id, fetch, { purpose: asked }) : undefined
      ]);
      if (turn !== latest) return;
      gallery = asked && general.active_policy ? (choiceFrom(general.active_policy) ?? undefined) : undefined;
      show(own ?? general);
      if (overtaken) problem = t.folderChoice.changedElsewhere;
      overtaken = false;
    } catch {
      if (turn === latest) problem = overtaken ? t.folderChoice.changedUnseen : t.common.loadProblem;
    }
  }

  function show(present: SourceSelectionState) {
    saved = present;
    draft = present.active_policy ?? rulesFrom(gallery ?? everything);
    follows = purpose !== undefined && !present.active_policy;
  }

  let looking = false;

  async function look() {
    // One after the other, so that no late answer can take the place of what somebody has changed since.
    if (looking) return;
    looking = true;
    const turn = latest;
    try {
      const present = await getSourceSelectionState(source.id);
      if (turn !== latest) return;
      const state = present.activation?.state;
      if (state === 'queued' || state === 'running') return;
      show(present);
      if (state === 'completed') done();
    } catch {
      // The next look may get an answer.
    } finally {
      looking = false;
    }
  }

  function done() {
    outcome = t.folderChoice.saved;
    onchanged();
  }

  async function run(action: () => Promise<void>) {
    if (busy) return;
    busy = true;
    latest += 1;
    problem = '';
    outcome = '';
    try {
      await action();
    } catch (error) {
      if (error instanceof APIError && error.status === 409) {
        overtaken = true;
        await load();
      } else problem = ruleProblem(error) ?? t.common.saveProblem;
    } finally {
      busy = false;
    }
  }

  const save = (event: SubmitEvent) => {
    event.preventDefault();
    void run(async () => {
      if (draft.rules.length > mostRules) {
        problem = t.folderChoice.tooManyFolders;
        return;
      }
      const [old, wanted] = [choiceFrom(before), choiceFrom(draft)];
      if (purpose || (old && wanted && !takesAway(old, wanted))) return apply();
      const effect = await previewSourceSelection(source.id, { definition: definitionOf(draft), samples: [] }, csrfToken);
      if (effect.evaluation.hidden) leaving = { photos: effect.evaluation.hidden, examples: effect.leaving.slice(0, 5).map(({ path }) => path.slice(1)) };
      else await apply();
    });
  };

  async function apply() {
    leaving = undefined;
    const expectedGeneration = saved!.selection_generation;
    if (purpose && follows) {
      show((await followGeneralSourceSelection(source.id, purpose, expectedGeneration, csrfToken)).state);
      return done();
    }
    const { policy } = await createSourceSelectionPolicy(source.id, definitionOf(draft), csrfToken, fetch, { purpose });
    const result = await activateSourceSelectionPolicy(source.id, policy.id, csrfToken, fetch, { purpose, expectedGeneration });
    if (result.activation && !result.activated) {
      saved = { ...result.state, activation: result.activation };
      return;
    }
    show(result.state);
    done();
  }

  const ask = async (path: string) =>
    (await previewSourceSelection(source.id, { definition: definitionOf(draft), samples: [path] }, csrfToken, fetch, { purpose })).caller_decisions[0];

  const stop = () => run(async () => {
    const { id: activation } = saved!.activation!;
    try {
      show(await cancelSourceSelectionActivation(source.id, activation, csrfToken));
      outcome = t.folderChoice.stopped;
    } catch (error) {
      if (!(error instanceof APIError && error.status === 409)) throw error;
      // Mostly, it has just come to its end.
      await load();
      const state = saved?.activation?.state;
      if (state === 'completed') done();
      else if (saved && state !== 'failed') problem = t.folderChoice.changedElsewhere;
    }
  });
</script>

<form onsubmit={save}>
  <div class="parts" role="group" aria-label={t.folderChoice.what}>
    {#each parts as one (one)}
      <button type="button" aria-pressed={part === one} disabled={busy} onclick={() => (part = one)}>{t.folderChoice.parts[one]}</button>
    {/each}
  </div>
  <p id="{id}-help">{t.folderChoice.help[part]}</p>

  {#if saved && working}
    <div class="notice" role="status">
      <p>{t.folderChoice.working}</p>
      <button class="secondary-action" type="button" disabled={busy} onclick={stop}>{t.folderChoice.stop}</button>
    </div>
  {:else if saved}
    {#if saved.activation?.state === 'failed'}<p class="form-message error" role="status">{t.folderChoice.failed}</p>{/if}
    {#if purpose}
      <label class="choice"><input type="checkbox" bind:checked={follows} disabled={busy} /><span>{t.folderChoice.follow}</span></label>
    {/if}
    {#if !follows}
      <LeaveOut {origin} root={source.root_path} {name} {csrfToken} bind:rules={draft} within={gallery} disabled={busy} {ask} />
    {/if}
    <div class="actions">
      <button class="primary-action" type="submit" disabled={busy || !changed}>{busy ? t.common.saving : t.common.save}</button>
    </div>
  {:else if !problem}
    <p>{t.common.loading}</p>
  {/if}
  {#if outcome && !changed}<p class="form-message success" role="status">{outcome}</p>{/if}
  {#if problem}
    <p class="form-message error" role="alert">
      {problem}
      {#if !saved}<button class="text-action" type="button" onclick={load}>{t.common.tryAgain}</button>{/if}
    </p>
  {/if}
</form>

{#if leaving}
  <Dialog title={t.folderChoice.leaveTitle} onclose={() => (leaving = undefined)}>
    <p>{t.folderChoice.leave(leaving.photos)}</p>
    {#if leaving.examples.length}
      <ul class="examples" aria-label={t.folderChoice.examples}>{#each leaving.examples as path (path)}<li>{path}</li>{/each}{#if leaving.examples.length < leaving.photos}<li aria-hidden="true">…</li>{/if}</ul>
    {/if}
    <div class="actions">
      <button class="primary-action" type="button" onclick={() => run(apply)}>{t.folderChoice.takeOut}</button>
      <button class="quiet-action" type="button" onclick={() => (leaving = undefined)}>{t.common.cancel}</button>
    </div>
  </Dialog>
{/if}

<style>
  form {
    display: grid;
    padding: 8px 0 12px;
    gap: 14px;
    justify-items: start;
  }

  form > :global(.tree) {
    width: 100%;
  }

  .parts {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
    padding: 4px;
    border-radius: 10px;
    background: var(--panel);
  }

  .parts button {
    min-height: 44px;
    padding: 0 14px;
    border-radius: 8px;
  }

  .parts [aria-pressed='true'] {
    background: var(--ground);
    font-weight: 600;
  }

  .notice {
    display: grid;
    padding: 14px 16px;
    gap: 12px;
    justify-items: start;
    border-radius: 10px;
    background: var(--panel);
  }

  .notice .secondary-action {
    background: var(--ground);
  }

  p {
    max-width: 68ch;
  }

  .examples {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 4px;
    color: var(--quiet);
    list-style: none;
    overflow-wrap: anywhere;
  }

  @media (max-width: 600px) {
    .parts {
      display: grid;
      width: 100%;
    }

    .parts button {
      text-align: start;
    }
  }
</style>
