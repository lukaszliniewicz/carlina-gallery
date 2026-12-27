import { APIError, requestJSON, type Fetcher } from './auth';

export type GalleryLayout = 'mosaic' | 'grid';
export type ThumbnailSize = 'compact' | 'comfortable' | 'spacious';

export type PhotoSurfacePreferences = {
  layout: GalleryLayout;
  thumbnail_size: ThumbnailSize;
  show_details: boolean;
};

export type PhotoSurfacePreferencesResponse = PhotoSurfacePreferences & {
  generation: number;
};

export type PhotoSurfacePreferencesUpdate = PhotoSurfacePreferences & {
  expected_generation: number;
};

export type PhotoSurfacePreferenceSyncPhase = 'idle' | 'hydrating' | 'saving' | 'unsaved';
export type PhotoSurfacePreferenceNotice = 'conflict' | 'unsaved' | null;

export type PhotoSurfacePreferenceSyncState = {
  preferences: PhotoSurfacePreferences;
  generation: number;
  phase: PhotoSurfacePreferenceSyncPhase;
  notice: PhotoSurfacePreferenceNotice;
  canRetry: boolean;
};

export type PhotoSurfacePreferenceSession = {
  sessionID: string;
  csrfToken: string;
};

export type PhotoSurfacePreferenceControllerOptions = {
  fetcher?: Fetcher;
  onStateChange?: (state: PhotoSurfacePreferenceSyncState) => void;
  onConflict?: () => void;
  onSessionExpired?: () => void;
};

export const DEFAULT_PHOTO_SURFACE_PREFERENCES: PhotoSurfacePreferences = Object.freeze({
  layout: 'mosaic',
  thumbnail_size: 'comfortable',
  show_details: true
});

const PHOTO_SURFACE_PATH = '/api/v1/preferences/photo-surface';
const PHOTO_SURFACE_KEYS = ['generation', 'layout', 'thumbnail_size', 'show_details'];

export async function getPhotoSurfacePreferences(
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<PhotoSurfacePreferencesResponse> {
  const payload = await requestJSON<unknown>(fetcher, PHOTO_SURFACE_PATH, {
    cache: 'no-store',
    signal
  });
  return decodePhotoSurfacePreferences(payload);
}

export async function updatePhotoSurfacePreferences(
  preferences: PhotoSurfacePreferences,
  expectedGeneration: number,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<PhotoSurfacePreferencesResponse> {
  if (!isPhotoSurfacePreferences(preferences) || !isNonnegativeSafeInteger(expectedGeneration)) {
    throw new APIError('The photo-surface preference generation is invalid.', 400, 'invalid_photo_surface_preferences');
  }
  const payload = await requestJSON<unknown>(fetcher, PHOTO_SURFACE_PATH, {
    method: 'PUT',
    cache: 'no-store',
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken
    },
    body: JSON.stringify({
      expected_generation: expectedGeneration,
      layout: preferences.layout,
      thumbnail_size: preferences.thumbnail_size,
      show_details: preferences.show_details
    } satisfies PhotoSurfacePreferencesUpdate),
    signal
  });
  return decodePhotoSurfacePreferences(payload);
}

export function decodePhotoSurfacePreferences(value: unknown): PhotoSurfacePreferencesResponse {
  if (!isRecord(value) || !hasExactKeys(value, PHOTO_SURFACE_KEYS)) {
    throw new APIError('The photo-surface preference response is invalid.', 200, 'invalid_photo_surface_preferences');
  }
  if (
    !isNonnegativeSafeInteger(value.generation) ||
    !isGalleryLayout(value.layout) ||
    !isThumbnailSize(value.thumbnail_size) ||
    typeof value.show_details !== 'boolean'
  ) {
    throw new APIError('The photo-surface preference response is invalid.', 200, 'invalid_photo_surface_preferences');
  }
  return {
    generation: value.generation,
    layout: value.layout,
    thumbnail_size: value.thumbnail_size,
    show_details: value.show_details
  };
}

export function isPhotoSurfacePreferences(value: unknown): value is PhotoSurfacePreferences {
  if (!isRecord(value) || !hasExactKeys(value, ['layout', 'thumbnail_size', 'show_details'])) return false;
  return isGalleryLayout(value.layout) && isThumbnailSize(value.thumbnail_size) && typeof value.show_details === 'boolean';
}

export class PhotoSurfacePreferenceController {
  private readonly fetcher: Fetcher;
  private readonly onStateChange?: (state: PhotoSurfacePreferenceSyncState) => void;
  private readonly onConflict?: () => void;
  private readonly onSessionExpired?: () => void;
  private generation = 0;
  private desired: PhotoSurfacePreferences = clonePreferences(DEFAULT_PHOTO_SURFACE_PREFERENCES);
  private server: PhotoSurfacePreferencesResponse | null = null;
  private session: PhotoSurfacePreferenceSession | null = null;
  private scope = 0;
  private hydrated = false;
  private localEditDuringHydration = false;
  private phase: PhotoSurfacePreferenceSyncPhase = 'idle';
  private notice: PhotoSurfacePreferenceNotice = null;
  private activeRead: AbortController | null = null;
  private activeWrite: AbortController | null = null;
  private activeWritePreferences: PhotoSurfacePreferences | null = null;
  private pendingWrite: PhotoSurfacePreferences | null = null;
  private flushScheduled = false;
  private destroyed = false;

  constructor(options: PhotoSurfacePreferenceControllerOptions = {}) {
    this.fetcher = options.fetcher ?? fetch;
    this.onStateChange = options.onStateChange;
    this.onConflict = options.onConflict;
    this.onSessionExpired = options.onSessionExpired;
  }

  start(session: PhotoSurfacePreferenceSession): void {
    if (this.destroyed) return;
    if (this.session?.sessionID === session.sessionID && this.session.csrfToken === session.csrfToken) return;
    this.invalidate();
    this.session = { ...session };
    this.generation = 0;
    this.server = null;
    this.desired = clonePreferences(DEFAULT_PHOTO_SURFACE_PREFERENCES);
    this.phase = 'hydrating';
    this.notice = null;
    this.hydrated = false;
    this.localEditDuringHydration = false;
    this.emit();
    void this.hydrate(this.scope);
  }

  stop(): void {
    if (this.destroyed) return;
    this.invalidate();
    this.session = null;
    this.generation = 0;
    this.server = null;
    this.desired = clonePreferences(DEFAULT_PHOTO_SURFACE_PREFERENCES);
    this.hydrated = false;
    this.localEditDuringHydration = false;
    this.phase = 'idle';
    this.notice = null;
  }

  destroy(): void {
    if (this.destroyed) return;
    this.invalidate();
    this.destroyed = true;
    this.session = null;
  }

  setDesired(preferences: PhotoSurfacePreferences): void {
    if (this.destroyed || !isPhotoSurfacePreferences(preferences)) return;
    this.desired = clonePreferences(preferences);
    if (!this.hydrated) {
      this.localEditDuringHydration = true;
      this.emit();
      return;
    }
    if (this.notice === 'conflict') this.notice = null;
    if (this.activeWritePreferences && samePreferences(this.activeWritePreferences, this.desired)) {
      this.pendingWrite = null;
      this.emit();
      return;
    }
    this.pendingWrite = clonePreferences(this.desired);
    this.phase = this.activeWrite ? 'saving' : 'idle';
    this.emit();
    this.scheduleFlush();
  }

  retry(): void {
    if (this.destroyed || !this.session) return;
    if (!this.hydrated) {
      this.notice = null;
      this.phase = 'hydrating';
      this.emit();
      void this.hydrate(this.scope);
      return;
    }
    if (!this.pendingWrite) return;
    this.notice = null;
    this.phase = this.activeWrite ? 'saving' : 'idle';
    this.emit();
    this.scheduleFlush();
  }

  getState(): PhotoSurfacePreferenceSyncState {
    return {
      preferences: clonePreferences(this.desired),
      generation: this.generation,
      phase: this.phase,
      notice: this.notice,
      canRetry: this.notice === 'unsaved' && this.activeWrite === null && (this.pendingWrite !== null || !this.hydrated)
    };
  }

  private invalidate(): void {
    this.scope += 1;
    this.activeRead?.abort();
    this.activeRead = null;
    this.activeWrite?.abort();
    this.activeWrite = null;
    this.activeWritePreferences = null;
    this.pendingWrite = null;
    this.flushScheduled = false;
  }

  private async hydrate(scope: number, preserveDesired = false): Promise<void> {
    if (!this.session || this.destroyed) return;
    const controller = new AbortController();
    this.activeRead = controller;
    try {
      const response = await getPhotoSurfacePreferences(this.fetcher, controller.signal);
      if (!this.isCurrent(scope, controller)) return;
      this.server = response;
      this.generation = response.generation;
      this.hydrated = true;
      if (!preserveDesired && !this.localEditDuringHydration) {
        this.desired = {
          layout: response.layout,
          thumbnail_size: response.thumbnail_size,
          show_details: response.show_details
        };
      }
      const needsWrite = !samePreferences(this.desired, response);
      this.localEditDuringHydration = false;
      this.phase = 'idle';
      this.activeRead = null;
      if (!needsWrite) {
        this.pendingWrite = null;
        if (this.notice === 'unsaved') this.notice = null;
      }
      this.emit();
      if (needsWrite) {
        this.pendingWrite = clonePreferences(this.desired);
        this.scheduleFlush();
      }
    } catch (error) {
      if (!this.isCurrent(scope, controller)) return;
      this.activeRead = null;
      if (isUnauthorized(error)) {
        this.onSessionExpired?.();
        return;
      }
      this.hydrated = false;
      this.notice = 'unsaved';
      this.phase = 'unsaved';
      this.emit();
    }
  }

  private scheduleFlush(): void {
    if (this.flushScheduled || this.destroyed) return;
    this.flushScheduled = true;
    queueMicrotask(() => {
      this.flushScheduled = false;
      void this.flush();
    });
  }

  private async flush(): Promise<void> {
    if (this.destroyed || !this.session || !this.hydrated || this.activeWrite || !this.pendingWrite || !this.server) return;
    const scope = this.scope;
    const preferences = this.pendingWrite;
    this.pendingWrite = null;
    const controller = new AbortController();
    this.activeWrite = controller;
    this.activeWritePreferences = preferences;
    this.phase = 'saving';
    this.emit();
    try {
      const response = await updatePhotoSurfacePreferences(
        preferences,
        this.generation,
        this.session.csrfToken,
        this.fetcher,
        controller.signal
      );
      if (!this.isCurrent(scope, controller)) return;
      this.activeWrite = null;
      this.activeWritePreferences = null;
      this.server = response;
      this.generation = response.generation;
      this.notice = null;
      const newer = this.pendingWrite !== null;
      if (!newer) {
        this.desired = {
          layout: response.layout,
          thumbnail_size: response.thumbnail_size,
          show_details: response.show_details
        };
        this.phase = 'idle';
      }
      this.emit();
      if (newer) this.scheduleFlush();
    } catch (error) {
      if (!this.isCurrent(scope, controller)) return;
      this.activeWrite = null;
      this.activeWritePreferences = null;
      if (isUnauthorized(error)) {
        this.onSessionExpired?.();
        return;
      }
      if (isPhotoSurfaceConflict(error)) {
        this.pendingWrite = null;
        this.notice = 'conflict';
        this.phase = 'hydrating';
        this.hydrated = false;
        this.localEditDuringHydration = false;
        this.onConflict?.();
        this.emit();
        await this.hydrate(scope);
        return;
      }
      this.pendingWrite = this.pendingWrite ?? clonePreferences(preferences);
      this.notice = 'unsaved';
      this.phase = 'unsaved';
      this.emit();
    }
  }

  private isCurrent(scope: number, controller: AbortController): boolean {
    return (
      (!this.destroyed && scope === this.scope && this.activeRead === controller) ||
      (!this.destroyed && scope === this.scope && this.activeWrite === controller)
    );
  }

  private emit(): void {
    this.onStateChange?.(this.getState());
  }
}

function isPhotoSurfaceConflict(error: unknown): boolean {
  return error instanceof APIError && (error.status === 409 || error.code === 'photo_surface_preferences_conflict');
}

function isUnauthorized(error: unknown): boolean {
  return error instanceof APIError && error.status === 401;
}

function samePreferences(a: PhotoSurfacePreferences, b: PhotoSurfacePreferences): boolean {
  return a.layout === b.layout && a.thumbnail_size === b.thumbnail_size && a.show_details === b.show_details;
}

function clonePreferences(preferences: PhotoSurfacePreferences): PhotoSurfacePreferences {
  return { ...preferences };
}

function isGalleryLayout(value: unknown): value is GalleryLayout {
  return value === 'mosaic' || value === 'grid';
}

function isThumbnailSize(value: unknown): value is ThumbnailSize {
  return value === 'compact' || value === 'comfortable' || value === 'spacious';
}

function isNonnegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function hasExactKeys(value: Record<string, unknown>, keys: string[]): boolean {
  return Object.keys(value).length === keys.length && keys.every((key) => Object.hasOwn(value, key));
}
