import { describe, expect, it, vi } from 'vitest';

import type { Fetcher } from './auth';
import {
  createManagedPurgeConfirmation,
  executeManagedPurge,
  getManagedPurgeStatus,
  isManagedPurgeConfirmation,
  MANAGED_PURGE_POLL_INTERVAL_MS,
  isManagedPurgeStatus,
  ManagedPurgeError,
  managedPurgeErrorMessage,
  scheduleManagedPurgePoll
} from './managed-purge';

const assetID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const revisionID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const libraryID = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc';

const confirmationInput = {
  expected_revision_id: revisionID,
  expected_lifecycle_generation: 4,
  expected_policy_generation: 2,
  expected_hold_generation: 3
};

function response(value: unknown, status = 200) {
  return new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } });
}

function pendingStatus() {
  return {
    asset_id: assetID,
    current_revision_id: revisionID,
    library_id: libraryID,
    lifecycle_generation: 4,
    state: 'pending'
  };
}

describe('managed purge API client', () => {
  it('schedules status polling once after the bounded interval', () => {
    vi.useFakeTimers();
    try {
      const callback = vi.fn();
      scheduleManagedPurgePoll(callback);
      vi.advanceTimersByTime(MANAGED_PURGE_POLL_INTERVAL_MS - 1);
      expect(callback).not.toHaveBeenCalled();
      vi.advanceTimersByTime(1);
      expect(callback).toHaveBeenCalledTimes(1);
      vi.advanceTimersByTime(MANAGED_PURGE_POLL_INTERVAL_MS * 2);
      expect(callback).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('strictly validates confirmation and safe status projections', () => {
    expect(isManagedPurgeConfirmation({ confirmation_token: 'opaque-token', expires_at: '2026-08-22T10:00:00Z' })).toBe(true);
    expect(isManagedPurgeConfirmation({ confirmation_token: 'opaque-token', expires_at: '2026-08-22T10:00:00Z', asset_id: assetID })).toBe(false);
    expect(isManagedPurgeStatus(pendingStatus(), assetID)).toBe(true);
    expect(isManagedPurgeStatus({ ...pendingStatus(), object_key: '/private' }, assetID)).toBe(false);
    expect(isManagedPurgeStatus({ ...pendingStatus(), failure_code: 'provider_secret' }, assetID)).toBe(false);
    expect(isManagedPurgeStatus({ ...pendingStatus(), state: 'unknown' }, assetID)).toBe(false);
    expect(isManagedPurgeStatus({ ...pendingStatus(), asset_id: libraryID }, assetID)).toBe(false);
    for (const state of ['pending', 'completed', 'reconcile_required', 'rolled_back'] as const) {
      expect(isManagedPurgeStatus({ ...pendingStatus(), state }, assetID)).toBe(true);
    }
  });

  it('sends an exact confirmation request with no-store, CSRF, and idempotency', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(String(input)).toBe(`/api/v1/gallery/assets/${assetID}/managed-purge/confirmations`);
      expect(init?.method).toBe('POST');
      expect(init?.cache).toBe('no-store');
      expect(init?.credentials).toBe('same-origin');
      expect(init?.headers).toMatchObject({
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': 'csrf',
        'Idempotency-Key': 'confirm-key'
      });
      expect(init?.body).toBe(JSON.stringify(confirmationInput));
      return response({ confirmation_token: 'opaque-token', expires_at: '2026-08-22T10:00:00Z' });
    });
    await expect(createManagedPurgeConfirmation(assetID, confirmationInput, 'csrf', { fetcher, idempotencyKey: 'confirm-key' })).resolves.toEqual({
      confirmation_token: 'opaque-token',
      expires_at: '2026-08-22T10:00:00Z'
    });
  });

  it('commands only with PURGE acknowledgement and a fresh idempotency key', async () => {
    const keys: string[] = [];
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(String(input)).toBe(`/api/v1/gallery/assets/${assetID}/managed-purge/commands`);
      expect(init?.method).toBe('POST');
      expect(init?.cache).toBe('no-store');
      expect(init?.headers).toMatchObject({ 'X-CSRF-Token': 'csrf' });
      keys.push(String((init?.headers as Record<string, string>)['Idempotency-Key']));
      expect(init?.body).toBe(JSON.stringify({ confirmation_token: 'opaque-token', acknowledgement: 'PURGE' }));
      return response(pendingStatus());
    });
    await expect(executeManagedPurge(assetID, 'opaque-token', 'csrf', { fetcher })).resolves.toMatchObject({ state: 'pending' });
    await expect(executeManagedPurge(assetID, 'opaque-token', 'csrf', { fetcher })).resolves.toMatchObject({ state: 'pending' });
    expect(keys[0]).toBeTruthy();
    expect(keys[0]).not.toBe(keys[1]);
  });

  it('supports an exact command retry after an ambiguous first response', async () => {
    const keys: string[] = [];
    let attempts = 0;
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      attempts += 1;
      keys.push(String((init?.headers as Record<string, string>)['Idempotency-Key']));
      if (attempts === 1) throw new TypeError('network response lost');
      return response(pendingStatus());
    });
    await expect(executeManagedPurge(assetID, 'opaque-token', 'csrf', {
      fetcher,
      idempotencyKey: 'same-command-key'
    })).rejects.toThrow();
    await expect(executeManagedPurge(assetID, 'opaque-token', 'csrf', {
      fetcher,
      idempotencyKey: 'same-command-key'
    })).resolves.toMatchObject({ state: 'pending' });
    expect(keys).toEqual(['same-command-key', 'same-command-key']);
  });

  it('loads no-store status and rejects token/status leakage or malformed errors', async () => {
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(init?.cache).toBe('no-store');
      return response({ error: { code: 'private_path', message: '/private/key' } }, 500);
    });
    await expect(getManagedPurgeStatus(assetID, fetcher)).rejects.toMatchObject({ code: 'request_failed', status: 500 });
    await expect(getManagedPurgeStatus(assetID, fetcher)).rejects.not.toThrow('/private/key');
    expect(managedPurgeErrorMessage(new ManagedPurgeError(500, 'request_failed'))).not.toContain('token');
  });

  it('rejects non-canonical IDs and unsafe confirmation tokens before network access', async () => {
    const fetcher: Fetcher = vi.fn();
    await expect(getManagedPurgeStatus(assetID.toUpperCase(), fetcher)).rejects.toBeInstanceOf(ManagedPurgeError);
    await expect(executeManagedPurge(assetID, 'token\nleak', 'csrf', { fetcher })).rejects.toBeInstanceOf(ManagedPurgeError);
    expect(fetcher).not.toHaveBeenCalled();
  });
});
