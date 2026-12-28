import { vi } from 'vitest';

export type RecordedRequest = {
  method: string;
  path: string;
  query: URLSearchParams;
  headers: Headers;
  body: unknown;
};

type Reply = unknown | ((request: RecordedRequest) => unknown);

let unexpected: string[] = [];

/** A JSON reply with a status other than 200. */
export function status(code: number, body: unknown = {}) {
  return new Response(code === 204 ? null : JSON.stringify(body), {
    status: code,
    headers: { 'Content-Type': 'application/json' }
  });
}

/**
 * Replaces `fetch`. Routes are keyed by method and path, such as `GET /api/v1/sources`.
 * A route is a JSON value or a function of the request, which may return a promise.
 */
export function fakeServer(initial: Record<string, Reply> = {}) {
  const routes = new Map(Object.entries(initial));
  const requests: RecordedRequest[] = [];
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init: RequestInit = {}) => {
    const url = new URL(String(input), 'http://gallery.test');
    const request: RecordedRequest = {
      method: init.method ?? 'GET',
      path: url.pathname,
      query: url.searchParams,
      headers: new Headers(init.headers),
      body: typeof init.body === 'string' ? JSON.parse(init.body) : undefined
    };
    requests.push(request);
    const key = `${request.method} ${request.path}`;
    if (!routes.has(key)) {
      unexpected.push(key);
      throw new Error(`Unexpected request: ${key}`);
    }
    const route = routes.get(key);
    const reply = await (typeof route === 'function' ? route(request) : route);
    return reply instanceof Response ? reply.clone() : status(200, reply);
  });
  return {
    requests,
    on(key: string, reply: Reply) {
      routes.set(key, reply);
    },
    /** What a route answers at present. */
    answer: (key: string) => routes.get(key),
    /** The requests made so far to one route. */
    calls(key: string) {
      return requests.filter((request) => `${request.method} ${request.path}` === key);
    }
  };
}

// The app catches failed requests, so an unexpected one is also reported after the test.
export function assertNoUnexpectedRequests() {
  const seen = unexpected;
  unexpected = [];
  if (seen.length) throw new Error(`Unexpected requests: ${[...new Set(seen)].join(', ')}`);
}
