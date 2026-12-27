<script lang="ts">
  import type { TimelineQuery } from './gallery';
  import CatalogFilterBar from './CatalogFilterBar.svelte';
  import {
    type CatalogFilter,
    type CatalogFilterLibrary
  } from './catalog-query';
  import {
    prepareTimelineQuery,
    applyCatalogFilterToTimelineValues,
    catalogFilterFromTimelineQuery,
    defaultTimelineFilterValues,
    timelineFilterValuesFromQuery,
    type TimelineFilterValues,
    type TimelineFolderContext
  } from './timeline-query';

  let {
    query,
    context = null,
    albumID = '',
    disabled = false,
    refineOpen = false,
    preferencesEnabled = false,
    libraryPreferencesEnabled = false,
    taxonomyTagsEnabled = false,
    taxonomyLibraries = [],
    onapply,
    onreset,
    onremovecontext,
    onremovealbum = () => {},
    onrefinechange = () => {},
    onrefineclose = () => {}
  }: {
    query: TimelineQuery;
    context?: TimelineFolderContext | null;
    albumID?: string;
    disabled?: boolean;
    refineOpen?: boolean;
    preferencesEnabled?: boolean;
    libraryPreferencesEnabled?: boolean;
    taxonomyTagsEnabled?: boolean;
    taxonomyLibraries?: CatalogFilterLibrary[];
    onapply: (query: TimelineQuery) => void;
    onreset: () => void;
    onremovecontext: () => void;
    onremovealbum?: () => void;
    onrefinechange?: (open: boolean) => void;
    onrefineclose?: () => void;
  } = $props();

  let values = $state<TimelineFilterValues>(defaultTimelineFilterValues());
  let validationMessage = $state('');
  let refinePanel = $state<HTMLElement | null>(null);

  $effect(() => {
    values = timelineFilterValuesFromQuery(query);
    validationMessage = '';
  });

  // The bar displays canonical query values. Source/location edits remain
  // separate until Apply; they must not reset an unfinished text/date edit.
  const catalogFilter = $derived(catalogFilterFromTimelineQuery({ ...query, expression: undefined }));

  function applyCatalogFilter(filter: CatalogFilter) {
    // Applying the visible successor controls deliberately retires an
    // invisible basis-dependent range restored from a legacy query.  The old
    // query remains exact until the person explicitly applies the new bar.
    const nextValues = applyCatalogFilterToTimelineValues(values, filter);
    const prepared = prepareTimelineQuery(nextValues, query.libraryIDs ?? [], context, albumID || undefined);
    if ('error' in prepared) {
      validationMessage = prepared.error;
      onrefinechange(true);
      return;
    }
    validationMessage = '';
    onapply(prepared.query);
  }

  function handleWindowKeydown(event: KeyboardEvent) {
    if (event.key !== 'Escape' || !refineOpen || !refinePanel || !(event.target instanceof Node) || !refinePanel.contains(event.target)) return;
    event.preventDefault();
    onrefinechange(false);
    onrefineclose();
  }

</script>

<svelte:window onkeydown={handleWindowKeydown} />

<div class="timeline-query-bar" class:open={refineOpen} aria-label="Timeline filters">
  {#if refineOpen}
    <section bind:this={refinePanel} id="timeline-refine-panel" class="timeline-refine-panel" aria-label="Refine timeline filters">
      <CatalogFilterBar filter={catalogFilter} showSort={false} {disabled} {preferencesEnabled} {libraryPreferencesEnabled} {taxonomyTagsEnabled} {taxonomyLibraries} albumSelected={Boolean(albumID)} onremovealbum={onremovealbum} onapply={applyCatalogFilter} onreset={onreset} />

      <div class="timeline-query-fields">
        <label>
          <span>Source</span>
          <select bind:value={values.sourceKind} disabled={disabled || context !== null}>
            <option value="">All sources</option>
            <option value="managed">Managed</option>
            <option value="nextcloud_dav">Nextcloud</option>
            <option value="local_readonly">Local read-only</option>
          </select>
        </label>

        <label>
          <span>Location</span>
          <select bind:value={values.location} disabled={disabled}>
            <option value="">All locations</option>
            <option value="present">With visible location</option>
            <option value="absent">Without visible location</option>
          </select>
        </label>
      </div>

      <p class="timeline-query-help">
        Photo text, filename terms and effective capture ranges apply to every result. Capture metadata without a resolvable UTC instant is not included in a capture range.
      </p>

      {#if context}
        <div class="timeline-context" aria-label="Folder context">
          <span>{context.label} · {context.folder === '/' ? 'Source root' : context.folder}</span>
          <button type="button" class="quiet-action" onclick={onremovecontext} disabled={disabled} aria-label="Remove folder context">
            Remove
          </button>
        </div>
      {/if}

      {#if validationMessage}
        <p class="form-message error" role="alert">{validationMessage}</p>
      {/if}
    </section>
  {/if}

</div>

<style>
  .timeline-query-bar {
    display: grid;
    gap: 12px;
    margin: 0;
  }

  .timeline-query-bar.open {
    margin-bottom: 30px;
  }

  .timeline-query-bar :global(.catalog-filter-bar) {
    margin: 0;
  }

  .timeline-refine-panel {
    display: grid;
    gap: 12px;
  }

  .timeline-query-fields {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 10px;
    padding: 0 15px;
  }

  label {
    display: grid;
    min-width: 0;
    gap: 5px;
    color: var(--ink-soft);
    font-size: 10px;
    font-weight: 750;
  }

  select {
    width: 100%;
    min-width: 0;
    min-height: 38px;
    padding: 0 9px;
    border: 1px solid var(--line-strong);
    border-radius: 8px;
    color: var(--ink);
    background: var(--paper-raised);
    font-size: 11px;
  }

  .timeline-query-help {
    margin: -5px 15px 0;
    color: var(--ink-faint);
    font-size: 9px;
    font-weight: 500;
    line-height: 1.35;
  }

  .timeline-context {
    display: flex;
    min-width: 0;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 8px 10px;
    border: 1px solid color-mix(in srgb, var(--purple) 34%, var(--line));
    border-radius: 9px;
    color: var(--purple-deep);
    background: var(--purple-soft);
    font-size: 10px;
    font-weight: 700;
  }

  .timeline-context span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  @media (max-width: 620px) {
    .timeline-query-fields {
      grid-template-columns: 1fr;
    }
  }
</style>
