<script lang="ts">
  import { onDestroy, onMount, tick } from 'svelte';
  import { getTimeline, type TimelineItem } from './gallery';
  import { formatCaptureMetadata } from './capture-facts';
  import PhotoPicture from './PhotoPicture.svelte';
  import { cardSizes } from './previews.svelte';
  import { getFolder, getFolders, type FolderName, type SourceFolder, type Subfolder } from './folders';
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
  let sources = $state<SourceFolder[]>([]);
  let currentSource = $state<SourceFolder | null>(null);
  // From the folder of the source to the one that is open.
  let trail = $state<FolderName[]>([]);
  let folders = $state<Subfolder[]>([]);
  let photos = $state<TimelineItem[]>([]);
  let nextCursor = $state('');
  let message = $state('');
  let requestController = $state<AbortController | null>(null);
  let requestGeneration = 0;
  let selectedAssetID = $state<string | null>(null);
  let reviewOrigin = $state<HTMLButtonElement | null>(null);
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

  const empty = $derived(folders.length === 0 && photos.length === 0);
  const folderPath = $derived(trail.map((folder) => folder.name).join('/'));
  const selected = $derived(
    selectedAssetID ? photos.find((item) => item.asset_id === selectedAssetID) ?? null : null
  );
  const selectedIndex = $derived(selected ? photos.findIndex((item) => item.asset_id === selected.asset_id) : -1);
  const filterActive = $derived(Boolean(albumID) || isCatalogFilterActive(filter));

  onMount(() => {
    mounted = true;
    filter = { ...initialFilter };
    observedExternalFilter = JSON.stringify(initialFilter);
    observedExternalAlbum = albumID;
    if (enabled) void loadSources();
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
    requestGeneration += 1;
    requestController?.abort();
  });

  async function loadSources() {
    if (!enabled || loadState === 'loading') return;
    const { controller, generation } = beginRequest();
    sources = [];
    try {
      const found = await getFolders(fetch, controller.signal);
      if (!isCurrentRequest(controller, generation)) return;
      sources = found;
      loadState = 'ready';
    } catch {
      if (!isCurrentRequest(controller, generation)) return;
      loadState = 'error';
      message = 'Authorized sources could not be loaded. Your originals remain untouched.';
    }
  }

  async function loadFolder(reset: boolean) {
    const current = trail.at(-1);
    if (!enabled || !current || loadState === 'loading') return;
    const cursor = reset ? undefined : nextCursor;
    if (!reset && !cursor) return;
    const { controller, generation } = beginRequest();
    if (reset) {
      folders = [];
      photos = [];
      nextCursor = '';
    }
    try {
      const [folder, page] = await Promise.all([
        reset ? getFolder(current.id, fetch, controller.signal) : null,
        getTimeline({
          libraryIDs,
          albumID: albumID || undefined,
          ...filter,
          // A filter finds photos in the folders below as well.
          folder: { id: current.id, subfolders: filterActive },
          sort: 'filename_ascending',
          limit: 60,
          cursor
        }, fetch, controller.signal)
      ]);
      if (!isCurrentRequest(controller, generation)) return;
      if (folder) {
        trail = [...folder.path, { id: folder.id, name: folder.name }];
        folders = folder.folders;
      }
      photos = [...photos, ...page.items];
      nextCursor = page.next_cursor ?? '';
      loadState = 'ready';
    } catch {
      if (!isCurrentRequest(controller, generation)) return;
      loadState = 'error';
      message = 'This folder could not be loaded. Your originals remain untouched.';
    }
  }

  function beginRequest() {
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    const generation = ++requestGeneration;
    loadState = 'loading';
    message = '';
    return { controller, generation };
  }

  function isCurrentRequest(controller: AbortController, generation: number) {
    return !controller.signal.aborted && requestController === controller && requestGeneration === generation;
  }

  function resetListing() {
    requestGeneration += 1;
    requestController?.abort();
    selectedAssetID = null;
    reviewOrigin = null;
    loadState = 'idle';
    if (currentSource) void loadFolder(true);
    else void loadSources();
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

  function openSource(source: SourceFolder) {
    currentSource = source;
    open([source]);
  }

  function open(folders: FolderName[]) {
    trail = folders;
    resetListing();
  }

  function returnToSources() {
    currentSource = null;
    trail = [];
    resetListing();
  }

  function openFolderInTimeline() {
    const current = trail.at(-1);
    if (!currentSource || !current) return;
    ontimelinefolder({
      folderID: current.id,
      sourceKind: currentSource.kind === 'nextcloud' ? 'nextcloud_dav' : 'local_readonly',
      path: folderPath
    }, filter);
  }

  function retry() {
    if (currentSource) void loadFolder(empty);
    else void loadSources();
  }

  function sourceKindLabel(source: SourceFolder) {
    return source.kind === 'nextcloud' ? 'Connected folder' : 'Local read-only folder';
  }

  function libraryName(source: SourceFolder) {
    return taxonomyLibraries.find((library) => library.library_id === source.library)?.library_name ?? '';
  }

  function photoCountLabel(count: number) {
    return `${count} ready ${count === 1 ? 'photograph' : 'photographs'}`;
  }

  function itemMeta(item: TimelineItem) {
    return `${folderPath} · ${formatCaptureMetadata(item)}`;
  }

  function selectReviewItem(item: TimelineItem) {
    selectedAssetID = item.asset_id;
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
    const item = photos[index];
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
    selectedAssetID = null;
    const origin = reviewOrigin;
    reviewOrigin = null;
    await tick();
    origin?.focus();
    if (
      correctionChanged || sourceMutationChanged ||
      (preferenceChanged && (filter.favorite === true || filter.ratingMin !== undefined)) ||
      (libraryPreferenceChanged && (filter.libraryFavorite === true || filter.libraryRatingMin !== undefined))
    ) resetListing();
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
      <button class="secondary-action" type="button" onclick={retry}>Try again</button>
    </section>
  {:else if loadState === 'ready' && sources.length === 0}
    <section class="gallery-state" aria-live="polite">
      <span>✣</span><strong>No authorized sources yet</strong>
      <p>Photographs will appear here when a library source has been authorized and inspected.</p>
    </section>
  {:else}
    <section class="folders-source-list" aria-labelledby="authorized-sources-title" aria-busy={loadState === 'loading'}>
      <div class="folders-section-heading">
        <div><h2 id="authorized-sources-title">Authorized sources</h2></div>
        <span>{sources.length} {sources.length === 1 ? 'source' : 'sources'}</span>
      </div>
      <ul class="folders-source-grid" aria-label="Authorized sources">
        {#each sources as source (source.id)}
          <li>
            <button type="button" onclick={() => openSource(source)} aria-label={`Open ${source.name} in ${libraryName(source)}`}>
              <span class="folders-source-icon" aria-hidden="true">⌑</span>
              <span class="folders-source-copy"><strong>{source.name}</strong><span>{libraryName(source)}</span></span>
              <span class="folders-source-meta">{sourceKindLabel(source)} · {photoCountLabel(source.photos)}</span>
            </button>
          </li>
        {/each}
      </ul>
    </section>
  {/if}
{:else}
  <section class="page-heading folders-heading" aria-labelledby="folder-source-title">
    <div>
      <span class="eyebrow">{sourceKindLabel(currentSource)}</span>
      <h1 id="folder-source-title">{currentSource.name}</h1>
      <p>{libraryName(currentSource)} · {folderPath}</p>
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
      {#each trail as folder, index (folder.id)}
        <li>
          {#if index === trail.length - 1}
            <span aria-current="page">{folder.name}</span>
          {:else}
            <button type="button" onclick={() => open(trail.slice(0, index + 1))}>{folder.name}</button>
          {/if}
        </li>
      {/each}
    </ol>
  </nav>

  {#if refineOpen}<div id="folder-refinement"><CatalogFilterBar filter={filter} showSort={false} disabled={!enabled} {preferencesEnabled} {libraryPreferencesEnabled} {taxonomyTagsEnabled} {taxonomyLibraries} albumSelected={Boolean(albumID)} onremovealbum={onremovealbum} onapply={applyFilter} onreset={resetFilter} /></div>{/if}

  {#if loadState === 'loading' && empty}
    <section class="gallery-state" aria-live="polite" aria-busy="true">
      <span>✣</span><strong>Loading folder…</strong><p>Gathering immediate folders and direct photographs.</p>
    </section>
  {:else if loadState === 'error' && empty}
    <section class="gallery-state error" aria-live="assertive">
      <span>!</span><strong>Folder unavailable</strong><p>{message}</p>
      <button class="secondary-action" type="button" onclick={retry}>Try again</button>
    </section>
  {:else if loadState === 'ready' && (empty || filterActive && photos.length === 0)}
    <section class="gallery-state" aria-live="polite">
      <span>✣</span><strong>{filterActive ? 'No matches in this folder' : 'This folder is empty'}</strong>
      <p>{filterActive ? 'No ready photographs match the active filters.' : 'No immediate folders or ready photographs are available here.'}</p>
    </section>
  {:else}
    <section class="folder-entry-section" aria-labelledby="folder-entries-title" aria-busy={loadState === 'loading'}>
      <h2 id="folder-entries-title" class="sr-only">{folderPath}</h2>

      {#if folders.length}
        <section aria-labelledby="immediate-folders-title">
          <div class="folders-subheading"><h3 id="immediate-folders-title">Folders</h3><span>{folders.length} immediate</span></div>
          <ul class="folder-card-grid" aria-label="Immediate folders">
            {#each folders as folder (folder.id)}
              <li>
                <button type="button" onclick={() => open([...trail, folder])} aria-label={`Open folder ${folder.name}`}>
                  <span aria-hidden="true">⌑</span><strong>{folder.name}</strong><small>{photoCountLabel(folder.photos)}</small>
                </button>
              </li>
            {/each}
          </ul>
        </section>
      {/if}

      {#if photos.length}
        <section class="folder-photo-section" aria-labelledby="direct-photos-title">
          <div class="folders-subheading" class:sr-only={!folders.length}><h3 id="direct-photos-title">Photographs</h3><span>{photos.length} {filterActive ? 'here and in the folders below' : 'direct'}</span></div>
          <div
            class:mosaic={layout === 'mosaic'}
            class:grid={layout === 'grid'}
            class="photo-grid live-gallery"
            data-thumbnail-size={thumbnailSize}
          >
            {#each photos as photo (photo.asset_id)}
              <article class="photo-card live-card">
                <button type="button" aria-label={`Open ${photo.filename}`} onclick={(event) => openReview(photo, event.currentTarget)}>
                  <span class="photo-surface live-surface" style:aspect-ratio={layout === 'grid' ? '1 / 1' : `${photo.width} / ${photo.height}`}>
                    <PhotoPicture photo={photo} sizes={cardSizes(layout, thumbnailSize)} fit={layout === 'grid' ? 'cover' : 'contain'} />
                  </span>
                  {#if showDetails}
                    <span class="photo-caption"><strong>{photo.filename}</strong><span>{itemMeta(photo)}</span></span>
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
          {#if message}<p class="form-message error" role="alert">{message} <button class="quiet-action" type="button" onclick={retry}>Try again</button></p>{/if}
        </div>
      {/if}
    </section>
  {/if}
{/if}

{#if selected && selectedIndex >= 0}
  <ReviewWorkspace
    items={photos}
    {selectedIndex}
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
