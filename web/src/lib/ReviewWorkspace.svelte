<script lang="ts">
  import { onMount, tick, untrack } from 'svelte';
  import ActionIcon from './ActionIcon.svelte';
  import PhotoAnalysisDetails from './PhotoAnalysisDetails.svelte';

  import {
    derivativeURL,
    getDownloadManifest,
    getDeepZoomInfo,
    originalURL,
    prepareDeepZoom,
    reclaimDeepZoomCache,
    requestDerivatives,
    type DeepZoomInfo,
    type DerivativeDownloadChoice,
    type GalleryDerivative,
    type DownloadManifest,
    type TimelineItem
  } from './gallery';
  import {
    exitNativeFullscreen,
    isNativeFullscreenEntryConfirmed,
    isNativeFullscreenAvailable,
    toggleNativeFullscreen,
    type NativeFullscreenTarget
  } from './native-fullscreen';
  import DeepZoomViewer from './DeepZoomViewer.svelte';
  import DerivativeRendition from './DerivativeRendition.svelte';
  import ReviewFilmstrip from './ReviewFilmstrip.svelte';
  import { PreviewInteractions } from './preview-interactions';
  import {
    REVIEW_FILMSTRIP_SIDE_MEDIA_QUERY,
    type ReviewFilmstripPosition
  } from './review-filmstrip';
  import { ReviewBytePrefetchController } from './review-byte-prefetch';
  import { addFailedRenditionURL, formatsForRecipe, selectRecipeRenditions } from './derivative-renditions';
  import {
    emptyReviewFullscreenFailureState,
    recordReviewFullscreenFailure,
    selectReviewFullscreenFallback,
    type ReviewFullscreenFailureState
  } from './review-fullscreen-failures';
  import {
    isReviewShortcutEditableTarget,
    moveReviewIndex,
    reviewPositionLabel,
    type ReviewNavigation
  } from './review-navigation';
  import {
    idleReviewTouchState,
    isReviewTouchDeepZoomTarget,
    isReviewTouchInteractiveTarget,
    transitionReviewTouch,
    type ReviewTouchState
  } from './review-touch-navigation';
  import {
    clearReviewPregeneration,
    reviewPregenerationItems,
    selectAdjacentReviewPregenerates,
    updateReviewPregeneration,
    type ReviewPregenerateTarget
  } from './review-pregenerate';
  import {
    captureDateCorrectionErrorMessage,
    formatUTCOffset,
    getCaptureDateCorrection,
    isCaptureDateCorrectionConflict,
    parseUTCOffset,
    updateCaptureDateCorrection,
    type CaptureDateCorrection,
    type CaptureDateCorrectionStatus
  } from './capture-date-correction';
  import {
    getLocationAuthority,
    isLocationAuthorityConflict,
    locationAuthorityErrorMessage,
    updateLocationAuthority,
    type LocationAuthorityHistoryEntry,
    type LocationAuthorityStatus,
    type LocationReleasePolicy
  } from './location-authority';
  import {
    getTaxonomy,
    getUserTags,
    taxonomyTagErrorMessage,
    updateUserTags,
    type TaxonomyNode,
    type TaxonomyStatus,
    type UserTagStatus
  } from './taxonomy-tags';
  import {
    albumErrorMessage,
    captionCodePointLength,
    getAlbumCaptionStatus,
    getAssetAlbumMemberships,
    listAlbums,
    updateAlbum,
    type Album,
    type AssetAlbumMembership,
    type MemberCaptionHistory,
    type MemberCaptionStatus
  } from './albums';
  import {
    getPreferences,
    isPreferenceConflict,
    preferenceErrorMessage,
    updatePreferences,
    type PreferenceHistoryEntry,
    type PreferenceStatus
  } from './preferences';
  import {
    getLibraryPreferences,
    isLibraryPreferenceConflict,
    libraryPreferenceErrorMessage,
    updateLibraryPreferences,
    type LibraryPreferenceHistoryEntry,
    type LibraryPreferenceStatus
  } from './library-preferences';

  import {
    getSourceMutationStatus,
    isSourceMutationFailureCode,
    isSourceMutationConflict,
    sourceMutationErrorMessage,
    updateSourceMutation,
    type SourceMutationLifecycleState,
    type SourceMutationStatus
  } from './source-mutation';
  import { pollSourceMutationStatuses } from './source-mutation-polling';
  import type { UploadRequest } from './uploads';

  const derivativeDownloadPurposes = ['library_preview', 'review_size', 'screen_size'] as const;
  const reviewAlbumPageLimit = 200;
  const reviewAlbumMaximum = 1000;

  let {
    items,
    selectedIndex,
    previewState,
    previewMessage,
    itemMeta,
    csrfToken = '',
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
    reviewPregenerationEnabled = true,
    contextDescription = '',
    onimageerror,
    onselect,
    onclose,
    oncorrectionchange = () => {},
    onpreferencechange = () => {},
    onlibrarypreferencechange = () => {},
    onsourcemutationchange = () => {},
    onalbummembershipchange = () => {},
    dynamicMembershipContext = '',
    ondynamicmembershipchange = () => {},
    browserUploadEnabled = false,
    onuploadrequest = () => {}
  }: {
    items: TimelineItem[];
    selectedIndex: number;
    previewState: 'idle' | 'loading' | 'ready' | 'error';
    previewMessage: string;
    itemMeta: (item: TimelineItem) => string;
    csrfToken?: string;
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
    reviewPregenerationEnabled?: boolean;
    /** Optional caller-owned scope description; it does not change Review authority. */
    contextDescription?: string;
    onimageerror: (derivative: GalleryDerivative) => void;
    onselect: (index: number) => void;
    onclose: () => void;
    oncorrectionchange?: () => void;
    onpreferencechange?: () => void;
    onlibrarypreferencechange?: () => void;
    onsourcemutationchange?: () => void;
    onalbummembershipchange?: () => void;
    dynamicMembershipContext?: string;
    ondynamicmembershipchange?: (context: string) => void;
    browserUploadEnabled?: boolean;
    onuploadrequest?: (request: UploadRequest) => void;
  } = $props();

  let dialog = $state<HTMLDialogElement>();
  let closeButton = $state<HTMLButtonElement>();
  let failedAssetID = $state<string | null>(null);
  let failedURLs = $state<Set<string>>(new Set());
  let failedFormats = $state<Set<GalleryDerivative['format']>>(new Set());
  let originalRequestController = $state<AbortController | null>(null);
  let originalRequestGeneration = $state(0);
  let originalSelectionKey = $state<string | null>(null);
  let originalState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let originalOptions = $state<DownloadManifest | null>(null);
  let downloadPrepareController = $state<AbortController | null>(null);
  let downloadPrepareGeneration = $state(0);
  let downloadPurpose = $state<DerivativeDownloadChoice['purpose'] | null>(null);
  let downloadFormat = $state<DerivativeDownloadChoice['format'] | null>(null);
  let downloadMessage = $state('');
  let downloadPreparing = $state(false);
  let deepZoomController = $state<AbortController | null>(null);
  let deepZoomGeneration = $state(0);
  let deepZoomSelectionKey = $state<string | null>(null);
  let deepZoomState = $state<'idle' | 'preparing' | 'polling' | 'ready' | 'error'>('idle');
  let deepZoomInfo = $state<DeepZoomInfo | null>(null);
  let deepZoomMessage = $state('');
  let deepZoomTrigger = $state<HTMLButtonElement | null>(null);
  let deepZoomTriggerKind = $state<'toolbar' | 'stage'>('toolbar');
  let deepZoomToolbarTrigger = $state<HTMLButtonElement>();
  let deepZoomStageTrigger = $state<HTMLButtonElement>();
  let deepZoomErrorTrigger = $state<HTMLButtonElement>();
  let deepZoomCacheController = $state<AbortController | null>(null);
  let deepZoomCacheGeneration = $state(0);
  let deepZoomCacheSelectionKey = $state<string | null>(null);
  let deepZoomCacheState = $state<'idle' | 'confirming' | 'removing' | 'scheduled' | 'unchanged' | 'error'>('idle');
  let deepZoomCacheMessage = $state('');
  let ordinaryFullscreenStage = $state<HTMLDivElement>();
  let ordinaryFullscreenExitTrigger = $state<HTMLButtonElement>();
  let ordinaryFullscreenToolbarTrigger = $state<HTMLButtonElement>();
  let ordinaryFullscreenAvailable = $state(false);
  let ordinaryFullscreenRequestPending = $state(false);
  let ordinaryFullscreenActive = $state(false);
  let ordinaryFullscreenState = $state<'idle' | 'preparing' | 'ready' | 'error' | 'unavailable'>('idle');
  let ordinaryFullscreenMessage = $state('');
  let ordinaryFullscreenDerivative = $state<GalleryDerivative | null>(null);
  let ordinaryFullscreenController = $state<AbortController | null>(null);
  let ordinaryFullscreenGeneration = $state(0);
  let ordinaryFullscreenSelectionKey = $state<string | null>(null);
  let ordinaryFullscreenPendingSelectionKey = $state<string | null>(null);
  let ordinaryFullscreenFailures = $state<ReviewFullscreenFailureState>(emptyReviewFullscreenFailureState());
  let correctionController: AbortController | null = null;
  let correctionGeneration = 0;
  let correctionState = $state<'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict'>('idle');
  let correctionStatus = $state<CaptureDateCorrectionStatus | null>(null);
  let correctionMessage = $state('');
  let correctionLocal = $state('');
  let correctionOffset = $state('');
  let correctionFormError = $state('');
  let locationController: AbortController | null = null;
  let locationGeneration = 0;
  let locationState = $state<'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict'>('idle');
  let locationStatus = $state<LocationAuthorityStatus | null>(null);
  let locationMessage = $state('');
  let locationFormError = $state('');
  let locationLatitude = $state('');
  let locationLongitude = $state('');
  let locationReleasePolicy = $state<LocationReleasePolicy>('exact');
  let locationPanel = $state<HTMLElement>();
  let locationSaveButton = $state<HTMLButtonElement>();
  let locationSourceButton = $state<HTMLButtonElement>();
  let locationReloadButton = $state<HTMLButtonElement>();
  let tagController: AbortController | null = null;
  let tagGeneration = 0;
  let taxonomyStatus = $state<TaxonomyStatus | null>(null);
  let userTagStatus = $state<UserTagStatus | null>(null);
  let tagState = $state<'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict'>('idle');
  let tagMessage = $state('');
  let selectedTagIDs = $state<Set<string>>(new Set());
  let albumController: AbortController | null = null;
  let albumGeneration = 0;
  let albumState = $state<'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict'>('idle');
  let albumMessage = $state('');
  let albumCatalog = $state<Album[]>([]);
  let assetAlbums = $state<AssetAlbumMembership[]>([]);
  let captionController: AbortController | null = null;
  let captionGeneration = 0;
  let captionAlbumID = $state<string | null>(null);
  let captionState = $state<'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict'>('idle');
  let captionStatus = $state<MemberCaptionStatus | null>(null);
  let captionDraft = $state('');
  let captionMessage = $state('');
  let preferenceController: AbortController | null = null;
  let preferenceGeneration = 0;
  let preferenceState = $state<'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict'>('idle');
  let preferenceStatus = $state<PreferenceStatus | null>(null);
  let preferenceMessage = $state('');
  let libraryPreferenceController: AbortController | null = null;
  let libraryPreferenceGeneration = 0;
  let libraryPreferenceState = $state<'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict'>('idle');
  let libraryPreferenceStatus = $state<LibraryPreferenceStatus | null>(null);
  let libraryPreferenceMessage = $state('');
  let sourceMutationController: AbortController | null = null;
  let sourceMutationGeneration = 0;
  let sourceMutationState = $state<'idle' | 'loading' | 'ready' | 'saving' | 'error' | 'conflict'>('idle');
  let sourceMutationStatus = $state<SourceMutationStatus | null>(null);
  let sourceMutationMessage = $state('');
  let sourceMutationConfirmation = $state<SourceMutationLifecycleState | null>(null);
  let mounted = false;
  let pregenerateController = $state<AbortController | null>(null);
  let pregenerateRetryTimer: ReturnType<typeof setTimeout> | undefined;
  let pregenerateDesiredTargets: ReviewPregenerateTarget[] = [];
  let pregenerateDesiredSignature = '';
  let pregenerateAppliedSignature = '';
  let pregenerateRequestRunning = false;
  let pregenerateGeneration = 0;
  let pregenerateEnabled = $state(false);
  let pregenerateMessage = $state('');
  let bytePrefetchController = $state<ReviewBytePrefetchController | null>(null);
  let bytePrefetchEnabled = $state(true);
  let bytePrefetchObjectURLs = $state<ReadonlyMap<string, string>>(new Map());
  let bytePrefetchMessage = $state('');
  let filmstripPosition = $state<ReviewFilmstripPosition>('bottom');
  let sideFilmstripAvailable = $state(false);
  let reviewTouchState = $state<ReviewTouchState>(idleReviewTouchState());
  let reviewTouchSelectionKey = $state<string | null>(null);
  let reviewDisplayMode = $state<'fit' | 'full'>('fit');
  let originalPixelPoint = $state({ x: 0.5, y: 0.5 });
  let originalImageZoom = $state(1);
  let preserveOriginalView = false;
  let previewInteractions: PreviewInteractions | undefined;
  const deepZoomOwnsStage = $derived(
    deepZoomState === 'preparing' || deepZoomState === 'polling' || deepZoomState === 'ready'
  );
  const selected = $derived(items[selectedIndex]);
  let detailsOpen = $state(false);
  let detailsRequestedKey = $state<string | null>(null);
  const detailSelectionKey = $derived(selected ? `${selected.asset_id}\u0000${selected.revision_id}\u0000${selected.library_id}` : null);
  // Media readiness may replace an item without changing metadata authority.
  const detailItem = $derived.by(() => {
    void detailSelectionKey;
    return untrack(() => selected);
  });
  const detailsRequested = $derived(detailSelectionKey !== null && detailsRequestedKey === detailSelectionKey);

  $effect(() => {
    // Load details only after opening them. Keep the request latched for this
    // selection so hiding the panel cannot cancel a committed edit's refresh.
    if (detailsOpen) detailsRequestedKey = detailSelectionKey;
  });
  const selectedRenditions = $derived(
    selected ? selectRecipeRenditions(selected, ['lightbox', 'screen', 'catalogue', 'dense', 'micro']) : null
  );
  const total = $derived(items.length);
  const correctionEditable = $derived(
    captureDateCorrectionEnabled && !!selected && editableLibraryIDs.includes(selected.library_id)
  );
  const locationEditable = $derived(
    locationAuthorityEnabled && !!selected && editableLibraryIDs.includes(selected.library_id)
  );
  const preferenceVisible = $derived(preferencesEnabled && !!selected);
  const libraryPreferenceVisible = $derived(libraryPreferencesEnabled && !!selected);
  const sourceMutationVisible = $derived(sourceMutationEnabled && !!selected);
  const sourceMutationCanTrash = $derived(
    sourceMutationStatus?.editable === true &&
    sourceMutationStatus.lifecycle_state === 'active' &&
    sourceMutationStatus.allowed_operations.includes('trash') &&
    sourceMutationState === 'ready'
  );
  const sourceMutationCanRestore = $derived(
    sourceMutationStatus?.editable === true &&
    (sourceMutationStatus.lifecycle_state === 'trash_pending' || sourceMutationStatus.lifecycle_state === 'trashed' || sourceMutationStatus.lifecycle_state === 'restore_pending') &&
    sourceMutationStatus.allowed_operations.includes('restore') &&
    sourceMutationState === 'ready'
  );
  const activeCorrection = $derived(correctionStatus?.active ?? null);
  const tagEditable = $derived(
    taxonomyTagsEnabled && !!selected && tagEditableLibraryIDs.includes(selected.library_id)
  );
  const taxonomyLeaves = $derived(
    taxonomyStatus?.nodes.filter((node) => !taxonomyStatus?.nodes.some((child) => child.parent_id === node.id)) ?? []
  );
  const taxonomyRoots = $derived(taxonomyStatus?.nodes.filter((node) => node.parent_id == null) ?? []);
  const legacyTagEntries = $derived(
    (userTagStatus?.tags ?? []).filter((tag) => {
      const node = taxonomyStatus?.nodes.find((candidate) => candidate.id === tag.node_id);
      return !node || node.deprecated === true || !taxonomyLeaves.some((leaf) => leaf.id === tag.node_id);
    })
  );

  $effect(() => {
    const assetID = selected?.asset_id ?? null;
    if (assetID === failedAssetID) return;
    failedAssetID = assetID;
    failedURLs = new Set();
    failedFormats = new Set();
  });

  $effect(() => {
    const item = detailItem;
    const selectionKey = item ? `${item.asset_id}\u0000${item.revision_id}` : null;
    sourceMutationController?.abort();
    sourceMutationController = null;
    sourceMutationGeneration += 1;
    sourceMutationStatus = null;
    sourceMutationMessage = '';
    sourceMutationConfirmation = null;
    if (!item || !sourceMutationEnabled || !detailsRequested) {
      sourceMutationState = 'idle';
      return;
    }
    const controller = new AbortController();
    sourceMutationController = controller;
    const generation = sourceMutationGeneration;
    sourceMutationState = 'loading';
    void loadSourceMutationStatus(item, selectionKey, generation, controller);
    return () => controller.abort();
  });

  $effect(() => {
    const item = detailItem;
    const selectionKey = item ? `${item.asset_id}\u0000${item.revision_id}` : null;
    preferenceController?.abort();
    preferenceController = null;
    preferenceGeneration += 1;
    preferenceStatus = null;
    preferenceMessage = '';
    if (!item || !preferencesEnabled || !detailsRequested) {
      preferenceState = 'idle';
      return;
    }
    const controller = new AbortController();
    preferenceController = controller;
    const generation = preferenceGeneration;
    preferenceState = 'loading';
    void loadPreferenceStatus(item, selectionKey, generation, controller);
    return () => controller.abort();
  });

  $effect(() => {
    const item = detailItem;
    const selectionKey = item ? `${item.asset_id}\u0000${item.revision_id}` : null;
    libraryPreferenceController?.abort();
    libraryPreferenceController = null;
    libraryPreferenceGeneration += 1;
    libraryPreferenceStatus = null;
    libraryPreferenceMessage = '';
    if (!item || !libraryPreferencesEnabled || !detailsRequested) {
      libraryPreferenceState = 'idle';
      return;
    }
    const controller = new AbortController();
    libraryPreferenceController = controller;
    const generation = libraryPreferenceGeneration;
    libraryPreferenceState = 'loading';
    void loadLibraryPreferenceStatus(item, selectionKey, generation, controller);
    return () => controller.abort();
  });

  $effect(() => {
    const item = detailItem;
    albumController?.abort();
    albumController = null;
    albumGeneration += 1;
    albumCatalog = [];
    assetAlbums = [];
    albumMessage = '';
    if (!item || !albumsEnabled || !detailsRequested) {
      albumState = 'idle';
      return;
    }
    const controller = new AbortController();
    albumController = controller;
    const generation = albumGeneration;
    albumState = 'loading';
    void loadAlbumMemberships(item, generation, controller);
    return () => controller.abort();
  });

  $effect(() => {
    // Caption status is deliberately demand-loaded for one expanded album;
    // never turn the general membership list into an N+1 request fan-out.
    void detailSelectionKey;
    resetCaptionPanel();
  });

  $effect(() => {
    const item = detailItem;
    const selectionKey = item ? `${item.asset_id}\u0000${item.revision_id}` : null;
    tagController?.abort();
    tagController = null;
    tagGeneration += 1;
    taxonomyStatus = null;
    userTagStatus = null;
    selectedTagIDs = new Set();
    tagMessage = '';
    if (!item || !taxonomyTagsEnabled || !detailsRequested) {
      tagState = 'idle';
      return;
    }
    const controller = new AbortController();
    tagController = controller;
    const generation = tagGeneration;
    tagState = 'loading';
    void loadTags(item, selectionKey, generation, controller);
    return () => controller.abort();
  });

  $effect(() => {
    const item = detailItem;
    const selectionKey = item ? `${item.asset_id}\u0000${item.revision_id}` : null;
    correctionController?.abort();
    correctionController = null;
    correctionGeneration += 1;
    correctionStatus = null;
    correctionMessage = '';
    correctionFormError = '';
    correctionLocal = item?.captured_local?.slice(0, 19) ?? '';
    correctionOffset = item?.capture_offset_minutes === undefined ? '' : formatUTCOffset(item.capture_offset_minutes);
    if (!item || !correctionEditable || !detailsRequested) {
      correctionState = 'idle';
      return;
    }
    const controller = new AbortController();
    correctionController = controller;
    const generation = correctionGeneration;
    correctionState = 'loading';
    void loadCorrectionStatus(item, selectionKey, generation, controller);

    return () => controller.abort();
  });

  $effect(() => {
    const item = detailItem;
    const selectionKey = item ? `${item.asset_id}\u0000${item.revision_id}` : null;
    locationController?.abort();
    locationController = null;
    locationGeneration += 1;
    locationStatus = null;
    locationMessage = '';
    locationFormError = '';
    locationLatitude = '';
    locationLongitude = '';
    locationReleasePolicy = 'exact';
    if (!item || !locationEditable || !detailsRequested) {
      locationState = 'idle';
      return;
    }
    const controller = new AbortController();
    locationController = controller;
    const generation = locationGeneration;
    locationState = 'loading';
    void loadLocationStatus(item, selectionKey, generation, controller);
    return () => controller.abort();
  });

  $effect(() => {
    const selectionKey = selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null;
    if (selectionKey === originalSelectionKey) return;
    originalSelectionKey = selectionKey;
    originalRequestGeneration += 1;
    originalRequestController?.abort();
    originalRequestController = null;
    downloadPrepareGeneration += 1;
    downloadPrepareController?.abort();
    downloadPrepareController = null;
    originalState = 'idle';
    originalOptions = null;
    downloadPurpose = null;
    downloadFormat = null;
    downloadMessage = '';
    downloadPreparing = false;
  });

  $effect(() => {
    const selectionKey = selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null;
    if (selectionKey === deepZoomSelectionKey) return;
    deepZoomSelectionKey = selectionKey;
    resetDeepZoom();
  });

  $effect(() => {
    const selectionKey = selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null;
    if (selectionKey === deepZoomCacheSelectionKey) return;
    deepZoomCacheSelectionKey = selectionKey;
    resetDeepZoomCache();
  });

  $effect(() => {
    const selectionKey = selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null;
    if (selectionKey === ordinaryFullscreenSelectionKey) return;
    ordinaryFullscreenSelectionKey = selectionKey;
    if (ordinaryFullscreenActive || ordinaryFullscreenRequestPending) {
      void exitOrdinaryFullscreen();
    }
    resetOrdinaryFullscreen();
  });

  $effect(() => {
    const item = selected;
    if (!ordinaryFullscreenActive || !item || !ordinaryFullscreenFailures.failedFormats.size) return;
    const fallback = selectRecipeRenditions(item, ['screen']);
    const excludedFormats = new Set([...failedFormats, ...ordinaryFullscreenFailures.failedFormats]);
    const derivative = selectReviewFullscreenFallback(fallback.derivatives, excludedFormats);
    if (!derivative) return;
    ordinaryFullscreenDerivative = derivative;
    ordinaryFullscreenState = 'ready';
    ordinaryFullscreenMessage = 'Larger preview ready.';
  });

  $effect(() => {
    const controller = bytePrefetchController;
    if (!controller) return;
    controller.update(items, selectedIndex);
  });

  $effect(() => {
    const selectionKey = selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null;
    if (selectionKey === reviewTouchSelectionKey) return;
    reviewTouchSelectionKey = selectionKey;
    reviewTouchState = idleReviewTouchState();
  });

  $effect(() => {
    // This is a desired-state projection, not a one-shot hint. Navigation,
    // page replacement, format negotiation, and revision changes all replace
    // the exact three-item set. The API receives no media bytes.
    const targets = selected && pregenerateEnabled && csrfToken
      ? selectAdjacentReviewPregenerates(items, selectedIndex)
      : [];
    const signature = targets.map((target) => target.key).join('\u0001');
    pregenerateDesiredTargets = targets;
    if (signature === pregenerateDesiredSignature && pregenerateRequestRunning) return;
    if (pregenerateRequestRunning && signature !== pregenerateDesiredSignature) pregenerateController?.abort();
    pregenerateDesiredSignature = signature;
    void reconcileReviewPregeneration();
  });

  onMount(() => {
    mounted = true;
    const fullscreenStage = ordinaryFullscreenStage;
    if (fullscreenStage) {
      ordinaryFullscreenAvailable = isNativeFullscreenAvailable(fullscreenStage, document);
      if (!ordinaryFullscreenAvailable) {
        ordinaryFullscreenState = 'unavailable';
        ordinaryFullscreenMessage = 'Full screen is unavailable in this browser; continuing with the Review-size preview.';
      }
    }
    const onFullscreenChange = () => {
      const entered = Boolean(fullscreenStage && document.fullscreenElement === fullscreenStage);
      if (entered) {
        handleOrdinaryFullscreenEntered(fullscreenStage!);
        return;
      }
      if (ordinaryFullscreenActive || ordinaryFullscreenRequestPending) {
        finishOrdinaryFullscreenExit();
      }
    };
    const onFullscreenError = () => {
      if (!ordinaryFullscreenRequestPending) return;
      ordinaryFullscreenRequestPending = false;
      ordinaryFullscreenAvailable = false;
      ordinaryFullscreenState = 'unavailable';
      ordinaryFullscreenMessage = 'Full screen is unavailable in this browser; continuing with the Review-size preview.';
      focusOrdinaryFullscreenToolbar();
    };
    const onDocumentKeydown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || !ordinaryFullscreenActive) return;
      event.preventDefault();
      event.stopPropagation();
      void exitOrdinaryFullscreen();
    };
    if (fullscreenStage) previewInteractions = new PreviewInteractions(fullscreenStage, {
      enabled: () => !ordinaryFullscreenActive && !ordinaryFullscreenRequestPending && deepZoomState !== 'ready',
      identity: () => selected ? `${selected.asset_id}/${selected.revision_id}` : '',
      mode: () => reviewDisplayMode, setMode: (mode) => { reviewDisplayMode = mode; reviewTouchState = idleReviewTouchState(); },
      originalWidth: () => selected?.width ?? 1,
      takeGesture: () => { reviewTouchState = idleReviewTouchState(); },
      upgrade: (point, zoom) => { if (deepZoomState === 'idle') void showOriginalPixels(undefined, point, zoom); }
    });
    fullscreenStage?.addEventListener('click', handlePreviewClick);
    document.addEventListener('fullscreenchange', onFullscreenChange);
    document.addEventListener('fullscreenerror', onFullscreenError);
    document.addEventListener('keydown', onDocumentKeydown, true);
    const sideMediaQuery = window.matchMedia(REVIEW_FILMSTRIP_SIDE_MEDIA_QUERY);
    const onSideMediaQueryChange = () => {
      sideFilmstripAvailable = sideMediaQuery.matches;
      if (!sideMediaQuery.matches && filmstripPosition === 'side') filmstripPosition = 'bottom';
    };
    sideMediaQuery.addEventListener('change', onSideMediaQueryChange);
    onSideMediaQueryChange();
    const byteController = new ReviewBytePrefetchController({
      onchange: (objectURLs) => {
        bytePrefetchObjectURLs = objectURLs;
      },
      onpause: () => {
        bytePrefetchEnabled = false;
        bytePrefetchMessage = 'Nearby preview loading is paused for this Review session.';
      }
    });
    byteController.startNetworkMonitoring();
    bytePrefetchController = byteController;
    pregenerateEnabled = reviewPregenerationEnabled;
    if (dialog && !dialog.open) dialog.showModal();
    closeButton?.focus();
    void reconcileReviewPregeneration();

    return () => {
      mounted = false;
      previewInteractions?.destroy();
      previewInteractions = undefined;
      fullscreenStage?.removeEventListener('click', handlePreviewClick);
      document.removeEventListener('fullscreenchange', onFullscreenChange);
      document.removeEventListener('fullscreenerror', onFullscreenError);
      document.removeEventListener('keydown', onDocumentKeydown, true);
      resetOrdinaryFullscreen();
      void exitNativeFullscreen(fullscreenStage ?? null, document).catch(() => undefined);
      originalRequestGeneration += 1;
      originalRequestController?.abort();
      downloadPrepareGeneration += 1;
      downloadPrepareController?.abort();
      resetDeepZoom();
      resetDeepZoomCache();
      correctionController?.abort();
      locationController?.abort();
      tagController?.abort();
      albumController?.abort();
      captionController?.abort();
      preferenceController?.abort();
      libraryPreferenceController?.abort();
      sourceMutationController?.abort();
      byteController.close();
      sideMediaQuery.removeEventListener('change', onSideMediaQueryChange);
      bytePrefetchController = null;
      bytePrefetchObjectURLs = new Map();
      void clearPregeneration();
      if (dialog?.open) dialog.close();
    };
  });

  async function loadPreferenceStatus(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    try {
      const status = await getPreferences(item.asset_id, fetch, controller.signal);
      if (!isCurrentPreferenceRequest(item, selectionKey, generation, controller)) return;
      preferenceStatus = status;
      if (status.current_revision_id !== item.revision_id) {
        preferenceState = 'conflict';
        preferenceMessage = 'This photograph changed. Reload the review before editing preferences.';
        return;
      }
      preferenceState = 'ready';
      preferenceMessage = status.replayed ? 'The previous preference command was safely replayed.' : '';
    } catch (error) {
      if (!isCurrentPreferenceRequest(item, selectionKey, generation, controller)) return;
      preferenceState = 'error';
      preferenceMessage = preferenceErrorMessage(error);
    } finally {
      if (preferenceController === controller) preferenceController = null;
    }
  }

  function isCurrentPreferenceRequest(item: TimelineItem, selectionKey: string | null, generation: number, controller: AbortController) {
    return !controller.signal.aborted && generation === preferenceGeneration &&
      selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id &&
      (selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null) === selectionKey;
  }

  async function savePreferenceSnapshot(favorite: boolean, rating: 1 | 2 | 3 | 4 | 5 | null) {
    const item = selected;
    const status = preferenceStatus;
    if (!item || !status || preferenceState !== 'ready' || status.current_revision_id !== item.revision_id) return;
    preferenceState = 'saving';
    preferenceMessage = 'Saving private preference…';
    try {
      const updated = favorite === false && rating === null
        ? await updatePreferences(item.asset_id, {
          expected_revision_id: item.revision_id,
          expected_generation: status.generation,
          operation: 'clear'
        }, csrfToken, { fetcher: fetch })
        : await updatePreferences(item.asset_id, {
          expected_revision_id: item.revision_id,
          expected_generation: status.generation,
          operation: 'set',
          favorite,
          rating
        }, csrfToken, { fetcher: fetch });
      onpreferencechange();
      if (!isCurrentPreferenceSelection(item)) return;
      preferenceStatus = updated;
      if (updated.current_revision_id !== item.revision_id) {
        preferenceState = 'conflict';
        preferenceMessage = 'This photograph changed. Reload the review before editing preferences.';
        return;
      }
      preferenceState = 'ready';
      preferenceMessage = updated.replayed ? 'The previous preference command was safely replayed.' : 'Private preference saved.';
    } catch (error) {
      if (!isCurrentPreferenceSelection(item)) return;
      if (isPreferenceConflict(error)) {
        preferenceState = 'conflict';
        preferenceMessage = preferenceErrorMessage(error);
        await reloadPreferenceStatus(item);
      } else {
        preferenceState = 'error';
        preferenceMessage = preferenceErrorMessage(error);
      }
    }
  }

  async function restorePreference(entry: PreferenceHistoryEntry) {
    const item = selected;
    const status = preferenceStatus;
    if (!item || !status || preferenceState !== 'ready' || status.current_revision_id !== item.revision_id) return;
    preferenceState = 'saving';
    preferenceMessage = 'Restoring private preference…';
    try {
      const updated = await updatePreferences(item.asset_id, {
        expected_revision_id: item.revision_id,
        expected_generation: status.generation,
        operation: 'restore',
        restore_preference_revision_id: entry.preference_revision_id
      }, csrfToken, { fetcher: fetch });
      onpreferencechange();
      if (!isCurrentPreferenceSelection(item)) return;
      preferenceStatus = updated;
      preferenceState = updated.current_revision_id === item.revision_id ? 'ready' : 'conflict';
      preferenceMessage = preferenceState === 'ready' ? 'Historical preference restored as a new audited entry.' : 'This photograph changed. Reload the review before editing preferences.';
    } catch (error) {
      if (!isCurrentPreferenceSelection(item)) return;
      if (isPreferenceConflict(error)) {
        preferenceState = 'conflict';
        preferenceMessage = preferenceErrorMessage(error);
        await reloadPreferenceStatus(item);
      } else {
        preferenceState = 'error';
        preferenceMessage = preferenceErrorMessage(error);
      }
    }
  }

  async function reloadPreferenceStatus(item: TimelineItem) {
    preferenceController?.abort();
    const controller = new AbortController();
    preferenceController = controller;
    const generation = ++preferenceGeneration;
    preferenceState = 'loading';
    try {
      const status = await getPreferences(item.asset_id, fetch, controller.signal);
      if (!isCurrentPreferenceSelection(item) || controller.signal.aborted || generation !== preferenceGeneration) return;
      preferenceStatus = status;
      preferenceState = status.current_revision_id === item.revision_id ? 'ready' : 'conflict';
      preferenceMessage = preferenceState === 'ready' ? 'Authoritative preferences reloaded. Review the new generation before saving.' : 'This photograph changed. Reload the review before editing preferences.';
    } catch (error) {
      if (!isCurrentPreferenceSelection(item) || controller.signal.aborted) return;
      preferenceState = 'error';
      preferenceMessage = preferenceErrorMessage(error);
    } finally {
      if (preferenceController === controller) preferenceController = null;
    }
  }

  function isCurrentPreferenceSelection(item: TimelineItem) {
    return selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id;
  }

  function preferenceCreatedAt(value: string) {
    const date = new Date(value);
    return Number.isNaN(date.getTime()) ? 'Unknown time' : new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(date);
  }

  function preferenceRatingLabel(rating: 1 | 2 | 3 | 4 | 5 | null) {
    return rating === null ? 'No rating' : `${rating} of 5 stars`;
  }

  async function loadLibraryPreferenceStatus(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    try {
      const status = await getLibraryPreferences(item.asset_id, fetch, controller.signal);
      if (!isCurrentLibraryPreferenceRequest(item, selectionKey, generation, controller)) return;
      libraryPreferenceStatus = status;
      if (status.current_revision_id !== item.revision_id) {
        libraryPreferenceState = 'conflict';
        libraryPreferenceMessage = 'This photograph changed. Reload the review before editing the library selection.';
        return;
      }
      libraryPreferenceState = 'ready';
      libraryPreferenceMessage = status.replayed ? 'The previous library preference command was safely replayed.' : '';
    } catch (error) {
      if (!isCurrentLibraryPreferenceRequest(item, selectionKey, generation, controller)) return;
      libraryPreferenceState = 'error';
      libraryPreferenceMessage = libraryPreferenceErrorMessage(error);
    } finally {
      if (libraryPreferenceController === controller) libraryPreferenceController = null;
    }
  }

  function isCurrentLibraryPreferenceRequest(item: TimelineItem, selectionKey: string | null, generation: number, controller: AbortController) {
    return !controller.signal.aborted && generation === libraryPreferenceGeneration &&
      selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id &&
      (selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null) === selectionKey;
  }

  async function saveLibraryPreferenceSnapshot(favorite: boolean, rating: 1 | 2 | 3 | 4 | 5 | null) {
    const item = selected;
    const status = libraryPreferenceStatus;
    const generation = libraryPreferenceGeneration;
    if (!item || !status || libraryPreferenceState !== 'ready' || !status.editable || status.current_revision_id !== item.revision_id) return;
    libraryPreferenceState = 'saving';
    libraryPreferenceMessage = 'Saving library selection…';
    try {
      const updated = favorite === false && rating === null
        ? await updateLibraryPreferences(item.asset_id, {
          expected_revision_id: item.revision_id,
          expected_generation: status.generation,
          operation: 'clear'
        }, csrfToken, { fetcher: fetch })
        : await updateLibraryPreferences(item.asset_id, {
          expected_revision_id: item.revision_id,
          expected_generation: status.generation,
          operation: 'set',
          favorite,
          rating
        }, csrfToken, { fetcher: fetch });
      onlibrarypreferencechange();
      if (!isCurrentLibraryPreferenceMutation(item, generation)) return;
      libraryPreferenceStatus = updated;
      if (updated.current_revision_id !== item.revision_id) {
        libraryPreferenceState = 'conflict';
        libraryPreferenceMessage = 'This photograph changed. Reload the review before editing the library selection.';
        return;
      }
      libraryPreferenceState = 'ready';
      libraryPreferenceMessage = updated.replayed ? 'The previous library preference command was safely replayed.' : 'Library selection saved.';
    } catch (error) {
      if (!isCurrentLibraryPreferenceMutation(item, generation)) return;
      if (isLibraryPreferenceConflict(error)) {
        libraryPreferenceState = 'conflict';
        libraryPreferenceMessage = libraryPreferenceErrorMessage(error);
        await reloadLibraryPreferenceStatus(item);
      } else {
        libraryPreferenceState = 'error';
        libraryPreferenceMessage = libraryPreferenceErrorMessage(error);
      }
    }
  }

  async function restoreLibraryPreference(entry: LibraryPreferenceHistoryEntry) {
    const item = selected;
    const status = libraryPreferenceStatus;
    const generation = libraryPreferenceGeneration;
    if (!item || !status || libraryPreferenceState !== 'ready' || !status.editable || status.current_revision_id !== item.revision_id) return;
    libraryPreferenceState = 'saving';
    libraryPreferenceMessage = 'Restoring library selection…';
    try {
      const updated = await updateLibraryPreferences(item.asset_id, {
        expected_revision_id: item.revision_id,
        expected_generation: status.generation,
        operation: 'restore',
        restore_preference_revision_id: entry.preference_revision_id
      }, csrfToken, { fetcher: fetch });
      onlibrarypreferencechange();
      if (!isCurrentLibraryPreferenceMutation(item, generation)) return;
      libraryPreferenceStatus = updated;
      libraryPreferenceState = updated.current_revision_id === item.revision_id ? 'ready' : 'conflict';
      libraryPreferenceMessage = libraryPreferenceState === 'ready' ? 'Historical library selection restored as a new audited entry.' : 'This photograph changed. Reload the review before editing the library selection.';
    } catch (error) {
      if (!isCurrentLibraryPreferenceMutation(item, generation)) return;
      if (isLibraryPreferenceConflict(error)) {
        libraryPreferenceState = 'conflict';
        libraryPreferenceMessage = libraryPreferenceErrorMessage(error);
        await reloadLibraryPreferenceStatus(item);
      } else {
        libraryPreferenceState = 'error';
        libraryPreferenceMessage = libraryPreferenceErrorMessage(error);
      }
    }
  }

  async function reloadLibraryPreferenceStatus(item: TimelineItem) {
    libraryPreferenceController?.abort();
    const controller = new AbortController();
    libraryPreferenceController = controller;
    const generation = ++libraryPreferenceGeneration;
    libraryPreferenceState = 'loading';
    try {
      const status = await getLibraryPreferences(item.asset_id, fetch, controller.signal);
      if (!isCurrentLibraryPreferenceSelection(item) || controller.signal.aborted || generation !== libraryPreferenceGeneration) return;
      libraryPreferenceStatus = status;
      libraryPreferenceState = status.current_revision_id === item.revision_id ? 'ready' : 'conflict';
      libraryPreferenceMessage = libraryPreferenceState === 'ready' ? 'Authoritative library selection reloaded. Review the new generation before saving.' : 'This photograph changed. Reload the review before editing the library selection.';
    } catch (error) {
      if (!isCurrentLibraryPreferenceSelection(item) || controller.signal.aborted) return;
      libraryPreferenceState = 'error';
      libraryPreferenceMessage = libraryPreferenceErrorMessage(error);
    } finally {
      if (libraryPreferenceController === controller) libraryPreferenceController = null;
    }
  }

  function isCurrentLibraryPreferenceMutation(item: TimelineItem, generation: number) {
    return generation === libraryPreferenceGeneration && isCurrentLibraryPreferenceSelection(item);
  }

  function isCurrentLibraryPreferenceSelection(item: TimelineItem) {
    return selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id;
  }

  async function loadAlbumMemberships(item: TimelineItem, generation: number, controller: AbortController) {
    try {
      const [albumList, memberships] = await Promise.all([
        listAllAlbumsForReview(item.library_id, fetch, controller.signal),
        getAssetAlbumMemberships(item.asset_id, fetch, controller.signal)
      ]);
      if (!isCurrentAlbumRequest(item, generation, controller)) return;
      albumCatalog = albumList;
      assetAlbums = memberships;
      if (captionAlbumID && !memberships.some((membership) => membership.album_id === captionAlbumID)) resetCaptionPanel();
      albumState = 'ready';
    } catch (error) {
      if (!isCurrentAlbumRequest(item, generation, controller)) return;
      albumState = 'error';
      albumMessage = albumErrorMessage(error);
    } finally {
      if (albumController === controller) albumController = null;
    }
  }

  function isCurrentAlbumRequest(item: TimelineItem, generation: number, controller: AbortController) {
    return !controller.signal.aborted && generation === albumGeneration &&
      selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id;
  }

  function albumIsMember(albumID: string) {
    return assetAlbums.some((membership) => membership.album_id === albumID && membership.archived !== true);
  }

  // Archived albums retain their included membership incarnation for safe
  // caption history reads. Editing still uses albumIsMember plus the active
  // album/role checks below.
  function albumHasMember(albumID: string) {
    return assetAlbums.some((membership) => membership.album_id === albumID);
  }

  function albumCanWrite(item: TimelineItem | undefined) {
    return !!item && albumWriteLibraryIDs.includes(item.library_id);
  }

  async function changeAlbumMembership(album: Album | AssetAlbumMembership, operation: 'add' | 'remove') {
    const item = selected;
    if (!item || !albumsEnabled || !albumCanWrite(item) || albumState !== 'ready') return;
    const albumID = 'id' in album ? album.id : album.album_id;
    const generation = album.generation;
    if (!Number.isSafeInteger(generation) || generation < 1) return;
    albumState = 'saving';
    albumMessage = operation === 'add' ? 'Adding to album…' : 'Removing from album…';
    try {
      await updateAlbum(albumID, {
        operation,
        expected_generation: generation,
        asset_id: item.asset_id,
        revision_id: item.revision_id
      }, csrfToken, { fetcher: fetch });
      // The parent Albums view must refresh even when Review is navigating or
      // closing; only local state reconciliation is selection-scoped.
      resetCaptionPanel();
      onalbummembershipchange();
      ondynamicmembershipchange(dynamicMembershipContext);
      if (!isCurrentAlbumSelection(item)) return;
      albumMessage = operation === 'add' ? 'Added to album.' : 'Removed from album.';
      await reloadAlbumMemberships(item);
    } catch (error) {
      if (!isCurrentAlbumSelection(item)) return;
      if (error instanceof Error && 'status' in error && (error as { status?: number }).status === 409) {
        albumState = 'conflict';
        albumMessage = 'This album or photograph changed. Reloading current membership…';
        await reloadAlbumMemberships(item);
      } else {
        albumState = 'error';
        albumMessage = albumErrorMessage(error);
      }
    }
  }

  function resetCaptionPanel() {
    captionController?.abort();
    captionController = null;
    captionGeneration += 1;
    captionAlbumID = null;
    captionStatus = null;
    captionDraft = '';
    captionMessage = '';
    captionState = 'idle';
  }

  function captionAlbum(albumID: string): Album | null {
    return albumCatalog.find((album) => album.id === albumID) ?? null;
  }

  function captionCanWrite(album: Album | null, item: TimelineItem | undefined = selected) {
    return !!item && !!album && albumCaptionsEnabled && !album.archived &&
      albumIsMember(album.id) && albumWriteLibraryIDs.includes(item.library_id);
  }

  function toggleAlbumCaption(album: Album) {
    if (!albumCaptionsEnabled || !selected || !albumHasMember(album.id)) return;
    if (captionAlbumID === album.id) {
      resetCaptionPanel();
      return;
    }
    captionAlbumID = album.id;
    captionStatus = null;
    captionDraft = '';
    captionMessage = '';
    captionState = 'loading';
    void loadCaptionStatus(album.id, selected);
  }

  async function loadCaptionStatus(albumID: string, item: TimelineItem) {
    captionController?.abort();
    const controller = new AbortController();
    captionController = controller;
    const generation = ++captionGeneration;
    try {
      const status = await getAlbumCaptionStatus(albumID, item.asset_id, fetch, controller.signal);
      if (!isCurrentCaptionRequest(albumID, item, generation, controller)) return;
      captionStatus = status;
      captionDraft = status.caption ?? '';
      captionState = 'ready';
      captionMessage = '';
    } catch (error) {
      if (!isCurrentCaptionRequest(albumID, item, generation, controller)) return;
      captionState = 'error';
      captionMessage = albumErrorMessage(error);
    } finally {
      if (captionController === controller) captionController = null;
    }
  }

  function isCurrentCaptionRequest(albumID: string, item: TimelineItem, generation: number, controller: AbortController) {
    return !controller.signal.aborted && generation === captionGeneration && captionAlbumID === albumID &&
      selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id;
  }

  async function saveAlbumCaption(event: SubmitEvent) {
    event.preventDefault();
    const item = selected;
    const album = captionAlbumID ? captionAlbum(captionAlbumID) : null;
    const status = captionStatus;
    const caption = captionDraft.trim();
    if (!item || !album || !status || !captionCanWrite(album, item) || captionState !== 'ready' || !caption) return;
    if (captionCodePointLength(caption) > 1000) {
      captionMessage = 'Captions are limited to 1,000 characters.';
      return;
    }
    await changeAlbumCaption(album, item, {
      operation: 'set_caption',
      expected_generation: album.generation,
      expected_caption_generation: status.generation,
      asset_id: item.asset_id,
      revision_id: item.revision_id,
      caption
    });
  }

  async function clearAlbumCaption() {
    const item = selected;
    const album = captionAlbumID ? captionAlbum(captionAlbumID) : null;
    const status = captionStatus;
    if (!item || !album || !status || !captionCanWrite(album, item) || captionState !== 'ready' || !status.caption) return;
    await changeAlbumCaption(album, item, {
      operation: 'clear_caption',
      expected_generation: album.generation,
      expected_caption_generation: status.generation,
      asset_id: item.asset_id,
      revision_id: item.revision_id
    });
  }

  async function restoreAlbumCaption(entry: MemberCaptionHistory) {
    const item = selected;
    const album = captionAlbumID ? captionAlbum(captionAlbumID) : null;
    const status = captionStatus;
    if (!item || !album || !status || !captionCanWrite(album, item) || captionState !== 'ready') return;
    await changeAlbumCaption(album, item, {
      operation: 'restore_caption',
      expected_generation: album.generation,
      expected_caption_generation: status.generation,
      asset_id: item.asset_id,
      revision_id: item.revision_id,
      restore_caption_revision_id: entry.revision_id
    });
  }

  async function changeAlbumCaption(
    album: Album,
    item: TimelineItem,
    command: Parameters<typeof updateAlbum>[1]
  ) {
    const albumID = album.id;
    captionState = 'saving';
    captionMessage = 'Saving caption…';
    try {
      await updateAlbum(albumID, command, csrfToken, { fetcher: fetch });
      // Keep the Albums projection authoritative even if navigation or close
      // happens while this request is completing.
      onalbummembershipchange();
      if (!isCurrentAlbumSelection(item) || captionAlbumID !== albumID) return;
      captionMessage = 'Caption saved.';
      await reloadCaptionStatus(albumID, item);
    } catch (error) {
      if (!isCurrentAlbumSelection(item) || captionAlbumID !== albumID) return;
      if (error instanceof Error && 'status' in error && (error as { status?: number }).status === 409) {
        captionState = 'conflict';
        captionMessage = 'This album or photograph changed. Reloading the current caption…';
        await reloadCaptionStatus(albumID, item);
      } else {
        captionState = 'error';
        captionMessage = albumErrorMessage(error);
      }
    }
  }

  async function reloadCaptionStatus(albumID: string, item: TimelineItem) {
    captionController?.abort();
    const controller = new AbortController();
    captionController = controller;
    const generation = ++captionGeneration;
    captionState = 'loading';
    try {
      const status = await getAlbumCaptionStatus(albumID, item.asset_id, fetch, controller.signal);
      if (!isCurrentCaptionRequest(albumID, item, generation, controller)) return;
      captionStatus = status;
      captionDraft = status.caption ?? '';
      captionState = 'ready';
      captionMessage = 'Authoritative caption reloaded. Review it before saving again.';
    } catch (error) {
      if (!isCurrentCaptionRequest(albumID, item, generation, controller)) return;
      captionState = 'error';
      captionMessage = albumErrorMessage(error);
    } finally {
      if (captionController === controller) captionController = null;
    }
  }

  function albumCoverIsSelected(album: Album, item: TimelineItem | undefined) {
    return !!item && album.cover?.asset_id === item.asset_id && album.cover.revision_id === item.revision_id;
  }

  async function changeAlbumCover(album: Album, operation: 'set_cover' | 'clear_cover') {
    const item = selected;
    if (!item || !albumsEnabled || !albumCoversEnabled || album.archived || !albumCanWrite(item) || !albumIsMember(album.id) || albumState !== 'ready') return;
    const generation = album.generation;
    if (!Number.isSafeInteger(generation) || generation < 1) return;
    albumState = 'saving';
    albumMessage = operation === 'set_cover' ? 'Setting album cover…' : 'Clearing album cover…';
    try {
      const status = await updateAlbum(album.id, operation === 'set_cover'
        ? {
          operation,
          expected_generation: generation,
          asset_id: item.asset_id,
          revision_id: item.revision_id
        }
        : { operation: 'clear_cover', expected_generation: generation }, csrfToken, { fetcher: fetch });
      // Keep the parent projection fresh even if this Review instance has
      // already moved to another photo or been closed.
      onalbummembershipchange();
      if (!isCurrentAlbumSelection(item)) return;
      albumMessage = status.replayed
        ? 'The previous cover command was safely replayed.'
        : operation === 'set_cover' ? 'Album cover set.' : 'Album cover cleared.';
      await reloadAlbumMemberships(item);
    } catch (error) {
      if (!isCurrentAlbumSelection(item)) return;
      if (error instanceof Error && 'status' in error && (error as { status?: number }).status === 409) {
        albumState = 'conflict';
        albumMessage = 'This album or photograph changed. Reloading the current cover…';
        await reloadAlbumMemberships(item);
      } else {
        albumState = 'error';
        albumMessage = albumErrorMessage(error);
      }
    }
  }

  async function reloadAlbumMemberships(item: TimelineItem) {
    albumController?.abort();
    const controller = new AbortController();
    albumController = controller;
    const generation = ++albumGeneration;
    albumState = 'loading';
    try {
      const [albumList, memberships] = await Promise.all([
        listAllAlbumsForReview(item.library_id, fetch, controller.signal),
        getAssetAlbumMemberships(item.asset_id, fetch, controller.signal)
      ]);
      if (!isCurrentAlbumRequest(item, generation, controller)) return;
      albumCatalog = albumList;
      assetAlbums = memberships;
      albumState = 'ready';
      albumMessage = 'Authoritative album membership reloaded.';
    } catch (error) {
      if (!isCurrentAlbumRequest(item, generation, controller)) return;
      albumState = 'error';
      albumMessage = albumErrorMessage(error);
    } finally {
      if (albumController === controller) albumController = null;
    }
  }

  async function listAllAlbumsForReview(libraryID: string, fetcher: typeof fetch, signal: AbortSignal): Promise<Album[]> {
    const albums: Album[] = [];
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const seenCursors = new Set<string>();
    let cursor = '';
    while (albums.length < reviewAlbumMaximum) {
      const page = await listAlbums(libraryID, cursor, reviewAlbumPageLimit, fetcher, signal, albumCoversEnabled, albumCaptionsEnabled);
      albums.push(...page.albums);
      if (!page.next_cursor) return albums;
      if (seenCursors.has(page.next_cursor)) throw new Error('The album list cursor repeated.');
      seenCursors.add(page.next_cursor);
      cursor = page.next_cursor;
    }
    throw new Error('This library has too many albums to load safely in Review.');
  }

  function isCurrentAlbumSelection(item: TimelineItem) {
    return mounted && selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id;
  }

  async function loadTags(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    try {
      const [taxonomy, tags] = await Promise.all([
        getTaxonomy(item.library_id, fetch, controller.signal),
        getUserTags(item.asset_id, fetch, controller.signal)
      ]);
      if (!isCurrentTagRequest(item, selectionKey, generation, controller)) return;
      if (tags.revision_id !== item.revision_id) {
        tagState = 'conflict';
        tagMessage = 'This photograph changed. Reload the review before editing its tags.';
        return;
      }
      if (!sameTaxonomySnapshot(taxonomy, tags)) {
        tagState = 'conflict';
        tagMessage = 'The taxonomy changed while tags were loading. Reload the tags panel before editing.';
        return;
      }
      taxonomyStatus = taxonomy;
      userTagStatus = tags;
      selectedTagIDs = new Set(tags.tags.map((tag) => tag.node_id));
      tagState = 'ready';
    } catch (error) {
      if (!isCurrentTagRequest(item, selectionKey, generation, controller)) return;
      tagState = 'error';
      tagMessage = taxonomyTagErrorMessage(error);
    } finally {
      if (tagController === controller) tagController = null;
    }
  }

  function isCurrentTagRequest(item: TimelineItem, selectionKey: string | null, generation: number, controller: AbortController) {
    return !controller.signal.aborted && generation === tagGeneration && selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id && (selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null) === selectionKey;
  }

  function rootFor(node: TaxonomyNode) {
    if (!taxonomyStatus) return null;
    let current = node;

    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const seen = new Set<string>();
    while (current.parent_id != null && !seen.has(current.id)) {
      seen.add(current.id);
      const parent = taxonomyStatus.nodes.find((candidate) => candidate.id === current.parent_id);
      if (!parent) return null;
      current = parent;
    }
    return current;
  }

  function selectedTag(nodeID: string) { return selectedTagIDs.has(nodeID); }

  function rootForTag(tag: UserTagStatus['tags'][number]) {
    return tag.ancestors.find((ancestor) => ancestor.parent_id == null) ?? null;
  }

  function legacyTagsForRoot(rootID: string) {
    return legacyTagEntries.filter((tag) => rootForTag(tag)?.id === rootID);
  }

  function tagBelongsToRoot(nodeID: string, rootID: string) {
    const node = taxonomyStatus?.nodes.find((candidate) => candidate.id === nodeID);
    if (node) return rootFor(node)?.id === rootID;
    const legacy = userTagStatus?.tags.find((tag) => tag.node_id === nodeID);
    return legacy ? rootForTag(legacy)?.id === rootID : false;
  }

  function clearFacet(rootID: string) {
    if (!tagEditable || tagState === 'saving') return;
    selectedTagIDs = new Set([...selectedTagIDs].filter((nodeID) => !tagBelongsToRoot(nodeID, rootID)));
  }

  function toggleTag(node: TaxonomyNode) {
    if (!tagEditable || tagState === 'saving' || (node.deprecated && !selectedTag(node.id))) return;
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const next = new Set(selectedTagIDs);
    const root = rootFor(node);
    if (selectedTag(node.id)) {
      selectedTagIDs = new Set([...next].filter((id) => id !== node.id));
      return;
    } else {
      if (root?.cardinality === 'single') {
        const compatibleIDs = [...next].filter((selectedID) => !tagBelongsToRoot(selectedID, root.id));
        selectedTagIDs = new Set([...compatibleIDs, node.id]);
        return;
      }
      next.add(node.id);
    }
    selectedTagIDs = next;
  }

  function displayPath(node: TaxonomyNode) {
    if (!taxonomyStatus) return node.label;
    const parts: string[] = [];
    let current: TaxonomyNode | undefined = node;

    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Function-local working collection; publish the computed result rather than reactive intermediate mutations.
    const seen = new Set<string>();
    while (current && !seen.has(current.id)) {
      seen.add(current.id);
      parts.unshift(current.label);
      current = current.parent_id ? taxonomyStatus.nodes.find((candidate) => candidate.id === current?.parent_id) : undefined;
    }
    return parts.join(' / ');
  }

  function removeLegacyTag(nodeID: string) {
    if (!tagEditable || tagState === 'saving') return;
    selectedTagIDs = new Set([...selectedTagIDs].filter((id) => id !== nodeID));
  }

  async function saveTags(event: SubmitEvent) {
    event.preventDefault();
    const item = selected;
    const status = userTagStatus;
    if (!item || !status || !tagEditable || tagState !== 'ready' || status.revision_id !== item.revision_id) return;
    tagState = 'saving';
    tagMessage = 'Saving tags…';
    try {
      const updated = await updateUserTags(item.asset_id, {
        revision_id: item.revision_id,
        expected_generation: status.generation,
        expected_taxonomy_generation: status.taxonomy_generation,
        operation: 'set',
        node_ids: [...selectedTagIDs]
      }, csrfToken, fetch);
      // The committed mutation can change a dynamic result even after Review
      // navigates or closes. Parent re-evaluation is therefore not selection-
      // scoped; only the local panel reconciliation below is.
      ondynamicmembershipchange(dynamicMembershipContext);
      if (!isCurrentTagSelection(item)) return;
      if (updated.revision_id !== item.revision_id) {
        tagState = 'conflict';
        tagMessage = 'This photograph changed. Reload the review before editing its tags.';
        return;
      }
      userTagStatus = updated;
      selectedTagIDs = new Set(updated.tags.map((tag) => tag.node_id));
      tagState = 'ready';
      tagMessage = selectedTagIDs.size ? 'Tags saved.' : 'Tags cleared.';
      window.dispatchEvent(new CustomEvent('usertagschange', { detail: { assetID: item.asset_id } }));
    } catch (error) {
      if (!isCurrentTagSelection(item)) return;
      if (error instanceof Error && 'status' in error && (error as { status?: number }).status === 409) {
        tagState = 'conflict';
        tagMessage = 'This changed elsewhere. Reloading the authoritative tags…';
        await reloadTags(item);
      } else {
        tagState = 'error';
        tagMessage = taxonomyTagErrorMessage(error);
      }
    }
  }

  async function restoreTags(entry: UserTagStatus['history'][number]) {
    const item = selected;
    const status = userTagStatus;
    if (!item || !status || !tagEditable || tagState !== 'ready' || status.revision_id !== item.revision_id) return;
    if (!confirm('Restore this historical tag set as the current selection?')) return;
    tagState = 'saving';
    tagMessage = 'Restoring tags…';
    try {
      const updated = await updateUserTags(item.asset_id, {
        revision_id: item.revision_id,
        expected_generation: status.generation,
        expected_taxonomy_generation: status.taxonomy_generation,
        operation: 'restore',
        restore_revision_id: entry.revision_id
      }, csrfToken, fetch);
      ondynamicmembershipchange(dynamicMembershipContext);
      if (!isCurrentTagSelection(item)) return;
      userTagStatus = updated;
      selectedTagIDs = new Set(updated.tags.map((tag) => tag.node_id));
      tagState = 'ready';
      tagMessage = 'Historical tags restored as a new audited revision.';
      window.dispatchEvent(new CustomEvent('usertagschange', { detail: { assetID: item.asset_id } }));
    } catch (error) {
      if (!isCurrentTagSelection(item)) return;
      tagState = 'error';
      tagMessage = taxonomyTagErrorMessage(error);
    }
  }

  async function reloadTags(item: TimelineItem) {
    tagController?.abort();
    const controller = new AbortController();
    tagController = controller;
    const generation = ++tagGeneration;
    tagState = 'loading';
    try {
      const [taxonomy, tags] = await Promise.all([getTaxonomy(item.library_id, fetch, controller.signal), getUserTags(item.asset_id, fetch, controller.signal)]);
      if (!isCurrentTagSelection(item) || controller.signal.aborted || generation !== tagGeneration) return;
      if (!sameTaxonomySnapshot(taxonomy, tags)) {
        tagState = 'conflict';
        tagMessage = 'The taxonomy changed while tags were loading. Reload the tags panel before editing.';
        return;
      }
      taxonomyStatus = taxonomy;
      userTagStatus = tags;
      selectedTagIDs = new Set(tags.tags.map((tag) => tag.node_id));
      tagState = tags.revision_id === item.revision_id ? 'ready' : 'conflict';
      tagMessage = tagState === 'ready' ? 'Authoritative tags reloaded. Review them before saving again.' : 'This photograph changed. Reload the review before editing its tags.';
    } catch (error) {
      if (!isCurrentTagSelection(item) || controller.signal.aborted) return;
      tagState = 'error';
      tagMessage = taxonomyTagErrorMessage(error);
    } finally {
      if (tagController === controller) tagController = null;
    }
  }

  function sameTaxonomySnapshot(taxonomy: TaxonomyStatus, tags: UserTagStatus) {
    return taxonomy.version_id === tags.taxonomy_version_id && taxonomy.generation === tags.taxonomy_generation;
  }

  function isCurrentTagSelection(item: TimelineItem) { return selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id; }

  function photoName(item: TimelineItem) {
    return item.filename.trim() || 'Untitled photograph';
  }

  function thumbnailLabel(item: TimelineItem, index: number) {
    return `View ${reviewPositionLabel(index, total)}: ${photoName(item)}`;
  }

  function selectIndex(index: number) {
    if (!ordinaryFullscreenActive && !ordinaryFullscreenRequestPending && index !== selectedIndex && items[index]) {
      reviewTouchState = idleReviewTouchState();
      onselect(index);
    }
  }

  function setFilmstripPosition(position: ReviewFilmstripPosition) {
    if (position === 'side' && !sideFilmstripAvailable) return;
    filmstripPosition = position;
  }

  function setReviewDisplayMode(mode: 'fit' | 'full') {
    reviewDisplayMode = mode;
    previewInteractions?.reset();
    // A gesture that started in Fit must never finish as a navigation after
    // Full preview size takes ownership of the stage for native scrolling.
    reviewTouchState = idleReviewTouchState();
  }

  function previewPoint(event?: MouseEvent) {
    const stage = ordinaryFullscreenStage;
    const image = stage?.querySelector<HTMLImageElement>('.ordinary-preview-content img');
    if (!stage || !image?.naturalWidth) return { x: 0.5, y: 0.5 };
    const box = image.getBoundingClientRect();
    const stageBox = stage.getBoundingClientRect();
    const scale = Math.min(box.width / image.naturalWidth, box.height / image.naturalHeight);
    const width = image.naturalWidth * scale;
    const height = image.naturalHeight * scale;
    const x = event ? event.clientX : stageBox.x + stageBox.width / 2;
    const y = event ? event.clientY : stageBox.y + stageBox.height / 2;
    return { x: Math.max(0, Math.min(1, (x - box.x - (box.width - width) / 2) / width)),
      y: Math.max(0, Math.min(1, (y - box.y - (box.height - height) / 2) / height)) };
  }

  function zoomPreparedPreview() {
    void previewInteractions?.zoom(1.5);
  }

  function handlePreviewClick(event: MouseEvent) {
    if (!(event.target instanceof Element) || !event.target.closest('.ordinary-preview-content') ||
      ordinaryFullscreenActive || ordinaryFullscreenRequestPending || deepZoomOwnsStage) return;
    // Touch retains one-finger swipe navigation; the explicit zoom buttons
    // provide the same action without turning the end of a swipe into a click.
    if (event instanceof PointerEvent && event.pointerType && event.pointerType !== 'mouse') return;
    if (reviewDisplayMode === 'full') setReviewDisplayMode('fit');
    else previewInteractions?.zoomToPreview({ x: event.clientX, y: event.clientY });
  }

  function resetReviewDisplayMode() {
    setReviewDisplayMode('fit');
  }

  function navigate(navigation: ReviewNavigation) {
    if (ordinaryFullscreenActive || ordinaryFullscreenRequestPending) return;
    selectIndex(moveReviewIndex(selectedIndex, total, navigation));
  }

  function reviewTouchTransition(action: Parameters<typeof transitionReviewTouch>[1]) {
    const result = transitionReviewTouch(reviewTouchState, action);
    reviewTouchState = result.state;
    return result.navigation;
  }

  function handleReviewTouchStart(event: PointerEvent) {
    const selectedItem = selected;
    if (!selectedItem || reviewDisplayMode !== 'fit' || ordinaryFullscreenActive || ordinaryFullscreenRequestPending) return;
    const state = transitionReviewTouch(reviewTouchState, {
      kind: 'begin',
      pointerId: event.pointerId,
      pointerType: event.pointerType,
      isPrimary: event.isPrimary,
      assetID: selectedItem.asset_id,
      revisionID: selectedItem.revision_id,
      x: event.clientX,
      y: event.clientY,
      interactive: isReviewTouchInteractiveTarget(event.target),
      inDeepZoom: deepZoomState === 'ready' || isReviewTouchDeepZoomTarget(event.target)
    });
    reviewTouchState = state.state;
    if (reviewTouchState.kind === 'tracking') {
      const target = event.currentTarget as HTMLElement & { setPointerCapture?: (pointerId: number) => void };
      target.setPointerCapture?.(event.pointerId);
    }
  }

  function handleReviewTouchMove(event: PointerEvent) {
    if (reviewDisplayMode !== 'fit' || ordinaryFullscreenActive || ordinaryFullscreenRequestPending || reviewTouchState.kind !== 'tracking' || event.pointerId !== reviewTouchState.pointerId) return;
    if (Math.abs(event.clientX - reviewTouchState.startX) > Math.abs(event.clientY - reviewTouchState.startY)) {
      event.preventDefault();
    }
    reviewTouchTransition({ kind: 'move', pointerId: event.pointerId, x: event.clientX, y: event.clientY });
  }

  function releaseReviewTouchPointer(event: PointerEvent) {
    const target = event.currentTarget as HTMLElement & {
      hasPointerCapture?: (pointerId: number) => boolean;
      releasePointerCapture?: (pointerId: number) => void;
    };
    if (target.hasPointerCapture?.(event.pointerId)) target.releasePointerCapture?.(event.pointerId);
  }

  function handleReviewTouchEnd(event: PointerEvent) {
    const selectedItem = selected;
    if (!selectedItem || reviewDisplayMode !== 'fit' || ordinaryFullscreenActive || ordinaryFullscreenRequestPending) {
      reviewTouchTransition({ kind: 'cancel' });
      releaseReviewTouchPointer(event);
      return;
    }
    const navigation = reviewTouchTransition({
      kind: 'end',
      pointerId: event.pointerId,
      assetID: selectedItem.asset_id,
      revisionID: selectedItem.revision_id,
      x: event.clientX,
      y: event.clientY,
      inDeepZoom: deepZoomState === 'ready' || isReviewTouchDeepZoomTarget(event.target)
    });
    releaseReviewTouchPointer(event);
    if (navigation) navigate(navigation);
  }

  function handleReviewTouchCancel(event: PointerEvent) {
    reviewTouchTransition({ kind: 'cancel' });
    releaseReviewTouchPointer(event);
  }

  function enterOrdinaryFullscreen() {
    const item = selected;
    const stage = ordinaryFullscreenStage;
    if (!item || !stage || ordinaryFullscreenActive || ordinaryFullscreenRequestPending) return;
    resetReviewDisplayMode();
    if (deepZoomState !== 'idle') {
      ordinaryFullscreenState = 'unavailable';
      ordinaryFullscreenMessage = 'Full screen preview is unavailable while Original pixels are active.';
      return;
    }
    if (!ordinaryFullscreenAvailable) {
      ordinaryFullscreenState = 'unavailable';
      ordinaryFullscreenMessage = 'Full screen is unavailable in this browser; continuing with the Review-size preview.';
      focusOrdinaryFullscreenToolbar();
      return;
    }
    resetOrdinaryFullscreen();
    ordinaryFullscreenRequestPending = true;
    ordinaryFullscreenPendingSelectionKey = `${item.asset_id}\u0000${item.revision_id}`;
    const generation = ++ordinaryFullscreenGeneration;
    void toggleNativeFullscreen(stage as NativeFullscreenTarget, document).catch(() => {
      if (generation !== ordinaryFullscreenGeneration || !ordinaryFullscreenRequestPending) return;
      ordinaryFullscreenRequestPending = false;
      ordinaryFullscreenAvailable = false;
      ordinaryFullscreenState = 'unavailable';
      ordinaryFullscreenMessage = 'Full screen is unavailable in this browser; continuing with the Review-size preview.';
      focusOrdinaryFullscreenToolbar();
    });
  }

  async function exitOrdinaryFullscreen() {
    const stage = ordinaryFullscreenStage;
    if (!stage) return;
    try {
      await exitNativeFullscreen(stage as NativeFullscreenTarget, document);
    } catch {
      ordinaryFullscreenMessage = 'Full screen could not be closed. Use the browser full-screen control to exit.';
    }
  }

  function handleOrdinaryFullscreenEntered(stage: HTMLDivElement) {
    const item = selected;
    const selectionKey = item ? `${item.asset_id}\u0000${item.revision_id}` : null;
    if (
      !item ||
      selectionKey !== ordinaryFullscreenPendingSelectionKey ||
      deepZoomState !== 'idle' ||
      !isNativeFullscreenEntryConfirmed(
        stage as NativeFullscreenTarget,
        document,
        ordinaryFullscreenRequestPending,
        ordinaryFullscreenActive
      )
    ) {
      void exitNativeFullscreen(stage as NativeFullscreenTarget, document).catch(() => undefined);
      return;
    }
    ordinaryFullscreenRequestPending = false;
    ordinaryFullscreenPendingSelectionKey = null;
    ordinaryFullscreenActive = true;
    ordinaryFullscreenState = 'preparing';
    ordinaryFullscreenMessage = 'Preparing larger preview…';
    ordinaryFullscreenDerivative = null;
    ordinaryFullscreenFailures = emptyReviewFullscreenFailureState();
    void tick().then(() => {
      if (ordinaryFullscreenActive) ordinaryFullscreenExitTrigger?.focus({ preventScroll: true });
    });
    startOrdinaryFullscreenPreview(item);
  }

  function startOrdinaryFullscreenPreview(item: TimelineItem) {
    ordinaryFullscreenController?.abort();
    const controller = new AbortController();
    ordinaryFullscreenController = controller;
    const generation = ++ordinaryFullscreenGeneration;
    ordinaryFullscreenState = 'preparing';
    ordinaryFullscreenMessage = 'Preparing larger preview…';
    ordinaryFullscreenDerivative = null;
    ordinaryFullscreenFailures = emptyReviewFullscreenFailureState();
    void loadOrdinaryFullscreenPreview(item, generation, controller);
  }

  async function loadOrdinaryFullscreenPreview(
    item: TimelineItem,
    generation: number,
    controller: AbortController
  ) {
    const format = formatsForRecipe(item, 'screen')[0];
    if (!format) {
      if (isCurrentOrdinaryFullscreenRequest(item, generation, controller)) {
        ordinaryFullscreenState = 'error';
        ordinaryFullscreenMessage = 'A larger preview is unavailable; continuing with the Review-size preview.';
      }
      return;
    }
    try {
      for (let attempt = 0; attempt < 40; attempt += 1) {
        const result = await requestDerivatives(item.asset_id, 'screen', [format], csrfToken, fetch, { signal: controller.signal });
        if (!isCurrentOrdinaryFullscreenRequest(item, generation, controller)) return;
        if (
          result.asset_id !== item.asset_id ||
          result.revision_id !== item.revision_id ||
          result.recipe !== 'screen' ||
          result.items.length !== 1 ||
          result.items[0]?.format !== format
        ) {
          ordinaryFullscreenState = 'error';
          ordinaryFullscreenMessage = 'The larger preview is stale; continuing with the Review-size preview.';
          return;
        }
        const returned = result.items[0];
        if (returned.state === 'ready' && returned.derivative && returned.derivative.recipe === 'screen' && returned.derivative.format === format) {
          ordinaryFullscreenDerivative = returned.derivative;
          ordinaryFullscreenState = 'ready';
          ordinaryFullscreenMessage = 'Larger preview ready.';
          return;
        }
        if (returned.state === 'queued' || returned.state === 'processing') {
          ordinaryFullscreenState = 'preparing';
          ordinaryFullscreenMessage = 'Preparing larger preview…';
          await waitForOrdinaryFullscreenPoll(controller.signal);
          continue;
        }
        ordinaryFullscreenState = 'error';
        ordinaryFullscreenMessage = 'The larger preview could not be prepared; continuing with the Review-size preview.';
        return;
      }
      if (isCurrentOrdinaryFullscreenRequest(item, generation, controller)) {
        ordinaryFullscreenState = 'error';
        ordinaryFullscreenMessage = 'The larger preview is still processing; continuing with the Review-size preview.';
      }
    } catch {
      if (!isCurrentOrdinaryFullscreenRequest(item, generation, controller)) return;
      ordinaryFullscreenState = 'error';
      ordinaryFullscreenMessage = 'The larger preview could not be requested; continuing with the Review-size preview.';
    } finally {
      if (ordinaryFullscreenController === controller) ordinaryFullscreenController = null;
    }
  }

  function retryOrdinaryFullscreenPreview() {
    if (!ordinaryFullscreenActive || !selected) return;
    startOrdinaryFullscreenPreview(selected);
  }

  function isCurrentOrdinaryFullscreenRequest(
    item: TimelineItem,
    generation: number,
    controller: AbortController
  ): boolean {
    return (
      mounted &&
      ordinaryFullscreenActive &&
      !controller.signal.aborted &&
      generation === ordinaryFullscreenGeneration &&
      ordinaryFullscreenStage !== undefined &&
      document.fullscreenElement === ordinaryFullscreenStage &&
      selected?.asset_id === item.asset_id &&
      selected.revision_id === item.revision_id
    );
  }

  function finishOrdinaryFullscreenExit() {
    const wasActive = ordinaryFullscreenActive || ordinaryFullscreenRequestPending;
    ordinaryFullscreenRequestPending = false;
    ordinaryFullscreenActive = false;
    ordinaryFullscreenPendingSelectionKey = null;
    resetOrdinaryFullscreen();
    resetReviewDisplayMode();
    if (wasActive) focusOrdinaryFullscreenToolbar();
  }

  function resetOrdinaryFullscreen() {
    ordinaryFullscreenGeneration += 1;
    ordinaryFullscreenController?.abort();
    ordinaryFullscreenController = null;
    ordinaryFullscreenRequestPending = false;
    ordinaryFullscreenActive = false;
    ordinaryFullscreenPendingSelectionKey = null;
    ordinaryFullscreenState = 'idle';
    ordinaryFullscreenMessage = '';
    ordinaryFullscreenDerivative = null;
    ordinaryFullscreenFailures = emptyReviewFullscreenFailureState();
  }

  function focusOrdinaryFullscreenToolbar() {
    void tick().then(() => ordinaryFullscreenToolbarTrigger?.focus({ preventScroll: true }));
  }

  function waitForOrdinaryFullscreenPoll(signal: AbortSignal): Promise<void> {
    return new Promise((resolve) => {
      if (signal.aborted) {
        resolve();
        return;
      }
      const timer = window.setTimeout(finish, 750);
      const abort = () => finish();
      signal.addEventListener('abort', abort, { once: true });
      function finish() {
        window.clearTimeout(timer);
        signal.removeEventListener('abort', abort);
        resolve();
      }
    });
  }

  function handleKeydown(event: KeyboardEvent) {
    const openPopover = event.currentTarget instanceof Element ? event.currentTarget.querySelector<HTMLElement>(':popover-open') : null;
    if (openPopover && !ordinaryFullscreenActive) {
      if (event.key === 'Escape') {
        event.preventDefault();
        event.stopPropagation();
        openPopover.hidePopover();
      }
      return;
    }
    if (event.key === 'Escape') {
      if (ordinaryFullscreenActive) {
        event.preventDefault();
        event.stopPropagation();
        void exitOrdinaryFullscreen();
        return;
      }
      event.preventDefault();
      closeReview();
      return;
    }

    if (ordinaryFullscreenActive || ordinaryFullscreenRequestPending) return;

    if (
      deepZoomState === 'ready' &&
      event.target instanceof Element &&
      event.target.closest('.deep-zoom-stage')
    ) {
      // OpenSeadragon owns keyboard panning/zooming while its viewer itself
      // has focus. Escape remains the dialog-level close action above.
      return;
    }

    if (isReviewShortcutEditableTarget(event.target)) return;
    if (['+', '=', '-', '0'].includes(event.key)) {
      event.preventDefault();
      if (event.key === '0') setReviewDisplayMode('fit');
      else void previewInteractions?.zoom(event.key === '-' ? 1 / 1.5 : 1.5);
      return;
    }
    if (reviewDisplayMode === 'full' && event.key.startsWith('Arrow')) {
      event.preventDefault();
      ordinaryFullscreenStage?.scrollBy({ left: event.key === 'ArrowLeft' ? -80 : event.key === 'ArrowRight' ? 80 : 0,
        top: event.key === 'ArrowUp' ? -80 : event.key === 'ArrowDown' ? 80 : 0 });
      return;
    }

    const navigationByKey: Record<string, ReviewNavigation | undefined> = {
      ArrowLeft: 'previous',
      ArrowRight: 'next',
      Home: 'first',
      End: 'last'
    };
    const navigation = navigationByKey[event.key];
    if (!navigation) return;

    event.preventDefault();
    navigate(navigation);
  }

  function handleCancel(event: Event) {
    event.preventDefault();
    closeReview();
  }

  function closeReview() {
    resetReviewDisplayMode();
    void exitOrdinaryFullscreen();
    resetOrdinaryFullscreen();
    pregenerateEnabled = false;
    // Unmount owns server cleanup; sending it here as well races generations.
    bytePrefetchController?.close();
    bytePrefetchController = null;
    bytePrefetchObjectURLs = new Map();
    onclose();
  }

  function toggleBytePrefetch() {
    bytePrefetchEnabled = !bytePrefetchEnabled;
    bytePrefetchMessage = '';
    bytePrefetchController?.setEnabled(bytePrefetchEnabled);
  }

  function handleImageError(error: { derivative: GalleryDerivative; url: string }) {
    // Each selected item can expose at most one URL for each negotiated format.
    // Remembering them makes a broken derivative advance once, never spin forever.
    const fullscreenScreenFailure = error.derivative.recipe === 'screen' && ordinaryFullscreenActive;
    if (fullscreenScreenFailure) {
      const nextFullscreenFailure = recordReviewFullscreenFailure(
        ordinaryFullscreenFailures,
        error.derivative.format,
        error.url
      );
      if (!nextFullscreenFailure) return;
      ordinaryFullscreenFailures = nextFullscreenFailure;
      ordinaryFullscreenDerivative = null;
      ordinaryFullscreenState = 'error';
      ordinaryFullscreenMessage = 'The larger preview could not be displayed; continuing with the Review-size preview.';
      onimageerror(error.derivative);
      return;
    }
    const nextFailedURLs = addFailedRenditionURL(failedURLs, error.url);
    if (!nextFailedURLs) return;
    failedURLs = nextFailedURLs;
    failedFormats = new Set([...failedFormats, error.derivative.format]);
    onimageerror(error.derivative);
  }

  async function loadLocationStatus(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    try {
      const status = await getLocationAuthority(item.asset_id, fetch, controller.signal);
      if (!isCurrentLocationRequest(item, selectionKey, generation, controller)) return;
      locationStatus = status;
      if (status.revision_id !== item.revision_id) {
        locationState = 'conflict';
        locationMessage = 'This photograph changed. Reload the review before editing its location.';
        return;
      }
      locationState = 'ready';
      applyLocationDraft(status);
      locationMessage = status.replayed ? 'The previous location command was safely replayed.' : '';
    } catch (error) {
      if (!isCurrentLocationRequest(item, selectionKey, generation, controller)) return;
      locationState = 'error';
      locationMessage = locationAuthorityErrorMessage(error);
    } finally {
      if (locationController === controller) locationController = null;
    }
  }

  function isCurrentLocationRequest(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    return !controller.signal.aborted && generation === locationGeneration &&
      selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id &&
      (selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null) === selectionKey;
  }

  function applyLocationDraft(status: LocationAuthorityStatus) {
    const point = status.manual ?? status.source ?? status.effective;
    locationLatitude = point ? String(point.latitude) : '';
    locationLongitude = point ? String(point.longitude) : '';
    locationReleasePolicy = status.release_policy;
  }

  function formatLocationPoint(point: { latitude: number; longitude: number } | null | undefined) {
    return point ? `${point.latitude.toFixed(6)}, ${point.longitude.toFixed(6)}` : 'None';
  }

  function locationPolicyLabel(policy: LocationReleasePolicy) {
    if (policy === 'hidden') return 'Remove from map';
    if (policy === 'coarse') return 'Coarse location';
    return 'Exact location';
  }

  function locationOperationLabel(operation: LocationAuthorityHistoryEntry['operation']) {
    if (operation === 'restore') return 'Restored authority';
    if (operation === 'source') return 'Returned to source';
    return 'Manual location set';
  }

  function locationCreatedAt(value: string) {
    const date = new Date(value);
    return Number.isNaN(date.getTime())
      ? 'Unknown time'
      : new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(date);
  }

  function parseLocationCoordinate(value: string | number, minimum: number, maximum: number): number | null {
    const trimmed = String(value).trim();
    if (!trimmed || !/^-?(?:\d+\.?\d*|\.\d+)$/.test(trimmed)) return null;
    const parsed = Number(trimmed);
    return Number.isFinite(parsed) && parsed >= minimum && parsed <= maximum ? parsed : null;
  }

  async function saveLocation(event: SubmitEvent) {
    event.preventDefault();
    const item = selected;
    const status = locationStatus;
    if (!item || !status || locationState !== 'ready' || status.revision_id !== item.revision_id) return;
    const latitude = parseLocationCoordinate(locationLatitude, -90, 90);
    const longitude = parseLocationCoordinate(locationLongitude, -180, 180);
    locationFormError = '';
    if (latitude === null || longitude === null) {
      locationFormError = 'Enter a valid latitude from −90 to 90 and longitude from −180 to 180.';
      return;
    }
    locationState = 'saving';
    locationMessage = 'Saving location authority…';
    try {
      const updated = await updateLocationAuthority(item.asset_id, {
        expected_revision_id: item.revision_id,
        expected_generation: status.generation,
        operation: 'set',
        latitude,
        longitude,
        release_policy: locationReleasePolicy
      }, csrfToken, { fetcher: fetch });
      ondynamicmembershipchange(dynamicMembershipContext);
      oncorrectionchange();
      if (!isCurrentLocationSelection(item)) return;
      locationStatus = updated;
      locationState = updated.revision_id === item.revision_id ? 'ready' : 'conflict';
      locationMessage = locationState === 'ready'
        ? (updated.replayed ? 'The previous location command was safely replayed.' : 'Location authority saved.')
        : 'This photograph changed. Reload the review before editing its location.';
      if (locationState === 'ready') {
        applyLocationDraft(updated);
        await focusLocationTarget('save');
      }
    } catch (error) {
      if (!isCurrentLocationSelection(item)) return;
      if (isLocationAuthorityConflict(error)) {
        locationState = 'conflict';
        locationMessage = 'This photograph changed. Reloading its authoritative location…';
        await reloadLocationStatus(item, 'save');
      } else {
        locationState = 'error';
        locationMessage = locationAuthorityErrorMessage(error);
        await focusLocationTarget('reload');
      }
    }
  }

  async function useSourceLocation() {
    const item = selected;
    const status = locationStatus;
    if (!item || !status || locationState !== 'ready' || status.revision_id !== item.revision_id) return;
    locationState = 'saving';
    locationMessage = 'Returning to source location…';
    try {
      const updated = await updateLocationAuthority(item.asset_id, {
        expected_revision_id: item.revision_id,
        expected_generation: status.generation,
        operation: 'source',
        release_policy: locationReleasePolicy
      }, csrfToken, { fetcher: fetch });
      ondynamicmembershipchange(dynamicMembershipContext);
      oncorrectionchange();
      if (!isCurrentLocationSelection(item)) return;
      locationStatus = updated;
      locationState = updated.revision_id === item.revision_id ? 'ready' : 'conflict';
      locationMessage = locationState === 'ready'
        ? (updated.replayed ? 'The previous location command was safely replayed.' : 'Source location restored.')
        : 'This photograph changed. Reload the review before editing its location.';
      if (locationState === 'ready') {
        applyLocationDraft(updated);
        await focusLocationTarget('source');
      }
    } catch (error) {
      if (!isCurrentLocationSelection(item)) return;
      if (isLocationAuthorityConflict(error)) {
        locationState = 'conflict';
        locationMessage = 'This photograph changed. Reloading its authoritative location…';
        await reloadLocationStatus(item, 'source');
      } else {
        locationState = 'error';
        locationMessage = locationAuthorityErrorMessage(error);
        await focusLocationTarget('reload');
      }
    }
  }

  async function restoreLocation(entry: LocationAuthorityHistoryEntry) {
    const item = selected;
    const status = locationStatus;
    if (!item || !status || locationState !== 'ready' || status.revision_id !== item.revision_id) return;
    locationState = 'saving';
    locationMessage = 'Restoring location authority…';
    try {
      const updated = await updateLocationAuthority(item.asset_id, {
        expected_revision_id: item.revision_id,
        expected_generation: status.generation,
        operation: 'restore',
        restore_authority_revision_id: entry.authority_revision_id
      }, csrfToken, { fetcher: fetch });
      ondynamicmembershipchange(dynamicMembershipContext);
      oncorrectionchange();
      if (!isCurrentLocationSelection(item)) return;
      locationStatus = updated;
      locationState = updated.revision_id === item.revision_id ? 'ready' : 'conflict';
      locationMessage = locationState === 'ready'
        ? 'Historical location authority restored as a new audited entry.'
        : 'This photograph changed. Reload the review before editing its location.';
      if (locationState === 'ready') {
        applyLocationDraft(updated);
        await focusLocationTarget({ restoreID: entry.authority_revision_id });
      }
    } catch (error) {
      if (!isCurrentLocationSelection(item)) return;
      if (isLocationAuthorityConflict(error)) {
        locationState = 'conflict';
        locationMessage = 'This photograph changed. Reloading its authoritative location…';
        await reloadLocationStatus(item, { restoreID: entry.authority_revision_id });
      } else {
        locationState = 'error';
        locationMessage = locationAuthorityErrorMessage(error);
        await focusLocationTarget('reload');
      }
    }
  }

  type LocationFocusTarget = 'save' | 'source' | 'reload' | { restoreID: string };

  async function reloadLocationStatus(item: TimelineItem, focusTarget: LocationFocusTarget = 'save') {
    locationController?.abort();
    const controller = new AbortController();
    locationController = controller;
    const generation = ++locationGeneration;
    locationState = 'loading';
    try {
      const status = await getLocationAuthority(item.asset_id, fetch, controller.signal);
      if (!isCurrentLocationSelection(item) || controller.signal.aborted || generation !== locationGeneration) return;
      locationStatus = status;
      locationState = status.revision_id === item.revision_id ? 'ready' : 'conflict';
      locationMessage = locationState === 'ready'
        ? 'Authoritative location reloaded. Review the new generation before saving.'
        : 'This photograph changed. Reload the review before editing its location.';
      if (locationState === 'ready') applyLocationDraft(status);
      await focusLocationTarget(focusTarget);
    } catch (error) {
      if (!isCurrentLocationSelection(item) || controller.signal.aborted) return;
      locationState = 'error';
      locationMessage = locationAuthorityErrorMessage(error);
      await focusLocationTarget('reload');
    } finally {
      if (locationController === controller) locationController = null;
    }
  }

  function isCurrentLocationSelection(item: TimelineItem) {
    return selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id;
  }

  async function focusLocationTarget(target: LocationFocusTarget) {
    await tick();
    if (target === 'save' && locationSaveButton?.isConnected && !locationSaveButton.disabled) {
      locationSaveButton.focus({ preventScroll: true });
      return;
    }
    if (target === 'source' && locationSourceButton?.isConnected && !locationSourceButton.disabled) {
      locationSourceButton.focus({ preventScroll: true });
      return;
    }
    if (target === 'reload' && locationReloadButton?.isConnected && !locationReloadButton.disabled) {
      locationReloadButton.focus({ preventScroll: true });
      return;
    }
    if (typeof target === 'object') {
      const restoreButton = locationPanel?.querySelector<HTMLButtonElement>(`button[data-location-restore="${target.restoreID}"]`);
      if (restoreButton?.isConnected && !restoreButton.disabled) {
        restoreButton.focus({ preventScroll: true });
        return;
      }
    }
    if (locationSaveButton?.isConnected && !locationSaveButton.disabled) {
      locationSaveButton.focus({ preventScroll: true });
    } else {
      closeButton?.focus({ preventScroll: true });
    }
  }

  async function loadCorrectionStatus(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    try {
      const status = await getCaptureDateCorrection(item.asset_id, fetch, controller.signal);
      if (!isCurrentCorrectionRequest(item, selectionKey, generation, controller)) return;
      correctionStatus = status;
      if (status.revision_id !== item.revision_id) {
        correctionState = 'conflict';
        correctionMessage = 'This photograph changed. Reload the review before editing its correction.';
        return;
      }
      correctionState = 'ready';
      applyCorrectionDraft(status.active);
    } catch (error) {
      if (!isCurrentCorrectionRequest(item, selectionKey, generation, controller)) return;
      correctionState = 'error';
      correctionMessage = captureDateCorrectionErrorMessage(error);
    } finally {
      if (correctionController === controller) correctionController = null;
    }
  }

  function isCurrentCorrectionRequest(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    return !controller.signal.aborted &&
      generation === correctionGeneration &&
      selected?.asset_id === item.asset_id &&
      selected?.revision_id === item.revision_id &&
      (selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null) === selectionKey;
  }

  function applyCorrectionDraft(correction: CaptureDateCorrection | null | undefined) {
    if (!correction || !correction.captured_local || correction.offset_minutes === undefined) return;
    correctionLocal = correction.captured_local.slice(0, 19);
    correctionOffset = formatUTCOffset(correction.offset_minutes);
  }

  function normalizeCorrectionLocal(value: string): string | null {
    const trimmed = value.trim();
    const normalized = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(trimmed) ? `${trimmed}:00` : trimmed;
    return /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}$/.test(normalized) ? normalized : null;
  }

  async function saveCorrection(event: SubmitEvent) {
    event.preventDefault();
    const item = selected;
    const status = correctionStatus;
    if (!item || !status || correctionState !== 'ready' || status.revision_id !== item.revision_id) return;
    const local = normalizeCorrectionLocal(correctionLocal);
    const offset = parseUTCOffset(correctionOffset);
    correctionFormError = '';
    if (!local || offset === null) {
      correctionFormError = 'Enter a real local date and time, plus an explicit UTC offset such as +02:00.';
      return;
    }
    correctionState = 'saving';
    correctionMessage = 'Saving correction…';
    try {
      const updated = await updateCaptureDateCorrection(
        item.asset_id,
        { revision_id: item.revision_id, expected_generation: status.generation, operation: 'set', captured_local: local, offset_minutes: offset },
        csrfToken,
        fetch
      );
      ondynamicmembershipchange(dynamicMembershipContext);
      if (!isCurrentCorrectionSelection(item)) return;
      correctionStatus = updated;
      correctionState = updated.revision_id === item.revision_id ? 'ready' : 'conflict';
      correctionMessage = correctionState === 'ready' ? 'Correction saved. It will be included in the next gallery load.' : 'This photograph changed. Reload the review before editing.';
      if (correctionState === 'ready') {
        applyCorrectionDraft(updated.active);
        oncorrectionchange();
      }
    } catch (error) {
      if (!isCurrentCorrectionSelection(item)) return;
      if (isCaptureDateCorrectionConflict(error)) {
        correctionState = 'conflict';
        correctionMessage = 'This photograph changed. Reloading its authoritative correction history…';
        await reloadCorrectionStatus(item);
      } else {
        correctionState = 'error';
        correctionMessage = captureDateCorrectionErrorMessage(error);
      }
    }
  }

  async function removeCorrection() {
    const item = selected;
    const status = correctionStatus;
    if (!item || !status?.active || correctionState !== 'ready' || status.revision_id !== item.revision_id) return;
    correctionState = 'saving';
    correctionMessage = 'Removing correction…';
    try {
      const updated = await updateCaptureDateCorrection(
        item.asset_id,
        { revision_id: item.revision_id, expected_generation: status.generation, operation: 'clear' },
        csrfToken,
        fetch
      );
      ondynamicmembershipchange(dynamicMembershipContext);
      if (!isCurrentCorrectionSelection(item)) return;
      correctionStatus = updated;
      correctionState = 'ready';
      correctionMessage = 'Correction removed. The original immutable facts remain unchanged.';
      oncorrectionchange();
    } catch (error) {
      if (!isCurrentCorrectionSelection(item)) return;
      if (isCaptureDateCorrectionConflict(error)) {
        correctionState = 'conflict';
        correctionMessage = 'This photograph changed. Reloading its authoritative correction history…';
        await reloadCorrectionStatus(item);
      } else {
        correctionState = 'error';
        correctionMessage = captureDateCorrectionErrorMessage(error);
      }
    }
  }

  async function restoreCorrection(correction: CaptureDateCorrection) {
    const item = selected;
    const status = correctionStatus;
    if (!item || !status || correctionState !== 'ready' || status.revision_id !== item.revision_id) return;
    correctionState = 'saving';
    correctionMessage = 'Restoring correction…';
    try {
      const updated = await updateCaptureDateCorrection(
        item.asset_id,
        { revision_id: item.revision_id, expected_generation: status.generation, operation: 'restore', correction_revision_id: correction.correction_revision_id },
        csrfToken,
        fetch
      );
      ondynamicmembershipchange(dynamicMembershipContext);
      if (!isCurrentCorrectionSelection(item)) return;
      correctionStatus = updated;
      correctionState = 'ready';
      correctionMessage = 'Historical correction restored as a new audited entry.';
      applyCorrectionDraft(updated.active);
      oncorrectionchange();
    } catch (error) {
      if (!isCurrentCorrectionSelection(item)) return;
      if (isCaptureDateCorrectionConflict(error)) {
        correctionState = 'conflict';
        correctionMessage = 'This photograph changed. Reloading its authoritative correction history…';
        await reloadCorrectionStatus(item);
      } else {
        correctionState = 'error';
        correctionMessage = captureDateCorrectionErrorMessage(error);
      }
    }
  }

  async function reloadCorrectionStatus(item: TimelineItem) {
    correctionController?.abort();
    const controller = new AbortController();
    correctionController = controller;
    const generation = ++correctionGeneration;
    try {
      const status = await getCaptureDateCorrection(item.asset_id, fetch, controller.signal);
      if (!isCurrentCorrectionSelection(item) || controller.signal.aborted) return;
      correctionStatus = status;
      correctionState = status.revision_id === item.revision_id ? 'ready' : 'conflict';
      correctionMessage = correctionState === 'ready' ? 'Authoritative history reloaded. Review the new generation before saving.' : 'This photograph changed. Reload the review before editing.';
      if (correctionState === 'ready') applyCorrectionDraft(status.active);
    } catch (error) {
      if (!isCurrentCorrectionSelection(item) || controller.signal.aborted) return;
      correctionState = 'error';
      correctionMessage = captureDateCorrectionErrorMessage(error);
    } finally {
      if (correctionController === controller) correctionController = null;
      void generation;
    }
  }

  function isCurrentCorrectionSelection(item: TimelineItem) {
    return selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id;
  }

  async function loadSourceMutationStatus(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    try {
      const status = await getSourceMutationStatus(item.asset_id, fetch, controller.signal);
      if (!isCurrentSourceMutationRequest(item, selectionKey, generation, controller)) return;
      if (status.current_revision_id !== item.revision_id) {
        sourceMutationState = 'conflict';
        sourceMutationMessage = 'This photo changed. Reload the review before changing its status.';
        return;
      }
      sourceMutationStatus = status;
      sourceMutationState = 'ready';
      if (sourceMutationPending(status)) {
        sourceMutationMessage = sourceMutationPendingMessage(status);
        await pollSourceMutationStatus(item, selectionKey, generation, controller, sourceMutationOperation(status));
      }
    } catch (error) {
      if (!isCurrentSourceMutationRequest(item, selectionKey, generation, controller)) return;
      sourceMutationState = 'error';
      sourceMutationMessage = sourceMutationErrorMessage(error);
    } finally {
      if (sourceMutationController === controller) sourceMutationController = null;
    }
  }

  function isCurrentSourceMutationRequest(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController
  ) {
    return !controller.signal.aborted &&
      generation === sourceMutationGeneration &&
      selected?.asset_id === item.asset_id &&
      selected?.revision_id === item.revision_id &&
      (selected ? `${selected.asset_id}\u0000${selected.revision_id}` : null) === selectionKey;
  }

  function beginSourceMutationConfirmation(operation: SourceMutationLifecycleState) {
    if (operation === 'active' && sourceMutationCanTrash) sourceMutationConfirmation = 'active';
    if (operation !== 'active' && sourceMutationCanRestore) sourceMutationConfirmation = operation;
    sourceMutationMessage = '';
  }

  function cancelSourceMutationConfirmation() {
    sourceMutationConfirmation = null;
  }

  async function commitSourceMutation(operation: 'trash' | 'restore') {
    const item = selected;
    const status = sourceMutationStatus;
    if (!item || !status || sourceMutationState !== 'ready' || sourceMutationConfirmation === null ||
      status.current_revision_id !== item.revision_id || !status.allowed_operations.includes(operation) || !status.editable) return;
    sourceMutationState = 'saving';
    sourceMutationMessage = operation === 'trash' ? 'Moving photo to trash…' : 'Restoring photo…';
    const mutationGeneration = sourceMutationGeneration;
    try {
      const updated = await updateSourceMutation(item.asset_id, {
        expected_revision_id: item.revision_id,
        expected_generation: status.generation,
        operation
      }, csrfToken, { fetcher: fetch });
      // Parent catalog projections must be invalidated even if Review has
      // navigated before the command response arrives.
      onsourcemutationchange();
      ondynamicmembershipchange(dynamicMembershipContext);
      if (!isCurrentSourceMutationSelection(item) || mutationGeneration !== sourceMutationGeneration) return;
      sourceMutationStatus = updated;
      sourceMutationConfirmation = null;
      sourceMutationState = 'ready';
      sourceMutationMessage = updated.replayed
        ? 'The previous status change was safely replayed.'
        : sourceMutationPending(updated)
          ? sourceMutationPendingMessage(updated)
          : sourceMutationTerminalMessage(operation, updated);
      if (sourceMutationPending(updated)) {
        const pollController = new AbortController();
        sourceMutationController = pollController;
        void pollSourceMutationStatus(item, `${item.asset_id}\u0000${item.revision_id}`, mutationGeneration, pollController, operation);
      }
    } catch (error) {
      if (!isCurrentSourceMutationSelection(item) || mutationGeneration !== sourceMutationGeneration) return;
      sourceMutationConfirmation = null;
      if (isSourceMutationConflict(error)) {
        sourceMutationState = 'conflict';
        sourceMutationMessage = 'This photo changed elsewhere. Reloading its current status…';
        await reloadSourceMutationStatus(item);
      } else {
        sourceMutationState = 'error';
        sourceMutationMessage = sourceMutationErrorMessage(error);
      }
    }
  }

  async function reloadSourceMutationStatus(item: TimelineItem) {
    sourceMutationController?.abort();
    const controller = new AbortController();
    sourceMutationController = controller;
    const selectionKey = `${item.asset_id}\u0000${item.revision_id}`;
    const generation = ++sourceMutationGeneration;
    sourceMutationState = 'loading';
    try {
      const status = await getSourceMutationStatus(item.asset_id, fetch, controller.signal);
      if (!isCurrentSourceMutationRequest(item, selectionKey, generation, controller)) return;
      sourceMutationStatus = status;
      sourceMutationState = status.current_revision_id === item.revision_id ? 'ready' : 'conflict';
      sourceMutationMessage = sourceMutationState === 'ready'
        ? 'Authoritative photo status reloaded. Review it before trying again.'
        : 'This photo changed. Reload the review before changing its status.';
      if (sourceMutationState === 'ready' && sourceMutationPending(status)) {
        sourceMutationMessage = sourceMutationPendingMessage(status);
        await pollSourceMutationStatus(item, selectionKey, generation, controller, sourceMutationOperation(status));
      }
    } catch (error) {
      if (!isCurrentSourceMutationRequest(item, selectionKey, generation, controller)) return;
      sourceMutationState = 'error';
      sourceMutationMessage = sourceMutationErrorMessage(error);
    } finally {
      if (sourceMutationController === controller) sourceMutationController = null;
    }
  }

  function isCurrentSourceMutationSelection(item: TimelineItem) {
    return selected?.asset_id === item.asset_id && selected?.revision_id === item.revision_id;
  }

  function sourceMutationPending(status: SourceMutationStatus) {
    return status.lifecycle_state === 'trash_pending' || status.lifecycle_state === 'restore_pending';
  }

  function sourceMutationOperation(status: SourceMutationStatus): 'trash' | 'restore' {
    return status.active_mutation?.operation ?? (status.lifecycle_state === 'trash_pending' ? 'trash' : 'restore');
  }

  function sourceMutationPendingMessage(status: SourceMutationStatus) {
    return status.lifecycle_state === 'trash_pending' ? 'Move to trash is in progress.' : 'Restore is in progress.';
  }

  function sourceMutationTerminalMessage(operation: 'trash' | 'restore', status: SourceMutationStatus) {
    const latest = status.history[0];
    if (latest?.transition === 'failed' || latest?.transition === 'rolled_back' || latest?.transition === 'rejected' || isSourceMutationFailureCode(latest?.failure_code)) {
      return operation === 'trash'
        ? 'Move to trash was not completed. The photo remains available.'
        : 'Restore was not completed. The photo remains in trash.';
    }
    return operation === 'trash'
      ? status.lifecycle_state === 'trashed' ? 'This photo is now in trash.' : 'This photo remains available.'
      : status.lifecycle_state === 'active' ? 'This photo is active again.' : 'This photo remains in trash.';
  }

  async function pollSourceMutationStatus(
    item: TimelineItem,
    selectionKey: string | null,
    generation: number,
    controller: AbortController,
    operation: 'trash' | 'restore'
  ) {
    try {
      const result = await pollSourceMutationStatuses(item.asset_id, controller.signal, {
        fetcher: fetch,
        onStatus: (status) => {
          if (!isCurrentSourceMutationRequest(item, selectionKey, generation, controller)) return;
          if (status.current_revision_id !== item.revision_id) {
            sourceMutationState = 'conflict';
            sourceMutationMessage = 'This photo changed. Reload the review before changing its status.';
            return;
          }
          sourceMutationStatus = status;
          sourceMutationState = 'ready';
          sourceMutationMessage = sourceMutationPending(status)
            ? sourceMutationPendingMessage(status)
            : sourceMutationTerminalMessage(operation, status);
        }
      });
      if (result.kind === 'timeout' && isCurrentSourceMutationRequest(item, selectionKey, generation, controller)) {
        sourceMutationState = 'error';
        sourceMutationMessage = 'Status is still being processed. Reload status to check again.';
      }
    } catch (error) {
      if (!isCurrentSourceMutationRequest(item, selectionKey, generation, controller)) return;
      if (controller.signal.aborted) return;
      sourceMutationState = isSourceMutationConflict(error) ? 'conflict' : 'error';
      sourceMutationMessage = isSourceMutationConflict(error)
        ? 'This photo changed elsewhere. Reloading its current status…'
        : sourceMutationErrorMessage(error);
    } finally {
      if (sourceMutationController === controller) sourceMutationController = null;
    }
  }

  function correctionCreatedAt(value: string) {
    const date = new Date(value);
    return Number.isNaN(date.getTime()) ? 'Unknown time' : new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(date);
  }

  function correctionOperationLabel(operation: CaptureDateCorrection['operation']) {
    return operation === 'clear' ? 'Removed correction' : operation === 'restore' ? 'Restored correction' : 'Set correction';
  }

  async function showOriginalFile(force = false) {
    const item = selected;
    if (!item || originalState === 'loading') return;
    const selectionKey = `${item.asset_id}\u0000${item.revision_id}`;
    if (!force && originalState === 'ready' && originalOptions && originalSelectionKey === selectionKey) return;

    originalRequestController?.abort();
    const controller = new AbortController();
    originalRequestController = controller;
    const generation = ++originalRequestGeneration;
    originalState = 'loading';
    originalOptions = null;
    try {
      const options = await getDownloadManifest(item.asset_id, fetch, controller.signal, item.revision_id);
      if (
        !mounted ||
        controller.signal.aborted ||
        generation !== originalRequestGeneration ||
        selected?.asset_id !== item.asset_id ||
        selected.revision_id !== item.revision_id
      ) {
        return;
      }
      if (options.revision_id !== item.revision_id) {
        // The catalogue changed since this review item was loaded. Do not pair
        // current-original metadata with an older visible revision.
        originalState = 'error';
        return;
      }
      originalOptions = options;
      const selectedPurposeChoices = options.derivatives.filter((choice) => choice.purpose === downloadPurpose);
      if (!selectedPurposeChoices.length) {
        downloadPurpose = null;
        downloadFormat = null;
      } else if (!downloadFormat || !selectedPurposeChoices.some((choice) => choice.format === downloadFormat)) {
        downloadFormat = selectedPurposeChoices[0]?.format ?? null;
      }
      downloadMessage = force ? 'Download status refreshed.' : '';
      originalState = 'ready';
    } catch {
      if (!mounted || controller.signal.aborted || generation !== originalRequestGeneration) return;
      originalState = 'error';
    } finally {
      if (originalRequestController === controller) originalRequestController = null;
    }
  }

  function selectDownloadPurpose(purpose: DerivativeDownloadChoice['purpose']) {
    downloadPurpose = purpose;
    const choices = originalOptions?.derivatives.filter((choice) => choice.purpose === purpose) ?? [];
    downloadFormat = choices[0]?.format ?? null;
    downloadMessage = '';
  }

  function selectedDownloadChoice(): DerivativeDownloadChoice | null {
    if (!originalOptions || !downloadPurpose || !downloadFormat) return null;
    return originalOptions.derivatives.find((choice) => choice.purpose === downloadPurpose && choice.format === downloadFormat) ?? null;
  }

  function downloadPurposeLabel(purpose: DerivativeDownloadChoice['purpose']) {
    return purpose === 'library_preview' ? 'Library preview' : purpose === 'review_size' ? 'Review size' : 'Screen size';
  }

  function generatedDownloadFilename(item: TimelineItem, choice: DerivativeDownloadChoice) {
    const dot = item.filename.lastIndexOf('.');
    const stem = dot > 0 ? item.filename.slice(0, dot) : item.filename;
    const extension = choice.format === 'jpeg' ? 'jpg' : choice.format;
    return `${stem}-${choice.recipe}.${extension}`;
  }

  async function prepareSelectedDownload() {
    const item = selected;
    const choice = selectedDownloadChoice();
    if (!item || !choice || (choice.state !== 'queueable' && choice.state !== 'failed') || !csrfToken || downloadPreparing) return;
    downloadPrepareController?.abort();
    const controller = new AbortController();
    downloadPrepareController = controller;
    const generation = ++downloadPrepareGeneration;
    downloadPreparing = true;
    downloadMessage = '';
    try {
      const result = await requestDerivatives(item.asset_id, choice.recipe, [choice.format], csrfToken, fetch, { signal: controller.signal });
      if (
        !mounted || controller.signal.aborted || generation !== downloadPrepareGeneration ||
        selected?.asset_id !== item.asset_id || selected.revision_id !== item.revision_id ||
        result.asset_id !== item.asset_id || result.revision_id !== item.revision_id || result.recipe !== choice.recipe ||
        result.items.length !== 1 || result.items[0]?.format !== choice.format ||
        result.items[0].media_type !== choice.media_type
      ) return;

      const returned = result.items[0];
      let updatedChoice: DerivativeDownloadChoice;
      if (returned.state === 'ready') {
        const derivative = returned.derivative;
        if (
          !derivative || derivative.recipe !== choice.recipe || derivative.format !== choice.format ||
          derivative.media_type !== choice.media_type ||
          !/^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(derivative.id)
        ) return;
        updatedChoice = {
          ...choice,
          state: 'ready',
          width: derivative.width,
          height: derivative.height,
          bytes: derivative.bytes,
          url: derivativeURL(derivative.id)
        };
      } else {
        updatedChoice = {
          purpose: choice.purpose,
          recipe: choice.recipe,
          format: choice.format,
          media_type: choice.media_type,
          state: returned.state
        };
      }
      if (!originalOptions || originalOptions.asset_id !== item.asset_id || originalOptions.revision_id !== item.revision_id) return;
      originalOptions = {
        ...originalOptions,
        derivatives: originalOptions.derivatives.map((candidate) =>
          candidate.recipe === choice.recipe && candidate.format === choice.format ? updatedChoice : candidate
        )
      };

      const state = returned.state;
      downloadMessage = state === 'ready'
        ? 'Prepared and ready to download.'
        : state === 'queued' || state === 'processing'
          ? 'Preparation is in progress. Check status when you are ready.'
          : 'Preparation could not be completed. Check status before retrying.';
    } catch {
      if (!mounted || controller.signal.aborted || generation !== downloadPrepareGeneration) return;
      downloadMessage = 'Preparation could not be requested. Check status and try again.';
    } finally {
      if (downloadPrepareController === controller) downloadPrepareController = null;
      if (generation === downloadPrepareGeneration) downloadPreparing = false;
    }
  }

  async function showOriginalPixels(event?: Event, point?: { x: number; y: number }, imageZoom?: number) {
    const item = selected;
    if (!item || !csrfToken || ordinaryFullscreenActive || ordinaryFullscreenRequestPending || deepZoomState === 'preparing' || deepZoomState === 'polling') return;

    originalPixelPoint = point ?? previewPoint();
    originalImageZoom = imageZoom ?? 1;
    preserveOriginalView = imageZoom !== undefined;

    if (event?.currentTarget instanceof HTMLButtonElement) {
      deepZoomTrigger = event.currentTarget;
      deepZoomTriggerKind = event.currentTarget.dataset.deepZoomTrigger === 'stage' ? 'stage' : 'toolbar';
    }

    deepZoomController?.abort();
    const controller = new AbortController();
    deepZoomController = controller;
    const generation = ++deepZoomGeneration;
    deepZoomState = 'preparing';
    deepZoomInfo = null;
    deepZoomMessage = 'Preparing private original-pixel tiles…';
    try {
      const prepared = await prepareDeepZoom(item.asset_id, csrfToken, fetch, controller.signal);
      if (!isCurrentDeepZoomRequest(item, generation, controller)) return;
      if (applyDeepZoomInfo(prepared, item)) return;

      deepZoomState = 'polling';
      for (let attempt = 0; attempt < 60; attempt += 1) {
        await waitForDeepZoomPoll(controller.signal);
        if (!isCurrentDeepZoomRequest(item, generation, controller)) return;
        const next = await getDeepZoomInfo(item.asset_id, fetch, controller.signal);
        if (!isCurrentDeepZoomRequest(item, generation, controller)) return;
        if (applyDeepZoomInfo(next, item)) return;
      }
      if (isCurrentDeepZoomRequest(item, generation, controller)) {
        deepZoomState = 'error';
        deepZoomMessage = 'Original pixels are still preparing. You can try again shortly.';
        focusDeepZoomRetry();
      }
    } catch {
      if (!isCurrentDeepZoomRequest(item, generation, controller)) return;
      deepZoomState = 'error';
      deepZoomMessage = 'Original pixels could not be prepared. Try again.';
      focusDeepZoomRetry();
    } finally {
      if (deepZoomController === controller) deepZoomController = null;
    }
  }

  function applyDeepZoomInfo(info: DeepZoomInfo, item: TimelineItem): boolean {
    if (info.asset_id !== item.asset_id || info.revision_id !== item.revision_id) {
      deepZoomState = 'error';
      deepZoomInfo = null;
      deepZoomMessage = 'This photograph changed. Return to the preview and reopen it to use original pixels.';
      focusDeepZoomRetry();
      return true;
    }
    deepZoomInfo = info;
    deepZoomMessage = `${info.tiles_ready}/${info.tiles_total} tiles ready`;
    if (info.state === 'ready') {
      const view = preserveOriginalView ? previewInteractions?.view() : undefined;
      if (view) { originalPixelPoint = view.normalizedCenter; originalImageZoom = view.width / info.width; }
      resetReviewDisplayMode();
      deepZoomState = 'ready';
      return true;
    }
    if (info.state === 'cancelled' || info.state === 'failed') {
      deepZoomState = 'error';
      deepZoomMessage = 'Original pixels could not be prepared. Try again.';
      focusDeepZoomRetry();
      return true;
    }
    return false;
  }

  function isCurrentDeepZoomRequest(
    item: TimelineItem,
    generation: number,
    controller: AbortController
  ): boolean {
    return (
      mounted &&
      !controller.signal.aborted &&
      generation === deepZoomGeneration &&
      selected?.asset_id === item.asset_id &&
      selected.revision_id === item.revision_id
    );
  }

  function resetDeepZoom() {
    deepZoomGeneration += 1;
    deepZoomController?.abort();
    deepZoomController = null;
    deepZoomState = 'idle';
    deepZoomInfo = null;
    deepZoomMessage = '';
  }

  async function returnToPreview() {
    const trigger = deepZoomTrigger;
    const triggerKind = deepZoomTriggerKind;
    resetReviewDisplayMode();
    resetDeepZoom();
    await tick();
    const remountedTrigger = triggerKind === 'stage' ? deepZoomStageTrigger : deepZoomToolbarTrigger;
    focusReviewTrigger(remountedTrigger?.isConnected ? remountedTrigger : trigger);
  }

  function focusReviewTrigger(trigger: HTMLButtonElement | null | undefined) {
    const panel = trigger?.closest<HTMLElement>('[popover]');
    if (panel && !panel.matches(':popover-open')) {
      dialog?.querySelector<HTMLButtonElement>(`[popovertarget="${panel.id}"]`)?.focus({ preventScroll: true });
    } else {
      trigger?.focus({ preventScroll: true });
    }
  }

  function handleDeepZoomViewerError() {
    if (deepZoomState !== 'ready') return;
    resetReviewDisplayMode();
    deepZoomState = 'error';
    deepZoomInfo = null;
    deepZoomMessage = 'Original pixels could not be displayed. Try again.';
    focusDeepZoomRetry();
  }

  function focusDeepZoomRetry() {
    const triggerKind = deepZoomTriggerKind;
    void tick().then(() => {
      if (deepZoomState !== 'error') return;
      const retry = triggerKind === 'stage' ? deepZoomErrorTrigger : deepZoomToolbarTrigger;
      focusReviewTrigger(retry);
    });
  }

  function showDeepZoomCacheConfirmation() {
    if (!selected || !csrfToken || deepZoomCacheState === 'removing') return;
    deepZoomCacheState = 'confirming';
    deepZoomCacheMessage = '';
  }

  function cancelDeepZoomCacheConfirmation() {
    if (deepZoomCacheState !== 'confirming') return;
    deepZoomCacheState = 'idle';
    deepZoomCacheMessage = '';
  }

  async function reclaimSelectedDeepZoomCache() {
    const item = selected;
    if (!item || !csrfToken || deepZoomCacheState !== 'confirming') return;

    // The confirmed operation fences generated tiles. Stop the in-dialog
    // viewer before issuing it so it cannot continue requesting those tiles.
    resetDeepZoom();
    deepZoomCacheController?.abort();
    const controller = new AbortController();
    deepZoomCacheController = controller;
    const generation = ++deepZoomCacheGeneration;
    deepZoomCacheState = 'removing';
    deepZoomCacheMessage = 'Scheduling removal of generated Original-pixels tiles…';
    try {
      // Wait for the state transition to unmount and destroy OpenSeadragon
      // before this request can fence its generated tile paths.
      await tick();
      if (!isCurrentDeepZoomCacheRequest(item, generation, controller)) return;
      const result = await reclaimDeepZoomCache(item.asset_id, csrfToken, fetch, controller.signal);
      if (!isCurrentDeepZoomCacheRequest(item, generation, controller)) return;
      if (result.state === 'unchanged') {
        deepZoomCacheState = 'unchanged';
        deepZoomCacheMessage = 'No generated zoom cache to remove. Originals and ordinary previews are untouched.';
        return;
      }
      deepZoomCacheState = 'scheduled';
      deepZoomCacheMessage = 'Removal scheduled. Only generated Original-pixels tiles are affected; originals and ordinary previews stay untouched. The tiles regenerate the next time you open Original pixels.';
    } catch {
      if (!isCurrentDeepZoomCacheRequest(item, generation, controller)) return;
      deepZoomCacheState = 'error';
      deepZoomCacheMessage = 'Generated Original-pixels tile removal could not be scheduled. Try again.';
    } finally {
      if (deepZoomCacheController === controller) deepZoomCacheController = null;
    }
  }

  function isCurrentDeepZoomCacheRequest(
    item: TimelineItem,
    generation: number,
    controller: AbortController
  ): boolean {
    return (
      mounted &&
      !controller.signal.aborted &&
      generation === deepZoomCacheGeneration &&
      selected?.asset_id === item.asset_id &&
      selected.revision_id === item.revision_id
    );
  }

  function resetDeepZoomCache() {
    deepZoomCacheGeneration += 1;
    deepZoomCacheController?.abort();
    deepZoomCacheController = null;
    deepZoomCacheState = 'idle';
    deepZoomCacheMessage = '';
  }

  function waitForDeepZoomPoll(signal: AbortSignal): Promise<void> {
    return new Promise((resolve) => {
      if (signal.aborted) {
        resolve();
        return;
      }
      const timer = window.setTimeout(finish, 1_000);
      const abort = () => finish();
      signal.addEventListener('abort', abort, { once: true });
      function finish() {
        window.clearTimeout(timer);
        signal.removeEventListener('abort', abort);
        resolve();
      }
    });
  }

  function nextPregenerationGeneration() {
    pregenerateGeneration = Math.max(Date.now(), pregenerateGeneration + 1);
    return pregenerateGeneration;
  }

  function stopPregenerationRetry() {
    if (pregenerateRetryTimer !== undefined) clearTimeout(pregenerateRetryTimer);
    pregenerateRetryTimer = undefined;
  }

  function queuePregenerationRetry() {
    stopPregenerationRetry();
    if (!pregenerateEnabled || !csrfToken || !pregenerateDesiredSignature || !mounted) return;
    pregenerateRetryTimer = setTimeout(() => {
      pregenerateRetryTimer = undefined;
      void reconcileReviewPregeneration();
    }, 1_000);
  }

  async function reconcileReviewPregeneration() {
    if (!mounted || !csrfToken || pregenerateRequestRunning) return;
    if (pregenerateAppliedSignature === pregenerateDesiredSignature) return;
    pregenerateRequestRunning = true;
    pregenerateController?.abort();
    const controller = new AbortController();
    pregenerateController = controller;
    const desiredSignature = pregenerateDesiredSignature;
    const generation = nextPregenerationGeneration();
    pregenerateMessage = '';
    try {
      await updateReviewPregeneration(
        generation,
        reviewPregenerationItems(pregenerateDesiredTargets),
        csrfToken,
        { fetcher: fetch, signal: controller.signal }
      );
      if (controller.signal.aborted || !mounted) return;
      // If navigation happened while the request was in flight, the newer
      // desired state is sent by the next pass rather than being suppressed.
      if (desiredSignature === pregenerateDesiredSignature) pregenerateAppliedSignature = desiredSignature;
      if (desiredSignature !== pregenerateDesiredSignature) void reconcileReviewPregeneration();
    } catch (error) {
      if (controller.signal.aborted || !mounted) return;
      const status = error instanceof Error && 'status' in error
        ? (error as { status?: number }).status
        : undefined;
      if (status === 401 || status === 403 || status === 404) {
        pregenerateEnabled = false;
        pregenerateDesiredTargets = [];
        pregenerateDesiredSignature = '';
        pregenerateAppliedSignature = '';
        pregenerateMessage = status === 401
          ? 'Your session expired. Nearby preview preparation is paused.'
          : 'This Review scope is no longer available. Nearby preview preparation is paused.';
        void clearReviewPregeneration(nextPregenerationGeneration(), csrfToken).catch(() => {});
      } else {
        pregenerateMessage = 'Nearby preview preparation will retry shortly.';
        queuePregenerationRetry();
      }
    } finally {
      if (pregenerateController === controller) pregenerateController = null;
      const needsFollowup = desiredSignature !== pregenerateDesiredSignature;
      pregenerateRequestRunning = false;
      if (needsFollowup) void Promise.resolve().then(() => reconcileReviewPregeneration());
    }
  }

  async function clearPregeneration() {
    stopPregenerationRetry();
    pregenerateController?.abort();
    pregenerateController = null;
    pregenerateAppliedSignature = '';
    pregenerateDesiredTargets = [];
    pregenerateDesiredSignature = '';
    if (!csrfToken) return;
    try {
      await clearReviewPregeneration(nextPregenerationGeneration(), csrfToken, { fetcher: fetch });
    } catch {
      // Server TTL remains the crash fallback; closing Review must not block.
    }
  }

  function togglePregeneration() {
    pregenerateEnabled = !pregenerateEnabled;
    if (!pregenerateEnabled) {
      void clearPregeneration();
      return;
    }
    pregenerateAppliedSignature = '';
    void reconcileReviewPregeneration();
  }

  function formatBytes(value: number) {
    if (value < 1024) return `${value} B`;
    const units = ['KiB', 'MiB', 'GiB', 'TiB'];
    let amount = value / 1024;
    let unit = 0;
    while (amount >= 1024 && unit < units.length - 1) {
      amount /= 1024;
      unit += 1;
    }
    return `${amount >= 10 ? amount.toFixed(0) : amount.toFixed(1)} ${units[unit]}`;
  }
</script>

{#if selected}
  <dialog
    bind:this={dialog}
    class="lightbox review-workspace"
    aria-modal="true"
    aria-labelledby="review-workspace-title"
    onclick={(event) => {
      if (event.target === event.currentTarget) closeReview();
    }}
    oncancel={handleCancel}
    onkeydown={handleKeydown}
  >
    <div class:review-filmstrip-side={filmstripPosition === 'side'} class="lightbox-panel review-workspace-panel">
      <header>
        <div>
          <h2 id="review-workspace-title">{photoName(selected)}</h2>
          <span>{itemMeta(selected)}</span>
          <p class="review-position" aria-live="polite" aria-atomic="true">{reviewPositionLabel(selectedIndex, total)}</p>
          {#if contextDescription}<p class="review-context" aria-live="polite">{contextDescription}</p>{/if}
        </div>
        <div class="lightbox-actions review-actions" aria-label="Review controls">
          <button
            type="button"
            aria-label="Previous photo" title="Previous photo"
            disabled={ordinaryFullscreenActive || ordinaryFullscreenRequestPending || selectedIndex === 0}
            onclick={() => navigate('previous')}
          ><ActionIcon name="previous" /></button>
          <button
            type="button"
            aria-label="Next photo" title="Next photo"
            disabled={ordinaryFullscreenActive || ordinaryFullscreenRequestPending || selectedIndex === total - 1}
            onclick={() => navigate('next')}
          ><ActionIcon name="next" /></button>
          <button
            bind:this={ordinaryFullscreenToolbarTrigger}
            type="button"
            aria-label="Full screen"
            title={ordinaryFullscreenAvailable ? 'Show this photograph full screen' : 'Full screen is unavailable in this browser'}
            disabled={!csrfToken || !ordinaryFullscreenAvailable || ordinaryFullscreenActive || ordinaryFullscreenRequestPending || deepZoomState !== 'idle'}
            onclick={enterOrdinaryFullscreen}
          ><ActionIcon name="fullscreen" /></button>
          <button type="button" aria-label="Photo details" title="Photo details" popovertarget="review-details-panel"><ActionIcon name="info" /></button>
          <button type="button" aria-label="Download" title="Download" popovertarget="review-download-panel"><ActionIcon name="download" /></button>
          <button type="button" aria-label="More preview options" title="More preview options" popovertarget="review-options-panel"><ActionIcon name="more" /></button>
          <button bind:this={closeButton} type="button" aria-label="Close review workspace" onclick={closeReview} title="Close review"><ActionIcon name="close" /></button>
        </div>
        <div id="review-options-panel" class="review-popover" popover="auto" role="region" aria-label="Preview options">
          <div class="review-popover-heading"><h3>Preview options</h3><button type="button" aria-label="Close preview options" title="Close preview options" popovertarget="review-options-panel" popovertargetaction="hide"><ActionIcon name="close" /></button></div>
          <div
            class="review-display-mode-controls"
            role="group"
            aria-label="Preview display size"
            aria-describedby="review-display-mode-help"
          >
            <button
              class:active={reviewDisplayMode === 'fit'}
              type="button"
              aria-label="Fit prepared preview"
              aria-pressed={reviewDisplayMode === 'fit'}
              title="Fit prepared preview"
              disabled={ordinaryFullscreenActive || ordinaryFullscreenRequestPending || deepZoomOwnsStage}
              onclick={() => setReviewDisplayMode('fit')}
            >Fit</button>
            <button
              class:active={reviewDisplayMode === 'full'}
              type="button"
              aria-label="Full preview size"
              aria-pressed={reviewDisplayMode === 'full'}
              title="Show the prepared preview at full preview size"
              disabled={ordinaryFullscreenActive || ordinaryFullscreenRequestPending || deepZoomOwnsStage}
              onclick={() => setReviewDisplayMode('full')}
            >Full preview size</button>
          </div>
          {#if browserUploadEnabled}
            <button class="review-upload-entry" type="button" aria-label="Upload photographs" title="Upload photographs" onclick={(event) => onuploadrequest({ opener: event.currentTarget as HTMLElement })}>
              <span aria-hidden="true">＋</span><span>Upload</span>
            </button>
          {/if}
          <button
            class="review-pregeneration-toggle"
            type="button"
            aria-pressed={pregenerateEnabled}
            aria-describedby="review-pregeneration-help"
            onclick={togglePregeneration}
          >Prepare nearby previews · {pregenerateEnabled ? 'On' : 'Off'}</button>
          <div class="filmstrip-position-options" role="group" aria-label="Filmstrip position">
            <span>Filmstrip</span>
            <button type="button" aria-pressed={filmstripPosition === 'bottom'} onclick={() => setFilmstripPosition('bottom')}>Bottom</button>
            <button type="button" aria-pressed={filmstripPosition === 'side'} disabled={!sideFilmstripAvailable}
              title={sideFilmstripAvailable ? 'Place filmstrip on the side' : 'Side filmstrip requires a wide desktop window'}
              onclick={() => setFilmstripPosition('side')}>Side</button>
          </div>
          <button
            class="review-byte-prefetch-toggle"
            type="button"
            aria-pressed={bytePrefetchEnabled}
            aria-describedby="review-byte-prefetch-help"
            onclick={toggleBytePrefetch}
          >Load nearby previews · {bytePrefetchEnabled ? 'On' : 'Off'}</button>
          {#if deepZoomState === 'ready'}
            <button type="button" onclick={() => void returnToPreview()}>Exit zoom</button>
          {:else}
            <button
              bind:this={deepZoomToolbarTrigger}
              type="button"
              disabled={!csrfToken || deepZoomState === 'preparing' || deepZoomState === 'polling'}
              onclick={(event) => void showOriginalPixels(event)}
            >{deepZoomState === 'error' ? 'Retry original pixels' : deepZoomState === 'preparing' || deepZoomState === 'polling' ? 'Preparing original pixels…' : 'Zoom to original pixels'}</button>
          {/if}
          <button
            class="deep-zoom-cache-action"
            type="button"
            aria-controls={deepZoomCacheState === 'confirming' ? 'deep-zoom-cache-confirmation' : undefined}
            aria-expanded={deepZoomCacheState === 'confirming'}
            disabled={!csrfToken || deepZoomCacheState === 'removing'}
            onclick={showDeepZoomCacheConfirmation}
          >Remove generated zoom cache…</button>

        <p id="review-display-mode-help" class="review-display-mode-help" role="status" aria-live="polite">
          Click to enlarge, drag to pan, and use the wheel or pinch to zoom. Original detail loads when the prepared preview runs out of pixels. Fit shows the whole photograph.
        </p>
        <p id="review-pregeneration-help" class="review-pregeneration-help" aria-live="polite">
          {#if pregenerateMessage}{pregenerateMessage}{:else if pregenerateEnabled}Nearby lightbox previews are prepared as derivatives for the next few loaded photos; browser bytes are not prefetched.{:else}Nearby preview preparation is off for this Review session.{/if}
        </p>
        <p id="review-byte-prefetch-help" class="review-pregeneration-help" aria-live="polite">
          {#if bytePrefetchMessage}{bytePrefetchMessage}{:else if bytePrefetchEnabled}Nearby lightbox bytes may be loaded for this Review session only; browser data-saving, slow-connection, and offline hints pause them.{:else}Nearby preview loading is off for this Review session.{/if}
        </p>
        {#if deepZoomCacheState === 'confirming'}
          <section id="deep-zoom-cache-confirmation" class="deep-zoom-cache-confirmation" aria-labelledby="deep-zoom-cache-title">
            <h3 id="deep-zoom-cache-title">Remove generated Original-pixels tiles?</h3>
            <p>This only schedules removal of generated Original-pixels tiles. Original files and ordinary previews stay untouched. Opening Original pixels later regenerates the tiles.</p>
            <div>
              <button type="button" onclick={cancelDeepZoomCacheConfirmation}>Cancel</button>
              <button class="deep-zoom-cache-confirm" type="button" onclick={() => void reclaimSelectedDeepZoomCache()}>Schedule removal</button>
            </div>
          </section>
        {:else if deepZoomCacheState === 'removing'}
          <p class="deep-zoom-cache-status" role="status" aria-live="polite">{deepZoomCacheMessage}</p>
        {:else if deepZoomCacheState === 'scheduled' || deepZoomCacheState === 'unchanged'}
          <p class="deep-zoom-cache-status" role="status" aria-live="polite">{deepZoomCacheMessage}</p>
        {:else if deepZoomCacheState === 'error'}
          <section class="deep-zoom-cache-status error" role="alert">
            <span>{deepZoomCacheMessage}</span>
            <button type="button" onclick={showDeepZoomCacheConfirmation}>Review removal</button>
          </section>
        {/if}


        </div>
        <div id="review-download-panel" class="review-popover" popover="auto" role="region" aria-label="Download photograph">
          <div class="review-popover-heading"><h3>Download photograph</h3><button type="button" aria-label="Close download photograph" title="Close download photograph" popovertarget="review-download-panel" popovertargetaction="hide"><ActionIcon name="close" /></button></div>

              <button type="button" onclick={() => void showOriginalFile()} disabled={originalState === 'loading'}>
                {originalState === 'loading' ? 'Loading original file…' : 'Original file…'}
              </button>
              {#if originalState === 'error'}
                <p class="original-file-error" role="status">Original-file details could not be loaded. Try again.</p>
              {:else if originalOptions}
                <section class="original-file-confirmation" aria-label="Original file download confirmation">
                  <p><strong>{originalOptions.filename}</strong></p>
                  <dl>
                    <div><dt>Dimensions</dt><dd>{originalOptions.width}×{originalOptions.height}</dd></div>
                    <div><dt>File</dt><dd>{formatBytes(originalOptions.bytes)} · {originalOptions.media_type}</dd></div>
                  </dl>
                  <p>The download is byte-identical to the original. It may be very large, RAW, or not directly viewable in this browser.</p>
                  <a href={originalURL(selected.asset_id, originalOptions.revision_id)} download={originalOptions.filename}>Download original file</a>
                </section>
                <section class="derived-downloads" aria-labelledby="derived-downloads-title">
                  <h3 id="derived-downloads-title">Generated copies</h3>
                  {#if originalOptions.derivative_downloads_state === 'unavailable'}
                    <p>Generated downloads are unavailable for this library right now.</p>
                  {:else}
                    <div class="derived-download-purpose" aria-label="Choose generated download purpose">
                      {#each derivativeDownloadPurposes as purpose (purpose)}
                        {@const hasPurpose = originalOptions.derivatives.some((choice) => choice.purpose === purpose)}
                        {#if hasPurpose}
                          <button type="button" aria-pressed={downloadPurpose === purpose} onclick={() => selectDownloadPurpose(purpose)}>{downloadPurposeLabel(purpose)}</button>
                        {/if}
                      {/each}
                    </div>
                    {#if downloadPurpose}
                      {@const choices = originalOptions.derivatives.filter((choice) => choice.purpose === downloadPurpose)}
                      <label>
                        Format
                        <select bind:value={downloadFormat} aria-label={`${downloadPurposeLabel(downloadPurpose)} format`}>
                          {#each choices as choice (choice.format)}
                            <option value={choice.format}>{choice.format.toUpperCase()}</option>
                          {/each}
                        </select>
                      </label>
                      {@const choice = selectedDownloadChoice()}
                      {#if choice}
                        <p>{choice.state === 'ready' ? `${choice.width}×${choice.height} · ${formatBytes(choice.bytes ?? 0)}` : choice.state === 'queueable' ? 'Not prepared yet.' : choice.state === 'queued' ? 'Queued for preparation.' : choice.state === 'processing' ? 'Preparing now.' : 'The last preparation failed.'}</p>
                        {#if choice.state === 'ready' && choice.url}
                          <a href={choice.url} download={generatedDownloadFilename(selected, choice)}>{downloadPurposeLabel(choice.purpose)} · {choice.format.toUpperCase()}</a>
                        {:else if choice.state === 'queueable' || choice.state === 'failed'}
                          <button type="button" disabled={!csrfToken || downloadPreparing} onclick={() => void prepareSelectedDownload()}>{downloadPreparing ? 'Preparing…' : choice.state === 'failed' ? 'Retry preparation' : 'Prepare for download'}</button>
                        {/if}
                      {/if}
                    {/if}
                    <button type="button" disabled={originalState === 'loading' || downloadPreparing} onclick={() => void showOriginalFile(true)}>Check status</button>
                    {#if downloadMessage}<p role="status">{downloadMessage}</p>{/if}
                  {/if}
                </section>
              {/if}

        </div>
        <div id="review-details-panel" class="review-popover" popover="auto" role="region" aria-label="Photo details" ontoggle={(event) => (detailsOpen = event.newState === 'open')}>
          <div class="review-popover-heading"><h3>Photo details</h3><button type="button" aria-label="Close photo details" title="Close photo details" popovertarget="review-details-panel" popovertargetaction="hide"><ActionIcon name="close" /></button></div>
          {#if csrfToken && detailsRequested}<PhotoAnalysisDetails assetID={selected.asset_id} revisionID={selected.revision_id} libraryID={selected.library_id} {csrfToken} context={dynamicMembershipContext} visible={detailsOpen} onchanged={() => { ondynamicmembershipchange(dynamicMembershipContext); oncorrectionchange(); }} />{/if}

        {#if preferenceVisible}
          <section class="review-preferences-panel" aria-labelledby="review-preferences-title">
            <div class="review-preferences-heading">
              <div>
                <h3 id="review-preferences-title">Your preference</h3>
                <p>This favorite and rating are private to your account.</p>
              </div>
              {#if preferenceStatus}<span class="capture-date-generation">Generation {preferenceStatus.generation}</span>{/if}
            </div>
            {#if preferenceState === 'loading'}
              <p class="capture-date-status" role="status" aria-live="polite">Loading your preference…</p>
            {:else if preferenceState === 'error' || preferenceState === 'conflict'}
              <p class="capture-date-status error" role="alert">{preferenceMessage} <button type="button" onclick={() => selected && void reloadPreferenceStatus(selected)}>Reload preference</button></p>
            {:else if preferenceStatus}
              <div class="review-preference-controls" aria-label="Private photo preference controls">
                <button
                  class:preference-active={preferenceStatus.favorite}
                  class="review-favourite-toggle"
                  type="button"
                  aria-pressed={preferenceStatus.favorite}
                  disabled={preferenceState === 'saving'}
                  onclick={() => void savePreferenceSnapshot(!preferenceStatus!.favorite, preferenceStatus!.rating)}
                >{preferenceStatus.favorite ? '★ Favourite' : '☆ Favourite'}</button>
                <div class="review-rating-control" role="group" aria-label="Rating">
                  {#each [1, 2, 3, 4, 5] as rating (rating)}
                    <button
                      class:rating-active={preferenceStatus.rating !== null && rating <= preferenceStatus.rating}
                      type="button"
                      aria-label={`${rating} ${rating === 1 ? 'star' : 'stars'}`}
                      aria-pressed={preferenceStatus.rating === rating}
                      disabled={preferenceState === 'saving'}
                      onclick={() => void savePreferenceSnapshot(preferenceStatus!.favorite, rating as 1 | 2 | 3 | 4 | 5)}
                    >★</button>
                  {/each}
                </div>
                {#if preferenceStatus.favorite || preferenceStatus.rating !== null}
                  <button class="secondary-action" type="button" disabled={preferenceState === 'saving'} onclick={() => void savePreferenceSnapshot(false, null)}>Clear</button>
                {/if}
                {#if preferenceStatus.rating !== null}
                  <button class="secondary-action" type="button" disabled={preferenceState === 'saving'} onclick={() => void savePreferenceSnapshot(preferenceStatus!.favorite, null)}>Clear rating</button>
                {/if}
              </div>
              <p class="review-preference-current" role="status">{preferenceStatus.favorite ? 'Favourite' : 'Not a favourite'} · {preferenceRatingLabel(preferenceStatus.rating)}</p>
              {#if preferenceMessage}<p class="capture-date-status" role="status" aria-live="polite">{preferenceMessage}</p>{/if}
              {#if preferenceStatus.history.length}
                <details class="capture-date-history review-preference-history" open>
                  <summary>Private history ({preferenceStatus.history.length})</summary>
                  <ol>
                    {#each preferenceStatus.history as entry (entry.preference_revision_id)}
                      <li>
                        <div>
                          <strong>{entry.operation === 'clear' ? 'Cleared preference' : entry.operation === 'restore' ? 'Restored preference' : 'Set preference'}</strong>
                          <span>Generation {entry.generation} · {preferenceCreatedAt(entry.created_at)} · {entry.created_by}</span>
                          <span>{entry.favorite ? 'Favourite' : 'Not a favourite'} · {preferenceRatingLabel(entry.rating)}</span>
                        </div>
                        <button type="button" onclick={() => void restorePreference(entry)} disabled={preferenceState === 'saving'}>Restore</button>
                      </li>
                    {/each}
                  </ol>
                </details>
              {/if}
            {/if}
          </section>
        {/if}

        {#if libraryPreferenceVisible}
          <section class="review-preferences-panel review-library-preferences-panel" aria-labelledby="review-library-preferences-title">
            <div class="review-preferences-heading">
              <div>
                <h3 id="review-library-preferences-title">Library selection</h3>
                <p>This favorite and rating are shared with active members of this library.</p>
              </div>
              {#if libraryPreferenceStatus}<span class="capture-date-generation">Generation {libraryPreferenceStatus.generation}</span>{/if}
            </div>
            {#if libraryPreferenceState === 'loading'}
              <p class="capture-date-status" role="status" aria-live="polite">Loading library selection…</p>
            {:else if libraryPreferenceState === 'error' || libraryPreferenceState === 'conflict'}
              <p class="capture-date-status error" role="alert">{libraryPreferenceMessage} <button type="button" onclick={() => selected && void reloadLibraryPreferenceStatus(selected)}>Reload library selection</button></p>
            {:else if libraryPreferenceStatus}
              <div class="review-preference-controls" aria-label="Library photo preference controls">
                <button
                  class:preference-active={libraryPreferenceStatus.favorite}
                  class="review-favourite-toggle"
                  type="button"
                  aria-pressed={libraryPreferenceStatus.favorite}
                  disabled={libraryPreferenceState === 'saving' || !libraryPreferenceStatus.editable}
                  onclick={() => void saveLibraryPreferenceSnapshot(!libraryPreferenceStatus!.favorite, libraryPreferenceStatus!.rating)}
                >{libraryPreferenceStatus.favorite ? '★ Library favourite' : '☆ Library favourite'}</button>
                <div class="review-rating-control" role="group" aria-label="Library rating">
                  {#each [1, 2, 3, 4, 5] as rating (rating)}
                    <button
                      class:rating-active={libraryPreferenceStatus.rating !== null && rating <= libraryPreferenceStatus.rating}
                      type="button"
                      aria-label={`${rating} ${rating === 1 ? 'library star' : 'library stars'}`}
                      aria-pressed={libraryPreferenceStatus.rating === rating}
                      disabled={libraryPreferenceState === 'saving' || !libraryPreferenceStatus.editable}
                      onclick={() => void saveLibraryPreferenceSnapshot(libraryPreferenceStatus!.favorite, rating as 1 | 2 | 3 | 4 | 5)}
                    >★</button>
                  {/each}
                </div>
                {#if libraryPreferenceStatus.favorite || libraryPreferenceStatus.rating !== null}
                  <button class="secondary-action" type="button" disabled={libraryPreferenceState === 'saving' || !libraryPreferenceStatus.editable} onclick={() => void saveLibraryPreferenceSnapshot(false, null)}>Clear</button>
                {/if}
                {#if libraryPreferenceStatus.rating !== null}
                  <button class="secondary-action" type="button" disabled={libraryPreferenceState === 'saving' || !libraryPreferenceStatus.editable} onclick={() => void saveLibraryPreferenceSnapshot(libraryPreferenceStatus!.favorite, null)}>Clear rating</button>
                {/if}
              </div>
              <p class="review-preference-current" role="status">{libraryPreferenceStatus.favorite ? 'Library favourite' : 'Not a library favourite'} · {preferenceRatingLabel(libraryPreferenceStatus.rating)}</p>
              {#if !libraryPreferenceStatus.editable}<p class="review-preference-current">Your current membership can view this selection but cannot change it.</p>{/if}
              {#if libraryPreferenceMessage}<p class="capture-date-status" role="status" aria-live="polite">{libraryPreferenceMessage}</p>{/if}
              {#if libraryPreferenceStatus.history.length}
                <details class="capture-date-history review-preference-history" open>
                  <summary>Library history ({libraryPreferenceStatus.history.length})</summary>
                  <ol>
                    {#each libraryPreferenceStatus.history as entry (entry.preference_revision_id)}
                      <li>
                        <div>
                          <strong>{entry.operation === 'clear' ? 'Cleared library selection' : entry.operation === 'restore' ? 'Restored library selection' : 'Set library selection'}</strong>
                          <span>Generation {entry.generation} · {preferenceCreatedAt(entry.created_at)} · {entry.created_by}</span>
                          <span>{entry.favorite ? 'Library favourite' : 'Not a library favourite'} · {preferenceRatingLabel(entry.rating)}</span>
                        </div>
                        <button type="button" onclick={() => void restoreLibraryPreference(entry)} disabled={libraryPreferenceState === 'saving' || !libraryPreferenceStatus.editable}>Restore</button>
                      </li>
                    {/each}
                  </ol>
                </details>
              {/if}
            {/if}
          </section>
        {/if}

        {#if sourceMutationVisible}
          <section class="review-preferences-panel source-mutation-panel" aria-labelledby="source-mutation-title">
            <div class="review-preferences-heading">
              <div>
                <h3 id="source-mutation-title">Photo status</h3>
                <p>Move this photo out of ordinary browsing, or bring it back when it is ready to review again.</p>
              </div>
              {#if sourceMutationStatus}<span class="capture-date-generation">Generation {sourceMutationStatus.generation}</span>{/if}
            </div>
            {#if sourceMutationState === 'loading'}
              <p class="capture-date-status" role="status" aria-live="polite">Loading photo status…</p>
            {:else if sourceMutationState === 'error' || sourceMutationState === 'conflict'}
              <p class="capture-date-status error" role="alert">{sourceMutationMessage} <button type="button" onclick={() => selected && void reloadSourceMutationStatus(selected)}>Reload status</button></p>
            {:else if sourceMutationStatus}
              {#if !sourceMutationStatus.editable}
                <p class="capture-date-help">Your current role can review this status but cannot change it.</p>
              {/if}
              <p class="review-preference-current" role="status" aria-live="polite">
                {sourceMutationStatus.lifecycle_state === 'active'
                  ? 'In ordinary browsing'
                  : sourceMutationStatus.lifecycle_state === 'trash_pending'
                    ? 'Move to trash pending'
                    : sourceMutationStatus.lifecycle_state === 'restore_pending'
                      ? 'Restore pending'
                      : 'In trash'}
              </p>
              {#if sourceMutationConfirmation === 'active'}
                <div class="source-mutation-confirmation" aria-labelledby="source-mutation-confirm-title">
                  <strong id="source-mutation-confirm-title">Move this photo to trash?</strong>
                  <p>This photo will leave ordinary browsing. Open Trash to check its status or restore it when available.</p>
                  <div class="capture-date-actions">
                    <button class="secondary-action" type="button" onclick={cancelSourceMutationConfirmation} disabled={sourceMutationState === 'saving'}>Cancel</button>
                    <button class="primary-action" type="button" onclick={() => void commitSourceMutation('trash')} disabled={sourceMutationState === 'saving'}>{sourceMutationState === 'saving' ? 'Moving…' : 'Confirm move to trash'}</button>
                  </div>
                </div>
              {:else if sourceMutationConfirmation === 'trash_pending' || sourceMutationConfirmation === 'trashed' || sourceMutationConfirmation === 'restore_pending'}
                <div class="source-mutation-confirmation" aria-labelledby="source-mutation-restore-title">
                  <strong id="source-mutation-restore-title">Restore this photo?</strong>
                  <p>It will return to ordinary browsing after the restore is accepted.</p>
                  <div class="capture-date-actions">
                    <button class="secondary-action" type="button" onclick={cancelSourceMutationConfirmation} disabled={sourceMutationState === 'saving'}>Cancel</button>
                    <button class="primary-action" type="button" onclick={() => void commitSourceMutation('restore')} disabled={sourceMutationState === 'saving'}>{sourceMutationState === 'saving' ? 'Restoring…' : 'Confirm restore'}</button>
                  </div>
                </div>
              {:else}
                <div class="capture-date-actions">
                  {#if sourceMutationCanTrash}
                    <button class="primary-action" type="button" onclick={() => beginSourceMutationConfirmation('active')}>Move to trash</button>
                  {/if}
                  {#if sourceMutationCanRestore}
                    <button class="secondary-action" type="button" onclick={() => beginSourceMutationConfirmation(sourceMutationStatus!.lifecycle_state)}>Restore</button>
                  {/if}
                </div>
              {/if}
              {#if sourceMutationMessage}<p class="capture-date-status" role="status" aria-live="polite">{sourceMutationMessage}</p>{/if}
              {#if sourceMutationStatus.history.length}
                <details class="capture-date-history">
                  <summary>Status history ({sourceMutationStatus.history.length})</summary>
                  <ol>
                    {#each sourceMutationStatus.history as entry (entry.lifecycle_event_id)}
                      <li>
                        <div>
                          <strong>{entry.operation === 'trash' ? 'Moved to trash' : 'Restored'}</strong>
                          <span>{entry.transition} · {entry.state}</span>
                          <span>{preferenceCreatedAt(entry.created_at)}</span>
                        </div>
                      </li>
                    {/each}
                  </ol>
                </details>
              {/if}
            {/if}
          </section>
        {/if}

        {#if correctionEditable}
          <section class="capture-date-correction" aria-labelledby="capture-date-correction-title">
            <div class="capture-date-correction-heading">
              <div>
                <h3 id="capture-date-correction-title">Review capture date</h3>
                <p>Set an audited date for this photograph. Immutable metadata and previous corrections stay unchanged.</p>
              </div>
              {#if correctionStatus}
                <span class="capture-date-generation">Generation {correctionStatus.generation}</span>
              {/if}
            </div>

            {#if correctionState === 'loading'}
              <p class="capture-date-status" role="status" aria-live="polite">Loading correction history…</p>
            {:else if correctionState === 'error'}
              <p class="capture-date-status error" role="alert">{correctionMessage} <button type="button" onclick={() => void reloadCorrectionStatus(selected)}>Try again</button></p>
            {:else if correctionState === 'conflict'}
              <p class="capture-date-status error" role="alert">{correctionMessage} <button type="button" onclick={() => void reloadCorrectionStatus(selected)}>Reload history</button></p>
            {:else if correctionStatus}
              <form class="capture-date-form" onsubmit={saveCorrection}>
                <div class="capture-date-fields">
                  <label>
                    <span>Local date and time</span>
                    <input
                      bind:value={correctionLocal}
                      type="datetime-local"
                      step="1"
                      required
                      aria-describedby="capture-date-help"
                      disabled={correctionState === 'saving'}
                    />
                  </label>
                  <label>
                    <span>UTC offset</span>
                    <input
                      bind:value={correctionOffset}
                      type="text"
                      inputmode="text"
                      autocomplete="off"
                      placeholder="+02:00"
                      pattern="[+-][0-9]{2}:[0-9]{2}"
                      maxlength="6"
                      required
                      aria-describedby="capture-date-help"
                      disabled={correctionState === 'saving'}
                    />
                  </label>
                </div>
                <p id="capture-date-help" class="capture-date-help">The wall time is not converted using this device’s timezone. Enter the offset that applied at capture, for example +02:00.</p>
                {#if correctionFormError}<p class="capture-date-status error" role="alert">{correctionFormError}</p>{/if}
                {#if correctionMessage}<p class="capture-date-status" role="status" aria-live="polite">{correctionMessage}</p>{/if}
                <div class="capture-date-actions">
                  <button class="primary-action" type="submit" disabled={correctionState === 'saving'}>{correctionState === 'saving' ? 'Saving…' : 'Save correction'}</button>
                  {#if activeCorrection}
                    <button class="secondary-action" type="button" onclick={() => void removeCorrection()} disabled={correctionState === 'saving'}>Remove correction</button>
                  {/if}
                </div>
              </form>

              {#if activeCorrection}
                <p class="capture-date-active" role="status">Active: <strong>{activeCorrection.captured_local}</strong> {activeCorrection.offset_minutes === undefined ? '' : formatUTCOffset(activeCorrection.offset_minutes)} · {activeCorrection.operation === 'restore' ? 'restored' : 'corrected'}</p>
              {:else}
                <p class="capture-date-active" role="status">No correction is active. The catalogue’s immutable facts remain authoritative.</p>
              {/if}

              {#if correctionStatus.history.length}
                <details class="capture-date-history">
                  <summary>Correction history ({correctionStatus.history.length})</summary>
                  <ol>
                    {#each correctionStatus.history as correction (correction.correction_revision_id)}
                      <li>
                        <div>
                          <strong>{correctionOperationLabel(correction.operation)}</strong>
                          <span>Generation {correction.generation} · {correctionCreatedAt(correction.created_at)} · {correction.created_by}</span>
                          {#if correction.captured_local}
                            <span>{correction.captured_local} {correction.offset_minutes === undefined ? '' : formatUTCOffset(correction.offset_minutes)}</span>
                          {/if}
                        </div>
                        {#if correction.operation === 'set' || correction.operation === 'restore'}
                          <button type="button" onclick={() => void restoreCorrection(correction)} disabled={correctionState === 'saving'}>Restore</button>
                        {/if}
                      </li>
                    {/each}
                  </ol>
                </details>
              {/if}
            {/if}
          </section>
        {/if}
        {#if locationEditable}
          <section bind:this={locationPanel} class="location-authority-panel" aria-labelledby="location-authority-title">
            <div class="location-authority-heading">
              <div>
                <h3 id="location-authority-title">Review location and privacy</h3>
                <p>Manage this photograph’s map location without changing its immutable source metadata.</p>
              </div>
              {#if locationStatus}
                <span class="capture-date-generation">Generation {locationStatus.generation}</span>
              {/if}
            </div>

            {#if locationState === 'loading'}
              <p class="capture-date-status" role="status" aria-live="polite">Loading location authority…</p>
            {:else if locationState === 'error'}
              <p class="capture-date-status error" role="alert">{locationMessage} <button bind:this={locationReloadButton} type="button" onclick={() => void reloadLocationStatus(selected, 'save')}>Try again</button></p>
            {:else if locationState === 'conflict'}
              <p class="capture-date-status error" role="alert">{locationMessage} <button bind:this={locationReloadButton} type="button" onclick={() => void reloadLocationStatus(selected, 'save')}>Reload location</button></p>
            {:else if locationStatus}
              <div class="location-authority-facts" aria-label="Current location facts">
                <div><span>Source location</span><strong>{formatLocationPoint(locationStatus.source)}</strong></div>
                <div><span>Manual location</span><strong>{formatLocationPoint(locationStatus.manual)}</strong></div>
                <div><span>Effective location</span><strong>{formatLocationPoint(locationStatus.effective)}</strong></div>
              </div>
              <form class="location-authority-form" onsubmit={saveLocation}>
                <div class="location-authority-fields">
                  <label>
                    <span>Manual latitude</span>
                    <input bind:value={locationLatitude} type="number" min="-90" max="90" step="any" inputmode="decimal" autocomplete="off" disabled={locationState === 'saving'} aria-describedby="location-authority-help" />
                  </label>
                  <label>
                    <span>Manual longitude</span>
                    <input bind:value={locationLongitude} type="number" min="-180" max="180" step="any" inputmode="decimal" autocomplete="off" disabled={locationState === 'saving'} aria-describedby="location-authority-help" />
                  </label>
                  <label>
                    <span>Privacy</span>
                    <select bind:value={locationReleasePolicy} disabled={locationState === 'saving'} aria-describedby="location-authority-help">
                      <option value="exact">Exact location</option>
                      <option value="coarse">Coarse location</option>
                      <option value="hidden">Remove from map</option>
                    </select>
                  </label>
                </div>
                <p id="location-authority-help" class="capture-date-help">Coarse location is derived by the server. Remove from map hides this photograph from Places; it does not erase source facts or history.</p>
                {#if locationFormError}<p class="capture-date-status error" role="alert">{locationFormError}</p>{/if}
                {#if locationMessage}<p class="capture-date-status" role="status" aria-live="polite">{locationMessage}</p>{/if}
                <div class="capture-date-actions">
                  <button bind:this={locationSaveButton} class="primary-action" type="submit" disabled={locationState === 'saving'}>{locationState === 'saving' ? 'Saving…' : 'Save manual location'}</button>
                  <button bind:this={locationSourceButton} class="secondary-action" type="button" onclick={() => void useSourceLocation()} disabled={locationState === 'saving' || (locationStatus.coordinate_mode === 'source' && locationReleasePolicy === locationStatus.release_policy)}>Use source location</button>
                </div>
              </form>
              <p class="capture-date-active" role="status">
                Active: <strong>{locationStatus.coordinate_mode === 'manual' ? 'manual location' : 'source location'}</strong> · {locationPolicyLabel(locationStatus.release_policy)}
              </p>
              {#if locationStatus.history.length}
                <details class="capture-date-history location-authority-history" open>
                  <summary>Location history ({locationStatus.history.length})</summary>
                  <ol>
                    {#each locationStatus.history as entry (entry.authority_revision_id)}
                      <li>
                        <div>
                          <strong>{locationOperationLabel(entry.operation)}</strong>
                          <span>Generation {entry.generation} · {locationCreatedAt(entry.created_at)} · {entry.created_by}</span>
                          <span>{entry.coordinate_mode === 'manual' && entry.manual ? formatLocationPoint(entry.manual) : 'Source location'} · {locationPolicyLabel(entry.release_policy)}</span>
                        </div>
                        <button data-location-restore={entry.authority_revision_id} type="button" onclick={() => void restoreLocation(entry)} disabled={locationState === 'saving'}>Restore</button>
                      </li>
                    {/each}
                  </ol>
                </details>
              {/if}
            {/if}
          </section>
        {/if}
        {#if taxonomyTagsEnabled}
          <section class="review-tags-panel" aria-labelledby="review-tags-title">
            <div class="review-tags-heading">
              <div>
                <h3 id="review-tags-title">Tags</h3>
                <p>Choose accepted taxonomy leaves for this current photograph revision.</p>
              </div>
              {#if userTagStatus}<span class="capture-date-generation">Generation {userTagStatus.generation}</span>{/if}
            </div>
            {#if tagState === 'loading'}
              <p class="capture-date-status" role="status" aria-live="polite">Loading taxonomy and tags…</p>
            {:else if tagState === 'error' || tagState === 'conflict'}
              <p class="capture-date-status error" role="alert">{tagMessage} <button type="button" onclick={() => selected && void reloadTags(selected)}>Reload tags</button></p>
            {:else if taxonomyStatus && userTagStatus}
              {#if !tagEditable}<p class="capture-date-help">Your current role can review tags but cannot edit them.</p>{/if}
              <form class="review-tags-form" onsubmit={saveTags}>
                {#each taxonomyRoots as root (root.id)}
                  {@const rootLeaves = taxonomyLeaves.filter((node) => rootFor(node)?.id === root.id)}
                  <fieldset>
                    <legend>{root.label} <span>{root.cardinality === 'single' ? 'Choose one' : 'Choose any'}</span></legend>
                    {#if root.cardinality === 'single'}
                      <button class="review-tag-clear" type="button" onclick={() => clearFacet(root.id)} disabled={!tagEditable || tagState === 'saving'}>Clear {root.label} selection</button>
                    {/if}
                    <div class="review-tag-options">
                      {#each rootLeaves as node (node.id)}
                        <label class:deprecated={node.deprecated}>
                          <input
                            type={root.cardinality === 'single' ? 'radio' : 'checkbox'}
                            name={`tag-facet-${root.id}`}
                            checked={selectedTag(node.id)}
                            disabled={!tagEditable || (node.deprecated && !selectedTag(node.id)) || tagState === 'saving'}
                            onchange={() => toggleTag(node)}
                          />
                          <span>{displayPath(node)}</span>
                          {#if node.deprecated}<small>Deprecated · selected only</small>{/if}
                        </label>
                      {/each}
                      {#each legacyTagsForRoot(root.id) as tag (tag.node_id)}
                        <label class="legacy-tag">
                          <input
                            type="checkbox"
                            checked={selectedTag(tag.node_id)}
                            disabled={!tagEditable || tagState === 'saving'}
                            onchange={() => removeLegacyTag(tag.node_id)}
                          />
                          <span>{tag.path}</span>
                          <small>{tag.deprecated ? 'Deprecated · remove only' : 'Legacy selection · remove only'}</small>
                        </label>
                      {/each}
                    </div>
                  </fieldset>
                {/each}
                {#if tagMessage}<p class="capture-date-status" role="status" aria-live="polite">{tagMessage}</p>{/if}
                {#if tagEditable}<button class="primary-action" type="submit" disabled={tagState === 'saving'}>{tagState === 'saving' ? 'Saving tags…' : 'Save tags'}</button>{/if}
              </form>
              {#if userTagStatus.history.length}
                <details class="capture-date-history review-tag-history">
                  <summary>Tag history ({userTagStatus.history.length})</summary>
                  <ol>
                    {#each userTagStatus.history as entry (entry.generation)}
                      <li><div><strong>{entry.operation === 'restore' ? 'Restored tags' : 'Set tags'}</strong><span>Generation {entry.generation} · {entry.created_by} · {entry.node_ids.length} selected</span></div>{#if tagEditable}<button type="button" onclick={() => void restoreTags(entry)} disabled={tagState === 'saving'}>Restore</button>{/if}</li>
                    {/each}
                  </ol>
                </details>
              {/if}
            {/if}
          </section>
        {/if}
        {#if albumsEnabled}
          <section class="review-albums-panel" aria-labelledby="review-albums-title">
            <div class="review-albums-heading">
              <div>
                <h3 id="review-albums-title">Albums</h3>
                <p>Membership is for this logical asset; commands are fenced to its current revision.</p>
              </div>
            </div>
            {#if albumState === 'loading'}
              <p class="capture-date-status" role="status" aria-live="polite">Loading album membership…</p>
            {:else if albumState === 'error' || albumState === 'conflict'}
              <p class="capture-date-status error" role="alert">{albumMessage} <button type="button" onclick={() => selected && void reloadAlbumMemberships(selected)}>Reload albums</button></p>
            {:else}
              {#if !albumCanWrite(selected)}<p class="capture-date-help">Your current role can view album membership but cannot change it.</p>{/if}
              <div class="review-album-list">
                {#each albumCatalog as album (album.id)}
                  <div class="review-album-row">
                    <span><strong>{album.name}</strong><small>{album.archived ? 'Archived' : 'Active'}{albumCoversEnabled && album.cover ? ` · Cover: ${album.cover.filename}` : ''}</small></span>
                    {#if albumIsMember(album.id)}
                      <button type="button" onclick={() => void changeAlbumMembership(album, 'remove')} disabled={!albumCanWrite(selected) || albumState === 'saving'}>{albumState === 'saving' ? 'Saving…' : 'Remove'}</button>
                    {:else if !album.archived}
                      <button type="button" onclick={() => void changeAlbumMembership(album, 'add')} disabled={!albumCanWrite(selected) || albumState === 'saving'}>{albumState === 'saving' ? 'Saving…' : 'Add'}</button>
                    {/if}
                    {#if albumCoversEnabled && albumIsMember(album.id) && !album.archived && albumCanWrite(selected)}
                      {#if albumCoverIsSelected(album, selected)}
                        <button type="button" aria-label={`Clear cover for ${album.name}`} onclick={() => void changeAlbumCover(album, 'clear_cover')} disabled={albumState === 'saving'}>{albumState === 'saving' ? 'Saving…' : 'Clear cover'}</button>
                      {:else}
                        <button type="button" aria-label={`Set current photograph as cover for ${album.name}`} onclick={() => void changeAlbumCover(album, 'set_cover')} disabled={albumState === 'saving'}>{albumState === 'saving' ? 'Saving…' : 'Set cover'}</button>
                      {/if}
                    {/if}
                    {#if albumCaptionsEnabled && albumHasMember(album.id)}
                      <button type="button" aria-expanded={captionAlbumID === album.id} aria-controls={`album-caption-${album.id}`} onclick={() => toggleAlbumCaption(album)}>{captionAlbumID === album.id ? 'Close caption' : 'View caption'}</button>
                    {/if}
                  </div>
                  {#if albumCaptionsEnabled && captionAlbumID === album.id}
                    <div id={`album-caption-${album.id}`} class="review-album-caption-panel">
                      {#if captionState === 'loading'}
                        <p class="capture-date-status" role="status" aria-live="polite">Loading caption history…</p>
                      {:else if captionState === 'error' || captionState === 'conflict'}
                        <p class="capture-date-status error" role="alert">{captionMessage} <button type="button" onclick={() => selected && void loadCaptionStatus(album.id, selected)}>Reload caption</button></p>
                      {:else if captionStatus}
                        {#if captionCanWrite(album, selected)}
                          <form class="review-album-caption-form" onsubmit={saveAlbumCaption}>
                            <label><span>Caption for this album member</span><textarea bind:value={captionDraft} rows="3" aria-label={`Caption for ${album.name}`} disabled={captionState === 'saving'} placeholder="Add a short plain-text caption…"></textarea></label>
                            <div class="review-album-caption-actions">
                              <button class="primary-action" type="submit" disabled={captionState === 'saving' || !captionDraft.trim()}>{captionState === 'saving' ? 'Saving…' : 'Save caption'}</button>
                              {#if captionStatus.caption}<button class="secondary-action" type="button" onclick={() => void clearAlbumCaption()} disabled={captionState === 'saving'}>Clear caption</button>{/if}
                            </div>
                          </form>
                        {:else}
                          <p class="capture-date-help">Your current role can view this caption but cannot edit it.</p>
                          {#if captionStatus.caption}<p class="review-album-caption-text">{captionStatus.caption}</p>{:else}<p class="capture-date-help">No caption has been set.</p>{/if}
                        {/if}
                        {#if captionMessage}<p class="capture-date-status" role="status" aria-live="polite">{captionMessage}</p>{/if}
                        {#if captionStatus.history.length}
                          <details class="capture-date-history review-album-caption-history">
                            <summary>Caption history ({captionStatus.history.length})</summary>
                            <ol>
                              {#each captionStatus.history as entry (entry.revision_id)}
                                <li><div><strong>{entry.operation === 'set_caption' ? 'Set caption' : entry.operation === 'clear_caption' ? 'Cleared caption' : 'Restored caption'}</strong><span>Generation {entry.generation} · {entry.created_by}{#if entry.caption} · {entry.caption}{/if}</span></div>{#if captionCanWrite(album, selected)}<button type="button" onclick={() => void restoreAlbumCaption(entry)} disabled={captionState === 'saving'}>Restore</button>{/if}</li>
                              {/each}
                            </ol>
                          </details>
                        {/if}
                      {/if}
                    </div>
                  {/if}
                {/each}
                {#each assetAlbums as membership (membership.album_id)}
                  {#if !albumCatalog.some((album) => album.id === membership.album_id)}
                    <div class="review-album-row unavailable"><span><strong>{membership.name || 'Unavailable album'}</strong><small>{membership.archived ? 'Archived or unavailable' : 'Unavailable'}</small></span>{#if !membership.archived}<button type="button" onclick={() => void changeAlbumMembership(membership, 'remove')} disabled={!albumCanWrite(selected) || albumState === 'saving'}>Remove</button>{/if}</div>
                  {/if}
                {/each}
                {#if !albumCatalog.length && !assetAlbums.length}<p class="capture-date-help">No active albums are available in this library.</p>{/if}
              </div>
              {#if albumMessage}<p class="capture-date-status" role="status" aria-live="polite">{albumMessage}</p>{/if}
            {/if}
          </section>
        {/if}

        </div>
      </header>

      <div class="review-stage-shell">
      <!-- The full preview stage is a keyboard-scrollable viewport. -->
      <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
      <div
        bind:this={ordinaryFullscreenStage}
        class="lightbox-image review-image"
        class:review-image-full-preview={reviewDisplayMode === 'full'}
        class:ordinary-touch-navigation={reviewDisplayMode === 'fit' && deepZoomState !== 'ready' && !ordinaryFullscreenActive && !ordinaryFullscreenRequestPending}
        class:ordinary-fullscreen-active={ordinaryFullscreenActive}
        role="group"
        aria-label={reviewDisplayMode === 'full' ? 'Photograph preview, zoomed; drag or use arrow keys to pan' : 'Photograph preview'}
        tabindex={reviewDisplayMode === 'full' ? 0 : undefined}
        onpointerdown={handleReviewTouchStart}
        onpointermove={handleReviewTouchMove}
        onpointerup={handleReviewTouchEnd}
        onpointercancel={handleReviewTouchCancel}
      >
        {#if deepZoomState === 'ready' && deepZoomInfo && deepZoomInfo.asset_id === selected.asset_id && deepZoomInfo.revision_id === selected.revision_id}
          <div class="deep-zoom-stage">
            <DeepZoomViewer
              info={deepZoomInfo}
              assetID={selected.asset_id}
              revisionID={selected.revision_id}
              initialPoint={originalPixelPoint}
              initialZoom={originalImageZoom}
              onerror={handleDeepZoomViewerError}
              onexit={returnToPreview}
            />
          </div>
        {:else}
          <div class="ordinary-preview-content" class:ordinary-preview-content-full={reviewDisplayMode === 'full'}>
            {#if ordinaryFullscreenActive && ordinaryFullscreenDerivative}
              <DerivativeRendition
                derivatives={[ordinaryFullscreenDerivative]}
                formats={[ordinaryFullscreenDerivative.format]}
                alt={photoName(selected)}
                decoding="async"
                onimageerror={handleImageError}
              />
            {:else if selectedRenditions?.derivatives.length}
              <DerivativeRendition
                derivatives={selectedRenditions.derivatives}
                formats={selectedRenditions.formats}
                alt={photoName(selected)}
                decoding="async"
                excludedFormats={failedFormats}
                objectURLOverrides={bytePrefetchObjectURLs}
                onimageerror={handleImageError}
              />
            {:else}
              <span role="status">{previewState === 'error' ? 'A compatible preview is unavailable.' : 'Preparing a compatible preview…'}</span>
            {/if}
          </div>
          {#if ordinaryFullscreenActive}
            <button
              bind:this={ordinaryFullscreenExitTrigger}
              class="ordinary-fullscreen-exit"
              type="button"
              aria-label="Exit full screen"
              onclick={() => void exitOrdinaryFullscreen()}
            >Exit full screen</button>
          {/if}
          {#if previewMessage}
            <span class:error={previewState === 'error'} class="lightbox-progress" aria-live="polite">{previewMessage}</span>
          {/if}
          {#if ordinaryFullscreenMessage}
            <section class:ordinary-fullscreen-error={ordinaryFullscreenState === 'error' || ordinaryFullscreenState === 'unavailable'} class="ordinary-fullscreen-status" role="status" aria-live="polite">
              <span>{ordinaryFullscreenMessage}</span>
              {#if ordinaryFullscreenActive && ordinaryFullscreenState === 'error'}
                <button type="button" onclick={retryOrdinaryFullscreenPreview}>Retry larger preview</button>
              {/if}
            </section>
          {/if}

        {/if}
      </div>

          {#if deepZoomState === 'preparing' || deepZoomState === 'polling'}
            <section class="deep-zoom-status" role="status" aria-live="polite">
              <strong>Original pixels</strong>
              <span>{deepZoomMessage}</span>
            </section>
          {:else if deepZoomState === 'error'}
            <section class="deep-zoom-status error" role="alert">
              <strong>Original pixels unavailable</strong>
              <span>{deepZoomMessage}</span>
              <button bind:this={deepZoomErrorTrigger} type="button" data-deep-zoom-trigger="stage" onclick={(event) => void showOriginalPixels(event)}>Try again</button>
            </section>
          {/if}
      {#if deepZoomState !== 'ready' && !ordinaryFullscreenActive}
        <div class="review-zoom-controls" role="group" aria-label="Zoom controls">
          <button type="button" aria-label="Zoom out" title="Zoom out" disabled={reviewDisplayMode === 'fit' || ordinaryFullscreenActive || ordinaryFullscreenRequestPending} onclick={() => void previewInteractions?.zoom(1 / 1.5)}><ActionIcon name="minus" /></button>
          <button type="button" aria-label="Fit photograph" title="Fit photograph" disabled={ordinaryFullscreenActive || ordinaryFullscreenRequestPending} onclick={() => setReviewDisplayMode('fit')}>Fit</button>
          <button type="button" aria-label="Zoom in" title="Zoom in" disabled={!selectedRenditions?.derivatives.length || ordinaryFullscreenActive || ordinaryFullscreenRequestPending} onclick={() => void zoomPreparedPreview()}><ActionIcon name="plus" /></button>
          <button bind:this={deepZoomStageTrigger} type="button" data-deep-zoom-trigger="stage"
            aria-label="Zoom to original pixels" title="100% — original pixels" disabled={!csrfToken || deepZoomOwnsStage}
            onclick={(event) => void showOriginalPixels(event)}>100%</button>
        </div>
      {/if}
      </div>

      <ReviewFilmstrip
        {items}
        {selectedIndex}
        {thumbnailLabel}
        position={filmstripPosition}
        sideAvailable={sideFilmstripAvailable}
        onselect={selectIndex}
      />
    </div>
  </dialog>
{/if}

<style>
  :global(html:has(dialog.review-workspace[open])),
  :global(body:has(dialog.review-workspace[open])) { overflow: hidden; overscroll-behavior: none; }
  .review-stage-shell { position: relative; min-width: 0; min-height: 0; overflow: hidden; }
  .review-image { width: 100%; height: 100%; padding: 0; }
  .review-zoom-controls { position: absolute; top: 12px; right: 12px; z-index: 2; display: flex; align-items: center; gap: 6px; }
  .review-zoom-controls button { display: grid; place-items: center; min-width: 40px; min-height: 40px; padding: 0 10px; border: 1px solid rgba(255, 255, 255, .16); border-radius: 8px; color: #fff; background: rgba(19, 17, 21, .82); font: inherit; font-size: 11px; cursor: pointer; }
  .review-zoom-controls button:disabled { opacity: .4; cursor: default; }
  .filmstrip-position-options { display: flex; align-items: center; gap: 8px; }
  .filmstrip-position-options span { margin-right: auto; }
  .filmstrip-position-options button[aria-pressed="true"] { color: var(--purple-deep); background: var(--purple-soft); }
  .ordinary-preview-content { cursor: zoom-in; }
  .ordinary-preview-content-full { cursor: grab; }
  .review-image:global(.panning) .ordinary-preview-content-full { cursor: grabbing; }
  @media (max-width: 680px) { .review-zoom-controls button { min-width: 44px; min-height: 44px; } }
  .review-workspace { padding: 0; height: 100dvh; overflow: clip; }

  .review-workspace-panel {
    overflow: clip;
    border: 0;
    border-radius: 0;
    grid-template-rows: auto minmax(0, 1fr) auto;
  }

  .review-workspace-panel.review-filmstrip-side {
    grid-template-columns: minmax(0, 1fr) minmax(118px, 172px);
    grid-template-rows: auto minmax(0, 1fr);
  }

  .review-workspace-panel.review-filmstrip-side > header {
    grid-column: 1 / -1;
    grid-row: 1;
  }

  .review-workspace-panel.review-filmstrip-side > .review-stage-shell {
    grid-column: 1;
    grid-row: 2;
  }

  .review-workspace-panel.review-filmstrip-side > :global(.review-filmstrip-shell) {
    grid-column: 2;
    grid-row: 2;
    min-height: 0;
  }

  .review-workspace-panel > header {
    align-items: flex-start;
    flex-wrap: wrap;
    min-height: 0;
  }

  .review-popover {
    position: fixed;
    inset: 84px 24px auto auto;
    width: min(420px, calc(100vw - 32px));
    max-height: calc(100dvh - 116px);
    margin: 0;
    padding: 16px;
    overflow: auto;
    overscroll-behavior: contain;
    border: 1px solid var(--line-strong);
    border-radius: 14px;
    color: var(--ink);
    background: var(--paper-raised);
    box-shadow: 0 12px 42px rgba(0, 0, 0, 0.2);
  }
  .review-popover:popover-open { display: grid; gap: 12px; }
  #review-details-panel { overflow-x: hidden; }
  .review-popover > * { min-width: 0; }
  .review-popover-heading { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
  .review-popover-heading h3 { margin: 0; font: inherit; font-weight: 750; }
  .review-popover button {
    min-height: 40px;
    padding: 8px 12px;
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink);
    background: var(--paper);
    font: inherit;
    font-size: 12px;
    cursor: pointer;
  }
  .review-popover button:disabled { opacity: 0.5; cursor: not-allowed; }
  .review-popover button:focus-visible { outline: 2px solid var(--purple); outline-offset: 2px; }
  .review-popover-heading button { display: grid; place-items: center; width: 40px; padding: 0; }

  .review-workspace-panel > header > div:first-child {
    min-width: 0;
  }

  .review-workspace-panel h2 {
    overflow: hidden;
    margin: 0;
    color: var(--ink);
    font: inherit;
    font-size: 12px;
    font-weight: 700;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .review-position {
    margin: 2px 0 0;
    color: var(--ink-muted);
    font-size: 10px;
    font-weight: 700;
  }

  .review-context {
    max-width: 52ch;
    margin: 4px 0 0;
    color: var(--ink-faint);
    font-size: 10px;
    line-height: 1.35;
  }

  .review-actions {
    flex-wrap: wrap;
    justify-content: flex-end;
  }

  .review-actions > button {
    min-width: auto;
    width: 40px;
    height: 40px;
    padding: 0;
    font-size: 11px;
    font-weight: 700;
  }

  .review-upload-entry { white-space: nowrap; }

  .review-actions > button[disabled] {
    cursor: not-allowed;
    opacity: 0.48;
  }

  .review-pregeneration-toggle[aria-pressed="true"] {
    border-color: color-mix(in srgb, var(--purple) 45%, var(--line-strong));
    color: var(--purple-deep);
    background: var(--purple-soft);
  }

  .review-display-mode-controls {
    display: inline-flex;
    align-items: center;
    min-width: 0;
    padding: 2px;
    border: 1px solid var(--line);
    border-radius: 10px;
    background: var(--paper);
    gap: 3px;
  }

  .review-display-mode-controls button {
    display: grid;
    min-width: auto;
    min-height: 32px;
    padding-inline: 8px;
    border: 0;
    border-radius: 7px;
    color: var(--ink-soft);
    background: transparent;
    cursor: pointer;
    font: inherit;
    font-size: 10px;
    font-weight: 700;
    place-items: center;
  }

  .review-display-mode-controls button.active,
  .review-display-mode-controls button[aria-pressed="true"] {
    border-color: color-mix(in srgb, var(--purple) 45%, var(--line-strong));
    color: var(--purple-deep);
    background: var(--purple-soft);
  }

  .review-display-mode-controls button:disabled {
    cursor: not-allowed;
    opacity: 0.48;
  }

  .review-display-mode-help {
    flex: 1 0 100%;
    margin: 0;
    color: var(--ink-muted);
    font-size: 10px;
    line-height: 1.45;
  }

  .review-pregeneration-help {
    flex: 1 0 100%;
    margin: 0;
    color: var(--ink-muted);
    font-size: 10px;
    line-height: 1.45;
  }

  .review-preferences-panel {
    display: grid;
    flex: 1 0 100%;
    gap: 9px;
    margin: 4px 0 0;
    padding: 12px;
    border: 1px solid var(--line-strong);
    border-radius: 11px;
    color: var(--ink-soft);
    background: color-mix(in srgb, var(--paper) 86%, var(--purple-soft));
    font-size: 11px;
    line-height: 1.45;
  }

  .review-preferences-heading {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 10px;
  }

  .review-preferences-heading h3,
  .review-preferences-heading p {
    margin: 0;
  }

  .review-preferences-heading h3 {
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
  }

  .review-preferences-heading p,
  .review-preference-current {
    color: var(--ink-muted);
    font-size: 10px;
  }

  .review-preference-controls {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 8px;
  }

  .review-favourite-toggle,
  .review-rating-control button {
    min-height: 31px;
    padding: 0 9px;
    border: 1px solid var(--line-strong);
    border-radius: 7px;
    color: var(--ink-soft);
    background: var(--paper-raised);
    font-size: 11px;
    font-weight: 750;
  }

  .review-favourite-toggle.preference-active,
  .review-rating-control button.rating-active {
    border-color: color-mix(in srgb, var(--purple) 45%, var(--line-strong));
    color: var(--purple-deep);
    background: var(--purple-soft);
  }

  .review-favourite-toggle:disabled,
  .review-rating-control button:disabled {
    cursor: not-allowed;
    opacity: 0.48;
  }

  .review-rating-control {
    display: inline-flex;
    gap: 3px;
  }

  .review-rating-control button {
    width: 31px;
    padding: 0;
    color: var(--ink-faint);
  }

  .review-preference-current {
    margin: 0;
  }

  .review-preference-history {
    margin-top: 0;
  }

  .source-mutation-confirmation {
    display: grid;
    gap: 7px;
    padding: 9px;
    border: 1px solid color-mix(in srgb, var(--danger, #8b3d36) 36%, var(--line-strong));
    border-radius: 8px;
    background: color-mix(in srgb, var(--paper) 90%, var(--danger, #8b3d36));
  }

  .source-mutation-confirmation p {
    margin: 0;
    color: var(--ink-muted);
    font-size: 10px;
  }

  .capture-date-correction {
    display: grid;
    flex: 1 0 100%;
    gap: 10px;
    margin: 4px 0 0;
    padding: 12px;
    border: 1px solid var(--line-strong);
    border-radius: 11px;
    color: var(--ink-soft);
    background: color-mix(in srgb, var(--paper) 86%, var(--purple-soft));
    font-size: 11px;
    line-height: 1.45;
  }

  .review-tags-panel {
    display: grid;
    flex: 1 0 100%;
    gap: 10px;
    margin: 4px 0 0;
    padding: 12px;
    border: 1px solid var(--line-strong);
    border-radius: 11px;
    color: var(--ink-soft);
    background: color-mix(in srgb, var(--paper) 86%, var(--purple-soft));
    font-size: 11px;
    line-height: 1.45;
  }

  .location-authority-panel {
    display: grid;
    flex: 1 0 100%;
    gap: 10px;
    margin: 4px 0 0;
    padding: 12px;
    border: 1px solid var(--line-strong);
    border-radius: 11px;
    color: var(--ink-soft);
    background: color-mix(in srgb, var(--paper) 86%, var(--purple-soft));
    font-size: 11px;
    line-height: 1.45;
  }

  .location-authority-panel h3,
  .location-authority-panel p {
    margin: 0;
  }

  .location-authority-heading {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 12px;
  }

  .location-authority-heading h3 {
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
  }

  .location-authority-heading p {
    color: var(--ink-muted);
    font-size: 10px;
  }

  .location-authority-facts {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 7px;
  }

  .location-authority-facts > div {
    display: grid;
    gap: 3px;
    min-width: 0;
    padding: 7px;
    border: 1px solid var(--line);
    border-radius: 7px;
    background: var(--paper);
  }

  .location-authority-facts span {
    color: var(--ink-muted);
    font-size: 9px;
  }

  .location-authority-facts strong {
    overflow-wrap: anywhere;
    color: var(--ink);
    font-size: 10px;
  }

  .location-authority-form {
    display: grid;
    gap: 9px;
  }

  .location-authority-fields {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 9px;
  }

  .location-authority-fields label {
    display: grid;
    gap: 5px;
    color: var(--ink-soft);
    font-size: 10px;
    font-weight: 750;
  }

  .location-authority-fields input,
  .location-authority-fields select {
    box-sizing: border-box;
    width: 100%;
    min-height: 34px;
    padding: 0 8px;
    border: 1px solid var(--line-strong);
    border-radius: 7px;
    color: var(--ink);
    background: var(--paper);
    outline: 0;
    font: inherit;
  }

  .location-authority-fields input:focus,
  .location-authority-fields select:focus {
    border-color: var(--purple);
    box-shadow: 0 0 0 3px rgba(112, 80, 125, 0.14);
  }

  .location-authority-history ol {
    max-height: 280px;
    overflow: auto;
  }

  .review-albums-panel {
    display: grid;
    flex: 1 0 100%;
    gap: 10px;
    margin: 4px 0 0;
    padding: 12px;
    border: 1px solid var(--line-strong);
    border-radius: 11px;
    color: var(--ink-soft);
    background: color-mix(in srgb, var(--paper) 86%, var(--purple-soft));
    font-size: 11px;
    line-height: 1.45;
  }

  .review-albums-heading h3, .review-albums-heading p { margin: 0; }
  .review-albums-heading h3 { color: var(--ink); font-size: 12px; font-weight: 800; }
  .review-albums-heading p { color: var(--ink-muted); font-size: 10px; }
  .review-album-list { display: grid; gap: 5px; }
  .review-album-row { display: flex; align-items: center; justify-content: space-between; gap: 10px; min-height: 30px; padding: 4px 6px; border: 1px solid var(--line); border-radius: 6px; }
  .review-album-row > span { display: grid; min-width: 0; gap: 2px; }
  .review-album-row strong { overflow: hidden; color: var(--ink-soft); text-overflow: ellipsis; white-space: nowrap; }
  .review-album-row small { color: var(--ink-muted); font-size: 9px; }
  .review-album-row button { flex: none; min-height: 25px; padding: 0 8px; font-size: 9px; }
  .review-album-caption-panel { display: grid; gap: 7px; margin: -2px 0 4px; padding: 8px; border: 1px solid var(--line); border-radius: 6px; background: var(--paper); }
  .review-album-caption-form, .review-album-caption-form label { display: grid; gap: 5px; }
  .review-album-caption-form label > span { color: var(--ink-muted); font-size: 9px; font-weight: 750; }
  .review-album-caption-form textarea { width: 100%; box-sizing: border-box; resize: vertical; padding: 6px; border: 1px solid var(--line-strong); border-radius: 5px; color: var(--ink); background: var(--paper); font: inherit; font-size: 10px; }
  .review-album-caption-actions { display: flex; flex-wrap: wrap; gap: 5px; }
  .review-album-caption-actions button { min-height: 26px; padding: 0 8px; font-size: 9px; }
  .review-album-caption-text { margin: 0; color: var(--ink); font-size: 11px; white-space: pre-wrap; overflow-wrap: anywhere; }
  .review-album-row.unavailable { border-style: dashed; }

  .review-tags-heading { display: flex; align-items: start; justify-content: space-between; gap: 12px; }
  .review-tags-heading h3, .review-tags-heading p { margin: 0; }
  .review-tags-heading h3 { color: var(--ink); font-size: 12px; font-weight: 800; }
  .review-tags-heading p { color: var(--ink-muted); font-size: 10px; }
  .review-tags-form { display: grid; gap: 9px; }
  .review-tags-form fieldset { display: grid; gap: 6px; margin: 0; padding: 8px; border: 1px solid var(--line); border-radius: 8px; }
  .review-tags-form legend { padding: 0 4px; color: var(--ink); font-size: 10px; font-weight: 800; }
  .review-tags-form legend span { color: var(--ink-muted); font-weight: 500; }
  .review-tag-options { display: grid; grid-template-columns: repeat(auto-fit, minmax(145px, 1fr)); gap: 5px; }
  .review-tag-options label { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 6px; align-items: center; min-height: 27px; padding: 4px 5px; border-radius: 5px; color: var(--ink-soft); font-size: 10px; }
  .review-tag-options label:hover, .review-tag-options label:focus-within { background: var(--purple-soft); }
  .review-tag-options label.deprecated { opacity: .72; }
  .review-tag-options label small { grid-column: 2; color: var(--ink-muted); font-size: 9px; }
  .review-tag-options label.legacy-tag { border: 1px dashed var(--line-strong); }
  .review-tag-clear { justify-self: start; min-height: 25px; padding: 0 7px; color: var(--ink-muted); background: transparent; font: inherit; font-size: 9px; text-decoration: underline; }
  .review-tags-form > button { justify-self: start; min-height: 31px; padding: 0 11px; font-size: 10px; }
  .review-tag-history { margin-top: 0; }

  .capture-date-correction h3,
  .capture-date-correction p {
    margin: 0;
  }

  .capture-date-correction-heading {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 12px;
  }

  .capture-date-correction-heading h3 {
    color: var(--ink);
    font-size: 12px;
    font-weight: 800;
  }

  .capture-date-correction-heading p,
  .capture-date-help,
  .capture-date-active {
    color: var(--ink-muted);
    font-size: 10px;
  }

  .capture-date-generation {
    flex: none;
    color: var(--purple-deep);
    font-size: 10px;
    font-weight: 800;
  }

  .capture-date-form,
  .capture-date-fields {
    display: grid;
    gap: 9px;
  }

  .capture-date-fields {
    grid-template-columns: minmax(0, 1fr);
  }

  .capture-date-fields label {
    display: grid;
    gap: 5px;
    color: var(--ink-soft);
    font-size: 10px;
    font-weight: 750;
  }

  .capture-date-fields input {
    min-width: 0;
    width: 100%;
    min-height: 34px;
    padding: 0 8px;
    border: 1px solid var(--line-strong);
    border-radius: 7px;
    color: var(--ink);
    background: var(--paper);
    outline: 0;
    font: inherit;
  }

  .capture-date-fields input:focus {
    border-color: var(--purple);
    box-shadow: 0 0 0 3px rgba(112, 80, 125, 0.14);
  }

  .capture-date-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  .capture-date-actions button,
  .capture-date-history button {
    min-height: 32px;
    padding: 0 10px;
    font-size: 10px;
  }

  .capture-date-status {
    color: var(--ink-soft);
  }

  .capture-date-status.error {
    color: var(--danger, #8b3d36);
  }

  .capture-date-status button {
    margin-left: 4px;
    color: inherit;
    text-decoration: underline;
  }

  .capture-date-history {
    border-top: 1px solid var(--line);
    padding-top: 8px;
  }

  .capture-date-history summary {
    cursor: pointer;
    color: var(--ink);
    font-weight: 750;
  }

  .capture-date-history ol {
    display: grid;
    gap: 7px;
    margin: 8px 0 0;
    padding: 0;
    list-style: none;
  }

  .capture-date-history li {
    display: flex;
    align-items: start;
    justify-content: space-between;
    gap: 9px;
    padding-top: 7px;
    border-top: 1px solid var(--line);
  }

  .capture-date-history li > div {
    display: grid;
    gap: 2px;
    min-width: 0;
  }

  .capture-date-history li span {
    overflow-wrap: anywhere;
    color: var(--ink-muted);
    font-size: 10px;
  }

  .deep-zoom-cache-confirmation,
  .deep-zoom-cache-status {
    display: grid;
    flex: 1 0 100%;
    gap: 8px;
    margin: 0;
    padding: 10px 12px;
    border: 1px solid var(--line);
    border-radius: 10px;
    color: var(--ink-soft);
    background: var(--paper);
    font-size: 11px;
    line-height: 1.45;
  }

  .deep-zoom-cache-confirmation h3,
  .deep-zoom-cache-confirmation p {
    margin: 0;
  }

  .deep-zoom-cache-confirmation h3 {
    color: var(--ink);
    font: inherit;
    font-weight: 800;
  }

  .deep-zoom-cache-confirmation > div,
  .deep-zoom-cache-status.error {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }

  .deep-zoom-cache-confirmation button,
  .deep-zoom-cache-status button {
    min-height: 30px;
    padding: 0 10px;
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink-soft);
    background: var(--paper-raised);
    cursor: pointer;
    font: inherit;
    font-size: 10px;
    font-weight: 800;
  }

  .deep-zoom-cache-confirmation .deep-zoom-cache-confirm {
    color: var(--paper);
    border-color: var(--purple-deep);
    background: var(--purple-deep);
  }

  .deep-zoom-cache-status.error {
    border-color: color-mix(in srgb, var(--danger, #b44949) 56%, var(--line));
  }

  #review-download-panel button {
    width: 100%;
    padding: 10px 11px;
    border: 0;
    border-radius: 8px;
    color: var(--ink-soft);
    background: transparent;
    cursor: pointer;
    font: inherit;
    font-size: 10px;
    font-weight: 800;
    text-align: left;
  }

  #review-download-panel button:hover,
  #review-download-panel button:focus-visible {
    color: var(--purple-deep);
    background: var(--purple-soft);
  }

  .original-file-confirmation {
    display: grid;
    gap: 8px;
    padding: 10px;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: var(--paper-raised);
  }

  .original-file-confirmation p {
    margin: 0;
    color: var(--ink-muted);
    font-size: 11px;
    line-height: 1.4;
  }

  .original-file-confirmation p:first-child {
    color: var(--ink);
  }

  .original-file-confirmation dl {
    display: grid;
    gap: 4px;
    margin: 0;
    color: var(--ink-muted);
    font-size: 11px;
  }

  .original-file-confirmation dl > div {
    display: flex;
    justify-content: space-between;
    gap: 12px;
  }

  .original-file-confirmation dt,
  .original-file-confirmation dd {
    margin: 0;
  }

  .original-file-confirmation dd {
    color: var(--ink);
    text-align: right;
  }

  .original-file-error {
    margin: 0;
    color: var(--danger, #b44949);
    font-size: 11px;
  }

  .derived-downloads {
    display: grid;
    gap: 8px;
    padding: 10px;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: var(--paper-raised);
  }

  .derived-downloads h3,
  .derived-downloads p {
    margin: 0;
  }

  .derived-downloads h3 {
    color: var(--ink);
    font-size: 11px;
  }

  .derived-downloads p,
  .derived-downloads label {
    color: var(--ink-muted);
    font-size: 10px;
  }

  .derived-download-purpose {
    display: flex;
    flex-wrap: wrap;
    gap: 5px;
  }

  #review-download-panel .derived-download-purpose button,
  #review-download-panel .derived-downloads > button {
    width: auto;
  }

  .derived-download-purpose button[aria-pressed="true"] {
    color: var(--purple-deep);
    background: var(--purple-soft);
  }

  .derived-downloads label {
    display: grid;
    gap: 4px;
    font-weight: 700;
  }

  .derived-downloads select {
    min-height: 29px;
    padding: 0 7px;
    border: 1px solid var(--line-strong);
    border-radius: 6px;
    color: var(--ink);
    background: var(--paper);
    font: inherit;
  }

  .deep-zoom-stage {
    width: 100%;
    height: 100%;
    min-height: 0;
  }

  .review-image.ordinary-touch-navigation {
    touch-action: none;
  }

  .review-image-full-preview {
    scrollbar-width: none;
    display: block;
    overflow: auto;
    place-items: initial;
    touch-action: none;
  }

  .review-image-full-preview::-webkit-scrollbar { display: none; }

  .ordinary-preview-content {
    position: relative;
    display: block;
    width: 100%;
    min-width: 0;
    height: 100%;
    min-height: 0;
    overflow: hidden;
  }

  .ordinary-preview-content :global(picture) {
    position: absolute;
    inset: 0;
    display: block;
  }

  .ordinary-preview-content :global(img) {
    position: absolute;
    inset: 0;
    width: 100%;
    max-width: 100%;
    height: 100%;
    max-height: 100%;
    object-fit: contain;
  }

  .review-image-full-preview .ordinary-preview-content-full {
    display: grid;
    width: max-content;
    min-width: 100%;
    height: max-content;
    min-height: 100%;
    place-items: center;
    overflow: visible;
  }

  .review-image-full-preview .ordinary-preview-content-full :global(picture) {
    position: static;
    display: block;
    width: max-content;
    height: max-content;
  }

  .review-image-full-preview .ordinary-preview-content-full :global(img) {
    position: static;
    display: block;
    width: auto;
    max-width: none;
    height: auto;
    max-height: none;
  }

  .review-image:fullscreen {
    width: 100vw;
    height: 100vh;
    padding: clamp(16px, 4vw, 48px);
    background: var(--paper);
  }

  .ordinary-fullscreen-exit {
    position: absolute;
    top: 16px;
    right: 18px;
    z-index: 2;
    min-height: 32px;
    padding: 0 12px;
    border: 1px solid rgba(255, 255, 255, 0.16);
    border-radius: 9px;
    color: var(--ink);
    background: rgba(19, 17, 21, 0.88);
    box-shadow: 0 8px 30px rgba(0, 0, 0, 0.2);
    cursor: pointer;
    font: inherit;
    font-size: 11px;
    font-weight: 800;
  }

  .ordinary-fullscreen-status {
    position: absolute;
    right: 18px;
    bottom: 16px;
    left: 18px;
    display: grid;
    gap: 6px;
    width: fit-content;
    max-width: calc(100% - 36px);
    margin: auto;
    padding: 9px 12px;
    border: 1px solid rgba(255, 255, 255, 0.14);
    border-radius: 12px;
    color: rgba(255, 255, 255, 0.8);
    background: rgba(19, 17, 21, 0.84);
    box-shadow: 0 8px 30px rgba(0, 0, 0, 0.2);
    font-size: 10px;
    text-align: center;
  }

  .ordinary-fullscreen-status.ordinary-fullscreen-error {
    border-color: rgba(255, 170, 160, 0.3);
  }

  .ordinary-fullscreen-status button {
    justify-self: center;
    min-height: 28px;
    padding: 0 10px;
    border: 1px solid rgba(255, 255, 255, 0.16);
    border-radius: 8px;
    color: var(--ink);
    background: rgba(19, 17, 21, 0.9);
    cursor: pointer;
    font: inherit;
    font-size: 10px;
    font-weight: 800;
  }

  .deep-zoom-status {
    position: absolute;
    right: 18px;
    bottom: 16px;
    left: 18px;
    display: grid;
    width: fit-content;
    max-width: calc(100% - 36px);
    gap: 4px;
    margin: auto;
    padding: 10px 12px;
    border: 1px solid rgba(255, 255, 255, 0.14);
    border-radius: 12px;
    color: rgba(255, 255, 255, 0.84);
    background: rgba(19, 17, 21, 0.88);
    box-shadow: 0 8px 30px rgba(0, 0, 0, 0.2);
    font-size: 11px;
    text-align: center;
  }

  .deep-zoom-status strong {
    color: #fff;
  }

  .deep-zoom-status.error {
    border-color: rgba(255, 170, 160, 0.3);
  }

  .deep-zoom-status button {
    color: #fff;
    justify-self: center;
    margin-top: 3px;
  }

  @media (max-width: 680px) {
    .location-authority-facts,
    .location-authority-fields {
      grid-template-columns: 1fr;
    }

    .review-workspace-panel > header {
      position: relative;
      display: grid;
      grid-template-columns: minmax(0, 1fr) 44px;
      gap: 8px 6px;
    }


    .review-actions {
      grid-column: 1 / -1;
      width: 100%;
      max-width: none;
      gap: 4px;
      justify-content: space-between;
    }

    .review-workspace-panel > header > div:first-child { padding-right: 0; }
    .review-actions > button:last-child { position: absolute; top: 8px; right: 12px; }

    .review-popover { inset: 120px 12px auto auto; max-height: calc(100dvh - 144px); }

    .review-actions > button,
    .review-actions :global(.download-menu > summary) {
      width: 44px;
      min-width: 44px;
      height: 44px;
      padding: 0;
    }
  }

</style>
