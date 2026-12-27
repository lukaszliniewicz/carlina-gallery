<script lang="ts">
  import { onDestroy, onMount, tick } from 'svelte';
  import { APIError } from './auth';

  import {
    requestDerivatives,
    type DerivativeFormat,
    type GalleryDerivative,
    type OrdinaryGalleryRecipe,
    type TimelineItem
  } from './gallery';
  import { formatCaptureMetadata } from './capture-facts';
  import DerivativeRendition from './DerivativeRendition.svelte';
  import { VisiblePreviewController, type VisiblePreview } from './visible-previews';
  import {
    formatLabel,
    formatsForRecipe,
    initialRequestFormats,
    nextFallbackFormat,
    selectResponsiveCardRenditions
  } from './derivative-renditions';
  import {
    getFolders,
    type FolderBreadcrumb,
    type FolderEntry,
    type FolderSource
  } from './folders';
  import ActionIcon from './ActionIcon.svelte';
  import PhotoOptionsMenu from './PhotoOptionsMenu.svelte';
  import CatalogFilterBar from './CatalogFilterBar.svelte';
  import { isCatalogFilterActive, type CatalogFilter, type CatalogFilterLibrary } from './catalog-query';
  import GalleryDisplayControls, { type GalleryLayout, type ThumbnailSize } from './GalleryDisplayControls.svelte';
  import ReviewWorkspace from './ReviewWorkspace.svelte';
  import type { TimelineFolderContext } from './timeline-query';
  import type { UploadRequest } from './uploads';

  let {
    libraryIDs = [],
    editableLibraryIDs = [],
    captureDateCorrectionEnabled = false,
    locationAuthorityEnabled = false,
    taxonomyTagsEnabled = false,
    tagEditableLibraryIDs = [],
    albumsEnabled = false,
    albumCoversEnabled = false,
    albumCaptionsEnabled = false,
    albumWriteLibraryIDs = [],
    preferencesEnabled = false,
    libraryPreferencesEnabled = false,
    sourceMutationEnabled = false,
    taxonomyLibraries = [],
    albumID = '',
    enabled = true,
    csrfToken,
    initialFilter = {},
    layout = 'mosaic',
    showDetails = true,
    thumbnailSize = 'comfortable',
    onlayoutchange = () => {},
    ondetailschange = () => {},
    onthumbnailsizechange = () => {},
    ontimelinefolder = () => {},
    onfilterchange = () => {},
    onremovealbum = () => {},
    onsourcemutationchange = () => {},
    browserUploadEnabled = false,
    onuploadrequest = () => {}
  }: {
    libraryIDs?: string[];
    editableLibraryIDs?: string[];
    captureDateCorrectionEnabled?: boolean;
    locationAuthorityEnabled?: boolean;
    taxonomyTagsEnabled?: boolean;
    tagEditableLibraryIDs?: string[];
    albumsEnabled?: boolean;
    albumCoversEnabled?: boolean;
    albumCaptionsEnabled?: boolean;
    albumWriteLibraryIDs?: string[];
    preferencesEnabled?: boolean;
    libraryPreferencesEnabled?: boolean;
    sourceMutationEnabled?: boolean;
    taxonomyLibraries?: CatalogFilterLibrary[];
    albumID?: string;
    enabled?: boolean;
    csrfToken: string;
    initialFilter?: CatalogFilter;
    layout?: GalleryLayout;
    showDetails?: boolean;
    thumbnailSize?: ThumbnailSize;
    onlayoutchange?: (layout: GalleryLayout) => void;
    ondetailschange?: (showDetails: boolean) => void;
    onthumbnailsizechange?: (thumbnailSize: ThumbnailSize) => void;
    ontimelinefolder?: (context: TimelineFolderContext, filter: CatalogFilter) => void;
    onfilterchange?: (filter: CatalogFilter) => void;
    onremovealbum?: () => void;
    onsourcemutationchange?: () => void;
    browserUploadEnabled?: boolean;
    onuploadrequest?: (request: UploadRequest) => void;
  } = $props();

  type LoadState = 'idle' | 'loading' | 'ready' | 'error';

  let loadState = $state<LoadState>('idle');
  let sources = $state<FolderSource[]>([]);
  let currentSource = $state<FolderSource | null>(null);
  let currentPath = $state('/');
  let breadcrumbs = $state<FolderBreadcrumb[]>([]);
  let entries = $state<FolderEntry[]>([]);
  let nextCursor = $state('');
  let message = $state('');
  let continuationChanged = $state(false);
  let requestController = $state<AbortController | null>(null);
  let requestGeneration = 0;
  let selectedAssetID = $state<string | null>(null);
  let reviewOrigin = $state<HTMLButtonElement | null>(null);
  let previewState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let previewMessage = $state('');
  let previewSequence = 0;
  let reviewCorrectionChanged = false;
  let reviewPreferenceChanged = false;
  let reviewLibraryPreferenceChanged = false;
  let reviewSourceMutationChanged = false;
  let filter = $state<CatalogFilter>({});
  let refineOpen = $state(false);
  let refineButton = $state<HTMLButtonElement>();
  let mounted = false;
  let observedExternalFilter = '';
  let observedExternalAlbum = '';

  const folders = $derived(entries.filter(isFolderEntry));
  const photos = $derived(entries.filter(isPhotoEntry));
  const reviewItems = $derived(
    photos.map((entry) =>
      entry.item.filename === entry.name ? entry.item : { ...entry.item, filename: entry.name }
    )
  );
  const selected = $derived(
    selectedAssetID ? reviewItems.find((item) => item.asset_id === selectedAssetID) ?? null : null
  );
  const selectedIndex = $derived(selected ? reviewItems.findIndex((item) => item.asset_id === selected.asset_id) : -1);
  const filterActive = $derived(Boolean(albumID) || isCatalogFilterActive(filter));

  const visiblePreviews = new VisiblePreviewController(() => csrfToken, (expected, ready) => {
    entries = entries.map((entry) => entry.kind === 'photo' && entry.item.asset_id === expected.asset_id &&
      entry.item.revision_id === expected.revision_id && entry.item.library_id === expected.library_id
      ? { ...entry, item: { ...entry.item, derivatives: [...entry.item.derivatives, ...ready.filter((derivative) => !entry.item.derivatives.some((existing) => existing.id === derivative.id))] } }
      : entry);
  });
  function registerVisiblePreview(node: HTMLElement, value: VisiblePreview) {
    return visiblePreviews.register(node, value);
  }
  $effect(() => visiblePreviews.setPaused(!enabled || selectedAssetID !== null));

  onMount(() => {
    mounted = true;
    filter = { ...initialFilter };
    observedExternalFilter = JSON.stringify(initialFilter);
    observedExternalAlbum = albumID;
    if (enabled) void loadSources(true);
  });

  $effect(() => {
    if (!mounted) return;
    const nextFilter = JSON.stringify(initialFilter);
    const nextAlbum = albumID;
    if (nextFilter === observedExternalFilter && nextAlbum === observedExternalAlbum) return;
    observedExternalFilter = nextFilter;
    observedExternalAlbum = nextAlbum;
    filter = { ...initialFilter };
    resetListing();
  });

  onDestroy(() => {
    visiblePreviews.close();
    requestGeneration += 1;
    requestController?.abort();
    previewSequence += 1;
  });

  async function loadSources(reset: boolean) {
    if (!enabled || loadState === 'loading') return;
    const requestedCursor = reset ? '' : nextCursor;
    if (!reset && !requestedCursor) return;
    const { controller, generation } = beginRequest();
    if (reset) {
      sources = [];
      nextCursor = '';
    }
    try {
      const page = await getFolders(
        { libraryIDs, albumID: albumID || undefined, ...filter, limit: 60, cursor: requestedCursor || undefined },
        fetch,
        controller.signal
      );
      if (!isCurrentRequest(controller, generation)) return;
      sources = reset ? page.sources : [...sources, ...page.sources];
      nextCursor = page.next_cursor ?? '';
      currentSource = null;
      currentPath = '/';
      breadcrumbs = [];
      entries = [];
      loadState = 'ready';
    } catch (error) {
      if (!isCurrentRequest(controller, generation)) return;
      loadState = 'error';
      continuationChanged = Boolean(requestedCursor && error instanceof APIError && error.code === 'invalid_gallery_query');
      message = continuationChanged ? 'Results changed while you were browsing. Reload to continue with the same filters.' : 'Authorized sources could not be loaded. Your originals remain untouched.';
    }
  }

  async function loadFolder(reset: boolean) {
    if (!enabled || !currentSource || loadState === 'loading') return;
    const requestedSource = currentSource;
    const requestedPath = currentPath;
    const requestedCursor = reset ? '' : nextCursor;
    if (!reset && !requestedCursor) return;
    const { controller, generation } = beginRequest();
    if (reset) {
      entries = [];
      nextCursor = '';
    }
    try {
      const page = await getFolders(
        {
          libraryIDs,
          albumID: albumID || undefined,
          ...filter,
          sourceID: requestedSource.source_id,
          path: requestedPath,
          limit: 60,
          cursor: requestedCursor || undefined
        },
        fetch,
        controller.signal
      );
      if (!isCurrentRequest(controller, generation)) return;
      if (page.source && page.source.source_id !== requestedSource.source_id) {
        throw new Error('The folders response did not match the selected source.');
      }
      currentSource = page.source ?? requestedSource;
      currentPath = page.path;
      breadcrumbs = page.breadcrumbs;
      entries = reset ? page.entries : [...entries, ...page.entries];
      nextCursor = page.next_cursor ?? '';
      loadState = 'ready';
    } catch (error) {
      if (!isCurrentRequest(controller, generation)) return;
      loadState = 'error';
      continuationChanged = Boolean(requestedCursor && error instanceof APIError && error.code === 'invalid_gallery_query');
      message = continuationChanged ? 'Results changed while you were browsing. Reload to continue with the same filters.' : 'This folder could not be loaded. Your originals remain untouched.';
    }
  }

  function beginRequest() {
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    const generation = ++requestGeneration;
    loadState = 'loading';
    message = '';
    continuationChanged = false;
    return { controller, generation };
  }

  function isCurrentRequest(controller: AbortController, generation: number) {
    return !controller.signal.aborted && requestController === controller && requestGeneration === generation;
  }

  function resetListing() {
    requestGeneration += 1;
    requestController?.abort();
    sources = [];
    entries = [];
    nextCursor = '';
    previewSequence += 1;
    selectedAssetID = null;
    reviewOrigin = null;
    previewState = 'idle';
    previewMessage = '';
    loadState = 'idle';
    message = '';
    if (currentSource) void loadFolder(true);
    else void loadSources(true);
  }

  function applyFilter(nextFilter: CatalogFilter) {
    filter = { ...nextFilter };
    observedExternalFilter = JSON.stringify(filter);
    onfilterchange(filter);
    refineOpen = false;
    refineButton?.focus();
    resetListing();
  }

  function resetFilter() {
    applyFilter({});
  }

  function openSource(source: FolderSource) {
    requestGeneration += 1;
    requestController?.abort();
    currentSource = source;
    currentPath = '/';
    breadcrumbs = [];
    entries = [];
    nextCursor = '';
    loadState = 'idle';
    void loadFolder(true);
  }

  function openFolder(entry: Extract<FolderEntry, { kind: 'folder' }>) {
    if (!currentSource) return;
    requestGeneration += 1;
    requestController?.abort();
    currentPath = entry.path;
    breadcrumbs = [];
    entries = [];
    nextCursor = '';
    loadState = 'idle';
    void loadFolder(true);
  }

  function openBreadcrumb(breadcrumb: FolderBreadcrumb) {
    if (!currentSource || breadcrumb.path === currentPath) return;
    requestGeneration += 1;
    requestController?.abort();
    currentPath = breadcrumb.path;
    breadcrumbs = [];
    entries = [];
    nextCursor = '';
    loadState = 'idle';
    void loadFolder(true);
  }

  function returnToSourceRoot() {
    if (!currentSource || currentPath === '/') return;
    requestGeneration += 1;
    requestController?.abort();
    currentPath = '/';
    breadcrumbs = [];
    entries = [];
    nextCursor = '';
    loadState = 'idle';
    void loadFolder(true);
  }

  function returnToSources() {
    requestGeneration += 1;
    requestController?.abort();
    currentSource = null;
    currentPath = '/';
    breadcrumbs = [];
    entries = [];
    nextCursor = '';
    loadState = 'idle';
    void loadSources(true);
  }

  function openFolderInTimeline() {
    if (!currentSource) return;
    ontimelinefolder({
      sourceID: currentSource.source_id,
      sourceKind: currentSource.kind,
      folder: currentPath,
      label: currentSource.label
    }, filter);
  }

  function retry() {
    if (currentSource) {
      void loadFolder(continuationChanged || entries.length === 0);
    } else {
      void loadSources(continuationChanged || sources.length === 0);
    }
  }

  function sourceKindLabel(source: FolderSource) {
    return source.kind === 'nextcloud_dav' ? 'Connected folder' : 'Local read-only folder';
  }

  function photoCountLabel(count: number) {
    return `${count} ready ${count === 1 ? 'photograph' : 'photographs'}`;
  }

  function folderContext(path: string) {
    return path === '/' ? 'Source root' : path;
  }

  function isFolderEntry(entry: FolderEntry): entry is Extract<FolderEntry, { kind: 'folder' }> {
    return entry.kind === 'folder';
  }

  function isPhotoEntry(entry: FolderEntry): entry is Extract<FolderEntry, { kind: 'photo' }> {
    return entry.kind === 'photo';
  }

  function itemMeta(item: TimelineItem) {
    return `${currentSource?.label ?? item.library_name} · ${folderContext(currentPath)} · ${formatCaptureMetadata(item)}`;
  }

  function selectReviewItem(item: TimelineItem) {
    selectedAssetID = item.asset_id;
    previewState = 'loading';
    previewMessage = 'Preparing a display-sized preview…';
    const sequence = ++previewSequence;
    void prepareLightbox(item, sequence);
  }

  function openReview(item: TimelineItem, origin: HTMLButtonElement) {
    reviewOrigin = origin;
    reviewCorrectionChanged = false;
    reviewPreferenceChanged = false;
    reviewLibraryPreferenceChanged = false;
    reviewSourceMutationChanged = false;
    selectReviewItem(item);
  }

  function selectReviewIndex(index: number) {
    const item = reviewItems[index];
    if (item) selectReviewItem(item);
  }

  async function closeReview() {
    const correctionChanged = reviewCorrectionChanged;
    const preferenceChanged = reviewPreferenceChanged;
    const libraryPreferenceChanged = reviewLibraryPreferenceChanged;
    const sourceMutationChanged = reviewSourceMutationChanged;
    reviewCorrectionChanged = false;
    reviewPreferenceChanged = false;
    reviewLibraryPreferenceChanged = false;
    reviewSourceMutationChanged = false;
    previewSequence += 1;
    selectedAssetID = null;
    previewState = 'idle';
    previewMessage = '';
    const origin = reviewOrigin;
    reviewOrigin = null;
    await tick();
    origin?.focus();
    if (correctionChanged || (preferenceChanged && (filter.favorite === true || filter.ratingMin !== undefined))) {
      requestGeneration += 1;
      requestController?.abort();
      entries = [];
      nextCursor = '';
      loadState = 'idle';
      void loadFolder(true);
    } else if (libraryPreferenceChanged && (filter.libraryFavorite === true || filter.libraryRatingMin !== undefined)) {
      requestGeneration += 1;
      requestController?.abort();
      entries = [];
      nextCursor = '';
      loadState = 'idle';
      void loadFolder(true);
    } else if (sourceMutationChanged) {
      resetListing();
    }
  }

  function handleCorrectionChange() {
    reviewCorrectionChanged = true;
  }

  function handlePreferenceChange() {
    if (filter.favorite === true || filter.ratingMin !== undefined) {
      if (selectedAssetID === null) resetListing();
      else reviewPreferenceChanged = true;
    }
  }

  function handleLibraryPreferenceChange() {
    if (filter.libraryFavorite === true || filter.libraryRatingMin !== undefined) {
      if (selectedAssetID === null) resetListing();
      else reviewLibraryPreferenceChanged = true;
    }
  }

  function handleSourceMutationChange() {
    if (selectedAssetID === null) resetListing();
    else reviewSourceMutationChanged = true;
    onsourcemutationchange();
  }

  async function prepareLightbox(item: TimelineItem, sequence: number) {
    const recipe: OrdinaryGalleryRecipe = 'lightbox';
    return preparePreview(item, sequence, recipe, initialRequestFormats(item, recipe));
  }

  async function preparePreview(
    item: TimelineItem,
    sequence: number,
    recipe: OrdinaryGalleryRecipe,
    formats: DerivativeFormat[]
  ) {
    try {
      for (let attempt = 0; attempt < 40; attempt += 1) {
        const result = await requestDerivatives(item.asset_id, recipe, formats, csrfToken);
        if (sequence !== previewSequence || selected?.asset_id !== item.asset_id) return;
        const ready = result.items.flatMap((candidate) => candidate.derivative ?? []);
        if (ready.length) {
          mergeReadyDerivatives(item.asset_id, ready);
          previewState = 'ready';
          previewMessage = '';
        }
        const pending = result.items.some((candidate) => candidate.state === 'queued' || candidate.state === 'processing');
        if (!pending) {
          if (!ready.length) {
            previewState = 'error';
            previewMessage = 'The larger preview could not be generated; the catalogue rendition remains available.';
          }
          return;
        }
        await new Promise((resolve) => window.setTimeout(resolve, 750));
      }
      if (sequence === previewSequence && previewState === 'loading') {
        previewMessage = 'The larger preview is still processing; the catalogue rendition remains available.';
      }
    } catch {
      if (sequence !== previewSequence) return;
      previewState = 'error';
      previewMessage = 'The larger preview could not be requested; the catalogue rendition remains available.';
    }
  }

  function mergeReadyDerivatives(assetID: string, ready: GalleryDerivative[]) {
    entries = entries.map((entry) => {
      if (entry.kind !== 'photo' || entry.item.asset_id !== assetID) return entry;
      const replacements = new Map(ready.map((derivative) => [`${derivative.recipe}:${derivative.format}`, derivative]));
      const retained = entry.item.derivatives.filter(
        (derivative) => !replacements.has(`${derivative.recipe}:${derivative.format}`)
      );
      return { ...entry, item: { ...entry.item, derivatives: [...retained, ...ready] } };
    });
  }

  function handlePreviewImageError(derivative: GalleryDerivative) {
    const item = selected;
    if (!item || derivative.recipe === 'zoom') return;
    const formats = formatsForRecipe(item, derivative.recipe);
    const nextFormat = nextFallbackFormat(formats, derivative.format);
    if (!nextFormat) {
      previewState = 'error';
      previewMessage = 'A compatible display-sized preview is unavailable.';
      return;
    }
    const alreadyReady = item.derivatives.some(
      (candidate) => candidate.recipe === derivative.recipe && candidate.format === nextFormat
    );
    if (alreadyReady) {
      previewState = 'ready';
      previewMessage = '';
      return;
    }
    previewState = 'loading';
    previewMessage = 'Trying the next compatible display-sized preview…';
    const sequence = ++previewSequence;
    void preparePreview(item, sequence, derivative.recipe, [nextFormat]);
  }
</script>

{#if !enabled}
  <section class="gallery-state" aria-live="polite">
    <span>✣</span><strong>Folders unavailable</strong>
    <p>The authenticated gallery service is not configured on this installation.</p>
  </section>
{:else if !currentSource}
  <section class="page-heading" aria-labelledby="folders-title">
    <div>
      <span class="eyebrow">Source library</span>
      <h1 id="folders-title">Folders</h1>

    </div>
    <div class="folders-heading-actions"><button bind:this={refineButton} class="secondary-action compact-action" class:active={filterActive} type="button" aria-label={filterActive ? 'Refine folders (filters active)' : 'Refine folders'} title={filterActive ? 'Refine folders (filters active)' : 'Refine folders'} aria-expanded={refineOpen} aria-controls="folder-refinement" onclick={() => (refineOpen = !refineOpen)}><ActionIcon name="filter" /></button>
      {#if browserUploadEnabled}<button class="secondary-action compact-action" type="button" aria-label="Upload photographs" title="Upload photographs" onclick={(event) => onuploadrequest({ opener: event.currentTarget as HTMLElement })}><ActionIcon name="upload" /></button>{/if}
    </div>
  </section>

  {#if refineOpen}<div id="folder-refinement"><CatalogFilterBar filter={filter} showSort={false} disabled={!enabled} {preferencesEnabled} {libraryPreferencesEnabled} {taxonomyTagsEnabled} {taxonomyLibraries} albumSelected={Boolean(albumID)} onremovealbum={onremovealbum} onapply={applyFilter} onreset={resetFilter} /></div>{/if}

  {#if loadState === 'loading' && sources.length === 0}
    <section class="gallery-state" aria-live="polite" aria-busy="true">
      <span>✣</span><strong>Loading authorized sources…</strong>
      <p>Checking the folders and ready photographs available to this library.</p>
    </section>
  {:else if loadState === 'error' && sources.length === 0}
    <section class="gallery-state error" aria-live="assertive">
      <span>!</span><strong>Sources unavailable</strong><p>{message}</p>
      <button class="secondary-action" type="button" onclick={retry}>{continuationChanged ? 'Reload photographs' : 'Try again'}</button>
    </section>
  {:else if loadState === 'ready' && sources.length === 0}
    <section class="gallery-state" aria-live="polite">
      <span>✣</span><strong>{filterActive ? 'No sources match these filters' : 'No authorized sources yet'}</strong>
      <p>{filterActive ? 'Try changing the active filters.' : 'Photographs will appear here when a library source has been authorized and inspected.'}</p>
    </section>
  {:else}
    <section class="folders-source-list" aria-labelledby="authorized-sources-title" aria-busy={loadState === 'loading'}>
      <div class="folders-section-heading">
        <div><h2 id="authorized-sources-title">Authorized sources</h2></div>
        <span>{sources.length} {sources.length === 1 ? 'source' : 'sources'}</span>
      </div>
      <ul class="folders-source-grid" aria-label="Authorized sources">
        {#each sources as source (source.source_id)}
          <li>
            <button type="button" onclick={() => openSource(source)} aria-label={`Open ${source.label} in ${source.library_name}`}>
              <span class="folders-source-icon" aria-hidden="true">⌑</span>
              <span class="folders-source-copy"><strong>{source.label}</strong><span>{source.library_name}</span></span>
              <span class="folders-source-meta">{sourceKindLabel(source)} · {photoCountLabel(source.photo_count)}</span>
            </button>
          </li>
        {/each}
      </ul>
      {#if loadState === 'error'}
        <p class="form-message error" role="alert">{message} <button class="quiet-action" type="button" onclick={retry}>{continuationChanged ? 'Reload photographs' : 'Try again'}</button></p>
      {/if}
      {#if nextCursor}
        <div class="gallery-more">
          <button class="secondary-action" type="button" disabled={loadState === 'loading'} onclick={() => void loadSources(false)}>
            {loadState === 'loading' ? 'Loading…' : 'Load more sources'}
          </button>
        </div>
      {/if}
    </section>
  {/if}
{:else}
  <section class="page-heading folders-heading" aria-labelledby="folder-source-title">
    <div>
      <span class="eyebrow">{sourceKindLabel(currentSource)}</span>
      <h1 id="folder-source-title">{currentSource.label}</h1>
      <p>{currentSource.library_name} · {folderContext(currentPath)}</p>
    </div>
    <div class="folders-heading-actions">
      <button class="secondary-action compact-action" type="button" aria-label="Back to sources" title="Back to sources" onclick={returnToSources}><ActionIcon name="previous" /></button>
      <button bind:this={refineButton} class="secondary-action compact-action" class:active={filterActive} type="button" aria-label={filterActive ? 'Refine folders (filters active)' : 'Refine folders'} title={filterActive ? 'Refine folders (filters active)' : 'Refine folders'} aria-expanded={refineOpen} aria-controls="folder-refinement" onclick={() => (refineOpen = !refineOpen)}><ActionIcon name="filter" /></button>
      {#if browserUploadEnabled}<button class="secondary-action compact-action" type="button" aria-label="Upload photographs" title="Upload photographs" onclick={(event) => onuploadrequest({ opener: event.currentTarget as HTMLElement })}><ActionIcon name="upload" /></button>{/if}
      <PhotoOptionsMenu id="folder-options" label="Folder options">
        <GalleryDisplayControls {layout} {showDetails} {thumbnailSize} {onlayoutchange} {ondetailschange} {onthumbnailsizechange} />
        <button class="secondary-action" type="button" onclick={openFolderInTimeline}>Open this folder in Timeline</button>
        <button class="secondary-action" type="button" onclick={resetListing}>Refresh folder</button>
      </PhotoOptionsMenu>
    </div>
  </section>

  <nav class="folders-breadcrumbs" aria-label="Folder breadcrumbs">
    <ol>
      <li>
        {#if currentPath === '/'}
          <span aria-current="page">Source root</span>
        {:else}
          <button type="button" onclick={returnToSourceRoot}>Source root</button>
        {/if}
      </li>
      {#each breadcrumbs as breadcrumb (breadcrumb.path)}
        <li>
          {#if breadcrumb.path === currentPath}
            <span aria-current="page">{breadcrumb.name}</span>
          {:else}
            <button type="button" onclick={() => openBreadcrumb(breadcrumb)}>{breadcrumb.name}</button>
          {/if}
        </li>
      {/each}
    </ol>
  </nav>

  {#if refineOpen}<div id="folder-refinement"><CatalogFilterBar filter={filter} showSort={false} disabled={!enabled} {preferencesEnabled} {libraryPreferencesEnabled} {taxonomyTagsEnabled} {taxonomyLibraries} albumSelected={Boolean(albumID)} onremovealbum={onremovealbum} onapply={applyFilter} onreset={resetFilter} /></div>{/if}

  {#if loadState === 'loading' && entries.length === 0}
    <section class="gallery-state" aria-live="polite" aria-busy="true">
      <span>✣</span><strong>Loading folder…</strong><p>Gathering immediate folders and direct photographs.</p>
    </section>
  {:else if loadState === 'error' && entries.length === 0}
    <section class="gallery-state error" aria-live="assertive">
      <span>!</span><strong>Folder unavailable</strong><p>{message}</p>
      <button class="secondary-action" type="button" onclick={retry}>{continuationChanged ? 'Reload photographs' : 'Try again'}</button>
    </section>
  {:else if loadState === 'ready' && entries.length === 0}
    <section class="gallery-state" aria-live="polite">
      <span>✣</span><strong>{filterActive ? 'No matches in this folder' : 'This folder is empty'}</strong>
      <p>{filterActive ? 'No folders or ready photographs match the active filters.' : 'No immediate folders or ready photographs are available here.'}</p>
    </section>
  {:else}
    <section class="folder-entry-section" aria-labelledby="folder-entries-title" aria-busy={loadState === 'loading'}>
      <h2 id="folder-entries-title" class="sr-only">{folderContext(currentPath)}</h2>

      {#if folders.length}
        <section aria-labelledby="immediate-folders-title">
          <div class="folders-subheading"><h3 id="immediate-folders-title">Folders</h3><span>{folders.length} immediate</span></div>
          <ul class="folder-card-grid" aria-label="Immediate folders">
            {#each folders as folder (folder.path)}
              <li>
                <button type="button" onclick={() => openFolder(folder)} aria-label={`Open folder ${folder.name}`}>
                  <span aria-hidden="true">⌑</span><strong>{folder.name}</strong><small>{photoCountLabel(folder.photo_count)}</small>
                </button>
              </li>
            {/each}
          </ul>
        </section>
      {/if}

      {#if photos.length}
        <section class="folder-photo-section" aria-labelledby="direct-photos-title">
          <div class="folders-subheading" class:sr-only={!folders.length}><h3 id="direct-photos-title">Photographs</h3><span>{photos.length} direct</span></div>
          <div
            class:mosaic={layout === 'mosaic'}
            class:grid={layout === 'grid'}
            class="photo-grid live-gallery"
            data-thumbnail-size={thumbnailSize}
          >
            {#each photos as photo (photo.path)}
              {@const cardRenditions = selectResponsiveCardRenditions(photo.item, layout, thumbnailSize)}
              <article class="photo-card live-card" use:registerVisiblePreview={{ item: photo.item, recipe: layout === 'grid' ? 'dense' : 'catalogue', ready: cardRenditions.derivatives.length > 0 }}>
                <button type="button" aria-label={`Open ${photo.name}`} onclick={(event) => openReview(photo.item, event.currentTarget)}>
                  <span class="photo-surface live-surface" style:aspect-ratio={layout === 'grid' ? '1 / 1' : `${photo.item.width} / ${photo.item.height}`}>
                    {#if cardRenditions.derivatives.length}
                      <DerivativeRendition
                        derivatives={cardRenditions.derivatives}
                        formats={cardRenditions.formats}
                        alt=""
                        loading="lazy"
                        decoding="async"
                        draggable={false}
                        objectFit={layout === 'grid' ? 'cover' : 'contain'}
                        objectPosition={`${photo.item.focal_x * 100}% ${photo.item.focal_y * 100}%`}
                        responsive={cardRenditions.responsive}
                      />
                      <span class="format-chip">{formatLabel(cardRenditions.derivatives, cardRenditions.formats)}</span>
                    {:else}
                      <span class="preview-pending">Preview queued</span>
                    {/if}
                  </span>
                  {#if showDetails}
                    <span class="photo-caption"><strong>{photo.name}</strong><span>{itemMeta(photo.item)}</span></span>
                  {/if}
                </button>
              </article>
            {/each}
          </div>
        </section>
      {/if}

      {#if nextCursor}
        <div class="gallery-more">
          <button class="secondary-action" type="button" disabled={loadState === 'loading'} onclick={() => void loadFolder(false)}>
            {loadState === 'loading' ? 'Loading…' : 'Load more'}
          </button>
          {#if message}<p class="form-message error" role="alert">{message} <button class="quiet-action" type="button" onclick={retry}>{continuationChanged ? 'Reload photographs' : 'Try again'}</button></p>{/if}
        </div>
      {/if}
    </section>
  {/if}
{/if}

{#if selected && selectedIndex >= 0}
  <ReviewWorkspace
    items={reviewItems}
    {selectedIndex}
    {previewState}
    {previewMessage}
    {itemMeta}
    {csrfToken}
    {editableLibraryIDs}
    {captureDateCorrectionEnabled}
    {locationAuthorityEnabled}
    {taxonomyTagsEnabled}
    {tagEditableLibraryIDs}
    {albumsEnabled}
    {albumCoversEnabled}
    {albumCaptionsEnabled}
    {albumWriteLibraryIDs}
    {preferencesEnabled}
    {libraryPreferencesEnabled}
    {sourceMutationEnabled}
    {browserUploadEnabled}
    {onuploadrequest}
    onimageerror={handlePreviewImageError}
    oncorrectionchange={handleCorrectionChange}
    onpreferencechange={handlePreferenceChange}
    onlibrarypreferencechange={handleLibraryPreferenceChange}
    onsourcemutationchange={handleSourceMutationChange}
    onselect={selectReviewIndex}
    onclose={closeReview}
  />
{/if}

<style>
  .folders-heading {
    margin-bottom: 12px;
  }

  .folders-heading-actions {
    display: flex;
    flex-wrap: wrap;
    justify-content: flex-end;
    gap: 8px;
  }

  .folders-source-list,
  .folder-entry-section {
    display: grid;
    gap: 16px;
  }

  .folders-section-heading,
  .folders-subheading {
    display: flex;
    align-items: end;
    justify-content: space-between;
    gap: 16px;
  }

  .folders-section-heading h2,
  .folders-subheading h3 {
    margin: 5px 0 0;
    font-family: inherit;
    font-weight: 500;
    letter-spacing: -0.025em;
  }

  .folders-section-heading h2 {
    font-size: 18px;
  }

  .folders-subheading {
    margin-bottom: 12px;
  }

  .folders-subheading h3 {
    font-size: 19px;
  }

  .folders-section-heading > span,
  .folders-subheading > span,
  .folders-source-meta,
  .folder-card-grid small {
    color: var(--ink-faint);
    font-size: 11px;
  }

  .folders-source-grid,
  .folder-card-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(210px, 1fr));
    gap: 12px;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .folders-source-grid button,
  .folder-card-grid button {
    display: grid;
    width: 100%;
    min-height: 132px;
    padding: 18px;
    border: 1px solid var(--line);
    border-radius: var(--radius-md);
    color: var(--ink);
    background: color-mix(in srgb, var(--paper-raised) 76%, transparent);
    box-shadow: var(--shadow-soft);
    cursor: pointer;
    text-align: left;
    transition: border-color 160ms ease, box-shadow 160ms ease, transform 160ms ease;
  }

  .folders-source-grid button {
    grid-template-columns: auto minmax(0, 1fr);
    gap: 4px 12px;
  }

  .folders-source-grid button:hover,
  .folders-source-grid button:focus-visible,
  .folder-card-grid button:hover,
  .folder-card-grid button:focus-visible {
    border-color: color-mix(in srgb, var(--purple) 62%, var(--line));
    box-shadow: 0 14px 30px color-mix(in srgb, var(--purple-soft) 30%, transparent);
  }

  .folders-source-grid button:hover,
  .folder-card-grid button:hover {
    transform: translateY(-1px);
  }

  .folders-source-icon,
  .folder-card-grid button > span {
    display: grid;
    width: 32px;
    height: 32px;
    place-items: center;
    border-radius: 9px;
    color: var(--purple-deep);
    background: var(--purple-soft);
    font-size: 17px;
  }

  .folders-source-copy {
    display: grid;
    min-width: 0;
    gap: 3px;
  }

  .folders-source-copy strong,
  .folder-card-grid strong {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .folders-source-copy span {
    color: var(--ink-soft);
    font-size: 12px;
  }

  .folders-source-meta {
    grid-column: 1 / -1;
    margin-top: auto;
  }

  .folder-card-grid button {
    align-content: start;
    gap: 10px;
  }

  .folder-card-grid small {
    margin-top: auto;
  }

  .folder-photo-section {
    min-width: 0;
  }

  .folders-breadcrumbs {
    margin: -2px 0 30px;
    overflow-x: auto;
  }

  .folders-breadcrumbs ol {
    display: flex;
    min-width: max-content;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .folders-breadcrumbs li {
    display: flex;
    align-items: center;
    color: var(--ink-soft);
    font-size: 12px;
  }

  .folders-breadcrumbs li + li::before {
    margin: 0 8px;
    color: var(--ink-faint);
    content: '/';
  }

  .folders-breadcrumbs button {
    padding: 3px 0;
    border: 0;
    border-bottom: 1px solid transparent;
    color: inherit;
    background: transparent;
    cursor: pointer;
    font: inherit;
  }

  .folders-breadcrumbs button:hover,
  .folders-breadcrumbs button:focus-visible {
    border-bottom-color: currentColor;
    color: var(--purple-deep);
  }

  .folders-breadcrumbs [aria-current='page'] {
    color: var(--ink);
    font-weight: 700;
  }

  @media (max-width: 620px) {
    .folders-heading {
      align-items: flex-start;
      flex-direction: column;
      gap: 16px;
    }

    .folders-heading :global(.secondary-action) {
      min-height: 34px;
    }

    .folders-heading-actions {
      justify-content: flex-start;
    }

    .folders-source-grid,
    .folder-card-grid {
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: 10px;
    }

    .folders-source-grid button,
    .folder-card-grid button {
      min-height: 118px;
      padding: 14px;
    }

    .folders-section-heading h2 {
      font-size: 24px;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .folders-source-grid button,
    .folder-card-grid button {
      transition: none;
    }
  }
</style>
