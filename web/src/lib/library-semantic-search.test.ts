import { describe, expect, it, vi } from 'vitest';
import { APIError, type Fetcher } from './auth';
import { controlLibrarySearch, cpuMaintenanceStatus, isBrowserSearchSpace, isRecommendedCPUSpace, isVertexEmbeddingSpace, librarySearchError, loadLibrarySearch, loadCPUMaintenance, loadEmbeddingProcessingSources, preferredBrowserSearchSpace, searchIndexProgress, searchSpaceLabel, setCPUMaintenance, startLibrarySearch, vectorPayloadEstimate, type SearchSpace } from './library-semantic-search';

const libraryID = '11111111-1111-4111-8111-111111111111';
const providerID = '22222222-2222-4222-8222-222222222222';
const spaceID = '33333333-3333-4333-8333-333333333333';
const runID = '44444444-4444-4444-8444-444444444444';
const signal = () => new AbortController().signal;
const space = () => ({
  id: spaceID, provider_id: providerID, provider_key: 'openclip-siglip2-local', provider_kind: 'openclip',
  key: 'siglip2-b-webli', version: 1, display_name: 'SigLIP2 CPU', model_id: 'timm/ViT-B-16-SigLIP2',
  model_revision: 'sha256:3e9eb87df51fda673f6c59a3f9df4283dc208aba10eb0de1c05168eaeb9c7ba6',
  dimension: 768, adapter_contract: 'carlina-openclip-v1', input_recipe_key: 'catalogue', input_format_key: 'jpeg', state: 'active'
});
const run = () => ({
  id: runID, library_id: libraryID, space: space(), generation: 1, state: 'ready', activate_when_ready: true,
  enumeration_complete: true, total_items: 12, succeeded_items: 10, reused_items: 0, failed_items: 1, skipped_items: 1, active: true
});
function response(value: unknown) { return new Response(JSON.stringify(value), { status: 200 }); }
function statusFetcher(runs: unknown[] = [run()]): Fetcher {
  return vi.fn(async (input) => response(String(input).endsWith('/providers')
    ? { providers: [{ id: providerID, state: 'active', requires_disclosure: false }] }
    : String(input).endsWith('/spaces') ? { spaces: [space()] } : { runs }));
}

describe('library semantic search wire contract', () => {
  it('reads automatic-update authority without retaining private server metadata', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({
      library_id: libraryID, generation: 0, enabled: false, state: 'off', endpoint: 'unused-private-detail'
    }));
    expect(await loadCPUMaintenance(libraryID, signal(), fetcher)).toEqual({ library_id: libraryID, generation: 0, enabled: false, state: 'off' });
    expect(vi.mocked(fetcher).mock.calls[0]).toEqual([`/api/v1/libraries/${libraryID}/embedding-maintenance`, expect.objectContaining({ cache: 'no-store', credentials: 'same-origin' })]);
  });

  it('rejects stale, cross-library or contradictory automatic-update status', async () => {
    const status = { library_id: libraryID, generation: 2, enabled: true, state: 'watching', space_id: spaceID };
    for (const patch of [
      { library_id: providerID }, { generation: -1 }, { generation: 0 }, { generation: 1.5 },
      { enabled: undefined }, { enabled: false }, { state: 'off' }, { state: 'invented' },
      { state: 'building' }, { reason: 'private-provider-error' }, { space_id: 'not-a-space' },
      { current_run_id: 'not-a-run' }, { next_update_at: 'tomorrow' }
    ]) {
      await expect(loadCPUMaintenance(libraryID, signal(), async () => response({ ...status, ...patch }))).rejects.toThrow('invalid');
    }
    await expect(setCPUMaintenance(libraryID, 2, true, runID, 'csrf', signal(), async () => response(status))).rejects.toThrow('invalid');
  });

  it('uses the observed generation, exact active baseline and CSRF when enabling, without optimistic retries', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({
      library_id: libraryID, generation: 3, enabled: true, state: 'batching', space_id: spaceID,
      next_update_at: '2026-10-30T18:20:30Z'
    }));
    const result = await setCPUMaintenance(libraryID, 2, true, runID, 'csrf-cpu', signal(), fetcher);
    expect(result.next_update_at).toBe('2026-10-30T18:20:30Z');
    expect(vi.mocked(fetcher).mock.calls[0]).toEqual([`/api/v1/libraries/${libraryID}/embedding-maintenance`, expect.objectContaining({
      method: 'POST', headers: expect.objectContaining({ 'X-CSRF-Token': 'csrf-cpu' }),
      body: JSON.stringify({ expected_generation: 2, enabled: true, from_run_id: runID })
    })]);
    await expect(setCPUMaintenance(libraryID, 3, true, undefined, 'csrf', signal(), fetcher)).rejects.toThrow('Reload');
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('allows pausing without a model/baseline and requires a fresh read after a lost write', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({ library_id: libraryID, generation: 4, enabled: false, state: 'paused', reason: 'user_paused' }));
    await setCPUMaintenance(libraryID, 3, false, undefined, 'csrf', signal(), fetcher);
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[0][1]?.body))).toEqual({ expected_generation: 3, enabled: false });
    const lost: Fetcher = vi.fn(async () => { throw new Error('transport-lost'); });
    await expect(setCPUMaintenance(libraryID, 3, false, undefined, 'csrf', signal(), lost)).rejects.toThrow();
    expect(lost).toHaveBeenCalledTimes(1);
    expect(cpuMaintenanceStatus({ library_id: libraryID, generation: 4, enabled: false, state: 'paused', reason: 'source_changed' })).toContain('Update the CPU index');
    expect(cpuMaintenanceStatus({ library_id: libraryID, generation: 4, enabled: true, state: 'waiting', reason: 'provider_unavailable' })).toContain('resume');
  });

  it('projects bounded metadata and omits unused server fields', async () => {
    const input = { ...run(), reused_items: 8, source_path: 'must-not-enter-state', space: { ...space(), query_instruction: 'private-detail' } };
    const fetcher = statusFetcher([input]);
    const result = await loadLibrarySearch(libraryID, signal(), fetcher);
    expect(result.runs[0]).not.toHaveProperty('source_path');
    expect(result.runs[0].space).not.toHaveProperty('query_instruction');
    expect(result.runs[0].library_id).toBe(libraryID);
    expect(result.runs[0].reused_items).toBe(8);
    expect(vi.mocked(fetcher).mock.calls).toHaveLength(3);
    for (const [, options] of vi.mocked(fetcher).mock.calls) expect(options).toMatchObject({ cache: 'no-store', credentials: 'same-origin' });
  });

  it('rejects cross-library, duplicate, over-budget and contradictory status', async () => {
    for (const rows of [
      [{ ...run(), library_id: providerID }], [run(), run()], Array.from({ length: 101 }, run),
      [{ ...run(), total_items: 2 }], [{ ...run(), generation: 0 }], [{ ...run(), state: 'invented' }],
      [{ ...run(), reused_items: -1 }], [{ ...run(), reused_items: 11 }], [{ ...run(), reused_items: 0.5 }],
      [{ ...run(), reused_items: undefined }]
    ]) await expect(loadLibrarySearch(libraryID, signal(), statusFetcher(rows))).rejects.toThrow('invalid');
  });

  it('does not silently choose another model, revision, codec or provider', async () => {
    const projected = (await loadLibrarySearch(libraryID, signal(), statusFetcher())).spaces[0];
    expect(isRecommendedCPUSpace(projected)).toBe(true);
    for (const patch of [{ model_revision: 'other' }, { provider_kind: 'llama_cpp' as const }, { provider_key: 'remote' }, { input_format_key: 'avif' }, { dimension: 2048 }]) {
      expect(isRecommendedCPUSpace({ ...projected, ...patch })).toBe(false);
    }
  });

  it('keeps CPU as the first choice even during an outage and admits only the fixed cloud contract', async () => {
    const cpu = (await loadLibrarySearch(libraryID, signal(), statusFetcher())).spaces[0];
    const cloud: SearchSpace = {
      ...cpu, id: runID, provider_kind: 'vertex', provider_key: 'vertex-gemini-embedding-2-global',
      key: 'gemini-embedding-2-global-768-raw', model_id: 'gemini-embedding-2',
      model_revision: 'sha256:a9a344f657797f237751b317b5a913b00791ef56ad23aa86052b4add11430025',
      adapter_contract: 'vertex-gemini-embedding-2-v1'
    };
    expect(isVertexEmbeddingSpace(cloud)).toBe(true);
    expect(isBrowserSearchSpace(cloud)).toBe(true);
    expect(preferredBrowserSearchSpace([cloud, { ...cpu, state: 'unavailable' }])?.id).toBe(cpu.id);
    expect(preferredBrowserSearchSpace([cloud])?.id).toBe(cloud.id);
    for (const patch of [{ model_revision: 'changed' }, { key: 'optimized-successor' }, { input_recipe_key: 'screen' }, { dimension: 3072 }, { provider_key: 'another-account' }]) {
      const other = { ...cloud, ...patch };
      expect(isVertexEmbeddingSpace(other)).toBe(false);
      expect(isBrowserSearchSpace(other)).toBe(false);
      expect(preferredBrowserSearchSpace([other])).toBeUndefined();
    }
  });

  it.each([true, false])('preserves the explicit use-when-ready choice %s and CSRF proof', async (activateWhenReady) => {
    const fetcher: Fetcher = vi.fn(async () => response(run()));
    await startLibrarySearch(libraryID, spaceID, activateWhenReady, 'csrf-search', signal(), fetcher);
    const [url, options] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(`/api/v1/libraries/${libraryID}/embedding-runs`);
    expect(JSON.parse(String(options?.body))).toEqual({ space_id: spaceID, activate_when_ready: activateWhenReady, allow_managed: false, approve_external_processing: false });
    expect(options).toMatchObject({ method: 'POST', cache: 'no-store', headers: { 'X-CSRF-Token': 'csrf-search' } });
  });

  it('carries an explicit empty source choice and managed/disclosure decisions without widening them', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(run()));
    await startLibrarySearch(libraryID, spaceID, false, 'csrf', signal(), fetcher, { allowManaged: true, sourceBindingIDs: [], approveExternalProcessing: true });
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[0][1]?.body))).toMatchObject({ source_binding_ids: [], allow_managed: true, approve_external_processing: true });
    await expect(startLibrarySearch(libraryID, spaceID, false, 'csrf', signal(), fetcher, { allowManaged: false, sourceBindingIDs: [providerID, providerID], approveExternalProcessing: true })).rejects.toThrow('distinct');
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('requires approval when disclosure metadata is absent', async () => {
    const fallback = statusFetcher();
    const fetcher: Fetcher = vi.fn(async (input, options) => String(input).endsWith('/providers') ? response({ providers: [{ id: providerID, state: 'active' }] }) : fallback(input, options));
    expect((await loadLibrarySearch(libraryID, signal(), fetcher)).providers[0].requires_disclosure).toBe(true);
  });

  it('offers only live sources in the selected library and omits unrelated server fields', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({ sources: [
      { source_binding_id: providerID, library_id: libraryID, state: 'active', kind: 'local_readonly', runtime_available: true, root_label: 'Family', private_field: 'unused' },
      { source_binding_id: spaceID, library_id: libraryID, state: 'active', kind: 'local_readonly', runtime_available: false },
      { source_binding_id: runID, library_id: providerID, state: 'active', kind: 'nextcloud_dav' }
    ] }));
    expect(await loadEmbeddingProcessingSources(libraryID, signal(), fetcher)).toEqual([{ id: providerID, kind: 'local_readonly', name: 'Family' }]);
  });

  it('scopes control results to the requested run and rejects unsupported actions before sending', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({ ...run(), id: providerID }));
    await expect(controlLibrarySearch(libraryID, runID, 'activate', 'csrf', signal(), fetcher)).rejects.toThrow('invalid');
    await expect(controlLibrarySearch(libraryID, runID, 'reindex' as never, 'csrf', signal(), fetcher)).rejects.toThrow('supported');
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('offers explicitly supported optional transports and preserves the recommended CPU choice', async () => {
    const cpu = (await loadLibrarySearch(libraryID, signal(), statusFetcher())).spaces[0];
    for (const [kind, contract] of [['llama_cpp', 'carlina-llamacpp-v1'], ['openai_multimodal', 'carlina-openai-multimodal-v1']] as const) {
      const optional = { ...cpu, provider_kind: kind, adapter_contract: contract, display_name: 'Optional image model', dimension: 2048 };
      expect(isBrowserSearchSpace(optional)).toBe(true);
      expect(preferredBrowserSearchSpace([optional, { ...cpu, state: 'unavailable' }])?.id).toBe(cpu.id);
      expect(searchSpaceLabel(optional)).toContain(`${(2048).toLocaleString()} dimensions`);
      expect(isBrowserSearchSpace({ ...optional, adapter_contract: 'unqualified-protocol' })).toBe(false);
      expect(isBrowserSearchSpace({ ...optional, input_recipe_key: 'screen' })).toBe(false);
    }
    expect(vectorPayloadEstimate(200_000, 768)).toBe('614.4 MB');
    expect(vectorPayloadEstimate(200_000, 2048)).toBe('1.64 GB');
  });

  it('requests retained-only index removal so an intervening activation is protected by the server', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({ ...run(), state: 'purging', active: false }));
    await controlLibrarySearch(libraryID, runID, 'purge', 'csrf', signal(), fetcher);
    expect(vi.mocked(fetcher).mock.calls[0]).toEqual([`/api/v1/embedding-runs/${runID}`, expect.objectContaining({ method: 'DELETE', body: '{"inactive_only":true}', headers: expect.objectContaining({ 'X-CSRF-Token': 'csrf' }) })]);
  });

  it('distinguishes enumeration from accounted outcomes and keeps public errors generic', async () => {
    const current = (await loadLibrarySearch(libraryID, signal(), statusFetcher())).runs[0];
    expect(searchIndexProgress({ ...current, state: 'building', enumeration_complete: false })).toBe('Finding photos · 10 indexed so far');
    expect(searchIndexProgress(current)).toContain('1 failed · 1 skipped');
    expect(searchIndexProgress({ ...current, reused_items: 8 })).toBe('10 of 12 indexed · 8 reused · 1 failed · 1 skipped');
    expect(searchIndexProgress({ ...current, state: 'building', enumeration_complete: false, reused_items: 8 })).toBe('Finding photos · 10 indexed so far · 8 reused');
    const error = new APIError('provider response must not display', 503, 'unavailable');
    expect(librarySearchError(error)).toContain('ordinary browsing');
    expect(librarySearchError(error)).not.toContain('provider response');
  });
});
