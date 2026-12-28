import { describe, expect, it, vi } from 'vitest';

import { getTimeZone, setTimeZone } from './time-zone';

describe('time zone of a library', () => {
  it('is read and changed at one address', async () => {
    const zone = { time_zone: 'UTC', choices: ['Europe/Warsaw', 'UTC'] };
    const fetcher = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify(zone), { status: 200, headers: { 'Content-Type': 'application/json' } }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));

    expect(await getTimeZone('library/1', fetcher)).toEqual(zone);
    await setTimeZone('library/1', 'Europe/Warsaw', 'token', fetcher);

    expect(fetcher.mock.calls.map(([address]) => address)).toEqual([
      '/api/v1/libraries/library%2F1/time-zone', '/api/v1/libraries/library%2F1/time-zone'
    ]);
    const change = fetcher.mock.calls[1]![1] as RequestInit;
    expect(change.method).toBe('PUT');
    expect(change.body).toBe('{"time_zone":"Europe/Warsaw"}');
    expect(new Headers(change.headers).get('X-CSRF-Token')).toBe('token');
  });
});
