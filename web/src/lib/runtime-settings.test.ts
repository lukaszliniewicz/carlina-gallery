import { describe, expect, it, vi } from 'vitest';

import { APIError, type Fetcher } from './auth';
import {
  activateRuntimeRevision,
  canReapplyConflictDraft,
  canViewRuntimeSettings,
  copyRuntimeDraft,
  connectRuntimeRevision,
  credentialActionOptions,
  getRuntimeRevision,
  getRuntimeStatus,
  initialRuntimeCredentialIssue,
  reapplyRuntimeDraft,
  runtimeDraftFromRevision,
  runtimeStagedRevisionFocusID,
  runtimeStageRequest,
  stageInitialRuntimeRevision,
  stageManagedCPURuntimeRevision,
  stageRuntimeRevision,
  stageVertexRuntimeProvider,
  stageEmbeddingRuntimeProvider,
  embeddingProfilePreview,
  transitionRuntimeLatestDraft,
  validateRuntimeRevision,
  type RuntimeRevision,
  type RuntimeStatus
} from './runtime-settings';

const revisionID = '11111111-1111-4111-8111-111111111111';
const nextRevisionID = '22222222-2222-4222-8222-222222222222';

function revisionResponse(id = revisionID) {
  return {
    revision_id: id,
    creation_sequence: 4,
    created_at: '2026-08-11T09:00:00Z',
    supersedes_id: '00000000-0000-4000-8000-000000000000',
    adapter_available: true,
    validation: {
      validation_id: 18,
      status: 'ok',
      code: 'runtime.ready',
      created_at: '2026-08-11T09:01:00Z',
      adapter_build: 'must-not-reach-the-ui'
    },
    raw_document: '{"must":"not reach the UI"}',
    providers: [
      {
        key: 'openclip-local',
        kind: 'openclip',
        display_name: 'Local OpenCLIP',
        endpoint: 'http://127.0.0.1:18096',
        location: 'local',
        request_timeout: '10s',
        max_image_bytes: 1048576,
        credential_state: 'set',
        credential_fingerprint: 'opaque-fingerprint',
        credential_created_at: '2026-08-11T08:00:00Z',
        credential: 'must-not-reach-the-ui',
        secret_slot_id: 'must-not-reach-the-ui',
        spaces: [
          {
            key: 'catalogue',
            version: 1,
            display_name: 'Catalogue embedding',
            model_id: 'siglip2',
            model_revision: '2026-08',
            dimension: 768,
            native_dimension: 768,
            adapter_contract: 'openclip-v1',
            input_recipe_key: 'catalogue',
            input_format_key: 'jpeg',
            preprocessing_digest: 'must-not-reach-the-ui'
          }
        ]
      }
    ]
  };
}

function statusResponse(): RuntimeStatus {
  return {
    activation_generation: 7,
    active_revision_id: revisionID,
    latest_revision_id: revisionID,
    adapter_available: true,
    revisions: [
      {
        revision_id: revisionID,
        creation_sequence: 4,
        created_at: '2026-08-11T09:00:00Z',
        validation: { validation_id: 18, status: 'ok', code: 'runtime.ready' },
        active: true,
        latest: true
      }
    ]
  };
}

async function projectedRevision(): Promise<RuntimeRevision> {
  return getRuntimeRevision(
    revisionID,
    async () =>
      new Response(JSON.stringify(revisionResponse()), {
        headers: { 'Content-Type': 'application/json' }
      })
  );
}

describe('runtime settings API client', () => {
  const optionalProfile = { key: 'gemma2-local', kind: 'openai_multimodal', display_name: 'EmbeddingGemma 2', endpoint: 'http://127.0.0.1:18098', spaces: [{ model_id: 'pinned-gemma', dimension: 768 }] };
  it('stages an optional model independently of its key without activating or replacing CPU', async () => {
    const fetcher = vi.fn(async () => new Response(JSON.stringify(revisionResponse()), { headers: { 'Content-Type': 'application/json' } }));
    const staged = await stageEmbeddingRuntimeProvider(7, revisionID, JSON.stringify(optionalProfile), '', 'csrf', fetcher);
    const [url, options] = fetcher.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('/api/v1/admin/settings/runtime/providers/embedding');
    expect(JSON.parse(String(options.body))).toEqual({ expected_activation_generation: 7, expected_base_revision_id: revisionID, profile: optionalProfile });
    expect(staged.providers[0].kind).toBe('openclip');
    expect(fetcher).toHaveBeenCalledTimes(1);
  });
  it('rejects file credentials, incompatible protocols and remote enrollment before sending', async () => {
    for (const patch of [{ api_key_file: '/private/key' }, { kind: 'vertex' }, { endpoint: 'https://remote.example' }, { spaces: [] }]) {
      expect(() => embeddingProfilePreview(JSON.stringify({ ...optionalProfile, ...patch }))).toThrow();
    }
    const fetcher: Fetcher = vi.fn();
    await expect(stageEmbeddingRuntimeProvider(7, revisionID, JSON.stringify(optionalProfile), 'bad\nkey', 'csrf', fetcher)).rejects.toThrow('single line');
    expect(fetcher).not.toHaveBeenCalled();
  });
  it('adds Vertex against the captured generation and revision without importing a replacement document', async () => {
    const credential = '{"type":"service_account","private_key":"synthetic-test-only"}';
    const fetcher = vi.fn(async () => new Response(JSON.stringify(revisionResponse()), { headers: { 'Content-Type': 'application/json' } }));
    const staged = await stageVertexRuntimeProvider(7, revisionID, credential, 'csrf', fetcher);
    const [url, options] = fetcher.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('/api/v1/admin/settings/runtime/providers/vertex');
    expect(options).toMatchObject({ method: 'POST', credentials: 'same-origin', headers: { 'X-CSRF-Token': 'csrf' } });
    expect(JSON.parse(String(options.body))).toEqual({ expected_activation_generation: 7, expected_base_revision_id: revisionID, credential });
    expect(JSON.stringify(staged)).not.toContain('synthetic-test-only');
    expect(staged.providers[0].kind).toBe('openclip');
  });
  it('exposes the settings entry point only to administrators', () => {
    expect(canViewRuntimeSettings('admin', true)).toBe(true);
    expect(canViewRuntimeSettings('admin', false)).toBe(false);
    expect(canViewRuntimeSettings('user', true)).toBe(false);
  });

  it('uses only the safe typed projection from revision responses', async () => {
    const revision = await projectedRevision();
    const rendered = JSON.stringify(revision);

    expect(revision.providers[0]).toMatchObject({
      key: 'openclip-local',
      credential_state: 'set',
      credential_fingerprint: 'opaque-fingerprint'
    });
    expect(revision.providers[0].spaces[0]).toMatchObject({
      model_id: 'siglip2',
      adapter_contract: 'openclip-v1'
    });
    expect(revision.providers[0].spaces[0]).not.toHaveProperty('preprocessing_digest');
    expect(rendered).not.toContain('must-not-reach-the-ui');
    expect(rendered).not.toContain('raw_document');
    expect(rendered).not.toContain('secret_slot_id');
  });

  it('uses the committed paths, methods and CSRF headers for every mutation', async () => {
    const statusFetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(statusResponse()), { headers: { 'Content-Type': 'application/json' } })
    );
    await getRuntimeStatus(statusFetcher);
    expect(statusFetcher).toHaveBeenCalledWith(
      '/api/v1/admin/settings/runtime',
      expect.objectContaining({ credentials: 'same-origin' })
    );

    const base = await projectedRevision();
    const draft = runtimeDraftFromRevision(base);
    draft.providers[0].display_name = 'Rotated local provider';
    draft.providers[0].credential_action = 'rotate';
    const fetcher: Fetcher = vi.fn(async (input) => {
      const path = String(input);
      if (path.endsWith('/validate')) {
        return new Response(
          JSON.stringify({ validation_id: 19, revision_id: nextRevisionID, status: 'ok', code: 'runtime.ready' }),
          { headers: { 'Content-Type': 'application/json' } }
        );
      }
      if (path.endsWith('/activate')) {
        return new Response(
          JSON.stringify({ activation_generation: 8, revision_id: nextRevisionID }),
          { headers: { 'Content-Type': 'application/json' } }
        );
      }
      return new Response(JSON.stringify(revisionResponse(nextRevisionID)), {
        status: 201,
        headers: { 'Content-Type': 'application/json' }
      });
    });

    const stageResult = await stageRuntimeRevision(
      statusResponse(),
      base,
      draft,
      { 'openclip-local': 'new-credential-value' },
      'csrf-stage',
      fetcher
    );
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/admin/settings/runtime/revisions');
    expect(init?.method).toBe('POST');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-stage');
    expect(init?.body).toBe(
      JSON.stringify({
        expected_activation_generation: 7,
        expected_base_revision_id: revisionID,
        providers: [
          {
            key: 'openclip-local',
            display_name: 'Rotated local provider',
            endpoint: 'http://127.0.0.1:18096',
            request_timeout: '10s',
            max_image_bytes: 1048576,
            credential_action: 'rotate',
            credential: 'new-credential-value'
          }
        ]
      })
    );
    expect(JSON.stringify(stageResult)).not.toContain('new-credential-value');

    await validateRuntimeRevision('revision/id', 'csrf-validate', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toBe('/api/v1/admin/settings/runtime/revisions/revision%2Fid/validate');
    expect(init?.method).toBe('POST');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-validate');

    await activateRuntimeRevision(
      {
        expected_activation_generation: 7,
        revision_id: nextRevisionID,
        validation_id: 19,
        reason: 'browser activation'
      },
      'csrf-activate',
      fetcher
    );
    [url, init] = vi.mocked(fetcher).mock.calls[2];
    expect(String(url)).toBe('/api/v1/admin/settings/runtime/activate');
    expect(init?.method).toBe('POST');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-activate');
    expect(init?.body).toBe(
      JSON.stringify({
        expected_activation_generation: 7,
        revision_id: nextRevisionID,
        validation_id: 19,
        reason: 'browser activation'
      })
    );
  });

  it('posts only an explicit preset and write-only credential to the initial-profile endpoint', async () => {
    const credential = '{"type":"service_account","private_key":"write-only"}';
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(revisionResponse(nextRevisionID)), {
        status: 201,
        headers: { 'Content-Type': 'application/json' }
      })
    );

    const staged = await stageInitialRuntimeRevision('vertex_gemini_embedding_2_global_768_raw', credential, 'csrf-initial', fetcher);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/admin/settings/runtime/initial');
    expect(init?.method).toBe('POST');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-initial');
    expect(init?.body).toBe(JSON.stringify({ preset: 'vertex_gemini_embedding_2_global_768_raw', credential }));
    expect(JSON.stringify(staged)).not.toContain('write-only');

    await expect(stageInitialRuntimeRevision('vertex_gemini_embedding_2_global_768_raw', '  ', 'csrf-initial', fetcher)).rejects.toThrow(
      'Google Cloud service-account credential'
    );
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('accepts the CPU service key and rejects unsupported or invalid input before disclosure', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(revisionResponse()), { status: 201 }));
    const credential = 'a'.repeat(64);
    await stageInitialRuntimeRevision('siglip2_cpu', credential, 'csrf-cpu', fetcher);
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[0][1]?.body))).toEqual({ preset: 'siglip2_cpu', credential });
    for (const invalid of ['', 'a'.repeat(31), 'a'.repeat(4097), 'a'.repeat(64) + '\n', 'a'.repeat(64) + '\0']) {
      await expect(stageInitialRuntimeRevision('siglip2_cpu', invalid, 'csrf-cpu', fetcher)).rejects.toThrow('CPU service key');
    }
    expect(initialRuntimeCredentialIssue('unknown' as never, credential)).toContain('supported');
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('connects installed CPU search without sending a browser credential', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(revisionResponse()), { status: 201 }));
    await stageManagedCPURuntimeRevision('csrf-managed', fetcher);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/admin/settings/runtime/initial');
    expect(init?.method).toBe('POST');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-managed');
    expect(JSON.parse(String(init?.body))).toEqual({ preset: 'siglip2_cpu', use_managed_credential: true });
    expect(JSON.parse(String(init?.body))).not.toHaveProperty('credential');
  });

  it('projects the managed CPU capability as a boolean and excludes local references', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({
      ...statusResponse(), managed_cpu: true, managed_cpu_key_file: '/operator-only/reference'
    })));
    const status = await getRuntimeStatus(fetcher);
    expect(status.managed_cpu).toBe(true);
    expect(JSON.stringify(status)).not.toContain('/operator-only/reference');
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...statusResponse(), managed_cpu: 'true' })));
    await expect(getRuntimeStatus(malformed)).rejects.toThrow();
  });

  it('validates the exact revision before activating with the captured generation', async () => {
    const fetcher: Fetcher = vi.fn(async (input) => new Response(JSON.stringify(String(input).endsWith('/validate')
      ? { validation_id: 21, revision_id: revisionID, status: 'ok', code: 'runtime.ready' }
      : { activation_generation: 8, revision_id: revisionID }), { status: 200 }));
    expect(await connectRuntimeRevision(revisionID, 7, 'csrf-connect', fetcher)).toEqual({ activation_generation: 8, revision_id: revisionID });
    expect(vi.mocked(fetcher).mock.calls.map(([input]) => String(input))).toEqual([
      `/api/v1/admin/settings/runtime/revisions/${revisionID}/validate`, '/api/v1/admin/settings/runtime/activate'
    ]);
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[1][1]?.body))).toMatchObject({
      expected_activation_generation: 7, revision_id: revisionID, validation_id: 21
    });
  });

  it('never activates after a failed or mismatched validation', async () => {
    for (const validation of [
      { validation_id: 21, revision_id: revisionID, status: 'error', code: 'runtime.unavailable' },
      { validation_id: 21, revision_id: nextRevisionID, status: 'ok', code: 'runtime.ready' }
    ]) {
      const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(validation)));
      await expect(connectRuntimeRevision(revisionID, 7, 'csrf-connect', fetcher)).rejects.toThrow('connection check failed');
      expect(fetcher).toHaveBeenCalledTimes(1);
    }
    const fetcher: Fetcher = vi.fn();
    await expect(connectRuntimeRevision(revisionID, -1, 'csrf-connect', fetcher)).rejects.toThrow('Reload');
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('enforces endpoint, credential state and provider-kind rules before a stage request', async () => {
    const base = await projectedRevision();
    const draft = runtimeDraftFromRevision(base);
    draft.providers[0].endpoint = 'http://127.0.0.1:19000';

    expect(() => runtimeStageRequest(statusResponse(), base, draft, {})).toThrow(
      'requires rotate or clear'
    );

    draft.providers[0].credential_action = 'rotate';
    expect(() => runtimeStageRequest(statusResponse(), base, draft, {})).toThrow(
      'replacement credential'
    );

    draft.providers[0].credential_action = 'clear';
    expect(runtimeStageRequest(statusResponse(), base, draft, {}).providers[0]).not.toHaveProperty(
      'credential'
    );

    const setAlreadyConfigured = runtimeDraftFromRevision(base);
    setAlreadyConfigured.providers[0].credential_action = 'set';
    expect(() =>
      runtimeStageRequest(statusResponse(), base, setAlreadyConfigured, {
        'openclip-local': 'new-value'
      })
    ).toThrow(
      'Set is available only when a credential is unset'
    );

    const vertex = structuredClone(base);
    vertex.providers[0].kind = 'vertex';
    vertex.providers[0].endpoint = '';
    const vertexDraft = runtimeDraftFromRevision(vertex);
    vertexDraft.providers[0].endpoint = 'https://not-editable.example';
    expect(() => runtimeStageRequest(statusResponse(), vertex, vertexDraft, {})).toThrow(
      'Vertex endpoints are fixed'
    );

    vertexDraft.providers[0].endpoint = '';
    expect(vertexDraft.providers[0].credential_action).toBe('unchanged');
    vertexDraft.providers[0].credential_action = 'clear';
    expect(() => runtimeStageRequest(statusResponse(), vertex, vertexDraft, {})).toThrow(
      'Vertex credentials cannot be cleared'
    );

    const unsetHTTP = structuredClone(base);
    unsetHTTP.providers[0].credential_state = 'unset';
    delete unsetHTTP.providers[0].credential_fingerprint;
    delete unsetHTTP.providers[0].credential_created_at;
    const unsetHTTPDraft = runtimeDraftFromRevision(unsetHTTP);
    expect(credentialActionOptions(unsetHTTP.providers[0]).map((option) => option.value)).toEqual([
      'unchanged',
      'set'
    ]);
    unsetHTTPDraft.providers[0].credential_action = 'rotate';
    expect(() => runtimeStageRequest(statusResponse(), unsetHTTP, unsetHTTPDraft, {})).toThrow(
      'Rotate is available only when a credential is set'
    );
    unsetHTTPDraft.providers[0].credential_action = 'set';
    expect(
      runtimeStageRequest(statusResponse(), unsetHTTP, unsetHTTPDraft, { 'openclip-local': 'new-value' })
        .providers[0].credential
    ).toBe('new-value');

    const unsetVertex = structuredClone(unsetHTTP);
    unsetVertex.providers[0].kind = 'vertex';
    unsetVertex.providers[0].endpoint = undefined;
    const unsetVertexDraft = runtimeDraftFromRevision(unsetVertex);
    expect(unsetVertexDraft.providers[0].credential_action).toBe('set');
    expect(credentialActionOptions(unsetVertex.providers[0]).map((option) => option.value)).toEqual(['set']);
    unsetVertexDraft.providers[0].credential_action = 'unchanged';
    expect(() => runtimeStageRequest(statusResponse(), unsetVertex, unsetVertexDraft, {})).toThrow(
      'unset mandatory Vertex credential'
    );

    const setVertex = structuredClone(base);
    setVertex.providers[0].kind = 'vertex';
    setVertex.providers[0].endpoint = undefined;
    expect(credentialActionOptions(setVertex.providers[0]).map((option) => option.value)).toEqual([
      'unchanged',
      'rotate'
    ]);
  });

  it('keeps structured conflicts for the view to preserve and reapply its draft', async () => {
    const fetcher: Fetcher = async () =>
      new Response(
        JSON.stringify({
          error: { code: 'runtime_settings_conflict', message: 'the runtime settings state changed' }
        }),
        { status: 409, headers: { 'Content-Type': 'application/json' } }
      );
    await expect(getRuntimeStatus(fetcher)).rejects.toEqual(
      expect.objectContaining<Partial<APIError>>({
        status: 409,
        code: 'runtime_settings_conflict'
      })
    );

    const base = await projectedRevision();
    const prior = runtimeDraftFromRevision(base);
    prior.providers[0].display_name = 'My local change';
    prior.providers[0].credential_action = 'clear';
    const fresh = structuredClone(base);
    fresh.revision_id = nextRevisionID;
    fresh.providers[0].request_timeout = '20s';
    const reapplied = reapplyRuntimeDraft(fresh, prior);
    expect(canReapplyConflictDraft(false, fresh, prior)).toBe(false);
    expect(canReapplyConflictDraft(true, fresh, prior)).toBe(true);
    expect(reapplied).toMatchObject({
      base_revision_id: nextRevisionID,
      providers: [
        {
          display_name: 'My local change',
          request_timeout: '10s',
          credential_action: 'clear'
        }
      ]
    });

    fresh.providers[0].credential_state = 'unset';
    expect(reapplyRuntimeDraft(fresh, prior).providers[0]).toMatchObject({
      display_name: 'My local change',
      request_timeout: '10s',
      credential_action: 'unchanged'
    });
  });

  it('adopts a discovered latest revision while preserving a safe dirty draft for reapplication', async () => {
    const base = await projectedRevision();
    const dirtyDraft = runtimeDraftFromRevision(base);
    dirtyDraft.providers[0].display_name = 'My unsaved local name';
    const fresh = structuredClone(base);
    fresh.revision_id = nextRevisionID;
    fresh.providers[0].request_timeout = '20s';

    const discovered = transitionRuntimeLatestDraft(fresh, base, dirtyDraft, true, null);
    expect(discovered).toMatchObject({
      adopt_latest: true,
      clear_credentials: true,
      conflict_server_reloaded: true,
      next_draft: {
        base_revision_id: nextRevisionID,
        providers: [{ request_timeout: '20s' }]
      },
      preserved_conflict_draft: {
        base_revision_id: revisionID,
        providers: [{ display_name: 'My unsaved local name' }]
      }
    });
    expect(canReapplyConflictDraft(
      discovered.conflict_server_reloaded,
      fresh,
      discovered.preserved_conflict_draft
    )).toBe(true);

    const existingConflict = runtimeDraftFromRevision(base);
    existingConflict.providers[0].display_name = 'Keep the earlier conflict';
    const preservesExistingConflict = transitionRuntimeLatestDraft(
      fresh,
      base,
      dirtyDraft,
      true,
      existingConflict
    );
    expect(preservesExistingConflict.preserved_conflict_draft).toMatchObject({
      providers: [{ display_name: 'Keep the earlier conflict' }]
    });

    const explicitReload = transitionRuntimeLatestDraft(
      fresh,
      fresh,
      runtimeDraftFromRevision(fresh),
      false,
      existingConflict,
      true
    );
    expect(explicitReload).toMatchObject({
      adopt_latest: true,
      clear_credentials: true,
      conflict_server_reloaded: true,
      preserved_conflict_draft: { providers: [{ display_name: 'Keep the earlier conflict' }] }
    });

    const unchanged = transitionRuntimeLatestDraft(fresh, fresh, runtimeDraftFromRevision(fresh), false, null);
    expect(unchanged).toMatchObject({ adopt_latest: false, clear_credentials: false });
    expect(runtimeStagedRevisionFocusID).toBe('runtime-revision-title');
  });

  it('copies the closed draft shape without relying on browser structured cloning', async () => {
    const base = await projectedRevision();
    const original = runtimeDraftFromRevision(base);
    const copied = copyRuntimeDraft(original);
    copied.providers[0].display_name = 'Changed after the request snapshot';

    expect(copied).not.toBe(original);
    expect(copied.providers[0]).not.toBe(original.providers[0]);
    expect(original.providers[0].display_name).toBe('Local OpenCLIP');
  });

  it('rejects malformed safe projections and preserves typed validation failures', async () => {
    await expect(
      getRuntimeRevision(
        revisionID,
        async () =>
          new Response(JSON.stringify({ revision_id: revisionID }), {
            headers: { 'Content-Type': 'application/json' }
          })
      )
    ).rejects.toThrow('Unexpected creation sequence');

    const validationFailure: Fetcher = async () =>
      new Response(
        JSON.stringify({
          error: { code: 'runtime_validation_failed', message: 'the runtime settings revision did not validate' }
        }),
        { status: 422, headers: { 'Content-Type': 'application/json' } }
      );
    await expect(validateRuntimeRevision(revisionID, 'csrf-validation', validationFailure)).rejects.toEqual(
      expect.objectContaining<Partial<APIError>>({
        status: 422,
        code: 'runtime_validation_failed'
      })
    );

    const initialFailure: Fetcher = async () =>
      new Response(
        JSON.stringify({
          error: { code: 'runtime_initial_profile_conflict', message: 'the initial profile already exists' }
        }),
        { status: 409, headers: { 'Content-Type': 'application/json' } }
      );
    await expect(
      stageInitialRuntimeRevision('vertex_gemini_embedding_2_global_768_raw', '{"type":"service_account"}', 'csrf-initial', initialFailure)
    ).rejects.toEqual(
      expect.objectContaining<Partial<APIError>>({
        status: 409,
        code: 'runtime_initial_profile_conflict'
      })
    );
  });
});
