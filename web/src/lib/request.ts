import { requestJSON } from './auth';
import { session } from './session.svelte';

/** The server gives up an answer after half a minute. If nothing has come by then, the connection leads nowhere any more. */
const longestWait = 45_000;

/** Asks the server as the person who is signed in. A session that has ended leads to the sign-in page. */
export function ask<T>(path: string, options: {
  method?: 'POST' | 'PUT' | 'PATCH' | 'DELETE';
  body?: unknown;
  signal?: AbortSignal;
  /** A key under which the server does this only once */
  once?: string;
} = {}): Promise<T> {
  const headers: Record<string, string> = {};
  // A change goes on without its answer, so only a question ends by itself.
  const signal = options.method ? options.signal
    : AbortSignal.any([AbortSignal.timeout(longestWait), ...(options.signal ? [options.signal] : [])]);
  if (options.method) headers['X-CSRF-Token'] = session.current?.csrf_token ?? '';
  if (options.once) headers['Idempotency-Key'] = options.once;
  if (options.body !== undefined) headers['Content-Type'] = 'application/json';
  return requestJSON<T>(fetch, path, {
    method: options.method,
    headers,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
    signal
  });
}
