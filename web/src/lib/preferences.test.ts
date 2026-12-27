import { describe, expect, it } from 'vitest';

import {
  getPreferences,
  isPreferenceCommand,
  isPreferenceStatus,
  updatePreferences,
  type PreferenceStatus
} from './preferences';

const assetID = '00000000-0000-4000-8000-000000000001';
const revisionID = '00000000-0000-4000-8000-000000000002';
const libraryID = '00000000-0000-4000-8000-000000000003';
const preferenceRevisionID = '00000000-0000-4000-8000-000000000004';

function status(overrides: Partial<PreferenceStatus> = {}): PreferenceStatus {
  return {
    asset_id: assetID,
    current_revision_id: revisionID,
    library_id: libraryID,
    generation: 0,
    preference_revision_id: null,
    favorite: false,
    rating: null,
    history: [],
    ...overrides
  };
}

describe('private preference client contract', () => {
  it('strictly accepts the absent-generation projection and rejects sensitive history additions', () => {
    expect(isPreferenceStatus(status(), assetID)).toBe(true);
    expect(isPreferenceStatus({ ...status(), preference_revision_id: preferenceRevisionID }, assetID)).toBe(false);
    expect(isPreferenceStatus({ ...status(), private_path: '/not-safe' }, assetID)).toBe(false);
    expect(isPreferenceStatus({
      ...status(),
      generation: 1,
      preference_revision_id: preferenceRevisionID,
      history: [{
        preference_revision_id: preferenceRevisionID,
        generation: 1,
        operation: 'set',
        favorite: true,
        rating: null,
        created_at: '2026-08-20T10:00:00Z',
        created_by: 'Photographer'
      }]
    }, assetID)).toBe(true);
    expect(isPreferenceStatus({
      ...status(),
      generation: 1,
      preference_revision_id: preferenceRevisionID,
      history: [{
        preference_revision_id: preferenceRevisionID,
        generation: 1,
        operation: 'set',
        favorite: true,
        rating: null,
        created_at: '2026-08-20T10:00:00Z',
        created_by: 'Photographer',
        observed_revision_id: revisionID
      }]
    }, assetID)).toBe(false);
  });

  it('sends exact snapshot, CSRF, idempotency, and no private URL fields', async () => {
    let request: { input: RequestInfo | URL; init?: RequestInit } | undefined;
    const fetcher = async (input: RequestInfo | URL, init?: RequestInit) => {
      request = { input, init };
      return new Response(JSON.stringify(status({ generation: 1, preference_revision_id: preferenceRevisionID, favorite: true, rating: 4 })), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      });
    };
    const result = await updatePreferences(assetID, {
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'set',
      favorite: true,
      rating: 4
    }, 'csrf-token', { fetcher, idempotencyKey: 'preference-test-key-0001' });
    expect(result.favorite).toBe(true);
    expect(request?.input).toBe(`/api/v1/gallery/assets/${assetID}/preferences/commands`);
    expect(request?.init?.headers).toMatchObject({
      'X-CSRF-Token': 'csrf-token',
      'Idempotency-Key': 'preference-test-key-0001'
    });
    expect(JSON.parse(String(request?.init?.body))).toEqual({
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'set',
      favorite: true,
      rating: 4
    });
    expect(String(request?.input)).not.toMatch(/(?:user|scope|history|private)/i);
  });

  it('uses the explicit clear and restore command shapes', () => {
    expect(isPreferenceCommand({ expected_revision_id: revisionID, expected_generation: 4, operation: 'clear' })).toBe(true);
    expect(isPreferenceCommand({
      expected_revision_id: revisionID,
      expected_generation: 4,
      operation: 'set',
      favorite: false,
      rating: null
    })).toBe(false);
    expect(isPreferenceCommand({
      expected_revision_id: revisionID,
      expected_generation: 4,
      operation: 'restore',
      restore_preference_revision_id: preferenceRevisionID
    })).toBe(true);
    expect(isPreferenceCommand({
      expected_revision_id: revisionID,
      expected_generation: 4,
      operation: 'restore',
      preference_revision_id: preferenceRevisionID
    })).toBe(false);
  });

  it('reads the no-store status endpoint without putting private data in the URL', async () => {
    let request: { input: RequestInfo | URL; init?: RequestInit } | undefined;
    const result = await getPreferences(assetID, async (input, init) => {
      request = { input, init };
      return new Response(JSON.stringify(status()), { status: 200 });
    });
    expect(result.asset_id).toBe(assetID);
    expect(request?.input).toBe(`/api/v1/gallery/assets/${assetID}/preferences`);
    expect(request?.init).toMatchObject({ credentials: 'same-origin', cache: 'no-store' });
    expect(String(request?.input)).not.toContain('?');
  });
});
