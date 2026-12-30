import { APIError } from './auth';

/**
 * Loads something for a page, and tries again by itself while the server or the connection has a problem. `failed` hears
 * whether there is no such thing, or whether it only could not be loaded. The returned function stops everything.
 */
export function keepTrying<T>(
  load: (signal: AbortSignal) => Promise<T>, loaded: (found: T) => void, failed: (why: 'gone' | 'problem') => void
): () => void {
  const under = new AbortController();
  let again: ReturnType<typeof setTimeout> | undefined;
  const attempt = () => load(under.signal).then((found) => {
    if (!under.signal.aborted) loaded(found);
  }, (error: unknown) => {
    if (under.signal.aborted) return;
    const gone = error instanceof APIError && [400, 404].includes(error.status);
    failed(gone ? 'gone' : 'problem');
    if (!gone) again = setTimeout(() => void attempt(), 5000);
  });
  void attempt();
  return () => {
    under.abort();
    clearTimeout(again);
  };
}
