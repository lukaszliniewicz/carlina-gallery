<!-- Asks whether the photos of a folder shall leave the gallery, and says how many these are. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import { APIError } from '../auth';
  import { definitionOf, mostRules, without, type Rules } from '../folder-choice';
  import { session } from '../session.svelte';
  import {
    activateSourceSelectionPolicy, cancelSourceSelectionActivation, createSourceSelectionPolicy, getSourceSelectionState, previewSourceSelection,
    type SourceSelectionState
  } from '../sources';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { message } from '../ui/message.svelte';
  import { allIn, folderOf, sourceFolders, type Folder, type Subfolder } from './api';

  let { folder, source, onclose }: { folder: Folder; source: string; onclose: () => void } = $props();

  let photos = $state<number>();
  let problem = $state('');
  let busy = $state(false);
  let present: SourceSelectionState;
  let rules: Rules;
  /** Ends when somebody closes the question or leaves the page. */
  const open = new AbortController();

  const otherRules = (error: unknown) => error instanceof APIError && error.status === 409;

  onMount(() => {
    void count();
    return () => open.abort();
  });

  async function count() {
    const { signal } = open;
    photos = undefined;
    try {
      present = await getSourceSelectionState(source, fetch, { signal });
      rules = without(present.active_policy!, `/${[...folder.path.slice(1), folder].map(({ name }) => name).join('/')}`);
      if (rules.rules.length > mostRules) {
        problem = t.folderChoice.tooManyFolders;
        return;
      }
      const { evaluation } = await previewSourceSelection(source, { definition: definitionOf(rules), samples: [] }, session.current!.csrf_token, fetch, { signal });
      photos = evaluation.hidden;
    } catch {
      if (!signal.aborted) problem = t.common.loadProblem;
    }
  }

  /** The next folder above in which there is more than this. One without photos has no page, so this goes down from the top. */
  async function above() {
    const { signal } = open;
    let page = '/folders';
    try {
      const [here, sources] = await Promise.all([folderOf(folder.id, signal), sourceFolders(signal)]);
      const leaving = allIn(here);
      let folders: Subfolder[] = sources;
      for (const { id } of folder.path) {
        if (!folders.some((one) => one.id === id && one.photos > leaving)) break;
        page = `/folders/${id}`;
        ({ folders } = await folderOf(id, signal));
      }
    } catch {
      // The last one that was there will do.
    }
    return page;
  }

  async function leaveOut() {
    if (busy) return;
    busy = true;
    problem = '';
    const token = session.current!.csrf_token;
    const { id, name } = folder;
    const [from, before, generation] = [source, present.active_policy!.id, present.selection_generation];
    try {
      // The way back is there as soon as the photos leave, so where to go has to be known before.
      const [{ policy }, next] = await Promise.all([createSourceSelectionPolicy(from, definitionOf(rules), token), above()]);
      if (open.signal.aborted) return; // Nothing has happened yet.
      const { activated, activation } = await activateSourceSelectionPolicy(from, policy.id, token, fetch, { expectedGeneration: generation });
      const work = !activated && (activation?.state === 'queued' || activation?.state === 'running') ? activation.id : undefined;
      if (!open.signal.aborted) {
        onclose();
        await goto(next);
      }
      message.say(work ? t.folders.leavesSoon(name) : t.folders.leftOut(name), {
        label: t.common.undo,
        run: () => void letIn(from, before, { id: policy.id, generation: generation + 1 }, work, token).then(
          (is) => (is === 'back' ? goto(`/folders/${id}`) : message.say(is === 'soon' ? t.folders.returnsSoon(name) : t.folders.othersSince)),
          (error: unknown) => message.say(otherRules(error) ? t.folders.othersSince : t.common.saveProblem)
        )
      });
    } catch (error) {
      if (open.signal.aborted) return;
      if (otherRules(error)) {
        await count();
        problem ||= t.folders.othersMeanwhile;
      } else problem = t.common.saveProblem;
      busy = false;
    }
  }

  /**
   * Puts the rules from before into effect again, unless somebody has changed them since. The same rules have the same ID
   * whenever somebody chooses them. The generation counts how often they were changed, so it says whether they are still these.
   */
  async function letIn(
    from: string, before: string, after: { id: string; generation: number }, work: string | undefined, token: string
  ): Promise<'back' | 'soon' | 'changed'> {
    let now: SourceSelectionState | undefined;
    if (work) {
      try {
        now = await cancelSourceSelectionActivation(from, work, token);
      } catch (error) {
        if (!otherRules(error)) throw error; // Otherwise it is over by now.
      }
    }
    now ??= await getSourceSelectionState(from);
    if (now.active_policy?.id === before) return 'back';
    if (now.active_policy?.id !== after.id || now.selection_generation !== after.generation) return 'changed';
    const { activated } = await activateSourceSelectionPolicy(from, before, token, fetch, { expectedGeneration: after.generation });
    return activated ? 'back' : 'soon';
  }
</script>

<Dialog title={t.folders.leaveOutQuestion(folder.name)} {onclose}>
  {#if photos !== undefined}<p>{t.folders.leaveOutHelp(photos)}</p>
  {:else if !problem}<p role="status">{t.folders.counting}</p>{/if}
  {#if problem}<p role="alert">{problem}</p>{/if}
  <div class="actions">
    <button class="primary-action" type="button" disabled={busy || photos === undefined} onclick={leaveOut}>{t.folders.leaveItOut}</button>
    <button class="quiet-action" type="button" onclick={onclose}>{t.common.cancel}</button>
  </div>
</Dialog>
