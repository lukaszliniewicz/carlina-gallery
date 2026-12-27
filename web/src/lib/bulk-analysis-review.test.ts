import { beforeEach, describe, expect, it, vi } from 'vitest';
import { APIError } from './auth';
import { getAssetAnalysis, putAssetAnalysisReview, type AssetAnalysis } from './asset-analysis';
import { applyAnalysisReviews, prepareAnalysisReviews, type AnalysisReviewTarget } from './bulk-analysis-review';

vi.mock('./asset-analysis', () => ({ getAssetAnalysis: vi.fn(), putAssetAnalysisReview: vi.fn() }));
const id = (n: number) => `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
const libraryID = id(900);
const nodeID = id(901);
const branchID = id(902);
const target = (n = 1): AnalysisReviewTarget => ({ asset_id: id(n), revision_id: id(n + 100), library_id: libraryID, label: `Synthetic photo ${n}` });
function details(n = 1): AssetAnalysis {
  const photo = target(n);
  return {
    ...photo, generation: 3, components: { caption: { status: 'ok', source: 'model', data: { text: 'Original description' } } }, provenance: {},
    tags: [{ node_id: nodeID, label: 'Plant', facet: 'subject', ancestors: [branchID], source: 'model', deprecated: false }], blocked_tags: [], can_review: true,
    review: { generation: 2, input: { asset_id: photo.asset_id, revision_id: photo.revision_id, expected_generation: 1, request_key: 'older-review', blocked_node_ids: [], blocked_landmark_names: ['Keep this hidden'], caption_override: null, text_override: 'Keep this text', landmark_override: [] } }
  };
}
beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(getAssetAnalysis).mockImplementation(async (assetID) => details(Number(assetID.slice(-12))));
  vi.mocked(putAssetAnalysisReview).mockImplementation(async (input) => ({ generation: input.expected_generation + 1, input }));
});

describe('bounded optional analysis review', () => {
  it('captures exact revisions and generations while preserving unrelated null and empty overrides', async () => {
    const original = details();
    vi.mocked(getAssetAnalysis).mockResolvedValue(original);
    const selected = target();
    const prepared = await prepareAnalysisReviews([selected], { field: 'caption', value: 'Corrected description' });
    expect(prepared[0]).toMatchObject({ state: 'ready', previous: 'Original description', input: { asset_id: selected.asset_id, revision_id: selected.revision_id, expected_generation: 2, caption_override: 'Corrected description', text_override: 'Keep this text', landmark_override: [], blocked_landmark_names: ['Keep this hidden'] } });
    expect(original.review.input.caption_override).toBeNull();
    expect(putAssetAnalysisReview).not.toHaveBeenCalled();
    const outcome = await applyAnalysisReviews(prepared, 'csrf');
    expect(outcome[0].state).toBe('saved');
    expect(prepared[0].state).toBe('ready');
    expect(vi.mocked(putAssetAnalysisReview).mock.calls[0][0]).toEqual(prepared[0].input);
  });

  it('rejects oversized or duplicate selections and invalid edits before reading anything', async () => {
    await expect(prepareAnalysisReviews(Array.from({ length: 101 }, (_, n) => target(n + 1)), { field: 'caption', value: '' })).rejects.toThrow('100');
    await expect(prepareAnalysisReviews([target(), target()], { field: 'caption', value: '' })).rejects.toThrow('distinct');
    await expect(prepareAnalysisReviews([target()], { field: 'caption', value: 'a'.repeat(2049) })).rejects.toThrow('2,048');
    await expect(prepareAnalysisReviews([target()], { field: 'landmarks', value: ['\0'] })).rejects.toThrow('eight');
    expect(getAssetAnalysis).not.toHaveBeenCalled();
  });

  it('accepts readable reactive proxies without mutating their captured commands', async () => {
    const prepared = await prepareAnalysisReviews([target()], { field: 'caption', value: 'A proxy-safe correction' });
    const proxy = new Proxy(prepared.map((item) => new Proxy(item, {})), {});
    const outcome = await applyAnalysisReviews(proxy, 'csrf');
    expect(outcome[0].state).toBe('saved');
    expect(prepared[0].state).toBe('ready');
    expect(vi.mocked(putAssetAnalysisReview).mock.calls[0][0]).toEqual(prepared[0].input);
    expect(vi.mocked(putAssetAnalysisReview).mock.calls[0][0]).not.toBe(prepared[0].input);
  });

  it('copies selected identities and landmark edits before awaiting the preview', async () => {
    const selected = target(); const names = ['Example Pavilion'];
    const pending = prepareAnalysisReviews([selected], { field: 'landmarks', value: names });
    names[0] = 'Changed outside the preview'; selected.label = 'Changed label';
    const [prepared] = await pending;
    expect(prepared.target.label).toBe('Synthetic photo 1');
    expect(prepared.input?.landmark_override).toEqual(['Example Pavilion']);
  });

  it('bounds metadata reads to two concurrent requests', async () => {
    let active = 0; let maximum = 0;
    vi.mocked(getAssetAnalysis).mockImplementation(async (assetID) => {
      active += 1; maximum = Math.max(maximum, active);
      await new Promise((resolve) => setTimeout(resolve, 1)); active -= 1;
      return details(Number(assetID.slice(-12)));
    });
    const prepared = await prepareAnalysisReviews([1, 2, 3, 4, 5].map(target), { field: 'caption', value: '' });
    expect(maximum).toBe(2);
    expect(prepared.every((item) => item.state === 'ready')).toBe(true);
  });

  it('previews source/role/library failures and unchanged rules without sending corrections', async () => {
    const readOnly = details(2); readOnly.can_review = false;
    vi.mocked(getAssetAnalysis).mockResolvedValueOnce(details()).mockResolvedValueOnce(readOnly).mockRejectedValueOnce(new APIError('private detail', 404, 'unavailable'));
    const prepared = await prepareAnalysisReviews([1, 2, 3].map(target), { field: 'ocr', value: 'Keep this text' });
    expect(prepared.map((item) => item.state)).toEqual(['unchanged', 'unavailable', 'unavailable']);
    expect(JSON.stringify(prepared)).not.toContain('private detail');
    await applyAnalysisReviews(prepared, 'csrf');
    expect(putAssetAnalysisReview).not.toHaveBeenCalled();
    const mismatch = details(); mismatch.library_id = id(999);
    vi.mocked(getAssetAnalysis).mockResolvedValue(mismatch);
    expect((await prepareAnalysisReviews([target()], { field: 'caption', value: '' }))[0].state).toBe('unavailable');
  });

  it('hides a visible generated branch while leaving human tags and other libraries untouched', async () => {
    const human = details(2); human.tags[0].source = 'user';
    vi.mocked(getAssetAnalysis).mockResolvedValueOnce(details()).mockResolvedValueOnce(human);
    const prepared = await prepareAnalysisReviews([1, 2].map(target), { field: 'tag', mode: 'hide', nodeID: branchID, libraryID });
    expect(prepared[0].input?.blocked_node_ids).toEqual([branchID]);
    expect(prepared[1].state).toBe('unchanged');
    const otherLibrary = id(903);
    expect((await prepareAnalysisReviews([target()], { field: 'tag', mode: 'hide', nodeID, libraryID: otherLibrary }))[0].state).toBe('unchanged');
  });

  it('restores only the selected hide rule and preserves other branch masks', async () => {
    const current = details(); current.review.input.blocked_node_ids = [branchID, nodeID];
    vi.mocked(getAssetAnalysis).mockResolvedValue(current);
    const [prepared] = await prepareAnalysisReviews([target()], { field: 'tag', mode: 'restore', nodeID, libraryID });
    expect(prepared.input?.blocked_node_ids).toEqual([branchID]);
    expect(prepared.input?.blocked_landmark_names).toEqual(['Keep this hidden']);
  });

  it('keeps an explicit empty landmark correction separate from inheritance', async () => {
    const [unchanged] = await prepareAnalysisReviews([target()], { field: 'landmarks', value: [] });
    expect(unchanged.state).toBe('unchanged');
    const [restored] = await prepareAnalysisReviews([target()], { field: 'landmarks', value: null });
    expect(restored.input?.landmark_override).toBeNull();
  });

  it('reports per-photo conflicts without overwriting or rebasing them', async () => {
    const prepared = await prepareAnalysisReviews([1, 2].map(target), { field: 'caption', value: '' });
    vi.mocked(putAssetAnalysisReview).mockRejectedValueOnce(new APIError('private conflict', 409, 'conflict'));
    const outcome = await applyAnalysisReviews(prepared, 'csrf');
    expect(outcome.map((item) => item.state)).toEqual(['conflict', 'saved']);
    const repeated = await applyAnalysisReviews(outcome, 'csrf');
    expect(repeated.map((item) => item.state)).toEqual(['conflict', 'saved']);
    expect(putAssetAnalysisReview).toHaveBeenCalledTimes(2);
  });

  it('confirms a committed save after its response is lost', async () => {
    const prepared = await prepareAnalysisReviews([target()], { field: 'caption', value: '' });
    const current = details(); current.review = { generation: 3, input: prepared[0].input! };
    vi.mocked(putAssetAnalysisReview).mockRejectedValueOnce(new Error('connection interrupted'));
    vi.mocked(getAssetAnalysis).mockResolvedValue(current);
    expect((await applyAnalysisReviews(prepared, 'csrf'))[0].state).toBe('saved');
    expect(putAssetAnalysisReview).toHaveBeenCalledTimes(1);
  });

  it('retries an unconfirmed write with the identical body and key', async () => {
    const prepared = await prepareAnalysisReviews([target()], { field: 'caption', value: '' });
    vi.mocked(putAssetAnalysisReview).mockRejectedValueOnce(new Error('connection interrupted'));
    const uncertain = await applyAnalysisReviews(prepared, 'csrf');
    expect(uncertain[0].state).toBe('uncertain');
    const outcome = await applyAnalysisReviews(uncertain, 'csrf');
    expect(outcome[0].state).toBe('saved');
    expect(vi.mocked(putAssetAnalysisReview).mock.calls[0][0]).toEqual(vi.mocked(putAssetAnalysisReview).mock.calls[1][0]);
  });

  it('does not retry automatically when readback finds a newer correction', async () => {
    const prepared = await prepareAnalysisReviews([target()], { field: 'caption', value: '' });
    vi.mocked(putAssetAnalysisReview).mockRejectedValueOnce(new Error('interrupted'));
    const newer = details(); newer.review.generation = 4;
    vi.mocked(getAssetAnalysis).mockResolvedValue(newer);
    expect((await applyAnalysisReviews(prepared, 'csrf'))[0].state).toBe('conflict');
  });

  it('reports a definite validation rejection without offering to replay an invalid command', async () => {
    const prepared = await prepareAnalysisReviews([target()], { field: 'caption', value: '' });
    vi.mocked(putAssetAnalysisReview).mockRejectedValueOnce(new APIError('private validation detail', 400, 'invalid_analysis'));
    const outcome = await applyAnalysisReviews(prepared, 'csrf');
    expect(outcome[0].state).toBe('failed');
    await applyAnalysisReviews(outcome, 'csrf');
    expect(putAssetAnalysisReview).toHaveBeenCalledTimes(1);
    expect(JSON.stringify(outcome)).not.toContain('private validation detail');
  });

  it('stops unstarted work without changing the prepared commands', async () => {
    const prepared = await prepareAnalysisReviews([1, 2, 3].map(target), { field: 'caption', value: '' });
    const stopped = await applyAnalysisReviews(prepared, 'csrf', { shouldStop: () => true });
    expect(stopped.every((item) => item.state === 'stopped')).toBe(true);
    expect(prepared.every((item) => item.state === 'ready')).toBe(true);
    expect(putAssetAnalysisReview).not.toHaveBeenCalled();
  });
});
