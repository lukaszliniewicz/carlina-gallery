<script lang="ts">
  import SourceSelectionEditor from './SourceSelectionEditor.svelte';
  import type { SourceSelectionScope } from './sources';

  let { sourceID, csrfToken }: { sourceID: string; csrfToken: string } = $props();
  let scope = $state<SourceSelectionScope>('general');
  const choices: { value: SourceSelectionScope; label: string }[] = [
    { value: 'general', label: 'Library inclusion' },
    { value: 'embedding', label: 'Semantic search' },
    { value: 'visual_analysis', label: 'AI descriptions' }
  ];
  const editorContext = $derived({ sourceID, csrfToken, scope });
</script>

<section class="source-configuration" aria-label="Folders and processing">
  <header><h3>Folders and processing</h3><p>Choose which folders belong in the gallery, then narrow them separately for semantic search or AI descriptions. Processing exclusions keep photos browsable and preserve existing results.</p></header>
  <div class="scope-switch" aria-label="Folder rule purpose">
    {#each choices as choice (choice.value)}<button type="button" class:chosen={scope === choice.value} aria-pressed={scope === choice.value} onclick={() => { scope = choice.value; }}>{choice.label}</button>{/each}
  </div>
  {#key editorContext}<SourceSelectionEditor sourceID={sourceID} csrfToken={csrfToken} purpose={scope === 'general' ? undefined : scope} />{/key}
</section>

<style>
  .source-configuration { grid-column: 1 / -1; min-width: 0; padding-top: 28px; border-top: 1px solid var(--line); }
  header { display: grid; gap: 16px; max-width: 76ch; padding-bottom: 24px; }
  h3 { margin: 0; color: var(--ink); font-family: var(--font-display, Georgia, serif); font-size: clamp(22px, 2vw, 28px); font-weight: 500; line-height: 1.4; }
  p { margin: 0; color: var(--ink-soft); font-size: 14px; line-height: 1.85; }
  .scope-switch { display: flex; flex-wrap: wrap; gap: 10px; padding-bottom: 24px; }
  button { min-height: 44px; padding: 10px 16px; border: 1px solid var(--line); border-radius: 5px; background: transparent; color: var(--ink-soft); font: inherit; font-size: 13px; cursor: pointer; }
  button.chosen { border-color: var(--purple); color: var(--purple); background: var(--paper); }
  button:focus-visible { outline: 2px solid var(--purple); outline-offset: 3px; }
  @media (max-width: 600px) { .scope-switch { gap: 8px; } button { flex: 1 1 130px; } }
</style>
