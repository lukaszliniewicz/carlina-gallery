<script lang="ts">
  import { onMount, tick } from 'svelte';
  import type { GeoJSONSource, Map as MapLibreMap, MapOptions } from 'maplibre-gl';
  import {
    requestDerivatives,
    type DerivativeFormat,
    type GalleryDerivative,
    type OrdinaryGalleryRecipe,
    type TimelineItem
  } from './gallery';
  import { formatCaptureMetadata } from './capture-facts';
  import { formatsForRecipe, initialRequestFormats, nextFallbackFormat } from './derivative-renditions';
  import {
    getMapConfig,
    getMapViewport,
    MAPLIBRE_WORKER_URL,
    normalizeMapBounds,
    type MapConfig,
    type MapFeature,
    type MapViewport,
    type RawMapBounds
  } from '$lib/maps';
  import { createPlacesResult } from '$lib/places-results';
  import PlacesFilmstrip from '$lib/PlacesFilmstrip.svelte';
  import {
    boundPlacesFilmstripPointIDs,
    createPlacesFilmstripRequest,
    getPlacesFilmstrip,
    MAX_PLACES_FILMSTRIP_ITEMS,
    type PlacesFilmstripItem,
    type PlacesFilmstripRequest
  } from '$lib/places-filmstrip';
  import {
    MapInitializationTimeoutError,
    MapStyleLoadError,
    runMapInitialization,
    waitForAnimationFrame,
    waitForMapLoad
  } from '$lib/places';
  import ReviewWorkspace from './ReviewWorkspace.svelte';
  import { normalizePlacesWorkspaceCamera, type PlacesWorkspaceCamera } from './places-workspace';
  import type { UploadRequest } from './uploads';

  export type PlacesCameraSnapshot = PlacesWorkspaceCamera;

  let {
    filterToken = '',
    getFilterToken,
    mapFilterKey = '',
    placesResultsEnabled = false,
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
    browserUploadEnabled = false,
    onuploadrequest = () => {},
    oncorrectionchange = () => {},
    onpreferencechange = () => {},
    onlibrarypreferencechange = () => {},
    onsourcemutationchange = () => {},
    onalbummembershipchange = () => {},
    ondynamicmembershipchange = () => {},
    onbrowsetimeline = () => {},
    restoreCamera = null,
    onrestoreconsumed = () => {}
  }: {
    filterToken?: string;
    getFilterToken?: (force: boolean, signal?: AbortSignal) => Promise<string>;
    mapFilterKey?: string;
    placesResultsEnabled?: boolean;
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
    browserUploadEnabled?: boolean;
    onuploadrequest?: (request: UploadRequest) => void;
    oncorrectionchange?: () => void;
    onpreferencechange?: () => void;
    onlibrarypreferencechange?: () => void;
    onsourcemutationchange?: () => void;
    onalbummembershipchange?: () => void;
    ondynamicmembershipchange?: () => void;
    onbrowsetimeline?: (resultID: string, cameraSnapshot: PlacesCameraSnapshot) => void;
    restoreCamera?: PlacesCameraSnapshot | null;
    onrestoreconsumed?: () => void;
  } = $props();

  type MapState = 'loading' | 'ready' | 'disabled' | 'webgl-unavailable' | 'error';
  const MAX_COMPANION_FEATURES = 100;

  let mapContainer: HTMLDivElement;
  let map: MapLibreMap | undefined;
  let mapConfig = $state<MapConfig | null>(null);
  let mapState = $state<MapState>('loading');
  let message = $state('Preparing the map…');
  let features = $state<MapFeature[]>([]);
  let selectedID = $state('');
  let currentMapFilterToken = $state('');
  let currentBounds = $state<RawMapBounds | null>(null);
  let viewportTruncated = $state(false);
  let placesResultState = $state<'idle' | 'creating' | 'error'>('idle');
  let placesResultMessage = $state('');
  let filmstripItems = $state<PlacesFilmstripItem[]>([]);
  let filmstripCount = $state(0);
  let filmstripTruncated = $state(false);
  let filmstripState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let filmstripKind = $state<PlacesFilmstripRequest['kind']>('points');
  let filmstripMessage = $state('');
  let filmstripSelectedFeatureID = $state('');
  let filmstripAnchorFeatureID = $state('');
  let reviewItems = $state<TimelineItem[]>([]);
  let reviewSelectedIndex = $state(-1);
  let reviewOrigin = $state<HTMLElement | null>(null);
  let reviewPreviewState = $state<'idle' | 'loading' | 'ready' | 'error'>('idle');
  let reviewPreviewMessage = $state('');
  let reviewPreviewController: AbortController | null = null;
  let reviewPreviewGeneration = 0;
  let reviewMutationState = $state<'none' | 'reconcile' | 'source'>('none');
  let restoreCandidatePending = '';
  let restoreConsumed = false;
  let componentDisposed = false;
  let viewportRequestGeneration = 0;
  let authorityGeneration = 0;
  let filmstripRequestGeneration = 0;
  let observedMapFilterKey = '';
  let mounted = false;
  let placesHeading: HTMLHeadingElement;
  let refreshViewportHandler: (() => Promise<boolean>) | null = null;
  let viewportRequestController: AbortController | null = null;
  let placesResultRequestController: AbortController | null = null;
  let filmstripRequestController: AbortController | null = null;

  const locatedCount = $derived(features.reduce((count, feature) => count + feature.properties.count, 0));
  const companionFeatures = $derived.by(() => {
    const firstFeatures = features.slice(0, MAX_COMPANION_FEATURES);
    const selectedFeature = selectedID ? features.find((feature) => feature.id === selectedID) : undefined;
    if (!selectedFeature || firstFeatures.some((feature) => feature.id === selectedFeature.id)) return firstFeatures;
    return [...firstFeatures.slice(0, MAX_COMPANION_FEATURES - 1), selectedFeature];
  });
  const companionFeatureCount = $derived(companionFeatures.length);
  const companionSelectionPinned = $derived(
    selectedID !== '' && features.slice(MAX_COMPANION_FEATURES).some((feature) => feature.id === selectedID)
  );
  const reviewContextDescription = $derived.by(() => {
    if (!reviewItems.length) return '';
    const subject = filmstripKind === 'cluster' ? 'at this location' : 'in this map view';
    return filmstripTruncated || filmstripCount > reviewItems.length
      ? `Reviewing ${reviewItems.length} loaded photographs ${subject}; ${filmstripCount} are available.`
      : `Reviewing ${reviewItems.length} loaded photographs ${subject}.`;
  });

  onMount(() => {
    mounted = true;
    observedMapFilterKey = mapFilterKey;
    componentDisposed = false;
    const initialRestore = normalizePlacesCameraSnapshot(restoreCamera);
    restoreCandidatePending = initialRestore?.selectedFeatureID ?? '';
    const initializationController = new AbortController();

    async function initialize() {
      try {
        const configuredMap = await getMapConfig();
        mapConfig = configuredMap;
        if (!configuredMap.enabled || !configuredMap.profile) {
          clearMapAuthority();
          mapState = 'disabled';
          message = 'No open-map profile is configured yet.';
          if (initialRestore) focusPlacesHeadingSoon();
          return;
        }
        if (!supportsWebGL2()) {
          clearMapAuthority();
          mapState = 'webgl-unavailable';
          message = 'This browser cannot create the WebGL2 map. The location list remains available.';
          if (initialRestore) focusPlacesHeadingSoon();
          return;
        }
        const profile = configuredMap.profile;

        await runMapInitialization(
          async (signal) => {
            const [{ Map, NavigationControl, AttributionControl, setWorkerUrl }] = await Promise.all([
              import('maplibre-gl'),
              import('maplibre-gl/dist/maplibre-gl.css')
            ]);
            if (signal.aborted) return;
            setWorkerUrl(MAPLIBRE_WORKER_URL);

            await waitForAnimationFrame(signal);
            if (signal.aborted) return;
            const mapBounds = mapContainer.getBoundingClientRect();
            if (mapBounds.width < 1 || mapBounds.height < 1) {
              throw new Error('map container has no layout size');
            }

            const mapOptions: MapOptions = {
              container: mapContainer,
              style: profile.style_url,
              center: profile.center,
              zoom: profile.initial_zoom,
              attributionControl: false
            };
            if (initialRestore) {
              mapOptions.center = initialRestore.center;
              mapOptions.zoom = Math.min(profile.max_zoom ?? 22, Math.max(profile.min_zoom ?? 0, initialRestore.zoom));
            }
            if (profile.bounds) {
              mapOptions.maxBounds = [
                [profile.bounds[0], profile.bounds[1]],
                [profile.bounds[2], profile.bounds[3]]
              ];
            }
            if (profile.min_zoom !== undefined) mapOptions.minZoom = profile.min_zoom;
            if (profile.max_zoom !== undefined) mapOptions.maxZoom = profile.max_zoom;
            const activeMap = new Map(mapOptions);
            map = activeMap;
            activeMap.addControl(new NavigationControl({ showCompass: false }), 'top-right');
            activeMap.addControl(new AttributionControl({ compact: false }), 'bottom-right');
            await waitForMapLoad(activeMap, signal);
            if (signal.aborted || componentDisposed || map !== activeMap) return;
            activeMap.on('error', () => {
              if (componentDisposed || map !== activeMap) return;
              clearMapAuthority();
              map = undefined;
              try {
                activeMap.remove();
              } catch {
                // A resource failure can leave only part of MapLibre initialized.
              }
              mapState = 'error';
              message = 'The configured map style or resources could not be loaded. Check the map configuration and try again.';
            });
            installPhotoLayers(activeMap);
            mapState = 'ready';
            message = filterToken || getFilterToken
              ? 'Showing authorized photo locations.'
              : 'The basemap is ready. Sign in to load authorized photo locations.';
            if (filterToken || getFilterToken) void refreshViewport();
            activeMap.on('moveend', () => {
              if (filterToken || getFilterToken) void refreshViewport();
            });
          },
          { signal: initializationController.signal }
        );
      } catch (error) {
        if (componentDisposed) return;
        console.error('Places map initialization failed', error);
        clearMapAuthority();
        const failedMap = map;
        map = undefined;
        try {
          failedMap?.remove();
        } catch {
          // A constructor failure can leave only part of MapLibre initialized.
        }
        mapState = 'error';
        message = error instanceof MapInitializationTimeoutError
          ? 'The map did not finish initializing. Check the configured style and try again.'
          : error instanceof MapStyleLoadError
            ? 'The configured map style could not be loaded.'
            : 'Places could not load its map configuration.';
        if (initialRestore) focusPlacesHeadingSoon();
      } finally {
        consumeRestoreSnapshot();
      }
    }

    async function refreshViewport(): Promise<boolean> {
      if (!map) return false;
      clearFilmstrip(false);
      viewportRequestController?.abort();
      const requestController = new AbortController();
      viewportRequestController = requestController;
      const generation = ++viewportRequestGeneration;
      const bounds = map.getBounds();
      try {
        let activeToken = getFilterToken ? await getFilterToken(false, requestController.signal) : filterToken;
        if (!activeToken) {
          clearMapAuthority();
          return false;
        }
        const queryBounds = {
          west: bounds.getWest(),
          south: bounds.getSouth(),
          east: bounds.getEast(),
          north: bounds.getNorth()
        };
        let viewport: MapViewport;
        try {
          viewport = await getMapViewport(activeToken, queryBounds, map.getZoom(), fetch, requestController.signal);
        } catch (error) {
          // A superseded request must not force-refresh the shared token: its
          // abort may otherwise retire the successor authority as well.
          if (!getFilterToken || requestController.signal.aborted || generation !== viewportRequestGeneration) throw error;
          activeToken = await getFilterToken(true, requestController.signal);
          viewport = await getMapViewport(activeToken, queryBounds, map.getZoom(), fetch, requestController.signal);
        }
        if (componentDisposed || generation !== viewportRequestGeneration || !map) return false;
        const previousSelectedID = selectedID;
        const restoredSelectedID = restoreCandidatePending && viewport.features.some((feature) => feature.id === restoreCandidatePending)
          ? restoreCandidatePending
          : '';
        const nextSelectedID = restoredSelectedID || (selectedID && viewport.features.some((feature) => feature.id === selectedID)
          ? selectedID
          : '');
        restoreCandidatePending = '';
        features = viewport.features;
        selectedID = nextSelectedID;
        currentMapFilterToken = activeToken;
        currentBounds = queryBounds;
        viewportTruncated = viewport.truncated;
        updatePhotoSource(map, viewport);
        message = viewport.truncated
          ? 'Zoom in to reveal all photo locations in this area.'
          : `${locatedCount} located ${locatedCount === 1 ? 'photo' : 'photos'} in view.`;
        if (previousSelectedID && !nextSelectedID) focusPlacesHeadingSoon();
        return true;
      } catch {
        if (componentDisposed || generation !== viewportRequestGeneration) return false;
        message = 'Authorized photo locations could not be loaded.';
        return false;
      } finally {
        if (viewportRequestController === requestController) viewportRequestController = null;
      }
    }

    refreshViewportHandler = refreshViewport;

    void initialize();
    return () => {
      componentDisposed = true;
      initializationController.abort();
      viewportRequestController?.abort();
      placesResultRequestController?.abort();
      filmstripRequestController?.abort();
      destroyReviewSession();
      refreshViewportHandler = null;
      mounted = false;
      viewportRequestGeneration += 1;
      authorityGeneration += 1;
      map?.remove();
      map = undefined;
    };
  });

  $effect(() => {
    if (!mounted || mapFilterKey === observedMapFilterKey) return;
    observedMapFilterKey = mapFilterKey;
    clearMapAuthority();
    if (mapState === 'ready' && (filterToken || getFilterToken)) refreshViewportHandler?.();
  });

  function clearMapAuthority() {
    const recoverFocus = typeof document !== 'undefined' &&
      document.activeElement?.closest('.places-filmstrip-shell') !== null;
    authorityGeneration += 1;
    viewportRequestGeneration += 1;
    clearFilmstrip(recoverFocus);
    viewportRequestController?.abort();
    placesResultRequestController?.abort();
    features = [];
    selectedID = '';
    currentMapFilterToken = '';
    currentBounds = null;
    viewportTruncated = false;
    placesResultState = 'idle';
    placesResultMessage = '';
    try {
      const source = map?.getSource('carlina-photos') as GeoJSONSource | undefined;
      source?.setData({ type: 'FeatureCollection', features: [] });
    } catch {
      // A failed or partially constructed map has no usable overlay source.
    }
  }

  function clearFilmstrip(recoverFocus: boolean) {
    const reviewWasOpen = reviewItems.length > 0;
    filmstripRequestGeneration += 1;
    filmstripRequestController?.abort();
    filmstripRequestController = null;
    destroyReviewSession();
    filmstripItems = [];
    filmstripCount = 0;
    filmstripTruncated = false;
    filmstripState = 'idle';
    filmstripMessage = '';
    filmstripSelectedFeatureID = '';
    filmstripAnchorFeatureID = '';
    if (recoverFocus || reviewWasOpen) focusPlacesHeadingSoon();
  }

  async function showPhotosHere() {
    if (
      !placesResultsEnabled ||
      mapState !== 'ready' ||
      !currentMapFilterToken ||
      !currentBounds ||
      !map ||
      !csrfToken ||
      placesResultState === 'creating'
    ) return;
    placesResultState = 'creating';
    placesResultMessage = '';
    const generation = authorityGeneration;
    const requestController = new AbortController();
    placesResultRequestController = requestController;
    try {
      const activeToken = getFilterToken ? await getFilterToken(false, requestController.signal) : currentMapFilterToken;
      if (componentDisposed || generation !== authorityGeneration) {
        placesResultState = 'idle';
        placesResultMessage = '';
        return;
      }
      if (mapState !== 'ready' || !activeToken || !map) {
        clearMapAuthority();
        return;
      }
      currentMapFilterToken = activeToken;
      const cameraSnapshot = capturePlacesCameraSnapshot(map, selectedID);
      if (!cameraSnapshot) {
        placesResultState = 'error';
        placesResultMessage = 'The current map camera could not be saved. Try again or return to Places.';
        return;
      }
      const liveBounds = map.getBounds();
      const resultID = await createPlacesResult(activeToken, normalizeMapBounds({
        west: liveBounds.getWest(),
        south: liveBounds.getSouth(),
        east: liveBounds.getEast(),
        north: liveBounds.getNorth()
      }), csrfToken, fetch, requestController.signal);
      if (componentDisposed || generation !== authorityGeneration || mapState !== 'ready') {
        placesResultState = 'idle';
        placesResultMessage = '';
        return;
      }
      placesResultState = 'idle';
      onbrowsetimeline(resultID, cameraSnapshot);
    } catch {
      if (componentDisposed || generation !== authorityGeneration) {
        placesResultState = 'idle';
        placesResultMessage = '';
        return;
      }
      placesResultState = 'error';
      placesResultMessage = 'These map results could not be opened. Try again or return to Places.';
    } finally {
      if (placesResultRequestController === requestController) placesResultRequestController = null;
    }
  }

  function supportsWebGL2(): boolean {
    try {
      return document.createElement('canvas').getContext('webgl2') !== null;
    } catch {
      return false;
    }
  }

  function installPhotoLayers(activeMap: MapLibreMap) {
    activeMap.addSource('carlina-photos', {
      type: 'geojson',
      // MapLibre keeps only numeric feature ids, and ours are text.
      promoteId: 'fid',
      data: { type: 'FeatureCollection', features: [] }
    });
    activeMap.addLayer({
      id: 'carlina-clusters',
      type: 'circle',
      source: 'carlina-photos',
      filter: ['==', ['get', 'kind'], 'cluster'],
      paint: {
        'circle-color': ['case', ['boolean', ['feature-state', 'selected'], false], '#9d6f38', '#70507d'],
        'circle-radius': ['case', ['boolean', ['feature-state', 'selected'], false], 23, ['step', ['get', 'count'], 16, 10, 21, 100, 27]],
        'circle-stroke-color': ['case', ['boolean', ['feature-state', 'selected'], false], '#f5d17e', '#fbf8f2'],
        'circle-stroke-width': ['case', ['boolean', ['feature-state', 'selected'], false], 3, 2]
      }
    });
    activeMap.addLayer({
      id: 'carlina-cluster-counts',
      type: 'symbol',
      source: 'carlina-photos',
      filter: ['==', ['get', 'kind'], 'cluster'],
      layout: { 'text-field': ['to-string', ['get', 'count']], 'text-size': 11 },
      paint: { 'text-color': '#ffffff' }
    });
    activeMap.addLayer({
      id: 'carlina-points',
      type: 'circle',
      source: 'carlina-photos',
      filter: ['==', ['get', 'kind'], 'photo'],
      paint: {
        'circle-color': ['case', ['boolean', ['feature-state', 'selected'], false], '#9d6f38', ['case', ['==', ['get', 'precision'], 'coarse'], '#9a8658', '#51365c']],
        'circle-radius': ['case', ['boolean', ['feature-state', 'selected'], false], 10, 7],
        'circle-stroke-color': ['case', ['boolean', ['feature-state', 'selected'], false], '#f5d17e', '#fbf8f2'],
        'circle-stroke-width': ['case', ['boolean', ['feature-state', 'selected'], false], 3, 2]
      }
    });
    for (const layer of ['carlina-clusters', 'carlina-points']) {
      activeMap.on('click', layer, (event) => {
        const id: unknown = event.features?.[0]?.properties.fid;
        const feature = features.find((candidate) => candidate.id === id);
        if (feature) activateFeature(feature);
      });
      activeMap.on('mouseenter', layer, () => {
        activeMap.getCanvas().style.cursor = 'pointer';
      });
      activeMap.on('mouseleave', layer, () => {
        activeMap.getCanvas().style.cursor = '';
      });
    }
  }

  function updatePhotoSource(activeMap: MapLibreMap, viewport: MapViewport) {
    const source = activeMap.getSource('carlina-photos') as GeoJSONSource | undefined;
    source?.setData({
      type: 'FeatureCollection',
      features: viewport.features.map((feature) => ({
        ...feature,
        properties: { ...feature.properties, fid: feature.id }
      }))
    });
    if (selectedID) updateSelectedMapFeature(activeMap, selectedID);
  }

  function selectFeature(feature: MapFeature) {
    activateFeature(feature);
  }

  function activateFeature(feature: MapFeature) {
    selectedID = feature.id;
    updateSelectedMapFeature(map, feature.id);
    centreOnFeature(feature);
    if (feature.properties.kind === 'cluster') {
      const currentZoom = map?.getZoom() ?? 0;
      const maximumZoom = Math.min(22, mapConfig?.profile?.max_zoom ?? 22);
      if (currentZoom < maximumZoom - 0.001) {
        const targetZoom = Math.min(maximumZoom, currentZoom + 2);
        moveMap(feature.geometry.coordinates, targetZoom);
        return;
      }
      void loadFilmstrip('cluster', feature.id);
      return;
    }
    void loadFilmstrip('points', feature.id);
  }

  function centreOnFeature(feature: MapFeature) {
    if (!map) return;
    if (map.getBounds().contains(feature.geometry.coordinates)) return;
    moveMap(feature.geometry.coordinates);
  }

  function moveMap(center: [number, number], zoom?: number) {
    if (!map) return;
    const camera = zoom === undefined ? { center } : { center, zoom };
    if (prefersReducedMotion()) map.jumpTo(camera);
    else map.easeTo({ ...camera, duration: 350 });
  }

  function prefersReducedMotion(): boolean {
    return typeof window !== 'undefined' && typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  }

  function updateSelectedMapFeature(activeMap: MapLibreMap | undefined, featureID: string) {
    if (!activeMap || !featureID) return;
    try {
      for (const feature of features) {
        activeMap.setFeatureState({ source: 'carlina-photos', id: feature.id }, { selected: feature.id === featureID });
      }
    } catch {
      // A style transition can briefly leave the source unavailable.
    }
  }

  async function loadFilmstrip(
    kind: PlacesFilmstripRequest['kind'],
    featureID: string,
    restoredSelectedFeatureID = ''
  ): Promise<boolean> {
    if (!map || !currentMapFilterToken || !currentBounds) return false;
    const generation = ++filmstripRequestGeneration;
    filmstripRequestController?.abort();
    const requestController = new AbortController();
    filmstripRequestController = requestController;
    filmstripState = 'loading';
    filmstripMessage = '';
    filmstripItems = [];
    filmstripCount = 0;
    filmstripTruncated = false;
    filmstripSelectedFeatureID = kind === 'points' ? featureID : '';
    const liveBounds = map.getBounds();
    const bounds: RawMapBounds = {
      west: liveBounds.getWest(),
      south: liveBounds.getSouth(),
      east: liveBounds.getEast(),
      north: liveBounds.getNorth()
    };
    const pointFeatures = kind === 'points'
      ? features.filter((feature) => feature.properties.kind === 'photo').map((feature) => feature.id)
      : [];
    const points = kind === 'points'
      ? boundPlacesFilmstripPointIDs(
          pointFeatures,
          featureID
        )
      : [];
    const request = kind === 'points'
      ? createPlacesFilmstripRequest('points', bounds, map.getZoom(), points)
      : createPlacesFilmstripRequest('cluster', bounds, map.getZoom(), featureID);
    try {
      let activeToken = getFilterToken ? await getFilterToken(false, requestController.signal) : currentMapFilterToken;
      let filmstrip: Awaited<ReturnType<typeof getPlacesFilmstrip>>;
      try {
        filmstrip = await getPlacesFilmstrip(activeToken, request, fetch, requestController.signal);
      } catch (error) {
        if (!getFilterToken || requestController.signal.aborted || generation !== filmstripRequestGeneration) throw error;
        activeToken = await getFilterToken(true, requestController.signal);
        filmstrip = await getPlacesFilmstrip(activeToken, request, fetch, requestController.signal);
      }
      if (componentDisposed || requestController.signal.aborted || generation !== filmstripRequestGeneration || mapState !== 'ready') return false;
      currentMapFilterToken = activeToken;
      filmstripItems = filmstrip.items.slice(0, MAX_PLACES_FILMSTRIP_ITEMS);
      filmstripKind = filmstrip.kind;
      filmstripCount = filmstrip.kind === 'points' ? pointFeatures.length : filmstrip.released_count;
      filmstripTruncated = filmstrip.kind === 'points'
        ? pointFeatures.length > filmstrip.items.length
        : filmstrip.truncated;
      filmstripAnchorFeatureID = filmstrip.feature_id ?? '';
      if (restoredSelectedFeatureID) {
        filmstripSelectedFeatureID = filmstripItems.some((entry) => entry.feature_id === restoredSelectedFeatureID)
          ? restoredSelectedFeatureID
          : '';
      }
      filmstripState = 'ready';
      filmstripMessage = '';
      return true;
    } catch {
      if (componentDisposed || requestController.signal.aborted || generation !== filmstripRequestGeneration) return false;
      filmstripState = 'error';
      filmstripMessage = 'These photographs could not be loaded. Try again or select the location again.';
      return false;
    } finally {
      if (filmstripRequestController === requestController) filmstripRequestController = null;
    }
  }

  function selectFilmstripItem(entry: PlacesFilmstripItem) {
    if (componentDisposed) return;
    const feature = features.find((candidate) => candidate.id === entry.feature_id && candidate.properties.kind === 'photo');
    if (!feature) {
      // Coincident max-zoom members intentionally have no separate marker.
      // Keep the exact card selection while anchoring it to the aggregate that
      // disclosed the shared released location; never invent coordinates.
      const anchor = features.find((candidate) =>
        candidate.id === filmstripAnchorFeatureID && candidate.properties.kind === 'cluster'
      );
      if (!anchor) {
        filmstripSelectedFeatureID = '';
        filmstripMessage = 'This map selection has changed. Select the location again.';
        return;
      }
      selectedID = anchor.id;
      filmstripSelectedFeatureID = entry.feature_id;
      filmstripMessage = '';
      updateSelectedMapFeature(map, anchor.id);
      centreOnFeature(anchor);
      return;
    }
    selectedID = feature.id;
    filmstripSelectedFeatureID = entry.feature_id;
    updateSelectedMapFeature(map, feature.id);
    centreOnFeature(feature);
  }

  function openPlacesReview(entry: PlacesFilmstripItem, opener: HTMLElement) {
    if (
      componentDisposed ||
      filmstripState !== 'ready' ||
      entry.feature_id !== filmstripSelectedFeatureID
    ) return;
    const selectedIndex = filmstripItems.findIndex((candidate) => candidate.feature_id === entry.feature_id);
    if (selectedIndex < 0 || selectedIndex >= MAX_PLACES_FILMSTRIP_ITEMS) return;

    reviewPreviewController?.abort();
    reviewPreviewController = null;
    reviewPreviewGeneration += 1;
    reviewMutationState = 'none';
    reviewOrigin = opener;
    reviewItems = filmstripItems
      .slice(0, MAX_PLACES_FILMSTRIP_ITEMS)
      .map(({ item }) => ({ ...item, derivatives: item.derivatives.map((derivative) => ({ ...derivative })) }));
    reviewSelectedIndex = selectedIndex;
    const item = reviewItems[selectedIndex];
    if (!item) {
      destroyReviewSession();
      return;
    }
    reviewPreviewState = 'loading';
    reviewPreviewMessage = 'Preparing a display-sized preview…';
    const generation = reviewPreviewGeneration;
    void preparePlacesReviewPreview(item, generation, 'lightbox', initialRequestFormats(item, 'lightbox'));
  }

  function selectPlacesReviewIndex(index: number) {
    if (!reviewItems[index] || index === reviewSelectedIndex) return;
    reviewSelectedIndex = index;
    const item = reviewItems[index]!;
    reviewPreviewController?.abort();
    reviewPreviewController = null;
    const generation = ++reviewPreviewGeneration;
    reviewPreviewState = 'loading';
    reviewPreviewMessage = 'Preparing a display-sized preview…';
    void preparePlacesReviewPreview(item, generation, 'lightbox', initialRequestFormats(item, 'lightbox'));
  }

  async function preparePlacesReviewPreview(
    item: TimelineItem,
    generation: number,
    recipe: OrdinaryGalleryRecipe,
    formats: DerivativeFormat[]
  ) {
    const controller = new AbortController();
    reviewPreviewController = controller;
    try {
      for (let attempt = 0; attempt < 40; attempt += 1) {
        const result = await requestDerivatives(item.asset_id, recipe, formats, csrfToken, fetch, { signal: controller.signal });
        if (!isCurrentPlacesReviewPreview(item, generation, controller) || result.recipe !== recipe || result.revision_id !== item.revision_id) return;
        const ready = result.items.flatMap((candidate) => candidate.derivative ?? [])
          .filter((derivative) => derivative.recipe === recipe);
        if (ready.length) {
          mergePlacesReviewDerivatives(item, ready);
          reviewPreviewState = 'ready';
          reviewPreviewMessage = '';
        }
        const pending = result.items.some((candidate) => candidate.state === 'queued' || candidate.state === 'processing');
        if (!pending) {
          if (!ready.length) {
            reviewPreviewState = 'error';
            reviewPreviewMessage = 'The larger preview could not be generated; the catalogue rendition remains available.';
          }
          return;
        }
        await waitForPlacesReviewPreview(controller.signal, 750);
      }
      if (isCurrentPlacesReviewPreview(item, generation, controller) && reviewPreviewState === 'loading') {
        reviewPreviewMessage = 'The larger preview is still processing; the catalogue rendition remains available.';
      }
    } catch {
      if (!isCurrentPlacesReviewPreview(item, generation, controller)) return;
      reviewPreviewState = 'error';
      reviewPreviewMessage = 'The larger preview could not be requested; the catalogue rendition remains available.';
    } finally {
      if (reviewPreviewController === controller) reviewPreviewController = null;
    }
  }

  function isCurrentPlacesReviewPreview(item: TimelineItem, generation: number, controller: AbortController) {
    const selected = reviewItems[reviewSelectedIndex];
    return !componentDisposed && !controller.signal.aborted && reviewItems.length > 0 &&
      generation === reviewPreviewGeneration && selected?.asset_id === item.asset_id && selected.revision_id === item.revision_id;
  }

  function mergePlacesReviewDerivatives(item: TimelineItem, ready: GalleryDerivative[]) {
    const replacements = new Map(ready.map((derivative) => [`${derivative.recipe}:${derivative.format}`, derivative]));
    reviewItems = reviewItems.map((candidate) => {
      if (candidate.asset_id !== item.asset_id || candidate.revision_id !== item.revision_id) return candidate;
      const retained = candidate.derivatives.filter(
        (derivative) => !replacements.has(`${derivative.recipe}:${derivative.format}`)
      );
      return { ...candidate, derivatives: [...retained, ...ready] };
    });
  }

  function handlePlacesReviewImageError(derivative: GalleryDerivative) {
    if (derivative.recipe === 'zoom') return;
    const item = reviewItems[reviewSelectedIndex];
    if (!item) return;
    const formats = formatsForRecipe(item, derivative.recipe);
    const nextFormat = nextFallbackFormat(formats, derivative.format);
    if (!nextFormat) {
      reviewPreviewState = 'error';
      reviewPreviewMessage = 'A compatible display-sized preview is unavailable.';
      return;
    }
    if (item.derivatives.some((candidate) => candidate.recipe === derivative.recipe && candidate.format === nextFormat)) {
      reviewPreviewState = 'ready';
      reviewPreviewMessage = '';
      return;
    }
    reviewPreviewController?.abort();
    const generation = ++reviewPreviewGeneration;
    reviewPreviewState = 'loading';
    reviewPreviewMessage = 'Trying the next compatible display-sized preview…';
    void preparePlacesReviewPreview(item, generation, derivative.recipe, [nextFormat]);
  }

  function noteReviewReconcile(callback: () => void) {
    if (reviewMutationState === 'none') reviewMutationState = 'reconcile';
    callback();
  }

  function noteReviewSourceMutation(callback: () => void) {
    reviewMutationState = 'source';
    callback();
  }

  async function closePlacesReview() {
    if (!reviewItems.length) return;
    const origin = reviewOrigin;
    const mutation = reviewMutationState;
    const reconcileKind = filmstripKind;
    const reconcileSelectedFeatureID = filmstripSelectedFeatureID;
    const reconcileAnchorFeatureID = filmstripKind === 'cluster'
      ? filmstripAnchorFeatureID
      : filmstripSelectedFeatureID;
    destroyReviewSession();
    if (mutation !== 'none') {
      // Reconcile from a fresh token/viewport. Benign catalogue edits may
      // rehydrate the exact surviving rail below; source mutations remain
      // conservatively clear even when the aggregate location survives.
      const refreshed = await refreshViewportHandler?.();
      if (mutation === 'reconcile' && refreshed && reconcileAnchorFeatureID) {
        const anchorKind = reconcileKind === 'cluster' ? 'cluster' : 'photo';
        const anchorSurvived = features.some((feature) =>
          feature.id === reconcileAnchorFeatureID && feature.properties.kind === anchorKind
        );
        if (anchorSurvived) {
          const rehydrated = await loadFilmstrip(
            reconcileKind,
            reconcileAnchorFeatureID,
            reconcileSelectedFeatureID
          );
          if (rehydrated && filmstripSelectedFeatureID === reconcileSelectedFeatureID) {
            await tick();
            const reviewAction = mapContainer
              ?.closest('.places-workspace')
              ?.querySelector<HTMLButtonElement>('.places-filmstrip-review');
            if (reviewAction?.isConnected && !reviewAction.disabled) {
              reviewAction.focus({ preventScroll: true });
              return;
            }
          }
        }
        clearFilmstrip(false);
      }
      focusPlacesHeadingSoon();
      return;
    }
    await Promise.resolve();
    if (origin?.isConnected && mutation === 'none') {
      origin.focus({ preventScroll: true });
    } else {
      focusPlacesHeadingSoon();
    }
  }

  function destroyReviewSession() {
    reviewPreviewGeneration += 1;
    reviewPreviewController?.abort();
    reviewPreviewController = null;
    reviewItems = [];
    reviewSelectedIndex = -1;
    reviewOrigin = null;
    reviewPreviewState = 'idle';
    reviewPreviewMessage = '';
    reviewMutationState = 'none';
  }

  function focusPlacesHeadingSoon() {
    queueMicrotask(() => placesHeading?.focus({ preventScroll: true }));
  }

  function consumeRestoreSnapshot() {
    if (restoreConsumed || !restoreCamera) return;
    restoreConsumed = true;
    onrestoreconsumed();
  }

  function waitForPlacesReviewPreview(signal: AbortSignal, delay: number) {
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

  function capturePlacesCameraSnapshot(activeMap: MapLibreMap, selectedFeatureID: string): PlacesCameraSnapshot | null {
    try {
      const center = activeMap.getCenter();
      const zoom = activeMap.getZoom();
      const snapshot = {
        center: [center.lng, center.lat] as [number, number],
        zoom,
        ...(selectedFeatureID ? { selectedFeatureID } : {})
      };
      return normalizePlacesCameraSnapshot(snapshot);
    } catch {
      return null;
    }
  }

  function normalizePlacesCameraSnapshot(value: PlacesCameraSnapshot | null | undefined): PlacesCameraSnapshot | null {
    return normalizePlacesWorkspaceCamera(value);
  }
</script>

<section class="places-heading" aria-labelledby="places-title">
  <div>
    <span class="eyebrow">Location library</span>
    <h1 id="places-title" bind:this={placesHeading} tabindex="-1">Places</h1>
    <p>Explore photographs through their authorized GPS locations.</p>
  </div>
  <div class="map-layer-control" aria-label="Map layer">
    <button class="active" type="button" aria-pressed="true">Vector</button>
    <button type="button" disabled title="Configure a compatible raster source first">Satellite</button>
  </div>
</section>

<section class="places-workspace" aria-label="Photo map and location results">
  <div class="map-card">
    <div class="map-canvas" bind:this={mapContainer} aria-label="Photo location map"></div>
    {#if mapState === 'ready' && mapConfig?.profile}
      <div class="map-profile-attribution" aria-label="Basemap attribution">
        {#if mapConfig.profile.attribution_url}
          <a href={mapConfig.profile.attribution_url} target="_blank" rel="noopener noreferrer">{mapConfig.profile.attribution}</a>
        {:else}
          <span>{mapConfig.profile.attribution}</span>
        {/if}
      </div>
    {/if}
    {#if mapState !== 'ready'}
      <div class="map-state" role="status">
        <span class="map-state-mark" aria-hidden="true">⌖</span>
        <strong>{mapState === 'loading' ? 'Loading Places' : 'Map unavailable'}</strong>
        <span>{message}</span>
      </div>
    {/if}
    <div class="map-message" aria-live="polite">{message}</div>
  </div>

  <aside class="places-results" aria-label="Locations in the current map">
      <div class="places-results-heading">
      <div>
        <span class="eyebrow">Current view</span>
        {#if viewportTruncated}
          <strong>Some photo locations in current view</strong>
        {:else}
          <strong>{locatedCount} located {locatedCount === 1 ? 'photo' : 'photos'}</strong>
        {/if}
      </div>
      <button
        type="button"
        aria-busy={placesResultState === 'creating'}
        aria-describedby={placesResultMessage ? 'places-result-message' : undefined}
        disabled={!placesResultsEnabled || mapState !== 'ready' || !currentMapFilterToken || !currentBounds || placesResultState === 'creating'}
        onclick={() => void showPhotosHere()}
      >
        {placesResultState === 'creating' ? 'Opening photos…' : 'Show photos here'}
      </button>
    </div>
    {#if placesResultMessage}<p id="places-result-message" class="form-message error" role="status" aria-live="polite">{placesResultMessage}</p>{/if}

    {#if features.length === 0}
      <div class="places-empty">
        <span aria-hidden="true">◎</span>
        <strong>No authorized locations yet</strong>
        <p>Photos without GPS remain available in Timeline. Hidden locations are never shown here.</p>
      </div>
    {:else}
      <ul class="places-feature-list">
        {#each companionFeatures as feature (feature.id)}
          <li>
            <button
              class:selected={selectedID === feature.id}
              type="button"
              onclick={() => selectFeature(feature)}
            >
              <span class="place-dot" class:coarse={feature.properties.precision === 'coarse'}></span>
              <span>
                <strong>
                  {feature.properties.kind === 'cluster'
                    ? `${feature.properties.count} photographs`
                    : 'Located photograph'}
                </strong>
                <small>{feature.properties.precision === 'coarse' ? 'Approximate location' : 'Exact location'}</small>
              </span>
            </button>
          </li>
        {/each}
      </ul>
      {#if viewportTruncated}
        <p class="places-feature-limit">
          Showing a bounded sample of map locations. Zoom in to narrow the area.
        </p>
      {:else if features.length > companionFeatureCount && companionSelectionPinned}
        <p class="places-feature-limit">
          Showing {companionFeatureCount} of {features.length} map locations, including the selected location. Zoom in to narrow the area.
        </p>
      {:else if features.length > companionFeatureCount}
        <p class="places-feature-limit">
          Showing the first {companionFeatureCount} of {features.length} map locations. Zoom in to narrow the area.
        </p>
      {/if}
    {/if}
    {#if filmstripState === 'loading'}
      <p class="places-filmstrip-status" role="status" aria-live="polite">Loading photographs for this location…</p>
    {:else if filmstripState === 'error'}
      <p class="places-filmstrip-status form-message error" role="status" aria-live="polite">{filmstripMessage}</p>
    {:else if filmstripState === 'ready' && filmstripItems.length}
      <PlacesFilmstrip
        kind={filmstripKind}
        items={filmstripItems}
        count={filmstripCount}
        truncated={filmstripTruncated}
        selectedFeatureID={filmstripSelectedFeatureID}
        onselect={selectFilmstripItem}
        onreview={openPlacesReview}
      />
    {/if}
  </aside>
</section>

{#if reviewItems.length && reviewSelectedIndex >= 0}
  <ReviewWorkspace
    items={reviewItems}
    selectedIndex={reviewSelectedIndex}
    previewState={reviewPreviewState}
    previewMessage={reviewPreviewMessage}
    itemMeta={(item) => `${item.library_name} · ${formatCaptureMetadata(item)}`}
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
    {reviewPregenerationEnabled}
    {browserUploadEnabled}
    {onuploadrequest}
    contextDescription={reviewContextDescription}
    dynamicMembershipContext="places-filmstrip"
    onimageerror={handlePlacesReviewImageError}
    onselect={selectPlacesReviewIndex}
    onclose={closePlacesReview}
    oncorrectionchange={() => noteReviewReconcile(oncorrectionchange)}
    onpreferencechange={() => noteReviewReconcile(onpreferencechange)}
    onlibrarypreferencechange={() => noteReviewReconcile(onlibrarypreferencechange)}
    onalbummembershipchange={() => noteReviewReconcile(onalbummembershipchange)}
    ondynamicmembershipchange={() => noteReviewReconcile(ondynamicmembershipchange)}
    onsourcemutationchange={() => noteReviewSourceMutation(onsourcemutationchange)}
  />
{/if}
