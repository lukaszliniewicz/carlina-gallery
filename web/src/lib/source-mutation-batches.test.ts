import { describe, expect, it, vi } from 'vitest';

import {
  commandSourceMutationBatch,
  getSourceMutationBatch,
  isBatchItems,
  isSourceMutationBatchStatus,
  SourceMutationBatchError,
  sourceMutationBatchErrorMessage,
  startSourceMutationBatch,
  type SourceMutationBatchStatus
} from './source-mutation-batches';
import type { Fetcher } from './auth';

const assetID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const revisionID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const secondAssetID = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc';
const secondRevisionID = 'dddddddd-dddd-4ddd-8ddd-dddddddddddd';
const batchID = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee';

function status(overrides: Partial<SourceMutationBatchStatus> = {}): SourceMutationBatchStatus {
  return {
    batch_id: batchID,
    state: 'queued',
    generation: 1,
    total: 2,
    queued: 2,
    issued: 0,
    failed: 0,
    cancelled: 0,
    items: [
      { ordinal: 1, state: 'queued' },
      { ordinal: 2, state: 'queued' }
    ],
    ...overrides
  };
}

describe('source mutation batch client', () => {
  it('accepts only bounded, exact status projections and closed item codes', () => {
    expect(isSourceMutationBatchStatus(status())).toBe(true);
    expect(isSourceMutationBatchStatus({ ...status(), private_path: '/secret' })).toBe(false);
    expect(isSourceMutationBatchStatus({ ...status(), state: 'running' })).toBe(false);
    expect(isSourceMutationBatchStatus({ ...status(), items: [{ ordinal: 1, state: 'failed', code: 'worker_secret' }] })).toBe(false);
    expect(isSourceMutationBatchStatus({ ...status(), queued: 1 })).toBe(false);
    expect(isSourceMutationBatchStatus({ ...status(), items: [{ ordinal: 3, state: 'queued' }] })).toBe(false);
  });

  it('bounds and deduplicates the exact selected input without accepting private fields', () => {
    const input = [
      { asset_id: assetID, expected_revision_id: revisionID },
      { asset_id: secondAssetID, expected_revision_id: secondRevisionID }
    ];
    expect(isBatchItems(input)).toBe(true);
    expect(isBatchItems([{ ...input[0], source_path: '/secret' }])).toBe(false);
    expect(isBatchItems([input[0], input[0]])).toBe(false);
    expect(isBatchItems([{ asset_id: assetID.toUpperCase(), expected_revision_id: revisionID }])).toBe(false);
    expect(isBatchItems([])).toBe(false);
    expect(isBatchItems(Array.from({ length: 101 }, (_, index) => ({
      asset_id: `${String(index + 1).padStart(8, '0')}-aaaa-4aaa-8aaa-aaaaaaaaaaaa`,
      expected_revision_id: revisionID
    })))).toBe(false);
  });

  it('starts a batch with exact request shape, CSRF and generated idempotency', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(input).toBe('/api/v1/gallery/source-mutation/batches');
      expect(init?.method).toBe('POST');
      const headers = new Headers(init?.headers);
      expect(headers.get('X-CSRF-Token')).toBe('csrf');
      expect(headers.get('Idempotency-Key')).toMatch(/^source-mutation-batch\..{16,}$/);
      expect(JSON.parse(String(init?.body))).toEqual({ items: [{ asset_id: assetID, expected_revision_id: revisionID }] });
      return new Response(JSON.stringify(status({ total: 1, queued: 1, items: [{ ordinal: 1, state: 'queued' }] })), {
        headers: { 'Content-Type': 'application/json' }
      });
    });
    await expect(startSourceMutationBatch([{ asset_id: assetID, expected_revision_id: revisionID }], 'csrf', { fetcher }))
      .resolves.toMatchObject({ batch_id: batchID, total: 1 });
  });

  it('uses no-store status reads and exact generation-fenced cancel/retry commands', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      const url = String(input);
      if (init?.method === 'POST') {
        expect(url).toBe(`/api/v1/gallery/source-mutation/batches/${batchID}/commands`);
        const headers = new Headers(init.headers);
        expect(headers.get('X-CSRF-Token')).toBe('csrf');
        expect(headers.get('Idempotency-Key')).toBe('retry-key');
        expect(JSON.parse(String(init.body))).toEqual({ operation: 'retry', expected_generation: 3 });
      } else {
        expect(url).toBe(`/api/v1/gallery/source-mutation/batches/${batchID}`);
        expect(init?.cache).toBe('no-store');
      }
      return new Response(JSON.stringify(status({ state: 'completed', generation: 4, queued: 0, issued: 1, failed: 1, items: [
        { ordinal: 1, state: 'issued' },
        { ordinal: 2, state: 'failed', code: 'unavailable' }
      ] })), { headers: { 'Content-Type': 'application/json' } });
    });
    await expect(getSourceMutationBatch(batchID, fetcher)).resolves.toMatchObject({ state: 'completed' });
    await expect(commandSourceMutationBatch(batchID, 'retry', 3, 'csrf', { fetcher, idempotencyKey: 'retry-key' }))
      .resolves.toMatchObject({ generation: 4 });
  });

  it('aborts stale requests and maps errors to bounded browser text', async () => {
    const controller = new AbortController();
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(init?.signal).toBeDefined();
      controller.abort();
      throw new DOMException('aborted', 'AbortError');
    });
    await expect(getSourceMutationBatch(batchID, fetcher, controller.signal)).rejects.toThrow();
    expect(sourceMutationBatchErrorMessage(new SourceMutationBatchError(403, 'private_path'))).toContain('cannot move');
    expect(sourceMutationBatchErrorMessage(new Error('/private/originals/secret'))).not.toContain('/private');
  });
});
