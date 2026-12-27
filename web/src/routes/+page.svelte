<script lang="ts">
  import { onDestroy, onMount, tick } from 'svelte';
  import type { Component } from 'svelte';
  import { issueMapFilter, type AuthenticatedSession } from '#lib/auth.ts';
  import { session } from '#lib/session.svelte.ts';
  import GalleryView from '#lib/GalleryView.svelte';
  import UploadWorkspace from '#lib/UploadWorkspace.svelte';
  import FoldersView from '#lib/FoldersView.svelte';
  import TrashView from '#lib/TrashView.svelte';
  import {
    PhotoSurfacePreferenceController,
    type GalleryLayout,
    type PhotoSurfacePreferenceSyncState,
    type ThumbnailSize
  } from '#lib/photo-surface-preferences.ts';
  import type { TimelineFolderContext } from '#lib/timeline-query.ts';
  import ActionIcon from '#lib/ActionIcon.svelte';
  import '../old.css';
  import {
    normalizeAlbumID,
    normalizePlaceResultID,
    normalizeSearchResultID,
    normalizeCatalogExpression,
    normalizeCatalogFilter,
    normalizeCatalogSelector,
    parseCatalogURLState,
    serializeCatalogURLState,
    type CatalogFilter,
    type CatalogURLView
  } from '#lib/catalog-query.ts';
  import { createSearchResult } from '#lib/search-results.ts';
  import { createPlacesWorkspaceController, type PlacesWorkspaceCamera } from '#lib/places-workspace.ts';
  import { getTaxonomy, TaxonomyTagError } from '#lib/taxonomy-tags.ts';
  import { parseStructuredQuery, resolveStructuredTags, type StructuredCommand } from '#lib/structured-query.ts';
  import { BrowserUploadQueue, type UploadQueueItem, type UploadRequest } from '#lib/uploads.ts';

  type NavigationID = 'timeline' | 'folders' | 'albums' | 'places' | 'favourites' | 'trash';
  type ViewID = 'timeline' | 'folders' | 'albums' | 'places' | 'trash';

  const navigation = [
    { id: 'timeline' as const, label: 'Timeline', icon: 'grid' as const },
    { id: 'folders' as const, label: 'Folders', icon: 'folder' as const },
    { id: 'albums' as const, label: 'Albums', icon: 'album' as const },
    { id: 'places' as const, label: 'Places', icon: 'map' as const },
    { id: 'favourites' as const, label: 'Favourites', icon: 'heart' as const },
    { id: 'trash' as const, label: 'Trash', icon: 'trash' as const }
  ] satisfies { id: NavigationID; label: string; icon: 'grid' | 'folder' | 'album' | 'map' | 'heart' | 'trash' }[];

  let currentView = $state<ViewID>('timeline');
  let PlacesComponent = $state<Component | null>(null);
  let AlbumsComponent = $state<Component | null>(null);
  /** This page is only there while somebody is signed in, but its last requests may end after that. */
  const auth = $derived<AuthenticatedSession | null>(session.current ?? null);
  let accountMenuOpen = $state(false);
  let logoutPending = $state(false);
  let logoutError = $state('');
  let mapFilterToken = $state('');
  let mapFilterExpiresAt = $state(0);
  let mapFilterScopeKey = $state('');
  let mapFilterRequest: Promise<string> | null = null;
  let mapFilterRequestKey = '';
  let mapFilterRequestController: AbortController | null = null;
  const config = session.config;
  const galleryEnabled = config?.gallery_enabled === true;
  const browserUploadEnabled = config?.browser_upload_enabled === true;
  const captureDateCorrectionEnabled = config?.capture_date_correction_enabled === true;
  const locationAuthorityEnabled = config?.location_authority_enabled === true;
  const taxonomyTagsEnabled = config?.taxonomy_tags_enabled === true;
  const albumsEnabled = config?.albums_enabled === true;
  const albumCoversEnabled = config?.album_covers_enabled === true;
  const albumCaptionsEnabled = config?.album_captions_enabled === true && albumCoversEnabled;
  const albumReorderEnabled = config?.album_reorder_enabled === true;
  const smartAlbumsEnabled = config?.smart_albums_enabled === true;
  const preferencesEnabled = config?.preferences_enabled === true;
  const libraryPreferencesEnabled = config?.library_preferences_enabled === true;
  const sourceMutationEnabled = config?.source_mutation_enabled === true;
  const sourceMutationBatchesEnabled = config?.source_mutation_batches_enabled === true;
  const placesResultsEnabled = config?.places_results_enabled === true;
  const searchResultsEnabled = config?.search_results_enabled === true;
  const trashViewEnabled = config?.trash_view_enabled === true;
  const retentionPolicyEnabled = config?.retention_policy_enabled === true;
  const managedPurgeEnabled = config?.managed_purge_enabled === true;
  let uploadOpen = $state(false);
  let uploadOrigin = $state<HTMLElement | null>(null);
  let browserUploadQueue = $state<BrowserUploadQueue | null>(null);
  let browserUploadItems = $state<UploadQueueItem[]>([]);
  let galleryRefreshGeneration = $state(0);
  let uploadedPhotoCount = $state(0);
  let sidebarCollapsed = $state(true);
  let galleryLayout = $state<GalleryLayout>('mosaic');
  let galleryThumbnailSize = $state<ThumbnailSize>('comfortable');
  let galleryDetailsVisible = $state(true);
  let photoSurfacePreferenceCanRetry = $state(false);
  let photoSurfacePreferenceMessage = $state('');
  let timelineFolderContext = $state<TimelineFolderContext | null>(null);
  let catalogFilter = $state<CatalogFilter>({});
  let selectedAlbumID = $state<string | null>(null);
  let selectedPlaceResultID = $state<string | null>(null);
  let selectedSearchResultID = $state<string | null>(null);
  let pendingPlacesRestore = $state<PlacesWorkspaceCamera | null>(null);
  let searchInput = $state('');
  let searchPending = $state(false);
  let searchMessage = $state('');
  let catalogURLReady = false;
  const placesWorkspace = createPlacesWorkspaceController();

  function clearPlacesWorkspace() {
    placesWorkspace.clear();
    pendingPlacesRestore = null;
  }

  function invalidatePlacesReviewCatalog() {
    galleryRefreshGeneration += 1;
    retireMapFilterWork(currentMapFilterScope()?.key ?? '');
  }

  onDestroy(() => {
    browserUploadQueue?.dispose();
    photoSurfacePreferenceController.destroy();
  });

  $effect(() => {
    if (browserUploadEnabled || !browserUploadQueue) return;
    browserUploadQueue.dispose();
    browserUploadQueue = null;
    browserUploadItems = [];
    uploadOpen = false;
    uploadOrigin = null;
  });

  $effect(() => {
    const nextScopeKey = currentMapFilterScope()?.key ?? '';
    if (nextScopeKey === mapFilterScopeKey) return;
    retireMapFilterWork(nextScopeKey);
  });

  const photoSurfacePreferenceController = new PhotoSurfacePreferenceController({
    onStateChange: applyPhotoSurfacePreferenceState,
    onConflict: () => {
      photoSurfacePreferenceMessage = 'Another session changed your display preferences. Reloading the current saved state…';
    },
    onSessionExpired: finishSignOut
  });

  $effect(() => {
    if (auth) {
      photoSurfacePreferenceController.start({
        sessionID: auth.session.id,
        csrfToken: auth.csrf_token
      });
    } else {
      photoSurfacePreferenceController.stop();
      galleryLayout = 'mosaic';
      galleryThumbnailSize = 'comfortable';
      galleryDetailsVisible = true;
      photoSurfacePreferenceCanRetry = false;
      photoSurfacePreferenceMessage = '';
    }
  });

  onMount(() => {
    const restore = () => {
      // Browser URL adoption is not an explicit Places return path. Any
      // in-memory snapshot belongs only to the prior app navigation.
      clearPlacesWorkspace();
      const parsed = parseCatalogURLState(window.location.search);
      currentView = parsed.state.view;
      catalogFilter = parsed.state.filter;
      selectedAlbumID = parsed.state.albumID ?? null;
      selectedPlaceResultID = parsed.state.placeResultID ?? null;
      selectedSearchResultID = parsed.state.searchResultID ?? null;
      timelineFolderContext = null;
      if (!parsed.canonical) replaceCatalogURL(parsed.state.view, parsed.state.filter, selectedAlbumID, selectedPlaceResultID, selectedSearchResultID);
    };
    const asked = new URLSearchParams(window.location.search).get('view');
    restore();
    leaveOutUnavailable();
    catalogURLReady = true;
    // These two are not part of the filters that `restore` reads.
    if (asked === 'places' || asked === 'albums') void selectView(asked);
    window.addEventListener('popstate', restore);
    return () => window.removeEventListener('popstate', restore);
  });

  function replaceCatalogURL(
    view: CatalogURLView,
    filter: CatalogFilter,
    albumID: string | null = selectedAlbumID,
    placeResultID: string | null = selectedPlaceResultID,
    searchResultID: string | null = selectedSearchResultID
  ) {
    if (typeof window === 'undefined') return;
    const search = serializeCatalogURLState({
      view,
      filter,
      ...(albumID ? { albumID } : {}),
      ...(placeResultID ? { placeResultID } : {}),
      ...(searchResultID ? { searchResultID } : {})
    });
    window.history.replaceState({}, '', `${window.location.pathname}${search}${window.location.hash}`);
  }

  function pushCatalogURL(
    view: CatalogURLView,
    filter: CatalogFilter,
    albumID: string | null = selectedAlbumID,
    placeResultID: string | null = selectedPlaceResultID,
    searchResultID: string | null = selectedSearchResultID
  ) {
    if (typeof window === 'undefined' || !catalogURLReady) return;
    const search = serializeCatalogURLState({
      view,
      filter,
      ...(albumID ? { albumID } : {}),
      ...(placeResultID ? { placeResultID } : {}),
      ...(searchResultID ? { searchResultID } : {})
    });
    window.history.pushState({}, '', `${window.location.pathname}${search}${window.location.hash}`);
  }

  function setCatalogFilter(filter: CatalogFilter, push = true) {
    if (selectedPlaceResultID) return;
    clearPlacesWorkspace();
    catalogFilter = { ...filter };
    if (selectedSearchResultID) selectedSearchResultID = null;
    if (push) pushCatalogURL(currentView === 'folders' ? 'folders' : 'timeline', catalogFilter, selectedAlbumID, currentView === 'timeline' ? selectedPlaceResultID : null, null);
  }

  function isNavigationActive(item: NavigationID): boolean {
    if (item === 'favourites') return preferencesEnabled && currentView === 'timeline' && catalogFilter.favorite === true;
    if (item === 'timeline') return currentView === 'timeline' && catalogFilter.favorite !== true;
    return currentView === item;
  }

  /** An address can ask for something that this gallery does not offer. */
  function leaveOutUnavailable() {
    const before = JSON.stringify([currentView, catalogFilter, selectedPlaceResultID, selectedSearchResultID]);
    if (!placesResultsEnabled) selectedPlaceResultID = null;
    if (!searchResultsEnabled) selectedSearchResultID = null;
    if (!trashViewEnabled && currentView === 'trash') currentView = 'timeline';
    if (!preferencesEnabled) {
      const { favorite: _favorite, ratingMin: _ratingMin, ...rest } = catalogFilter;
      catalogFilter = rest;
    }
    if (!libraryPreferencesEnabled) {
      const { libraryFavorite: _libraryFavorite, libraryRatingMin: _libraryRatingMin, ...rest } = catalogFilter;
      catalogFilter = rest;
    }
    if (before !== JSON.stringify([currentView, catalogFilter, selectedPlaceResultID, selectedSearchResultID])) {
      replaceCatalogURL(currentView === 'folders' || currentView === 'trash' ? currentView : 'timeline', catalogFilter);
    }
  }

  async function selectView(view: NavigationID | ViewID) {
    if (view === 'albums' && !albumsEnabled) return;
    if (view === 'trash' && !trashViewEnabled) return;
    if (view === 'favourites') {
      if (!preferencesEnabled) return;
      clearPlacesWorkspace();
      timelineFolderContext = null;
      selectedAlbumID = null;
      selectedPlaceResultID = null;
      selectedSearchResultID = null;
      currentView = 'timeline';
      catalogFilter = { favorite: true };
      pushCatalogURL('timeline', catalogFilter, null, null, null);
      return;
    }
    if (view !== 'timeline' && view !== 'folders' && view !== 'albums' && view !== 'places' && view !== 'trash') return;
    const returningFromPlacesResult = view === 'places' && selectedPlaceResultID !== null;
    // A section always opens complete. A filter or an album left over from
    // another one would hide photos without saying so.
    catalogFilter = {};
    selectedAlbumID = null;
    selectedSearchResultID = null;
    timelineFolderContext = null;
    if (view !== 'places' && selectedPlaceResultID) {
      clearPlacesWorkspace();
      selectedPlaceResultID = null;
    }
    if (returningFromPlacesResult) {
      pendingPlacesRestore = null;
      const restored = placesWorkspace.consume();
      if (restored) {
        catalogFilter = restored.filter;
        selectedAlbumID = restored.albumID;
        pendingPlacesRestore = restored.camera;
      }
    } else if (view === 'places') {
      // Ordinary primary-rail Places navigation must never resurrect a
      // snapshot captured by a previous result flow.
      clearPlacesWorkspace();
    }
    if (view === 'places') {
      selectedPlaceResultID = null;
      replaceCatalogURL('timeline', catalogFilter, selectedAlbumID, null, null);
      retireMapFilterWork();
    }
    if (view === 'places' && auth) {
      try {
        await ensureMapFilter(false);
      } catch {
        mapFilterToken = '';
        mapFilterExpiresAt = 0;
      }
    }
    currentView = view;
    if (view === 'timeline' || view === 'folders' || view === 'trash') pushCatalogURL(view, {}, null, null, null);
    if (view === 'places' && PlacesComponent === null) {
      PlacesComponent = (await import('#lib/PlacesView.svelte')).default;
    }
    if (view === 'albums' && AlbumsComponent === null) {
      AlbumsComponent = (await import('#lib/AlbumsView.svelte')).default;
    }
  }

  function applyPhotoSurfacePreferenceState(state: PhotoSurfacePreferenceSyncState) {
    galleryLayout = state.preferences.layout;
    galleryThumbnailSize = state.preferences.thumbnail_size;
    galleryDetailsVisible = state.preferences.show_details;
    photoSurfacePreferenceCanRetry = state.canRetry;
    if (state.notice === 'conflict') {
      photoSurfacePreferenceMessage = state.phase === 'hydrating'
        ? 'Another session changed your display preferences. Reloading the current saved state…'
        : 'Another session changed your display preferences. The current saved choices are now shown.';
    } else if (state.notice === 'unsaved') {
      photoSurfacePreferenceMessage = 'Display preferences are not saved yet, but your current choices remain usable locally. Try again when the service is available.';
    } else if (state.phase === 'idle') {
      photoSurfacePreferenceMessage = '';
    }
  }

  function currentPhotoSurfacePreferences() {
    return {
      layout: galleryLayout,
      thumbnail_size: galleryThumbnailSize,
      show_details: galleryDetailsVisible
    };
  }

  function setGalleryLayout(layout: GalleryLayout) {
    galleryLayout = layout;
    photoSurfacePreferenceController.setDesired(currentPhotoSurfacePreferences());
  }

  function setGalleryThumbnailSize(thumbnailSize: ThumbnailSize) {
    galleryThumbnailSize = thumbnailSize;
    photoSurfacePreferenceController.setDesired(currentPhotoSurfacePreferences());
  }

  function setGalleryDetailsVisible(showDetails: boolean) {
    galleryDetailsVisible = showDetails;
    photoSurfacePreferenceController.setDesired(currentPhotoSurfacePreferences());
  }

  function retryPhotoSurfacePreferences() {
    photoSurfacePreferenceController.retry();
  }

  async function ensureMapFilter(force: boolean, signal?: AbortSignal): Promise<string> {
    if (!auth) return '';
    const scope = currentMapFilterScope();
    if (!scope) return '';
    if (scope.key !== mapFilterScopeKey) retireMapFilterWork(scope.key);
    if (!force && mapFilterToken && mapFilterExpiresAt > Date.now() + 10_000) return mapFilterToken;
    if (!force && mapFilterRequest && mapFilterRequestKey === scope.key) return mapFilterRequest;
    if (force) retireMapFilterWork(scope.key);
    const requestController = new AbortController();
    const abortRequest = () => requestController.abort();
    signal?.addEventListener('abort', abortRequest, { once: true });
    if (signal?.aborted) requestController.abort();
    const requestKey = scope.key;
    const requestAuth = auth;
    mapFilterRequestController = requestController;
    mapFilterRequestKey = requestKey;
    let request: Promise<string>;
    request = issueMapFilter(scope.libraryIDs, scope.selector, requestAuth.csrf_token, fetch, requestController.signal)
      .then((issued) => {
        if (mapFilterScopeKey !== requestKey || auth !== requestAuth || requestController.signal.aborted) {
          throw createMapFilterAbortError();
        }
        mapFilterToken = issued.filter_token;
        mapFilterExpiresAt = Date.parse(issued.expires_at);
        return mapFilterToken;
      })
      .finally(() => {
        if (mapFilterRequest === request) {
          mapFilterRequest = null;
          mapFilterRequestKey = '';
          mapFilterRequestController = null;
        }
        requestController.signal.removeEventListener('abort', abortRequest);
      });
    mapFilterRequest = request;
    return request;
  }

  function currentMapFilterScope() {
    if (!auth) return null;
    const normalized = normalizeCatalogSelector(catalogFilter, selectedAlbumID);
    if ('error' in normalized) return null;
    const libraryIDs = [...new Set(auth.memberships.map((membership) => membership.library_id.trim().toLowerCase()))].sort();
    const key = JSON.stringify({ library_ids: libraryIDs, selector: normalized.canonicalJSON });
    return { key, libraryIDs, selector: normalized.selector };
  }

  function retireMapFilterWork(nextScopeKey = '') {
    mapFilterRequestController?.abort();
    mapFilterRequestController = null;
    mapFilterRequest = null;
    mapFilterRequestKey = '';
    mapFilterToken = '';
    mapFilterExpiresAt = 0;
    mapFilterScopeKey = nextScopeKey;
  }

  function createMapFilterAbortError(): Error {
    const error = new Error('Map filter request was cancelled.');
    error.name = 'AbortError';
    return error;
  }

  function membershipAuthorityKey(session: AuthenticatedSession): string {
    return session.memberships
      .map((membership) => `${membership.library_id.trim().toLowerCase()}:${membership.role}`)
      .sort()
      .join('|');
  }

  function placesBrowserAuthorityKey(): string {
    if (!auth) return '';
    return JSON.stringify({
      map_filter_scope: mapFilterScopeKey,
      user_id: auth.user.id,
      session_id: auth.session.id,
      memberships: membershipAuthorityKey(auth)
    });
  }

  function openFolderInTimeline(context: TimelineFolderContext, filter: CatalogFilter = catalogFilter) {
    clearPlacesWorkspace();
    timelineFolderContext = context;
    selectedPlaceResultID = null;
    selectedAlbumID = null;
    selectedSearchResultID = null;
    retireMapFilterWork();
    catalogFilter = { ...filter };
    currentView = 'timeline';
    pushCatalogURL('timeline', catalogFilter, null, null, null);
  }

  function openAlbumInTimeline(albumID: string) {
    const normalized = normalizeAlbumID(albumID);
    if (!normalized) return;
    clearPlacesWorkspace();
    selectedAlbumID = normalized;
    selectedPlaceResultID = null;
    selectedSearchResultID = null;
    timelineFolderContext = null;
    retireMapFilterWork();
    currentView = 'timeline';
    pushCatalogURL('timeline', catalogFilter, normalized, null, null);
  }

  function clearSelectedAlbum() {
    clearPlacesWorkspace();
    selectedAlbumID = null;
    retireMapFilterWork();
    pushCatalogURL(currentView === 'folders' ? 'folders' : 'timeline', catalogFilter, null, currentView === 'timeline' ? selectedPlaceResultID : null, currentView === 'timeline' ? selectedSearchResultID : null);
  }

  function openPlaceResultInTimeline(resultID: string, cameraSnapshot: PlacesWorkspaceCamera) {
    const normalized = normalizePlaceResultID(resultID);
    if (!normalized) {
      clearPlacesWorkspace();
      return;
    }
    if (!placesWorkspace.capture(catalogFilter, selectedAlbumID, cameraSnapshot)) return;
    pendingPlacesRestore = null;
    selectedPlaceResultID = normalized;
    selectedAlbumID = null;
    selectedSearchResultID = null;
    timelineFolderContext = null;
    catalogFilter = {};
    retireMapFilterWork();
    currentView = 'timeline';
    pushCatalogURL('timeline', {}, null, normalized, null);
  }

  function clearPlaceResult() {
    pendingPlacesRestore = null;
    const restored = placesWorkspace.consume();
    selectedPlaceResultID = null;
    if (restored) {
      catalogFilter = restored.filter;
      selectedAlbumID = restored.albumID;
    }
    retireMapFilterWork();
    pushCatalogURL('timeline', catalogFilter, selectedAlbumID, null, selectedSearchResultID);
  }

  async function submitSearch(event: SubmitEvent) {
    event.preventDefault();
    if (!auth || searchPending) return;
    const query = searchInput.trim();
    if (!query) {
      searchMessage = 'Enter a search to continue.';
      return;
    }
    const parsed = parseStructuredQuery(query);
    if (parsed.mode === 'error') {
      searchMessage = parsed.error;
      return;
    }
    searchPending = true;
    searchMessage = '';
    if (parsed.mode === 'command') {
      try {
        if (await applyStructuredCommand(parsed.command)) searchInput = '';
      } finally {
        searchPending = false;
      }
      return;
    }
    if (!searchResultsEnabled) {
      searchMessage = 'Semantic search is unavailable right now.';
      searchPending = false;
      return;
    }
    try {
      const resultID = await createSearchResult(
        parsed.query,
        auth.memberships.map((membership) => membership.library_id),
        auth.csrf_token
      );
      const normalized = normalizeSearchResultID(resultID);
      if (!normalized) throw new Error('invalid search result');
      searchInput = '';
      clearPlacesWorkspace();
      selectedSearchResultID = normalized;
      selectedAlbumID = null;
      selectedPlaceResultID = null;
      timelineFolderContext = null;
      catalogFilter = {};
      currentView = 'timeline';
      pushCatalogURL('timeline', {}, null, null, normalized);
    } catch {
      searchMessage = 'Search could not be opened. Try again.';
    } finally {
      searchPending = false;
    }
  }

  async function applyStructuredCommand(command: StructuredCommand): Promise<boolean> {
    const clauses = command.orClauses ?? [command];
    let taxonomy: Awaited<ReturnType<typeof getTaxonomy>> | null = null;
    if (clauses.some((clause) => clause.tagQueries.length || clause.underQueries.length)) {
      if (!auth || auth.memberships.length !== 1) {
        searchMessage = 'Choose one library in Refine before using tag or under commands.';
        return false;
      }
      try {
        taxonomy = await getTaxonomy(auth.memberships[0].library_id);
      } catch (error) {
        if (error instanceof TaxonomyTagError && error.status === 401) {
          finishSignOut();
        } else {
          searchMessage = 'Tag filters could not be resolved. Try again.';
        }
        return false;
      }
    }

    const resolvedClauses = [];
    for (const clause of clauses) {
      let tagIDs: string[] = [];
      let tagBranchIDs: string[] = [];
      if (taxonomy && (clause.tagQueries.length || clause.underQueries.length)) {
        const resolved = resolveStructuredTags(clause, taxonomy.nodes);
        if ('error' in resolved) {
          searchMessage = resolved.error;
          return false;
        }
        ({ tagIDs, tagBranchIDs } = resolved);
      }
      resolvedClauses.push({
        filenameTerms: clause.filenameTerms,
        ...(clause.after ? { captureAfter: clause.after } : {}),
        ...(clause.before ? { captureBefore: clause.before } : {}),
        ...(tagIDs.length ? { tagIDs } : {}),
        ...(tagBranchIDs.length ? { tagBranchIDs } : {})
      });
    }

    if (command.orClauses) {
      const expression = normalizeCatalogExpression({ version: 1, root: { anyOf: resolvedClauses } });
      if ('error' in expression) {
        searchMessage = expression.error;
        return false;
      }
      const normalized = normalizeCatalogFilter({ expression, sort: command.sort ?? catalogFilter.sort });
      if ('error' in normalized) {
        searchMessage = normalized.error;
        return false;
      }
      clearPlacesWorkspace();
      catalogFilter = normalized.filter;
      selectedAlbumID = null;
      selectedPlaceResultID = null;
      selectedSearchResultID = null;
      timelineFolderContext = null;
      currentView = 'timeline';
      pushCatalogURL('timeline', catalogFilter, null, null, null);
      return true;
    }

    const tagIDs = resolvedClauses[0].tagIDs ?? [];
    const tagBranchIDs = resolvedClauses[0].tagBranchIDs ?? [];
    const normalized = normalizeCatalogFilter({
      q: command.filenameQuery,
      captureAfter: command.after,
      captureBefore: command.before,
      sort: command.sort ?? catalogFilter.sort,
      tagIDs,
      tagBranchIDs
    });
    if ('error' in normalized) {
      searchMessage = normalized.error;
      return false;
    }
    clearPlacesWorkspace();
    catalogFilter = normalized.filter;
    selectedAlbumID = null;
    selectedPlaceResultID = null;
    selectedSearchResultID = null;
    timelineFolderContext = null;
    currentView = 'timeline';
    pushCatalogURL('timeline', catalogFilter, null, null, null);
    return true;
  }

  function clearSearchResult() {
    clearPlacesWorkspace();
    selectedSearchResultID = null;
    searchMessage = '';
    pushCatalogURL('timeline', catalogFilter, selectedAlbumID, null, null);
  }

  function backToTimeline() {
    clearSearchResult();
  }

  function backToPlaces() {
    void selectView('places');
  }

  async function signOut() {
    if (logoutPending) return;
    logoutPending = true;
    logoutError = '';
    try {
      // The address must not take the next person to what this one was looking at.
      await session.signOut();
      window.history.replaceState({}, '', '/');
    } catch {
      logoutError = 'Sign out could not be completed. Your session is still active.';
    } finally {
      logoutPending = false;
    }
  }

  function finishSignOut() {
    session.expire();
  }

  function ensureBrowserUploadQueue() {
    if (!auth || browserUploadQueue) return browserUploadQueue;
    browserUploadQueue = new BrowserUploadQueue({
      csrfToken: auth.csrf_token,
      // The workspace cannot enqueue until the server-owned destination
      // limits have loaded; this bootstrap only keeps the root authority in
      // place while that read is in flight.
      limits: { max_bytes: Number.MAX_SAFE_INTEGER, max_concurrency: 1 },
      onChange: (nextItems) => (browserUploadItems = nextItems),
      onReady: () => (uploadedPhotoCount += 1)
    });
    return browserUploadQueue;
  }

  function requestUpload(request: UploadRequest) {
    if (!auth || !browserUploadEnabled) return;
    ensureBrowserUploadQueue();
    uploadOrigin = request.opener;
    uploadOpen = true;
  }

  async function closeUploadWorkspace() {
    const origin = uploadOrigin;
    uploadOrigin = null;
    uploadOpen = false;
    await tick();
    if (origin?.isConnected) origin.focus();
  }

  function initials() {
    if (!auth) return 'CG';
    const words = auth.user.display_name.trim().split(/\s+/).filter(Boolean);
    return (words.length > 1 ? words[0][0] + words.at(-1)![0] : words[0]?.slice(0, 2) || 'CG').toUpperCase();
  }

  const editableLibraryIDs = $derived(
    auth?.memberships
      .filter((membership) => membership.role === 'owner' || membership.role === 'manager')
      .map((membership) => membership.library_id) ?? []
  );
  const ownerLibraryIDs = $derived(
    auth?.memberships
      .filter((membership) => membership.role === 'owner')
      .map((membership) => membership.library_id) ?? []
  );
  const ownerLibraries = $derived(
    auth?.memberships
      .filter((membership) => membership.role === 'owner')
      .map((membership) => ({ library_id: membership.library_id, library_name: membership.library_name })) ?? []
  );
  const tagEditableLibraryIDs = $derived(
    auth?.memberships
      .filter((membership) => membership.role === 'owner' || membership.role === 'manager' || membership.role === 'contributor')
      .map((membership) => membership.library_id) ?? []
  );
  const albumWriteLibraryIDs = $derived(
    auth?.memberships
      .filter((membership) => membership.role === 'owner' || membership.role === 'manager' || membership.role === 'contributor')
      .map((membership) => membership.library_id) ?? []
  );
</script>

<svelte:head>
  <title>Carlina Gallery</title>
</svelte:head>

<div class="old">
<div class:rail-collapsed={sidebarCollapsed} class="app-shell">
  <aside class="side-rail" aria-label="Primary navigation">
    <a class="brand" href="/" aria-label="Carlina Gallery home">
      <svg viewBox="0 0 40 40" aria-hidden="true">
        <path d="M20 2l3.7 10.5L32 5l-2 11 10-3.5-8.6 7.4L40 25l-11.1-.6L34 34l-9.7-5.7L20 39l-4.3-10.7L6 34l5.1-9.6L0 25l8.6-5.1L0 12.5 10 16 8 5l8.3 7.5L20 2z" />
        <circle cx="20" cy="21" r="5.6" />
      </svg>
      <span>Carlina</span>
    </a>

    <nav>
          {#each navigation as item (item.id)}
        {#if item.id !== 'albums' || albumsEnabled}
        {#if item.id !== 'favourites' || preferencesEnabled}
        {#if item.id !== 'trash' || trashViewEnabled}
        <button
          class:active={isNavigationActive(item.id)}
          type="button"
          aria-label={item.label}
          title={item.label}
          aria-current={isNavigationActive(item.id) ? 'page' : undefined}
          onclick={() => void selectView(item.id)}
        >
          <span class="nav-marker" aria-hidden="true"><ActionIcon name={item.icon} /></span>
          <span>{item.label}</span>
        </button>
        {/if}
        {/if}
        {/if}
      {/each}
    </nav>

    <div class="library-card">
      <span class="eyebrow">Library</span>
      <strong>{auth?.memberships[0]?.library_name}</strong>
      <span class="library-meta">{auth?.memberships[0]?.role}</span>
    </div>
  </aside>

  <main>
    <header class="topbar">
      <button
        class="icon-button sidebar-toggle"
        type="button"
        aria-label={sidebarCollapsed ? 'Expand sidebar' : 'Collapse sidebar'}
        aria-pressed={sidebarCollapsed}
        title={sidebarCollapsed ? 'Expand sidebar' : 'Collapse sidebar'}
        onclick={() => (sidebarCollapsed = !sidebarCollapsed)}
      >
        <svg viewBox="0 0 24 24" aria-hidden="true">
          {#if sidebarCollapsed}
            <path d="m9 5 7 7-7 7"></path>
          {:else}
            <path d="m15 5-7 7 7 7"></path>
          {/if}
        </svg>
      </button>
      <form class="search-box" onsubmit={submitSearch} aria-label="Search gallery" autocomplete="off">
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <circle cx="11" cy="11" r="6.5"></circle>
          <path d="m16 16 4.2 4.2"></path>
        </svg>
        <input
          name="gallery-search"
          aria-label="Search gallery"
          type="search"
          bind:value={searchInput}
          autocomplete="off"
          disabled={searchPending}
          aria-describedby="gallery-search-command-help"
          placeholder="Search ideas, or use after:, before:, tag:, OR…"
        />
        <kbd>⌘ K</kbd>
      </form>
      <span id="gallery-search-command-help" class="sr-only">Plain text uses semantic search. Use Refine to search descriptions, visible text, tags and filenames. Commands support after, before, name, tag, under, sort, AND, and uppercase OR between two to four clauses. Lowercase “or” is not an operator.</span>
      {#if searchMessage}<p class="topbar-search-message" role="status" aria-live="polite">{searchMessage}</p>{/if}

      <div class="top-actions">
        {#if browserUploadEnabled}
          <button class="upload-action" type="button" aria-label="Upload photos" title="Upload photos" onclick={(event) => requestUpload({ opener: event.currentTarget as HTMLElement })}>
            <svg viewBox="0 0 24 24" aria-hidden="true">
              <path d="M12 16V4"></path>
              <path d="m8 8 4-4 4 4"></path>
              <path d="M5 14v4a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2v-4"></path>
              <path d="M19 5v4M17 7h4"></path>
            </svg>
          </button>
        {/if}
        <div class="account-control">
          <button class="avatar" type="button" aria-label="Open account menu" aria-expanded={accountMenuOpen} onclick={() => (accountMenuOpen = !accountMenuOpen)}>{initials()}</button>
          {#if accountMenuOpen && auth}
            <div class="account-menu">
              <div><strong>{auth.user.display_name}</strong><span>@{auth.user.username ?? 'external'}</span></div>
              <a href="/settings" data-sveltekit-reload>Settings</a>
              <button type="button" onclick={signOut} disabled={logoutPending}>{logoutPending ? 'Signing out…' : 'Sign out'}</button>
              {#if logoutError}<p class="account-menu-error" role="alert">{logoutError}</p>{/if}
            </div>
          {/if}
        </div>
      </div>
    </header>

    <div class="content">
      {#if photoSurfacePreferenceMessage}
        <div class="form-message error" role="status" aria-live="polite">
          {photoSurfacePreferenceMessage}
          {#if photoSurfacePreferenceCanRetry}
            <button class="quiet-action" type="button" onclick={retryPhotoSurfacePreferences}>Try again</button>
          {/if}
        </div>
      {/if}
      {#if currentView === 'trash' && auth && trashViewEnabled}
        <TrashView
          libraryIDs={auth.memberships.map((membership) => membership.library_id)}
          {ownerLibraries}
          {ownerLibraryIDs}
          {retentionPolicyEnabled}
          {managedPurgeEnabled}
          csrfToken={auth.csrf_token}
          enabled={trashViewEnabled}
          oncataloginvalidate={() => (galleryRefreshGeneration += 1)}
        />
      {:else if currentView === 'albums' && auth && albumsEnabled}
        {#if AlbumsComponent}
          <AlbumsComponent memberships={auth.memberships} csrfToken={auth.csrf_token} enabled={albumsEnabled} browserUploadEnabled={browserUploadEnabled} onuploadrequest={requestUpload} {albumCoversEnabled} {albumCaptionsEnabled} {albumReorderEnabled} {smartAlbumsEnabled} {editableLibraryIDs} {captureDateCorrectionEnabled} {locationAuthorityEnabled} {tagEditableLibraryIDs} {preferencesEnabled} {libraryPreferencesEnabled} {sourceMutationEnabled} {albumWriteLibraryIDs} taxonomyTagsEnabled={taxonomyTagsEnabled} layout={galleryLayout} thumbnailSize={galleryThumbnailSize} showDetails={galleryDetailsVisible} onlayoutchange={setGalleryLayout} onthumbnailsizechange={setGalleryThumbnailSize} ondetailschange={setGalleryDetailsVisible} onbrowsetimeline={openAlbumInTimeline} onsessionexpired={finishSignOut} />
        {:else}
          <section class="page-heading" aria-live="polite"><div><span class="eyebrow">Shared selections</span><h1>Loading Albums…</h1></div></section>
        {/if}
      {:else if currentView === 'places'}
        {#if PlacesComponent}
          <PlacesComponent
            filterToken={mapFilterToken}
            getFilterToken={ensureMapFilter}
            mapFilterKey={placesBrowserAuthorityKey()}
            placesResultsEnabled={placesResultsEnabled}
            csrfToken={auth?.csrf_token ?? ''}
            restoreCamera={pendingPlacesRestore}
            onrestoreconsumed={() => (pendingPlacesRestore = null)}
            onchoosemap={auth?.user.system_role === 'admin' ? () => window.location.assign('/settings/map') : undefined}
            editableLibraryIDs={editableLibraryIDs}
            captureDateCorrectionEnabled={captureDateCorrectionEnabled}
            {locationAuthorityEnabled}
            taxonomyTagsEnabled={taxonomyTagsEnabled}
            tagEditableLibraryIDs={tagEditableLibraryIDs}
            {albumsEnabled}
            {albumCoversEnabled}
            {albumCaptionsEnabled}
            {albumWriteLibraryIDs}
            {preferencesEnabled}
            {libraryPreferencesEnabled}
            {sourceMutationEnabled}
            {browserUploadEnabled}
            onuploadrequest={requestUpload}
            oncorrectionchange={invalidatePlacesReviewCatalog}
            onpreferencechange={invalidatePlacesReviewCatalog}
            onlibrarypreferencechange={invalidatePlacesReviewCatalog}
            onalbummembershipchange={invalidatePlacesReviewCatalog}
            ondynamicmembershipchange={invalidatePlacesReviewCatalog}
            onsourcemutationchange={invalidatePlacesReviewCatalog}
            onbrowsetimeline={openPlaceResultInTimeline}
          />
        {:else}
          <section class="page-heading" aria-live="polite">
            <div><h1>Loading Places…</h1></div>
          </section>
        {/if}
      {:else if currentView === 'folders' && auth}
        <FoldersView
          libraryIDs={auth.memberships.map((membership) => membership.library_id)}
          enabled={galleryEnabled}
          csrfToken={auth.csrf_token}
          initialFilter={catalogFilter}
          albumID={selectedAlbumID ?? undefined}
          editableLibraryIDs={editableLibraryIDs}
          captureDateCorrectionEnabled={captureDateCorrectionEnabled}
          {locationAuthorityEnabled}
          taxonomyTagsEnabled={taxonomyTagsEnabled}
          browserUploadEnabled={browserUploadEnabled}
          onuploadrequest={requestUpload}
          taxonomyLibraries={auth.memberships}
          tagEditableLibraryIDs={tagEditableLibraryIDs}
          {albumsEnabled}
          {albumCoversEnabled}
          {albumCaptionsEnabled}
          {albumWriteLibraryIDs}
          {preferencesEnabled}
          {libraryPreferencesEnabled}
          {sourceMutationEnabled}
          layout={galleryLayout}
          thumbnailSize={galleryThumbnailSize}
          showDetails={galleryDetailsVisible}
          onlayoutchange={setGalleryLayout}
          onthumbnailsizechange={setGalleryThumbnailSize}
          ondetailschange={setGalleryDetailsVisible}
          ontimelinefolder={openFolderInTimeline}
          onremovealbum={clearSelectedAlbum}
          onfilterchange={(filter) => setCatalogFilter(filter)}
        />
      {:else if auth}
        <GalleryView
          onsessionexpired={finishSignOut}
          libraryIDs={auth.memberships.map((membership) => membership.library_id)}
          enabled={galleryEnabled}
          csrfToken={auth.csrf_token}
          initialFilter={catalogFilter}
          albumID={selectedAlbumID ?? undefined}
          editableLibraryIDs={editableLibraryIDs}
          captureDateCorrectionEnabled={captureDateCorrectionEnabled}
          {locationAuthorityEnabled}
          taxonomyTagsEnabled={taxonomyTagsEnabled}
          browserUploadEnabled={browserUploadEnabled}
          onuploadrequest={requestUpload}
          taxonomyLibraries={auth.memberships}
          tagEditableLibraryIDs={tagEditableLibraryIDs}
          {albumsEnabled}
          {albumCoversEnabled}
          {albumCaptionsEnabled}
          {albumWriteLibraryIDs}
          {preferencesEnabled}
          {libraryPreferencesEnabled}
          {sourceMutationEnabled}
          {sourceMutationBatchesEnabled}
          layout={galleryLayout}
          thumbnailSize={galleryThumbnailSize}
          showDetails={galleryDetailsVisible}
          onlayoutchange={setGalleryLayout}
          onthumbnailsizechange={setGalleryThumbnailSize}
          ondetailschange={setGalleryDetailsVisible}
          initialContext={timelineFolderContext}
          placeResultID={selectedPlaceResultID ?? undefined}
          searchResultID={selectedSearchResultID ?? undefined}
          refreshGeneration={galleryRefreshGeneration}
          {uploadedPhotoCount}
          {uploadOpen}
          onclearcontext={() => (timelineFolderContext = null)}
          onclearalbum={clearSelectedAlbum}
          onclearplacereresult={clearPlaceResult}
          onbacktoplaces={backToPlaces}
          onclearsearchresult={clearSearchResult}
          onbacktotimeline={backToTimeline}
          onfilterchange={(filter) => setCatalogFilter(filter)}
        />
      {/if}
    </div>
  </main>
  {#if auth && browserUploadEnabled}
  <UploadWorkspace
    open={uploadOpen}
    queue={browserUploadQueue}
    items={browserUploadItems}
    onrequestclose={closeUploadWorkspace}
  />
  {/if}
</div>
</div>

<style>
  .upload-action {
    display: grid;
    width: 42px;
    height: 42px;
    padding: 0;
    place-items: center;
    border: 0;
    border-radius: 11px;
    color: var(--on-primary-surface);
    background: var(--primary-surface);
    cursor: pointer;
  }

  .upload-action svg {
    width: 19px;
    height: 19px;
    fill: none;
    stroke: currentColor;
    stroke-linecap: round;
    stroke-linejoin: round;
    stroke-width: 1.8;
  }

  .upload-action:hover {
    filter: brightness(1.07);
  }

  .upload-action:focus-visible {
    outline: 3px solid color-mix(in srgb, var(--purple) 42%, transparent);
    outline-offset: 2px;
  }
</style>
