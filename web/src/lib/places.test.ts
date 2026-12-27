import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  MAP_INITIALIZATION_TIMEOUT_MS,
  MapInitializationTimeoutError,
  MapStyleLoadError,
  runMapInitialization,
  waitForMapLoad,
  type MapLoadTarget
} from './places';

class FakeMapLoadTarget implements MapLoadTarget {
  private readonly listeners = new Map<'error' | 'style.load' | 'load', Set<() => void>>();

  once(event: 'error' | 'style.load' | 'load', listener: () => void) {
    let eventListeners = this.listeners.get(event);
    if (!eventListeners) {
      eventListeners = new Set();
      this.listeners.set(event, eventListeners);
    }
    eventListeners.add(listener);
  }

  off(event: 'error' | 'style.load' | 'load', listener: () => void) {
    this.listeners.get(event)?.delete(listener);
  }

  emit(event: 'error' | 'style.load' | 'load') {
    for (const listener of this.listeners.get(event) ?? []) listener();
  }

  listenerCount() {
    return [...this.listeners.values()].reduce((count, eventListeners) => count + eventListeners.size, 0);
  }
}

afterEach(() => vi.useRealTimers());

describe('Places map initialization', () => {
  it('turns a stalled dynamic import into a timeout and aborts its work', async () => {
    vi.useFakeTimers();
    let receivedSignal: AbortSignal | undefined;
    const initialization = runMapInitialization(
      (signal) => {
        receivedSignal = signal;
        return new Promise<never>(() => undefined);
      },
      { timeoutMilliseconds: MAP_INITIALIZATION_TIMEOUT_MS }
    );

    const expectation = expect(initialization).rejects.toBeInstanceOf(MapInitializationTimeoutError);
    await vi.advanceTimersByTimeAsync(MAP_INITIALIZATION_TIMEOUT_MS);
    await expectation;
    expect(receivedSignal?.aborted).toBe(true);
  });

  it('resolves when MapLibre reports its style loaded and releases listeners', async () => {
    const target = new FakeMapLoadTarget();
    const controller = new AbortController();
    const loading = waitForMapLoad(target, controller.signal);

    target.emit('load');
    await expect(loading).resolves.toBeUndefined();
    expect(target.listenerCount()).toBe(0);
  });

  it('reports a pre-load MapLibre style error instead of waiting indefinitely', async () => {
    const target = new FakeMapLoadTarget();
    const initialization = runMapInitialization((signal) => waitForMapLoad(target, signal));

    target.emit('error');
    await expect(initialization).rejects.toBeInstanceOf(MapStyleLoadError);
    expect(target.listenerCount()).toBe(0);
  });

  it('keeps the map when a tile is missing', async () => {
    const target = new FakeMapLoadTarget();
    const loading = waitForMapLoad(target, new AbortController().signal);

    target.emit('style.load');
    target.emit('error');
    target.emit('load');
    await expect(loading).resolves.toBeUndefined();
  });

  it('cancels a pending map load when the view is disposed', async () => {
    const target = new FakeMapLoadTarget();
    const lifecycle = new AbortController();
    const initialization = runMapInitialization((signal) => waitForMapLoad(target, signal), {
      signal: lifecycle.signal
    });

    lifecycle.abort();
    await expect(initialization).rejects.toMatchObject({ name: 'AbortError' });
    expect(target.listenerCount()).toBe(0);
  });
});
