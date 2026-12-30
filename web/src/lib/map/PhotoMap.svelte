<!-- The map itself. It is loaded only on this page, because it is as large as the rest of the gallery together. -->
<script lang="ts" module>
  export type Camera = { center: [number, number]; zoom: number };

  /** Under this name, the browser remembers for which map it has loaded the page again. */
  const reloaded = 'map-reloaded';
</script>

<script lang="ts">
  import type { Map as WorldMap, Marker } from 'maplibre-gl';
  import workerAddress from 'maplibre-gl/dist/maplibre-gl-worker.mjs?url';
  import { mount, onMount, unmount } from 'svelte';
  import { getAppearance } from '../appearance';
  import { OPEN_FREE_MAP_STYLE } from '../maps';
  import { t } from '../text';
  import { around, boxOnScreen, groupsIn, type Box, type Group } from './api';
  import Pin from './Pin.svelte';

  let { style, camera = $bindable(), onopen, onseen }: {
    /** The address of a MapLibre style */
    style: string;
    camera?: Camera;
    onopen: (group: Group) => void;
    /** Says how many photos are in the part that is on the screen, or nothing while nobody knows. */
    onseen: (seen?: { photos: number; box: Box }) => void;
  } = $props();

  let place: HTMLDivElement;
  let problem = $state('');
  /** The map is there, but not the photos in this part of it. */
  let unknown = $state(false);
  let map: WorldMap | undefined;
  let MarkerOf: typeof Marker;
  let asked: AbortController | undefined;
  const chosen = getAppearance();
  const dark = chosen === 'system' ? matchMedia('(prefers-color-scheme: dark)').matches : chosen === 'dark';
  // Only the map shows them, so nothing on the page has to follow.
  // eslint-disable-next-line svelte/prefer-svelte-reactivity
  const pins = new Map<string, { element: HTMLElement; remove: () => void }>();

  /** Asks again for the photos in the part that is on the screen. */
  export async function refresh() {
    if (!map) return;
    asked?.abort();
    const { signal } = (asked = new AbortController());
    onseen();
    const bounds = map.getBounds();
    const box = boxOnScreen(bounds.getWest(), bounds.getSouth(), bounds.getEast(), bounds.getNorth());
    try {
      const { photos, groups } = await groupsIn(Math.max(0, Math.round(map.getZoom())), box, signal);
      unknown = false;
      show(groups);
      onseen({ photos, box });
    } catch {
      if (!signal.aborted) unknown = true;
    }
  }

  function show(groups: Group[]) {
    // A group that has not changed keeps its pin, so that nothing flickers and the keyboard stays where it is.
    const wanted = new Map(groups.map((group) => [JSON.stringify(group), group]));
    for (const [key, { remove }] of pins) {
      if (wanted.has(key)) continue;
      remove();
      pins.delete(key);
    }
    for (const [key, group] of wanted) {
      if (pins.has(key)) continue;
      const element = document.createElement('div');
      const pin = mount(Pin, { target: element, props: { group, onopen } });
      const marker = new MarkerOf({ element }).setLngLat([group.longitude, group.latitude]).addTo(map!);
      // The button inside has a name of its own.
      for (const name of ['aria-label', 'role', 'tabindex']) element.removeAttribute(name);
      pins.set(key, { element, remove: () => {
        marker.remove();
        void unmount(pin);
      } });
    }
    // The largest groups come first, and lie above the others.
    [...wanted.keys()].forEach((key, index) => (pins.get(key)!.element.style.zIndex = String(wanted.size - index)));
  }

  onMount(() => {
    const under = new AbortController();
    // The browser learns when a page is loaded which map server it may ask. In a tab from before somebody chose this map,
    // it has to load the page again. Afterwards it may ask. If something else forbids it, another time would not help.
    document.addEventListener('securitypolicyviolation', ({ blockedURI }) => {
      if (!URL.canParse(blockedURI) || new URL(blockedURI).origin !== new URL(style).origin) return;
      if (sessionStorage.getItem(reloaded) === style) return void (problem = t.places.noServer);
      sessionStorage.setItem(reloaded, style);
      location.reload();
    }, { signal: under.signal });
    void start(under.signal);
    return () => {
      under.abort();
      asked?.abort();
      for (const { remove } of pins.values()) remove();
      map?.remove();
      map = undefined;
    };
  });

  async function start(signal: AbortSignal) {
    try {
      const [{ Map: World, Marker: One, NavigationControl, setWorkerUrl }] = await Promise.all([
        import('maplibre-gl'), import('maplibre-gl/dist/maplibre-gl.css')
      ]);
      const area = camera ? undefined : around((await groupsIn(0, undefined, signal)).groups);
      if (signal.aborted) return;
      setWorkerUrl(workerAddress);
      MarkerOf = One;
      map = new World({
        container: place, style: dark && style === OPEN_FREE_MAP_STYLE ? style.replace('liberty', 'dark') : style,
        ...(camera ?? { center: [10, 30], zoom: 1 }), ...(area && { bounds: area, fitBoundsOptions: { padding: 70, maxZoom: 11 } }),
        maxZoom: 19, dragRotate: false, pitchWithRotate: false, touchPitch: false, locale: t.places.map
      });
      map.touchZoomRotate.disableRotation();
      map.addControl(new NavigationControl({ showCompass: false }), 'top-right');
      let loaded = false;
      map.on('load', () => {
        loaded = true;
        problem = '';
      });
      // Later on, a missing piece of the map is no reason to say anything.
      map.on('error', () => {
        if (!loaded) problem = t.places.noServer;
      });
      map.on('moveend', () => {
        const { lng, lat } = map!.getCenter();
        camera = { center: [lng, lat], zoom: map!.getZoom() };
        void refresh();
      });
      await refresh();
    } catch (error) {
      if (signal.aborted) return;
      console.error('The map could not be started', error);
      problem = t.places.notHere;
    }
  }
</script>

<div class={['map', { dark }]} bind:this={place}></div>
{#if problem || unknown}<p class="form-message error" role="alert">{problem || t.common.loadProblem}</p>{/if}

<style>
  .map {
    height: 100%;
    background: var(--panel);
    font: inherit;
  }

  .map :global(.maplibregl-marker:hover),
  .map :global(.maplibregl-marker:focus-within) {
    z-index: 1000 !important;
  }

  .map :global(.maplibregl-ctrl) {
    color: var(--ink);
    background: var(--ground);
    box-shadow: var(--shade);
    font: inherit;
    font-size: 13px;
  }

  .map :global(.maplibregl-ctrl a) {
    color: inherit;
  }

  .map :global(.maplibregl-ctrl-group button) {
    width: 44px;
    height: 44px;
  }

  .map :global(.maplibregl-ctrl-group button + button) {
    border-color: var(--line);
  }

  .dark :global(:is(.maplibregl-ctrl button, .maplibregl-ctrl-attrib-button)) {
    filter: invert(1);
  }

  p {
    position: absolute;
    top: 10px;
    left: 10px;
    right: 70px;
  }
</style>
