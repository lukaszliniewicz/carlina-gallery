import { describe, expect, it } from 'vitest';

import {
  getLibraryPreferences,
  isLibraryPreferenceCommand,
  isLibraryPreferenceStatus,
  updateLibraryPreferences,
  type LibraryPreferenceStatus
} from './library-preferences';

const assetID = '00000000-0000-4000-8000-000000000001';
const revisionID = '00000000-0000-4000-8000-000000000002';
const libraryID = '00000000-0000-4000-8000-000000000003';
const preferenceRevisionID = '00000000-0000-4000-8000-000000000004';

function status(overrides: Partial<LibraryPreferenceStatus> = {}): LibraryPreferenceStatus {
  return {
    asset_id: assetID,
    current_revision_id: revisionID,
    library_id: libraryID,
    generation: 0,
    preference_revision_id: null,
    favorite: false,
    rating: null,
    history: [],
    editable: false,
    ...overrides
  };
}

describe('library preference client contract', () => {
  it('accepts the absent-generation projection with editable status and rejects private additions', () => {
    expect(isLibraryPreferenceStatus(status(), assetID)).toBe(true);
    expect(isLibraryPreferenceStatus({ ...status(), private_path: '/not-safe' }, assetID)).toBe(false);
    for (const stars of [-1, 1, 5]) expect(isLibraryPreferenceStatus({ ...status(), file_rating: stars }, assetID)).toBe(true);
    for (const stars of [0, 6, null]) expect(isLibraryPreferenceStatus({ ...status(), file_rating: stars }, assetID)).toBe(false);
    expect(isLibraryPreferenceStatus({ ...status(), preference_revision_id: preferenceRevisionID }, assetID)).toBe(false);
    expect(isLibraryPreferenceStatus({ ...status(), editable: 'yes' }, assetID)).toBe(false);
    expect(isLibraryPreferenceStatus({
      ...status(),
      editable: true,
      generation: 1,
      preference_revision_id: preferenceRevisionID,
      favorite: true,
      history: [{
        preference_revision_id: preferenceRevisionID,
        generation: 1,
        operation: 'set',
        favorite: true,
        rating: null,
        created_at: '2026-08-20T10:00:00Z',
        created_by: 'Library editor'
      }]
    }, assetID)).toBe(true);
    expect(isLibraryPreferenceStatus({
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
        created_by: 'Library editor',
        observed_revision_id: revisionID
      }]
    }, assetID)).toBe(false);
  });

  it('uses the separate library route, exact command shape, CSRF, idempotency, and no-store', async () => {
    let request: { input: RequestInfo | URL; init?: RequestInit } | undefined;
    const fetcher = async (input: RequestInfo | URL, init?: RequestInit) => {
      request = { input, init };
      return new Response(JSON.stringify(status({ generation: 1, preference_revision_id: preferenceRevisionID, favorite: true, editable: true })), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      });
    };
    const result = await updateLibraryPreferences(assetID, {
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'set',
      favorite: true,
      rating: null
    }, 'csrf-token', { fetcher, idempotencyKey: 'library-preference-test-0001' });
    expect(result.favorite).toBe(true);
    expect(request?.input).toBe(`/api/v1/gallery/assets/${assetID}/library-preferences/commands`);
    expect(request?.init).toMatchObject({ credentials: 'same-origin', cache: 'no-store' });
    expect(request?.init?.headers).toMatchObject({
      'X-CSRF-Token': 'csrf-token',
      'Idempotency-Key': 'library-preference-test-0001'
    });
    expect(JSON.parse(String(request?.init?.body))).toEqual({
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'set',
      favorite: true,
      rating: null
    });
    expect(String(request?.input)).not.toMatch(/(?:user|scope|source|path|metadata|location)/i);
  });

  it('keeps clear and restore explicit and rejects private-looking restore aliases', () => {
    expect(isLibraryPreferenceCommand({ expected_revision_id: revisionID, expected_generation: 4, operation: 'clear' })).toBe(true);
    expect(isLibraryPreferenceCommand({
      expected_revision_id: revisionID,
      expected_generation: 4,
      operation: 'set',
      favorite: false,
      rating: null
    })).toBe(false);
    expect(isLibraryPreferenceCommand({
      expected_revision_id: revisionID,
      expected_generation: 4,
      operation: 'restore',
      restore_preference_revision_id: preferenceRevisionID
    })).toBe(true);
    expect(isLibraryPreferenceCommand({
      expected_revision_id: revisionID,
      expected_generation: 4,
      operation: 'restore',
      restore_library_preference_revision_id: preferenceRevisionID
    })).toBe(false);
  });

  it('reads the no-store status endpoint without putting library or actor data in the URL', async () => {
    let request: { input: RequestInfo | URL; init?: RequestInit } | undefined;
    const result = await getLibraryPreferences(assetID, async (input, init) => {
      request = { input, init };
      return new Response(JSON.stringify(status()), { status: 200 });
    });
    expect(result.asset_id).toBe(assetID);
    expect(request?.input).toBe(`/api/v1/gallery/assets/${assetID}/library-preferences`);
    expect(request?.init).toMatchObject({ credentials: 'same-origin', cache: 'no-store' });
    expect(String(request?.input)).not.toContain('?');
  });
});
