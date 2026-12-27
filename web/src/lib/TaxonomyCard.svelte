<script lang="ts">
  import { onMount } from 'svelte';
  import {
    getTaxonomy,
    taxonomyTagErrorMessage,
    updateTaxonomy,
    type TaxonomyCommand,
    type TaxonomyNode,
    type TaxonomyStatus
  } from './taxonomy-tags';

  let {
    libraryID,
    libraryName,
    csrfToken,
    enabled = true
  }: {
    libraryID: string;
    libraryName: string;
    csrfToken: string;
    enabled?: boolean;
  } = $props();

  type Editor =
    | { kind: 'create'; parentID: string; label: string }
    | { kind: 'rename'; nodeID: string; label: string }
    | { kind: 'move'; nodeID: string; parentID: string }
    | null;

  let status = $state<TaxonomyStatus | null>(null);
  let loadState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let actionState = $state<'idle' | 'saving'>('idle');
  let message = $state('');
  let errorMessage = $state('');
  let editor = $state<Editor>(null);
  let requestController: AbortController | null = null;
  let requestGeneration = 0;

  const roots = $derived(status?.nodes.filter((node) => node.parent_id == null) ?? []);

  onMount(() => {
    if (enabled) void load();
    return () => {
      requestGeneration += 1;
      requestController?.abort();
    };
  });

  function nodeChildren(parentID: string | null) {
    return (status?.nodes ?? []).filter((node) => (node.parent_id ?? null) === parentID).sort((left, right) => left.label.localeCompare(right.label));
  }

  function flattenedNodes() {
    const result: Array<{ node: TaxonomyNode; depth: number }> = [];
    const visit = (parentID: string | null, depth: number) => {
      for (const node of nodeChildren(parentID)) {
        result.push({ node, depth });
        visit(node.id, depth + 1);
      }
    };
    visit(null, 0);
    return result;
  }

  function descendants(nodeID: string) {
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const result = new Set<string>();
    const visit = (parentID: string) => {
      for (const child of nodeChildren(parentID)) {
        result.add(child.id);
        visit(child.id);
      }
    };
    visit(nodeID);
    return result;
  }

  function moveParents(nodeID: string) {
    const moving = status?.nodes.find((node) => node.id === nodeID);
    if (!moving) return [];
    const excluded = descendants(nodeID);
    excluded.add(nodeID);
    return (status?.nodes ?? []).filter((node) => !node.deprecated && !excluded.has(node.id) && node.cardinality === moving.cardinality);
  }

  async function load() {
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    const generation = ++requestGeneration;
    loadState = 'loading';
    errorMessage = '';
    try {
      const next = await getTaxonomy(libraryID, fetch, controller.signal);
      if (controller.signal.aborted || generation !== requestGeneration) return;
      status = next;
      loadState = 'ready';
      editor = null;
    } catch (error) {
      if (controller.signal.aborted || generation !== requestGeneration) return;
      loadState = 'error';
      errorMessage = taxonomyTagErrorMessage(error);
    } finally {
      if (requestController === controller) requestController = null;
    }
  }

  function beginCreate(parentID: string) {
    editor = { kind: 'create', parentID, label: '' };
    message = '';
    errorMessage = '';
  }

  function beginRename(node: TaxonomyNode) {
    editor = { kind: 'rename', nodeID: node.id, label: node.label };
    message = '';
    errorMessage = '';
  }

  function beginMove(node: TaxonomyNode) {
    editor = { kind: 'move', nodeID: node.id, parentID: node.parent_id ?? '' };
    message = '';
    errorMessage = '';
  }

  function cancelEditor() { editor = null; }

  async function submitEditor(event: SubmitEvent) {
    event.preventDefault();
    if (!status || !editor || actionState === 'saving') return;
    let command: TaxonomyCommand;
    if (editor.kind === 'create') {
      command = { operation: 'create', expected_generation: status.generation, parent_node_id: editor.parentID, label: editor.label.trim() };
    } else if (editor.kind === 'rename') {
      command = { operation: 'rename', expected_generation: status.generation, node_id: editor.nodeID, label: editor.label.trim() };
    } else {
      command = { operation: 'move', expected_generation: status.generation, node_id: editor.nodeID, parent_node_id: editor.parentID };
    }
    await mutate(command);
  }

  async function toggleDeprecated(node: TaxonomyNode) {
    if (!status || actionState === 'saving') return;
    const verb = node.deprecated ? 'reactivate' : 'deprecate';
    if (!confirm(`${verb === 'deprecate' ? 'Deprecate' : 'Reactivate'} “${node.label}”?`)) return;
    await mutate({ operation: verb, expected_generation: status.generation, node_id: node.id });
  }

  async function restore(versionID: string) {
    if (!status || actionState === 'saving') return;
    if (!confirm('Restore this historical taxonomy version as the current version?')) return;
    await mutate({ operation: 'restore', expected_generation: status.generation, restore_version_id: versionID });
  }

  async function mutate(command: TaxonomyCommand) {
    if (!status) return;
    actionState = 'saving';
    message = '';
    errorMessage = '';
    try {
      status = await updateTaxonomy(libraryID, command, csrfToken);
      editor = null;
      message = 'Taxonomy saved. The current generation is authoritative.';
    } catch (error) {
      if (error instanceof Error && 'status' in error && (error as { status?: number }).status === 409) {
        errorMessage = 'This taxonomy changed elsewhere. Reloading the authoritative generation…';
        await load();
      } else {
        errorMessage = taxonomyTagErrorMessage(error);
      }
    } finally {
      actionState = 'idle';
    }
  }
</script>

{#if enabled}
  <article class="settings-card taxonomy-card" aria-labelledby={`taxonomy-title-${libraryID}`}>
    <header class="taxonomy-heading">
      <h2 id={`taxonomy-title-${libraryID}`}>{libraryName} taxonomy</h2>
      <button class="secondary-action" type="button" onclick={() => void load()} disabled={loadState === 'loading' || actionState === 'saving'}>Refresh</button>
    </header>
    <p class="settings-note">Organize this library’s five facets. Changes are versioned and never silently overwrite history. Moves preserve the node’s single- or multiple-value cardinality.</p>
    {#if message}<p class="taxonomy-status" role="status" aria-live="polite">{message}</p>{/if}
    {#if errorMessage}<p class="taxonomy-status error" role="alert">{errorMessage}</p>{/if}
    {#if loadState === 'loading'}
      <p class="settings-note" role="status">Loading taxonomy…</p>
    {:else if loadState === 'error'}
      <p class="taxonomy-status error" role="alert">{errorMessage || 'Taxonomy could not be loaded.'} <button class="quiet-action" type="button" onclick={() => void load()}>Try again</button></p>
    {:else if status}
      <div class="taxonomy-generation" aria-label="Taxonomy version status">Generation {status.generation}</div>
      <div class="taxonomy-tree">
        {#each roots as root (root.id)}
          <section class="taxonomy-facet" aria-labelledby={`facet-${root.id}`}>
            <h3 id={`facet-${root.id}`}>{root.label}{root.deprecated ? ' · deprecated' : ''}</h3>
            <button class="quiet-action taxonomy-add-root" type="button" onclick={() => beginCreate(root.id)} disabled={root.deprecated || actionState === 'saving'}>Add child</button>
            {#each flattenedNodes().filter((entry) => entry.node.id === root.id || entry.node.parent_id === root.id || descendants(root.id).has(entry.node.id)) as entry (entry.node.id)}
              {#if entry.node.id !== root.id}
                <div class:deprecated={entry.node.deprecated} class="taxonomy-node" style={`--taxonomy-depth: ${Math.min(entry.depth, 12)}`}>
                  <div class="taxonomy-node-label"><strong>{entry.node.label}</strong><span>{entry.node.deprecated ? 'Deprecated' : entry.node.slug}</span></div>
                  <div class="taxonomy-node-actions" aria-label={`Actions for ${entry.node.label}`}>
                    <button class="quiet-action" type="button" onclick={() => beginCreate(entry.node.id)} disabled={entry.node.deprecated || actionState === 'saving'}>Add child</button>
                    <button class="quiet-action" type="button" onclick={() => beginRename(entry.node)} disabled={actionState === 'saving'}>Rename</button>
                    <button class="quiet-action" type="button" onclick={() => beginMove(entry.node)} disabled={actionState === 'saving'}>Move</button>
                    <button class="quiet-action" type="button" onclick={() => void toggleDeprecated(entry.node)} disabled={actionState === 'saving'}>{entry.node.deprecated ? 'Reactivate' : 'Deprecate'}</button>
                  </div>
                </div>
              {/if}
            {/each}
          </section>
        {/each}
      </div>

      {#if editor}
        <form class="taxonomy-editor" aria-label="Edit taxonomy" onsubmit={submitEditor}>
          <h3>{editor.kind === 'create' ? 'Add child' : editor.kind === 'rename' ? 'Rename node' : 'Move node'}</h3>
          {#if editor.kind !== 'move'}
            <label><span>Safe label</span><input bind:value={editor.label} maxlength="160" required autocomplete="off" /></label>
          {:else}
            <label><span>Active parent</span><select bind:value={editor.parentID} required>
              <option value="" disabled>Select a parent</option>
              {#each moveParents(editor.nodeID) as parent (parent.id)}<option value={parent.id}>{parent.label}</option>{/each}
            </select></label>
          {/if}
          <div class="taxonomy-editor-actions"><button class="primary-action" type="submit" disabled={actionState === 'saving'}>{actionState === 'saving' ? 'Saving…' : 'Save change'}</button><button class="quiet-action" type="button" onclick={cancelEditor} disabled={actionState === 'saving'}>Cancel</button></div>
        </form>
      {/if}

      {#if status.history.length}
        <details class="taxonomy-history"><summary>Version history ({status.history.length})</summary><ol>
          {#each status.history as entry (entry.version_id)}
            <li><span>{entry.operation} · Generation {entry.generation} · {entry.created_by}</span><button class="quiet-action" type="button" onclick={() => void restore(entry.version_id)} disabled={actionState === 'saving'}>Restore</button></li>
          {/each}
        </ol></details>
      {/if}
    {/if}
  </article>
{/if}

<style>
  .taxonomy-card { display: grid; gap: 10px; }
  .taxonomy-heading { display: flex; align-items: start; justify-content: space-between; gap: 12px; }
  .taxonomy-heading h2, .taxonomy-facet h3, .taxonomy-editor h3 { margin: 0; color: var(--ink); }
  .taxonomy-heading h2 { font-size: 15px; }
  .taxonomy-facet { display: grid; gap: 5px; padding: 10px 0; border-top: 1px solid var(--line); }
  .taxonomy-facet h3 { font-size: 12px; }
  .taxonomy-add-root { justify-self: start; }
  .taxonomy-node { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 7px; align-items: center; padding: 6px 0 6px calc(var(--taxonomy-depth) * 13px); border-top: 1px solid color-mix(in srgb, var(--line) 60%, transparent); }
  .taxonomy-node.deprecated { opacity: .62; }
  .taxonomy-node-label { display: grid; min-width: 0; gap: 2px; }
  .taxonomy-node-label strong { overflow-wrap: anywhere; color: var(--ink); font-size: 11px; }
  .taxonomy-node-label span, .taxonomy-generation { color: var(--ink-muted); font-size: 10px; }
  .taxonomy-node-actions { display: flex; flex-wrap: wrap; justify-content: end; gap: 3px; }
  .taxonomy-node-actions button, .taxonomy-add-root, .taxonomy-history button { min-height: 26px; padding: 0 7px; font-size: 9px; }
  .taxonomy-editor { display: grid; gap: 8px; padding: 10px; border: 1px solid var(--line-strong); border-radius: 9px; background: var(--paper-raised); }
  .taxonomy-editor label { display: grid; gap: 4px; color: var(--ink-soft); font-size: 10px; font-weight: 700; }
  .taxonomy-editor input, .taxonomy-editor select { min-height: 31px; padding: 0 7px; border: 1px solid var(--line-strong); border-radius: 6px; color: var(--ink); background: var(--paper); font: inherit; }
  .taxonomy-editor-actions { display: flex; gap: 7px; }
  .taxonomy-editor-actions button { min-height: 30px; padding: 0 9px; font-size: 10px; }
  .taxonomy-status { margin: 0; color: var(--ink-soft); font-size: 10px; }
  .taxonomy-status.error { color: var(--danger, #8b3d36); }
  .taxonomy-history { border-top: 1px solid var(--line); padding-top: 8px; font-size: 10px; }
  .taxonomy-history summary { cursor: pointer; color: var(--ink); font-weight: 750; }
  .taxonomy-history ol { display: grid; gap: 5px; margin: 8px 0 0; padding: 0; list-style: none; }
  .taxonomy-history li { display: flex; justify-content: space-between; align-items: center; gap: 8px; border-top: 1px solid var(--line); padding-top: 5px; }
  .taxonomy-history li span { color: var(--ink-muted); overflow-wrap: anywhere; }
  @media (max-width: 760px) { .taxonomy-node { grid-template-columns: 1fr; } .taxonomy-node-actions { justify-content: start; } }
</style>
