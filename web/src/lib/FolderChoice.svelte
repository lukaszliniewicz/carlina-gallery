<!-- Which folders below a source come in, are searched by meaning, and are described by AI. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { APIError } from './auth';
  import { choiceFrom, everything, isSame, mostFolders, rulesFrom, takesAway, type Choice } from './folder-choice';
  import FolderTree from './FolderTree.svelte';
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
  let draft = $state.raw<Choice>(everything);
  /** Everything that is in the gallery, without a choice of its own. */
  let follows = $state(false);
  let byHand = $state(false);
  let busy = $state(false);
  let problem = $state('');
  /** What came of saving. It goes with the next change. */
  let outcome = $state('');
  let leaving = $state<{ photos: number | null }>();

  const id = $props.id();
  const purpose = $derived(part === 'gallery' ? undefined : part);
  const before = $derived(saved?.active_policy ? choiceFrom(saved.active_policy) : everything);
  const working = $derived(saved?.activation?.state === 'queued' || saved?.activation?.state === 'running');
  const changed = $derived(
    saved !== null && (follows ? saved.active_policy !== null : (purpose && !saved.active_policy) || !before || !isSame(before, draft))
  );
  const origin = $derived(source.kind === 'nextcloud_dav' ? { account: source.connector_account_id } : { server: source.root_reference });
  let latest = 0;

  $effect(() => {
    void part;
    untrack(() => void load());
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
    } catch {
      if (turn === latest) problem = t.common.loadProblem;
    }
  }

  function show(present: SourceSelectionState) {
    saved = present;
    const choice = present.active_policy ? choiceFrom(present.active_policy) : (gallery ?? everything);
    draft = choice ?? everything;
    byHand = !choice;
    follows = purpose !== undefined && !present.active_policy;
  }

  async function look() {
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
    }
  }

  function done() {
    outcome = t.folderChoice.saved;
    onchanged();
  }

  async function run(action: () => Promise<void>) {
    if (busy) return;
    busy = true;
    problem = '';
    outcome = '';
    try {
      await action();
    } catch (error) {
      if (error instanceof APIError && error.status === 409) {
        await load();
        problem = t.folderChoice.changedElsewhere;
      } else problem = t.common.saveProblem;
    } finally {
      busy = false;
    }
  }

  const save = (event: SubmitEvent) => {
    event.preventDefault();
    void run(async () => {
      if (draft.folders.size > mostFolders) {
        problem = t.folderChoice.tooManyFolders;
        return;
      }
      if (purpose || (before && !takesAway(before, draft))) return apply();
      const { evaluation } = await previewSourceSelection(source.id, { definition: rulesFrom(draft), samples: [] }, csrfToken);
      if (evaluation.hidden || evaluation.truncated) leaving = { photos: evaluation.truncated ? null : evaluation.hidden };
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
    const { policy } = await createSourceSelectionPolicy(source.id, rulesFrom(draft), csrfToken, fetch, { purpose });
    const result = await activateSourceSelectionPolicy(source.id, policy.id, csrfToken, fetch, { purpose, expectedGeneration });
    if (result.activation && !result.activated) {
      saved = { ...result.state, activation: result.activation };
      return;
    }
    show(result.state);
    done();
  }

  const stop = () => run(async () => {
    show(await cancelSourceSelectionActivation(source.id, saved!.activation!.id, csrfToken));
    outcome = t.folderChoice.stopped;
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
    {#if byHand}
      <div class="notice">
        <p>{t.folderChoice.byHand}</p>
        <button class="secondary-action" type="button" onclick={() => (byHand = false)}>{t.folderChoice.instead}</button>
      </div>
    {:else}
      {#if purpose}
        <label class="choice"><input type="checkbox" bind:checked={follows} disabled={busy} /><span>{t.folderChoice.follow}</span></label>
      {/if}
      {#if !follows}
        <FolderTree {origin} root={source.root_path} {name} {csrfToken} bind:choice={draft} within={gallery} disabled={busy} />
      {/if}
      <div class="actions">
        <button class="primary-action" type="submit" disabled={busy || !changed}>{busy ? t.common.saving : t.common.save}</button>
      </div>
    {/if}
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
    <div class="actions answers">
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

  .answers {
    margin-top: 20px;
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
