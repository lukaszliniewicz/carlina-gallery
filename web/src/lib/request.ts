import { APIError, request, requestJSON } from './auth';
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

/** The connection broke while the server was at work. It goes on, and nobody knows yet what comes of it. */
export class BrokenOff extends Error {}

/** The server says something every few seconds. A proxy can keep a connection open that leads nowhere any more. */
const silence = 45_000;

async function next(reader: ReadableStreamDefaultReader<string>) {
  let waiting: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      reader.read(),
      new Promise<never>((_, reject) => { waiting = setTimeout(() => reject(new BrokenOff()), silence); })
    ]);
  } catch {
    void reader.cancel().catch(() => {});
    throw new BrokenOff();
  } finally {
    clearTimeout(waiting);
  }
}

/** The server gave up in the middle of its work. */
export class Stopped extends APIError {}

/** What the server says line by line while it works. */
export async function* lines<T>(path: string, body: unknown, signal?: AbortSignal, method: 'POST' | 'PUT' = 'POST'): AsyncGenerator<T, void, undefined> {
  const response = await request(fetch, path, {
    method,
    headers: { Accept: 'application/x-ndjson', 'Content-Type': 'application/json', 'X-CSRF-Token': session.current?.csrf_token ?? '' },
    body: JSON.stringify(body),
    signal
  });
  const reader = response.body!.pipeThrough(new TextDecoderStream()).getReader();
  let rest = '';
  for (let ended = false; !ended;) {
    const { value = '\n', done } = await next(reader);
    const lines = (rest + value).split('\n');
    rest = lines.pop() ?? '';
    for (const line of lines.filter(Boolean)) {
      const said = JSON.parse(line) as T | { error: { code: string; message: string; [more: string]: unknown } };
      if (said && typeof said === 'object' && 'error' in said) throw new Stopped(said.error.message, response.status, said.error.code, said.error);
      yield said as T;
    }
    ended = done;
  }
}

/**
 * For work that may take minutes. The server says how far it is, and the last line is its answer.
 * It is also for what takes seconds: Firefox gives up a silent request when the network changes.
 */
export async function follow<T>(path: string, body?: unknown, onprogress: (done: number, all: number) => void = () => {}, method?: 'PUT'): Promise<T> {
  let answer: T | undefined;
  for await (const said of lines<T | { done: number; of: number }>(path, body, undefined, method)) {
    if (said && typeof said === 'object' && 'of' in said) onprogress(said.done, said.of);
    else answer = said as T;
  }
  if (answer === undefined) throw new BrokenOff();
  return answer;
}
