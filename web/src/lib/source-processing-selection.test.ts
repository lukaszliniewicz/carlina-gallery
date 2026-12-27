import { describe, expect, it, vi } from 'vitest';
import type { Fetcher } from './auth';
import { activateSourceSelectionPolicy, cancelSourceSelectionActivation, createSourceSelectionPolicy, followGeneralSourceSelection, getSourceSelectionState, previewSourceSelection, type SourceSelectionDefinition } from './sources';

const definition: SourceSelectionDefinition = { name: 'Search folders', default_action: 'exclude', case_mode: 'sensitive', rules: [{ action: 'include', matcher: 'prefix', pattern: '/Family' }] };
const response = () => new Response('{}', { headers: { 'Content-Type': 'application/json' } });

describe('processing folder policy requests', () => {
  it('uses the same definition on the distinct purpose endpoint and carries activation CAS', async () => {
    const fetcher: Fetcher = vi.fn(async () => response());
    const controller = new AbortController();
    const options = { purpose: 'embedding' as const, signal: controller.signal };
    await getSourceSelectionState('source/id', fetcher, options);
    await createSourceSelectionPolicy('source/id', definition, 'csrf', fetcher, options);
    await previewSourceSelection('source/id', { definition, samples: [] }, 'csrf', fetcher, options);
    await activateSourceSelectionPolicy('source/id', 'policy/id', 'csrf', fetcher, { ...options, expectedGeneration: 0 });
    const calls = vi.mocked(fetcher).mock.calls;
    expect(calls.map(([url]) => String(url))).toEqual([
      '/api/v1/sources/source%2Fid/processing/embedding/selection',
      '/api/v1/sources/source%2Fid/processing/embedding/selection',
      '/api/v1/sources/source%2Fid/processing/embedding/selection/preview',
      '/api/v1/sources/source%2Fid/processing/embedding/selection/activate'
    ]);
    expect(JSON.parse(String(calls[1][1]?.body))).toEqual({ definition });
    expect(JSON.parse(String(calls[3][1]?.body))).toEqual({ policy_id: 'policy/id', expected_generation: 0 });
    expect(calls[3][1]?.signal).toBe(controller.signal);
    expect((calls[3][1]?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf');
  });

  it('never sends a purpose mutation without the observed generation', async () => {
    const fetcher: Fetcher = vi.fn(async () => response());
    await expect(activateSourceSelectionPolicy('source', 'policy', 'csrf', fetcher, { purpose: 'visual_analysis' })).rejects.toThrow('Refresh');
    await followGeneralSourceSelection('source', 'visual_analysis', 7, 'csrf', fetcher);
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[0][1]?.body))).toEqual({ follow_general: true, expected_generation: 7 });
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('cancels only the exact general activation work requested', async () => {
    const fetcher: Fetcher = vi.fn(async () => response());
    await cancelSourceSelectionActivation('source/id', 'work/id', 'csrf', fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe('/api/v1/sources/source%2Fid/selection/activations/work%2Fid/cancel');
  });
});
