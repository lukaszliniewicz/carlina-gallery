import { describe, expect, it, vi } from 'vitest';

import {
  BrowserUploadQueue,
  UploadRequestError,
  getUploadDestinations,
  postBrowserUpload,
  type UploadStatus,
  type UploadTransportRequest
} from './uploads';

const libraryID = '11111111-1111-4111-8111-111111111111';
const uploadID = '22222222-2222-4222-8222-222222222222';

describe('browser upload client', () => {
  it('accepts only the small destination projection and no server-only fields', async () => {
    const fetcher = vi.fn(async () =>
      new Response(
        JSON.stringify({
          destinations: [
            {
              id: 'managed:library',
              kind: 'managed_originals',
              label: 'My photos',
              library_id: libraryID,
              can_select_child: false,
              can_create_child: false
            }
          ],
          limits: { max_bytes: 1024, max_concurrency: 2 }
        }),
        { headers: { 'Content-Type': 'application/json' } }
      )
    );

    await expect(getUploadDestinations(fetcher)).resolves.toEqual({
      destinations: [
        {
          id: 'managed:library',
          kind: 'managed_originals',
          label: 'My photos',
          library_id: libraryID,
          can_select_child: false,
          can_create_child: false
        }
      ],
      limits: { max_bytes: 1024, max_concurrency: 2 }
    });
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/uploads/destinations',
      expect.objectContaining({ credentials: 'same-origin' })
    );

    const leakingFetcher = async () =>
      new Response(
        JSON.stringify({
          destinations: [
            {
              id: 'managed:library',
              kind: 'managed_originals',
              label: 'My photos',
              library_id: libraryID,
              can_select_child: false,
              can_create_child: false,
              storage_path: '/not-for-browser'
            }
          ],
          limits: { max_bytes: 1024, max_concurrency: 2 }
        }),
        { headers: { 'Content-Type': 'application/json' } }
      );
    await expect(getUploadDestinations(leakingFetcher)).rejects.toThrow('upload destinations response is invalid');
  });

  it('uses raw same-origin XHR with progress, CSRF, and an idempotency key outside the URL', async () => {
    const xhr = new FakeXHR();
    const request: UploadTransportRequest = {
      file: fakeFile('water.jpg', 12, 'image/jpeg'),
      destinationID: 'managed:library',
      relativeChild: '',
      idempotencyKey: 'same-key-on-safe-retry',
      csrfToken: 'csrf-token'
    };
    const progress = vi.fn();
    const promise = postBrowserUpload(request, progress, new AbortController().signal, () => xhr as unknown as XMLHttpRequest);

    expect(xhr.method).toBe('POST');
    expect(xhr.url).toBe('/api/v1/uploads?destination_id=managed%3Alibrary&filename=water.jpg&relative_child=');
    expect(xhr.withCredentials).toBe(true);
    expect(xhr.headers).toMatchObject({
      Accept: 'application/json',
      'Content-Type': 'image/jpeg',
      'Idempotency-Key': 'same-key-on-safe-retry',
      'X-CSRF-Token': 'csrf-token'
    });
    expect(xhr.url).not.toContain('csrf-token');
    expect(xhr.url).not.toContain('same-key-on-safe-retry');

    xhr.emitProgress(6, 12);
    xhr.respond(202, readyStatus());
    await expect(promise).resolves.toEqual(readyStatus());
    expect(progress).toHaveBeenCalledWith(0.5);
  });

  it('limits concurrent raw transfers and preserves one key for a retry after an ambiguous failure', async () => {
    const changes: Array<ReturnType<typeof snapshot>> = [];
    const pending: Array<{ request: UploadTransportRequest; resolve: (status: UploadStatus) => void }> = [];
    const transport = vi.fn(
      (request: UploadTransportRequest) =>
        new Promise<UploadStatus>((resolve) => {
          pending.push({ request, resolve });
        })
    );
    const queue = new BrowserUploadQueue({
      csrfToken: 'csrf',
      limits: { max_bytes: 1024, max_concurrency: 99 },
      transport,
      onChange: (items) => changes.push(snapshot(items)),
      newID: sequentialIDs()
    });

    queue.enqueue(Array.from({ length: 17 }, (_, index) => fakeFile(`image-${index}.jpg`, index + 3)), 'managed:library');
    expect(transport).toHaveBeenCalledTimes(16);
    // The local hard cap is deliberately lower than an accidentally generous server response.
    expect(pending).toHaveLength(16);

    pending[0].resolve(readyStatus());
    await settle();
    expect(transport).toHaveBeenCalledTimes(17);
    for (const transfer of [...pending]) transfer.resolve(readyStatus());
    await settle();

    const retryRequests: UploadTransportRequest[] = [];
    let attempts = 0;
    const retryQueue = new BrowserUploadQueue({
      csrfToken: 'csrf',
      limits: { max_bytes: 1024, max_concurrency: 1 },
      transport: async (request) => {
        retryRequests.push(request);
        attempts += 1;
        if (attempts === 1) throw new UploadRequestError('gateway timeout', 504, 'upload_timeout');
        return readyStatus();
      },
      onChange: (items) => changes.push(snapshot(items)),
      newID: sequentialIDs()
    });
    retryQueue.enqueue([fakeFile('retry.jpg', 5)], 'managed:library');
    await settle();
    const failed = changes.at(-1)?.find((item) => item.file.name === 'retry.jpg');
    expect(failed).toMatchObject({ state: 'failed', retryable: true });
    retryQueue.retry(failed!.id);
    await settle();
    expect(retryRequests).toHaveLength(2);
    expect(retryRequests[1].idempotencyKey).toBe(retryRequests[0].idempotencyKey);
    expect(changes.at(-1)?.find((item) => item.file.name === 'retry.jpg')).toMatchObject({ state: 'ready', retryable: false });
  });

  it('freezes the selected destination folder into every queued file and preserves it on retry', async () => {
    const requests: UploadTransportRequest[] = [];
    const changes: Array<ReturnType<typeof snapshot>> = [];
    let attempts = 0;
    const queue = new BrowserUploadQueue({
      csrfToken: 'csrf',
      limits: { max_bytes: 1024, max_concurrency: 1 },
      transport: async (request) => {
        requests.push(request);
        attempts += 1;
        if (attempts === 1) throw new UploadRequestError('network', 0, 'network_error');
        return readyStatus();
      },
      onChange: (items) => changes.push(snapshot(items)),
      newID: sequentialIDs()
    });

    queue.enqueue([fakeFile('trip.jpg', 12)], 'nextcloud_dav:binding', '/2026/Summer');
    await settle();
    const failed = changes.at(-1)?.[0];
    queue.retry(failed!.id);
    await settle();

    expect(requests).toHaveLength(2);
    expect(requests[0]).toMatchObject({
      destinationID: 'nextcloud_dav:binding',
      relativeChild: '/2026/Summer'
    });
    expect(requests[1].relativeChild).toBe('/2026/Summer');
  });

  it('fails too-large files locally without starting a request', () => {
    const transport = vi.fn();
    const changes: Array<ReturnType<typeof snapshot>> = [];
    const queue = new BrowserUploadQueue({
      csrfToken: 'csrf',
      limits: { max_bytes: 4, max_concurrency: 1 },
      transport,
      onChange: (items) => changes.push(snapshot(items)),
      newID: sequentialIDs()
    });

    queue.enqueue([fakeFile('large.jpg', 5)], 'managed:library');
    expect(transport).not.toHaveBeenCalled();
    expect(changes.at(-1)).toMatchObject([{ state: 'failed', retryable: false }]);
  });
});

function readyStatus(): UploadStatus {
  return {
    upload_id: uploadID,
    state: 'ready',
    asset_id: '33333333-3333-4333-8333-333333333333',
    revision_id: '44444444-4444-4444-8444-444444444444',
    bytes: 12,
    media_type: 'image/jpeg',
    filename: 'water.jpg',
    created_at: '2026-08-13T12:00:00Z',
    updated_at: '2026-08-13T12:00:01Z'
  };
}

function fakeFile(name: string, size: number, type = 'image/jpeg') {
  return { name, size, type } as File;
}

function snapshot(items: { id: string; file: File; state: string; retryable: boolean }[]) {
  return items.map((item) => ({ id: item.id, file: { name: item.file.name }, state: item.state, retryable: item.retryable }));
}

function sequentialIDs() {
  let value = 0;
  return () => `opaque-${++value}`;
}

async function settle() {
  await Promise.resolve();
  await Promise.resolve();
  await Promise.resolve();
}

class FakeXHR extends EventTarget {
  method = '';
  url = '';
  withCredentials = false;
  status = 0;
  responseText = '';
  readonly headers: Record<string, string> = {};
  readonly upload = new EventTarget();

  open(method: string, url: string) {
    this.method = method;
    this.url = url;
  }

  setRequestHeader(name: string, value: string) {
    this.headers[name] = value;
  }

  send(_body: File) {}

  abort() {
    this.dispatchEvent(new Event('abort'));
  }

  emitProgress(loaded: number, total: number) {
    const event = new Event('progress') as ProgressEvent;
    Object.defineProperties(event, { lengthComputable: { value: true }, loaded: { value: loaded }, total: { value: total } });
    this.upload.dispatchEvent(event);
  }

  respond(status: number, payload: unknown) {
    this.status = status;
    this.responseText = JSON.stringify(payload);
    this.dispatchEvent(new Event('load'));
  }
}
