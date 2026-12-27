import { describe, expect, it } from 'vitest';
import {
  getLocationAuthority,
  isLocationAuthorityCommand,
  isLocationAuthorityHistoryEntry,
  isLocationAuthorityStatus,
  isLocationPoint,
  LocationAuthorityError,
  updateLocationAuthority
} from './location-authority';

const assetID = 'aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa';
const revisionID = 'bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb';
const libraryID = 'cccccccc-cccc-cccc-cccc-cccccccccccc';
const authorityID = 'dddddddd-dddd-dddd-dddd-dddddddddddd';

function status(overrides: Record<string, unknown> = {}) {
  return {
    asset_id: assetID,
    revision_id: revisionID,
    library_id: libraryID,
    generation: 0,
    current_authority_revision_id: null,
    coordinate_mode: 'source',
    release_policy: 'exact',
    source: { latitude: 50.1, longitude: 19.5 },
    manual: null,
    effective: { latitude: 50.1, longitude: 19.5 },
    history: [],
    ...overrides
  };
}

function response(body: unknown, init: ResponseInit = {}) {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'content-type': 'application/json' },
    ...init
  });
}

describe('location authority wire contract', () => {
  it('accepts the source default and exact-key private points', () => {
    expect(isLocationAuthorityStatus(status())).toBe(true);
    expect(isLocationPoint({ latitude: -90, longitude: 180 })).toBe(true);
    expect(isLocationPoint({ latitude: 90.1, longitude: 0 })).toBe(false);
  });

  it('accepts a manual authority and its bounded history', () => {
    const entry = {
      authority_revision_id: authorityID,
      generation: 1,
      operation: 'set',
      coordinate_mode: 'manual',
      release_policy: 'coarse',
      observed_revision_id: revisionID,
      manual: { latitude: 50.1, longitude: 19.5 },
      created_by: 'Carlina Administrator',
      created_at: '2026-08-26T12:00:00Z'
    };
    expect(isLocationAuthorityHistoryEntry(entry)).toBe(true);
    expect(isLocationAuthorityStatus(status({
      generation: 1,
      current_authority_revision_id: authorityID,
      coordinate_mode: 'manual',
      release_policy: 'coarse',
      source: null,
      manual: { latitude: 50.1, longitude: 19.5 },
      effective: { latitude: 50.1, longitude: 19.5 },
      history: [entry]
    }))).toBe(true);
  });

  it('rejects unknown or duplicate status fields', () => {
    expect(isLocationAuthorityStatus({ ...status(), extra: true })).toBe(false);
    const { current_authority_revision_id: _missing, ...missingHead } = status();
    expect(isLocationAuthorityStatus(missingHead)).toBe(false);
    expect(isLocationAuthorityStatus(status({
      coordinate_mode: 'manual',
      manual: null
    }))).toBe(false);
    expect(isLocationAuthorityStatus(status({
      generation: 1,
      current_authority_revision_id: null
    }))).toBe(false);
  });

  it('accepts complete set/source/restore command unions only', () => {
    expect(isLocationAuthorityCommand({
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'set',
      latitude: 50.1,
      longitude: 19.5,
      release_policy: 'exact'
    })).toBe(true);
    expect(isLocationAuthorityCommand({
      expected_revision_id: revisionID,
      expected_generation: 1,
      operation: 'source',
      release_policy: 'hidden'
    })).toBe(true);
    expect(isLocationAuthorityCommand({
      expected_revision_id: revisionID,
      expected_generation: 2,
      operation: 'restore',
      restore_authority_revision_id: authorityID
    })).toBe(true);
    expect(isLocationAuthorityCommand({
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'set',
      latitude: Number.NaN,
      longitude: 19.5,
      release_policy: 'exact'
    })).toBe(false);
    expect(isLocationAuthorityCommand({
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'source',
      release_policy: 'exact',
      latitude: 50.1
    })).toBe(false);
  });

  it('uses private no-store GET and exact asset path', async () => {
    let request: Request | undefined;
    const result = await getLocationAuthority(assetID, async (input, init) => {
      request = new Request(new URL(String(input), 'http://localhost'), init);
      return response(status());
    });
    expect(result.asset_id).toBe(assetID);
    expect(new URL(request!.url).pathname).toBe(`/api/v1/gallery/assets/${assetID}/location`);
    expect(request?.method).toBe('GET');
    expect(request?.cache).toBe('no-store');
    expect(request?.credentials).toBe('same-origin');
  });

  it('sends JSON, CSRF and a bounded idempotency key on PUT', async () => {
    let request: Request | undefined;
    const command = {
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'set' as const,
      latitude: 50.1,
      longitude: 19.5,
      release_policy: 'hidden' as const
    };
    await updateLocationAuthority(assetID, command, 'csrf-value', {
      idempotencyKey: 'location-command-0001',
      fetcher: async (input, init) => {
        request = new Request(new URL(String(input), 'http://localhost'), init);
        return response(status({
          generation: 1,
          current_authority_revision_id: authorityID,
          coordinate_mode: 'manual',
          release_policy: 'hidden',
          manual: { latitude: 50.1, longitude: 19.5 },
          effective: { latitude: 50.1, longitude: 19.5 },
          history: [{
            authority_revision_id: authorityID,
            generation: 1,
            operation: 'set',
            coordinate_mode: 'manual',
            release_policy: 'hidden',
            observed_revision_id: revisionID,
            manual: { latitude: 50.1, longitude: 19.5 },
            created_by: 'Carlina Administrator',
            created_at: '2026-08-26T12:00:00Z'
          }],
          replayed: true
        }));
      }
    });
    expect(request?.method).toBe('PUT');
    expect(request?.headers.get('content-type')).toBe('application/json');
    expect(request?.headers.get('x-csrf-token')).toBe('csrf-value');
    expect(request?.headers.get('idempotency-key')).toBe('location-command-0001');
    expect(await request?.json()).toEqual(command);
  });

  it('never returns server error details as a location client payload', async () => {
    await expect(getLocationAuthority(assetID, async () => response({ error: { code: 'location_authority_conflict', message: 'private coordinate' } }, { status: 409 })))
      .rejects.toMatchObject({ status: 409, code: 'location_authority_conflict' });
    await expect(getLocationAuthority(assetID, async () => response(status({ extra: 'bad' }))))
      .rejects.toMatchObject({ status: 200, code: 'invalid_location_authority_status' });
  });

  it('rejects invalid asset IDs before issuing a request', async () => {
    await expect(getLocationAuthority('not-an-id', async () => response(status())))
      .rejects.toMatchObject({ status: 400, code: 'invalid_asset_id' } satisfies Partial<LocationAuthorityError>);
  });
});
