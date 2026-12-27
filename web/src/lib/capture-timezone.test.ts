import { describe, expect, it, vi } from 'vitest';

import { APIError, type Fetcher } from './auth';
import {
  cancelCaptureTimezone,
  captureTimezoneErrorMessage,
  getCaptureTimezoneOptions,
  getCaptureTimezoneStatus,
  retryCaptureTimezone,
  updateCaptureTimezone
} from './capture-timezone';

const libraryID = 'library/id';

function statusResponse() {
  return {
    generation: 3,
    active: {
      generation: 2,
      timezone: 'Europe/Warsaw',
      tzdata_version: '2026a'
    },
    pending: {
      generation: 3,
      timezone: 'UTC',
      tzdata_version: '2026a',
      rebuild_required: true
    },
    progress: {
      status: 'running',
      eligible: 10,
      completed: 6,
      resolved: 4,
      ambiguous: 1,
      nonexistent: 1
    }
  };
}

describe('capture timezone API client', () => {
  it('uses the exact encoded paths, CSRF write contract, and bodyless controls', async () => {
    const fetcher: Fetcher = vi.fn(async (input) => {
      const path = String(input);
      if (path.endsWith('/options')) {
        return new Response(
          JSON.stringify({ tzdata_version: '2026a', timezones: ['Europe/Warsaw', 'UTC'] }),
          { headers: { 'Content-Type': 'application/json' } }
        );
      }
      return new Response(JSON.stringify(statusResponse()), {
        headers: { 'Content-Type': 'application/json' }
      });
    });

    await expect(getCaptureTimezoneStatus(libraryID, fetcher)).resolves.toMatchObject({
      generation: 3,
      pending: { rebuild_required: true },
      progress: { completed: 6 }
    });
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/libraries/library%2Fid/capture-timezone');
    expect(init?.method).toBeUndefined();

    await expect(getCaptureTimezoneOptions(libraryID, fetcher)).resolves.toEqual({
      tzdata_version: '2026a',
      timezones: ['Europe/Warsaw', 'UTC']
    });
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toBe('/api/v1/libraries/library%2Fid/capture-timezone/options');
    expect(init?.method).toBeUndefined();

    await updateCaptureTimezone(libraryID, 'Europe/Warsaw', 3, 'csrf-value', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[2];
    expect(String(url)).toBe('/api/v1/libraries/library%2Fid/capture-timezone');
    expect(init?.method).toBe('PUT');
    expect(init?.body).toBe(JSON.stringify({ timezone: 'Europe/Warsaw', expected_generation: 3 }));
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-value');

    await cancelCaptureTimezone(libraryID, 'csrf-value', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[3];
    expect(String(url)).toBe('/api/v1/libraries/library%2Fid/capture-timezone/cancel');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBeUndefined();
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-value');

    await retryCaptureTimezone(libraryID, 'csrf-value', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[4];
    expect(String(url)).toBe('/api/v1/libraries/library%2Fid/capture-timezone/retry');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBeUndefined();
  });

  it('rejects malformed and expanded browser response shapes before they enter state', async () => {
    const invalidOptions: Fetcher = async () =>
      new Response(
        JSON.stringify({
          tzdata_version: '2026a',
          timezones: ['UTC', 'Europe/Warsaw'],
          host_path: '/private/zoneinfo'
        }),
        { headers: { 'Content-Type': 'application/json' } }
      );
    await expect(getCaptureTimezoneOptions(libraryID, invalidOptions)).rejects.toThrow(
      'Unexpected capture timezone options response.'
    );

    const invalidStatus: Fetcher = async () =>
      new Response(
        JSON.stringify({
          generation: 4,
          pending: { generation: 4, timezone: 'UTC', tzdata_version: '2026a' },
          progress: {
            status: 'running',
            eligible: 2,
            completed: 2,
            resolved: 1,
            ambiguous: 0,
            nonexistent: 0
          }
        }),
        { headers: { 'Content-Type': 'application/json' } }
      );
    await expect(getCaptureTimezoneStatus(libraryID, invalidStatus)).rejects.toThrow(
      'Unexpected capture timezone progress totals.'
    );
  });

  it('keeps server and proxy error bodies out of owner-facing messages', () => {
    const conflict = new APIError('host path /private/zoneinfo', 409, 'capture_timezone_conflict');
    expect(captureTimezoneErrorMessage(conflict, 'save')).toBe(
      'This policy changed elsewhere. The current server state is being reloaded.'
    );
    expect(captureTimezoneErrorMessage(new Error('host path /private/zoneinfo'))).not.toContain('/private');
  });

  it('requires a safe generation and canonical server-zone-shaped value before a write', async () => {
    const fetcher = vi.fn() as unknown as Fetcher;
    await expect(updateCaptureTimezone(libraryID, 'UTC', -1, 'csrf', fetcher)).rejects.toThrow(
      'timezone policy version is invalid'
    );
    await expect(updateCaptureTimezone(libraryID, '../UTC', 1, 'csrf', fetcher)).rejects.toThrow(
      'Choose a timezone supplied'
    );
  });
});
