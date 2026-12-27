import { describe, expect, it, vi } from 'vitest';
import { APIError, type Fetcher } from './auth';
import { assetAnalysisError, getAssetAnalysis, putAssetAnalysisReview, type AssetAnalysis, type AssetAnalysisReviewInput } from './asset-analysis';

const assetID = '00000000-0000-4000-8000-000000000001';
const revisionID = '00000000-0000-4000-8000-000000000002';
const libraryID = '00000000-0000-4000-8000-000000000003';
const nodeID = '00000000-0000-4000-8000-000000000004';
function input(): AssetAnalysisReviewInput {
  return { asset_id: assetID, revision_id: revisionID, expected_generation: 2, request_key: 'review-request', blocked_node_ids: [nodeID], blocked_landmark_names: ['Old suggestion'], caption_override: 'Human description', text_override: null, landmark_override: [] };
}
function details(): AssetAnalysis {
  return {
    asset_id: assetID, revision_id: revisionID, library_id: libraryID, generation: 4,
    components: { caption: { source: 'user', status: 'ok', data: { status: 'ok', text: 'Human description' } }, ocr: { source: 'model', status: 'not_assessed' } },
    provenance: { caption: { run_id: assetID, taxonomy_version_id: libraryID, model: 'fixture-model', executor: 'passive', published_at: '2026-10-29T12:00:00Z', recipe: 'catalogue' } },
    tags: [{ node_id: nodeID, label: 'Garden', facet: 'subject', ancestors: [], source: 'user', deprecated: false }],
    blocked_tags: [], review: { generation: 3, input: input() }, can_review: true
  };
}
function response(value: unknown, status = 200) {
  return new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } });
}

describe('ordinary photo analysis client', () => {
  it('reads the exact current photo revision without caching or fetching media', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(details()));
    const controller = new AbortController();
    await expect(getAssetAnalysis(assetID, revisionID, fetcher, controller.signal)).resolves.toEqual(details());
    expect(fetcher).toHaveBeenCalledOnce();
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(url).toBe(`/api/v1/gallery/assets/${assetID}/analysis?revision_id=${revisionID}`);
    expect(init).toMatchObject({ cache: 'no-store', signal: controller.signal, credentials: 'same-origin' });
  });

  it.each(['asset_id', 'revision_id'] as const)('rejects a response for a different %s', async (field) => {
    const value = details(); value[field] = libraryID;
    await expect(getAssetAnalysis(assetID, revisionID, async () => response(value))).rejects.toThrow('could not be read');
  });

  it('accepts an empty published state and bounds review data before exposing it', async () => {
    const value = details(); value.components = {}; value.provenance = {}; value.tags = []; value.can_review = false;
    await expect(getAssetAnalysis(assetID, revisionID, async () => response(value))).resolves.toMatchObject({ components: {}, can_review: false });
    value.review.input.blocked_landmark_names = Array(65).fill('Hidden name');
    await expect(getAssetAnalysis(assetID, revisionID, async () => response(value))).rejects.toThrow('could not be read');
  });

  it('normalizes legacy null masks while preserving inherit versus explicit landmark clear', async () => {
    const value = details();
    const snapshot: Record<string, unknown> = { ...value.review.input, blocked_node_ids: null, blocked_landmark_names: null, landmark_override: [] };
    const raw = { ...value, review: { ...value.review, input: snapshot } };
    const parsed = await getAssetAnalysis(assetID, revisionID, async () => response(raw));
    expect(parsed.review.input).toMatchObject({ blocked_node_ids: [], blocked_landmark_names: [], landmark_override: [] });
    snapshot.landmark_override = null;
    await expect(getAssetAnalysis(assetID, revisionID, async () => response(raw))).resolves.toMatchObject({ review: { input: { landmark_override: null } } });
    delete snapshot.blocked_node_ids;
    await expect(getAssetAnalysis(assetID, revisionID, async () => response(raw))).rejects.toThrow('could not be read');
  });

  it('rejects unknown component states and oversized model payloads', async () => {
    const value = details(); value.components.caption!.status = 'waiting' as 'ok';
    await expect(getAssetAnalysis(assetID, revisionID, async () => response(value))).rejects.toThrow('could not be read');
    value.components.caption!.status = 'ok'; value.components.caption!.data!.text = 'x'.repeat(2049);
    await expect(getAssetAnalysis(assetID, revisionID, async () => response(value))).rejects.toThrow('could not be read');
  });

  it('writes a full review snapshot with the current CAS generation, CSRF and abort signal', async () => {
    const desired = { ...input(), expected_generation: 3, text_override: 'Corrected visible text' };
    const fetcher: Fetcher = vi.fn(async () => response({ generation: 4, input: { ...desired, blocked_landmark_names: null } }));
    const controller = new AbortController();
    await expect(putAssetAnalysisReview(desired, 'csrf-token', fetcher, controller.signal)).resolves.toMatchObject({ generation: 4, input: { blocked_landmark_names: [] } });
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(url).toBe(`/api/v1/gallery/assets/${assetID}/analysis-review`);
    expect(init).toMatchObject({ method: 'PUT', signal: controller.signal });
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf-token');
    expect(new Headers(init?.headers).get('Content-Type')).toBe('application/json');
    expect(JSON.parse(String(init?.body))).toEqual(desired);
  });

  it('refuses a write without CSRF and keeps authority failures neutral', async () => {
    const fetcher: Fetcher = vi.fn();
    await expect(putAssetAnalysisReview(input(), '', fetcher)).rejects.toThrow('Refresh');
    expect(fetcher).not.toHaveBeenCalled();
    expect(assetAnalysisError(new APIError('private detail', 409, 'conflict'))).toContain('changed');
    expect(assetAnalysisError(new APIError('private detail', 403, 'forbidden'))).toContain('current access');
    expect(assetAnalysisError(new Error('private detail'))).not.toContain('private detail');
    expect(assetAnalysisError(new Error('private detail'), 'save')).toBe('The correction could not be saved. Try again.');
  });
});
