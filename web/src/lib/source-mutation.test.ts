import { describe, expect, it, vi } from 'vitest';

import {
  getSourceMutationStatus,
  isSourceMutationFailureCode,
  sourceMutationFailureText,
  isSourceMutationHistoryEntry,
  isSourceMutationCommand,
  isSourceMutationStatus,
  sourceMutationErrorMessage,
  SourceMutationError,
  updateSourceMutation,
  type SourceMutationStatus
} from './source-mutation';
import type { Fetcher } from './auth';

const assetID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const revisionID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const libraryID = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc';
const mutationID = 'dddddddd-dddd-4ddd-8ddd-dddddddddddd';

function status(overrides: Partial<SourceMutationStatus> = {}): SourceMutationStatus {
  return {
    asset_id: assetID,
    current_revision_id: revisionID,
    library_id: libraryID,
    generation: 1,
    lifecycle_state: 'trash_pending',
    editable: true,
    allowed_operations: ['restore'],
    active_mutation: {
      mutation_id: mutationID,
      operation: 'trash',
      execution_generation: 1,
      created_at: '2026-08-21T10:00:00Z'
    },
    history: [{
      lifecycle_event_id: 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee',
      mutation_id: mutationID,
      operation: 'trash',
      transition: 'requested',
      state: 'trash_pending',
      created_at: '2026-08-21T10:00:00Z',
      created_by: 'Anna'
    }],
    ...overrides
  };
}

describe('source mutation client', () => {
  it('accepts only the safe status projection and rejects private fields or mismatched assets', () => {
    expect(isSourceMutationStatus(status(), assetID)).toBe(true);
    expect(isSourceMutationStatus({ ...status(), asset_id: libraryID }, assetID)).toBe(false);
    expect(isSourceMutationStatus({ ...status(), source_path: '/private/originals/x' }, assetID)).toBe(false);
    expect(isSourceMutationStatus({ ...status(), active_mutation: { ...status().active_mutation, blob_key: 'private-key' } }, assetID)).toBe(false);
    expect(isSourceMutationStatus({ ...status(), lifecycle_state: 'broken' }, assetID)).toBe(false);
  });

  it('accepts only the closed failure-code vocabulary', () => {
    const allowed = [
      'source.authority_lost', 'source.execution_failed', 'source.cancelled', 'source.refused', 'source.busy', 'source.outcome_unknown'
    ] as const;
    for (const failure_code of allowed) {
      const entry = { ...status().history[0], failure_code };
      expect(isSourceMutationFailureCode(failure_code)).toBe(true);
      expect(isSourceMutationHistoryEntry(entry)).toBe(true);
      expect(isSourceMutationStatus({ ...status(), history: [entry] }, assetID)).toBe(true);
    }
    for (const failure_code of ['source.unknown', '/private/path', 'worker:secret'] as const) {
      const entry = { ...status().history[0], failure_code };
      expect(isSourceMutationFailureCode(failure_code)).toBe(false);
      expect(isSourceMutationHistoryEntry(entry)).toBe(false);
      expect(isSourceMutationStatus({ ...status(), history: [entry] }, assetID)).toBe(false);
    }
  });

  it('says where the photo is after a failure, and why', () => {
    expect(sourceMutationFailureText('trash')).toBe('The photo was not moved to the trash and stays where it was.');
    expect(sourceMutationFailureText('restore', 'source.busy')).toContain('stays in the trash. The file was in use in Nextcloud.');
    expect(sourceMutationFailureText('trash', 'source.outcome_unknown')).toContain('once the next scan has found it');
  });

  it('requires exact commands and uses the public GET route', async () => {
    expect(isSourceMutationCommand({ expected_revision_id: revisionID, expected_generation: 0, operation: 'trash' })).toBe(true);
    expect(isSourceMutationCommand({ expected_revision_id: revisionID, expected_generation: 0, operation: 'trash', source_path: '/private' })).toBe(false);
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(status()), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getSourceMutationStatus(assetID, fetcher)).resolves.toMatchObject({ asset_id: assetID });
    expect(fetcher).toHaveBeenCalledWith(
      `/api/v1/gallery/assets/${assetID}/source-mutation`,
      expect.objectContaining({ credentials: 'same-origin', cache: 'no-store' })
    );
  });

  it('posts the exact command, CSRF authority, and generated idempotency header', async () => {
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      const headers = new Headers(init?.headers);
      expect(init?.method).toBe('POST');
      expect(headers.get('X-CSRF-Token')).toBe('csrf');
      expect(headers.get('Idempotency-Key')).toMatch(/^.{16,}$/);
      expect(JSON.parse(String(init?.body))).toEqual({ expected_revision_id: revisionID, expected_generation: 0, operation: 'trash' });
      return new Response(JSON.stringify(status({ generation: 1 })), { headers: { 'Content-Type': 'application/json' } });
    });
    await expect(updateSourceMutation(assetID, {
      expected_revision_id: revisionID,
      expected_generation: 0,
      operation: 'trash'
    }, 'csrf', { fetcher })).resolves.toMatchObject({ asset_id: assetID, lifecycle_state: 'trash_pending' });
    expect(fetcher).toHaveBeenCalledWith(
      `/api/v1/gallery/assets/${assetID}/source-mutation/commands`,
      expect.objectContaining({ credentials: 'same-origin', cache: 'no-store' })
    );
  });

  it('maps status codes to bounded browser messages without returning raw server detail', () => {
    expect(sourceMutationErrorMessage(new SourceMutationError(403, 'private_path'))).toContain('cannot change');
    expect(sourceMutationErrorMessage(new SourceMutationError(409, 'source_mutation_conflict'))).toContain('changed elsewhere');
    expect(sourceMutationErrorMessage(new Error('raw path /secret'))).not.toContain('/secret');
  });
});
