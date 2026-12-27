export const MAP_INITIALIZATION_TIMEOUT_MS = 15_000;

export class MapInitializationTimeoutError extends Error {
  constructor() {
    super('Map initialization timed out');
    this.name = 'MapInitializationTimeoutError';
  }
}

export class MapStyleLoadError extends Error {
  constructor() {
    super('Configured map style could not be loaded');
    this.name = 'MapStyleLoadError';
  }
}

type MapLoadEvent = 'error' | 'style.load' | 'load';
type MapLoadListener = () => void;

export type MapLoadTarget = {
  once(event: MapLoadEvent, listener: MapLoadListener): unknown;
  off(event: MapLoadEvent, listener: MapLoadListener): unknown;
};

type MapInitializationOptions = {
  signal?: AbortSignal;
  timeoutMilliseconds?: number;
};

export function runMapInitialization<T>(
  operation: (signal: AbortSignal) => Promise<T>,
  { signal: lifecycleSignal, timeoutMilliseconds = MAP_INITIALIZATION_TIMEOUT_MS }: MapInitializationOptions = {}
): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const controller = new AbortController();
    let settled = false;
    // eslint-disable-next-line prefer-const -- Early abort cleanup must observe undefined before the timer is installed.
    let timeout: ReturnType<typeof globalThis.setTimeout> | undefined;

    const cleanup = () => {
      if (timeout !== undefined) globalThis.clearTimeout(timeout);
      lifecycleSignal?.removeEventListener('abort', abort);
    };
    const settle = (callback: () => void) => {
      if (settled) return;
      settled = true;
      cleanup();
      callback();
    };
    const abort = () => {
      controller.abort();
      settle(() => reject(createAbortError()));
    };

    if (lifecycleSignal?.aborted) {
      abort();
      return;
    }
    lifecycleSignal?.addEventListener('abort', abort, { once: true });
    timeout = globalThis.setTimeout(() => {
      controller.abort();
      settle(() => reject(new MapInitializationTimeoutError()));
    }, timeoutMilliseconds);

    let result: Promise<T>;
    try {
      result = operation(controller.signal);
    } catch (error) {
      settle(() => reject(error));
      return;
    }
    void result.then(
      (value) => settle(() => resolve(value)),
      (error) => settle(() => reject(error))
    );
  });
}

export function waitForAnimationFrame(signal: AbortSignal): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    if (signal.aborted) {
      reject(createAbortError());
      return;
    }
    let frame = 0;
    const cleanup = () => signal.removeEventListener('abort', abort);
    const abort = () => {
      globalThis.cancelAnimationFrame(frame);
      cleanup();
      reject(createAbortError());
    };
    frame = globalThis.requestAnimationFrame(() => {
      cleanup();
      resolve();
    });
    signal.addEventListener('abort', abort, { once: true });
  });
}

export function waitForMapLoad(target: MapLoadTarget, signal: AbortSignal): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    if (signal.aborted) {
      reject(createAbortError());
      return;
    }
    let settled = false;
    const cleanup = () => {
      target.off('load', load);
      target.off('style.load', styleLoaded);
      target.off('error', error);
      signal.removeEventListener('abort', abort);
    };
    const settle = (callback: () => void) => {
      if (settled) return;
      settled = true;
      cleanup();
      callback();
    };
    const load = () => settle(resolve);
    const error = () => settle(() => reject(new MapStyleLoadError()));
    // Without a style there is no map. A tile or an icon that is missing later leaves a gap.
    const styleLoaded = () => target.off('error', error);
    const abort = () => settle(() => reject(createAbortError()));

    target.once('load', load);
    target.once('style.load', styleLoaded);
    target.once('error', error);
    signal.addEventListener('abort', abort, { once: true });
  });
}

function createAbortError(): Error {
  const error = new Error('Map initialization was cancelled');
  error.name = 'AbortError';
  return error;
}
