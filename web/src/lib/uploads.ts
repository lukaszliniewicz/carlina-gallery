import { APIError, type Fetcher } from './auth';

export type UploadDestinationKind = 'managed_originals' | 'nextcloud_dav';
/** The exact local control that opened the root-owned upload workspace. */
export type UploadRequest = { opener: HTMLElement };
export type UploadState =
  | 'receiving'
  | 'publishing'
  | 'inspecting'
  | 'reconciling'
  | 'ready'
  | 'conflict'
  | 'failed'
  | 'cancelled';

export type UploadDestination = {
  id: string;
  kind: UploadDestinationKind;
  label: string;
  library_id: string;
  can_select_child: boolean;
  can_create_child: boolean;
};

export type UploadLimits = {
  max_bytes: number;
  max_concurrency: number;
};

export type UploadDestinationsResult = {
  destinations: UploadDestination[];
  limits: UploadLimits;
};

export type UploadStatus = {
  upload_id: string;
  state: UploadState;
  job_id?: string;
  asset_id?: string;
  revision_id?: string;
  bytes?: number;
  media_type?: string;
  filename: string;
  created_at: string;
  updated_at: string;
};

export type UploadQueueState =
  | 'queued'
  | 'uploading'
  | 'processing'
  | 'ready'
  | 'conflict'
  | 'failed'
  | 'cancelled';

export type UploadQueueItem = {
  id: string;
  file: File;
  destinationID: string;
  relativeChild: string;
  idempotencyKey: string;
  state: UploadQueueState;
  progress: number;
  status?: UploadStatus;
  message: string;
  retryable: boolean;
};

export type UploadTransportRequest = {
  file: File;
  destinationID: string;
  relativeChild: string;
  idempotencyKey: string;
  csrfToken: string;
};

export type UploadTransport = (
  request: UploadTransportRequest,
  onProgress: (fraction: number) => void,
  signal: AbortSignal
) => Promise<UploadStatus>;

export type BrowserUploadQueueOptions = {
  csrfToken: string;
  limits: UploadLimits;
  onChange: (items: UploadQueueItem[]) => void;
  onReady?: (status: UploadStatus) => void;
  transport?: UploadTransport;
  fetcher?: Fetcher;
  pollIntervalMs?: number;
  newID?: () => string;
};

type InternalQueueItem = UploadQueueItem & {
  transferController?: AbortController;
  pollController?: AbortController;
  cancelledByUser: boolean;
};

const maxClientConcurrency = 16;
const defaultPollIntervalMs = 1_000;
const terminalStates = new Set<UploadQueueState>(['ready', 'conflict', 'failed', 'cancelled']);

export class BrowserUploadQueue {
  private readonly csrfToken: string;
  private readonly onChange: (items: UploadQueueItem[]) => void;
  private readonly onReady?: (status: UploadStatus) => void;
  private readonly transport: UploadTransport;
  private readonly fetcher: Fetcher;
  private readonly pollIntervalMs: number;
  private readonly newID: () => string;
  private readonly items = new Map<string, InternalQueueItem>();
  private maxBytes: number;
  private maxConcurrency: number;
  private activeTransfers = 0;
  private disposed = false;

  constructor(options: BrowserUploadQueueOptions) {
    this.csrfToken = options.csrfToken;
    this.onChange = options.onChange;
    this.onReady = options.onReady;
    this.transport = options.transport ?? postBrowserUpload;
    this.fetcher = options.fetcher ?? fetch;
    this.pollIntervalMs = Math.max(100, Math.floor(options.pollIntervalMs ?? defaultPollIntervalMs));
    this.newID = options.newID ?? newOpaqueID;
    this.maxBytes = normalizeMaxBytes(options.limits.max_bytes);
    this.maxConcurrency = normalizeConcurrency(options.limits.max_concurrency);
  }

  configure(limits: UploadLimits) {
    this.maxBytes = normalizeMaxBytes(limits.max_bytes);
    this.maxConcurrency = normalizeConcurrency(limits.max_concurrency);
    this.pump();
  }

  enqueue(files: Iterable<File>, destinationID: string, relativeChild = '') {
    const normalizedDestinationID = destinationID.trim();
    const normalizedRelativeChild = relativeChild.trim();
    for (const file of files) {
      const item: InternalQueueItem = {
        id: this.newID(),
        file,
        destinationID: normalizedDestinationID,
        relativeChild: normalizedRelativeChild,
        idempotencyKey: this.newID(),
        state: 'queued',
        progress: 0,
        message: 'Waiting to upload.',
        retryable: false,
        cancelledByUser: false
      };
      if (!normalizedDestinationID) {
        item.state = 'failed';
        item.message = 'Choose a destination before uploading.';
      } else if (!isSafeFilename(file.name)) {
        item.state = 'failed';
        item.message = 'This filename cannot be uploaded.';
      } else if (!Number.isSafeInteger(file.size) || file.size <= 0) {
        item.state = 'failed';
        item.message = 'Empty files cannot be uploaded.';
      } else if (file.size > this.maxBytes) {
        item.state = 'failed';
        item.message = `This file exceeds the ${formatBytes(this.maxBytes)} upload limit.`;
      }
      this.items.set(item.id, item);
    }
    this.emit();
    this.pump();
  }

  retry(id: string) {
    const item = this.items.get(id);
    if (!item || !item.retryable || item.state !== 'failed' || this.disposed) return;
    item.state = 'queued';
    item.progress = 0;
    item.message = 'Waiting to retry safely.';
    item.retryable = false;
    item.cancelledByUser = false;
    // The original key deliberately survives retries: a request that completed
    // server-side just before a network failure cannot create a second import.
    this.emit();
    this.pump();
  }

  cancelTransfer(id: string) {
    const item = this.items.get(id);
    if (!item || this.disposed || (item.state !== 'queued' && item.state !== 'uploading')) return;
    item.cancelledByUser = true;
    item.transferController?.abort();
    item.state = 'cancelled';
    item.message = item.transferController ? 'Transfer cancelled.' : 'Upload cancelled before it started.';
    item.retryable = false;
    this.emit();
    this.pump();
  }

  remove(id: string) {
    const item = this.items.get(id);
    if (!item || !terminalStates.has(item.state)) return;
    item.transferController?.abort();
    item.pollController?.abort();
    this.items.delete(id);
    this.emit();
  }

  dispose() {
    this.disposed = true;
    for (const item of this.items.values()) {
      item.transferController?.abort();
      item.pollController?.abort();
    }
  }

  private pump() {
    if (this.disposed) return;
    while (this.activeTransfers < this.maxConcurrency) {
      const item = [...this.items.values()].find((candidate) => candidate.state === 'queued');
      if (!item) return;
      this.startTransfer(item);
    }
  }

  private startTransfer(item: InternalQueueItem) {
    item.state = 'uploading';
    item.progress = 0;
    item.message = 'Uploading…';
    item.cancelledByUser = false;
    const controller = new AbortController();
    item.transferController = controller;
    this.activeTransfers += 1;
    this.emit();

    void this.transport(
      {
        file: item.file,
        destinationID: item.destinationID,
        relativeChild: item.relativeChild,
        idempotencyKey: item.idempotencyKey,
        csrfToken: this.csrfToken
      },
      (fraction) => {
        if (this.disposed || item.transferController !== controller || item.cancelledByUser) return;
        item.progress = clampUnit(fraction);
        this.emit();
      },
      controller.signal
    )
      .then((status) => {
        if (this.disposed || item.transferController !== controller || item.cancelledByUser) return;
        item.transferController = undefined;
        this.applyStatus(item, status);
        if (!terminalStates.has(item.state)) void this.poll(item);
      })
      .catch((error: unknown) => {
        if (this.disposed || item.transferController !== controller || item.cancelledByUser || isAbortError(error)) return;
        item.transferController = undefined;
        this.applyTransferError(item, error);
      })
      .finally(() => {
        this.activeTransfers -= 1;
        this.emit();
        this.pump();
      });
  }

  private async poll(item: InternalQueueItem) {
    const controller = new AbortController();
    item.pollController = controller;
    while (!this.disposed && !controller.signal.aborted && !terminalStates.has(item.state)) {
      try {
        await delay(this.pollIntervalMs, controller.signal);
        if (this.disposed || controller.signal.aborted) return;
        const status = await getUploadStatus(item.status?.upload_id ?? '', this.fetcher, controller.signal);
        if (this.disposed || controller.signal.aborted || item.pollController !== controller) return;
        this.applyStatus(item, status);
      } catch (error) {
        if (this.disposed || controller.signal.aborted || isAbortError(error)) return;
        // The initial POST may already be durable. Keep checking rather than
        // turning a transient status-read problem into a false failed import.
        item.message = 'Upload accepted; waiting to verify it…';
        this.emit();
      }
    }
    if (item.pollController === controller) item.pollController = undefined;
  }

  private applyStatus(item: InternalQueueItem, status: UploadStatus) {
    const previous = item.state;
    item.status = status;
    item.progress = status.state === 'ready' ? 1 : Math.max(item.progress, 1);
    item.retryable = false;
    switch (status.state) {
      case 'ready':
        item.state = 'ready';
        item.message = 'Ready in your library.';
        break;
      case 'conflict':
        item.state = 'conflict';
        item.message = 'This upload conflicts with an existing file or request.';
        break;
      case 'failed':
        item.state = 'failed';
        item.message = 'The server could not process this file.';
        break;
      case 'cancelled':
        item.state = 'cancelled';
        item.message = 'Upload cancelled.';
        break;
      default:
        item.state = 'processing';
        item.message = 'Upload accepted; inspecting image…';
    }
    this.emit();
    if (previous !== 'ready' && item.state === 'ready') this.onReady?.(status);
  }

  private applyTransferError(item: InternalQueueItem, error: unknown) {
    const requestError = error instanceof UploadRequestError ? error : null;
    item.state = requestError?.status === 409 ? 'conflict' : 'failed';
    item.retryable = item.state === 'failed' && isRetryableUploadError(error);
    item.message = uploadErrorMessage(error);
  }

  private emit() {
    if (this.disposed) return;
    this.onChange(
      [...this.items.values()].map(({ transferController: _transfer, pollController: _poll, cancelledByUser: _cancelled, ...item }) => ({
        ...item
      }))
    );
  }
}

export async function getUploadDestinations(fetcher: Fetcher = fetch): Promise<UploadDestinationsResult> {
  const response = await fetcher('/api/v1/uploads/destinations', {
    headers: { Accept: 'application/json' },
    credentials: 'same-origin'
  });
  const payload = await responsePayload(response);
  if (!response.ok) throw responseError(response.status, payload);
  if (!isUploadDestinationsResult(payload)) throw new Error('The upload destinations response is invalid.');
  return payload;
}

export async function getUploadStatus(
  uploadID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<UploadStatus> {
  if (!isUUID(uploadID)) throw new Error('The upload identifier is invalid.');
  const response = await fetcher(`/api/v1/uploads/${encodeURIComponent(uploadID)}`, {
    headers: { Accept: 'application/json' },
    credentials: 'same-origin',
    signal
  });
  const payload = await responsePayload(response);
  if (!response.ok) throw responseError(response.status, payload);
  if (!isUploadStatus(payload)) throw new Error('The upload status response is invalid.');
  return payload;
}

export function postBrowserUpload(
  request: UploadTransportRequest,
  onProgress: (fraction: number) => void,
  signal: AbortSignal,
  xhrFactory: () => XMLHttpRequest = () => new XMLHttpRequest()
): Promise<UploadStatus> {
  const parameters = new URLSearchParams({
    destination_id: request.destinationID,
    filename: request.file.name,
    relative_child: request.relativeChild
  });
  return new Promise((resolve, reject) => {
    const xhr = xhrFactory();
    let settled = false;
    const finish = (callback: () => void) => {
      if (settled) return;
      settled = true;
      signal.removeEventListener('abort', abort);
      callback();
    };
    const abort = () => {
      try {
        xhr.abort();
      } finally {
        finish(() => reject(abortError()));
      }
    };
    if (signal.aborted) {
      abort();
      return;
    }
    xhr.open('POST', `/api/v1/uploads?${parameters.toString()}`, true);
    xhr.withCredentials = true;
    xhr.setRequestHeader('Accept', 'application/json');
    xhr.setRequestHeader('Content-Type', request.file.type || 'application/octet-stream');
    xhr.setRequestHeader('Idempotency-Key', request.idempotencyKey);
    xhr.setRequestHeader('X-CSRF-Token', request.csrfToken);
    xhr.upload.addEventListener('progress', (event) => {
      if (event.lengthComputable && event.total > 0) onProgress(event.loaded / event.total);
    });
    xhr.addEventListener('load', () => {
      finish(() => {
        const payload = parseJSON(xhr.responseText);
        if (xhr.status !== 202) {
          reject(responseError(xhr.status, payload));
          return;
        }
        if (!isUploadStatus(payload)) {
          reject(new Error('The upload response is invalid.'));
          return;
        }
        resolve(payload);
      });
    });
    xhr.addEventListener('error', () => finish(() => reject(new UploadRequestError('The upload connection failed.', 0, 'network_error'))));
    xhr.addEventListener('timeout', () => finish(() => reject(new UploadRequestError('The upload connection timed out.', 0, 'timeout'))));
    xhr.addEventListener('abort', () => finish(() => reject(abortError())));
    signal.addEventListener('abort', abort, { once: true });
    xhr.send(request.file);
  });
}

export class UploadRequestError extends APIError {}

function responseError(status: number, payload: unknown) {
  if (isRecord(payload) && isRecord(payload.error)) {
    const code = typeof payload.error.code === 'string' ? payload.error.code : 'request_failed';
    const message = typeof payload.error.message === 'string' ? payload.error.message : 'The upload request failed.';
    return new UploadRequestError(message, status, code);
  }
  return new UploadRequestError('The upload request failed.', status, 'request_failed');
}

async function responsePayload(response: Response): Promise<unknown> {
  try {
    return await response.json();
  } catch {
    return undefined;
  }
}

function parseJSON(value: string): unknown {
  try {
    return JSON.parse(value) as unknown;
  } catch {
    return undefined;
  }
}

function isUploadDestinationsResult(value: unknown): value is UploadDestinationsResult {
  if (!hasExactKeys(value, ['destinations', 'limits']) || !Array.isArray(value.destinations) || !isUploadLimits(value.limits)) return false;
  return value.destinations.every(isUploadDestination);
}

function isUploadDestination(value: unknown): value is UploadDestination {
  return (
    hasExactKeys(value, ['id', 'kind', 'label', 'library_id', 'can_select_child', 'can_create_child'], ['library', 'folder', 'name']) &&
    isSafeID(value.id) &&
    (value.kind === 'managed_originals' || value.kind === 'nextcloud_dav') &&
    isSafeLabel(value.label) &&
    isUUID(value.library_id) &&
    typeof value.can_select_child === 'boolean' &&
    typeof value.can_create_child === 'boolean'
  );
}

function isUploadLimits(value: unknown): value is UploadLimits {
  return (
    hasExactKeys(value, ['max_bytes', 'max_concurrency']) &&
    isPositiveSafeInteger(value.max_bytes) &&
    isPositiveSafeInteger(value.max_concurrency)
  );
}

function isUploadStatus(value: unknown): value is UploadStatus {
  if (!hasExactKeys(value, ['upload_id', 'state', 'filename', 'created_at', 'updated_at'], ['job_id', 'asset_id', 'revision_id', 'bytes', 'media_type'])) {
    return false;
  }
  return (
    isUUID(value.upload_id) &&
    isUploadState(value.state) &&
    isSafeFilename(value.filename) &&
    isRFC3339Instant(value.created_at) &&
    isRFC3339Instant(value.updated_at) &&
    (value.job_id === undefined || isUUID(value.job_id)) &&
    (value.asset_id === undefined || isUUID(value.asset_id)) &&
    (value.revision_id === undefined || isUUID(value.revision_id)) &&
    (value.bytes === undefined || isPositiveSafeInteger(value.bytes)) &&
    (value.media_type === undefined || isMediaType(value.media_type))
  );
}

function isUploadState(value: unknown): value is UploadState {
  return typeof value === 'string' && ['receiving', 'publishing', 'inspecting', 'reconciling', 'ready', 'conflict', 'failed', 'cancelled'].includes(value);
}

function hasExactKeys(value: unknown, required: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return required.every((field) => Object.hasOwn(value, field)) && keys.every((field) => required.includes(field) || optional.includes(field));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isPositiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
}

function isSafeID(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\u0000-\u001f\u007f]/.test(value);
}

function isSafeLabel(value: unknown): value is string {
  return typeof value === 'string' && value.trim().length > 0 && value.length <= 512 && !/[\u0000-\u001f\u007f]/.test(value);
}

function isSafeFilename(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\\/\u0000-\u001f\u007f]/.test(value);
}

function isMediaType(value: unknown): value is string {
  return typeof value === 'string' && /^[!#$%&'*+.^_`|~0-9A-Za-z-]+\/[!#$%&'*+.^_`|~0-9A-Za-z-]+(?:\s*;\s*[^\s;=]+=[^\s;]+)*$/.test(value);
}

function isRFC3339Instant(value: unknown): value is string {
  return typeof value === 'string' && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value) && Number.isFinite(Date.parse(value));
}

function isRetryableUploadError(error: unknown) {
  if (!(error instanceof UploadRequestError)) return !isAbortError(error);
  return error.status === 0 || error.status === 408 || error.status === 429 || error.status >= 500;
}

function uploadErrorMessage(error: unknown) {
  if (!(error instanceof UploadRequestError)) return 'The upload connection failed. You can retry safely.';
  if (error.status === 400) return 'The upload request was not accepted.';
  if (error.status === 401) return 'Your session expired. Sign in again, then retry.';
  if (error.status === 403) return 'You no longer have permission to upload here.';
  if (error.status === 404) return 'This upload destination is no longer available.';
  if (error.status === 413) return 'This file exceeds the upload limit.';
  if (error.status === 422) return 'This file is not a supported image.';
  if (error.status === 409) return 'This upload conflicts with an existing file or request.';
  if (error.status === 429) return 'All upload slots are busy. You can retry shortly.';
  if (error.status >= 500 || error.status === 0) return 'The server did not confirm this upload. You can retry safely.';
  return error.message || 'The upload could not be completed.';
}

function normalizeMaxBytes(value: number) {
  return isPositiveSafeInteger(value) ? value : 1;
}

function normalizeConcurrency(value: number) {
  return isPositiveSafeInteger(value) ? Math.min(value, maxClientConcurrency) : 1;
}

function clampUnit(value: number) {
  return Math.min(1, Math.max(0, Number.isFinite(value) ? value : 0));
}

export function formatBytes(value: number) {
  if (value < 1024 * 1024) return `${Math.max(1, Math.floor(value / 1024))} KB`;
  return `${(value / (1024 * 1024)).toFixed(value >= 100 * 1024 * 1024 ? 0 : 1)} MB`;
}

function delay(milliseconds: number, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    const timeout = globalThis.setTimeout(resolve, milliseconds);
    const abort = () => {
      globalThis.clearTimeout(timeout);
      reject(abortError());
    };
    signal.addEventListener('abort', abort, { once: true });
  });
}

function abortError() {
  const error = new Error('The upload was cancelled.');
  error.name = 'AbortError';
  return error;
}

function isAbortError(value: unknown) {
  return value instanceof Error && value.name === 'AbortError';
}

function newOpaqueID() {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') return crypto.randomUUID();
  return `upload-${Date.now()}-${Math.random().toString(36).slice(2)}`;
}
