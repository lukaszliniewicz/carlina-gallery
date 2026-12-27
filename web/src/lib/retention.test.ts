import { describe, expect, it, vi } from 'vitest';

import {
  getRetentionHold,
  getRetentionPolicy,
  isRetentionHoldStatus,
  isRetentionPolicyStatus,
  RetentionError,
  retentionStateLabel,
  setRetentionHold,
  setRetentionPolicy,
} from './retention';
import type { Fetcher } from './auth';

const assetID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const revisionID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const libraryID = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc';

function response(value: unknown, status = 200) {
  return new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } });
}

describe('retention API client', () => {
  it('strictly accepts the safe policy projection and rejects private fields or absent fixed fact', () => {
    const policy = { enabled: true, generation: 2, managed_eligibility_after_days: 30 };
    expect(isRetentionPolicyStatus(policy)).toBe(true);
    expect(isRetentionPolicyStatus({ ...policy, library_id: libraryID })).toBe(false);
    expect(isRetentionPolicyStatus({ enabled: true, generation: 2 })).toBe(false);
    expect(isRetentionPolicyStatus({ ...policy, managed_eligibility_after_days: 7 })).toBe(false);
  });

  it('loads policy with no-store and keeps the library identity in the path only', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(String(input)).toBe(`/api/v1/libraries/${libraryID}/retention-policy`);
      expect(init?.cache).toBe('no-store');
      expect(init?.credentials).toBe('same-origin');
      return response({ enabled: false, generation: 3, managed_eligibility_after_days: 30 });
    });
    await expect(getRetentionPolicy(libraryID, fetcher)).resolves.toEqual({
      enabled: false,
      generation: 3,
      managed_eligibility_after_days: 30
    });
  });

  it('sends CSRF and idempotency for policy changes with an exact body', async () => {
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(init?.method).toBe('POST');
      expect(init?.cache).toBe('no-store');
      expect(init?.headers).toMatchObject({
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': 'csrf',
        'Idempotency-Key': 'policy-key'
      });
      expect(init?.body).toBe(JSON.stringify({ expected_generation: 3, enabled: true }));
      return response({ enabled: true, generation: 4, managed_eligibility_after_days: 30 });
    });
    await expect(setRetentionPolicy(libraryID, 3, true, 'csrf', { fetcher, idempotencyKey: 'policy-key' })).resolves.toMatchObject({ enabled: true, generation: 4 });
  });

  it('strictly validates hold state and uses the administrative release category without exposing text input', async () => {
    const status = { retention_state: 'external_retention', held: true, generation: 5 };
    expect(isRetentionHoldStatus(status)).toBe(true);
    expect(isRetentionHoldStatus({ ...status, provider: 'nextcloud' })).toBe(false);
    expect(isRetentionHoldStatus({ ...status, retention_state: 'unknown' })).toBe(false);

    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(init?.method).toBe('POST');
      expect(init?.headers).toMatchObject({ 'X-CSRF-Token': 'csrf', 'Idempotency-Key': 'hold-key' });
      expect(init?.body).toBe(JSON.stringify({
        expected_revision_id: revisionID,
        expected_generation: 5,
        operation: 'release',
        closed_reason_category: 'administrative'
      }));
      return response({ retention_state: 'restorable', held: false, generation: 6 });
    });
    await expect(setRetentionHold(assetID, revisionID, 5, 'release', 'csrf', { fetcher, idempotencyKey: 'hold-key' })).resolves.toMatchObject({ retention_state: 'restorable', held: false });
  });

  it('keeps safe retention states human-readable without exposing provider or timing details', () => {
    expect(retentionStateLabel('restorable')).toBe('Restorable');
    expect(retentionStateLabel('held')).toBe('Held');
    expect(retentionStateLabel('retention_eligible')).toBe('Eligible for a separately confirmed purge request');
    expect(retentionStateLabel('external_retention')).toBe('External retention');
    expect(retentionStateLabel('external_retention')).not.toContain('nextcloud');
    expect(retentionStateLabel('external_retention')).not.toContain('day');
  });

  it('loads hold status and maps server failures to a closed generic error', async () => {
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(init?.cache).toBe('no-store');
      return response({ error: { code: 'private_path', message: '/private/source' } }, 500);
    });
    await expect(getRetentionHold(assetID, fetcher)).rejects.toMatchObject({ code: 'request_failed', status: 500 });
    await expect(getRetentionHold(assetID, fetcher)).rejects.not.toThrow('/private/source');
  });

  it('rejects non-canonical IDs and invalid generations before making a request', async () => {
    const fetcher: Fetcher = vi.fn();
    await expect(getRetentionPolicy(libraryID.toUpperCase(), fetcher)).rejects.toBeInstanceOf(RetentionError);
    await expect(setRetentionPolicy(libraryID, -1, true, 'csrf', { fetcher })).rejects.toBeInstanceOf(RetentionError);
    expect(fetcher).not.toHaveBeenCalled();
  });
});
