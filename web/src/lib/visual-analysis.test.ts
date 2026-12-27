import { describe, expect, it, vi } from 'vitest';
import type { Fetcher } from './auth';

import { analysisLandmarks, analysisOCRStatus, analysisTags, analysisText, createAnalysisRun, getAnalysisEligibility, getAnalysisResults, listAnalysisRuns, searchAnalysisRun, type AnalysisCreate, type AnalysisResult } from './visual-analysis';

const libraryID = '11111111-1111-4111-8111-111111111111';
const runID = '22222222-2222-4222-8222-222222222222';
const assetID = '33333333-3333-4333-8333-333333333333';
const nodeID = '44444444-4444-4444-8444-444444444444';

function response(value: unknown): Response {
  return new Response(JSON.stringify(value), { headers: { 'Content-Type': 'application/json' } });
}

describe('visual-analysis processing eligibility', () => {
  it('checks metadata with exact sources, explicit managed choice and session CSRF', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({ eligible_asset_ids: [assetID], unused: 'omitted' }));
    const input = { asset_ids: [assetID], source_binding_ids: [], allow_managed: true };
    expect(await getAnalysisEligibility(libraryID, input, 'csrf', fetcher)).toEqual([assetID]);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(`/api/v1/libraries/${libraryID}/analysis/eligible-assets`);
    expect(vi.mocked(fetcher).mock.calls[0][1]).toMatchObject({
      method: 'POST', headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': 'csrf' }
    });
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[0][1]?.body))).toEqual(input);
  });
  it('rejects a response that adds a photo outside the requested metadata selection', async () => {
    const fetcher = vi.fn(async () => response({ eligible_asset_ids: [runID] }));
    await expect(getAnalysisEligibility(libraryID, { asset_ids: [assetID], source_binding_ids: [], allow_managed: false }, 'csrf', fetcher)).rejects.toThrow();
  });
});
function run() {
  return {
    run: { run_id: runID, library_id: libraryID, state: 'active', recipe: 'catalogue', created_at: '2026-10-29T00:00:00Z', components: ['caption'], counts: { total: 1, queued: 1, running: 0, succeeded: 0, failed: 0, cancelled: 0, partial: 0 } },
    provider_key: 'vertex', model_id: 'gemini-3.8-flash', media_resolution: 'high', max_output_tokens: 4096,
    usage: { observed_calls: 0, known_responses: 0, prompt_tokens: 0, output_tokens: 0, total_tokens: 0, elapsed_ms: 0, model_versions: [] }
  };
}
function input(): AnalysisCreate {
  return { request_key: 'fixed-intent', asset_ids: [assetID], provider_key: 'vertex', model_id: 'gemini-3.8-flash', recipe: 'catalogue', media_resolution: 'high', max_output_tokens: 4096, components: ['caption'], approve_external_processing: true, allow_managed: true, source_binding_ids: [] };
}

describe('direct visual analysis client', () => {
  it('requires explicit approval and a bounded distinct selection before sending', async () => {
    const fetcher = vi.fn(async () => response(run()));
    for (const changed of [
      { approve_external_processing: false }, { asset_ids: [] },
      { asset_ids: [assetID, assetID] }, { asset_ids: Array.from({ length: 1001 }, () => assetID) },
      { allow_managed: false, source_binding_ids: [] }
    ]) {
      await expect(createAnalysisRun(libraryID, { ...input(), ...changed }, 'csrf', fetcher)).rejects.toThrow();
    }
    expect(fetcher).not.toHaveBeenCalled();
  });

  it.each(['gemini-3.8-flash', 'gemini-3.5-flash-lite'])('sends %s with the caller intent key and cookie-bound CSRF authority', async (modelID) => {
    const request = { ...input(), model_id: modelID };
    const fetcher = vi.fn(async () => response({ ...run(), model_id: modelID }));
    await expect(createAnalysisRun(libraryID, request, 'csrf', fetcher)).resolves.toMatchObject({ model_id: modelID });
    const [url, options] = fetcher.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe(`/api/v1/libraries/${libraryID}/analysis/runs`);
    expect(options).toMatchObject({ method: 'POST', credentials: 'same-origin', headers: { 'X-CSRF-Token': 'csrf' } });
    expect(JSON.parse(String(options.body))).toEqual(request);
  });

  it('rejects oversized or malformed result/history envelopes', async () => {
    await expect(listAnalysisRuns(libraryID, async () => response({ items: Array.from({ length: 21 }, run) }))).rejects.toThrow('could not be read');
    await expect(listAnalysisRuns(libraryID, async () => response({ items: [{ ...run(), usage: { observed_calls: -1 } }] }))).rejects.toThrow('could not be read');
    await expect(getAnalysisResults(libraryID, runID, '', async () => response({ items: [{ asset_id: 'invalid', components: {} }] }))).rejects.toThrow('could not be read');
  });

  it('binds search cursors to an explicit run and query, preserving plain snippets', async () => {
    const fetcher = vi.fn(async () => response({ hits: [{ item_id: runID, asset_id: assetID, revision_id: assetID, snippet: '<b>visible text</b>' }], next_cursor: 'opaque' }));
    const page = await searchAnalysisRun(libraryID, runID, 'visible & text', 'page/2', fetcher);
    const [url] = fetcher.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toContain(`/runs/${runID}/search?query=visible+%26+text&limit=20&cursor=page%2F2`);
    expect(page.hits[0].snippet).toBe('<b>visible text</b>');
    await expect(searchAnalysisRun(libraryID, runID, ' '.repeat(2), '', fetcher)).rejects.toThrow('Enter');
  });

  it('renders only successful components and resolves tags from the frozen manifest', () => {
    const result: AnalysisResult = { item_id: runID, asset_id: assetID, revision_id: assetID, components: {
      caption: { status: 'ok', source: 'model', data: { text: '<script>untrusted text</script>' } },
      ocr: { status: 'failed', source: 'model', data: { text: 'Do not display failed output' } },
      tags: { status: 'ok', source: 'model', data: { assertions: [{ node_id: nodeID }, { node_id: assetID }] } },
      landmarks: { status: 'ok', source: 'model', data: { candidates: [{ name: 'Tower', context: 'depiction' }, { name: 'Arch', context: 'uncertain' }] } }
    } };
    expect(analysisText(result, 'caption')).toBe('<script>untrusted text</script>');
    expect(analysisText(result, 'ocr')).toBe('');
    expect(analysisOCRStatus(result)).toBe('Unavailable');
    expect(analysisOCRStatus({ ...result, components: { ocr: { status: 'ok', source: 'model', data: { assessment: 'none_detected', text: '' } } } })).toBe('No text detected');
    expect(analysisOCRStatus({ ...result, components: { ocr: { status: 'ok', source: 'model', data: { assessment: 'partially_readable', text: 'visible', truncated: true } } } })).toBe('Truncated transcription');
    expect(analysisTags(result, { hash: 'opaque', allowed_nodes: [{ node_id: nodeID, key: 'subject.plant', label: 'plant' }] })).toEqual(['plant']);
    expect(analysisTags(result, null)).toEqual([]);
    expect(analysisLandmarks(result)).toEqual(['Tower (depicted)', 'Arch (uncertain)']);
  });
});
