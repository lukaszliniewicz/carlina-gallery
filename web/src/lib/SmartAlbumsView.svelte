<script lang="ts">
  import PhotoOptionsMenu from './PhotoOptionsMenu.svelte';
  import { onMount, tick } from 'svelte';
  import { APIError, type Membership } from './auth';
  import CatalogFilterBar from './CatalogFilterBar.svelte';
  import { CATALOG_SORTS, DEFAULT_CATALOG_SORT, normalizeFilenameQuery, type CatalogFilter, type CatalogSort } from './catalog-query';
  import {
    formatLabel,
    formatsForRecipe,
    initialRequestFormats,
    nextFallbackFormat,
    selectResponsiveCardRenditions
  } from './derivative-renditions';
  import type { GalleryLayout, ThumbnailSize } from './GalleryDisplayControls.svelte';
  import {
    requestDerivatives,
    type GalleryDerivative,
    type OrdinaryGalleryRecipe,
    type TimelineItem
  } from './gallery';
  import ReviewWorkspace from './ReviewWorkspace.svelte';
  import DerivativeRendition from './DerivativeRendition.svelte';
  import {
    createSmartAlbum,
    getSmartAlbumItems,
    getSmartAlbumStatus,
    isSmartAlbumStatus,
    listSmartAlbums,
    smartAlbumErrorMessage,
    smartAlbumCanRestore,
    smartAlbumDefinitionChanges,
    smartAlbumExpressionFromCatalogValues,
    smartAlbumExpressionIsMeaningful,
    smartAlbumExpressionSummary,
    smartAlbumRequestIsCurrent,
    updateSmartAlbum,
    type SmartAlbum,
    type SmartAlbumExpression,
    type SmartAlbumHistoryEntry,
    type SmartAlbumItemPage,
    type SmartAlbumStatus
  } from './smart-albums';
  import type { UploadRequest } from './uploads';

  let {
    libraryID = '',
    memberships = [],
    staticAlbums = [],
    csrfToken = '',
    enabled = false,
    taxonomyTagsEnabled = false,
    editableLibraryIDs = [],
    captureDateCorrectionEnabled = false,
    locationAuthorityEnabled = false,
    tagEditableLibraryIDs = [],
    albumsEnabled = false,
    albumCoversEnabled = false,
    albumCaptionsEnabled = false,
    preferencesEnabled = false,
    libraryPreferencesEnabled = false,
    sourceMutationEnabled = false,
    reviewPregenerationEnabled = true,
    smartAlbumWriteLibraryIDs = [],
    layout = 'mosaic',
    thumbnailSize = 'comfortable',
    showDetails = true,
    onsessionexpired = () => {},
    browserUploadEnabled = false,
    onuploadrequest = () => {}
  }: {
    libraryID?: string;
    libraryName?: string;
    memberships?: Membership[];
    staticAlbums?: SmartAlbum[] | Array<{ id: string; library_id: string; name: string; archived?: boolean }>;
    csrfToken?: string;
    enabled?: boolean;
    taxonomyTagsEnabled?: boolean;
    editableLibraryIDs?: string[];
    captureDateCorrectionEnabled?: boolean;
    locationAuthorityEnabled?: boolean;
    tagEditableLibraryIDs?: string[];
    albumsEnabled?: boolean;
    albumCoversEnabled?: boolean;
    albumCaptionsEnabled?: boolean;
    preferencesEnabled?: boolean;
    libraryPreferencesEnabled?: boolean;
    sourceMutationEnabled?: boolean;
    reviewPregenerationEnabled?: boolean;
    smartAlbumWriteLibraryIDs?: string[];
    layout?: GalleryLayout;
    thumbnailSize?: ThumbnailSize;
    showDetails?: boolean;
    onsessionexpired?: () => void;
    browserUploadEnabled?: boolean;
    onuploadrequest?: (request: UploadRequest) => void;
  } = $props();

  type LoadState = 'idle' | 'loading' | 'ready' | 'error';

  let mounted = false;
  let observedLibraryID = '';
  let smartAlbums = $state<SmartAlbum[]>([]);
  let smartAlbumCursor = $state('');
  let selectedSmartAlbumID = $state<string | null>(null);
  let selectedStatus = $state<SmartAlbumStatus | null>(null);
  let selectedProjectionUnavailable = $state(false);
  let smartItems = $state<SmartAlbumItemPage['items']>([]);
  let smartItemCursor = $state('');
  let listState = $state<LoadState>('idle');
  let itemState = $state<LoadState>('idle');
  let message = $state('');
  let commandMessage = $state('');
  let editorMessage = $state('');
  let createName = $state('');
  let renameName = $state('');
  let draftName = $state('');
  let draftTerms = $state('');
  let draftAfter = $state('');
  let draftBefore = $state('');
  let draftSort = $state<CatalogSort>(DEFAULT_CATALOG_SORT);
  let draftStaticAlbumID = $state('');
  let draftTagFilter = $state<CatalogFilter>({});
  let editorOpen = $state(false);
  let editorMode = $state<'create' | 'edit'>('create');
  let createState = $state<'idle' | 'saving'>('idle');
  let commandState = $state<'idle' | 'saving'>('idle');
  let requestController: AbortController | null = null;
  let requestGeneration = 0;
  let selectedAssetID = $state<string | null>(null);
  let reviewOrigin = $state<HTMLButtonElement | null>(null);
  let previewState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let previewMessage = $state('');
  let previewController: AbortController | null = null;
  let previewGeneration = 0;
  let reviewDynamicMembershipContext = $state('');
  let reviewRefreshRequested = 0;
  let reviewRefreshCompleted = 0;
  let reviewRefreshRunning = false;
  let reviewFocusPending = false;
  let reviewRefreshFailed = $state(false);
  let refreshRecoveryTarget = $state<HTMLElement | null>(null);
  let historyOpen = $state(false);

  const selectedSmartAlbum = $derived(
    selectedProjectionUnavailable
      ? null
      : selectedStatus?.album ?? smartAlbums.find((album) => album.id === selectedSmartAlbumID) ?? null
  );
  const selectedStaticAlbumName = $derived(
    selectedSmartAlbum?.expression.static_album_id
      ? staticAlbums.find((album) => album.id.toLowerCase() === selectedSmartAlbum.expression.static_album_id?.toLowerCase())?.name
      : undefined
  );
  const canWrite = $derived(
    !!selectedSmartAlbum && selectedSmartAlbum.library_id === libraryID && smartAlbumWriteLibraryIDs.includes(libraryID) && !selectedSmartAlbum.archived
  );
  const canReactivate = $derived(!!selectedSmartAlbum && smartAlbumWriteLibraryIDs.includes(selectedSmartAlbum.library_id));
  const draftFilter = $derived({ tagIDs: draftTagFilter.tagIDs ?? [], tagBranchIDs: draftTagFilter.tagBranchIDs ?? [] });
  const staticAlbumChoices = $derived(
    staticAlbums
      .filter((album) => album.library_id.toLowerCase() === libraryID.toLowerCase())
      .sort((left, right) => left.name.localeCompare(right.name, undefined, { sensitivity: 'base' }))
  );
  const taxonomyMemberships = $derived(
    memberships.filter((membership) => membership.library_id.toLowerCase() === libraryID.toLowerCase())
  );
  const selectedItems = $derived(smartItems);
  const selectedIndex = $derived(selectedAssetID ? selectedItems.findIndex((item) => item.asset_id === selectedAssetID) : -1);

  onMount(() => {
    mounted = true;
    return () => {
      mounted = false;
      requestGeneration += 1;
      requestController?.abort();
      cancelReview();
    };
  });

  $effect(() => {
    if (!mounted || !enabled || !libraryID || libraryID === observedLibraryID) return;
    observedLibraryID = libraryID;
    void loadSmartAlbums(true);
  });

  function beginRequest() {
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    const generation = ++requestGeneration;
    return { controller, generation };
  }

  function isCurrentRequest(controller: AbortController, generation: number, expectedLibraryID = libraryID, expectedSmartAlbumID?: string) {
    return mounted && requestController === controller && smartAlbumRequestIsCurrent(
      { generation, libraryID: expectedLibraryID, ...(expectedSmartAlbumID ? { smartAlbumID: expectedSmartAlbumID } : {}) },
      { generation: requestGeneration, libraryID, ...(selectedSmartAlbumID ? { smartAlbumID: selectedSmartAlbumID } : {}) },
      controller.signal.aborted
    );
  }

  function expireSession(error: unknown) {
    if (!(error instanceof APIError) || error.status !== 401) return false;
    cancelReview();
    onsessionexpired();
    return true;
  }

  async function loadSmartAlbums(reset: boolean, preserveID: string | null = null) {
    if (!enabled || !libraryID || (!reset && !smartAlbumCursor)) return;
    const requestedLibraryID = libraryID;
    const requestedCursor = reset ? '' : smartAlbumCursor;
    const { controller, generation } = beginRequest();
    if (reset) {
      smartAlbums = [];
      smartAlbumCursor = '';
      selectedSmartAlbumID = preserveID;
      selectedStatus = null;
      editorOpen = false;
      resetItems();
    }
    listState = 'loading';
    message = '';
    try {
      const page = await listSmartAlbums(libraryID, requestedCursor, 60, fetch, controller.signal);
      if (!isCurrentRequest(controller, generation, requestedLibraryID)) return;
      smartAlbums = reset ? page.albums : [...smartAlbums, ...page.albums];
      smartAlbumCursor = page.next_cursor ?? '';
      listState = 'ready';
      if (preserveID) {
        const current = smartAlbums.find((album) => album.id === preserveID);
        if (current) await openSmartAlbum(current, controller, generation);
      }
    } catch (error) {
      if (expireSession(error)) return;
      if (!isCurrentRequest(controller, generation, requestedLibraryID)) return;
      listState = 'error';
      message = smartAlbumErrorMessage(error);
    }
  }

  async function openSmartAlbum(album: SmartAlbum, suppliedController?: AbortController, suppliedGeneration?: number) {
    selectedSmartAlbumID = album.id;
    selectedStatus = null;
    resetItems();
    reviewDynamicMembershipContext = currentSmartAlbumContext();
    editorOpen = false;
    commandMessage = '';
    const controller = suppliedController ?? beginRequest().controller;
    const generation = suppliedGeneration ?? requestGeneration;
    const requestedLibraryID = libraryID;
    itemState = 'loading';
    try {
      for (let attempt = 0; attempt < 2; attempt += 1) {
        const status = await getSmartAlbumStatus(album.id, fetch, controller.signal);
        if (!isCurrentRequest(controller, generation, requestedLibraryID, album.id)) return;
        if (!isSmartAlbumStatus(status)) return;
        const page = await getSmartAlbumItems(album.id, '', 60, fetch, controller.signal);
        if (!isCurrentRequest(controller, generation, requestedLibraryID, album.id)) return;
        if (!sameSmartAlbumHead(status.album, page.album)) continue;
        selectedStatus = status;
        selectedProjectionUnavailable = false;
        renameName = status.album.name;
        smartItems = page.items;
        smartItemCursor = page.next_cursor ?? '';
        itemState = 'ready';
        return;
      }
      failClosedSelectedProjection('The smart album changed while it was opening. Try again for one consistent current result.');
    } catch (error) {
      if (expireSession(error)) return;
      if (!isCurrentRequest(controller, generation, requestedLibraryID, album.id)) return;
      if (error instanceof APIError && (error.status === 403 || error.status === 404)) {
        failClosedDeniedProjection(smartAlbumErrorMessage(error));
        return;
      }
      itemState = 'error';
      message = smartAlbumErrorMessage(error);
      commandMessage = message;
      reviewRefreshFailed = true;
    }
  }

  async function loadItems(reset: boolean, suppliedController?: AbortController, suppliedGeneration?: number) {
    const smartAlbumID = selectedSmartAlbumID;
    if (!smartAlbumID || (!reset && !smartItemCursor)) return;
    const controller = suppliedController ?? beginRequest().controller;
    const generation = suppliedGeneration ?? requestGeneration;
    const requestedCursor = reset ? '' : smartItemCursor;
    if (reset) {
      smartItems = [];
      smartItemCursor = '';
    }
    itemState = 'loading';
    try {
      const page = await getSmartAlbumItems(smartAlbumID, requestedCursor, 60, fetch, controller.signal);
      if (!isCurrentRequest(controller, generation, libraryID, smartAlbumID)) return;
      smartItems = reset ? page.items : [...smartItems, ...page.items];
      smartItemCursor = page.next_cursor ?? '';
      itemState = 'ready';
    } catch (error) {
      if (expireSession(error)) return;
      if (!isCurrentRequest(controller, generation, libraryID, smartAlbumID)) return;
      itemState = 'error';
      message = smartAlbumErrorMessage(error);
    }
  }

  function currentSmartAlbumContext() {
    return selectedSmartAlbumID ? `${libraryID}\u0000${selectedSmartAlbumID}` : '';
  }

  async function refreshAfterReview(context: string): Promise<boolean> {
    const smartAlbumID = selectedSmartAlbumID;
    if (!mounted || !enabled || !libraryID || !smartAlbumID || context !== currentSmartAlbumContext()) return false;
    const requestedLibraryID = libraryID;
    const shownBefore = smartItems.length;
    const { controller, generation } = beginRequest();
    itemState = 'loading';
    message = '';
    reviewRefreshFailed = false;
    commandMessage = 'Refreshing smart album results…';
    try {
      for (let attempt = 0; attempt < 2; attempt += 1) {
        const status = await getSmartAlbumStatus(smartAlbumID, fetch, controller.signal);
        if (!isCurrentRequest(controller, generation, requestedLibraryID, smartAlbumID) || context !== currentSmartAlbumContext()) return false;
        if (!isSmartAlbumStatus(status)) return false;
        const page = await getSmartAlbumItems(smartAlbumID, '', 60, fetch, controller.signal);
        if (!isCurrentRequest(controller, generation, requestedLibraryID, smartAlbumID) || context !== currentSmartAlbumContext()) return false;
        if (!sameSmartAlbumHead(status.album, page.album)) continue;
        // Fetch as many photos as were on screen, so that the place is kept.
        const refreshed = [...page.items];
        let cursor = page.next_cursor ?? '';
        while (cursor && refreshed.length < shownBefore) {
          const next = await getSmartAlbumItems(smartAlbumID, cursor, 60, fetch, controller.signal);
          if (!isCurrentRequest(controller, generation, requestedLibraryID, smartAlbumID) || context !== currentSmartAlbumContext()) return false;
          refreshed.push(...next.items);
          cursor = next.next_cursor ?? '';
        }
        selectedStatus = status;
        selectedProjectionUnavailable = false;
        renameName = status.album.name;
        // Replace the list in one go. Clearing it before the request would
        // destroy the card that has just received the focus.
        smartItems = refreshed;
        smartItemCursor = cursor;
        itemState = 'ready';
        commandMessage = 'Smart album results refreshed after Review.';
        return true;
      }
      failClosedSelectedProjection('The smart album changed while its results were refreshing. Try again for one consistent current result.');
      return true;
    } catch (error) {
      if (expireSession(error)) return true;
      if (!isCurrentRequest(controller, generation, requestedLibraryID, smartAlbumID) || context !== currentSmartAlbumContext()) return false;
      if (error instanceof APIError && (error.status === 403 || error.status === 404)) {
        failClosedDeniedProjection(smartAlbumErrorMessage(error));
        return true;
      }
      itemState = 'error';
      message = smartAlbumErrorMessage(error);
      commandMessage = message;
      reviewRefreshFailed = true;
      return true;
    }
  }

  function sameSmartAlbumHead(left: SmartAlbum, right: SmartAlbum) {
    return left.id === right.id && left.library_id === right.library_id &&
      left.generation === right.generation && left.head_revision_id === right.head_revision_id;
  }

  function failClosedSelectedProjection(reason: string) {
    const activeBefore = typeof document === 'undefined' ? null : document.activeElement;
    selectedStatus = null;
    selectedProjectionUnavailable = true;
    smartItems = [];
    smartItemCursor = '';
    itemState = 'error';
    message = reason;
    commandMessage = reason;
    reviewRefreshFailed = true;
    focusFailClosedRecovery(activeBefore);
  }

  function failClosedDeniedProjection(reason: string) {
    failClosedSelectedProjection(reason);
    smartAlbums = [];
    smartAlbumCursor = '';
    selectedSmartAlbumID = null;
    selectedProjectionUnavailable = false;
    listState = 'error';
    reviewDynamicMembershipContext = '';
    reviewRefreshRequested = 0;
    reviewRefreshCompleted = 0;
    reviewRefreshFailed = false;
  }

  function focusFailClosedRecovery(activeBefore: Element | null) {
    void tick().then(() => {
      if (!mounted || typeof document === 'undefined') return;
      const activeNow = document.activeElement;
      const priorWasLost = activeBefore === document.body || (activeBefore !== null && !activeBefore.isConnected);
      const focusIsLost = activeNow === null || activeNow === document.body || !activeNow.isConnected;
      if (priorWasLost && focusIsLost) refreshRecoveryTarget?.focus();
    });
  }

  function requestReviewRefresh(context = reviewDynamicMembershipContext) {
    if (!context || context !== currentSmartAlbumContext()) return;
    reviewRefreshRequested += 1;
    void drainReviewRefresh(context);
  }

  async function drainReviewRefresh(context: string) {
    if (reviewRefreshRunning || reviewFocusPending || selectedAssetID !== null ||
      context !== currentSmartAlbumContext() || reviewRefreshCompleted >= reviewRefreshRequested) return;
    reviewRefreshRunning = true;
    const requested = reviewRefreshRequested;
    const refreshed = await refreshAfterReview(context);
    if (refreshed && context === currentSmartAlbumContext()) {
      reviewRefreshCompleted = Math.max(reviewRefreshCompleted, requested);
    }
    reviewRefreshRunning = false;
    if (!reviewFocusPending && selectedAssetID === null && context === currentSmartAlbumContext() &&
      reviewRefreshCompleted < reviewRefreshRequested) void drainReviewRefresh(context);
  }

  function handleDynamicMembershipChange(context: string) {
    requestReviewRefresh(context);
  }

  function openReview(item: TimelineItem, origin: HTMLButtonElement) {
    if (!selectedSmartAlbumID || !smartItems.some((candidate) => candidate.asset_id === item.asset_id)) return;
    // Review owns the loaded set as it existed when the user opened it. An
    // earlier Load more response must not silently grow that set underneath
    // the filmstrip.
    requestGeneration += 1;
    requestController?.abort();
    requestController = null;
    reviewDynamicMembershipContext = currentSmartAlbumContext();
    reviewRefreshRequested = 0;
    reviewRefreshCompleted = 0;
    reviewRefreshFailed = false;
    reviewOrigin = origin;
    selectReviewItem(item);
  }

  function selectReviewItem(item: TimelineItem) {
    if (!selectedSmartAlbumID || !smartItems.some((candidate) => candidate.asset_id === item.asset_id)) return;
    previewController?.abort();
    const controller = new AbortController();
    previewController = controller;
    const generation = ++previewGeneration;
    selectedAssetID = item.asset_id;
    previewState = 'loading';
    previewMessage = 'Preparing a display-sized preview…';
    const recipe: OrdinaryGalleryRecipe = 'lightbox';
    void preparePreview(item, generation, controller, recipe, initialRequestFormats(item, recipe));
  }

  async function preparePreview(
    item: TimelineItem,
    generation: number,
    controller: AbortController,
    recipe: OrdinaryGalleryRecipe,
    formats: GalleryDerivative['format'][]
  ) {
    try {
      for (let attempt = 0; attempt < 40; attempt += 1) {
        const result = await requestDerivatives(item.asset_id, recipe, formats, csrfToken, fetch, { signal: controller.signal });
        if (!isCurrentPreview(item, generation, controller)) return;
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
            previewMessage = 'The larger preview could not be generated; the available smart-album rendition remains usable.';
          }
          return;
        }
        await waitForPreviewRetry(controller.signal);
      }
      if (isCurrentPreview(item, generation, controller) && previewState === 'loading') {
        previewMessage = 'The larger preview is still processing; the available smart-album rendition remains usable.';
      }
    } catch (error) {
      if (controller.signal.aborted || !isCurrentPreview(item, generation, controller)) return;
      if (expireSession(error)) return;
      previewState = 'error';
      previewMessage = 'The larger preview could not be requested; the available smart-album rendition remains usable.';
    } finally {
      if (previewController === controller) previewController = null;
    }
  }

  function waitForPreviewRetry(signal: AbortSignal) {
    return new Promise<void>((resolve) => {
      if (signal.aborted) {
        resolve();
        return;
      }
      const timer = globalThis.setTimeout(() => {
        signal.removeEventListener('abort', onAbort);
        resolve();
      }, 750);
      const onAbort = () => {
        globalThis.clearTimeout(timer);
        signal.removeEventListener('abort', onAbort);
        resolve();
      };
      signal.addEventListener('abort', onAbort, { once: true });
    });
  }

  function isCurrentPreview(item: TimelineItem, generation: number, controller: AbortController) {
    return mounted && !controller.signal.aborted && generation === previewGeneration &&
      selectedAssetID === item.asset_id && selectedSmartAlbumID !== null;
  }

  function mergeReadyDerivatives(assetID: string, ready: GalleryDerivative[]) {
    smartItems = smartItems.map((item) => {
      if (item.asset_id !== assetID) return item;
      const replacements = new Map(ready.map((derivative) => [`${derivative.recipe}:${derivative.format}`, derivative]));
      const retained = item.derivatives.filter((derivative) => !replacements.has(`${derivative.recipe}:${derivative.format}`));
      return { ...item, derivatives: [...retained, ...ready] };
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
    previewController?.abort();
    const controller = new AbortController();
    previewController = controller;
    const generation = ++previewGeneration;
    previewState = 'loading';
    previewMessage = 'Trying the next compatible display-sized preview…';
    void preparePreview(item, generation, controller, derivative.recipe, [nextFormat]);
  }

  function selectReviewIndex(index: number) {
    const item = selectedItems[index];
    if (item) selectReviewItem(item);
  }

  async function closeReview() {
    const origin = reviewOrigin;
    const context = reviewDynamicMembershipContext;
    reviewFocusPending = true;
    cancelReview();
    await tick();
    if (origin?.isConnected) origin.focus();
    reviewFocusPending = false;
    // Changes made in the viewer have already asked for a refresh. Without any,
    // the list stays as it was.
    void drainReviewRefresh(context);
  }

  function itemMeta(item: TimelineItem) {
    return `${item.library_name} · ${selectedSmartAlbum?.name ?? 'Smart album'}`;
  }

  function resetItems() {
    smartItems = [];
    smartItemCursor = '';
    itemState = 'idle';
    selectedProjectionUnavailable = false;
    cancelReview();
    reviewDynamicMembershipContext = '';
    reviewRefreshRequested = 0;
    reviewRefreshCompleted = 0;
    reviewFocusPending = false;
    reviewRefreshFailed = false;
  }

  function cancelReview() {
    previewGeneration += 1;
    previewController?.abort();
    previewController = null;
    selectedAssetID = null;
    previewState = 'idle';
    previewMessage = '';
    reviewOrigin = null;
  }

  function openCreateEditor() {
    editorOpen = true;
    editorMode = 'create';
    editorMessage = '';
    draftName = '';
    draftTerms = '';
    draftAfter = '';
    draftBefore = '';
    draftSort = DEFAULT_CATALOG_SORT;
    draftStaticAlbumID = '';
    draftTagFilter = {};
  }

  function openEditEditor() {
    const album = selectedSmartAlbum;
    if (!album) return;
    editorOpen = true;
    editorMode = 'edit';
    editorMessage = '';
    draftName = album.name;
    draftTerms = album.expression.filename_terms.join(' ');
    draftAfter = album.expression.capture_after ?? '';
    draftBefore = album.expression.capture_before ?? '';
    draftSort = album.expression.sort;
    draftStaticAlbumID = album.expression.static_album_id ?? '';
    draftTagFilter = { tagIDs: [...album.expression.exact_tag_node_ids], tagBranchIDs: [...album.expression.tag_branch_node_ids] };
  }

  function buildDraftExpression(): SmartAlbumExpression | { error: string } {
    const query = normalizeFilenameQuery(draftTerms);
    if (query.error) return { error: query.error };
    const after = normalizeUTCInput(draftAfter);
    if (draftAfter.trim() && !after) return { error: 'Enter a valid UTC Captured From value.' };
    const before = normalizeUTCInput(draftBefore);
    if (draftBefore.trim() && !before) return { error: 'Enter a valid UTC Captured Before value.' };
    return smartAlbumExpressionFromCatalogValues({
      filename_terms: query.terms,
      capture_after: after,
      capture_before: before,
      exact_tag_node_ids: draftFilter.tagIDs,
      tag_branch_node_ids: draftFilter.tagBranchIDs,
      static_album_id: draftStaticAlbumID || undefined,
      sort: draftSort
    });
  }

  async function create(event: SubmitEvent) {
    event.preventDefault();
    if (createState === 'saving' || !smartAlbumWriteLibraryIDs.includes(libraryID)) return;
    const name = createName.trim();
    if (!name) return;
    const expression = buildDraftExpression();
    if ('error' in expression) {
      editorMessage = expression.error;
      return;
    }
    if (!smartAlbumExpressionIsMeaningful(expression)) {
      editorMessage = 'Add a filename, capture range, tag, or static-album condition before saving.';
      return;
    }
    createState = 'saving';
    editorMessage = '';
    commandMessage = 'Creating smart album…';
    const selectionAtStart = selectedSmartAlbumID;
    try {
      const status = await createSmartAlbum(libraryID, name, expression, csrfToken, { fetcher: fetch });
      createName = '';
      commandMessage = 'Smart album created.';
      editorOpen = false;
      await loadSmartAlbums(true, selectedSmartAlbumID === selectionAtStart ? status.album.id : selectedSmartAlbumID);
    } catch (error) {
      if (expireSession(error)) return;
      commandMessage = smartAlbumErrorMessage(error);
    } finally {
      createState = 'idle';
    }
  }

  async function saveDefinition(event: SubmitEvent) {
    event.preventDefault();
    const album = selectedSmartAlbum;
    if (!album || !canWrite || commandState === 'saving') return;
    const expression = buildDraftExpression();
    if ('error' in expression) {
      editorMessage = expression.error;
      return;
    }
    if (!smartAlbumExpressionIsMeaningful(expression)) {
      editorMessage = 'A smart album must retain at least one meaningful condition.';
      return;
    }
    const nextName = draftName.trim();
    const changes = smartAlbumDefinitionChanges(album, nextName, expression);
    if (!changes.changed) {
      editorMessage = 'Make a change before saving this definition.';
      return;
    }
    commandState = 'saving';
    editorMessage = '';
    commandMessage = 'Saving smart album definition…';
    const commandAlbumID = album.id;
    try {
      let status = selectedStatus?.album.id === album.id ? selectedStatus : null;
      if (changes.expressionChanged) {
        status = await updateSmartAlbum(album.id, { operation: 'update_expression', expected_generation: album.generation, expression }, csrfToken, { fetcher: fetch });
      }
      if (changes.nameChanged) {
        status = await updateSmartAlbum(album.id, { operation: 'rename', expected_generation: status?.album.generation ?? album.generation, name: nextName }, csrfToken, { fetcher: fetch });
      }
      if (!status) return;
      commandMessage = 'Smart album saved.';
      editorOpen = false;
      await refreshAfterMutation(status, commandAlbumID);
    } catch (error) {
      if (expireSession(error)) return;
      commandMessage = smartAlbumErrorMessage(error);
      if (error instanceof Error && 'status' in error && (error as { status?: number }).status === 409) await reloadSelected();
    } finally {
      commandState = 'idle';
    }
  }

  async function rename(event: SubmitEvent) {
    event.preventDefault();
    const album = selectedSmartAlbum;
    const name = renameName.trim();
    if (!album || !name || !canWrite || commandState === 'saving') return;
    await applyCommand({ operation: 'rename', expected_generation: album.generation, name });
  }

  async function changeState(operation: 'archive' | 'reactivate') {
    const album = selectedSmartAlbum;
    if (!album || commandState === 'saving') return;
    if (operation === 'archive' && !canWrite) return;
    if (operation === 'reactivate' && !canReactivate) return;
    await applyCommand({ operation, expected_generation: album.generation });
  }

  async function restore(entry: SmartAlbumHistoryEntry) {
    const album = selectedSmartAlbum;
    if (!album || !canWrite || commandState === 'saving') return;
    await applyCommand({ operation: 'restore_expression', expected_generation: album.generation, restore_revision_id: entry.revision_id });
  }

  async function applyCommand(command: Parameters<typeof updateSmartAlbum>[1]) {
    const album = selectedSmartAlbum;
    if (!album) return;
    const commandAlbumID = album.id;
    commandState = 'saving';
    commandMessage = 'Saving smart album…';
    try {
      const status = await updateSmartAlbum(album.id, command, csrfToken, { fetcher: fetch });
      commandMessage = 'Smart album saved.';
      await refreshAfterMutation(status, commandAlbumID);
    } catch (error) {
      if (expireSession(error)) return;
      commandMessage = smartAlbumErrorMessage(error);
      if (error instanceof Error && 'status' in error && (error as { status?: number }).status === 409) await reloadSelected();
    } finally {
      commandState = 'idle';
    }
  }

  async function refreshAfterMutation(status: SmartAlbumStatus, commandAlbumID: string) {
    const preserveID = selectedSmartAlbumID === commandAlbumID ? status.album.id : selectedSmartAlbumID;
    await loadSmartAlbums(true, preserveID);
  }

  async function reloadSelected() {
    const context = currentSmartAlbumContext();
    if (!context) return;
    reviewDynamicMembershipContext = context;
    requestReviewRefresh(context);
  }

  function setDraftUTC(which: 'after' | 'before', value: string) {
    if (which === 'after') draftAfter = value;
    else draftBefore = value;
    editorMessage = '';
  }

  function setTagFilter(filter: CatalogFilter) {
    draftTagFilter = { tagIDs: [...(filter.tagIDs ?? [])], tagBranchIDs: [...(filter.tagBranchIDs ?? [])] };
    editorMessage = '';
  }

  function expressionStaticAlbumName(expression: SmartAlbumExpression) {
    return expression.static_album_id
      ? staticAlbums.find((album) => album.id.toLowerCase() === expression.static_album_id?.toLowerCase())?.name
      : undefined;
  }

  function canRestoreEntry(entry: SmartAlbumHistoryEntry) {
    return !!selectedSmartAlbum && smartAlbumCanRestore(selectedSmartAlbum, entry);
  }

  function formatDate(value: string) {
    return value.replace('T', ' ').replace(/\.000Z$/, ' UTC').replace(/Z$/, ' UTC');
  }

  function normalizeUTCInput(value: string): string | undefined {
    const trimmed = value.trim();
    if (!trimmed) return undefined;
    const candidate = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(trimmed) ? `${trimmed}:00.000Z` : trimmed;
    if (!candidate.endsWith('Z')) return undefined;
    const parsed = Date.parse(candidate);
    return Number.isFinite(parsed) ? new Date(parsed).toISOString() : undefined;
  }
</script>

{#if enabled}
  <section class="smart-albums-section" aria-labelledby="smart-albums-title">
    <header class="smart-albums-heading">
      <div><h2 id="smart-albums-title">Smart albums</h2></div>
      <div class="smart-heading-actions">
        {#if smartAlbumWriteLibraryIDs.includes(libraryID)}<button class="primary-action" type="button" onclick={openCreateEditor}>New smart album</button>{/if}
      </div>
    </header>

    {#if commandMessage}<p bind:this={refreshRecoveryTarget} class="smart-status" role="status" tabindex="-1">{commandMessage}{#if reviewRefreshFailed && selectedSmartAlbumID} <button class="quiet-action" type="button" onclick={() => requestReviewRefresh()}>Try refresh again</button>{/if}</p>{/if}
    {#if editorOpen && smartAlbumWriteLibraryIDs.includes(libraryID)}
      <form class="smart-editor" onsubmit={editorMode === 'edit' ? saveDefinition : create}>
        <div class="smart-editor-heading"><div><span class="eyebrow">{editorMode === 'edit' ? 'Edit definition' : 'New definition'}</span><h3>{editorMode === 'edit' ? selectedSmartAlbum?.name : 'Create a smart album'}</h3></div><button class="quiet-action" type="button" onclick={() => (editorOpen = false)}>Cancel</button></div>
        <label><span>Name</span><input value={editorMode === 'edit' ? draftName : createName} oninput={(event) => editorMode === 'edit' ? (draftName = (event.currentTarget as HTMLInputElement).value) : (createName = (event.currentTarget as HTMLInputElement).value)} maxlength="160" required /></label>
        <label><span>Filename terms</span><input value={draftTerms} oninput={(event) => (draftTerms = (event.currentTarget as HTMLInputElement).value)} maxlength="256" placeholder="e.g. mountain lake" /></label>
        <div class="smart-date-fields"><label><span>Captured from (UTC)</span><input value={draftAfter} oninput={(event) => setDraftUTC('after', (event.currentTarget as HTMLInputElement).value)} placeholder="2026-08-01T00:00:00Z" inputmode="numeric" /></label><label><span>Captured before (UTC)</span><input value={draftBefore} oninput={(event) => setDraftUTC('before', (event.currentTarget as HTMLInputElement).value)} placeholder="2026-09-01T00:00:00Z" inputmode="numeric" /></label></div>
        <label><span>Sort</span><select bind:value={draftSort}>{#each CATALOG_SORTS as sort (sort)}<option value={sort}>{sort === 'capture_newest' ? 'Captured — newest first' : sort === 'capture_oldest' ? 'Captured — oldest first' : sort === 'import_newest' ? 'Added — newest first' : sort === 'import_oldest' ? 'Added — oldest first' : 'Filename — A to Z'}</option>{/each}</select></label>
        <label><span>Optional static album condition</span><select bind:value={draftStaticAlbumID}><option value="">Any static album</option>{#each staticAlbumChoices as album (album.id)}<option value={album.id}>{album.name}{album.archived ? ' · Archived' : ''}</option>{/each}</select></label>
        {#if taxonomyTagsEnabled}
          {#key libraryID}<CatalogFilterBar filter={draftFilter} tagPickerOnly={true} taxonomyTagsEnabled={taxonomyTagsEnabled} taxonomyLibraries={taxonomyMemberships} preferencesEnabled={false} onapply={setTagFilter} onreset={() => setTagFilter({})} />{/key}
          {#if draftFilter.tagIDs?.length || draftFilter.tagBranchIDs?.length}<button class="secondary-action" type="button" onclick={() => setTagFilter({})}>Clear selected tag conditions</button>{/if}
        {/if}
        <p class="smart-editor-help">Filename terms are literal and joined with AND. Capture boundaries are UTC and half-open. Private preference predicates are intentionally unavailable in collaborative smart albums.</p>
        {#if editorMessage}<p class="smart-status error" role="alert">{editorMessage}</p>{/if}
        <button class="primary-action" type="submit" disabled={createState === 'saving' || commandState === 'saving'}>{createState === 'saving' || commandState === 'saving' ? 'Saving…' : editorMode === 'edit' ? 'Save definition' : 'Create smart album'}</button>
      </form>
    {/if}

    <div class="smart-albums-layout">
      <aside class="smart-albums-list" aria-labelledby="smart-album-list-title">
        <div class="smart-list-heading"><h3 id="smart-album-list-title">Definitions</h3><span>{smartAlbums.length}</span></div>
        {#if listState === 'loading' && !smartAlbums.length}<p class="smart-status" role="status">Loading smart albums…</p>
        {:else if listState === 'error' && !smartAlbums.length}<p class="smart-status error" role="alert">{message} <button class="quiet-action" type="button" onclick={() => void loadSmartAlbums(true)}>Try again</button></p>
        {:else if listState === 'ready' && !smartAlbums.length}<p class="smart-status">No smart albums in this library yet.</p>
        {:else}<ul>{#each smartAlbums as album (album.id)}<li><button class:current={album.id === selectedSmartAlbumID} type="button" onclick={() => void openSmartAlbum(album)}><strong>{album.name}</strong>{#if album.archived}<span>Archived</span>{/if}</button></li>{/each}</ul>{/if}
        {#if smartAlbumCursor}<button class="secondary-action" type="button" disabled={listState === 'loading'} onclick={() => void loadSmartAlbums(false)}>{listState === 'loading' ? 'Loading…' : 'Load more smart albums'}</button>{/if}
      </aside>

      <section class="smart-album-detail" aria-labelledby="selected-smart-album-title">
        {#if !selectedSmartAlbum}<div class="smart-empty"><span>✣</span><strong>Select a smart album</strong><p>Choose a definition to recalculate and browse its current results.</p></div>
        {:else}<header class="smart-detail-heading"><div><span class="eyebrow">{selectedSmartAlbum.archived ? 'Archived smart album' : 'Smart album'}</span><h3 id="selected-smart-album-title">{selectedSmartAlbum.name}</h3><p>{smartItems.length} photographs loaded</p></div><div class="smart-actions"><PhotoOptionsMenu id="smart-album-options" label="Smart album actions">{#if canWrite}<button class="secondary-action" type="button" onclick={openEditEditor}>Edit definition</button><form onsubmit={rename}><input bind:value={renameName} aria-label="Rename smart album" maxlength="160" required /><button class="secondary-action" type="submit" disabled={commandState === 'saving'}>Rename</button></form><button class="secondary-action" type="button" disabled={commandState === 'saving'} onclick={() => void changeState('archive')}>Archive</button>{:else if selectedSmartAlbum.archived && canReactivate}<button class="secondary-action" type="button" disabled={commandState === 'saving'} onclick={() => void changeState('reactivate')}>Reactivate</button>{:else if !selectedSmartAlbum.archived}<span class="smart-readonly">View only</span>{/if}</PhotoOptionsMenu></div></header>
          <p class="smart-expression-summary"><strong>Expression</strong> · {smartAlbumExpressionSummary(selectedSmartAlbum.expression, selectedStaticAlbumName)}</p>
          {#if selectedStatus?.history.length}<details open={historyOpen} ontoggle={(event) => (historyOpen = (event.currentTarget as HTMLDetailsElement).open)}><summary>History ({Math.min(selectedStatus.history.length, 50)})</summary><ol class="smart-history">{#each selectedStatus.history.slice(0, 50) as entry (entry.revision_id)}<li><div><strong>{entry.operation === 'update_expression' ? 'Definition updated' : entry.operation === 'restore_expression' ? 'Definition restored' : entry.operation[0].toUpperCase() + entry.operation.slice(1)}</strong><span>{formatDate(entry.created_at)} · {entry.created_by || 'Authorized member'} · {smartAlbumExpressionSummary(entry.expression, expressionStaticAlbumName(entry.expression))}</span></div>{#if canWrite && canRestoreEntry(entry)}<button class="quiet-action" type="button" onclick={() => void restore(entry)} disabled={commandState === 'saving'}>Restore this definition</button>{/if}</li>{/each}</ol></details>{/if}
          {#if itemState === 'loading' && !smartItems.length}<p class="smart-status" role="status">Recalculating results…</p>{:else if itemState === 'error' && !smartItems.length}<p class="smart-status error" role="alert">{message} <button class="quiet-action" type="button" onclick={() => void reloadSelected()}>Reload</button></p>{:else if itemState === 'ready' && !smartItems.length}<p class="smart-status">No currently visible photographs match this definition.</p>{:else}
            <div class:mosaic={layout === 'mosaic'} class:grid={layout === 'grid'} class="photo-grid live-gallery smart-photo-grid" data-thumbnail-size={thumbnailSize}>
              {#each smartItems as item (item.asset_id)}
                {@const cardRenditions = selectResponsiveCardRenditions(item, layout, thumbnailSize)}
                <article class="photo-card live-card">
                  <button type="button" aria-label={`Open ${item.filename}`} onclick={(event) => openReview(item, event.currentTarget)}>
                    <span class="photo-surface live-surface" style:aspect-ratio={layout === 'grid' ? '1 / 1' : `${item.width} / ${item.height}`}>
                      {#if cardRenditions.derivatives.length}
                        <DerivativeRendition
                          derivatives={cardRenditions.derivatives}
                          formats={cardRenditions.formats}
                          alt=""
                          loading="lazy"
                          decoding="async"
                          draggable={false}
                          objectFit={layout === 'grid' ? 'cover' : 'contain'}
                          objectPosition={`${item.focal_x * 100}% ${item.focal_y * 100}%`}
                          responsive={cardRenditions.responsive}
                        />
                        <span class="format-chip">{formatLabel(cardRenditions.derivatives, cardRenditions.formats)}</span>
                      {:else}<span class="preview-pending">Preview queued</span>{/if}
                    </span>
                    {#if showDetails}<span class="photo-caption"><strong>{item.filename}</strong><span>{item.library_name}</span></span>{/if}
                  </button>
                </article>
              {/each}
            </div>
          {/if}
          {#if smartItemCursor}<div class="gallery-more"><button class="secondary-action" type="button" disabled={itemState === 'loading'} onclick={() => void loadItems(false)}>{itemState === 'loading' ? 'Loading…' : 'Load more results'}</button></div>{/if}
        {/if}
      </section>
    </div>
</section>
{/if}

{#if enabled && selectedAssetID && selectedIndex >= 0}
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
    {albumsEnabled}
    {albumCoversEnabled}
    {albumCaptionsEnabled}
    albumWriteLibraryIDs={smartAlbumWriteLibraryIDs}
    {preferencesEnabled}
    {libraryPreferencesEnabled}
    {sourceMutationEnabled}
    reviewPregenerationEnabled={reviewPregenerationEnabled}
    {browserUploadEnabled}
    {onuploadrequest}
    dynamicMembershipContext={reviewDynamicMembershipContext}
    ondynamicmembershipchange={handleDynamicMembershipChange}
    onimageerror={handlePreviewImageError}
    onselect={selectReviewIndex}
    onclose={closeReview}
  />
{/if}

<style>
  .smart-albums-section { display: grid; gap: 15px; margin-top: 28px; padding-top: 25px; border-top: 1px solid var(--line); }
  .smart-albums-heading, .smart-detail-heading, .smart-list-heading, .smart-editor-heading { display: flex; flex-wrap: wrap; align-items: end; justify-content: space-between; gap: 14px; }
  .smart-heading-actions { display: flex; flex-wrap: wrap; align-items: end; justify-content: end; gap: 8px; }
  .smart-albums-heading h2, .smart-detail-heading h3, .smart-list-heading h3, .smart-editor-heading h3 { margin: 4px 0 0; color: var(--ink); font-family: inherit; font-size: 18px; font-weight: 600; letter-spacing: -.025em; }
  .smart-detail-heading p { margin: 6px 0 0; color: var(--ink-muted); font-size: 11px; }
  .smart-albums-layout { display: grid; grid-template-columns: minmax(210px, .33fr) minmax(0, 1fr); gap: 24px; }
  .smart-albums-list, .smart-album-detail { min-width: 0; }
  .smart-albums-list { display: grid; align-content: start; gap: 12px; }
  .smart-list-heading > span, .smart-readonly { color: var(--ink-faint); font-size: 10px; }
  .smart-albums-list ul { display: grid; gap: 4px; margin: 0; padding: 0; list-style: none; }
  .smart-albums-list li button { display: grid; width: 100%; gap: 3px; padding: 10px; border: 1px solid transparent; border-radius: 8px; color: var(--ink-soft); background: transparent; text-align: left; font: inherit; }
  .smart-albums-list li button:hover, .smart-albums-list li button.current { border-color: var(--line-strong); background: var(--purple-soft); }
  .smart-albums-list li strong { overflow: hidden; color: var(--ink); font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
  .smart-albums-list li span, .smart-status, .smart-editor-help, .smart-expression-summary { color: var(--ink-muted); font-size: 10px; }
  .smart-status { margin: 0; }
  .smart-status.error { color: var(--danger, #8b3d36); }
  .smart-editor { display: grid; gap: 11px; padding: 15px; border: 1px solid var(--line-strong); border-radius: 10px; background: var(--paper-raised); }
  .smart-editor label, .smart-date-fields label { display: grid; gap: 5px; color: var(--ink-muted); font-size: 10px; font-weight: 750; }
  .smart-editor input, .smart-editor select, .smart-actions input { min-height: 33px; padding: 0 8px; border: 1px solid var(--line-strong); border-radius: 7px; color: var(--ink); background: var(--paper); font: inherit; }
  .smart-date-fields { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
  .smart-editor-help { margin: 0; line-height: 1.45; }
  .smart-album-detail { display: grid; align-content: start; gap: 14px; }
  .smart-detail-heading > div { min-width: 0; }
  .smart-actions { display: flex; flex-wrap: wrap; justify-content: end; align-items: end; gap: 7px; }
  .smart-actions form { display: flex; flex-wrap: wrap; align-items: end; gap: 5px; }
  .smart-actions input { flex: 1 1 150px; min-width: 0; }
  .smart-actions button { min-height: 30px; padding: 0 9px; font-size: 10px; }
  .smart-expression-summary { margin: 0; padding: 9px; border: 1px solid var(--line); border-radius: 7px; background: var(--purple-soft); line-height: 1.5; }
  .smart-expression-summary strong { color: var(--ink); }
  .smart-history { display: grid; gap: 7px; margin: 9px 0 0; padding-left: 18px; }
  .smart-history li { display: flex; align-items: start; justify-content: space-between; gap: 10px; color: var(--ink-muted); font-size: 10px; }
  .smart-history li div { display: grid; gap: 2px; }
  .smart-history li strong { color: var(--ink); }
  .smart-empty { display: grid; justify-items: start; gap: 7px; padding: 28px 0; color: var(--ink-muted); }
  .smart-empty strong { color: var(--ink); font: 500 23px Georgia, 'Times New Roman', serif; }
  .smart-empty p { margin: 0; font-size: 11px; }
  .smart-photo-grid { margin-top: 2px; }
  @media (max-width: 850px) { .smart-albums-layout { grid-template-columns: 1fr; gap: 20px; } .smart-detail-heading, .smart-albums-heading { align-items: start; } .smart-actions { justify-content: start; } .smart-date-fields { grid-template-columns: 1fr; } }
</style>
