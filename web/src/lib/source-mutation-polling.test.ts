import { describe, expect, it, vi } from 'vitest';

import {
  pollSourceMutationStatuses,
  type SourceMutationPollOptions
} from './source-mutation-polling';
import { isSourceMutationStatus, type SourceMutationStatus } from './source-mutation';

const assetID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const revisionID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const libraryID = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc';
const mutationID = 'dddddddd-dddd-4ddd-8ddd-dddddddddddd';

function pending(): SourceMutationStatus {
  return {
    asset_id: assetID,
    current_revision_id: revisionID,
    library_id: libraryID,
    generation: 1,
    lifecycle_state: 'trash_pending',
    editable: true,
    allowed_operations: [],
    active_mutation: { mutation_id: mutationID, operation: 'trash', execution_generation: 1, created_at: '2026-08-21T10:00:00Z' },
    history: [{
      lifecycle_event_id: 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee',
      mutation_id: mutationID,
      operation: 'trash',
      transition: 'requested',
      state: 'trash_pending',
      created_at: '2026-08-21T10:00:00Z',
      created_by: 'Reviewer'
    }]
  };
}

function terminal(state: 'active' | 'trashed', transition = 'completed'): SourceMutationStatus {
  const base = pending();
  return {
    ...base,
    generation: 2,
    lifecycle_state: state,
    allowed_operations: state === 'active' ? ['trash'] : ['restore'],
    active_mutation: null,
    history: [{ ...base.history[0], transition, state }]
  };
}

describe('source mutation polling', () => {
  it('observes pending then terminal state with bounded delays', async () => {
    const statuses = [pending(), terminal('trashed')];
    const seen: string[] = [];
    const options: SourceMutationPollOptions = {
      delays: [1, 1],
      wait: vi.fn(async () => {}),
      fetchStatus: vi.fn(async () => statuses.shift()!),
      onStatus: (status) => seen.push(status.lifecycle_state)
    };
    await expect(pollSourceMutationStatuses(assetID, new AbortController().signal, options)).resolves.toEqual({ kind: 'terminal', status: expect.objectContaining({ lifecycle_state: 'trashed' }) });
    expect(seen).toEqual(['trash_pending', 'trashed']);
  });

  it('reports safe rollback terminal states for every allowed failure class', async () => {
    for (const failure_code of ['source.authority_lost', 'source.execution_failed', 'source.cancelled'] as const) {
      const rollback = terminal('active', 'failed');
      rollback.history[0].failure_code = failure_code;
      expect(isSourceMutationStatus(rollback, assetID)).toBe(true);
      const result = await pollSourceMutationStatuses(assetID, new AbortController().signal, {
        delays: [1],
        wait: vi.fn(async () => {}),
        fetchStatus: vi.fn(async () => rollback)
      });
      expect(result).toMatchObject({ kind: 'terminal', status: { lifecycle_state: 'active' } });
      expect(JSON.stringify(result)).not.toContain('/private');
    }
  });

  it('rejects unknown or private failure classes before the polling UI can consume them', () => {
    for (const failure_code of ['source.unknown', '/private/path', 'worker:secret'] as const) {
      const rollback = terminal('active', 'failed');
      rollback.history[0].failure_code = failure_code;
      expect(isSourceMutationStatus(rollback, assetID)).toBe(false);
    }
  });

  it('stops immediately when selection/close aborts the controller', async () => {
    const controller = new AbortController();
    const fetchStatus = vi.fn();
    const result = await pollSourceMutationStatuses(assetID, controller.signal, {
      delays: [1],
      wait: vi.fn(async () => controller.abort()),
      fetchStatus
    });
    expect(result).toEqual({ kind: 'aborted' });
    expect(fetchStatus).not.toHaveBeenCalled();
  });

  it('returns timeout after the bounded pending sequence for manual reload', async () => {
    const fetchStatus = vi.fn(async () => pending());
    const result = await pollSourceMutationStatuses(assetID, new AbortController().signal, {
      delays: [1, 1],
      deadlineMS: 1_000,
      wait: vi.fn(async () => {}),
      fetchStatus
    });
    expect(result).toEqual({ kind: 'timeout' });
    expect(fetchStatus).toHaveBeenCalledTimes(2);
  });
});
