import { describe, expect, it, vi } from 'vitest';

import {
  CaptureDateCandidateBackfillError,
  captureDateCandidateBackfillErrorMessage,
  cancelCaptureDateCandidateBackfill,
  getCaptureDateCandidateBackfillStatus,
  retryCaptureDateCandidateBackfill,
  startCaptureDateCandidateBackfill,
  type Fetcher
} from './capture-date-candidate-backfill';

const libraryID = 'library/id';

const status = {
  generation: 4,
  cursor_epoch: 9,
  run: {
    status: 'publishing',
    examined: 100,
    eligible: 80,
    processed: 40,
    changed: 30,
    stale: 4,
    unchanged: 6,
    filename_appended: 20,
    source_appended: 10
  }
};

const backendStatus = {
  generation: status.generation,
  cursor_epoch: status.cursor_epoch,
  run: {
    state: status.run.status,
    progress: {
      state: status.run.status,
      examined: status.run.examined,
      frozen: status.run.eligible,
      processed: status.run.processed,
      changed: status.run.changed,
      stale: status.run.stale,
      unchanged: status.run.unchanged,
      filename_appended: status.run.filename_appended,
      source_appended: status.run.source_appended
    }
  }
};

function response(payload: unknown, statusCode = 200) {
  return new Response(JSON.stringify(payload), {
    status: statusCode,
    headers: { 'Content-Type': 'application/json' }
  });
}

describe('capture-date candidate backfill client', () => {
  it('uses the encoded status path and strictly projects the safe public counters', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(backendStatus));
    await expect(getCaptureDateCandidateBackfillStatus(libraryID, fetcher)).resolves.toEqual(status);
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/libraries/library%2Fid/capture-date-candidate-backfill',
      expect.objectContaining({ credentials: 'same-origin', headers: { Accept: 'application/json' } })
    );
  });

  it('normalizes the backend nested aggregate projection and cancellation state', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      response({
        generation: 4,
        cursor_epoch: 9,
        run: {
          state: 'cancel_requested',
          progress: {
            state: 'cancel_requested',
            examined: 100,
            frozen: 80,
            processed: 40,
            changed: 30,
            stale: 4,
            unchanged: 6,
            filename_appended: 20,
            source_appended: 10
          }
        }
      })
    );
    await expect(getCaptureDateCandidateBackfillStatus(libraryID, fetcher)).resolves.toMatchObject({
      cursor_epoch: 9,
      run: { status: 'cancelling', examined: 100, eligible: 80, processed: 40 }
    });
  });

  it('requires the freeze-scanned examined counter and fences frozen eligibility to it', async () => {
    const backendRun = {
      state: 'freezing',
      progress: {
        state: 'freezing',
        examined: 10,
        frozen: 8,
        processed: 0,
        changed: 0,
        stale: 0,
        unchanged: 0,
        filename_appended: 0,
        source_appended: 0
      }
    };
    const invalid = (progress: Record<string, unknown>) => async () =>
      response({ generation: 4, cursor_epoch: 9, run: { state: 'freezing', progress } });
    await expect(
      getCaptureDateCandidateBackfillStatus(libraryID, invalid({ ...backendRun.progress, examined: undefined }))
    ).rejects.toBeInstanceOf(CaptureDateCandidateBackfillError);
    await expect(
      getCaptureDateCandidateBackfillStatus(libraryID, invalid({ ...backendRun.progress, examined: 7 }))
    ).rejects.toBeInstanceOf(CaptureDateCandidateBackfillError);
  });

  it('sends JSON CAS bodies, CSRF and one supplied idempotency key for each action', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(backendStatus));

    await startCaptureDateCandidateBackfill(libraryID, 4, 'csrf-start', fetcher, 'start-key-123');
    await cancelCaptureDateCandidateBackfill(libraryID, 4, 'csrf-cancel', fetcher, 'cancel-key-123');
    await retryCaptureDateCandidateBackfill(libraryID, 4, 'csrf-retry', fetcher, 'retry-key-123');

    expect(vi.mocked(fetcher)).toHaveBeenCalledTimes(3);
    for (const [index, action] of ['start', 'cancel', 'retry'].entries()) {
      const [url, init] = vi.mocked(fetcher).mock.calls[index];
      expect(url).toBe(`/api/v1/libraries/library%2Fid/capture-date-candidate-backfill/${action}`);
      expect(init).toEqual(
        expect.objectContaining({
          method: 'POST',
          headers: expect.objectContaining({
            Accept: 'application/json',
            'Content-Type': 'application/json',
            'X-CSRF-Token': ['csrf-start', 'csrf-cancel', 'csrf-retry'][index],
            'Idempotency-Key': ['start-key-123', 'cancel-key-123', 'retry-key-123'][index]
          }),
          body: JSON.stringify({ expected_generation: 4 })
        })
      );
    }
  });

  it('rejects expanded, null, unsafe, and inconsistent response shapes', async () => {
    const invalid = (payload: unknown) => async () => response(payload);
    await expect(
      getCaptureDateCandidateBackfillStatus(libraryID, invalid({ ...backendStatus, private_path: '/srv/photos' }))
    ).rejects.toBeInstanceOf(CaptureDateCandidateBackfillError);
    await expect(
      getCaptureDateCandidateBackfillStatus(libraryID, invalid({ ...backendStatus, run: null }))
    ).rejects.toBeInstanceOf(CaptureDateCandidateBackfillError);
    await expect(
      getCaptureDateCandidateBackfillStatus(
        libraryID,
        invalid({
          ...backendStatus,
          run: {
            ...backendStatus.run,
            progress: { ...backendStatus.run.progress, changed: 41 }
          }
        })
      )
    ).rejects.toBeInstanceOf(CaptureDateCandidateBackfillError);
    await expect(
      getCaptureDateCandidateBackfillStatus(
        libraryID,
        invalid({
          ...backendStatus,
          run: {
            ...backendStatus.run,
            progress: { ...backendStatus.run.progress, processed: 81 }
          }
        })
      )
    ).rejects.toBeInstanceOf(CaptureDateCandidateBackfillError);
  });

  it('accepts both immutable candidate facts appended for one changed revision', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      response({
        generation: 1,
        cursor_epoch: 1,
        run: {
          state: 'completed',
          progress: {
            state: 'completed',
            examined: 1,
            frozen: 1,
            processed: 1,
            changed: 1,
            stale: 0,
            unchanged: 0,
            filename_appended: 1,
            source_appended: 1
          }
        }
      })
    );

    await expect(getCaptureDateCandidateBackfillStatus(libraryID, fetcher)).resolves.toMatchObject({
      run: { changed: 1, filename_appended: 1, source_appended: 1 }
    });
  });

  it('redacts server details and validates generations and idempotency keys', async () => {
    const failure: Fetcher = vi.fn(async () =>
      response({ error: { code: 'capture_date_candidate_backfill_conflict', message: 'host path /private/photos' } }, 409)
    );
    const error = await getCaptureDateCandidateBackfillStatus(libraryID, failure).catch((value) => value);
    expect(error).toBeInstanceOf(CaptureDateCandidateBackfillError);
    expect(String(error)).not.toContain('/private/photos');
    expect(captureDateCandidateBackfillErrorMessage(error)).toContain('reloaded');

    await expect(startCaptureDateCandidateBackfill(libraryID, -1, 'csrf', failure, 'start-key-123')).rejects.toThrow(
      'could not be completed'
    );
    await expect(startCaptureDateCandidateBackfill(libraryID, 1, 'csrf', failure, 'bad key')).rejects.toThrow(
      'could not be completed'
    );
  });
});
