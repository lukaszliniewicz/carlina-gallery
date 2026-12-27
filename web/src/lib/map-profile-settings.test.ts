import { describe, expect, it, vi } from 'vitest';

import { APIError, type Fetcher } from './auth';
import {
  activateMapProfile,
  canViewMapProfileSettings,
  getMapProfileSettings,
  isIndeterminateMapProfileTransportError,
  mapProfileStageIssue,
  newMapProfileIdempotencyKey,
  stageMapProfile,
  validateMapProfile
} from './map-profile-settings';

const documentID = '11111111-1111-4111-8111-111111111111';
const otherDocumentID = '22222222-2222-4222-8222-222222222222';

const openVector = {
  style_path: '/maps/open/style.json',
  attribution: 'Open map',
  attribution_url: 'https://maps.example.test/about',
  center: [19.5, 50.1] as [number, number],
  initial_zoom: 5,
  bounds: [18, 49, 21, 52] as [number, number, number, number],
  min_zoom: 1.5,
  max_zoom: 12
};

function settingsResponse() {
  return {
    status: {
      state: 'active',
      activation_generation: 4,
      document_id: documentID,
      profile: 'disabled',
      validation_state: 'succeeded',
      validation_id: 11,
      can_activate: true
    },
    candidates: [{
      document_id: otherDocumentID,
      profile: 'open-vector',
      open_vector: openVector,
      validation_id: 12,
      validation_state: 'succeeded',
      activation_allowed: true
    }]
  };
}

function jsonResponse(value: unknown, status = 200) {
  return new Response(JSON.stringify(value), {
    status,
    headers: { 'Content-Type': 'application/json' }
  });
}

describe('map profile settings client', () => {
  it('projects only the bounded public status and rejects unknown fields', async () => {
    const fetcher: Fetcher = vi.fn(async () => jsonResponse(settingsResponse()));
    const result = await getMapProfileSettings(fetcher);
    expect(result.status).toMatchObject({ state: 'active', activation_generation: 4, profile: 'disabled' });
    expect(result.candidates[0].open_vector).toEqual(openVector);

    const malformed: Fetcher = vi.fn(async () => jsonResponse({
      ...settingsResponse(),
      candidates: [{ ...settingsResponse().candidates[0], unexpected: '/private/style.json' }]
    }));
    await expect(getMapProfileSettings(malformed)).rejects.toMatchObject({
      status: 200,
      code: 'invalid_map_profile_settings'
    } satisfies Partial<APIError>);
  });

  it('rejects malformed states, IDs, numeric values, optionals, and oversized candidate lists', async () => {
    const malformedCases = [
      { status: { ...settingsResponse().status, state: 'paused' } },
      { status: { ...settingsResponse().status, activation_generation: Number.MAX_SAFE_INTEGER + 1 } },
      { status: { ...settingsResponse().status, validation_state: 'failed' } },
      { candidates: [{ ...settingsResponse().candidates[0], document_id: 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA' }] },
      { candidates: [{ ...settingsResponse().candidates[0], open_vector: { ...openVector, center: [1] } }] },
      { candidates: [{ ...settingsResponse().candidates[0], open_vector: { ...openVector, min_zoom: null } }] },
      { candidates: [{ ...settingsResponse().candidates[0], validation_id: 0, validation_state: 'succeeded', activation_allowed: false }] }
    ];
    for (const [index, patch] of malformedCases.entries()) {
      const fetcher: Fetcher = vi.fn(async () => jsonResponse({ ...settingsResponse(), ...patch }));
      try {
        await expect(getMapProfileSettings(fetcher)).rejects.toMatchObject({ code: 'invalid_map_profile_settings' });
      } catch (error) {
        throw new Error(`malformed case ${index} unexpectedly resolved`, { cause: error });
      }
    }
    const tooMany: Fetcher = vi.fn(async () => jsonResponse({
      ...settingsResponse(),
      candidates: Array.from({ length: 65 }, () => settingsResponse().candidates[0])
    }));
    await expect(getMapProfileSettings(tooMany)).rejects.toMatchObject({ code: 'invalid_map_profile_settings' });
  });

  it('sends exact stage, bodyless validation, and activation requests with CSRF and idempotency', async () => {
    const fetcher: Fetcher = vi.fn(async (input) => {
      const path = String(input);
      if (path.endsWith('/validation')) return jsonResponse({ document_id: otherDocumentID, validation_id: 12, state: 'succeeded' });
      if (path.endsWith('/activate')) return jsonResponse({ activation_generation: 5, document_id: otherDocumentID, profile: 'open-vector', validation_id: 12 });
      return jsonResponse({ document_id: otherDocumentID, profile: 'open-vector', open_vector: openVector }, 201);
    });
    await stageMapProfile({ profile: 'open-vector', open_vector: openVector }, 'csrf', { fetcher, idempotencyKey: 'stage-key' });
    await validateMapProfile(otherDocumentID, 'csrf', { fetcher, idempotencyKey: 'validate-key' });
    await activateMapProfile(otherDocumentID, { expected_activation_generation: 4, validation_id: 12 }, 'csrf', { fetcher, idempotencyKey: 'activate-key' });

    const [, stageInit] = vi.mocked(fetcher).mock.calls[0];
    expect(stageInit?.credentials).toBe('same-origin');
    expect(stageInit?.body).toBe(JSON.stringify({ profile: 'open-vector', open_vector: openVector }));
    expect(stageInit?.headers).toEqual(expect.objectContaining({
      Accept: 'application/json',
      'Content-Type': 'application/json',
      'X-CSRF-Token': 'csrf',
      'Idempotency-Key': 'stage-key'
    }));
    const [, validationInit] = vi.mocked(fetcher).mock.calls[1];
    expect(validationInit?.body).toBeUndefined();
    expect(validationInit?.headers).toEqual(expect.objectContaining({
      Accept: 'application/json',
      'X-CSRF-Token': 'csrf',
      'Idempotency-Key': 'validate-key'
    }));
    expect((validationInit?.headers as Record<string, string>)['Content-Type']).toBeUndefined();
    const [, activationInit] = vi.mocked(fetcher).mock.calls[2];
    expect(activationInit?.body).toBe(JSON.stringify({ expected_activation_generation: 4, validation_id: 12 }));
    expect((activationInit?.headers as Record<string, string>)['Idempotency-Key']).toBe('activate-key');
  });

  it('allows only deliberate same-command retries to reuse an idempotency key', async () => {
    const calls: RequestInit[] = [];
    let attempt = 0;
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      calls.push(init ?? {});
      attempt += 1;
      if (attempt === 1) throw new TypeError('Failed to fetch');
      return jsonResponse({ document_id: otherDocumentID, profile: 'disabled' }, 201);
    });
    await expect(stageMapProfile({ profile: 'disabled' }, 'csrf', { fetcher, idempotencyKey: 'same-command' })).rejects.toBeInstanceOf(TypeError);
    await stageMapProfile({ profile: 'disabled' }, 'csrf', { fetcher, idempotencyKey: 'same-command' });
    await stageMapProfile({ profile: 'disabled' }, 'csrf', { fetcher, idempotencyKey: 'new-command' });
    expect((calls[0].headers as Record<string, string>)['Idempotency-Key']).toBe('same-command');
    expect((calls[1].headers as Record<string, string>)['Idempotency-Key']).toBe('same-command');
    expect((calls[2].headers as Record<string, string>)['Idempotency-Key']).toBe('new-command');
    expect(isIndeterminateMapProfileTransportError(new TypeError('Failed to fetch'))).toBe(true);
    expect(isIndeterminateMapProfileTransportError(new SyntaxError('invalid JSON'))).toBe(false);
    expect(isIndeterminateMapProfileTransportError(new APIError('conflict', 409, 'conflict'))).toBe(false);
  });

  it('validates client input while keeping disabled payload closed', async () => {
    expect(mapProfileStageIssue({ profile: 'disabled' })).toBe('');
    expect(mapProfileStageIssue({ profile: 'open-vector', open_vector: { ...openVector, style_path: '/maps/../style.json' } })).toContain('same-origin');
    expect(mapProfileStageIssue({ profile: 'open-vector', open_vector: { ...openVector, attribution: '' } })).toContain('Attribution');
    expect(mapProfileStageIssue({ profile: 'open-vector', open_vector: { ...openVector, center: [0, 90] } })).toContain('Center');
    expect(mapProfileStageIssue({ profile: 'open-vector', open_vector: { ...openVector, bounds: [20, 49, 21, 52] } })).toContain('inside');
    expect(mapProfileStageIssue({ profile: 'open-vector', open_vector: { ...openVector, min_zoom: 10, max_zoom: 4 } })).toContain('exceed');

    const fetcher: Fetcher = vi.fn(async () => jsonResponse({ document_id: otherDocumentID, profile: 'disabled' }, 201));
    await stageMapProfile({ profile: 'disabled' }, 'csrf', { fetcher, idempotencyKey: 'disabled-key' });
    expect(vi.mocked(fetcher).mock.calls[0][1]?.body).toBe(JSON.stringify({ profile: 'disabled' }));
  });

  it('matches the server UTF-8 and canonical HTTPS attribution boundaries', () => {
    const withAttribution = (value: string, url = openVector.attribution_url) => ({
      profile: 'open-vector' as const,
      open_vector: { ...openVector, attribution: value, attribution_url: url }
    });
    expect(mapProfileStageIssue(withAttribution('é'.repeat(128)))).toBe('');
    expect(mapProfileStageIssue(withAttribution('é'.repeat(129)))).toContain('Attribution');
    expect(mapProfileStageIssue(withAttribution('bad\ud800value'))).toContain('Attribution');
    expect(mapProfileStageIssue(withAttribution('Open map', 'HTTPS://example.test/credits'))).toContain('Attribution URL');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://Example.test/credits'))).toContain('Attribution URL');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test:443/credits'))).toBe('');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test'))).toBe('');
		expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/credits here'))).toContain('Attribution URL');
		expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/credits?q=has space'))).toContain('Attribution URL');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/credits%zz'))).toContain('Attribution URL');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/caf%C3%A9'))).toBe('');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/café'))).toContain('Attribution URL');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/credits^here'))).toContain('Attribution URL');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/credits?x=1#map'))).toBe('');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/credits#'))).toContain('Attribution URL');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://example.test/credits#%zz'))).toContain('Attribution URL');
    expect(mapProfileStageIssue(withAttribution('Open map', 'https://user@example.test/credits'))).toContain('Attribution URL');
  });

  it('maps conflict and unavailable responses through APIError and gates administrators', async () => {
    const conflict: Fetcher = vi.fn(async () => jsonResponse({ error: { code: 'map_profile_conflict', message: 'private detail' } }, 409));
    await expect(validateMapProfile(otherDocumentID, 'csrf', { fetcher: conflict })).rejects.toMatchObject({ status: 409, code: 'map_profile_conflict' });
    const unavailable: Fetcher = vi.fn(async () => jsonResponse({ error: { code: 'map_profile_unavailable' } }, 503));
    await expect(getMapProfileSettings(unavailable)).rejects.toMatchObject({ status: 503, code: 'map_profile_unavailable' });
    expect(canViewMapProfileSettings('admin', true)).toBe(true);
    expect(canViewMapProfileSettings('user', true)).toBe(false);
    expect(canViewMapProfileSettings('admin', false)).toBe(false);
    expect(newMapProfileIdempotencyKey()).toMatch(/^[0-9a-f]{64}$/);
  });
});
