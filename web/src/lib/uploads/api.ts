import { APIError } from '../auth';
import type { SourceFolder } from '../folders/api';
import { ask } from '../request';
import { session } from '../session.svelte';

/** Where photos can be put. Without a folder, the gallery keeps them itself. */
export type Destination = { library: string; folder?: string; name?: string; kind?: SourceFolder['kind'] };

export type Destinations = { destinations: Destination[]; limits: { max_bytes: number; max_concurrency: number } };

export type Status = {
  upload_id: string;
  state: 'receiving' | 'publishing' | 'inspecting' | 'reconciling' | 'ready' | 'conflict' | 'failed' | 'cancelled';
  /** It failed because the gallery cannot read the file. */
  unreadable?: boolean;
};

export const destinations = (signal?: AbortSignal) => ask<Destinations>('/api/v1/uploads/destinations', { signal });

export const statusOf = (id: string) => ask<Status>(`/api/v1/uploads/${encodeURIComponent(id)}`);

/** With the same key, the server takes a file only once, however often it is sent. */
export function send(
  file: File, { library, folder }: Destination, key: string, signal: AbortSignal, onshare: (share: number) => void
): Promise<Status> {
  const query = new URLSearchParams({ library, ...(folder && { folder }), filename: file.name });
  // Fetch cannot say how much has been sent.
  const request = new XMLHttpRequest();
  return new Promise((resolve, reject) => {
    const answer = () => {
      try {
        return JSON.parse(request.responseText);
      } catch {
        return undefined;
      }
    };
    request.open('POST', `/api/v1/uploads?${query}`);
    request.setRequestHeader('Content-Type', file.type || 'application/octet-stream');
    request.setRequestHeader('Idempotency-Key', key);
    request.setRequestHeader('X-CSRF-Token', session.current?.csrf_token ?? '');
    request.upload.onprogress = ({ loaded, total }) => onshare(total ? loaded / total : 0);
    request.onload = () => {
      const { status } = request;
      if (status === 202) resolve(answer());
      else reject(new APIError(`HTTP ${status}`, status, answer()?.error?.code ?? 'request_failed'));
    };
    request.onerror = () => reject(new APIError('no connection', 0, 'no_connection'));
    const stop = () => request.abort();
    signal.addEventListener('abort', stop, { once: true });
    // The signal lives on, and would keep the file in memory.
    request.onloadend = () => signal.removeEventListener('abort', stop);
    request.onabort = () => reject(signal.reason);
    request.send(file);
  });
}
