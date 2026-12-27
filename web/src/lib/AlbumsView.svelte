<script lang="ts">
  import { onMount } from 'svelte';
  import { APIError, type Membership } from './auth';
  import {
    albumErrorMessage,
    createAlbum,
    getAlbumItems,
    getAlbumStatus,
    listAlbums,
    reorderBeforeOrdinal,
    type Album,
    type AlbumItem,
    type AlbumReorderAction,
    type AlbumStatus,
    type AlbumStatusV2,
    type AlbumStatusV3,
    updateAlbum
  } from './albums';
  import {
    requestDerivatives,
    type GalleryDerivative,
    type OrdinaryGalleryRecipe,
    type TimelineItem
  } from './gallery';
  import {
    formatLabel,
    formatsForRecipe,
    initialRequestFormats,
    nextFallbackFormat,
    selectRecipeRenditions,
    selectResponsiveCardRenditions
  } from './derivative-renditions';
  import DerivativeRendition from './DerivativeRendition.svelte';
  import ActionIcon from './ActionIcon.svelte';
  import PhotoOptionsMenu from './PhotoOptionsMenu.svelte';
  import GalleryDisplayControls, { type GalleryLayout, type ThumbnailSize } from './GalleryDisplayControls.svelte';
  import ReviewWorkspace from './ReviewWorkspace.svelte';
  import SmartAlbumsView from './SmartAlbumsView.svelte';
  import type { UploadRequest } from './uploads';

  let {
    memberships = [],
    csrfToken = '',
    enabled = true,
    albumCoversEnabled = false,
    albumCaptionsEnabled = false,
    albumReorderEnabled = false,
    smartAlbumsEnabled = false,
    editableLibraryIDs = [],
    captureDateCorrectionEnabled = false,
    locationAuthorityEnabled = false,
    tagEditableLibraryIDs = [],
    libraryPreferencesEnabled = false,
    preferencesEnabled = false,
    sourceMutationEnabled = false,
    reviewPregenerationEnabled = true,
    taxonomyTagsEnabled = false,
    albumWriteLibraryIDs = [],
    layout = 'mosaic',
    thumbnailSize = 'comfortable',
    showDetails = true,
    onlayoutchange = () => {},
    ondetailschange = () => {},
    onthumbnailsizechange = () => {},
    onbrowsetimeline = () => {},
    onsessionexpired = () => {},
    browserUploadEnabled = false,
    onuploadrequest = () => {}
  }: {
    memberships?: Membership[];
    csrfToken?: string;
    enabled?: boolean;
    albumCoversEnabled?: boolean;
    albumCaptionsEnabled?: boolean;
    albumReorderEnabled?: boolean;
    smartAlbumsEnabled?: boolean;
    editableLibraryIDs?: string[];
    captureDateCorrectionEnabled?: boolean;
    locationAuthorityEnabled?: boolean;
    tagEditableLibraryIDs?: string[];
    libraryPreferencesEnabled?: boolean;
    preferencesEnabled?: boolean;
    sourceMutationEnabled?: boolean;
    reviewPregenerationEnabled?: boolean;
    taxonomyTagsEnabled?: boolean;
    albumWriteLibraryIDs?: string[];
    layout?: GalleryLayout;
    thumbnailSize?: ThumbnailSize;
    showDetails?: boolean;
    onlayoutchange?: (layout: GalleryLayout) => void;
    ondetailschange?: (showDetails: boolean) => void;
    onthumbnailsizechange?: (thumbnailSize: ThumbnailSize) => void;
    onbrowsetimeline?: (albumID: string) => void;
    onsessionexpired?: () => void;
    browserUploadEnabled?: boolean;
    onuploadrequest?: (request: UploadRequest) => void;
  } = $props();

  type LoadState = 'idle' | 'loading' | 'ready' | 'error';

  let mounted = false;
  let selectedLibraryID = $state('');
  let albumKind = $state<'static' | 'smart'>('static');
  let reorderMode = $state(false);

  $effect(() => { void selectedLibraryID; reorderMode = false; });
  let albums = $state<Album[]>([]);
  let albumCursor = $state('');
  let selectedAlbumID = $state<string | null>(null);
  let selectedStatus = $state<AlbumStatus | AlbumStatusV2 | AlbumStatusV3 | null>(null);
  let albumItems = $state<AlbumItem[]>([]);
  let itemCursor = $state('');
  let listState = $state<LoadState>('idle');
  let itemState = $state<LoadState>('idle');
  let message = $state('');
  let commandMessage = $state('');
  let createName = $state('');
  let createOpen = $state(false);
  let createButton = $state<HTMLButtonElement>();
  let renameName = $state('');
  let createState = $state<'idle' | 'saving'>('idle');
  let commandState = $state<'idle' | 'saving'>('idle');
  let requestController: AbortController | null = null;
  let requestGeneration = 0;
  let observedLibraryIDs = '';
  let selectedAssetID = $state<string | null>(null);
  let reviewOrigin = $state<HTMLButtonElement | null>(null);
  let previewState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let previewMessage = $state('');
  let previewGeneration = 0;
  let reviewSourceMutationChanged = false;
  let sourceMutationRefreshRunning = false;
  let sourceMutationRefreshQueued = false;

  const selectedAlbum = $derived(
    selectedStatus?.album ?? albums.find((album) => album.id === selectedAlbumID) ?? null
  );
  const selectedItems = $derived(albumItems.map((entry) => entry.item));
  const selectedIndex = $derived(selectedAssetID ? selectedItems.findIndex((item) => item.asset_id === selectedAssetID) : -1);
  const canWrite = $derived(
    !!selectedAlbum && selectedLibraryID === selectedAlbum.library_id && albumWriteLibraryIDs.includes(selectedAlbum.library_id) && !selectedAlbum.archived
  );
  const canReorder = $derived(albumReorderEnabled && canWrite && itemState === 'ready' && commandState === 'idle');
  const selectedLibrary = $derived(memberships.find((membership) => membership.library_id === selectedLibraryID) ?? null);
  const groupedMemberships = $derived([...groupMemberships(memberships).entries()]);

  onMount(() => {
    mounted = true;
    synchronizeMemberships();
    return () => {
      mounted = false;
      requestGeneration += 1;
      requestController?.abort();
      previewGeneration += 1;
    };
  });

  $effect(() => {
    if (!mounted) return;
    const key = memberships.map((membership) => membership.library_id).sort().join(',');
    if (key === observedLibraryIDs) return;
    synchronizeMemberships();
  });

  function synchronizeMemberships() {
    const available = memberships.map((membership) => membership.library_id);
    observedLibraryIDs = [...available].sort().join(',');
    if (!available.includes(selectedLibraryID)) selectedLibraryID = available[0] ?? '';
    if (!selectedLibraryID) {
      albums = [];
      albumCursor = '';
      listState = 'ready';
      return;
    }
    void loadAlbums(true);
  }

  async function loadAlbums(reset: boolean) {
    const libraryID = selectedLibraryID;
    if (!enabled || !libraryID || (!reset && !albumCursor)) return;
    const requestedCursor = reset ? '' : albumCursor;
    const { controller, generation } = beginRequest();
    if (reset) {
      albums = [];
      albumCursor = '';
      selectedAlbumID = null;
      selectedStatus = null;
      resetItems();
    }
    message = '';
    try {
      const page = await listAlbums(libraryID, requestedCursor, 60, fetch, controller.signal, albumCoversEnabled, albumCaptionsEnabled);
      if (!isCurrentRequest(controller, generation)) return;
      albums = reset ? page.albums : [...albums, ...page.albums];
      albumCursor = page.next_cursor ?? '';
      listState = 'ready';
    } catch (error) {
      if (expireSession(error)) return;
      if (!isCurrentRequest(controller, generation)) return;
      listState = 'error';
      message = albumErrorMessage(error);
    }
  }

  async function openAlbum(album: Album) {
    if (selectedAlbumID === album.id && selectedStatus) return;
    selectedAlbumID = album.id;
    selectedStatus = null;
    renameName = '';
    resetItems();
    const { controller, generation } = beginRequest();
    try {
      const status = await getAlbumStatus(album.id, fetch, controller.signal, albumCoversEnabled, albumCaptionsEnabled);
      if (!isCurrentRequest(controller, generation)) return;
      selectedStatus = status;
      await loadItems(true, controller, generation);
    } catch (error) {
      if (expireSession(error)) return;
      if (!isCurrentRequest(controller, generation)) return;
      itemState = 'error';
      message = albumErrorMessage(error);
    }
  }

  async function loadItems(reset: boolean, suppliedController?: AbortController, suppliedGeneration?: number) {
    const albumID = selectedAlbumID;
    if (!albumID || (!reset && !itemCursor)) return;
    const controller = suppliedController ?? beginRequest().controller;
    const generation = suppliedGeneration ?? requestGeneration;
    const requestedCursor = reset ? '' : itemCursor;
    if (reset) {
      albumItems = [];
      itemCursor = '';
    }
    itemState = 'loading';
    try {
      const page = await getAlbumItems(albumID, requestedCursor, 60, fetch, controller.signal, albumCoversEnabled, albumCaptionsEnabled);
      if (!isCurrentRequest(controller, generation) || selectedAlbumID !== albumID) return;
      albumItems = reset ? page.items : [...albumItems, ...page.items];
      itemCursor = page.next_cursor ?? '';
      if (selectedStatus) {
        const cover = selectedStatus.album.cover;
        selectedStatus = {
          ...selectedStatus,
          album: { ...page.album, ...(cover ? { cover } : {}) }
        };
      }
      itemState = 'ready';
    } catch (error) {
      if (expireSession(error)) return;
      if (!isCurrentRequest(controller, generation) || selectedAlbumID !== albumID) return;
      itemState = 'error';
      message = albumErrorMessage(error);
    }
  }

  function beginRequest() {
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    const generation = ++requestGeneration;
    listState = listState === 'ready' ? listState : 'loading';
    return { controller, generation };
  }

  function isCurrentRequest(controller: AbortController, generation: number) {
    return mounted && !controller.signal.aborted && requestController === controller && requestGeneration === generation;
  }

  function expireSession(error: unknown) {
    if (!(error instanceof APIError) || error.status !== 401) return false;
    onsessionexpired();
    return true;
  }

  function resetItems() {
    itemState = 'idle';
    albumItems = [];
    itemCursor = '';
    selectedAssetID = null;
    reviewOrigin = null;
    previewState = 'idle';
    previewMessage = '';
    previewGeneration += 1;
  }

  async function create(event: SubmitEvent) {
    event.preventDefault();
    const libraryID = selectedLibraryID;
    const name = createName.trim();
    if (!libraryID || !name || createState === 'saving' || !albumWriteLibraryIDs.includes(libraryID)) return;
    createState = 'saving';
    commandMessage = 'Creating album…';
    try {
      const status = await createAlbum(libraryID, name, csrfToken, { fetcher: fetch });
      createName = '';
      createOpen = false;
      createButton?.focus();
      commandMessage = 'Album created.';
      selectedAlbumID = status.album.id;
      selectedStatus = status;
      resetItems();
      await loadAlbums(true);
      const current = albums.find((album) => album.id === status.album.id) ?? status.album;
      await openAlbum(current);
    } catch (error) {
      if (expireSession(error)) return;
      commandMessage = albumErrorMessage(error);
    } finally {
      createState = 'idle';
    }
  }

  async function rename(event: SubmitEvent) {
    event.preventDefault();
    const album = selectedAlbum;
    const name = renameName.trim();
    if (!album || !name || commandState === 'saving' || !canWrite) return;
    await command({ operation: 'rename', expected_generation: album.generation, name });
    renameName = '';
  }

  async function changeState(operation: 'archive' | 'reactivate') {
    const album = selectedAlbum;
    if (!album || commandState === 'saving') return;
    if (operation === 'archive' && !canWrite) return;
    if (operation === 'reactivate' && !albumWriteLibraryIDs.includes(album.library_id)) return;
    await command({ operation, expected_generation: album.generation });
  }

  async function command(command: Parameters<typeof updateAlbum>[1]) {
    const album = selectedAlbum;
    if (!album) return;
    commandState = 'saving';
    commandMessage = 'Saving album…';
    try {
      const status = await updateAlbum(album.id, command, csrfToken, { fetcher: fetch });
      const statusAlbumID = status.album.id;
      selectedStatus = status;
      selectedAlbumID = statusAlbumID;
      commandMessage = 'Album saved.';
      await loadAlbums(true);
      // The command response is deliberately the compatible v1 shape. Rebind
      // the selected status to the freshly authorized negotiated list
      // projection so a cover cleared by a membership command cannot remain.
      const projectedAlbum = albums.find((candidate) => candidate.id === statusAlbumID);
      if (projectedAlbum) selectedStatus = { ...status, album: projectedAlbum };
      if (status.album.archived) {
        selectedStatus = projectedAlbum ? { ...status, album: projectedAlbum } : status;
        selectedAlbumID = statusAlbumID;
        resetItems();
      } else {
        selectedStatus = projectedAlbum ? { ...status, album: projectedAlbum } : status;
        selectedAlbumID = statusAlbumID;
        await loadItems(true);
      }
    } catch (error) {
      if (expireSession(error)) return;
      if (error instanceof APIError && error.status === 409) {
        commandMessage = 'This album changed elsewhere. Reloading its current state…';
        await reloadSelectedAlbum();
      } else {
        commandMessage = albumErrorMessage(error);
      }
    } finally {
      commandState = 'idle';
    }
  }

  async function moveItem(index: number, action: AlbumReorderAction) {
    const album = selectedAlbum;
    const entry = albumItems[index];
    if (!album || !entry || !canReorder) return;
    const beforeOrdinal = reorderBeforeOrdinal(albumItems, index, action, !!itemCursor);
    if (beforeOrdinal === null) return;
    const moveCommand = {
      operation: 'move_member' as const,
      expected_generation: album.generation,
      asset_id: entry.item.asset_id,
      revision_id: entry.item.revision_id,
      ...(beforeOrdinal === undefined ? {} : { before_ordinal: beforeOrdinal })
    };
    await command(moveCommand);
  }

  async function reloadSelectedAlbum() {
    const albumID = selectedAlbumID;
    if (!albumID) return;
    const { controller, generation } = beginRequest();
    try {
      const status = await getAlbumStatus(albumID, fetch, controller.signal, albumCoversEnabled, albumCaptionsEnabled);
      if (!isCurrentRequest(controller, generation)) return;
      selectedStatus = status;
      resetItems();
      if (!status.album.archived) await loadItems(true, controller, generation);
    } catch (error) {
      if (expireSession(error)) return;
      if (isCurrentRequest(controller, generation)) commandMessage = albumErrorMessage(error);
    }
  }

  function selectReview(item: TimelineItem, origin: HTMLButtonElement) {
    reviewOrigin = origin;
    reviewSourceMutationChanged = false;
    selectReviewItem(item);
  }

  function selectReviewItem(item: TimelineItem) {
    selectedAssetID = item.asset_id;
    previewState = 'loading';
    previewMessage = 'Preparing a display-sized preview…';
    const generation = ++previewGeneration;
    const recipe: OrdinaryGalleryRecipe = 'lightbox';
    void preparePreview(item, generation, recipe, initialRequestFormats(item, recipe));
  }

  async function preparePreview(
    item: TimelineItem,
    generation: number,
    recipe: OrdinaryGalleryRecipe,
    formats: GalleryDerivative['format'][]
  ) {
    try {
      for (let attempt = 0; attempt < 40; attempt += 1) {
        const result = await requestDerivatives(item.asset_id, recipe, formats, csrfToken, fetch);
        if (generation !== previewGeneration || selectedAssetID !== item.asset_id) return;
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
            previewMessage = 'The larger preview could not be generated; the available album rendition remains usable.';
          }
          return;
        }
        await new Promise((resolve) => window.setTimeout(resolve, 750));
      }
      if (generation === previewGeneration && previewState === 'loading') {
        previewMessage = 'The larger preview is still processing; the available album rendition remains usable.';
      }
    } catch (error) {
      if (expireSession(error)) return;
      if (generation !== previewGeneration || selectedAssetID !== item.asset_id) return;
      previewState = 'error';
      previewMessage = 'The larger preview could not be requested; the available album rendition remains usable.';
    }
  }

  function mergeReadyDerivatives(assetID: string, ready: GalleryDerivative[]) {
    albumItems = albumItems.map((entry) => {
      if (entry.item.asset_id !== assetID) return entry;
      const replacements = new Map(ready.map((derivative) => [`${derivative.recipe}:${derivative.format}`, derivative]));
      const retained = entry.item.derivatives.filter((derivative) => !replacements.has(`${derivative.recipe}:${derivative.format}`));
      return { ...entry, item: { ...entry.item, derivatives: [...retained, ...ready] } };
    });
  }

  function handlePreviewImageError(derivative: GalleryDerivative) {
    const item = selectedItems.find((candidate) => candidate.asset_id === selectedAssetID);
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
    const generation = ++previewGeneration;
    void preparePreview(item, generation, derivative.recipe, [nextFormat]);
  }

  function selectReviewIndex(index: number) {
    const item = selectedItems[index];
    if (item) selectReviewItem(item);
  }

  function closeReview() {
    const sourceMutationChanged = reviewSourceMutationChanged;
    reviewSourceMutationChanged = false;
    selectedAssetID = null;
    previewGeneration += 1;
    previewState = 'idle';
    previewMessage = '';
    reviewOrigin?.focus();
    reviewOrigin = null;
    if (sourceMutationChanged) refreshAlbumAfterSourceMutation();
  }

  function handleSourceMutationChange() {
    // Review remains open while the accepted command reaches a terminal
    // state. Refresh the album projection once, when Review closes.
    reviewSourceMutationChanged = true;
    if (selectedAssetID === null) {
      reviewSourceMutationChanged = false;
      refreshAlbumAfterSourceMutation();
    }
  }

  function refreshAlbumAfterSourceMutation() {
    if (!mounted || !selectedAlbumID) return;
    if (sourceMutationRefreshRunning) {
      sourceMutationRefreshQueued = true;
      return;
    }
    sourceMutationRefreshRunning = true;
    void refreshAlbumAfterMembershipChange().finally(() => {
      sourceMutationRefreshRunning = false;
      if (sourceMutationRefreshQueued) {
        sourceMutationRefreshQueued = false;
        refreshAlbumAfterSourceMutation();
      }
    });
  }

  function itemMeta(item: TimelineItem) {
    return `${item.library_name} · ${selectedAlbum?.name ?? 'Album'}`;
  }

  async function refreshAlbumAfterMembershipChange() {
    const albumID = selectedAlbumID;
    if (!albumID) return;
    const { controller, generation } = beginRequest();
    try {
      const status = await getAlbumStatus(albumID, fetch, controller.signal, albumCoversEnabled, albumCaptionsEnabled);
      if (!isCurrentRequest(controller, generation)) return;
      selectedStatus = status;
      if (status.album.archived) {
        albumItems = [];
        itemCursor = '';
        selectedAssetID = null;
        return;
      }
      await loadItems(true, controller, generation);
      if (selectedAssetID && !albumItems.some((entry) => entry.item.asset_id === selectedAssetID)) {
        selectedAssetID = null;
        previewGeneration += 1;
        previewState = 'idle';
        previewMessage = '';
      }
    } catch (error) {
      if (expireSession(error)) return;
      if (isCurrentRequest(controller, generation)) message = albumErrorMessage(error);
    }
  }

  function groupMemberships(values: Membership[]) {
    return values.reduce((groups, membership) => {
      const group = groups.get(membership.library_name) ?? [];
      group.push(membership);
      groups.set(membership.library_name, group);
      return groups;
    }, new Map<string, Membership[]>());
  }
</script>

{#if !enabled}
  <section class="gallery-state" aria-live="polite"><span>✣</span><strong>Albums unavailable</strong><p>Albums are not enabled on this installation.</p></section>
{:else if !memberships.length}
  <section class="gallery-state" aria-live="polite"><span>✣</span><strong>No libraries assigned</strong><p>Ask an administrator for access to a library before creating an album.</p></section>
{:else}
  <section class="page-heading albums-heading" aria-labelledby="albums-title">
    <div><h1 id="albums-title">Albums</h1></div>
    <div class="albums-heading-actions">
      <label class="album-library-select"><span>Library</span><select bind:value={selectedLibraryID} onchange={() => void loadAlbums(true)}>
        {#each groupedMemberships as [libraryName, libraryMemberships] (libraryName)}<optgroup label={libraryName}>{#each libraryMemberships as membership (membership.library_id)}<option value={membership.library_id}>{membership.library_name}</option>{/each}</optgroup>{/each}
      </select></label>
      {#if browserUploadEnabled}<button class="secondary-action compact-action" type="button" aria-label="Upload photographs" title="Upload photographs" onclick={(event) => onuploadrequest({ opener: event.currentTarget as HTMLElement })}><ActionIcon name="upload" /></button>{/if}
      <PhotoOptionsMenu id="albums-display-options" label="Album display options">
        <GalleryDisplayControls {layout} {showDetails} {thumbnailSize} {onlayoutchange} {ondetailschange} {onthumbnailsizechange} />
      </PhotoOptionsMenu>
    </div>
  </section>

  {#if smartAlbumsEnabled}
    <div class="album-kind-switch" role="group" aria-label="Album type">
      <button class="quiet-action" type="button" aria-pressed={albumKind === 'static'} onclick={() => (albumKind = 'static')}>Albums</button>
      <button class="quiet-action" type="button" aria-pressed={albumKind === 'smart'} onclick={() => (albumKind = 'smart')}>Smart albums</button>
    </div>
  {/if}
  {#if albumKind === 'static' || !smartAlbumsEnabled}
  <section class="albums-layout" aria-busy={listState === 'loading' || itemState === 'loading'}>
    <aside class="albums-list" aria-labelledby="album-list-title">
      <div class="albums-list-heading"><h2 id="album-list-title">Albums <span class="album-count">{albums.length}</span></h2>
        {#if albumWriteLibraryIDs.includes(selectedLibraryID)}<button bind:this={createButton} class="secondary-action compact-action" type="button" aria-label={createOpen ? 'Cancel new album' : 'New album'} title={createOpen ? 'Cancel new album' : 'New album'} aria-expanded={createOpen} aria-controls="new-album-form" onclick={() => (createOpen = !createOpen)}><ActionIcon name={createOpen ? 'close' : 'plus'} /></button>{/if}
      </div>
      {#if createOpen && albumWriteLibraryIDs.includes(selectedLibraryID)}
        <form id="new-album-form" class="album-create-form" onsubmit={create}>
          <label><span class="sr-only">New album name</span><input bind:value={createName} maxlength="160" placeholder="New album name" required disabled={createState === 'saving'} /></label>
          <button class="primary-action" type="submit" disabled={createState === 'saving' || !createName.trim()}>{createState === 'saving' ? 'Creating…' : 'Create'}</button>
        </form>
      {/if}
      {#if listState === 'loading' && !albums.length}<p class="album-status" role="status">Loading albums…</p>
      {:else if listState === 'error' && !albums.length}<p class="album-status error" role="alert">{message} <button type="button" onclick={() => void loadAlbums(true)}>Try again</button></p>
      {:else if listState === 'ready' && !albums.length}<p class="album-status">No albums in this library yet.</p>
      {:else}<ul class="album-list-items">{#each albums as album (album.id)}<li><button class:current={album.id === selectedAlbumID} type="button" onclick={() => { reorderMode = false; void openAlbum(album); }}><strong>{album.name}</strong>{#if album.archived}<span>Archived</span>{/if}</button></li>{/each}</ul>{/if}
      {#if albumCursor}<button class="secondary-action" type="button" disabled={listState === 'loading'} onclick={() => void loadAlbums(false)}>{listState === 'loading' ? 'Loading…' : 'Load more albums'}</button>{/if}
    </aside>

    <section class="album-detail" aria-labelledby="selected-album-title">
      {#if !selectedAlbum}<div class="album-empty"><span>✣</span><strong>Select an album</strong><p>Choose an album to browse its current photographs.</p></div>
      {:else}
        <header class="album-detail-heading"><div>{#if selectedAlbum.archived}<span class="eyebrow">Archived album</span>{/if}<h2 id="selected-album-title">{selectedAlbum.name}</h2><p>{albumItems.length} photographs loaded</p></div><div class="album-actions">
          {#if albumReorderEnabled && canWrite}<button class="secondary-action" type="button" aria-pressed={reorderMode} onclick={() => (reorderMode = !reorderMode)}>{reorderMode ? 'Done reordering' : 'Reorder'}</button>{/if}
          <PhotoOptionsMenu id="selected-album-options" label="Album actions"><button class="secondary-action" type="button" onclick={() => onbrowsetimeline(selectedAlbum.id)}>Browse in Timeline</button>
          {#if canWrite}<form class="album-rename-form" onsubmit={rename}><input bind:value={renameName} maxlength="160" aria-label="Rename album" placeholder="New name" required disabled={commandState === 'saving'} /><button class="secondary-action" type="submit" disabled={commandState === 'saving'}>Rename</button></form><button class="secondary-action" type="button" disabled={commandState === 'saving'} onclick={() => void changeState('archive')}>Archive</button>
          {:else if selectedAlbum.archived && albumWriteLibraryIDs.includes(selectedAlbum.library_id)}<button class="secondary-action" type="button" disabled={commandState === 'saving'} onclick={() => void changeState('reactivate')}>Reactivate</button>
          {:else if !selectedAlbum.archived}<span class="album-readonly">View only</span>{/if}
          </PhotoOptionsMenu>
        </div></header>
        {#if commandMessage}<p class:form-message={true} class:error={commandMessage.includes('could not') || commandMessage.includes('changed')} role="status">{commandMessage}</p>{/if}
        {#if albumCoversEnabled && selectedAlbum.cover}
          {@const coverRenditions = selectRecipeRenditions(selectedAlbum.cover, ['catalogue', 'dense', 'micro'])}
          <section class="album-cover-card" aria-labelledby="album-cover-title">
            <div class="album-cover-heading"><div><span class="eyebrow">Current cover</span><h3 id="album-cover-title">{selectedAlbum.cover.filename}</h3></div><span>Authorized preview</span></div>
            <div class="album-cover-preview" style:aspect-ratio={`${selectedAlbum.cover.width} / ${selectedAlbum.cover.height}`}>
              {#if coverRenditions.derivatives.length}
                <DerivativeRendition derivatives={coverRenditions.derivatives} formats={coverRenditions.formats} alt={`Album cover: ${selectedAlbum.cover.filename}`} loading="lazy" decoding="async" objectPosition={`${selectedAlbum.cover.focal_x * 100}% ${selectedAlbum.cover.focal_y * 100}%`} />
              {:else}<span class="preview-pending">Cover preview queued</span>{/if}
            </div>
          </section>
        {/if}
        {#if itemState === 'loading' && !albumItems.length}<p class="album-status" role="status">Loading photographs…</p>
        {:else if itemState === 'error' && !albumItems.length}<p class="album-status error" role="alert">{message} <button type="button" onclick={() => void reloadSelectedAlbum()}>Reload album</button></p>
        {:else if itemState === 'ready' && !albumItems.length}<p class="album-status">This album has no visible photographs yet.</p>
        {:else}
          <div class:mosaic={layout === 'mosaic'} class:grid={layout === 'grid'} class="photo-grid live-gallery album-photo-grid" data-thumbnail-size={thumbnailSize}>
            {#each albumItems as entry, index (entry.item.asset_id)}
              {@const cardRenditions = selectResponsiveCardRenditions(entry.item, layout, thumbnailSize)}
              <article class="photo-card live-card">
                <button type="button" aria-label={`Open ${entry.item.filename}`} onclick={(event) => selectReview(entry.item, event.currentTarget)}>
                  <span class="photo-surface live-surface" style:aspect-ratio={layout === 'grid' ? '1 / 1' : `${entry.item.width} / ${entry.item.height}`}>
                    {#if cardRenditions.derivatives.length}
                      <DerivativeRendition
                        derivatives={cardRenditions.derivatives}
                        formats={cardRenditions.formats}
                        alt=""
                        loading="lazy"
                        decoding="async"
                        draggable={false}
                        objectFit={layout === 'grid' ? 'cover' : 'contain'}
                        objectPosition={`${entry.item.focal_x * 100}% ${entry.item.focal_y * 100}%`}
                        responsive={cardRenditions.responsive}
                      />
                      <span class="format-chip">{formatLabel(cardRenditions.derivatives, cardRenditions.formats)}</span>
                    {:else}<span class="preview-pending">Preview queued</span>{/if}
                  </span>
                  {#if showDetails}
                    <span class="photo-caption"><strong>{entry.item.filename}</strong><span>#{entry.ordinal} · {entry.item.library_name}</span>{#if albumCaptionsEnabled && entry.caption}<span class="album-member-caption">{entry.caption}</span>{/if}</span>
                  {/if}
                </button>
                {#if reorderMode && albumReorderEnabled && canWrite && itemState === 'ready'}
                  <div class="album-reorder-controls" aria-label={`Reorder ${entry.item.filename}`}>
                    <button class="secondary-action" type="button" disabled={!canReorder || reorderBeforeOrdinal(albumItems, index, 'earlier', !!itemCursor) === null} onclick={() => void moveItem(index, 'earlier')}>Move earlier</button>
                    <button class="secondary-action" type="button" disabled={!canReorder || reorderBeforeOrdinal(albumItems, index, 'later', !!itemCursor) === null} onclick={() => void moveItem(index, 'later')}>Move later</button>
                    <button class="secondary-action" type="button" disabled={!canReorder || reorderBeforeOrdinal(albumItems, index, 'start', !!itemCursor) === null} onclick={() => void moveItem(index, 'start')}>Move to start</button>
                    <button class="secondary-action" type="button" disabled={!canReorder || reorderBeforeOrdinal(albumItems, index, 'end', !!itemCursor) === null} onclick={() => void moveItem(index, 'end')}>Move to end</button>
                  </div>
                {/if}
              </article>
            {/each}
          </div>
        {/if}
        {#if itemCursor}<div class="gallery-more"><button class="secondary-action" type="button" disabled={itemState === 'loading'} onclick={() => void loadItems(false)}>{itemState === 'loading' ? 'Loading…' : 'Load more photographs'}</button></div>{/if}
      {/if}
    </section>
  </section>
  {:else}
    <SmartAlbumsView
      libraryID={selectedLibraryID}
      libraryName={selectedLibrary?.library_name ?? ''}
      {memberships}
      staticAlbums={albums}
      {layout}
      {thumbnailSize}
      {showDetails}
      {csrfToken}
      enabled={smartAlbumsEnabled}
      {editableLibraryIDs}
      {captureDateCorrectionEnabled}
      {locationAuthorityEnabled}
      {taxonomyTagsEnabled}
      {tagEditableLibraryIDs}
      albumsEnabled={enabled}
      {albumCoversEnabled}
      {albumCaptionsEnabled}
      {preferencesEnabled}
      {libraryPreferencesEnabled}
      {sourceMutationEnabled}
      {reviewPregenerationEnabled}
      smartAlbumWriteLibraryIDs={albumWriteLibraryIDs}
      {browserUploadEnabled}
      {onuploadrequest}
      {onsessionexpired}
    />
  {/if}
{/if}

{#if selectedAssetID && selectedIndex >= 0}
  <ReviewWorkspace
    items={selectedItems}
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
    albumsEnabled={enabled}
    {albumCoversEnabled}
    {albumCaptionsEnabled}
    {albumWriteLibraryIDs}
    {preferencesEnabled}
    {libraryPreferencesEnabled}
    {sourceMutationEnabled}
    {reviewPregenerationEnabled}
    {browserUploadEnabled}
    {onuploadrequest}
    onimageerror={handlePreviewImageError}
    onselect={selectReviewIndex}
    onalbummembershipchange={() => void refreshAlbumAfterMembershipChange()}
    onsourcemutationchange={handleSourceMutationChange}
    onclose={closeReview}
  />
{/if}

<style>
  .album-kind-switch { display: flex; gap: 8px; margin-bottom: 16px; border-bottom: 1px solid var(--line); }
  .album-kind-switch button { min-height: 44px; padding: 8px 12px; border-radius: 0; }
  .album-kind-switch [aria-pressed="true"] { color: var(--ink); box-shadow: inset 0 -2px var(--accent); }

  .albums-heading { align-items: end; }
  .albums-heading-actions { display: flex; flex-wrap: wrap; justify-content: end; align-items: end; gap: 9px; }
  .album-library-select, .album-create-form, .album-rename-form { display: flex; flex-wrap: wrap; gap: 7px; align-items: end; }
  .album-library-select { flex-direction: column; align-items: start; color: var(--ink-muted); font-size: 10px; font-weight: 750; }
  .album-library-select select, .album-create-form input, .album-rename-form input { min-width: 0; min-height: 34px; padding: 0 9px; border: 1px solid var(--line-strong); border-radius: 7px; color: var(--ink); background: var(--paper); font: inherit; }
  .album-create-form input, .album-rename-form input { flex: 1 1 150px; }
  .albums-layout { display: grid; grid-template-columns: minmax(210px, .33fr) minmax(0, 1fr); gap: 24px; }
  .albums-list, .album-detail { min-width: 0; }
  .albums-list { display: grid; align-content: start; gap: 13px; }
  .albums-list-heading, .album-detail-heading { display: flex; flex-wrap: wrap; align-items: end; justify-content: space-between; gap: 12px; }
  .album-detail-heading > div { min-width: 0; }
  .album-detail-heading > div:first-child { flex: 1 1 180px; }
  .albums-list-heading h2, .album-detail-heading h2 { margin: 4px 0 0; font-family: inherit; font-size: 18px; font-weight: 600; letter-spacing: -.025em; }
  .album-count, .album-detail-heading p { color: var(--ink-faint); font-size: 11px; }
  .album-create-form button, .album-rename-form button { min-height: 34px; padding: 0 10px; font-size: 10px; }
  .album-list-items { display: grid; gap: 4px; margin: 0; padding: 0; list-style: none; }
  .album-list-items button { display: grid; width: 100%; gap: 3px; padding: 10px; border: 1px solid transparent; border-radius: 8px; color: var(--ink-soft); background: transparent; text-align: left; font: inherit; }
  .album-list-items button:hover, .album-list-items button.current { border-color: var(--line-strong); background: var(--purple-soft); }
  .album-list-items strong { overflow: hidden; color: var(--ink); font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
  .album-list-items span, .album-readonly { color: var(--ink-muted); font-size: 10px; }
  .album-status { color: var(--ink-muted); font-size: 11px; }
  .album-status.error, .error { color: var(--danger, #8b3d36); }
  .album-status button { color: inherit; text-decoration: underline; }
  .album-detail { display: grid; align-content: start; gap: 15px; }
  .album-actions { display: flex; flex-wrap: wrap; justify-content: end; gap: 7px; }
  .album-actions > button { min-height: 30px; padding: 0 9px; font-size: 10px; }
  .album-cover-card { display: grid; gap: 8px; max-width: 390px; padding: 10px; border: 1px solid var(--line-strong); border-radius: 9px; background: var(--purple-soft); }
  .album-cover-heading { display: flex; align-items: end; justify-content: space-between; gap: 10px; }
  .album-cover-heading h3 { margin: 3px 0 0; overflow: hidden; color: var(--ink); font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
  .album-cover-heading > span { color: var(--ink-muted); font-size: 9px; }
  .album-cover-preview { display: grid; place-items: center; overflow: hidden; min-height: 90px; max-height: 220px; border-radius: 6px; background: color-mix(in srgb, var(--paper) 75%, var(--ink)); }
  .album-cover-preview :global(picture), .album-cover-preview :global(img) { display: block; width: 100%; height: 100%; }
  .album-cover-preview :global(img) { object-fit: cover; }
  .album-photo-grid { margin-top: 2px; }
  .album-reorder-controls { display: flex; flex-wrap: wrap; gap: 4px; padding-top: 5px; }
  .album-reorder-controls button { min-height: 27px; padding: 0 6px; font-size: 9px; }
  .album-member-caption { overflow: hidden; color: var(--ink-muted); font-size: 10px; text-overflow: ellipsis; white-space: nowrap; }
  .album-empty { display: grid; justify-items: start; gap: 7px; padding: 32px 0; color: var(--ink-muted); }
  .album-empty strong { color: var(--ink); font-family: inherit; font-size: 18px; font-weight: 600; }
  .album-empty p { margin: 0; font-size: 11px; }
  @media (max-width: 680px) { .album-reorder-controls button, .album-actions > button, .album-create-form button, .album-rename-form button { min-height: 44px; } }
  @media (max-width: 850px) { .albums-layout { grid-template-columns: 1fr; gap: 20px; } .albums-list { gap: 8px; } .albums-list-heading h2 { font-size: 14px; } .album-list-items { display: flex; overflow-x: auto; padding-bottom: 4px; } .album-list-items li { flex: 0 0 160px; } .album-list-items button { min-height: 44px; } .album-detail-heading { align-items: start; } .album-actions { justify-content: start; } }
</style>
