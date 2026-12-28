import { afterEach, expect, it, vi } from 'vitest';
import { ask } from './request';

/** A connection that leads nowhere any more. */
const stalled = () => vi.stubGlobal('fetch', (_: string, { signal }: RequestInit) =>
  new Promise((_, reject) => signal?.addEventListener('abort', () => reject(signal.reason as Error))));

afterEach(() => vi.restoreAllMocks());

it('gives up a question that nobody answers', async () => {
  const late = new AbortController();
  vi.spyOn(AbortSignal, 'timeout').mockReturnValue(late.signal);
  stalled();
  const page = new AbortController();
  const asked = ask('/api/v1/photos', { signal: page.signal });
  late.abort(new Error('too late'));
  await expect(asked).rejects.toThrow('too late');
  expect(page.signal.aborted).toBe(false);
});

it('ends a question that the page does not need any more', async () => {
  stalled();
  const page = new AbortController();
  const asked = ask('/api/v1/photos', { signal: page.signal });
  page.abort(new Error('left'));
  await expect(asked).rejects.toThrow('left');
});

it('waits for a change as long as it takes', () => {
  const timeout = vi.spyOn(AbortSignal, 'timeout');
  stalled();
  void ask('/api/v1/albums', { method: 'POST', body: {} });
  expect(timeout).not.toHaveBeenCalled();
});
