<script lang="ts">
  import {
    getTaxonomy,
    taxonomyDisplayPath,
    type TaxonomyNode,
    type TaxonomyStatus
  } from './taxonomy-tags';
  import {
    CATALOG_SORTS,
    catalogFilterFromInput,
    catalogFilterInputFromFilter,
    type CatalogFilter,
    type CatalogFilterLibrary,
    type CatalogFilterInput,
    type CatalogSort,
    MAX_TAG_PREDICATES,
    normalizeCatalogFilter
  } from './catalog-query';

  let {
    filter = {},
    disabled = false,
    showSort = true,
    tagPickerOnly = false,
    preferencesEnabled = false,
    libraryPreferencesEnabled = false,
    taxonomyTagsEnabled = false,
    taxonomyLibraries = [],
    albumSelected = false,
    onapply,
    onreset,
    onremovealbum = () => {}
  }: {
    filter?: CatalogFilter;
    disabled?: boolean;
    showSort?: boolean;
    tagPickerOnly?: boolean;
    preferencesEnabled?: boolean;
    libraryPreferencesEnabled?: boolean;
    taxonomyTagsEnabled?: boolean;
    taxonomyLibraries?: CatalogFilterLibrary[];
    albumSelected?: boolean;
    onapply: (filter: CatalogFilter) => void;
    onreset: () => void;
    onremovealbum?: () => void;
  } = $props();

  let input = $state<CatalogFilterInput>(catalogFilterInputFromFilter({}));
  let validationMessage = $state('');
  let taxonomyOpen = $state(false);
  let taxonomyLoadState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let taxonomyError = $state('');
  let taxonomyStates = $state<Record<string, TaxonomyStatus>>({});
  let taxonomyLibraryID = $state('');
  let taxonomyMode = $state<'exact' | 'branch'>('exact');
  let taxonomySource = $state<'user' | 'model'>('user');
  let taxonomyNodeID = $state('');

  const safeTaxonomyLibraries = $derived(
    taxonomyLibraries
      .filter((library) => isUUID(library.library_id) && isSafeLibraryName(library.library_name))
      .filter((library, index, all) => all.findIndex((candidate) => candidate.library_id.toLowerCase() === library.library_id.toLowerCase()) === index)
      .sort((left, right) => left.library_name.localeCompare(right.library_name, undefined, { sensitivity: 'base' }))
  );
  const taxonomyChips = $derived(buildTaxonomyChips(filter, taxonomyStates, safeTaxonomyLibraries));
  const selectedLibraryHasPredicates = $derived(predicateLibraryIDs(filter, taxonomyStates));
  const selectedLibraryID = $derived(
    taxonomyLibraryID || (selectedLibraryHasPredicates.length === 1 ? selectedLibraryHasPredicates[0] : safeTaxonomyLibraries[0]?.library_id.toLowerCase() ?? '')
  );
  const selectedTaxonomyNodes = $derived(
    (taxonomyStates[selectedLibraryID]?.nodes ?? [])
      .slice()
      .sort((left, right) => left.label.localeCompare(right.label, undefined, { sensitivity: 'base' }))
  );
  const taxonomySelectionBlocked = $derived(
    taxonomyChips.some((chip) => chip.nodeID === undefined) || (selectedLibraryHasPredicates.length > 1)
  );

  $effect(() => {
    input = catalogFilterInputFromFilter(filter);
    validationMessage = '';
  });

  $effect(() => {
    // Opening Refine with an existing filter should resolve its label even
    // when the chooser stays collapsed. Unused taxonomies remain lazy.
    if (taxonomyTagsEnabled && safeTaxonomyLibraries.length > 0 && taxonomyLoadState === 'idle' && taxonomyChips.length > 0) void loadTaxonomies();
  });

  function submit(event: Event) {
    event.preventDefault();
    const normalized = catalogFilterFromInput(input);
    if ('error' in normalized) {
      validationMessage = normalized.error;
      return;
    }
    validationMessage = '';
    onapply(normalized.filter);
  }

  function reset() {
    validationMessage = '';
    onreset();
  }

  function applyTagFilter(next: CatalogFilter) {
    const normalized = normalizeCatalogFilter(next);
    if ('error' in normalized) {
      validationMessage = normalized.error;
      return;
    }
    validationMessage = '';
    onapply(normalized.filter);
  }

  async function toggleTaxonomyPicker() {
    if (disabled || !taxonomyTagsEnabled || safeTaxonomyLibraries.length === 0) return;
    taxonomyOpen = !taxonomyOpen;
    if (taxonomyOpen && taxonomyLoadState === 'idle') await loadTaxonomies();
  }

  async function loadTaxonomies() {
    taxonomyLoadState = 'loading';
    taxonomyError = '';
    const results = await Promise.allSettled(safeTaxonomyLibraries.map((library) => getTaxonomy(library.library_id)));
    const next: Record<string, TaxonomyStatus> = {};
    for (let index = 0; index < results.length; index += 1) {
      const result = results[index];
      if (result.status === 'fulfilled') next[safeTaxonomyLibraries[index].library_id.toLowerCase()] = result.value;
    }
    taxonomyStates = next;
    taxonomyLoadState = Object.keys(next).length > 0 ? 'ready' : 'error';
    if (taxonomyLoadState === 'error') taxonomyError = 'No authorized taxonomy could be loaded. Try again.';
    const predicateLibraries = predicateLibraryIDs(filter, next);
    if (predicateLibraries.length === 1) taxonomyLibraryID = predicateLibraries[0];
    else if (!taxonomyLibraryID) taxonomyLibraryID = safeTaxonomyLibraries[0]?.library_id.toLowerCase() ?? '';
  }

  function selectTaxonomyLibrary(value: string) {
    const normalized = value.toLowerCase();
    if (!canUseLibrary(normalized)) return;
    taxonomyLibraryID = normalized;
    taxonomyNodeID = '';
  }

  function addTaxonomyFilter() {
    const libraryID = selectedLibraryID;
    const node = selectedTaxonomyNodes.find((candidate) => candidate.id === taxonomyNodeID);
    if (!libraryID || !node) return;
    if (taxonomySelectionBlocked) {
      taxonomyError = 'Remove the unavailable tag filter before adding another tag.';
      return;
    }
    const predicateLibraries = selectedLibraryHasPredicates;
    if (predicateLibraries.length > 0 && (predicateLibraries.length !== 1 || predicateLibraries[0] !== libraryID)) {
      taxonomyError = 'Tag filters are combined within one library. Remove the current filter before choosing another library.';
      return;
    }
    const next: CatalogFilter = {
      ...filter,
      tagIDs: taxonomySource === 'user' && taxonomyMode === 'exact' ? [...(filter.tagIDs ?? []), node.id] : filter.tagIDs,
      tagBranchIDs: taxonomySource === 'user' && taxonomyMode === 'branch' ? [...(filter.tagBranchIDs ?? []), node.id] : filter.tagBranchIDs,
      analysisTagIDs: taxonomySource === 'model' && taxonomyMode === 'exact' ? [...(filter.analysisTagIDs ?? []), node.id] : filter.analysisTagIDs,
      analysisTagBranchIDs: taxonomySource === 'model' && taxonomyMode === 'branch' ? [...(filter.analysisTagBranchIDs ?? []), node.id] : filter.analysisTagBranchIDs
    };
    applyTagFilter(next);
    taxonomyNodeID = '';
    taxonomyError = '';
  }

  function removeTaxonomyFilter(source: 'user' | 'model', mode: 'exact' | 'branch', nodeID: string) {
    const next: CatalogFilter = {
      ...filter,
      tagIDs: source === 'user' && mode === 'exact' ? (filter.tagIDs ?? []).filter((id) => id !== nodeID) : filter.tagIDs,
      tagBranchIDs: source === 'user' && mode === 'branch' ? (filter.tagBranchIDs ?? []).filter((id) => id !== nodeID) : filter.tagBranchIDs,
      analysisTagIDs: source === 'model' && mode === 'exact' ? (filter.analysisTagIDs ?? []).filter((id) => id !== nodeID) : filter.analysisTagIDs,
      analysisTagBranchIDs: source === 'model' && mode === 'branch' ? (filter.analysisTagBranchIDs ?? []).filter((id) => id !== nodeID) : filter.analysisTagBranchIDs
    };
    applyTagFilter(next);
  }

  function canUseLibrary(libraryID: string) {
    return selectedLibraryHasPredicates.length === 0 || (selectedLibraryHasPredicates.length === 1 && selectedLibraryHasPredicates[0] === libraryID);
  }

  function handleKeydown(event: KeyboardEvent) {
    if (event.key !== 'Enter') return;
    event.preventDefault();
    submit(event);
  }

  function sortLabel(sort: CatalogSort) {
    return {
      capture_newest: 'Captured — newest first',
      capture_oldest: 'Captured — oldest first',
      import_newest: 'Added — newest first',
      import_oldest: 'Added — oldest first',
      filename_ascending: 'Filename — A to Z'
    }[sort];
  }

  function nodeLabel(node: TaxonomyNode, nodes: TaxonomyNode[] = []) {
    const displayPath = taxonomyDisplayPath(node, nodes);
    return `${displayPath}${node.deprecated ? ' (deprecated)' : ''}`;
  }

  type TaxonomyChip = {
    source: 'user' | 'model';
    mode: 'exact' | 'branch';
    rawID: string;
    nodeID?: string;
    label: string;
    libraryName: string;
  };

  function buildTaxonomyChips(
    currentFilter: CatalogFilter | undefined,
    states: Record<string, TaxonomyStatus>,
    libraries: CatalogFilterLibrary[]
  ): TaxonomyChip[] {
    const find = (rawID: string) => {
      const nodeID = rawID.toLowerCase();
      for (const library of libraries) {
        const status = states[library.library_id.toLowerCase()];
        const node = status?.nodes.find((candidate) => candidate.id === nodeID);
        if (node) return { nodeID, node, library, status };
      }
      return undefined;
    };
    const chips: TaxonomyChip[] = [];
    for (const source of ['user', 'model'] as const) {
      const exact = source === 'user' ? currentFilter?.tagIDs : currentFilter?.analysisTagIDs;
      const branch = source === 'user' ? currentFilter?.tagBranchIDs : currentFilter?.analysisTagBranchIDs;
      for (const [mode, ids] of [['exact', exact], ['branch', branch]] as const) {
        for (const rawID of ids ?? []) {
          const match = find(rawID);
          const loading = taxonomyLoadState === 'idle' || taxonomyLoadState === 'loading';
          chips.push({ source, mode, rawID, nodeID: match?.nodeID, label: match ? nodeLabel(match.node, match.status.nodes) : loading ? 'Loading tag' : 'Unavailable tag filter', libraryName: match?.library.library_name ?? (loading ? 'Loading library' : 'Unavailable library') });
        }
      }
    }
    return chips;
  }

  function predicateLibraryIDs(currentFilter: CatalogFilter | undefined, states: Record<string, TaxonomyStatus>): string[] {
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const found = new Set<string>();
    for (const library of safeTaxonomyLibraries) {
      const ids = new Set(states[library.library_id.toLowerCase()]?.nodes.map((node) => node.id) ?? []);
      if ([...(currentFilter?.tagIDs ?? []), ...(currentFilter?.tagBranchIDs ?? []), ...(currentFilter?.analysisTagIDs ?? []), ...(currentFilter?.analysisTagBranchIDs ?? [])].some((id) => ids.has(id.toLowerCase()))) {
        found.add(library.library_id.toLowerCase());
      }
    }
    return [...found];
  }

  function isUUID(value: unknown): value is string {
    return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
  }

  function isSafeLibraryName(value: unknown): value is string {
    return typeof value === 'string' && value.length > 0 && value.length <= 160 && !/[\u0000-\u001f\u007f]/u.test(value);
  }

</script>

<div class="catalog-filter-bar" role="group" aria-label="Catalog filters">
  {#if albumSelected}
    <div class="catalog-album-chip" aria-label="Selected album filter">
      <span>Selected album</span>
      <button type="button" class="quiet-action" onclick={onremovealbum} aria-label="Remove selected album" disabled={disabled}>Remove</button>
    </div>
  {/if}

  {#if !tagPickerOnly}<div class="catalog-filter-fields">
    <label class="catalog-filter-search">
      <span>Search photos</span>
      <input
        bind:value={input.text}
        type="search"
        maxlength="256"
        autocomplete="off"
        placeholder="Descriptions, visible text, tags or filenames"
        disabled={disabled}
        aria-describedby="catalog-filter-help"
        onkeydown={handleKeydown}
      />
    </label>

    <label>
      <span>Captured from</span>
      <input bind:value={input.captureAfter} type="datetime-local" disabled={disabled} aria-describedby="catalog-filter-help" onkeydown={handleKeydown} />
    </label>

    <label>
      <span>Captured before</span>
      <input bind:value={input.captureBefore} type="datetime-local" disabled={disabled} aria-describedby="catalog-filter-help" onkeydown={handleKeydown} />
    </label>

    {#if showSort}
      <label>
        <span>Sort</span>
        <select bind:value={input.sort} disabled={disabled} onkeydown={handleKeydown}>
          {#each CATALOG_SORTS as sort (sort)}
            <option value={sort}>{sortLabel(sort)}</option>
          {/each}
        </select>
      </label>
    {/if}

    {#if preferencesEnabled}
      <label class="catalog-filter-check">
        <span>Favourite</span>
        <span class="catalog-filter-check-control"><input bind:checked={input.favorite} type="checkbox" disabled={disabled} onkeydown={handleKeydown} /> <span>Only favourites</span></span>
      </label>
      <label>
        <span>Rating</span>
        <select bind:value={input.ratingMin} disabled={disabled} onkeydown={handleKeydown}>
          <option value="">Any rating</option>
          {#each [1, 2, 3, 4, 5] as rating (rating)}
            <option value={String(rating)}>{rating}+ stars</option>
          {/each}
        </select>
      </label>
    {/if}
    {#if libraryPreferencesEnabled}
      <label class="catalog-filter-check">
        <span>Library favourite</span>
        <span class="catalog-filter-check-control"><input bind:checked={input.libraryFavorite} type="checkbox" disabled={disabled} onkeydown={handleKeydown} /> <span>Only library favourites</span></span>
      </label>
      <label>
        <span>Library rating</span>
        <select bind:value={input.libraryRatingMin} disabled={disabled} onkeydown={handleKeydown}>
          <option value="">Any library rating</option>
          {#each [1, 2, 3, 4, 5] as rating (rating)}
            <option value={String(rating)}>{rating}+ stars</option>
          {/each}
        </select>
      </label>
    {/if}
  </div>{/if}

  {#if taxonomyChips.length > 0 || (taxonomyTagsEnabled && taxonomyLibraries.length > 0)}
    <section class="catalog-tag-filters" aria-labelledby="catalog-tag-filters-title">
      {#if taxonomyTagsEnabled && taxonomyLibraries.length > 0}
        <div class="catalog-tag-heading">
          <div>
            <span id="catalog-tag-filters-title" class="catalog-filter-label">Tag filters</span>
            <p class="catalog-filter-help">Exact and descendant matches are combined within one authorized library. Choose your tags or currently visible AI tags.</p>
          </div>
          <button class="secondary-action" type="button" onclick={() => void toggleTaxonomyPicker()} disabled={disabled || safeTaxonomyLibraries.length === 0} aria-expanded={taxonomyOpen} aria-controls="catalog-tag-picker">
            {taxonomyOpen ? 'Hide tag picker' : 'Choose tags'}
          </button>
        </div>
      {:else}
        <span id="catalog-tag-filters-title" class="catalog-filter-label">Tag filters</span>
        <p class="catalog-filter-help">Tag choices are unavailable on this installation. Remove an unavailable filter to return to the unfiltered catalogue.</p>
      {/if}

      {#if taxonomyChips.length}
        <ul class="catalog-tag-chips" aria-label="Active tag filters">
          {#each taxonomyChips as chip (chip.source + chip.mode + chip.rawID)}
            <li class:unavailable={chip.nodeID === undefined}>
              <span>{chip.source === 'model' ? 'AI' : 'Your tag'} · {chip.label} · {chip.libraryName} · {chip.mode === 'exact' ? 'exact' : 'branch'}</span>
              {#if chip.nodeID}
                <button type="button" class="quiet-action" onclick={() => removeTaxonomyFilter(chip.source, chip.mode, chip.rawID)} aria-label={`Remove ${chip.source === 'model' ? 'AI' : 'your'} ${chip.label} ${chip.mode} tag filter`}>Remove</button>
              {:else}
                <button type="button" class="quiet-action" onclick={() => removeTaxonomyFilter(chip.source, chip.mode, chip.rawID)} aria-label="Remove unavailable tag filter">Remove</button>
              {/if}
            </li>
          {/each}
        </ul>
      {/if}

      {#if taxonomyTagsEnabled && taxonomyLibraries.length > 0 && taxonomyOpen}
        <div id="catalog-tag-picker" class="catalog-tag-picker">
          {#if taxonomyLoadState === 'loading'}
            <p class="catalog-filter-help" role="status">Loading authorized taxonomy choices…</p>
          {:else if taxonomyLoadState === 'error'}
            <p class="form-message error" role="alert">{taxonomyError} <button class="quiet-action" type="button" onclick={() => void loadTaxonomies()}>Try again</button></p>
          {:else}
            <label>
              <span>Library</span>
              <select value={selectedLibraryID} onchange={(event) => selectTaxonomyLibrary((event.currentTarget as HTMLSelectElement).value)} disabled={taxonomySelectionBlocked}>
                {#each safeTaxonomyLibraries as library (library.library_id)}
                  <option value={library.library_id.toLowerCase()} disabled={!canUseLibrary(library.library_id.toLowerCase())}>{library.library_name}</option>
                {/each}
              </select>
            </label>
            {#if !tagPickerOnly}<label><span>Tag source</span><select bind:value={taxonomySource} disabled={taxonomySelectionBlocked}><option value="user">Your tags</option><option value="model">AI tags</option></select></label>{/if}
            <label>
              <span>Match mode</span>
              <select bind:value={taxonomyMode} disabled={taxonomySelectionBlocked || !selectedLibraryID}>
                <option value="exact">Exact tag</option>
                <option value="branch">This tag or descendants</option>
              </select>
            </label>
            <label>
              <span>Taxonomy choice</span>
              <select bind:value={taxonomyNodeID} disabled={taxonomySelectionBlocked || !selectedLibraryID}>
                <option value="">Choose a taxonomy tag</option>
                <optgroup label={safeTaxonomyLibraries.find((library) => library.library_id.toLowerCase() === selectedLibraryID)?.library_name ?? 'Authorized library'}>
                  {#each selectedTaxonomyNodes as node (node.id)}
                    <option value={node.id}>{nodeLabel(node, taxonomyStates[selectedLibraryID]?.nodes ?? [])}</option>
                  {/each}
                </optgroup>
              </select>
            </label>
            <button class="primary-action" type="button" onclick={addTaxonomyFilter} disabled={taxonomySelectionBlocked || !taxonomyNodeID || taxonomyChips.length >= MAX_TAG_PREDICATES}>Add tag filter</button>
            <p class="catalog-filter-help">Choose up to {MAX_TAG_PREDICATES} tag filters in total. AI filters match visible generated tags after hide rules and human precedence. Your tag filters keep their existing meaning.</p>
            {#if taxonomyError}<p class="form-message error" role="alert">{taxonomyError}</p>{/if}
          {/if}
        </div>
      {/if}
    </section>
  {/if}

  {#if !tagPickerOnly}<details class="filename-only" open={Boolean(input.q)}><summary>Filename only <span>optional</span></summary><label><span>Filename terms</span><input bind:value={input.q} type="search" maxlength="256" autocomplete="off" placeholder="Match part of a filename" disabled={disabled} onkeydown={handleKeydown} /></label></details>{/if}

  {#if !tagPickerOnly}<p id="catalog-filter-help" class="catalog-filter-help">
    Search matches filenames, published descriptions, visible text, landmark names and current tags. Terms are literal and joined with AND; use double quotes for a phrase. Hidden or corrected fields use the current human choice. Captured from is inclusive; Captured before is exclusive.
    Times use this device’s time zone and are converted to UTC; unresolved camera wall times never enter these ranges.
  </p>{/if}

  {#if validationMessage}
    <p class="form-message error" role="alert">{validationMessage}</p>
  {/if}

  {#if !tagPickerOnly}<div class="catalog-filter-actions">
    <button class="primary-action" type="button" onclick={(event) => submit(event)} disabled={disabled}>Apply</button>
    <button class="secondary-action" type="button" onclick={reset} disabled={disabled}>Reset</button>
  </div>{/if}
</div>

<style>
  .filename-only { margin: 16px 0; padding: 14px 0; border-block: 1px solid var(--line); }
  .filename-only summary { min-height: 44px; color: var(--ink-soft); font-size: 13px; cursor: pointer; }
  .filename-only summary span { margin-left: 10px; color: var(--ink-faint); font-size: 12px; }
  .filename-only label { display: grid; gap: 10px; max-width: 42rem; font-size: 13px; }
  .filename-only input { box-sizing: border-box; width: 100%; min-height: 44px; padding: 10px 12px; border: 1px solid var(--line-strong); border-radius: 6px; color: var(--ink); background: var(--paper-raised); font: inherit; }

  .catalog-filter-bar {
    display: grid;
    gap: 12px;
    margin: 0 0 20px;
    padding: 15px;
    border: 1px solid var(--line);
    border-radius: var(--radius-md);
    background: color-mix(in srgb, var(--paper-raised) 76%, transparent);
    box-shadow: var(--shadow-soft);
  }

  .catalog-filter-fields {
    display: grid;
    grid-template-columns: minmax(190px, 2fr) repeat(3, minmax(0, 1fr));
    gap: 10px;
  }

  .catalog-album-chip {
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

  .catalog-tag-filters {
    display: grid;
    gap: 9px;
    padding-top: 2px;
  }

  .catalog-tag-heading {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 12px;
  }

  .catalog-filter-label {
    display: block;
    color: var(--ink-soft);
    font-size: 10px;
    font-weight: 750;
  }

  .catalog-tag-picker {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr) auto);
    align-items: end;
    gap: 9px;
    padding: 10px;
    border: 1px solid var(--line);
    border-radius: 9px;
    background: color-mix(in srgb, var(--paper) 70%, transparent);
  }

  .catalog-tag-picker .catalog-filter-help {
    grid-column: 1 / -1;
    margin: 0;
  }

  .catalog-tag-chips {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .catalog-tag-chips li {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    max-width: 100%;
    padding: 5px 7px 5px 9px;
    border: 1px solid color-mix(in srgb, var(--purple) 32%, var(--line));
    border-radius: 999px;
    color: var(--purple-deep);
    background: var(--purple-soft);
    font-size: 10px;
    font-weight: 700;
  }

  .catalog-tag-chips li.unavailable {
    border-color: color-mix(in srgb, var(--ink-faint) 48%, var(--line));
    color: var(--ink-soft);
    background: color-mix(in srgb, var(--paper) 74%, transparent);
  }

  .catalog-tag-chips li span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  label {
    display: grid;
    min-width: 0;
    gap: 5px;
    color: var(--ink-soft);
    font-size: 10px;
    font-weight: 750;
  }

  select,
  input {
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

  .catalog-filter-check-control {
    display: flex;
    align-items: center;
    min-height: 38px;
    gap: 7px;
    padding: 0 9px;
    border: 1px solid var(--line-strong);
    border-radius: 8px;
    color: var(--ink);
    background: var(--paper-raised);
    font-size: 11px;
    font-weight: 600;
  }

  .catalog-filter-check-control input {
    width: auto;
    min-height: auto;
    padding: 0;
  }

  .catalog-filter-help {
    margin: -5px 0 0;
    color: var(--ink-faint);
    font-size: 9px;
    font-weight: 500;
    line-height: 1.35;
  }

  .catalog-filter-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  .catalog-filter-actions :global(.primary-action),
  .catalog-filter-actions :global(.secondary-action) {
    min-height: 38px;
  }

  @media (max-width: 960px) {
    .catalog-filter-fields {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }

    .catalog-filter-search {
      grid-column: 1 / -1;
    }

    .catalog-tag-picker {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
  }

  @media (max-width: 620px) {
    .catalog-filter-fields {
      grid-template-columns: 1fr;
    }

    .catalog-filter-search {
      grid-column: auto;
    }

    .catalog-tag-heading {
      align-items: stretch;
      flex-direction: column;
    }

    .catalog-tag-picker {
      grid-template-columns: 1fr;
    }
  }
</style>
