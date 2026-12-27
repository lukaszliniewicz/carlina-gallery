import { describe, expect, it, vi } from 'vitest';

import {
  exitDeepZoomFullscreen,
  isDeepZoomFullscreenAvailable,
  openOpenSeadragonDeepZoomViewer,
  toggleDeepZoomFullscreen,
  type DeepZoomFullscreenRuntime,
  type DeepZoomFullscreenTarget,
  type OpenSeadragonEventName,
  type OpenSeadragonViewer,
  type OpenSeadragonViewerOptions
} from './deep-zoom-viewer';
import type { DeepZoomInfo } from './gallery';

const assetID = '00000000-0000-4000-8000-000000000001';
const deepZoomInfo: DeepZoomInfo = {
  '@context': 'http://iiif.io/api/image/3/context.json',
  protocol: 'http://iiif.io/api/image',
  type: 'ImageService3',
  profile: 'level0',
  id: `/api/v1/gallery/assets/${assetID}/deep-zoom`,
  asset_id: assetID,
  revision_id: '00000000-0000-4000-8000-000000000002',
  width: 1025,
  height: 513,
  tiles: [{ width: 512, scaleFactors: [1, 2, 4] }],
  preferredFormats: ['jpg'],
  state: 'ready',
  tiles_total: 9,
  tiles_ready: 9
};

class FakeOpenSeadragonViewer implements OpenSeadragonViewer {
  readonly handlers = new Map<OpenSeadragonEventName, Set<() => void>>();
  readonly openedSources: unknown[] = [];
  readonly canvas = {
    tabIndex: -1,
    setAttribute: vi.fn(),
    focus: vi.fn()
  } as unknown as HTMLElement;
  readonly viewport = { goHome: vi.fn(), zoomBy: vi.fn(), imageToViewportZoom: vi.fn(() => 2),
    zoomTo: vi.fn(), imageToViewportCoordinates: vi.fn((x, y) => ({ x, y })), panTo: vi.fn(), applyConstraints: vi.fn() };
  readonly forceResize = vi.fn();
  destroyed = 0;

  addHandler(eventName: OpenSeadragonEventName, handler: () => void) {
    const handlers = this.handlers.get(eventName) ?? new Set<() => void>();
    handlers.add(handler);
    this.handlers.set(eventName, handlers);
    return true;
  }

  removeHandler(eventName: OpenSeadragonEventName, handler: () => void) {
    this.handlers.get(eventName)?.delete(handler);
  }

  open(tileSource: unknown) {
    this.openedSources.push(tileSource);
  }

  destroy() {
    this.destroyed += 1;
  }

  emit(eventName: OpenSeadragonEventName) {
    for (const handler of this.handlers.get(eventName) ?? []) handler();
  }

  handlerCount(eventName: OpenSeadragonEventName) {
    return this.handlers.get(eventName)?.size ?? 0;
  }
}

function openFakeViewer(
  viewer: FakeOpenSeadragonViewer,
  onfailure = vi.fn(),
  signal?: AbortSignal
) {
  const construct = vi.fn((_options: OpenSeadragonViewerOptions) => viewer);
  const pending = openOpenSeadragonDeepZoomViewer(
    construct,
    {} as HTMLElement,
    deepZoomInfo,
    onfailure,
    signal
  );
  return { construct, pending, onfailure };
}

describe('private deep-zoom viewer lifecycle', () => {
  it('resolves only after OSD opens and keeps tile-failure observation until disposal', async () => {
    const viewer = new FakeOpenSeadragonViewer();
    const { construct, pending, onfailure } = openFakeViewer(viewer);

    expect(construct).toHaveBeenCalledOnce();
    expect(construct).toHaveBeenCalledWith(expect.objectContaining({
      showNavigationControl: false,
      showNavigator: false,
      tabIndex: 0
    }));
    expect(viewer.openedSources).toEqual([{ ...deepZoomInfo }]);
    expect(viewer.handlerCount('open')).toBe(1);
    expect(viewer.handlerCount('open-failed')).toBe(1);
    expect(viewer.handlerCount('tile-load-failed')).toBe(1);

    viewer.emit('open');
    const instance = await pending;
    expect(viewer.canvas.tabIndex).toBe(0);
    expect(viewer.canvas.setAttribute).toHaveBeenCalledWith(
      'aria-label',
      'Original-pixel viewer. Use the arrow keys to pan and plus or minus to zoom.'
    );
    expect(viewer.canvas.focus).toHaveBeenCalledWith({ preventScroll: true });
    expect(viewer.handlerCount('open')).toBe(0);
    expect(viewer.handlerCount('open-failed')).toBe(0);
    expect(viewer.handlerCount('tile-load-failed')).toBe(1);

    instance.destroy();
    viewer.emit('tile-load-failed');
    expect(viewer.destroyed).toBe(1);
    expect(viewer.handlerCount('tile-load-failed')).toBe(0);
    expect(onfailure).not.toHaveBeenCalled();
    instance.resetView();
    expect(viewer.viewport.goHome).not.toHaveBeenCalled();
    instance.focus();
    instance.forceResize();
    expect(viewer.forceResize).not.toHaveBeenCalled();
  });

  it('zooms with constraints and targets actual source pixels at the requested point', async () => {
    const viewer = new FakeOpenSeadragonViewer();
    const { pending } = openFakeViewer(viewer);
    viewer.emit('open');
    const instance = await pending;
    instance.zoomBy(1.5);
    expect(viewer.viewport.zoomBy).toHaveBeenCalledWith(1.5);
    expect(viewer.viewport.applyConstraints).toHaveBeenCalled();
    instance.actualPixels({ x: .25, y: .75 });
    expect(viewer.viewport.imageToViewportZoom).toHaveBeenCalledWith(1);
    expect(viewer.viewport.zoomTo).toHaveBeenCalledWith(2, undefined, true);
    expect(viewer.viewport.imageToViewportCoordinates).toHaveBeenCalledWith(1025 * .25, 513 * .75);
    expect(viewer.viewport.panTo).toHaveBeenCalledWith({ x: 1025 * .25, y: 513 * .75 }, true);
    instance.destroy();
    viewer.viewport.zoomBy.mockClear();
    instance.zoomBy(2);
    expect(viewer.viewport.zoomBy).not.toHaveBeenCalled();
  });

  it('rejects and cleans up if OSD reports open-failed before the viewer is ready', async () => {
    const viewer = new FakeOpenSeadragonViewer();
    const { pending, onfailure } = openFakeViewer(viewer);

    viewer.emit('open-failed');

    await expect(pending).rejects.toThrow('could not open');
    expect(onfailure).not.toHaveBeenCalled();
    expect(viewer.destroyed).toBe(1);
    expect(viewer.handlerCount('open')).toBe(0);
    expect(viewer.handlerCount('open-failed')).toBe(0);
    expect(viewer.handlerCount('tile-load-failed')).toBe(0);
  });

  it('exposes reset, focus, and resize controls only through the opened viewer instance', async () => {
    const viewer = new FakeOpenSeadragonViewer();
    const { pending } = openFakeViewer(viewer);

    viewer.emit('open');
    const instance = await pending;
    instance.resetView();
    expect(viewer.viewport.goHome).toHaveBeenCalledOnce();
    expect(viewer.canvas.focus).toHaveBeenLastCalledWith({ preventScroll: true });
    instance.forceResize();
    expect(viewer.forceResize).toHaveBeenCalledOnce();
  });

  it('keeps native fullscreen on the non-dialog viewer shell and exits it exactly', async () => {
    const requestFullscreen = vi.fn(async () => undefined);
    const exitFullscreen = vi.fn(async () => undefined);
    const target = { requestFullscreen } as unknown as DeepZoomFullscreenTarget;
    const runtime: DeepZoomFullscreenRuntime = {
      fullscreenEnabled: true,
      fullscreenElement: null,
      exitFullscreen
    };

    expect(isDeepZoomFullscreenAvailable(target, runtime)).toBe(true);
    const entering = toggleDeepZoomFullscreen(target, runtime);
    expect(requestFullscreen).toHaveBeenCalledWith({ navigationUI: 'hide' });
    await entering;
    expect(exitFullscreen).not.toHaveBeenCalled();

    runtime.fullscreenElement = target;
    await toggleDeepZoomFullscreen(target, runtime);
    expect(exitFullscreen).toHaveBeenCalledOnce();
    await exitDeepZoomFullscreen(target, runtime);
    expect(exitFullscreen).toHaveBeenCalledTimes(2);

    runtime.fullscreenElement = {} as Element;
    await expect(toggleDeepZoomFullscreen(target, runtime)).rejects.toThrow('already fullscreen');
    runtime.fullscreenEnabled = false;
    expect(isDeepZoomFullscreenAvailable(target, runtime)).toBe(false);
  });

  it('turns a post-open tile-load failure into one failure callback and one destroy', async () => {
    const viewer = new FakeOpenSeadragonViewer();
    const { pending, onfailure } = openFakeViewer(viewer);
    viewer.emit('open');
    await pending;

    viewer.emit('tile-load-failed');
    viewer.emit('tile-load-failed');

    expect(onfailure).toHaveBeenCalledOnce();
    expect(viewer.destroyed).toBe(1);
    expect(viewer.handlerCount('tile-load-failed')).toBe(0);
  });

  it('aborts a constructed-but-not-open viewer without allowing a stale open to re-arm it', async () => {
    const controller = new AbortController();
    const viewer = new FakeOpenSeadragonViewer();
    const { pending, onfailure } = openFakeViewer(viewer, vi.fn(), controller.signal);

    controller.abort();
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' });
    viewer.emit('open');
    viewer.emit('tile-load-failed');

    expect(onfailure).not.toHaveBeenCalled();
    expect(viewer.destroyed).toBe(1);
    expect(viewer.handlerCount('open')).toBe(0);
    expect(viewer.handlerCount('tile-load-failed')).toBe(0);
  });

  it('does not construct a viewer when the selection is already disposed', async () => {
    const controller = new AbortController();
    controller.abort();
    const construct = vi.fn((_options: OpenSeadragonViewerOptions) => new FakeOpenSeadragonViewer());

    await expect(
      openOpenSeadragonDeepZoomViewer(construct, {} as HTMLElement, deepZoomInfo, vi.fn(), controller.signal)
    ).rejects.toMatchObject({ name: 'AbortError' });
    expect(construct).not.toHaveBeenCalled();
  });
});
