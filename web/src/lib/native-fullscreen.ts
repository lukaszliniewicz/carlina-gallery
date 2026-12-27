export type NativeFullscreenRuntime = {
  fullscreenEnabled: boolean;
  fullscreenElement: Element | null;
  exitFullscreen?: () => Promise<void>;
};

export type NativeFullscreenTarget = Element & {
  requestFullscreen?: (options?: FullscreenOptions) => Promise<void>;
};

/**
 * A fullscreen request becomes active only after the browser confirms the
 * exact requested element in `fullscreenchange`.
 */
export function isNativeFullscreenEntryConfirmed(
  target: NativeFullscreenTarget | null,
  runtime: Pick<NativeFullscreenRuntime, 'fullscreenElement'>,
  requestPending: boolean,
  active: boolean
): boolean {
  return requestPending && !active && target !== null && runtime.fullscreenElement === target;
}

export function isNativeFullscreenAvailable(
  target: NativeFullscreenTarget | null,
  runtime: NativeFullscreenRuntime
): boolean {
  return runtime.fullscreenEnabled && typeof target?.requestFullscreen === 'function' &&
    typeof runtime.exitFullscreen === 'function';
}

export function toggleNativeFullscreen(
  target: NativeFullscreenTarget,
  runtime: NativeFullscreenRuntime
): Promise<void> {
  if (!isNativeFullscreenAvailable(target, runtime)) {
    return Promise.reject(new Error('Fullscreen is unavailable.'));
  }
  if (runtime.fullscreenElement === target) return runtime.exitFullscreen!();
  if (runtime.fullscreenElement) return Promise.reject(new Error('Another element is already fullscreen.'));
  // Keep this call synchronous in the user-activation stack. The promise only
  // reports the browser's later result; callers must wait for fullscreenchange
  // before treating the element as fullscreen.
  return target.requestFullscreen!({ navigationUI: 'hide' });
}

export function exitNativeFullscreen(
  target: NativeFullscreenTarget | null,
  runtime: NativeFullscreenRuntime
): Promise<void> {
  if (!target || runtime.fullscreenElement !== target || typeof runtime.exitFullscreen !== 'function') {
    return Promise.resolve();
  }
  return runtime.exitFullscreen();
}
