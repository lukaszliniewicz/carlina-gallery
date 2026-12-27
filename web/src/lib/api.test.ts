import { describe, expect, it, vi } from 'vitest';

import { getReadiness, type Fetcher } from './api';

describe('getReadiness', () => {
  it('returns the typed readiness report', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(
        JSON.stringify({
          status: 'ready',
          checked_at: '2026-08-03T12:00:00Z',
          checks: [{ name: 'derivative_store', status: 'ok' }]
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    await expect(getReadiness(fetcher)).resolves.toMatchObject({ status: 'ready' });
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/health/ready',
      expect.objectContaining({ headers: { Accept: 'application/json' } })
    );
  });

  it('preserves a structured not-ready report from a 503 response', async () => {
    const fetcher: Fetcher = async () =>
      new Response(
        JSON.stringify({
          status: 'not_ready',
          checks: [{ name: 'derivative_store', status: 'error', message: 'unavailable' }]
        }),
        { status: 503, headers: { 'Content-Type': 'application/json' } }
      );

    await expect(getReadiness(fetcher)).resolves.toMatchObject({ status: 'not_ready' });
  });

  it('rejects an invalid response body', async () => {
    const fetcher: Fetcher = async () =>
      new Response(JSON.stringify({ error: 'broken' }), {
        status: 500,
        headers: { 'Content-Type': 'application/json' }
      });

    await expect(getReadiness(fetcher)).rejects.toThrow('Unexpected readiness response');
  });
});
