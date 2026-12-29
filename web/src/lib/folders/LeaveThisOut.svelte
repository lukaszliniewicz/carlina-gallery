<!-- Asks whether the photos of a folder shall leave the gallery, and says how many these are. -->
<script lang="ts">
  import { untrack } from 'svelte';
  import { goto } from '$app/navigation';
  import { definitionOf, mostRules, without, type Rules } from '../folder-choice';
  import { session } from '../session.svelte';
  import { activateSourceSelectionPolicy, createSourceSelectionPolicy, getSourceSelectionState, previewSourceSelection } from '../sources';
  import { t } from '../text';
  import Dialog from '../ui/Dialog.svelte';
  import { message } from '../ui/message.svelte';
  import { allIn, folderOf, type Folder } from './api';

  let { folder, source, onclose }: { folder: Folder; source: string; onclose: () => void } = $props();

  let photos = $state<number>();
  let problem = $state('');
  let busy = $state(false);
  let before = '';
  let rules: Rules;

  $effect(() => {
    const under = new AbortController();
    untrack(() => count(under.signal)).catch(() => {
      if (!under.signal.aborted) problem = t.common.loadProblem;
    });
    return () => under.abort();
  });

  async function count(signal: AbortSignal) {
    const { active_policy } = await getSourceSelectionState(source, fetch, { signal });
    before = active_policy!.id;
    rules = without(active_policy!, `/${[...folder.path.slice(1), folder].map(({ name }) => name).join('/')}`);
    if (rules.rules.length > mostRules) {
      problem = t.folderChoice.tooManyFolders;
      return;
    }
    const { evaluation } = await previewSourceSelection(source, { definition: definitionOf(rules), samples: [] }, session.current!.csrf_token, fetch, { signal });
    photos = evaluation.hidden;
  }

  /** The next folder above in which something is left. One without photos has no page. */
  async function above() {
    for (const { id } of folder.path.toReversed()) {
      if (allIn(await folderOf(id)) > allIn(folder)) return `/folders/${id}`;
    }
    return '/folders';
  }

  async function leaveOut() {
    if (busy) return;
    busy = true;
    problem = '';
    const token = session.current!.csrf_token;
    const { id, name } = folder;
    try {
      const next = await above();
      const { policy } = await createSourceSelectionPolicy(source, definitionOf(rules), token);
      const { activated } = await activateSourceSelectionPolicy(source, policy.id, token);
      onclose();
      await goto(next);
      if (!activated) return message.say(t.folders.leavesSoon(name));
      message.say(t.folders.leftOut(name), {
        label: t.common.undo,
        run: () => activateSourceSelectionPolicy(source, before, token).then(() => goto(`/folders/${id}`), () => message.say(t.common.saveProblem))
      });
    } catch {
      problem = t.common.saveProblem;
      busy = false;
    }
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

<style>
  .actions {
    margin-top: 20px;
  }
</style>
