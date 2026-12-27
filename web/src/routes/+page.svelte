<script lang="ts">
  import { onDestroy, onMount, tick } from 'svelte';
  import type { Component } from 'svelte';
  import { getReadiness } from '$lib/api';
  import {
    APIError,
    administratorNeeded,
    canCreateInitialLibrary,
    getPublicConfig,
    getSession,
    issueMapFilter,
    logout,
    type AuthenticatedSession
  } from '$lib/auth';
  import { canViewRuntimeSettings } from '$lib/runtime-settings';
  import LoginView from '$lib/LoginView.svelte';
  import SetupView from '$lib/SetupView.svelte';
  import AccountView from '$lib/AccountView.svelte';
  import AdminView from '$lib/AdminView.svelte';
  import RuntimeSettingsView from '$lib/RuntimeSettingsView.svelte';
  import NextcloudOriginSettings from '$lib/NextcloudOriginSettings.svelte';
  import MapSettings from '$lib/MapSettings.svelte';
  import GalleryView from '$lib/GalleryView.svelte';
  import UploadWorkspace from '$lib/UploadWorkspace.svelte';
  import FoldersView from '$lib/FoldersView.svelte';
  import TrashView from '$lib/TrashView.svelte';
  import {
    PhotoSurfacePreferenceController,
    type GalleryLayout,
    type PhotoSurfacePreferenceSyncState,
    type ThumbnailSize
  } from '$lib/photo-surface-preferences';
  import type { TimelineFolderContext } from '$lib/timeline-query';
  import ActionIcon from '$lib/ActionIcon.svelte';
  import InitialOnboardingView from '$lib/InitialOnboardingView.svelte';
  import OptionalAIOnboardingCard from '$lib/OptionalAIOnboardingCard.svelte';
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
  } from '$lib/catalog-query';
  import { createSearchResult } from '$lib/search-results';
  import { createPlacesWorkspaceController, type PlacesWorkspaceCamera } from '$lib/places-workspace';
  import { getTaxonomy, TaxonomyTagError } from '$lib/taxonomy-tags';
  import { parseStructuredQuery, resolveStructuredTags, type StructuredCommand } from '$lib/structured-query';
  import { BrowserUploadQueue, type UploadQueueItem, type UploadRequest } from '$lib/uploads';

  type Density = 'comfortable' | 'dense';
  type ServiceState = 'checking' | 'ready' | 'unavailable';
  type NavigationID = 'timeline' | 'folders' | 'albums' | 'places' | 'favourites' | 'trash';
  type ViewID = 'timeline' | 'folders' | 'albums' | 'places' | 'trash' | 'account' | 'admin' | 'runtime-settings' | 'nextcloud-origins' | 'map-settings';
  type AuthState = 'checking' | 'setup' | 'anonymous' | 'authenticated' | 'demo';

  const navigation = [
    { id: 'timeline' as const, label: 'Timeline', icon: 'grid' as const },
    { id: 'folders' as const, label: 'Folders', icon: 'folder' as const },
    { id: 'albums' as const, label: 'Albums', icon: 'album' as const },
    { id: 'places' as const, label: 'Places', icon: 'map' as const },
    { id: 'favourites' as const, label: 'Favourites', icon: 'heart' as const },
    { id: 'trash' as const, label: 'Trash', icon: 'trash' as const }
  ] satisfies { id: NavigationID; label: string; icon: 'grid' | 'folder' | 'album' | 'map' | 'heart' | 'trash' }[];

  const moments = [
    {
      id: 'alpine-water',
      title: 'Quiet water below the ridge',
      meta: 'Tatra Mountains · 08:42',
      ratio: '4 / 5',
      gradient:
        'linear-gradient(165deg, #c8d5d0 0%, #7f9b96 31%, #3c5858 32%, #223c42 58%, #d6b284 59%, #76624c 100%)'
    },
    {
      id: 'purple-dusk',
      title: 'Late light over the meadow',
      meta: 'Podlasie · 20:17',
      ratio: '3 / 2',
      gradient:
        'linear-gradient(178deg, #c8b4d7 0%, #8d779e 39%, #5a4a6c 40%, #403b47 61%, #9a8658 62%, #5d663d 100%)'
    },
    {
      id: 'warm-window',
      title: 'Window study',
      meta: 'Warsaw · 14:06',
      ratio: '1 / 1',
      gradient:
        'linear-gradient(125deg, #443c38 0%, #6c5547 42%, #d8ab72 43%, #f0d39a 64%, #827362 65%, #393734 100%)'
    },
    {
      id: 'winter-road',
      title: 'First snow on the forest road',
      meta: 'Kampinos · 09:11',
      ratio: '5 / 4',
      gradient:
        'linear-gradient(155deg, #d9dedc 0%, #aab8b2 42%, #61756e 43%, #53625c 65%, #e4dfd2 66%, #8a7c69 100%)'
    },
    {
      id: 'coastline',
      title: 'North wind',
      meta: 'Hel · 16:31',
      ratio: '3 / 2',
      gradient:
        'linear-gradient(176deg, #d7d4c7 0%, #a8b9ba 46%, #537983 47%, #315867 69%, #dac5a1 70%, #9a7a57 100%)'
    },
    {
      id: 'carlina-study',
      title: 'Carlina study no. 4',
      meta: 'Studio · 11:24',
      ratio: '4 / 5',
      gradient:
        'radial-gradient(circle at 52% 46%, #e8d9b8 0%, #bea775 16%, #655643 17%, #392f29 27%, transparent 28%), linear-gradient(145deg, #a6a185, #4f5d45)'
    },
    {
      id: 'rain-glass',
      title: 'Rain through glass',
      meta: 'Gdańsk · 18:02',
      ratio: '1 / 1',
      gradient:
        'repeating-linear-gradient(104deg, rgba(235,240,236,.45) 0 2px, transparent 2px 23px), linear-gradient(140deg, #879b9d, #354c55 48%, #6d556d)'
    }
  ];

  let density = $state<Density>('comfortable');
  let serviceState = $state<ServiceState>('checking');
  let currentView = $state<ViewID>('timeline');
  let PlacesComponent = $state<Component | null>(null);
  let AlbumsComponent = $state<Component | null>(null);
  let authState = $state<AuthState>('checking');
  let auth = $state<AuthenticatedSession | null>(null);
  let accountMenuOpen = $state(false);
  let logoutPending = $state(false);
  let logoutError = $state('');
  let mapFilterToken = $state('');
  let mapFilterExpiresAt = $state(0);
  let mapFilterScopeKey = $state('');
  let mapFilterRequest: Promise<string> | null = null;
  let mapFilterRequestKey = '';
  let mapFilterRequestController: AbortController | null = null;
  let nextcloudEnabled = $state(false);
  let sourceEnabled = $state(false);
  let galleryEnabled = $state(false);
  let runtimeSettingsEnabled = $state(false);
  let browserUploadEnabled = $state(false);
  let captureTimezoneEnabled = $state(false);
  let captureDateCorrectionEnabled = $state(false);
  let locationAuthorityEnabled = $state(false);
  let captureDateCandidateBackfillEnabled = $state(false);
  let derivativePreparationEnabled = $state(false);
  let taxonomyTagsEnabled = $state(false);
  let albumsEnabled = $state(false);
  let albumCoversEnabled = $state(false);
  let albumCaptionsEnabled = $state(false);
  let albumReorderEnabled = $state(false);
  let smartAlbumsEnabled = $state(false);
  let preferencesEnabled = $state(false);
  let libraryPreferencesEnabled = $state(false);
  let sourceMutationEnabled = $state(false);
  let sourceMutationBatchesEnabled = $state(false);
  let placesResultsEnabled = $state(false);
  let searchResultsEnabled = $state(false);
  let trashViewEnabled = $state(false);
  let retentionPolicyEnabled = $state(false);
  let managedPurgeEnabled = $state(false);
  let nextcloudOriginSettingsEnabled = $state(false);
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
  let timelineBytePrefetchEnabled = $state(true);
  let timelineFolderContext = $state<TimelineFolderContext | null>(null);
  let catalogFilter = $state<CatalogFilter>({});
  let selectedAlbumID = $state<string | null>(null);
  let selectedPlaceResultID = $state<string | null>(null);
  let selectedSearchResultID = $state<string | null>(null);
  let pendingPlacesRestore = $state<PlacesWorkspaceCamera | null>(null);
  let searchInput = $state('');
  let searchPending = $state(false);
  let searchMessage = $state('');
  /** The map setting links to Places with a full page load, because a new map server needs a new content policy. */
  let opensPlaces = false;
  // The browser may only load a map from the server that was chosen when the page was loaded.
  let mapServerChanged = false;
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

  onMount(() => {
    void checkService();
    void checkIdentity();
  });

  const photoSurfacePreferenceController = new PhotoSurfacePreferenceController({
    onStateChange: applyPhotoSurfacePreferenceState,
    onConflict: () => {
      photoSurfacePreferenceMessage = 'Another session changed your display preferences. Reloading the current saved state…';
    },
    onSessionExpired: finishSignOut
  });

  $effect(() => {
    if (authState === 'authenticated' && auth) {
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
    opensPlaces = new URLSearchParams(window.location.search).get('view') === 'places';
    restore();
    catalogURLReady = true;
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

  async function checkService() {
    try {
      const report = await getReadiness();
      serviceState = report.status === 'ready' ? 'ready' : 'unavailable';
    } catch {
      serviceState = 'unavailable';
    }
  }

  async function checkIdentity() {
    try {
      const publicConfig = await getPublicConfig();
      nextcloudEnabled = publicConfig.nextcloud_linking_enabled;
      sourceEnabled = publicConfig.source_management_enabled;
      galleryEnabled = publicConfig.gallery_enabled;
      runtimeSettingsEnabled = publicConfig.runtime_settings_enabled;
      browserUploadEnabled = publicConfig.browser_upload_enabled;
      captureTimezoneEnabled = publicConfig.capture_timezone_enabled;
      captureDateCorrectionEnabled = publicConfig.capture_date_correction_enabled;
      locationAuthorityEnabled = publicConfig.location_authority_enabled === true;
      captureDateCandidateBackfillEnabled = publicConfig.capture_date_candidate_backfill_enabled;
      derivativePreparationEnabled = publicConfig.derivative_preparation_enabled === true;
      taxonomyTagsEnabled = publicConfig.taxonomy_tags_enabled;
      albumsEnabled = publicConfig.albums_enabled === true;
      albumCoversEnabled = publicConfig.album_covers_enabled === true;
      albumCaptionsEnabled = publicConfig.album_captions_enabled === true && albumCoversEnabled;
      albumReorderEnabled = publicConfig.album_reorder_enabled === true;
      smartAlbumsEnabled = publicConfig.smart_albums_enabled === true;
      preferencesEnabled = publicConfig.preferences_enabled === true;
      libraryPreferencesEnabled = publicConfig.library_preferences_enabled === true;
      sourceMutationEnabled = publicConfig.source_mutation_enabled === true;
      sourceMutationBatchesEnabled = publicConfig.source_mutation_batches_enabled === true;
      placesResultsEnabled = publicConfig.places_results_enabled === true;
      if (!placesResultsEnabled && selectedPlaceResultID) {
        clearPlacesWorkspace();
        selectedPlaceResultID = null;
        replaceCatalogURL('timeline', catalogFilter, selectedAlbumID, null);
      } else if (!placesResultsEnabled) {
        clearPlacesWorkspace();
      }
      searchResultsEnabled = publicConfig.search_results_enabled === true;
      if (!searchResultsEnabled && selectedSearchResultID) {
        selectedSearchResultID = null;
        replaceCatalogURL('timeline', catalogFilter, selectedAlbumID, selectedPlaceResultID, null);
      }
      trashViewEnabled = publicConfig.trash_view_enabled === true;
      retentionPolicyEnabled = publicConfig.retention_policy_enabled === true;
      managedPurgeEnabled = publicConfig.managed_purge_enabled === true;
      nextcloudOriginSettingsEnabled = publicConfig.nextcloud_origin_settings_enabled === true;
      if (!nextcloudOriginSettingsEnabled && currentView === 'nextcloud-origins') {
        currentView = 'timeline';
      }
      if (!trashViewEnabled && currentView === 'trash') {
        currentView = 'timeline';
        replaceCatalogURL('timeline', catalogFilter, selectedAlbumID);
      }
      if (!preferencesEnabled && (catalogFilter.favorite || catalogFilter.ratingMin !== undefined)) {
        const { favorite: _favorite, ratingMin: _ratingMin, ...safeFilter } = catalogFilter;
        clearPlacesWorkspace();
        catalogFilter = safeFilter;
        replaceCatalogURL(currentView === 'folders' ? 'folders' : 'timeline', catalogFilter);
      }
      if (!libraryPreferencesEnabled && (catalogFilter.libraryFavorite || catalogFilter.libraryRatingMin !== undefined)) {
        const { libraryFavorite: _libraryFavorite, libraryRatingMin: _libraryRatingMin, ...safeFilter } = catalogFilter;
        clearPlacesWorkspace();
        catalogFilter = safeFilter;
        replaceCatalogURL(currentView === 'folders' ? 'folders' : 'timeline', catalogFilter);
      }
      if (!publicConfig.authentication_enabled) {
        clearPlacesWorkspace();
        retireMapFilterWork();
        auth = null;
        sidebarCollapsed = true;
        authState = 'demo';
        return;
      }
      const session = await getSession();
      if (session.authenticated) {
        authenticated(session);
      } else {
        const isNew = await administratorNeeded();
        clearPlacesWorkspace();
        retireMapFilterWork();
        auth = null;
        sidebarCollapsed = true;
        authState = isNew ? 'setup' : 'anonymous';
      }
    } catch {
      clearPlacesWorkspace();
      retireMapFilterWork();
      auth = null;
      sidebarCollapsed = true;
      authState = 'anonymous';
    }
  }

  async function selectView(view: NavigationID | ViewID) {
    if (view === 'places' && mapServerChanged) {
      window.location.assign('/?view=places');
      return;
    }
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
      PlacesComponent = (await import('$lib/PlacesView.svelte')).default;
    }
    if (view === 'albums' && AlbumsComponent === null) {
      AlbumsComponent = (await import('$lib/AlbumsView.svelte')).default;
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

  function authenticated(session: AuthenticatedSession) {
    adoptAuthenticatedSession(session);
    if (!opensPlaces) return;
    opensPlaces = false;
    void selectView('places');
  }

  function adoptAuthenticatedSession(session: AuthenticatedSession) {
    if (auth) {
      retireMapFilterWork();
      if (
        auth.user.id !== session.user.id ||
        auth.session.id !== session.session.id ||
        membershipAuthorityKey(auth) !== membershipAuthorityKey(session)
      ) clearPlacesWorkspace();
    }
    if (!auth || auth.user.id !== session.user.id) sidebarCollapsed = true;
    auth = session;
    authState = 'authenticated';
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
    if (authState !== 'authenticated' || !auth || searchPending) return;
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

  function openPrivateView(view: 'account' | 'admin' | 'runtime-settings' | 'nextcloud-origins' | 'map-settings') {
    // Account administration is unrelated navigation, not an explicit return
    // from the opaque Places result. Do not resurrect its prior workspace if
    // the person later opens Places from the primary rail.
    clearPlacesWorkspace();
    accountMenuOpen = false;
    currentView = view;
  }

  async function signOut() {
    if (!auth || logoutPending) return;
    logoutPending = true;
    logoutError = '';
    try {
      await logout(auth.csrf_token);
      finishSignOut();
    } catch (error) {
      if (error instanceof APIError && error.status === 401) {
        finishSignOut();
      } else {
        logoutError = 'Sign out could not be completed. Your session is still active.';
      }
    } finally {
      logoutPending = false;
    }
  }

  function finishSignOut() {
    photoSurfacePreferenceController.stop();
    auth = null;
    sidebarCollapsed = true;
    timelineFolderContext = null;
    catalogFilter = {};
    selectedAlbumID = null;
    selectedPlaceResultID = null;
    selectedSearchResultID = null;
    clearPlacesWorkspace();
    searchInput = '';
    searchMessage = '';
    retireMapFilterWork();
    authState = 'anonymous';
    currentView = 'timeline';
    replaceCatalogURL('timeline', {}, null, null, null);
    accountMenuOpen = false;
    logoutError = '';
    uploadOpen = false;
    uploadOrigin = null;
    browserUploadQueue?.dispose();
    browserUploadQueue = null;
    browserUploadItems = [];
    galleryLayout = 'mosaic';
    galleryThumbnailSize = 'comfortable';
    galleryDetailsVisible = true;
    photoSurfacePreferenceCanRetry = false;
    photoSurfacePreferenceMessage = '';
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
    if (authState !== 'authenticated' || !auth || !browserUploadEnabled) return;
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
  const taxonomyAdminLibraryIDs = $derived(
    auth?.memberships
      .filter((membership) => membership.role === 'owner' || membership.role === 'manager')
      .map((membership) => membership.library_id) ?? []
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

{#if authState === 'checking'}
  <main class="auth-page" aria-live="polite"><div class="auth-loading"><span class="login-mark">✣</span><strong>Opening Carlina…</strong></div></main>
{:else if authState === 'setup'}
  <SetupView onauthenticated={authenticated} onalreadyset={() => (authState = 'anonymous')} />
{:else if authState === 'anonymous'}
  <LoginView onauthenticated={authenticated} {nextcloudEnabled} />
{:else if authState === 'authenticated' && auth && canCreateInitialLibrary(auth)}
  <div class="onboarding-page">
    <header class="onboarding-header">
      <a class="onboarding-brand" href="/" aria-label="Carlina Gallery home">Carlina</a>
      <div class="onboarding-session">
        <span>Signed in as {auth.user.display_name}</span>
        <button class="secondary-action" type="button" onclick={signOut} disabled={logoutPending}>
          {logoutPending ? 'Signing out…' : 'Sign out'}
        </button>
      </div>
      {#if logoutError}<p class="onboarding-logout-error" role="alert">{logoutError}</p>{/if}
    </header>
    <main class="onboarding-main">
      <InitialOnboardingView {auth} oncompleted={authenticated} />
    </main>
  </div>
{:else}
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
      <strong>{auth?.memberships[0]?.library_name ?? (authState === 'demo' ? 'Design preview' : 'No library assigned')}</strong>
      <span class="library-meta">{auth?.memberships[0]?.role ?? (authState === 'demo' ? 'Fixture catalogue' : 'Ask an administrator for access')}</span>
    </div>

    <div class="rail-footer" role="status">
      <span class:ready={serviceState === 'ready'} class="status-dot" aria-hidden="true"></span>
      <span class:sr-only={sidebarCollapsed} class="rail-service-label">
        {serviceState === 'checking'
          ? 'Connecting…'
          : serviceState === 'ready'
            ? 'Service ready'
            : 'Service unavailable'}
      </span>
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
          disabled={authState !== 'authenticated' || !auth || searchPending}
          aria-describedby="gallery-search-command-help"
          placeholder="Search ideas, or use after:, before:, tag:, OR…"
        />
        <kbd>⌘ K</kbd>
      </form>
      <span id="gallery-search-command-help" class="sr-only">Plain text uses semantic search. Use Refine to search descriptions, visible text, tags and filenames. Commands support after, before, name, tag, under, sort, AND, and uppercase OR between two to four clauses. Lowercase “or” is not an operator.</span>
      {#if searchMessage}<p class="topbar-search-message" role="status" aria-live="polite">{searchMessage}</p>{/if}

      <div class="top-actions">
        {#if authState === 'authenticated' && auth && browserUploadEnabled}
          <button class="upload-action" type="button" aria-label="Upload photos" title="Upload photos" onclick={(event) => requestUpload({ opener: event.currentTarget as HTMLElement })}>
            <svg viewBox="0 0 24 24" aria-hidden="true">
              <path d="M12 16V4"></path>
              <path d="m8 8 4-4 4 4"></path>
              <path d="M5 14v4a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2v-4"></path>
              <path d="M19 5v4M17 7h4"></path>
            </svg>
          </button>
        {/if}
        <button class="icon-button" type="button" aria-label="View background jobs">
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <path d="M4 12a8 8 0 1 0 2.4-5.7"></path>
            <path d="M4 5v5h5"></path>
          </svg>
        </button>
        <div class="account-control">
          <button class="avatar" type="button" aria-label="Open account menu" aria-expanded={accountMenuOpen} onclick={() => (accountMenuOpen = !accountMenuOpen)}>{initials()}</button>
          {#if accountMenuOpen && auth}
            <div class="account-menu">
              <div><strong>{auth.user.display_name}</strong><span>@{auth.user.username ?? 'external'}</span></div>
              <button type="button" onclick={() => openPrivateView('account')}>Account and libraries</button>
              {#if auth.user.system_role === 'admin'}
                <button type="button" onclick={() => openPrivateView('admin')}>People and access</button>
              {/if}
              {#if canViewRuntimeSettings(auth.user.system_role, runtimeSettingsEnabled)}
                <button type="button" onclick={() => openPrivateView('runtime-settings')}>AI providers</button>
              {/if}
              {#if auth.user.system_role === 'admin' && nextcloudOriginSettingsEnabled}
                <button type="button" onclick={() => openPrivateView('nextcloud-origins')}>Nextcloud servers</button>
              {/if}
              {#if auth.user.system_role === 'admin'}
                <button type="button" onclick={() => openPrivateView('map-settings')}>Map</button>
              {/if}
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
      {#if currentView === 'account' && auth}
        <AccountView
          {auth}
          {nextcloudEnabled}
          {sourceEnabled}
          {captureTimezoneEnabled}
          {captureDateCandidateBackfillEnabled}
          {derivativePreparationEnabled}
          semanticSearchEnabled={searchResultsEnabled}
          onopenproviders={runtimeSettingsEnabled ? () => openPrivateView('runtime-settings') : undefined}
          {taxonomyTagsEnabled}
          {taxonomyAdminLibraryIDs}
        />
        <OptionalAIOnboardingCard
          {auth}
          {runtimeSettingsEnabled}
          onopenruntime={() => openPrivateView('runtime-settings')}
        />
      {:else if currentView === 'admin' && auth && auth.user.system_role === 'admin'}
        <AdminView {auth} />
      {:else if currentView === 'runtime-settings' && auth && canViewRuntimeSettings(auth.user.system_role, runtimeSettingsEnabled)}
        <RuntimeSettingsView {auth} {runtimeSettingsEnabled} onopenlibraries={() => openPrivateView('account')} />
      {:else if currentView === 'nextcloud-origins' && auth && auth.user.system_role === 'admin' && nextcloudOriginSettingsEnabled}
        <NextcloudOriginSettings {auth} {nextcloudOriginSettingsEnabled} />
      {:else if currentView === 'map-settings' && auth?.user.system_role === 'admin'}
        <MapSettings {auth} onsaved={() => (mapServerChanged = true)} />
      {:else if currentView === 'trash' && authState === 'authenticated' && auth && trashViewEnabled}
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
      {:else if currentView === 'albums' && authState === 'authenticated' && auth && albumsEnabled}
        {#if AlbumsComponent}
          <AlbumsComponent memberships={auth.memberships} csrfToken={auth.csrf_token} enabled={albumsEnabled} browserUploadEnabled={browserUploadEnabled} onuploadrequest={requestUpload} {albumCoversEnabled} {albumCaptionsEnabled} {albumReorderEnabled} {smartAlbumsEnabled} {editableLibraryIDs} {captureDateCorrectionEnabled} {locationAuthorityEnabled} {tagEditableLibraryIDs} {preferencesEnabled} {libraryPreferencesEnabled} {sourceMutationEnabled} reviewPregenerationEnabled={derivativePreparationEnabled} {albumWriteLibraryIDs} taxonomyTagsEnabled={taxonomyTagsEnabled} layout={galleryLayout} thumbnailSize={galleryThumbnailSize} showDetails={galleryDetailsVisible} onlayoutchange={setGalleryLayout} onthumbnailsizechange={setGalleryThumbnailSize} ondetailschange={setGalleryDetailsVisible} onbrowsetimeline={openAlbumInTimeline} onsessionexpired={finishSignOut} />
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
            onchoosemap={auth?.user.system_role === 'admin' ? () => openPrivateView('map-settings') : undefined}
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
            reviewPregenerationEnabled={derivativePreparationEnabled}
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
      {:else if currentView === 'folders' && authState === 'authenticated' && auth}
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
      {:else if authState === 'authenticated' && auth}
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
          {timelineBytePrefetchEnabled}
          onlayoutchange={setGalleryLayout}
          onthumbnailsizechange={setGalleryThumbnailSize}
          ondetailschange={setGalleryDetailsVisible}
          ontimelinebyteprefetchchange={(enabled) => (timelineBytePrefetchEnabled = enabled)}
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
      {:else}
      <section class="page-heading" aria-labelledby="timeline-title">
        <div>
          <span class="eyebrow">Your photographs</span>
          <h1 id="timeline-title">Timeline</h1>
          <p>A quiet catalogue of moments, arranged by when they happened.</p>
        </div>

        <div class="view-controls" aria-label="Gallery density">
          <button
            class:active={density === 'comfortable'}
            type="button"
            aria-label="Comfortable gallery"
            aria-pressed={density === 'comfortable'}
            onclick={() => (density = 'comfortable')}
          >
            <svg viewBox="0 0 24 24" aria-hidden="true">
              <rect x="3" y="3" width="7" height="7"></rect>
              <rect x="14" y="3" width="7" height="7"></rect>
              <rect x="3" y="14" width="7" height="7"></rect>
              <rect x="14" y="14" width="7" height="7"></rect>
            </svg>
          </button>
          <button
            class:active={density === 'dense'}
            type="button"
            aria-label="Dense gallery"
            aria-pressed={density === 'dense'}
            onclick={() => (density = 'dense')}
          >
            <svg viewBox="0 0 24 24" aria-hidden="true">
              <path d="M3 4h18M3 9h18M3 14h18M3 19h18"></path>
            </svg>
          </button>
        </div>
      </section>

      <section class="date-group" aria-labelledby="august-heading">
        <div class="date-heading">
          <div>
            <h2 id="august-heading">August 2026</h2>
            <span>7 photographs</span>
          </div>
          <button type="button">Select</button>
        </div>

        <div class:dense={density === 'dense'} class="photo-grid">
          {#each moments as moment (moment.title)}
            <article class="photo-card">
              <button type="button" aria-label={`Open ${moment.title}`}>
                <span
                  class="photo-surface"
                  style:background={moment.gradient}
                  style:aspect-ratio={density === 'dense' ? '1 / 1' : moment.ratio}
                >
                  <span class="format-chip">JXL</span>
                </span>
                <span class="photo-caption">
                  <strong>{moment.title}</strong>
                  <span>{moment.meta}</span>
                </span>
              </button>
            </article>
          {/each}
        </div>
      </section>
      {/if}
    </div>
  </main>
  {#if authState === 'authenticated' && auth && browserUploadEnabled}
  <UploadWorkspace
    open={uploadOpen}
    queue={browserUploadQueue}
    items={browserUploadItems}
    onrequestclose={closeUploadWorkspace}
  />
  {/if}
</div>
{/if}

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
