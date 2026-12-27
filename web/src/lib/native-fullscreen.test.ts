import { describe, expect, it, vi } from 'vitest';

import {
  exitNativeFullscreen,
  isNativeFullscreenEntryConfirmed,
  isNativeFullscreenAvailable,
  toggleNativeFullscreen,
  type NativeFullscreenRuntime,
  type NativeFullscreenTarget
} from './native-fullscreen';

function runtime(overrides: Partial<NativeFullscreenRuntime> = {}): NativeFullscreenRuntime {
  return {
    fullscreenEnabled: true,
    fullscreenElement: null,
    exitFullscreen: vi.fn(async () => undefined),
    ...overrides
  };
}

function target(requestFullscreen: NativeFullscreenTarget['requestFullscreen'] = vi.fn(async () => undefined)) {
  return { requestFullscreen } as NativeFullscreenTarget;
}

describe('native fullscreen seam', () => {
  it('confirms one pending exact-target entry before activating the lifecycle', () => {
    const exact = target();
    const other = {} as Element;

    expect(isNativeFullscreenEntryConfirmed(exact, { fullscreenElement: exact }, true, false)).toBe(true);
    expect(isNativeFullscreenEntryConfirmed(exact, { fullscreenElement: other }, true, false)).toBe(false);
    expect(isNativeFullscreenEntryConfirmed(exact, { fullscreenElement: exact }, false, false)).toBe(false);
    expect(isNativeFullscreenEntryConfirmed(exact, { fullscreenElement: exact }, true, true)).toBe(false);
  });

  it('reports unsupported targets without requiring browser globals', () => {
    expect(isNativeFullscreenAvailable(null, runtime())).toBe(false);
    expect(isNativeFullscreenAvailable({} as NativeFullscreenTarget, runtime())).toBe(false);
    expect(isNativeFullscreenAvailable(target(), runtime({ fullscreenEnabled: false }))).toBe(false);
    expect(isNativeFullscreenAvailable(target(), runtime({ exitFullscreen: undefined }))).toBe(false);
  });

  it('requests only the exact target and rejects another active fullscreen element', async () => {
    const requestFullscreen = vi.fn(async () => undefined);
    const exact = target(requestFullscreen);
    const other = {} as Element;
    await toggleNativeFullscreen(exact, runtime());
    expect(requestFullscreen).toHaveBeenCalledWith({ navigationUI: 'hide' });
    await expect(toggleNativeFullscreen(exact, runtime({ fullscreenElement: other }))).rejects.toThrow('already fullscreen');
  });

  it('exits only when the exact target is confirmed fullscreen', async () => {
    const exitFullscreen = vi.fn(async () => undefined);
    const exact = target();
    const other = {} as Element;
    await exitNativeFullscreen(exact, runtime({ fullscreenElement: other, exitFullscreen }));
    expect(exitFullscreen).not.toHaveBeenCalled();
    await exitNativeFullscreen(exact, runtime({ fullscreenElement: exact, exitFullscreen }));
    expect(exitFullscreen).toHaveBeenCalledOnce();
  });

  it('propagates a browser rejection without claiming lifecycle success', async () => {
    const rejection = new Error('denied');
    const requestFullscreen = vi.fn(async () => { throw rejection; });
    await expect(toggleNativeFullscreen(target(requestFullscreen), runtime())).rejects.toBe(rejection);
  });

  it('toggles an already-confirmed exact target through the browser exit path', async () => {
    const exitFullscreen = vi.fn(async () => undefined);
    const exact = target();
    await toggleNativeFullscreen(exact, runtime({ fullscreenElement: exact, exitFullscreen }));
    expect(exitFullscreen).toHaveBeenCalledOnce();
  });
});
