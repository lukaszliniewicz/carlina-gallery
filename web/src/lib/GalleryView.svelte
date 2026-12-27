<script lang="ts">
  import { onDestroy, onMount, tick, untrack } from 'svelte';
  import { APIError } from './auth';
  import ActionIcon from './ActionIcon.svelte';
  import SourceIntakeActivity from './SourceIntakeActivity.svelte';
  import {
    getTimeline,
    requestDerivatives,
    type DerivativeFormat,
    type GalleryDerivative,
    type OrdinaryGalleryRecipe,
    type TimelineItem,
    type TimelineQuery
  } from './gallery';
  import { formatCaptureMetadata } from './capture-facts';
  import DerivativeRendition from './DerivativeRendition.svelte';
  import { VisiblePreviewController, type VisiblePreview } from './visible-previews';
  import {
    formatLabel,
    formatsForRecipe,
    initialRequestFormats,
    cardObjectPosition,
    nextFallbackFormat,
    selectResponsiveCardRenditions
  } from './derivative-renditions';
  import GalleryDisplayControls, { type GalleryLayout, type ThumbnailSize } from './GalleryDisplayControls.svelte';
  import ReviewWorkspace from './ReviewWorkspace.svelte';
  import BulkAnalysisReview from './BulkAnalysisReview.svelte';
  import type { AnalysisReviewTarget } from './bulk-analysis-review';
  import TimelineQueryBar from './TimelineQueryBar.svelte';
  import {
    CATALOG_SORTS,
    isCatalogFilterActive,
    isCatalogSort,
    type CatalogFilter,
    type CatalogFilterLibrary,
    type CatalogSort
  } from './catalog-query';
  import {
    catalogFilterFromTimelineQuery,
    defaultTimelineQuery,
    prepareTimelineQuery,
    timelineFilterValuesFromQuery,
    type TimelineFolderContext
  } from './timeline-query';
  import { getPlacesResultTimeline } from './places-results';
  import {
    commandSourceMutationBatch,
    createSourceMutationBatchIdempotencyKey,
    getSourceMutationBatch,
    isSourceMutationBatchStatus,
    MAX_SOURCE_MUTATION_BATCH_ITEMS,
    sourceMutationBatchErrorMessage,
    startSourceMutationBatch,
    type SourceMutationBatchFailureCode,
    type SourceMutationBatchItemInput,
    type SourceMutationBatchItemStatus,
    type SourceMutationBatchStatus
  } from './source-mutation-batches';
  import { getSourceIntakeActivity, type SourceIntakeActivityState } from './sources';
  import {
    isSourceIntakeActivity,
    sourceIntakeActivityDelay,
    sourceIntakeActivityIsTransient,
    sourceIntakeMessage
  } from './source-intake-activity';
  import { getSearchResultTimeline, groupSearchResultItems } from './search-results';
  import { groupTimelineItems } from './timeline-grouping';
  import {
    TimelineBytePrefetchController,
    timelineBytePrefetchScopeSignature
  } from './timeline-byte-prefetch';
  import {
    buildTimelineVirtualLayout,
    calculateTimelineVirtualWindow,
    findTimelineScrollAnchor,
    findTimelineVirtualCard,
    scrollTopForTimelineAnchor,
    sameTimelineVirtualLayout,
    timelineIdentity,
    timelineIdentityKey,
    type TimelineCardIdentity,
    type TimelineScrollAnchor,
    type TimelineVirtualGroup,
    type TimelineVirtualLayout
  } from './timeline-virtualization';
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
    sourceMutationBatchesEnabled = false,
    taxonomyLibraries = [],
    albumID = '',
    enabled = true,
    csrfToken,
    initialContext = null,
    initialFilter = {},
    refreshGeneration = 0,
    uploadedPhotoCount = 0,
    uploadOpen = false,
    layout = 'mosaic',
    showDetails = true,
    thumbnailSize = 'comfortable',
    onlayoutchange = () => {},
    ondetailschange = () => {},
    onthumbnailsizechange = () => {},
    onclearcontext = () => {},
    onfilterchange = () => {},
    onclearalbum = () => {},
    placeResultID = '',
    searchResultID = '',
    onclearplacereresult = () => {},
    onbacktoplaces = () => {},
    onclearsearchresult = () => {},
    onbacktotimeline = () => {},
    timelineBytePrefetchEnabled = true,
    ontimelinebyteprefetchchange = () => {},
    onsourcemutationchange = () => {},
    browserUploadEnabled = false,
    onuploadrequest = () => {},
    onsessionexpired = () => {}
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
    sourceMutationBatchesEnabled?: boolean;
    taxonomyLibraries?: CatalogFilterLibrary[];
    albumID?: string;
    enabled?: boolean;
    csrfToken: string;
    initialContext?: TimelineFolderContext | null;
    initialFilter?: CatalogFilter;
    refreshGeneration?: number;
    uploadedPhotoCount?: number;
    uploadOpen?: boolean;
    layout?: GalleryLayout;
    showDetails?: boolean;
    thumbnailSize?: ThumbnailSize;
    onlayoutchange?: (layout: GalleryLayout) => void;
    ondetailschange?: (showDetails: boolean) => void;
    onthumbnailsizechange?: (thumbnailSize: ThumbnailSize) => void;
    onclearcontext?: () => void;
    onfilterchange?: (filter: CatalogFilter) => void;
    onclearalbum?: () => void;
    placeResultID?: string;
    searchResultID?: string;
    onclearplacereresult?: () => void;
    onbacktoplaces?: () => void;
    onclearsearchresult?: () => void;
    onbacktotimeline?: () => void;
    timelineBytePrefetchEnabled?: boolean;
    ontimelinebyteprefetchchange?: (enabled: boolean) => void;
    onsourcemutationchange?: () => void;
    browserUploadEnabled?: boolean;
    onuploadrequest?: (request: UploadRequest) => void;
    onsessionexpired?: () => void;
  } = $props();

  type LoadState = 'idle' | 'loading' | 'ready' | 'error';
  type TimelineError = Readonly<{ code: string; status: number }>;

  let loadState = $state<LoadState>('idle');
  let items = $state<TimelineItem[]>([]);
  let nextCursor = $state('');
  let message = $state('');
  let timelineError = $state<TimelineError | null>(null);
  let query = $state<TimelineQuery>(defaultTimelineQuery([]));
  let folderContext = $state<TimelineFolderContext | null>(null);
  let requestController = $state<AbortController | null>(null);
  let requestGeneration = 0;
  let timelinePrefetchEpoch = $state(0);
  let timelineBytePrefetchObjectURLs = $state<ReadonlyMap<string, string>>(new Map());
  let timelineBytePrefetchSupported = $state<boolean | null>(null);
  let selectedAssetID = $state<string | null>(null);
  let reviewOrigin = $state<TimelineCardIdentity | null>(null);
  let previewState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let previewMessage = $state('');
  let previewSequence = 0;
  let observedRefreshGeneration = -1;
  let shownUploadCount = $state(0);
  let reviewCorrectionChanged = false;
  let reviewPreferenceChanged = false;
  let reviewLibraryPreferenceChanged = false;
  let reviewSourceMutationChanged = false;
  let mounted = false;
  let observedExternalFilter = '';
  let observedExternalContext = '';
  let observedExternalAlbum = '';
  let observedExternalPlaceResult = '';
  let observedExternalSearchResult = $state('');
  let timelineRefineOpen = $state(false);
  let timelineRefineToggle = $state<HTMLButtonElement | null>(null);
  type BatchFlowState = 'idle' | 'confirming' | 'starting' | 'polling' | 'error';
  let selectionMode = $state(false);
  let analysisReviewTargets = $state<AnalysisReviewTarget[] | null>(null);
  let analysisReviewOrigin: HTMLElement | null = null;
  let analysisReviewChanged = false;
  let continuationChanged = $state(false);
  let selectedBatchItems = $state<SourceMutationBatchItemInput[]>([]);
  let batchFlowState = $state<BatchFlowState>('idle');
  let batchMessage = $state('');
  let batchController = $state<AbortController | null>(null);
  let batchGeneration = 0;
  let batchID = $state('');
  let batchStatus = $state<SourceMutationBatchStatus | null>(null);
  let batchInputItems = $state<SourceMutationBatchItemInput[]>([]);
  let batchInputLabels = $state<string[]>([]);
  let batchStatusMessage = $state('');
  let batchStartIdempotencyKey = '';
  let placeResultUnavailable = $state(false);
  let placeResultSort = $state<CatalogSort | undefined>(undefined);
  let searchResultUnavailable = $state(false);
  let sourceIntakeActivityState = $state<SourceIntakeActivityState | 'loading' | 'unavailable'>('loading');
  let sourceIntakeActivityController = $state<AbortController | null>(null);
  let sourceIntakeActivityTimer = $state<ReturnType<typeof setTimeout> | null>(null);
  let sourceIntakeActivityAttempt = 0;
  let sourceIntakeActivityGeneration = 0;
  let observedSourceIntakeLibraryScope = '';
  const timelineBytePrefetchController = new TimelineBytePrefetchController({
    onchange: (objectURLs) => {
      timelineBytePrefetchObjectURLs = objectURLs;
    },
    onpause: () => ontimelinebyteprefetchchange(false)
  });
  const visiblePreviews = new VisiblePreviewController(() => csrfToken, (expected, ready) => {
    items = items.map((item) => item.asset_id === expected.asset_id &&
      item.revision_id === expected.revision_id && item.library_id === expected.library_id
      ? { ...item, derivatives: [...item.derivatives, ...ready.filter((derivative) => !item.derivatives.some((existing) => existing.id === derivative.id))] }
      : item);
  });
  function registerVisiblePreview(node: HTMLElement, value: VisiblePreview) {
    return visiblePreviews.register(node, value);
  }
  $effect(() => visiblePreviews.setPaused(!enabled || selectedAssetID !== null));
  const groups = $derived(searchResultID
    ? groupSearchResultItems(items)
    : groupTimelineItems(items, placeResultID ? placeResultSort : query.sort));
  let timelineVirtualizerRoot = $state<HTMLElement | null>(null);
  let timelineVirtualizerFallback = $state<HTMLElement | null>(null);
  let timelineVirtualizerWidth = $state(0);
  let timelineVirtualizerColumns = $state(1);
  let timelineVirtualizerGap = $state(12);
  let timelineVirtualizerHeadingHeight = $state(56);
  let timelineVirtualizerGroupGap = $state(54);
  let timelineVirtualizerCaptionHeight = $state(45);
  let timelineVirtualizerSelectionControlHeight = $state(38);
  let timelineVirtualizerViewportTop = $state(0);
  let timelineVirtualizerViewportHeight = $state(1);
  let timelineFocusedIdentity = $state<TimelineCardIdentity | null>(null);
  let timelinePinnedIdentity = $state<TimelineCardIdentity | null>(null);
  let timelineFocusLeaveGeneration = 0;
  let pendingTimelineAnchor = $state<TimelineScrollAnchor | null>(null);
  // Comparison-only bookkeeping: making this reactive would let the
  // measurement effect wake itself whenever it publishes an equivalent fresh
  // layout object.
  let timelinePublishedLayout: TimelineVirtualLayout<TimelineItem> | null = null;
  const timelineSelectionAvailable = $derived(
    (sourceMutationBatchesEnabled || tagEditableLibraryIDs.length > 0) && folderContext === null && (!placeResultID || !placeResultUnavailable) &&
      searchResultID === observedExternalSearchResult && (!searchResultID || !searchResultUnavailable)
  );
  const timelineSelectionControlVisible = $derived(timelineSelectionAvailable && selectionMode);
  const timelineVirtualGroups = $derived<TimelineVirtualGroup<TimelineItem>[]>(
    groups.map((group) => ({
      key: group.key,
      label: group.label,
      items: group.items.map((item) => ({ item, identity: timelineIdentity(item), width: item.width, height: item.height }))
    }))
  );
  const timelineVirtualLayout = $derived(
    buildTimelineVirtualLayout(timelineVirtualGroups, {
      mode: layout,
      width: timelineVirtualizerWidth,
      columns: timelineVirtualizerColumns,
      gap: timelineVirtualizerGap,
      showDetails,
      headingHeight: timelineVirtualizerHeadingHeight,
      groupGap: timelineVirtualizerGroupGap,
      captionHeight: timelineVirtualizerCaptionHeight,
      selectionControlHeight: timelineVirtualizerSelectionControlHeight,
      showSelectionControl: timelineSelectionControlVisible
    })
  );
  const timelineVirtualWindow = $derived(
    calculateTimelineVirtualWindow(
      timelineVirtualLayout,
      timelineVirtualizerViewportTop,
      timelineVirtualizerViewportHeight,
      timelineFocusedIdentity ?? timelinePinnedIdentity ?? reviewOrigin
    )
  );
  const selected = $derived(selectedAssetID ? items.find((item) => item.asset_id === selectedAssetID) ?? null : null);
  const selectedIndex = $derived(selected ? items.findIndex((item) => item.asset_id === selected.asset_id) : -1);
  const activeFilter = $derived(catalogFilterFromTimelineQuery(query));
  const filterActive = $derived(isCatalogFilterActive(activeFilter));
  const batchSelectionVisible = $derived(timelineSelectionControlVisible);
  const batchSelectionScope = $derived(
    albumID ? ' in this album' : placeResultID ? ' in this map area' : searchResultID ? ' in these search results' : ''
  );
  const selectedBatchCount = $derived(selectedBatchItems.length);
  const batchItemsRemaining = $derived(Math.max(0, MAX_SOURCE_MUTATION_BATCH_ITEMS - selectedBatchCount));
  const sourceIntakeActivityActive = $derived(
    enabled && !albumID && !placeResultID && !searchResultID
  );

  onMount(() => {
    mounted = true;
    shownUploadCount = uploadedPhotoCount;
    timelineBytePrefetchSupported = timelineBytePrefetchController.start();
    folderContext = initialContext;
    query = defaultTimelineQuery(libraryIDs, initialContext, initialFilter, albumID || undefined);
    observedExternalFilter = JSON.stringify(initialFilter);
    observedExternalContext = JSON.stringify(initialContext);
    observedExternalAlbum = albumID;
    observedExternalPlaceResult = placeResultID;
    observedExternalSearchResult = searchResultID;
    observedSourceIntakeLibraryScope = sourceIntakeLibraryScope();
    if (enabled) void loadTimeline(true);
    synchronizeSourceIntakeActivity();
  });

  $effect(() => {
    if (!mounted) return;
    const nextFilter = JSON.stringify(initialFilter);
    const nextContext = JSON.stringify(initialContext);
    const nextAlbum = albumID;
    const nextPlaceResult = placeResultID;
    const nextSearchResult = searchResultID;
    if (nextFilter === observedExternalFilter && nextContext === observedExternalContext && nextAlbum === observedExternalAlbum && nextPlaceResult === observedExternalPlaceResult && nextSearchResult === observedExternalSearchResult) return;
    const searchResultChanged = nextSearchResult !== observedExternalSearchResult;
    observedExternalFilter = nextFilter;
    observedExternalContext = nextContext;
    observedExternalAlbum = nextAlbum;
    observedExternalPlaceResult = nextPlaceResult;
    observedExternalSearchResult = nextSearchResult;
    folderContext = initialContext;
    query = defaultTimelineQuery(libraryIDs, initialContext, initialFilter, albumID || undefined);
    resetTimelineForQuery(searchResultChanged, searchResultChanged);
  });

  $effect(() => {
    if (!mounted) return;
    const nextScope = sourceIntakeLibraryScope();
    const active = sourceIntakeActivityActive;
    untrack(() => {
      if (nextScope !== observedSourceIntakeLibraryScope) {
        observedSourceIntakeLibraryScope = nextScope;
        stopSourceIntakeActivityPolling();
        sourceIntakeActivityState = 'loading';
      }
      if (!active) {
        stopSourceIntakeActivityPolling();
        sourceIntakeActivityState = 'loading';
        return;
      }
      synchronizeSourceIntakeActivity();
    });
  });

  $effect(() => {
    timelineBytePrefetchController.setDisplay(layout, thumbnailSize);
    timelineBytePrefetchController.setScope(timelineBytePrefetchScopeSignature({
      query,
      libraryIDs,
      folderContext,
      albumID: albumID || undefined,
      placeResultID: placeResultID || undefined,
      searchResultID: searchResultID || undefined,
      layout,
      thumbnailSize,
      epoch: timelinePrefetchEpoch
    }));
    timelineBytePrefetchController.setEnabled(enabled && timelineBytePrefetchEnabled);
    timelineBytePrefetchController.setReviewOpen(selected !== null);
  });

  onDestroy(() => {
    requestGeneration += 1;
    requestController?.abort();
    sourceIntakeActivityGeneration += 1;
    sourceIntakeActivityController?.abort();
    if (sourceIntakeActivityTimer) clearTimeout(sourceIntakeActivityTimer);
    previewSequence += 1;
    batchGeneration += 1;
    batchController?.abort();
    timelineBytePrefetchController.close();
    visiblePreviews.close();
  });

  $effect(() => {
    if (!batchSelectionVisible && selectedBatchItems.length > 0) selectedBatchItems = [];
  });

  $effect(() => {
    // These are layout inputs, not authorities: re-run the measurement owner
    // when a control changes even if the outer element did not resize.
    void layout;
    void showDetails;
    void thumbnailSize;
    void timelineVirtualGroups;
    void timelineSelectionControlVisible;
    const root = timelineVirtualizerRoot;
    if (!root || typeof window === 'undefined') return;
    let frame: number | null = null;
    const update = () => {
      frame = null;
      const style = getComputedStyle(root);
      const rect = root.getBoundingClientRect();
      const width = Math.max(1, root.clientWidth);
      const columns = Math.max(1, Number.parseInt(style.getPropertyValue('--timeline-virtual-columns'), 10) || 1);
      // Custom properties preserve author tokens (`clamp(...)`) rather than
      // their resolved length, so read columnGap from the computed block.
      const gap = Math.max(0, Number.parseFloat(style.columnGap) || 0);
      const headingHeight = Math.max(1, Number.parseFloat(style.getPropertyValue('--timeline-virtual-heading-height')) || 56);
      const groupGap = Math.max(0, Number.parseFloat(style.getPropertyValue('--timeline-virtual-group-gap')) || 54);
      const captionHeight = Math.max(1, Number.parseFloat(style.getPropertyValue('--timeline-virtual-caption-height')) || 45);
      const selectionControlHeight = Math.max(1, Number.parseFloat(style.getPropertyValue('--timeline-virtual-selection-height')) || 38);
      const viewportTop = Math.max(0, -rect.top);
      const successor = buildTimelineVirtualLayout(timelineVirtualGroups, {
        mode: layout,
        width,
        columns,
        gap,
        showDetails,
        headingHeight,
        groupGap,
        captionHeight,
        selectionControlHeight,
        showSelectionControl: timelineSelectionControlVisible
      });
      if (timelinePublishedLayout && !sameTimelineVirtualLayout(timelinePublishedLayout, successor)) {
        pendingTimelineAnchor = findTimelineScrollAnchor(timelinePublishedLayout, timelineVirtualizerViewportTop);
      }
      timelinePublishedLayout = successor;
      timelineVirtualizerWidth = width;
      timelineVirtualizerColumns = columns;
      timelineVirtualizerGap = gap;
      timelineVirtualizerHeadingHeight = headingHeight;
      timelineVirtualizerGroupGap = groupGap;
      timelineVirtualizerCaptionHeight = captionHeight;
      timelineVirtualizerSelectionControlHeight = selectionControlHeight;
      timelineVirtualizerViewportTop = viewportTop;
      timelineVirtualizerViewportHeight = Math.max(1, window.innerHeight);
    };
    const schedule = () => {
      if (frame !== null) return;
      frame = requestAnimationFrame(update);
    };
    const onScroll = () => schedule();
    const onResize = () => schedule();
    const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(schedule) : null;
    observer?.observe(root);
    window.addEventListener('scroll', onScroll, { passive: true });
    window.addEventListener('resize', onResize);
    update();
    return () => {
      window.removeEventListener('scroll', onScroll);
      window.removeEventListener('resize', onResize);
      observer?.disconnect();
      if (frame !== null) cancelAnimationFrame(frame);
    };
  });

  $effect(() => {
    const anchor = pendingTimelineAnchor;
    const root = timelineVirtualizerRoot;
    void timelineVirtualLayout.height;
    if (!anchor || !root || typeof window === 'undefined') return;
    pendingTimelineAnchor = null;
    const scrollTop = scrollTopForTimelineAnchor(timelineVirtualLayout, anchor);
    if (scrollTop === null) return;
    void (async () => {
      await tick();
      const rootTop = root.getBoundingClientRect().top + window.scrollY;
      window.scrollTo({ left: window.scrollX, top: rootTop + scrollTop });
    })();
  });

  // Changes made elsewhere in the page, such as restoring from the trash.
  $effect(() => {
    if (observedRefreshGeneration < 0) {
      observedRefreshGeneration = refreshGeneration;
      return;
    }
    if (refreshGeneration === observedRefreshGeneration) return;
    observedRefreshGeneration = refreshGeneration;
    resetTimelineForQuery();
  });

  // Finished uploads never close the open photo, drop a selection or lose the
  // person's place. They wait for a click, except in an empty timeline or when
  // the upload window closes and nothing would be lost.
  const newPhotoCount = $derived(uploadedPhotoCount - shownUploadCount);
  $effect(() => {
    if (newPhotoCount > 0 && items.length === 0 && loadState === 'ready') untrack(() => resetTimelineForQuery());
  });
  let uploadWasOpen = false;
  $effect(() => {
    const closed = uploadWasOpen && !uploadOpen;
    uploadWasOpen = uploadOpen;
    if (!closed) return;
    untrack(() => {
      const nothingToLose = selectedAssetID === null && selectedBatchCount === 0 && window.scrollY < window.innerHeight;
      if (newPhotoCount > 0 && nothingToLose) resetTimelineForQuery();
    });
  });

  function stopSourceIntakeActivityPolling() {
    sourceIntakeActivityGeneration += 1;
    sourceIntakeActivityController?.abort();
    sourceIntakeActivityController = null;
    if (sourceIntakeActivityTimer) clearTimeout(sourceIntakeActivityTimer);
    sourceIntakeActivityTimer = null;
    sourceIntakeActivityAttempt = 0;
  }

  function sourceIntakeLibraryScope() {
    return [...libraryIDs].sort().join(',');
  }

  function synchronizeSourceIntakeActivity() {
    if (!sourceIntakeActivityActive) {
      stopSourceIntakeActivityPolling();
      sourceIntakeActivityState = 'loading';
      return;
    }
    if (sourceIntakeActivityState !== 'loading' &&
      (sourceIntakeActivityState === 'unavailable' || !sourceIntakeActivityIsTransient(sourceIntakeActivityState))) return;
    if (sourceIntakeActivityController || sourceIntakeActivityTimer) return;
    void refreshSourceIntakeActivity();
  }

  function sourceIntakeActivityRequestIsCurrent(controller: AbortController, generation: number) {
    return mounted && sourceIntakeActivityActive && !controller.signal.aborted &&
      sourceIntakeActivityController === controller && sourceIntakeActivityGeneration === generation;
  }

  function scheduleSourceIntakeActivityPoll(generation: number) {
    if (!sourceIntakeActivityActive || sourceIntakeActivityTimer ||
      !sourceIntakeActivityState || sourceIntakeActivityState === 'loading' ||
      sourceIntakeActivityState === 'unavailable' ||
      !sourceIntakeActivityIsTransient(sourceIntakeActivityState)) return;
    const delay = sourceIntakeActivityDelay(sourceIntakeActivityAttempt);
    sourceIntakeActivityAttempt += 1;
    sourceIntakeActivityTimer = setTimeout(() => {
      sourceIntakeActivityTimer = null;
      if (sourceIntakeActivityGeneration === generation) void refreshSourceIntakeActivity();
    }, delay);
  }

  async function refreshSourceIntakeActivity() {
    if (!sourceIntakeActivityActive || sourceIntakeActivityController) return;
    const controller = new AbortController();
    const generation = sourceIntakeActivityGeneration;
    sourceIntakeActivityController = controller;
    try {
      const activity = await getSourceIntakeActivity(fetch, controller.signal);
      if (!sourceIntakeActivityRequestIsCurrent(controller, generation)) return;
      if (!isSourceIntakeActivity(activity)) throw new Error('invalid source intake activity response');
      sourceIntakeActivityState = activity.state;
      // An empty catalogue has no loaded pagination/selection to disturb.
      // Recheck it while intake advances so the first photos arrive unaided.
      if (items.length === 0 && loadState === 'ready' &&
        ['caching', 'inspecting', 'partial_ready', 'complete'].includes(activity.state)) {
        void loadTimeline(true);
      }
      if (sourceIntakeActivityIsTransient(activity.state)) {
        scheduleSourceIntakeActivityPoll(generation);
      } else {
        sourceIntakeActivityAttempt = 0;
      }
    } catch {
      if (!sourceIntakeActivityRequestIsCurrent(controller, generation)) return;
      sourceIntakeActivityState = 'unavailable';
      sourceIntakeActivityAttempt = 0;
    } finally {
      if (sourceIntakeActivityController === controller) sourceIntakeActivityController = null;
    }
  }

  async function loadTimeline(reset: boolean) {
    if (!enabled || (!reset && (!nextCursor || loadState === 'loading'))) return;
    if (reset) timelinePrefetchEpoch += 1;
    const requestedCursor = reset ? '' : nextCursor;
    const { controller, generation } = beginTimelineRequest();
    if (reset) {
      items = [];
      nextCursor = '';
    }
    message = '';
    timelineError = null;
    continuationChanged = false;
    try {
      const page = searchResultID
        ? await getSearchResultTimeline(
          searchResultID,
          { limit: 60, cursor: requestedCursor || undefined },
          fetch,
          controller.signal
        )
        : placeResultID
        ? await getPlacesResultTimeline(
          placeResultID,
          { limit: 60, cursor: requestedCursor || undefined },
          fetch,
          controller.signal
        )
        : await getTimeline({
          ...query,
          limit: 60,
          cursor: requestedCursor || undefined
        }, fetch, controller.signal);
      if (!isCurrentTimelineRequest(controller, generation)) return;
      if (placeResultID && placeResultSort !== undefined && page.sort !== placeResultSort) {
        throw new APIError('Places returned an inconsistent Timeline.', 200, 'invalid_places_result');
      }
      items = reset ? page.items : [...items, ...page.items];
      nextCursor = page.next_cursor ?? '';
      if (placeResultID && page.sort !== undefined) placeResultSort = page.sort;
      loadState = 'ready';
    } catch (error) {
      if (!isCurrentTimelineRequest(controller, generation)) return;
      loadState = 'error';
      if (error instanceof APIError && error.status === 401) {
        onsessionexpired();
        return;
      }
      timelineError = error instanceof APIError ? { code: error.code, status: error.status } : null;
      if (searchResultID && isSearchResultUnavailable()) {
        searchResultUnavailable = true;
        nextCursor = '';
        selectedBatchItems = [];
        batchStartIdempotencyKey = '';
        batchMessage = '';
        if (batchFlowState === 'confirming' || batchFlowState === 'error') batchFlowState = 'idle';
      }
      if (placeResultID && isPlaceResultUnavailable()) {
        placeResultUnavailable = true;
        nextCursor = '';
        selectedBatchItems = [];
        batchStartIdempotencyKey = '';
        batchMessage = '';
        if (batchFlowState === 'confirming' || batchFlowState === 'error') batchFlowState = 'idle';
      }
      continuationChanged = Boolean(requestedCursor && !searchResultID && !placeResultID && timelineError?.code === 'invalid_gallery_query');
      message = continuationChanged
        ? 'Results changed while you were browsing. Reload photographs to continue with the same filters.'
        : isSearchResultUnavailable()
        ? 'This search result is no longer available. Return to Timeline to start a new search.'
        : isPlaceResultUnavailable()
        ? 'This selected map area is no longer available. Return to Places to choose another area.'
        : timelineError?.code === 'invalid_gallery_query'
        ? 'These filters are no longer valid; reset filters to continue.'
        : 'The catalogue could not be loaded. Your originals remain untouched.';
    }
  }

  function beginTimelineRequest() {
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    const generation = ++requestGeneration;
    loadState = 'loading';
    return { controller, generation };
  }

  function isCurrentTimelineRequest(controller: AbortController, generation: number) {
    return !controller.signal.aborted && requestController === controller && requestGeneration === generation;
  }

  function isPlaceResultUnavailable() {
    return timelineError?.code === 'places_result_unavailable' || timelineError?.code === 'invalid_places_result';
  }

  function isSearchResultUnavailable() {
    return timelineError?.code === 'search_result_unavailable' || timelineError?.code === 'invalid_search_result';
  }

  function registerTimelineCard(node: HTMLElement, item: TimelineItem) {
    return timelineBytePrefetchController.register(node, item);
  }

  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Non-reactive request/timer/DOM bookkeeping; visible state is published separately.
  const timelineCardButtons = new Map<string, HTMLButtonElement>();

  function registerTimelineCardButton(node: HTMLButtonElement, item: TimelineItem) {
    let identity = timelineIdentity(item);
    let key = timelineIdentityKey(identity);
    timelineCardButtons.set(key, node);
    return {
      update(nextItem: TimelineItem) {
        const nextIdentity = timelineIdentity(nextItem);
        const nextKey = timelineIdentityKey(nextIdentity);
        if (nextKey === key) return;
        if (timelineCardButtons.get(key) === node) timelineCardButtons.delete(key);
        identity = nextIdentity;
        key = nextKey;
        timelineCardButtons.set(key, node);
      },
      destroy() {
        if (timelineCardButtons.get(key) === node) timelineCardButtons.delete(key);
      }
    };
  }

  function noteTimelineCardFocus(item: TimelineItem) {
    timelineFocusLeaveGeneration += 1;
    timelineFocusedIdentity = timelineIdentity(item);
    if (selectedAssetID === null) timelinePinnedIdentity = null;
  }

  function clearTimelineFocusAfterLeave() {
    const generation = ++timelineFocusLeaveGeneration;
    void tick().then(() => {
      if (generation !== timelineFocusLeaveGeneration || timelineVirtualizerRoot?.contains(document.activeElement)) return;
      timelineFocusedIdentity = null;
      if (selectedAssetID === null) timelinePinnedIdentity = null;
    });
  }

  async function revealAndFocusTimelineCard(identity: TimelineCardIdentity | null) {
    const root = timelineVirtualizerRoot;
    const card = identity ? findTimelineVirtualCard(timelineVirtualLayout, identity) : null;
    if (!root || !card || !identity) {
      timelineVirtualizerFallback?.focus();
      timelinePinnedIdentity = null;
      return;
    }
    const exactIdentity = identity;
    timelinePinnedIdentity = exactIdentity;
    const rootTop = root.getBoundingClientRect().top + window.scrollY;
    const centered = Math.max(0, card.y - Math.max(0, (window.innerHeight - card.height) / 2));
    window.scrollTo({ left: window.scrollX, top: rootTop + centered });
    await tick();
    const button = timelineCardButtons.get(timelineIdentityKey(exactIdentity));
    button?.focus();
    if (document.activeElement !== button) timelineVirtualizerFallback?.focus();
    timelinePinnedIdentity = null;
  }

  function applyQuery(nextQuery: TimelineQuery) {
    if (placeResultID) return;
    query = { ...nextQuery, libraryIDs };
    observedExternalFilter = JSON.stringify(catalogFilterFromTimelineQuery(query));
    onfilterchange(catalogFilterFromTimelineQuery(query));
    resetTimelineForQuery();
  }

  function applyTimelineSort(event: Event) {
    if (placeResultID) return;
    const sort = (event.currentTarget as HTMLSelectElement).value;
    if (!isCatalogSort(sort)) return;
    const prepared = prepareTimelineQuery(
      { ...timelineFilterValuesFromQuery(query), sort },
      libraryIDs,
      folderContext,
      albumID || undefined
    );
    if ('error' in prepared) return;
    applyQuery(prepared.query);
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

  function toggleTimelineRefine() {
    timelineRefineOpen = !timelineRefineOpen;
  }

  function closeTimelineRefine() {
    timelineRefineOpen = false;
    timelineRefineToggle?.focus();
  }

  function resetQuery() {
    if (placeResultID) return;
    query = defaultTimelineQuery(libraryIDs, folderContext, undefined, albumID || undefined);
    observedExternalFilter = JSON.stringify({});
    onfilterchange({});
    resetTimelineForQuery();
  }

  function removeFolderContext() {
    folderContext = null;
    observedExternalContext = JSON.stringify(null);
    onclearcontext();
    const { sourceID: _sourceID, folder: _folder, ...withoutContext } = query;
    query = { ...withoutContext, libraryIDs };
    resetTimelineForQuery();
  }

  function resetTimelineForQuery(clearPendingBatchSelection = false, resetSearchResultLatch = false) {
    shownUploadCount = untrack(() => uploadedPhotoCount);
    requestGeneration += 1;
    requestController?.abort();
    previewSequence += 1;
    selectedAssetID = null;
    reviewOrigin = null;
    timelinePinnedIdentity = null;
    timelineFocusedIdentity = null;
    timelinePublishedLayout = null;
    pendingTimelineAnchor = null;
    previewState = 'idle';
    previewMessage = '';
    selectedBatchItems = [];
    batchStartIdempotencyKey = '';
    placeResultUnavailable = false;
    placeResultSort = undefined;
    if (resetSearchResultLatch) searchResultUnavailable = false;
    if (clearPendingBatchSelection) {
      if (batchFlowState === 'confirming' || batchFlowState === 'error') batchFlowState = 'idle';
      batchMessage = '';
    }
    items = [];
    nextCursor = '';
    loadState = 'idle';
    message = '';
    timelineError = null;
    void loadTimeline(true);
  }

  function itemCanBeBatchSelected(item: TimelineItem) {
    return isSafeUUID(item.asset_id) && isSafeUUID(item.revision_id);
  }

  function isBatchItemSelected(item: TimelineItem) {
    return selectedBatchItems.some((selectedItem) => selectedItem.asset_id === item.asset_id);
  }

  function toggleBatchItem(item: TimelineItem, checked: boolean) {
    if (!batchSelectionVisible || !itemCanBeBatchSelected(item)) return;
    if (checked) {
      if (isBatchItemSelected(item) || selectedBatchItems.length >= MAX_SOURCE_MUTATION_BATCH_ITEMS) return;
      selectedBatchItems = [...selectedBatchItems, {
        asset_id: item.asset_id,
        expected_revision_id: item.revision_id
      }];
      batchStartIdempotencyKey = '';
      return;
    }
    selectedBatchItems = selectedBatchItems.filter((selectedItem) => selectedItem.asset_id !== item.asset_id);
    batchStartIdempotencyKey = '';
  }

  function selectLoadedBatchItems() {
    if (!batchSelectionVisible) return;
    const additions = items
      .filter((item) => itemCanBeBatchSelected(item) && !isBatchItemSelected(item))
      .slice(0, batchItemsRemaining)
      .map((item) => ({ asset_id: item.asset_id, expected_revision_id: item.revision_id }));
    selectedBatchItems = [...selectedBatchItems, ...additions];
    if (additions.length > 0) batchStartIdempotencyKey = '';
  }

  function clearBatchSelection() {
    if (batchFlowState === 'starting') return;
    selectedBatchItems = [];
    batchStartIdempotencyKey = '';
    batchMessage = '';
    if (batchFlowState === 'confirming' || batchFlowState === 'error') batchFlowState = 'idle';
  }

  function openAnalysisReview(opener: HTMLElement) {
    if (batchFlowState === 'starting' || selectedBatchItems.length === 0) return;
    const targets = selectedBatchItems.map((selection) => {
      const item = items.find((candidate) => candidate.asset_id === selection.asset_id && candidate.revision_id === selection.expected_revision_id);
      return item ? { asset_id: item.asset_id, revision_id: item.revision_id, library_id: item.library_id, label: item.filename, library_label: taxonomyLibraries.find((library) => library.library_id === item.library_id)?.library_name } : null;
    });
    if (targets.some((target) => target === null)) { batchMessage = 'Selected photographs changed. Reload photographs and select them again.'; return; }
    batchFlowState = 'idle'; batchMessage = '';
    analysisReviewOrigin = opener; analysisReviewChanged = false;
    analysisReviewTargets = targets.filter((target) => target !== null);
  }

  async function closeAnalysisReview() {
    analysisReviewTargets = null;
    if (analysisReviewChanged) resetTimelineForQuery();
    await tick();
    if (analysisReviewOrigin?.isConnected && !(analysisReviewOrigin instanceof HTMLButtonElement && analysisReviewOrigin.disabled)) analysisReviewOrigin.focus();
    else timelineVirtualizerFallback?.focus();
    analysisReviewOrigin = null;
  }

  function beginBatchConfirmation() {
    if (!batchSelectionVisible || selectedBatchItems.length === 0 || batchFlowState === 'starting') return;
    batchFlowState = 'confirming';
    if (!batchStartIdempotencyKey) batchStartIdempotencyKey = createSourceMutationBatchIdempotencyKey();
    batchMessage = '';
  }

  function cancelBatchConfirmation() {
    if (batchFlowState === 'starting') return;
    batchFlowState = 'idle';
    batchMessage = '';
  }

  async function startBatch() {
    if (!batchSelectionVisible || selectedBatchItems.length === 0 || batchFlowState !== 'confirming') return;
    const input = selectedBatchItems.slice();
    const labels = input.map((selectedItem) => items.find((item) => item.asset_id === selectedItem.asset_id)?.filename ?? 'Selected photograph');
    const controller = beginBatchRequest();
    batchFlowState = 'starting';
    batchMessage = 'Submitting the selected photographs…';
    try {
      const status = await startSourceMutationBatch(input, csrfToken, { signal: controller.signal, idempotencyKey: batchStartIdempotencyKey });
      if (!isCurrentBatchRequest(controller)) return;
      batchID = status.batch_id;
      batchStatus = status;
      batchInputItems = input;
      batchInputLabels = labels;
      selectedBatchItems = [];
      batchMessage = status.replayed
        ? 'This selection was safely replayed; accepted work may still be processing.'
        : 'Trash batch accepted; accepted items may still be processing.';
      batchStatusMessage = '';
      batchFlowState = isBatchTerminal(status) ? 'idle' : 'polling';
      // Timeline membership is authoritative and may change as child work is
      // accepted. Refresh only after the durable batch command is accepted.
      onsourcemutationchange();
      resetTimelineForQuery();
      if (!isBatchTerminal(status)) void pollBatchStatus(status.batch_id, controller, batchGeneration);
    } catch (error) {
      if (!isCurrentBatchRequest(controller)) return;
      batchFlowState = 'error';
      batchMessage = sourceMutationBatchErrorMessage(error);
    }
  }

  function beginBatchRequest() {
    batchController?.abort();
    const controller = new AbortController();
    batchController = controller;
    batchGeneration += 1;
    return controller;
  }

  function isCurrentBatchRequest(controller: AbortController, generation = batchGeneration) {
    return mounted && !controller.signal.aborted && batchController === controller && batchGeneration === generation;
  }

  async function pollBatchStatus(id: string, controller: AbortController, generation: number) {
    const delays = [300, 600, 1_000, 1_500, 2_000, 2_000] as const;
    for (const delay of delays) {
      await waitForBatchPoll(delay, controller.signal);
      if (!isCurrentBatchRequest(controller, generation) || batchID !== id) return;
      try {
        const status = await getSourceMutationBatch(id, fetch, controller.signal);
        if (!isCurrentBatchRequest(controller, generation) || batchID !== id) return;
        if (!isSourceMutationBatchStatus(status)) return;
        batchStatus = status;
        if (isBatchTerminal(status)) {
          batchFlowState = 'idle';
          batchStatusMessage = batchTerminalMessage(status);
          onsourcemutationchange();
          return;
        }
      } catch (error) {
        if (!isCurrentBatchRequest(controller, generation)) return;
        batchFlowState = 'error';
        batchStatusMessage = sourceMutationBatchErrorMessage(error);
        return;
      }
    }
    if (isCurrentBatchRequest(controller, generation) && !isBatchTerminal(batchStatus)) {
      batchFlowState = 'idle';
      batchStatusMessage = 'Batch progress is still being processed. Reload status to check again.';
    }
  }

  async function reloadBatchStatus() {
    if (!batchID) return;
    const controller = beginBatchRequest();
    const generation = batchGeneration;
    batchStatusMessage = 'Reloading batch status…';
    try {
      const status = await getSourceMutationBatch(batchID, fetch, controller.signal);
      if (!isCurrentBatchRequest(controller, generation)) return;
      batchStatus = status;
      batchFlowState = isBatchTerminal(status) ? 'idle' : 'polling';
      batchStatusMessage = isBatchTerminal(status) ? batchTerminalMessage(status) : 'Batch progress is still being processed.';
      if (!isBatchTerminal(status)) void pollBatchStatus(status.batch_id, controller, generation);
    } catch (error) {
      if (!isCurrentBatchRequest(controller, generation)) return;
      batchFlowState = 'error';
      batchStatusMessage = sourceMutationBatchErrorMessage(error);
    }
  }

  async function commandBatch(operation: 'cancel' | 'retry') {
    const current = batchStatus;
    if (!current || !batchID || !canIssueBatchCommand(current, operation)) return;
    const controller = beginBatchRequest();
    const generation = batchGeneration;
    batchFlowState = 'starting';
    batchStatusMessage = operation === 'cancel' ? 'Cancelling unissued work…' : 'Retrying failed work…';
    try {
      const status = await commandSourceMutationBatch(batchID, operation, current.generation, csrfToken, {
        fetcher: fetch,
        signal: controller.signal,
        idempotencyKey: `source-mutation-batch-command.${batchID}.${current.generation}.${operation}`
      });
      if (!isCurrentBatchRequest(controller, generation)) return;
      batchStatus = status;
      batchFlowState = isBatchTerminal(status) ? 'idle' : 'polling';
      batchStatusMessage = operation === 'cancel'
        ? 'Unissued work was cancelled; accepted items may still be processing.'
        : 'Retry accepted; accepted items may still be processing.';
      onsourcemutationchange();
      if (!isBatchTerminal(status)) void pollBatchStatus(status.batch_id, controller, generation);
    } catch (error) {
      if (!isCurrentBatchRequest(controller, generation)) return;
      batchFlowState = 'error';
      batchStatusMessage = sourceMutationBatchErrorMessage(error);
    }
  }

  function batchItemStatus(ordinal: number): SourceMutationBatchItemStatus | undefined {
    return batchStatus?.items?.find((item) => item.ordinal === ordinal);
  }

  function batchStateLabel(state: SourceMutationBatchItemStatus['state'] | 'missing') {
    if (state === 'queued') return 'Queued';
    if (state === 'issued') return 'Accepted; processing may still be pending';
    if (state === 'failed') return 'Not accepted';
    if (state === 'cancelled') return 'Cancelled before acceptance';
    return 'Status unavailable; reload to check';
  }

  function batchFailureLabel(code: SourceMutationBatchFailureCode | undefined) {
    if (code === 'authority_lost') return 'Current authority is no longer available.';
    if (code === 'unavailable') return 'The photograph is no longer available for this operation.';
    if (code === 'cancelled') return 'The queued operation was cancelled.';
    if (code === 'driver_failed') return 'The batch could not issue this operation.';
    return '';
  }

  function isBatchTerminal(status: SourceMutationBatchStatus | null | undefined) {
    return status?.state === 'completed' || status?.state === 'cancelled' || status?.state === 'dead';
  }

  function batchTerminalMessage(status: SourceMutationBatchStatus) {
    if (status.state === 'dead') return 'The batch stopped before all queued work was accepted; retry is available for failed items.';
    if (status.state === 'cancelled') return 'The batch was cancelled; accepted items may still be processing.';
    return status.failed || status.cancelled
      ? 'The batch finished with partial results; accepted items may still be processing.'
      : 'The batch finished accepting work; accepted items may still be processing.';
  }

  function canIssueBatchCommand(status: SourceMutationBatchStatus, operation: 'cancel' | 'retry') {
    if (operation === 'cancel') return status.state === 'queued' && status.queued > 0;
    return isBatchTerminal(status) && (status.failed > 0 || status.cancelled > 0);
  }

  function waitForBatchPoll(delay: number, signal: AbortSignal) {
    return new Promise<void>((resolve) => {
      if (signal.aborted) {
        resolve();
        return;
      }
      const timer = globalThis.setTimeout(done, delay);
      signal.addEventListener('abort', done, { once: true });
      function done() {
        globalThis.clearTimeout(timer);
        signal.removeEventListener('abort', done);
        resolve();
      }
    });
  }

  function isSafeUUID(value: unknown): value is string {
    return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value);
  }

  function itemMeta(item: TimelineItem) {
    return `${item.library_name} · ${formatCaptureMetadata(item)}`;
  }

  function selectReviewItem(item: TimelineItem) {
    selectedAssetID = item.asset_id;
    previewState = 'loading';
    previewMessage = 'Preparing a display-sized preview…';
    const sequence = ++previewSequence;
    void prepareLightbox(item, sequence);
  }

  function openReview(item: TimelineItem) {
    reviewOrigin = timelineIdentity(item);
    timelinePinnedIdentity = reviewOrigin;
    reviewCorrectionChanged = false;
    reviewPreferenceChanged = false;
    reviewLibraryPreferenceChanged = false;
    reviewSourceMutationChanged = false;
    selectReviewItem(item);
  }

  function selectReviewIndex(index: number) {
    const item = items[index];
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
    const refreshRequired = correctionChanged ||
      (preferenceChanged && (query.favorite === true || query.ratingMin !== undefined)) ||
      (libraryPreferenceChanged && (query.libraryFavorite === true || query.libraryRatingMin !== undefined)) ||
      sourceMutationChanged;
    if (refreshRequired) {
      resetTimelineForQuery();
      await tick();
      timelineVirtualizerFallback?.focus();
      return;
    }
    await tick();
    await revealAndFocusTimelineCard(origin);
  }

  function handleCorrectionChange() {
    reviewCorrectionChanged = true;
  }

  function handlePreferenceChange() {
    if (query.favorite === true || query.ratingMin !== undefined) {
      if (selectedAssetID === null) resetTimelineForQuery();
      else reviewPreferenceChanged = true;
    }
  }

  function handleLibraryPreferenceChange() {
    if (query.libraryFavorite === true || query.libraryRatingMin !== undefined) {
      if (selectedAssetID === null) resetTimelineForQuery();
      else reviewLibraryPreferenceChanged = true;
    }
  }

  function handleSourceMutationChange() {
    if (selectedAssetID === null) resetTimelineForQuery();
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
    items = items.map((item) => {
      if (item.asset_id !== assetID) return item;
      const replacements = new Map(ready.map((derivative) => [`${derivative.recipe}:${derivative.format}`, derivative]));
      const retained = item.derivatives.filter(
        (derivative) => !replacements.has(`${derivative.recipe}:${derivative.format}`)
      );
      return { ...item, derivatives: [...retained, ...ready] };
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

<section class="page-heading" aria-labelledby="timeline-title">
  <div>
    <span class="eyebrow">{searchResultID ? 'Search results' : placeResultID ? 'Places result' : 'Your photographs'}</span>
    <h1 bind:this={timelineVirtualizerFallback} id="timeline-title" tabindex="-1">{searchResultID ? 'Search results' : placeResultID ? 'Map area' : query.favorite ? 'Favourites' : 'Timeline'}</h1>
  </div>

  <div class="gallery-heading-actions">
    {#if !searchResultID && !placeResultID}
      <div class="timeline-heading-actions" aria-label="Timeline quick actions">
        <label class="timeline-sort-control" title="Capture order uses the selected camera, filename or source-modified date; missing dates use Added.">
          <span>Sort</span>
          <select value={query.sort ?? 'capture_newest'} disabled={!enabled} onchange={applyTimelineSort}>
            {#each CATALOG_SORTS as sort (sort)}
              <option value={sort}>{sortLabel(sort)}</option>
            {/each}
          </select>
        </label>
        <button
          bind:this={timelineRefineToggle}
          class="secondary-action compact-action"
          class:active={filterActive}
          type="button"
          aria-label={`${timelineRefineOpen ? 'Hide refine' : 'Refine'}${filterActive ? ' (filters active)' : ''}`}
          title={filterActive ? 'Refine photographs (filters active)' : 'Refine photographs'}
          onclick={toggleTimelineRefine}
          disabled={!enabled}
          aria-expanded={timelineRefineOpen}
          aria-controls="timeline-refine-panel"
        >
          <ActionIcon name="filter" />
        </button>
      </div>
    {/if}
    {#if browserUploadEnabled}
      <button class="secondary-action upload-entry compact-action" type="button" aria-label="Upload photographs" title="Upload photographs" onclick={(event) => onuploadrequest({ opener: event.currentTarget as HTMLElement })}>
        <ActionIcon name="upload" />
      </button>
    {/if}
    {#if timelineSelectionAvailable}
      <button class="secondary-action compact-action" type="button" aria-label="Select photographs" title="Select photographs" aria-pressed={selectionMode} disabled={!enabled || batchFlowState === 'starting'} onclick={() => { clearBatchSelection(); selectionMode = !selectionMode; }}><ActionIcon name="select" /></button>
    {/if}
    <button class="secondary-action compact-action" type="button" aria-label="Gallery display options" title="Gallery display options" popovertarget="gallery-display-options"><ActionIcon name="more" /></button>
    <div id="gallery-display-options" class="gallery-options-popover" popover="auto" role="region" aria-label="Gallery display options">
      <strong>Display options</strong>
      <button class="secondary-action" type="button" disabled={!enabled || loadState === 'loading' || batchFlowState === 'starting'} onclick={() => resetTimelineForQuery(true)}>Refresh photographs</button>
    <button
      class="secondary-action"
      type="button"
      disabled={!enabled || timelineBytePrefetchSupported === false}
      onclick={() => ontimelinebyteprefetchchange(!timelineBytePrefetchEnabled)}
      aria-pressed={timelineBytePrefetchSupported !== false && timelineBytePrefetchEnabled}
      title={timelineBytePrefetchSupported === false
        ? 'Load ahead is unavailable in this browser'
        : 'Load one browser viewport ahead'}
    >
      Load ahead · {timelineBytePrefetchSupported === false ? 'Unavailable' : timelineBytePrefetchEnabled ? 'On' : 'Off'}
    </button>
    <GalleryDisplayControls
      {layout}
      {showDetails}
      {thumbnailSize}
      {onlayoutchange}
      {ondetailschange}
      {onthumbnailsizechange}
    />
    </div>
  </div>
</section>

{#if placeResultID}
  <section class="gallery-scope-context" aria-label="Selected map area">
    <div>
      <span class="eyebrow">Selected map area</span>
      <p>Showing photographs authorized for the area you chose in Places.</p>
    </div>
    <div class="gallery-scope-actions">
      <button class="secondary-action" type="button" onclick={onclearplacereresult}>Remove map area</button>
      <button class="secondary-action" type="button" onclick={onbacktoplaces}>Back to Places</button>
    </div>
  </section>
{/if}

{#if searchResultID}
  <section class="gallery-scope-context" aria-label="Search results context">
    <div>
      <span class="eyebrow">Search results</span>
      <p>Showing photographs authorized for this search result.</p>
    </div>
    <div class="gallery-scope-actions">
      <button class="secondary-action" type="button" onclick={onclearsearchresult}>Remove search</button>
      <button class="secondary-action" type="button" onclick={onbacktotimeline}>Back to Timeline</button>
    </div>
  </section>
{/if}

{#if !searchResultID && !placeResultID}
  <TimelineQueryBar
  {query}
  context={folderContext}
  {albumID}
  refineOpen={timelineRefineOpen}
  {taxonomyTagsEnabled}
  {preferencesEnabled}
  {libraryPreferencesEnabled}
  {taxonomyLibraries}
  disabled={!enabled}
  onapply={applyQuery}
  onreset={resetQuery}
  onremovecontext={removeFolderContext}
  onremovealbum={onclearalbum}
  onrefinechange={(open) => (timelineRefineOpen = open)}
  onrefineclose={closeTimelineRefine}
/>
{/if}

{#if batchSelectionVisible && enabled}
  <section class="batch-selection-toolbar" aria-labelledby="batch-selection-title">
    <div>
      <h2 id="batch-selection-title">Select photographs{batchSelectionScope}</h2>
      <p id="batch-selection-help" aria-live="polite">
        {selectedBatchCount} selected · {MAX_SOURCE_MUTATION_BATCH_ITEMS}-photo selection limit per operation
      </p>
    </div>
    <div class="batch-selection-actions">
      <button class="secondary-action" type="button" onclick={selectLoadedBatchItems} disabled={items.length === 0 || batchItemsRemaining === 0 || batchFlowState === 'starting'}>Select loaded (up to {MAX_SOURCE_MUTATION_BATCH_ITEMS})</button>
      <button class="secondary-action" type="button" onclick={clearBatchSelection} disabled={selectedBatchCount === 0 || batchFlowState === 'starting'}>Clear selection</button>
      {#if tagEditableLibraryIDs.length > 0}<button class="primary-action" type="button" onclick={(event) => openAnalysisReview(event.currentTarget)} disabled={selectedBatchCount === 0 || batchFlowState === 'starting'}>Review selected AI details</button>{/if}
      {#if sourceMutationBatchesEnabled}<button class="secondary-action" type="button" onclick={beginBatchConfirmation} disabled={selectedBatchCount === 0 || batchFlowState === 'starting'}>Move selected to Trash</button>{/if}
    </div>
    {#if batchFlowState === 'confirming'}
      <div class="batch-confirmation" aria-labelledby="batch-confirm-title">
        <strong id="batch-confirm-title">Move {selectedBatchCount} selected photographs{batchSelectionScope} to Trash?</strong>
        <p>This creates a durable request. Accepted items may still be processing after the batch is accepted.</p>
        <div class="batch-selection-actions">
          <button class="secondary-action" type="button" onclick={cancelBatchConfirmation}>Cancel</button>
          <button class="primary-action" type="button" onclick={() => void startBatch()}>Confirm move to Trash</button>
        </div>
      </div>
    {/if}
    {#if batchMessage}<p class="batch-status-message" role="status" aria-live="polite">{batchMessage}</p>{/if}
  </section>
{/if}

{#if batchStatus && batchID}
  <section class="batch-progress" aria-labelledby="batch-progress-title">
    <div class="batch-progress-heading">
      <div>
        <span class="eyebrow">Durable request</span>
        <h2 id="batch-progress-title">Trash batch progress</h2>
      </div>
      <span class="batch-progress-state">{batchStatus.state}</span>
    </div>
    <p class="batch-progress-summary" role="status" aria-live="polite">
      {batchStatus.total} selected · {batchStatus.queued} queued · {batchStatus.issued} accepted · {batchStatus.failed} failed · {batchStatus.cancelled} cancelled
    </p>
    {#if batchStatusMessage}<p class="batch-status-message" role="status" aria-live="polite">{batchStatusMessage}</p>{/if}
    <div class="batch-selection-actions">
      <button class="secondary-action" type="button" onclick={() => void reloadBatchStatus()} disabled={batchFlowState === 'starting' || batchFlowState === 'polling'}>Reload status</button>
      {#if canIssueBatchCommand(batchStatus, 'cancel')}
        <button class="secondary-action" type="button" onclick={() => void commandBatch('cancel')} disabled={batchFlowState === 'starting'}>Cancel unissued work</button>
      {/if}
      {#if canIssueBatchCommand(batchStatus, 'retry')}
        <button class="primary-action" type="button" onclick={() => void commandBatch('retry')} disabled={batchFlowState === 'starting'}>Retry failed work</button>
      {/if}
    </div>
    {#if batchInputItems.length}
      <ol class="batch-item-results" aria-label="Trash batch item results">
        {#each batchInputItems as item, index (item.asset_id)}
          {@const itemStatus = batchItemStatus(index + 1)}
          <li>
            <span class="batch-item-filename">{batchInputLabels[index] ?? 'Selected photograph'}</span>
            <span class="batch-item-state">{batchStateLabel(itemStatus?.state ?? 'missing')}</span>
            {#if itemStatus?.code}<span class="batch-item-code">{batchFailureLabel(itemStatus.code)}</span>{/if}
          </li>
        {/each}
      </ol>
    {/if}
  </section>
{/if}

{#if !enabled}
  <section class="gallery-state" aria-live="polite">
    <span>✣</span><strong>Catalogue unavailable</strong>
    <p>The authenticated gallery service is not configured on this installation.</p>
  </section>
{:else}
  {#if sourceIntakeActivityActive && sourceIntakeActivityState !== 'loading'}
    <SourceIntakeActivity
      state={sourceIntakeActivityState}
      hasPhotographs={items.length > 0}
      onrefresh={() => resetTimelineForQuery(true)}
      refreshDisabled={!enabled || loadState === 'loading' || batchFlowState === 'starting'}
      clearsSelection={selectedBatchCount > 0 || selectedAssetID !== null}
    />
  {/if}
  {#if newPhotoCount > 0 && items.length > 0}
    <section class="new-photos" role="status">
      <p>
        {newPhotoCount === 1 ? 'One uploaded photograph is ready.' : `${newPhotoCount} uploaded photographs are ready.`}
        {#if selectedBatchCount > 0}Showing them clears your selection.{/if}
      </p>
      <button class="secondary-action" type="button" disabled={loadState === 'loading' || batchFlowState === 'starting'} onclick={() => resetTimelineForQuery(true)}>
        {newPhotoCount === 1 ? 'Show it' : 'Show them'}
      </button>
    </section>
  {/if}
  {#if loadState === 'loading' && items.length === 0}
  <section class="gallery-state" aria-live="polite">
    <span>✣</span><strong>Preparing your timeline…</strong>
    <p>Loading verified catalogue entries and their available previews.</p>
  </section>
  {:else if loadState === 'error' && items.length === 0}
  <section class="gallery-state error" aria-live="assertive">
    <span>!</span><strong>
      {isSearchResultUnavailable()
        ? 'Search result unavailable'
        : isPlaceResultUnavailable()
        ? 'Map area unavailable'
        : timelineError?.code === 'invalid_gallery_query' ? 'Filters need resetting' : 'Timeline unavailable'}
    </strong><p>{message}</p>
    {#if isSearchResultUnavailable()}
      <button class="secondary-action" type="button" onclick={onbacktotimeline}>Back to Timeline</button>
    {:else if isPlaceResultUnavailable()}
      <button class="secondary-action" type="button" onclick={onbacktoplaces}>Return to Places</button>
    {:else if timelineError?.code === 'invalid_gallery_query'}
      <button class="secondary-action" type="button" onclick={resetQuery}>Reset filters</button>
    {:else}
      <button class="secondary-action" type="button" onclick={() => void loadTimeline(true)}>Try again</button>
    {/if}
  </section>
  {:else if loadState === 'ready' && items.length === 0}
  <section class="gallery-state" aria-live="polite">
    <span>✣</span><strong>{searchResultID || albumID || filterActive ? 'No photographs match this search' : 'No ready photographs yet'}</strong>
    <p>
      {searchResultID
        ? 'This search result contains no currently authorized photographs.'
        : albumID || filterActive
        ? 'Try changing the filename terms, capture range, or sort selection.'
        : sourceIntakeMessage(sourceIntakeActivityState === 'loading' ? 'unavailable' : sourceIntakeActivityState)}
    </p>
  </section>
  {:else}
  <div
    bind:this={timelineVirtualizerRoot}
    class:mosaic={layout === 'mosaic'}
    class:grid={layout === 'grid'}
    class="photo-grid live-gallery timeline-virtualizer"
    data-thumbnail-size={thumbnailSize}
    tabindex="-1"
    aria-label="Virtualized loaded photographs"
    style:height={`${timelineVirtualLayout.height}px`}
  >
    {#each timelineVirtualWindow.groups as group (group.key)}
      <section class="date-group timeline-virtual-group" aria-labelledby={`group-${group.key}`} style:top={`${group.y}px`} style:height={`${group.height}px`}>
        <div class="date-heading">
          <div><h2 id={`group-${group.key}`}>{group.label}</h2><span>{group.count} photographs</span></div>
        </div>
        {#each group.cards as card (timelineIdentityKey(card.identity))}
          {@const item = card.item}
          {@const cardRenditions = selectResponsiveCardRenditions(item, layout, thumbnailSize)}
          <article
            class="photo-card live-card timeline-virtual-card"
            use:registerTimelineCard={item}
            use:registerVisiblePreview={{ item, recipe: layout === 'grid' ? 'dense' : 'catalogue', ready: cardRenditions.derivatives.length > 0 }}
            style:left={`${card.x}px`}
            style:top={`${card.y - group.y}px`}
            style:width={`${card.width}px`}
            onfocusin={() => noteTimelineCardFocus(item)}
            onfocusout={clearTimelineFocusAfterLeave}
          >
            {#if batchSelectionVisible}
              <label class="batch-item-checkbox">
                <input
                  type="checkbox"
                  checked={isBatchItemSelected(item)}
                  disabled={!itemCanBeBatchSelected(item) || (!isBatchItemSelected(item) && selectedBatchCount >= MAX_SOURCE_MUTATION_BATCH_ITEMS) || batchFlowState === 'starting'}
                  aria-describedby="batch-selection-help"
                  aria-label={`Select ${item.filename}`}
                  onchange={(event) => toggleBatchItem(item, event.currentTarget.checked)}
                />
                <span aria-hidden="true">Select</span>
              </label>
            {/if}
            <button
              use:registerTimelineCardButton={item}
              type="button"
              aria-label={`Open ${item.filename}`}
              onclick={() => openReview(item)}
            >
              <span
                class="photo-surface live-surface"
                style:aspect-ratio={layout === 'grid' ? '1 / 1' : `${item.width} / ${item.height}`}
              >
                {#if cardRenditions.derivatives.length}
                  <DerivativeRendition
                    derivatives={cardRenditions.derivatives}
                    formats={cardRenditions.formats}
                    alt=""
                    loading="lazy"
                    decoding="async"
                    draggable={false}
                    objectFit={layout === 'grid' ? 'cover' : 'contain'}
                    objectPosition={cardObjectPosition(item, layout, cardRenditions.recipe)}
                    responsive={cardRenditions.responsive}
                    objectURLOverrides={timelineBytePrefetchObjectURLs}
                  />
                  <span class="format-chip">{formatLabel(cardRenditions.derivatives, cardRenditions.formats)}</span>
                {:else}
                  <span class="preview-pending">Preview queued</span>
                {/if}
              </span>
              {#if showDetails}
                <span class="photo-caption"><strong>{item.filename}</strong><span>{itemMeta(item)}</span></span>
              {/if}
            </button>
          </article>
        {/each}
      </section>
    {/each}
  </div>

  {#if nextCursor}
    <div class="gallery-more">
      <button class="secondary-action" type="button" disabled={loadState === 'loading'} onclick={() => continuationChanged ? resetTimelineForQuery() : void loadTimeline(false)}>
        {continuationChanged ? 'Reload photographs' : loadState === 'loading' ? 'Loading…' : 'Load more photographs'}
      </button>
      {#if message}<p class="form-message error">{message}</p>{/if}
      {#if isSearchResultUnavailable()}
        <button class="secondary-action" type="button" onclick={onbacktotimeline}>Back to Timeline</button>
      {:else if isPlaceResultUnavailable()}
        <button class="secondary-action" type="button" onclick={onbacktoplaces}>Return to Places</button>
      {:else if timelineError?.code === 'invalid_gallery_query' && !continuationChanged}
        <button class="secondary-action" type="button" onclick={resetQuery}>Reset filters</button>
      {/if}
    </div>
  {/if}
  {/if}
{/if}

{#if analysisReviewTargets}<BulkAnalysisReview targets={analysisReviewTargets} {csrfToken} ondismiss={() => void closeAnalysisReview()} onchanged={() => { analysisReviewChanged = true; }} />{/if}

{#if selected && selectedIndex >= 0}
  <ReviewWorkspace
    {items}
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
  .gallery-heading-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: flex-end;
    gap: 8px;
  }

  .timeline-heading-actions {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .timeline-sort-control {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    color: var(--ink-soft);
    font-size: 10px;
    font-weight: 750;
  }

  .timeline-sort-control select {
    min-width: 0;
    min-height: 34px;
    max-width: 205px;
    padding: 0 8px;
    border: 1px solid var(--line-strong);
    border-radius: 8px;
    color: var(--ink);
    background: var(--paper-raised);
    font-size: 11px;
  }

  .gallery-scope-context {
    display: flex;
    gap: 16px;
    align-items: center;
    justify-content: space-between;
    margin: 16px 0;
    padding: 14px 16px;
    border: 1px solid var(--line);
    border-radius: var(--radius-md);
    background: color-mix(in srgb, var(--purple-soft) 24%, var(--paper-raised));
  }

  .new-photos {
    display: flex;
    flex-wrap: wrap;
    gap: 8px 16px;
    align-items: center;
    justify-content: space-between;
    margin: 0 0 16px;
    padding: 10px 10px 10px 16px;
    border-radius: var(--radius-md);
    background: color-mix(in srgb, var(--purple-soft) 45%, var(--paper-raised));
  }

  .new-photos p {
    margin: 0;
    font-size: 13px;
  }

  .gallery-scope-context p {
    margin: 3px 0 0;
    color: var(--ink-soft);
    font-size: 12px;
  }

  .gallery-scope-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  .batch-selection-toolbar,
  .batch-progress {
    display: grid;
    gap: 12px;
    margin: 16px 0;
    padding: 16px;
    border: 1px solid var(--line);
    border-radius: var(--radius-md);
    background: color-mix(in srgb, var(--paper-raised) 92%, transparent);
  }

  .batch-selection-toolbar h2,
  .batch-progress h2 {
    margin: 0;
    font-family: Georgia, "Times New Roman", serif;
    font-size: 20px;
    font-weight: 500;
  }

  .batch-selection-toolbar p,
  .batch-progress-summary,
  .batch-status-message {
    margin: 4px 0 0;
    color: var(--ink-soft);
    font-size: 11px;
    line-height: 1.5;
  }

  .batch-selection-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    align-items: center;
  }

  .batch-confirmation {
    display: grid;
    gap: 8px;
    padding: 12px;
    border: 1px solid color-mix(in srgb, var(--purple) 28%, var(--line));
    border-radius: var(--radius-sm);
    background: color-mix(in srgb, var(--purple-soft) 32%, transparent);
  }

  .batch-confirmation p {
    margin: 0;
  }

  .batch-progress-heading {
    display: flex;
    justify-content: space-between;
    gap: 12px;
    align-items: start;
  }

  .batch-progress-state {
    color: var(--purple-deep);
    font-size: 10px;
    font-weight: 750;
    text-transform: uppercase;
  }

  .batch-item-results {
    display: grid;
    gap: 6px;
    max-height: 280px;
    margin: 0;
    padding: 0;
    overflow: auto;
    list-style: none;
  }

  .batch-item-results li {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(130px, auto);
    gap: 3px 12px;
    padding: 8px 0;
    border-top: 1px solid var(--line);
  }

  .batch-item-filename {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .batch-item-state {
    color: var(--purple-deep);
    font-size: 10px;
    font-weight: 700;
    text-align: right;
  }

  .batch-item-code {
    grid-column: 1 / -1;
    color: var(--ink-soft);
    font-size: 10px;
  }

  .batch-item-checkbox {
    display: inline-flex;
    gap: 6px;
    align-items: center;
    min-height: 32px;
    margin: 0 0 6px;
    color: var(--ink-soft);
    font-size: 10px;
    cursor: pointer;
  }

  .batch-item-checkbox input {
    width: 17px;
    height: 17px;
    accent-color: var(--purple);
  }

  .batch-item-checkbox input:focus-visible,
  .batch-selection-actions button:focus-visible,
  .gallery-scope-actions button:focus-visible {
    outline: 3px solid color-mix(in srgb, var(--purple) 38%, transparent);
    outline-offset: 2px;
  }

  @media (max-width: 640px) {
    .gallery-heading-actions,
    .timeline-heading-actions {
      align-items: stretch;
    }

    .timeline-heading-actions {
      flex-wrap: wrap;
    }

    .gallery-scope-context {
      align-items: start;
      flex-direction: column;
    }

    .batch-progress-heading {
      display: grid;
    }

    .batch-item-results li {
      grid-template-columns: 1fr;
    }

    .batch-item-state {
      text-align: left;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .batch-selection-toolbar *,
    .batch-progress * {
      scroll-behavior: auto !important;
      transition: none !important;
    }
  }
</style>
