<script lang="ts">
  import { onMount } from 'svelte';
  import ActionIcon from './ActionIcon.svelte';

  import {
    createOpenSeadragonDeepZoomViewer,
    exitDeepZoomFullscreen,
    isDeepZoomFullscreenAvailable,
    toggleDeepZoomFullscreen,
    type DeepZoomViewerFactory,
    type DeepZoomViewerInstance
  } from './deep-zoom-viewer';
  import type { DeepZoomInfo } from './gallery';

  let {
    info,
    assetID,
    revisionID,
    factory = createOpenSeadragonDeepZoomViewer,
    initialPoint,
    initialZoom = 1,
    onerror,
    onexit
  }: {
    info: DeepZoomInfo;
    assetID: string;
    revisionID: string;
    factory?: DeepZoomViewerFactory;
    initialPoint?: { x: number; y: number };
    initialZoom?: number;
    onerror: () => void;
    onexit: () => void;
  } = $props();

  let host = $state<HTMLDivElement>();
  let mounted = $state(false);
  let viewer = $state<DeepZoomViewerInstance | null>(null);
  let viewerReady = $state(false);
  let fullScreen = $state(false);
  let fullScreenAvailable = $state(false);
  let fullScreenButton = $state<HTMLButtonElement>();

  $effect(() => {
    const descriptor = info;
    const expectedAssetID = assetID;
    const expectedRevisionID = revisionID;
    const element = host;
    if (
      !mounted ||
      !element ||
      descriptor.state !== 'ready' ||
      descriptor.asset_id !== expectedAssetID ||
      descriptor.revision_id !== expectedRevisionID
    ) {
      return;
    }

    viewerReady = false;
    fullScreen = false;
    let disposed = false;
    let failureHandled = false;
    const reportFailure = () => {
      if (disposed || failureHandled) return;
      failureHandled = true;
      onerror();
    };
    const controller = new AbortController();
    void factory(
      element,
      descriptor,
      reportFailure,
      controller.signal
    )
      .then((created) => {
        if (
          disposed ||
          info !== descriptor ||
          assetID !== expectedAssetID ||
          revisionID !== expectedRevisionID ||
          descriptor.state !== 'ready'
        ) {
          created.destroy();
          return;
        }
        viewer = created;
        viewerReady = true;
        if (initialPoint) created.setImageZoom(initialZoom, initialPoint);
      })
      .catch(() => {
        reportFailure();
      });

    return () => {
      disposed = true;
      viewerReady = false;
      fullScreen = false;
      if (typeof document !== 'undefined') {
        void exitDeepZoomFullscreen(element, document).catch(() => undefined);
      }
      controller.abort();
      viewer?.destroy();
      viewer = null;
    };
  });

  onMount(() => {
    mounted = true;
    const element = host;
    if (!element) return;
    fullScreenAvailable = isDeepZoomFullscreenAvailable(element, document);
    const handleFullScreenChange = () => {
      const entered = document.fullscreenElement === element;
      fullScreen = entered;
      requestAnimationFrame(() => {
        viewer?.forceResize();
        if (entered) viewer?.focus();
        else fullScreenButton?.focus({ preventScroll: true });
      });
    };
    const handleFullScreenError = () => {
      fullScreen = false;
      fullScreenAvailable = false;
      fullScreenButton?.focus({ preventScroll: true });
    };
    document.addEventListener('fullscreenchange', handleFullScreenChange);
    document.addEventListener('fullscreenerror', handleFullScreenError);
    document.addEventListener('keydown', handleKeydown, true);
    return () => {
      mounted = false;
      document.removeEventListener('fullscreenchange', handleFullScreenChange);
      document.removeEventListener('fullscreenerror', handleFullScreenError);
      document.removeEventListener('keydown', handleKeydown, true);
      void exitDeepZoomFullscreen(element, document).catch(() => undefined);
    };
  });

  function toggleFullScreen() {
    const element = host;
    if (!element || !fullScreenAvailable) return;
    void toggleDeepZoomFullscreen(element, document).catch(() => {
      fullScreen = false;
      fullScreenAvailable = false;
      fullScreenButton?.focus({ preventScroll: true });
    });
  }

  function handleKeydown(event: KeyboardEvent) {
    if (
      event.key !== 'Escape' ||
      !fullScreen ||
      !host ||
      !(event.target instanceof Node) ||
      !host.contains(event.target)
    ) return;
    event.preventDefault();
    event.stopPropagation();
    void exitDeepZoomFullscreen(host, document).catch(() => undefined);
  }
</script>

<div
  bind:this={host}
  class="deep-zoom-viewer-shell"
  role="application"
  aria-label="Original-pixel viewer"
  aria-describedby="deep-zoom-viewer-instructions"
>
  <p id="deep-zoom-viewer-instructions" class="deep-zoom-instructions">Use the arrow keys to pan and plus or minus to zoom. Use the controls to reset, toggle full screen, or exit zoom.</p>
  <div class="deep-zoom-controls" aria-label="Original-pixel viewer controls">
    <button type="button" aria-label="Zoom out" title="Zoom out" onclick={() => viewer?.zoomBy(1 / 1.5)} disabled={!viewerReady}><ActionIcon name="minus" /></button>
    <button type="button" aria-label="Zoom in" title="Zoom in" onclick={() => viewer?.zoomBy(1.5)} disabled={!viewerReady}><ActionIcon name="plus" /></button>
    <button type="button" aria-label="Actual pixels" title="100% — one source pixel per screen pixel" onclick={() => viewer?.actualPixels()} disabled={!viewerReady}>100%</button>
    <button type="button" aria-label="Reset view" onclick={() => viewer?.resetView()} disabled={!viewerReady}>Fit</button>
    <button
      bind:this={fullScreenButton}
      type="button"
      aria-label={fullScreen ? 'Exit full screen' : 'Enter full screen'}
      aria-pressed={fullScreen}
      title={fullScreenAvailable ? 'Show the original-pixel viewer full screen' : 'Full screen is unavailable in this browser'}
      onclick={toggleFullScreen}
      disabled={!viewerReady || !fullScreenAvailable}
    >{fullScreen ? 'Exit full screen' : 'Full screen'}</button>
    <button type="button" aria-label="Exit zoom" onclick={onexit} disabled={!viewerReady}>Exit zoom</button>
  </div>
</div>

<style>
  .deep-zoom-viewer-shell {
    position: relative;
    width: 100%;
    height: 100%;
    min-height: 0;
    outline: none;
  }

  .deep-zoom-viewer-shell:focus-visible {
    box-shadow: inset 0 0 0 2px var(--purple-deep);
  }

  .deep-zoom-viewer-shell :global(.openseadragon-container) {
    background: var(--paper);
  }

  .deep-zoom-controls {
    position: absolute;
    top: 12px;
    right: 12px;
    z-index: 2;
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    justify-content: flex-end;
  }

  .deep-zoom-controls button {
    display: grid;
    place-items: center;
    min-width: 40px;
    min-height: 40px;
    padding: 0 10px;
    border: 1px solid rgba(255, 255, 255, 0.16);
    border-radius: 8px;
    color: #fff;
    background: rgba(19, 17, 21, 0.82);
    cursor: pointer;
    font: inherit;
    font-size: 10px;
    font-weight: 800;
  }

  .deep-zoom-controls button:disabled {
    cursor: wait;
    opacity: 0.5;
  }

  @media (max-width: 680px) { .deep-zoom-controls button { min-width: 44px; min-height: 44px; } }

  .deep-zoom-instructions {
    position: absolute;
    width: 1px;
    height: 1px;
    margin: -1px;
    padding: 0;
    overflow: hidden;
    clip: rect(0 0 0 0);
    white-space: nowrap;
    border: 0;
  }
</style>
