import { describe, expect, it, vi } from 'vitest';

import { APIError, type Fetcher } from './auth';
import {
  activateNextcloudOrigin,
  cancelNextcloudOriginValidation,
  getNextcloudOriginSettings,
  newNextcloudOriginIdempotencyKey,
  pauseNextcloudOrigin,
  pollNextcloudOriginValidation,
  retireNextcloudOrigin,
  stageNextcloudOrigin,
  startNextcloudOriginValidation
} from './nextcloud-origin-settings';

const revisionID = '11111111-1111-4111-8111-111111111111';
const authority = {
  generation: 4,
  generation_id: '22222222-2222-4222-8222-222222222222',
  digest: 'a'.repeat(64)
};

function settingsResponse() {
  return {
    authority,
    origins: [{
      origin_revision_id: revisionID,
      canonical_origin: 'https://cloud.example.test',
      network_policy: 'public',
      lifecycle_generation: 2,
      state: 'staged',
      validation_state: 'unvalidated',
      dependencies: {
        linked_identity: false,
        live_connector: false,
        active_source: false,
        active_source_work: false,
        pending_upload: false,
        pending_mutation: false,
        active_validation: false,
        open_validation_outcome: false,
        pending_cleanup: false,
        pending_login_flow: false,
        current_runtime: false,
        blocked: false
      },
      private_origin_id: 'must-not-reach-the-ui',
      credential: 'must-not-reach-the-ui'
    }]
  };
}

function jsonResponse(value: unknown, status = 200, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify(value), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers }
  });
}

describe('Nextcloud origin settings client', () => {
  it('projects only the strict safe status shape', async () => {
    const fetcher: Fetcher = vi.fn(async () => jsonResponse(settingsResponse()));
    const result = await getNextcloudOriginSettings(fetcher);
    expect(result).toEqual({ authority, origins: [expect.objectContaining({ origin_revision_id: revisionID })] });
    expect(JSON.stringify(result)).not.toContain('must-not-reach-the-ui');
  });

  it('admits the explicit bootstrap and retired authority states', async () => {
    const fetcher: Fetcher = vi.fn(async () => jsonResponse({
      authority,
      origins: [
        { ...settingsResponse().origins[0], state: 'active', validation_state: 'unvalidated_bootstrap' },
        { ...settingsResponse().origins[0], origin_revision_id: '77777777-7777-4777-8777-777777777777', state: 'retired' }
      ]
    }));
    await expect(getNextcloudOriginSettings(fetcher)).resolves.toMatchObject({
      origins: [
        { state: 'active', validation_state: 'unvalidated_bootstrap' },
        { state: 'retired' }
      ]
    });
  });

  it('uses CSRF, safe idempotency, exact bodies and escaped revision paths', async () => {
    const fetcher: Fetcher = vi.fn(async () => jsonResponse(settingsResponse()));
    const key = 'retry-this-command';
    await stageNextcloudOrigin({
      expected_authority: authority,
      canonical_origin: 'https://cloud.example.test',
      network_policy: 'public'
    }, 'csrf', { fetcher, idempotencyKey: key });
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/admin/settings/nextcloud-origins');
    expect(init).toEqual(expect.objectContaining({ method: 'POST', credentials: 'same-origin' }));
    expect(init?.headers).toEqual(expect.objectContaining({
      Accept: 'application/json',
      'Content-Type': 'application/json',
      'X-CSRF-Token': 'csrf',
      'Idempotency-Key': key
    }));
    expect(init?.body).toBe(JSON.stringify({
      expected_authority: authority,
      canonical_origin: 'https://cloud.example.test',
      network_policy: 'public'
    }));

    await pauseNextcloudOrigin(revisionID, {
      expected_authority: authority,
      expected_lifecycle_generation: 2,
      expected_lifecycle_state: 'active'
    }, 'csrf', { fetcher, idempotencyKey: key });
    expect(String(vi.mocked(fetcher).mock.calls[1][0])).toContain(`/nextcloud-origins/${revisionID}/pause`);
    expect((vi.mocked(fetcher).mock.calls[1][1]?.headers as Record<string, string>)['Idempotency-Key']).toBe(key);

    await retireNextcloudOrigin(revisionID, {
      expected_authority: authority,
      expected_lifecycle_generation: 2,
      expected_lifecycle_state: 'staged'
    }, 'csrf', { fetcher, idempotencyKey: key });
    expect(String(vi.mocked(fetcher).mock.calls[2][0])).toContain(`/nextcloud-origins/${revisionID}/retire`);
    expect((vi.mocked(fetcher).mock.calls[2][1]?.headers as Record<string, string>)['Idempotency-Key']).toBe(key);

    const generated = newNextcloudOriginIdempotencyKey();
    expect(generated).toMatch(/^[0-9a-f]{64}$/);
    expect(new Set(generated).size).toBeGreaterThan(1);
  });

  it('keeps issued secrets out of replay projections and sends no secret on start replay', async () => {
    const issuedFetcher: Fetcher = vi.fn(async () => jsonResponse({
      state: 'issued',
      attempt_id: '33333333-3333-4333-8333-333333333333',
      expires_at: '2026-08-28T14:00:00Z',
      login_url: 'https://cloud.example.test/login/v2/grant',
      browser_secret: 'browser-secret-that-stays-in-memory-only'
    }, 201));
    const issued = await startNextcloudOriginValidation(revisionID, authority, 'csrf', { fetcher: issuedFetcher });
    expect(issued.state).toBe('issued');
    expect(JSON.stringify(issued)).toContain('login_url');

    const replayFetcher: Fetcher = vi.fn(async () => jsonResponse({
      state: 'in_progress',
      attempt_id: '33333333-3333-4333-8333-333333333333',
      expires_at: '2026-08-28T14:00:00Z',
      login_url: 'must-not-be-admitted',
      browser_secret: 'must-not-be-admitted'
    }));
    const replay = await startNextcloudOriginValidation(revisionID, authority, 'csrf', { fetcher: replayFetcher });
    expect(replay).toEqual({
      state: 'in_progress',
      attempt_id: '33333333-3333-4333-8333-333333333333',
      expires_at: '2026-08-28T14:00:00Z'
    });
    expect(JSON.stringify(replay)).not.toContain('must-not-be-admitted');
    expect(JSON.stringify(replay)).not.toContain('login_url');
  });

  it('projects pending/completed/cancelled polls and preserves abort signals', async () => {
    const controller = new AbortController();
    const fetcher: Fetcher = vi.fn(async () => jsonResponse({ state: 'pending' }, 202, { 'Retry-After': '3' }));
    await expect(pollNextcloudOriginValidation(revisionID, '44444444-4444-4444-8444-444444444444', 'secret-value-123456', 'csrf', { fetcher, signal: controller.signal })).resolves.toEqual({ state: 'pending' });
    expect(vi.mocked(fetcher).mock.calls[0][1]?.signal).toBe(controller.signal);

    const completed: Fetcher = vi.fn(async () => jsonResponse({ state: 'completed', succeeded: true }));
    await expect(pollNextcloudOriginValidation(revisionID, '44444444-4444-4444-8444-444444444444', 'secret-value-123456', 'csrf', { fetcher: completed })).resolves.toEqual({ state: 'completed', succeeded: true });
    const cancelled: Fetcher = vi.fn(async () => jsonResponse({ state: 'cancelled' }));
    await expect(pollNextcloudOriginValidation(revisionID, '44444444-4444-4444-8444-444444444444', 'secret-value-123456', 'csrf', { fetcher: cancelled })).resolves.toEqual({ state: 'cancelled' });
    expect((vi.mocked(cancelled).mock.calls[0][1]?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf');
  });

  it('sends cancel and activation without accepting a validation identifier', async () => {
    const fetcher: Fetcher = vi.fn(async (input) => {
      if (String(input).endsWith('/cancel')) return new Response(null, { status: 204 });
      return jsonResponse({ ...settingsResponse(), origins: [{ ...settingsResponse().origins[0], state: 'active', validation_state: 'validated' }] });
    });
    await cancelNextcloudOriginValidation(revisionID, '55555555-5555-4555-8555-555555555555', 'secret-value-123456', 'csrf', { fetcher });
    const cancelInit = vi.mocked(fetcher).mock.calls[0][1];
    expect(JSON.parse(String(cancelInit?.body))).toEqual({ browser_secret: 'secret-value-123456' });
    await activateNextcloudOrigin(revisionID, {
      expected_authority: authority,
      expected_lifecycle_generation: 2,
      expected_lifecycle_state: 'staged'
    }, 'csrf', { fetcher });
    const activateInit = vi.mocked(fetcher).mock.calls[1][1];
    expect(JSON.parse(String(activateInit?.body))).not.toHaveProperty('validation_id');
  });

  it('rejects malformed safe responses as API errors', async () => {
    const fetcher: Fetcher = vi.fn(async () => jsonResponse({ authority, origins: [{ ...settingsResponse().origins[0], state: 'private-secret-state' }] }));
    await expect(getNextcloudOriginSettings(fetcher)).rejects.toMatchObject({
      status: 200,
      code: 'invalid_nextcloud_origin_settings'
    } satisfies Partial<APIError>);
  });

  it('rejects missing, wrong, or unknown dependency fields', async () => {
    for (const dependencies of [
      undefined,
      { ...settingsResponse().origins[0].dependencies, blocked: 'yes' },
      { ...settingsResponse().origins[0].dependencies, unexpected: false },
      { ...settingsResponse().origins[0].dependencies, active_source: true, blocked: false }
    ]) {
      const fetcher: Fetcher = vi.fn(async () => jsonResponse({
        authority,
        origins: [{ ...settingsResponse().origins[0], dependencies }]
      }));
      await expect(getNextcloudOriginSettings(fetcher)).rejects.toMatchObject({
        code: 'invalid_nextcloud_origin_settings'
      });
    }
  });
});
