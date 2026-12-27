import type { DeepZoomInfo } from './gallery';

export {
  exitNativeFullscreen as exitDeepZoomFullscreen,
  isNativeFullscreenAvailable as isDeepZoomFullscreenAvailable,
  toggleNativeFullscreen as toggleDeepZoomFullscreen
} from './native-fullscreen';
export type { NativeFullscreenRuntime as DeepZoomFullscreenRuntime, NativeFullscreenTarget as DeepZoomFullscreenTarget } from './native-fullscreen';

export type DeepZoomViewerInstance = {
  destroy(): void;
  resetView(): void;
  zoomBy(factor: number): void;
  actualPixels(point?: { x: number; y: number }): void;
  setImageZoom(zoom: number, point?: { x: number; y: number }): void;
  focus(): void;
  forceResize(): void;
};

export type DeepZoomViewerFailureHandler = () => void;

// The factory seam keeps the component lifecycle independently testable without
// requiring a canvas-capable test DOM. The production implementation imports
// the pinned package from this application bundle; it never uses a CDN.
export type DeepZoomViewerFactory = (
  element: HTMLElement,
  info: DeepZoomInfo,
  onfailure: DeepZoomViewerFailureHandler,
  signal?: AbortSignal
) => Promise<DeepZoomViewerInstance>;

export type OpenSeadragonEventName = 'open' | 'open-failed' | 'tile-load-failed';

export type OpenSeadragonViewer = {
  canvas: HTMLElement;
  viewport: {
    goHome(immediately?: boolean): unknown;
    zoomBy(factor: number): unknown;
    imageToViewportZoom(zoom: number): number;
    zoomTo(zoom: number, point?: unknown, immediately?: boolean): unknown;
    imageToViewportCoordinates(x: number, y: number): unknown;
    panTo(point: unknown, immediately?: boolean): unknown;
    applyConstraints(immediately?: boolean): unknown;
  };
  addHandler(eventName: OpenSeadragonEventName, handler: () => void): unknown;
  removeHandler(eventName: OpenSeadragonEventName, handler: () => void): void;
  open(tileSource: unknown): unknown;
  forceResize(): void;
  destroy(): void;
};

export type OpenSeadragonViewerOptions = {
  element: HTMLElement;
  ajaxWithCredentials: true;
  mouseNavEnabled: true;
  keyboardNavEnabled: true;
  showNavigationControl: false;
  showNavigator: false;
  tabIndex: 0;
  constrainDuringPan: true;
  visibilityRatio: 1;
  maxZoomPixelRatio: 4;
};

export type OpenSeadragonViewerConstructor = (
  options: OpenSeadragonViewerOptions
) => OpenSeadragonViewer;

export async function createOpenSeadragonDeepZoomViewer(
  element: HTMLElement,
  info: DeepZoomInfo,
  onfailure: DeepZoomViewerFailureHandler,
  signal?: AbortSignal
): Promise<DeepZoomViewerInstance> {
  const module = await import('openseadragon');
  if (signal?.aborted) throw abortError();
  const OpenSeadragon = module.default;
  return openOpenSeadragonDeepZoomViewer(
    (options) => OpenSeadragon(options as OpenSeadragon.Options) as unknown as OpenSeadragonViewer,
    element,
    info,
    onfailure,
    signal
  );
}

// OpenSeadragon's constructor returns before its tile source has opened. Start
// it without `tileSources`, attach the lifecycle handlers first, then issue the
// exact validated descriptor. This prevents a constructed-but-unusable viewer
// from being treated as a successful preview.
export function openOpenSeadragonDeepZoomViewer(
  construct: OpenSeadragonViewerConstructor,
  element: HTMLElement,
  info: DeepZoomInfo,
  onfailure: DeepZoomViewerFailureHandler,
  signal?: AbortSignal
): Promise<DeepZoomViewerInstance> {
  if (signal?.aborted) return Promise.reject(abortError());

  return new Promise((resolve, reject) => {
    let viewer: OpenSeadragonViewer | null = null;
    let active = true;
    let settled = false;
    let failureReported = false;

    const onOpen = () => {
      if (!active || settled || !viewer) return;
      settled = true;
      viewer.removeHandler('open', onOpen);
      viewer.removeHandler('open-failed', onOpenFailed);
      prepareCanvas(viewer.canvas);
      resolve({
        destroy: destroyViewer,
        resetView,
        zoomBy,
        actualPixels,
        setImageZoom,
        focus: focusViewer,
        forceResize
      });
    };
    const onOpenFailed = () => rejectPending(new Error('The original-pixel viewer could not open.'));
    const onTileLoadFailed = () => {
      if (!active || failureReported) return;
      failureReported = true;
      if (!settled) {
        rejectPending(new Error('The original-pixel viewer could not load tiles.'));
        return;
      }
      destroyViewer();
      onfailure();
    };
    const onAbort = () => {
      if (!active) return;
      if (!settled) {
        rejectPending(abortError());
        return;
      }
      destroyViewer();
    };

    function removeHandlers() {
      if (!viewer) return;
      viewer.removeHandler('open', onOpen);
      viewer.removeHandler('open-failed', onOpenFailed);
      viewer.removeHandler('tile-load-failed', onTileLoadFailed);
    }

    function destroyViewer() {
      if (!active) return;
      active = false;
      removeHandlers();
      signal?.removeEventListener('abort', onAbort);
      viewer?.destroy();
    }

    function rejectPending(error: Error) {
      if (!active || settled) return;
      settled = true;
      destroyViewer();
      reject(error);
    }

    try {
      viewer = construct({
        element,
        ajaxWithCredentials: true,
        mouseNavEnabled: true,
        keyboardNavEnabled: true,
        showNavigationControl: false,
        showNavigator: false,
        tabIndex: 0,
        constrainDuringPan: true,
        visibilityRatio: 1,
        maxZoomPixelRatio: 4
      });
      viewer.addHandler('open', onOpen);
      viewer.addHandler('open-failed', onOpenFailed);
      viewer.addHandler('tile-load-failed', onTileLoadFailed);
      signal?.addEventListener('abort', onAbort, { once: true });
      if (signal?.aborted) {
        onAbort();
        return;
      }
      // The descriptor's ID was strictly validated by the gallery client. OSD
      // derives only the fixed same-origin IIIF tile paths from this object.
      viewer.open({ ...info });
    } catch (error) {
      if (!settled) {
        rejectPending(error instanceof Error ? error : new Error('The original-pixel viewer could not open.'));
      }
    }

    function prepareCanvas(canvas: HTMLElement) {
      canvas.tabIndex = 0;
      canvas.setAttribute(
        'aria-label',
        'Original-pixel viewer. Use the arrow keys to pan and plus or minus to zoom.'
      );
      canvas.focus({ preventScroll: true });
    }

    function resetView() {
      if (!active || !viewer) return;
      viewer.viewport.goHome();
      focusViewer();
    }

    function zoomBy(factor: number) {
      if (!active || !viewer || !Number.isFinite(factor) || factor <= 0) return;
      viewer.viewport.zoomBy(factor);
      viewer.viewport.applyConstraints();
      focusViewer();
    }

    function actualPixels(point?: { x: number; y: number }) { setImageZoom(1, point); }

    function setImageZoom(zoom: number, point?: { x: number; y: number }) {
      if (!active || !viewer || !Number.isFinite(zoom) || zoom <= 0) return;
      viewer.viewport.zoomTo(viewer.viewport.imageToViewportZoom(zoom), undefined, true);
      if (point) viewer.viewport.panTo(viewer.viewport.imageToViewportCoordinates(
        Math.max(0, Math.min(1, point.x)) * info.width,
        Math.max(0, Math.min(1, point.y)) * info.height
      ), true);
      viewer.viewport.applyConstraints(true);
      focusViewer();
    }

    function focusViewer() {
      if (!active || !viewer) return;
      viewer.canvas.focus({ preventScroll: true });
    }

    function forceResize() {
      if (!active || !viewer) return;
      viewer.forceResize();
    }
  });
}

function abortError(): Error {
  const error = new Error('The original-pixel viewer was cancelled.');
  error.name = 'AbortError';
  return error;
}
