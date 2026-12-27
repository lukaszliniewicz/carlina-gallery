import type { GalleryDerivative } from './gallery';

/** A fully negotiated, exact derivative that is safe to request speculatively. */
export type BoundedBytePrefetchTarget = {
  key: string;
  derivative: GalleryDerivative;
  url: string;
  expectedBytes: number;
};

export type BoundedBytePrefetchNetwork = {
  saveData?: boolean;
  effectiveType?: string;
  online?: boolean;
};

export type BoundedBytePrefetchOptions = {
  /** Hard bound for each response, in bytes. */
  itemLimitBytes: number;
  /** Hard aggregate bound for admitted and in-flight responses, in bytes. */
  totalLimitBytes: number;
  /** Maximum number of fetches whose promises have not settled. */
  concurrency: number;
  /** Automatically start eligible work after desired-state updates/completions. */
  autoStart?: boolean;
  fetcher?: (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
  createObjectURL?: (blob: Blob) => string;
  revokeObjectURL?: (url: string) => void;
  network?: BoundedBytePrefetchNetwork;
  /** Add the browser's low-priority request hint when available. */
  lowPriority?: boolean;
  onchange?: (objectURLs: ReadonlyMap<string, string>) => void;
  onpause?: (reason: 'authorization') => void;
  /** Manual/idle callers are told when another transfer may be started. */
  onneedswork?: () => void;
};

type CacheEntry<T extends BoundedBytePrefetchTarget> = {
  target: T;
  objectURL: string;
  lastUsed: number;
};

type ActiveRun<T extends BoundedBytePrefetchTarget> = {
  target: T;
  controller: AbortController;
  reservedBytes: number;
};

const slowConnectionTypes = new Set(['slow-2g', '2g']);

export function isBoundedBytePrefetchNetworkAllowed(network: BoundedBytePrefetchNetwork = {}): boolean {
  if (network.saveData === true || slowConnectionTypes.has(network.effectiveType ?? '')) return false;
  if (network.online === false) return false;
  return true;
}

function isPositiveSafeInteger(value: number): boolean {
  return Number.isSafeInteger(value) && value > 0;
}

/**
 * A session-only, exact-derivative browser byte cache.
 *
 * The controller is deliberately unaware of Timeline/Review policy. Callers
 * provide an ordered desired window and a set of protected (usually visible)
 * keys, then choose whether work is pumped automatically or from an idle
 * callback via startAvailable().
 */
export class BoundedBytePrefetchController<T extends BoundedBytePrefetchTarget> {
  private readonly fetcher: NonNullable<BoundedBytePrefetchOptions['fetcher']>;
  private readonly createObjectURL: NonNullable<BoundedBytePrefetchOptions['createObjectURL']>;
  private readonly revokeObjectURL: NonNullable<BoundedBytePrefetchOptions['revokeObjectURL']>;
  private readonly itemLimitBytes: number;
  private readonly totalLimitBytes: number;
  private readonly concurrency: number;
  private readonly autoStart: boolean;
  private readonly lowPriority: boolean;
  private readonly onchange?: BoundedBytePrefetchOptions['onchange'];
  private readonly onpause?: BoundedBytePrefetchOptions['onpause'];
  private readonly onneedswork?: BoundedBytePrefetchOptions['onneedswork'];
  private readonly entries = new Map<string, CacheEntry<T>>();
  private readonly active = new Map<string, ActiveRun<T>>();
  /** Keys which failed or were evicted while still in the same desired set. */
  private readonly blockedKeys = new Set<string>();
  private desired = new Map<string, T>();
  private protectedKeys = new Set<string>();
  private clock = 0;
  private reservedBytesValue = 0;
  private enabled = true;
  private networkAllowed: boolean;
  private paused = false;
  private closed = false;
  private removeNetworkListeners: (() => void) | null = null;

  constructor(options: BoundedBytePrefetchOptions) {
    if (!isPositiveSafeInteger(options.itemLimitBytes)) {
      throw new Error('Byte-prefetch item limit must be a positive safe integer');
    }
    if (!isPositiveSafeInteger(options.totalLimitBytes)) {
      throw new Error('Byte-prefetch total limit must be a positive safe integer');
    }
    if (!isPositiveSafeInteger(options.concurrency)) {
      throw new Error('Byte-prefetch concurrency must be a positive safe integer');
    }
    this.fetcher = options.fetcher ?? fetch;
    this.createObjectURL = options.createObjectURL ?? ((blob) => URL.createObjectURL(blob));
    this.revokeObjectURL = options.revokeObjectURL ?? ((url) => URL.revokeObjectURL(url));
    this.itemLimitBytes = options.itemLimitBytes;
    this.totalLimitBytes = options.totalLimitBytes;
    this.concurrency = options.concurrency;
    this.autoStart = options.autoStart ?? true;
    this.lowPriority = options.lowPriority ?? false;
    this.onchange = options.onchange;
    this.onpause = options.onpause;
    this.onneedswork = options.onneedswork;
    this.networkAllowed = isBoundedBytePrefetchNetworkAllowed(options.network);
  }

  get completedBytes(): number {
    return this.totalBytes();
  }

  get reservedBytes(): number {
    return this.reservedBytesValue;
  }

  get activeCount(): number {
    return this.active.size;
  }

  /** Replace the desired ordered window and protected/visible keys. */
  updateDesired(targets: readonly T[], protectedKeys: ReadonlySet<string> = new Set()): void {
    if (this.closed) return;
    const nextDesired = new Map<string, T>();
    for (const target of targets) {
      if (!nextDesired.has(target.key)) nextDesired.set(target.key, target);
    }
    for (const key of this.blockedKeys) {
      if (!nextDesired.has(key)) this.blockedKeys.delete(key);
    }
    this.desired = nextDesired;
    this.protectedKeys = new Set(protectedKeys);
    for (const key of this.protectedKeys) this.touch(key);
    for (const [key, run] of this.active) {
      if (!this.desired.has(key) || this.protectedKeys.has(key)) run.controller.abort();
    }
    if (!this.isAllowed()) {
      this.clearEntries();
      return;
    }
    this.evictToLimit(0);
    this.pumpOrNotify();
  }

  /** Start as many eligible transfers as the configured bounds allow. */
  startAvailable(): void {
    if (this.closed || this.autoStart) return;
    this.pump();
    this.notifyNeedsWork();
  }

  setEnabled(enabled: boolean): void {
    if (this.closed) return;
    this.enabled = enabled;
    if (!enabled) {
      this.suspendAndClearEntries();
      return;
    }
    this.pumpOrNotify();
  }

  /** Re-evaluate browser network hints without touching visible loading. */
  setNetwork(network: BoundedBytePrefetchNetwork): void {
    if (this.closed) return;
    this.networkAllowed = isBoundedBytePrefetchNetworkAllowed(network);
    if (!this.networkAllowed) {
      this.suspendAndClearEntries();
      return;
    }
    this.pumpOrNotify();
  }

  /** Attach optional browser network-hint listeners. Safe in SSR/tests. */
  startNetworkMonitoring(): void {
    if (this.closed || this.removeNetworkListeners || typeof navigator === 'undefined' || typeof window === 'undefined') return;
    const connection = (navigator as Navigator & {
      connection?: {
        saveData?: boolean;
        effectiveType?: string;
        addEventListener?: (type: 'change', listener: () => void) => void;
        removeEventListener?: (type: 'change', listener: () => void) => void;
      };
    }).connection;
    const readNetwork = () => this.setNetwork({
      saveData: connection?.saveData,
      effectiveType: connection?.effectiveType,
      online: navigator.onLine
    });
    const onNetworkChange = () => readNetwork();
    connection?.addEventListener?.('change', onNetworkChange);
    window.addEventListener('online', onNetworkChange);
    window.addEventListener('offline', onNetworkChange);
    this.removeNetworkListeners = () => {
      connection?.removeEventListener?.('change', onNetworkChange);
      window.removeEventListener('online', onNetworkChange);
      window.removeEventListener('offline', onNetworkChange);
    };
    readNetwork();
  }

  /** Permanently pause this controller session after an authorization failure. */
  pauseForAuthorization(): void {
    if (this.closed || this.paused) return;
    this.paused = true;
    this.clear();
    this.onpause?.('authorization');
  }

  /** Touch an exact cached target, keeping its URL eligible for LRU retention. */
  touch(key: string): string | null {
    const entry = this.entries.get(key);
    if (!entry) return null;
    entry.lastUsed = ++this.clock;
    return entry.objectURL;
  }

  objectURLForKey(key: string): string | null {
    return this.touch(key);
  }

  /** A stable exact derivative-id projection for media-rendering overrides. */
  objectURLs(): ReadonlyMap<string, string> {
    return new Map([...this.entries.values()].map((entry) => [entry.target.derivative.id, entry.objectURL]));
  }

  clear(): void {
    if (this.closed) return;
    this.abortAll();
    this.desired = new Map();
    this.protectedKeys = new Set();
    this.blockedKeys.clear();
    this.clearEntries();
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    this.removeNetworkListeners?.();
    this.removeNetworkListeners = null;
    this.abortAll();
    this.clearEntries();
    this.desired = new Map();
    this.protectedKeys = new Set();
    this.blockedKeys.clear();
  }

  private isAllowed(): boolean {
    return this.enabled && this.networkAllowed && !this.paused && !this.closed;
  }

  private pumpOrNotify(): void {
    if (!this.isAllowed()) return;
    if (this.autoStart) this.pump();
    else this.notifyNeedsWork();
  }

  private pump(): void {
    if (!this.isAllowed()) return;
    while (this.active.size < this.concurrency) {
      const target = this.nextTarget();
      if (!target || !this.reserve(target.expectedBytes)) break;
      const run: ActiveRun<T> = {
        target,
        controller: new AbortController(),
        reservedBytes: target.expectedBytes
      };
      this.active.set(target.key, run);
      void this.fetchOne(run);
    }
  }

  private nextTarget(): T | null {
    for (const target of this.desired.values()) {
      if (!this.entries.has(target.key) && !this.active.has(target.key) && !this.blockedKeys.has(target.key) &&
        !this.protectedKeys.has(target.key) && this.isAdmissibleByteSize(target.expectedBytes)) return target;
    }
    return null;
  }

  private reserve(bytes: number): boolean {
    if (!this.isAdmissibleByteSize(bytes)) return false;
    if (!this.evictToLimit(this.reservedBytesValue + bytes)) return false;
    if (this.totalBytes() + this.reservedBytesValue + bytes > this.totalLimitBytes) return false;
    this.reservedBytesValue += bytes;
    return true;
  }

  private evictToLimit(reservationBytes: number): boolean {
    while (this.totalBytes() + reservationBytes > this.totalLimitBytes) {
      const candidates = [...this.entries.values()]
        .filter((entry) => !this.protectedKeys.has(entry.target.key))
        .sort((left, right) => {
          const leftDesired = this.desired.has(left.target.key) ? 1 : 0;
          const rightDesired = this.desired.has(right.target.key) ? 1 : 0;
          return leftDesired - rightDesired || left.lastUsed - right.lastUsed;
        });
      const candidate = candidates[0];
      if (!candidate) return false;
      this.entries.delete(candidate.target.key);
      // If the same desired window cannot hold this target, do not immediately
      // fetch it again. It becomes eligible after leaving and re-entering.
      if (this.desired.has(candidate.target.key)) this.blockedKeys.add(candidate.target.key);
      this.revokeObjectURL(candidate.objectURL);
      this.notify();
    }
    return true;
  }

  private isAdmissibleByteSize(bytes: number): boolean {
    return Number.isSafeInteger(bytes) && bytes > 0 && bytes <= this.itemLimitBytes;
  }

  private canNotifyNeedsWork(): boolean {
    if (!this.isAllowed() || this.active.size >= this.concurrency) return false;
    const target = this.nextTarget();
    if (!target) return false;
    const available = this.totalLimitBytes - this.totalBytes() - this.reservedBytesValue;
    if (target.expectedBytes <= available) return true;
    let reclaimable = 0;
    for (const entry of this.entries.values()) {
      if (!this.protectedKeys.has(entry.target.key)) reclaimable += entry.target.expectedBytes;
    }
    return target.expectedBytes <= available + reclaimable;
  }

  private notifyNeedsWork(): void {
    if (!this.autoStart && this.canNotifyNeedsWork()) this.onneedswork?.();
  }

  private async fetchOne(run: ActiveRun<T>): Promise<void> {
    try {
      const init: RequestInit = {
        method: 'GET',
        credentials: 'same-origin',
        signal: run.controller.signal
      };
      if (this.lowPriority) {
        (init as RequestInit & { priority?: 'low' }).priority = 'low';
      }
      const response = await this.fetcher(run.target.url, init);
      if (response.status === 401 || response.status === 403) {
        this.pauseForAuthorization();
        return;
      }
      if (response.status !== 200 || !this.hasExpectedHeaders(response, run.target)) {
        throw new Error('response did not match the exact derivative contract');
      }
      const bytes = await readBoundedResponse(response, run.target.expectedBytes, run.controller.signal, this.itemLimitBytes);
      if (!this.isCurrentRunWanted(run)) return;
      const objectURL = this.createObjectURL(new Blob(bytes, { type: run.target.derivative.media_type }));
      if (!this.isCurrentRunWanted(run)) {
        this.revokeObjectURL(objectURL);
        return;
      }
      // Move the same bytes from the in-flight reservation to the completed
      // entry without briefly double-counting them in the aggregate bound.
      this.releaseReservation(run);
      this.entries.set(run.target.key, { target: run.target, objectURL, lastUsed: ++this.clock });
      this.blockedKeys.delete(run.target.key);
      this.notify();
    } catch {
      // Speculative failures are deliberately silent and do not retry until
      // the target leaves and later re-enters the desired set.
      if (!run.controller.signal.aborted) this.blockedKeys.add(run.target.key);
    } finally {
      if (this.active.get(run.target.key) === run) this.active.delete(run.target.key);
      this.releaseReservation(run);
      if (this.autoStart) this.pump();
      else this.notifyNeedsWork();
    }
  }

  private isCurrentRunWanted(run: ActiveRun<T>): boolean {
    return this.active.get(run.target.key) === run && !run.controller.signal.aborted &&
      this.isAllowed() && this.desired.has(run.target.key) && !this.protectedKeys.has(run.target.key);
  }

  private hasExpectedHeaders(response: Response, target: T): boolean {
    const contentLength = Number(response.headers.get('Content-Length'));
    const mediaType = (response.headers.get('Content-Type') ?? '').split(';', 1)[0]?.trim().toLowerCase();
    return Number.isSafeInteger(contentLength) && contentLength === target.expectedBytes &&
      mediaType === target.derivative.media_type;
  }

  private abortAll(): void {
    for (const run of this.active.values()) run.controller.abort();
  }

  private releaseReservation(run: ActiveRun<T>): void {
    if (run.reservedBytes === 0) return;
    this.reservedBytesValue = Math.max(0, this.reservedBytesValue - run.reservedBytes);
    run.reservedBytes = 0;
  }

  private suspendAndClearEntries(): void {
    this.abortAll();
    this.blockedKeys.clear();
    this.clearEntries();
  }

  private clearEntries(): void {
    if (!this.entries.size) return;
    for (const entry of this.entries.values()) this.revokeObjectURL(entry.objectURL);
    this.entries.clear();
    this.notify();
  }

  private totalBytes(): number {
    return [...this.entries.values()].reduce((total, entry) => total + entry.target.expectedBytes, 0);
  }

  private notify(): void {
    this.onchange?.(this.objectURLs());
  }
}

export async function readBoundedResponse(
  response: Response,
  expectedBytes: number,
  signal: AbortSignal,
  itemLimitBytes: number
): Promise<ArrayBuffer[]> {
  if (!response.body) throw new Error('missing response body');
  const reader = response.body.getReader();
  const chunks: ArrayBuffer[] = [];
  let received = 0;
  try {
    while (true) {
      if (signal.aborted) throw new DOMException('Aborted', 'AbortError');
      const next = await reader.read();
      if (next.done) break;
      const chunk = next.value;
      received += chunk.byteLength;
      if (received > expectedBytes || received > itemLimitBytes) {
        await reader.cancel();
        throw new Error('response exceeded declared byte bound');
      }
      const copy = new ArrayBuffer(chunk.byteLength);
      new Uint8Array(copy).set(chunk);
      chunks.push(copy);
    }
    if (received !== expectedBytes) throw new Error('response byte count did not match declaration');
    return chunks;
  } catch (error) {
    try {
      await reader.cancel();
    } catch {
      // The stream may already be closed or cancelled.
    }
    throw error;
  }
}
