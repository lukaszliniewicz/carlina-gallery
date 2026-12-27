<script lang="ts">
  import { sourceIntakeMessage } from './source-intake-activity';
  import type { SourceIntakeActivityState } from './sources';

  let { state, hasPhotographs = false, onrefresh, refreshDisabled = false, clearsSelection = false }: {
    state: SourceIntakeActivityState | 'unavailable';
    hasPhotographs?: boolean;
    onrefresh?: () => void;
    refreshDisabled?: boolean;
    clearsSelection?: boolean;
  } = $props();

  const title = $derived(
    state === 'discovery' ? 'Discovering photographs'
    : state === 'discovered_not_started' ? 'Preparing source intake'
    : state === 'caching' ? 'Preparing photographs'
    : state === 'inspecting' ? 'Inspecting photographs'
    : state === 'partial_ready' ? 'More photographs are being prepared'
    : state === 'complete' ? 'Source intake complete'
    : state === 'failed' ? 'Source intake needs attention'
    : state === 'reauthorization_required' ? 'Source authorization needed'
    : state === 'limited' ? 'Source activity unavailable'
    : 'Source activity unavailable'
  );
</script>

{#if state !== 'no_source' && state !== 'complete'}
  <section class="source-intake-activity" aria-live="polite" aria-label="Source intake activity" data-state={state}>
    <span aria-hidden="true">✣</span>
    <div class="activity-copy"><strong>{title}</strong><p>{sourceIntakeMessage(state, hasPhotographs)}</p></div>
    {#if hasPhotographs && onrefresh}
      <div class="activity-actions">
        <button class="secondary-action" type="button" disabled={refreshDisabled} onclick={onrefresh}>Refresh photographs</button>
        {#if clearsSelection}<p>Refreshing clears your selection.</p>{/if}
      </div>
    {/if}
  </section>
{/if}

<style>
  .source-intake-activity {
    display: flex;
    gap: 0.7rem;
    align-items: flex-start;
    margin: 0 0 1rem;
    padding: 0.8rem 0.95rem;
    border: 1px solid var(--line, #3c353e);
    border-radius: 0.8rem;
    color: var(--ink, #252127);
    background: color-mix(in srgb, var(--paper-raised, #fbf8f2) 88%, var(--purple-soft, #e3d8e6));
  }
  .source-intake-activity > span { color: var(--purple, #70507d); line-height: 1.4; }
  .activity-copy { flex: 1; min-width: 0; }
  .activity-actions { flex-shrink: 0; text-align: right; }
  .activity-actions button { margin: 0; }
  .source-intake-activity strong { display: block; }
  .source-intake-activity p { margin: 0.15rem 0 0; color: var(--ink-soft, #6f686f); font-size: 0.9rem; }
  .source-intake-activity[data-state='failed'], .source-intake-activity[data-state='reauthorization_required'] { border-color: var(--danger, #c26b6b); }
  @media (max-width: 640px) {
    .source-intake-activity { flex-wrap: wrap; }
    .activity-actions { flex-basis: calc(100% - 1.6rem); margin-left: 1.6rem; text-align: left; }
  }
</style>
