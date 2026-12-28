import { requestJSON } from './auth';
import { session } from './session.svelte';

/** Asks the server as the person who is signed in. A session that has ended leads to the sign-in page. */
export function ask<T>(path: string, options: { method?: 'POST' | 'PUT' | 'DELETE'; body?: unknown; signal?: AbortSignal } = {}): Promise<T> {
  const headers: Record<string, string> = {};
  if (options.method) headers['X-CSRF-Token'] = session.current?.csrf_token ?? '';
  if (options.body !== undefined) headers['Content-Type'] = 'application/json';
  return requestJSON<T>(fetch, path, {
    method: options.method,
    headers,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
    signal: options.signal
  });
}
