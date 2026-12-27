import { describe, expect, it, vi } from 'vitest';

import { APIError, type Fetcher } from './auth';
import {
  cancelLibraryDerivativePreparation,
  getLibraryDerivativePreparation,
  getLibraryDerivativePreparationMeasurements,
  isLibraryDerivativePreparationActive,
  isLibraryDerivativePreparationExecutionActive,
  isLibraryDerivativePreparationReadinessActive,
  libraryDerivativePreparationErrorMessage,
  libraryDerivativePreparationReadinessLabel,
  libraryDerivativePreparationMeasurementsErrorMessage,
  retryLibraryDerivativePreparation,
  shouldPollLibraryDerivativePreparation,
  startLibraryDerivativePreparation
} from './library-derivative-preparation';

const libraryID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const progress = {
  examined: 10,
  frozen: 9,
  processed: 6,
  scheduled: 4,
  already_ready: 1,
  stale: 1,
  ineligible: 1
};
const status = {
  generation: 4,
  run: {
    state: 'scheduling' as const,
    progress,
    execution: {
      state: 'clean' as const,
      queued: 1,
      running: 1,
      partial: 1,
      completed: 1,
      failed: 0,
      superseded: 0
    }
  }
};
const observedMeasurements = {
  state: 'observed' as const,
  completed_operations: 2,
  failed_operations: 1,
  published_output_bytes: '900719925474099300000000',
  queue_wait: { samples: 2, p50_ms: 4, p95_ms: 12 },
  worker_elapsed: { samples: 2, p50_ms: 18, p95_ms: 40 }
};

function response(value: unknown, statusCode = 200) {
  return new Response(JSON.stringify(value), {
    status: statusCode,
    headers: { 'Content-Type': 'application/json' }
  });
}

describe('library derivative preparation client', () => {
  const readiness = {
    state: 'clean' as const,
    phase: 'preparing' as const,
    cohort_closed: true,
    total: 9,
    initial_ready: 4,
    final_ready: 2,
    pending: 5,
    failed: 1,
    stale: 1
  };

  it.each(['single_preview_quick', 'single_preview_direct'] as const)('captures the opt-in %s approach only when starting', async (mode) => {
    const payload = { ...status, run: { ...status.run, readiness, preparation: { plan_version: 2, mode, initial_pass_complete: false } } };
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(JSON.parse(String(init?.body))).toEqual({ expected_generation: 4, preparation_mode: mode });
      return response(payload);
    });
    const result = await startLibraryDerivativePreparation(libraryID, 4, 'csrf', { fetcher, preparationMode: mode });
    expect(result.run?.preparation).toEqual(payload.run.preparation);
  });

  it('preserves the default request body and reads a persisted completed initial pass', async () => {
    const preparation = { plan_version: 2, mode: 'single_preview_direct', initial_pass_complete: true };
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(JSON.parse(String(init?.body))).toEqual({ expected_generation: 4 });
      return response({ ...status, run: { ...status.run, readiness, preparation } });
    });
    const result = await startLibraryDerivativePreparation(libraryID, 4, 'csrf', { fetcher, preparationMode: 'policy' });
    expect(result.run?.preparation?.initial_pass_complete).toBe(true);
    // The latch records a past initial pass; later readiness loss does not erase it.
    expect(result.run?.readiness?.initial_ready).toBe(4);
  });

  it('rejects malformed or private preparation options', async () => {
    const valid = { plan_version: 2, mode: 'single_preview_quick', initial_pass_complete: false };
    for (const preparation of [null, {}, { ...valid, plan_version: 1 }, { ...valid, mode: 'policy' },
      { ...valid, mode: 'unknown' }, { ...valid, initial_pass_complete: 1 }, { ...valid, source_path: '/private' }]) {
      await expect(getLibraryDerivativePreparation(libraryID, async () => response({ ...status, run: { ...status.run, readiness, preparation } })))
        .rejects.toMatchObject({ code: 'invalid_derivative_preparation_status' });
    }
    await expect(getLibraryDerivativePreparation(libraryID, async () => response({ ...status, run: { ...status.run, preparation: valid } })))
      .rejects.toMatchObject({ code: 'invalid_derivative_preparation_status' });
  });

  it('keeps published readiness separate from completed scheduling and rendering', async () => {
    const payload = { ...status, run: { ...status.run, state: 'completed' as const, progress: { ...progress, processed: 9, already_ready: 4 }, readiness } };
    const result = await getLibraryDerivativePreparation(libraryID, async () => response(payload));
    expect(result.run?.readiness).toEqual(readiness);
    expect(isLibraryDerivativePreparationActive(result.run)).toBe(false);
    expect(isLibraryDerivativePreparationReadinessActive(result.run?.readiness)).toBe(true);
    expect(shouldPollLibraryDerivativePreparation(result)).toBe(true);
  });

  it('withholds readiness counts while refreshing without losing captured cohort size', async () => {
    const refreshing = { ...readiness, state: 'refreshing', initial_ready: 0, final_ready: 0, pending: 0, failed: 0, stale: 0 };
    const result = await getLibraryDerivativePreparation(libraryID, async () => response({ ...status, run: { ...status.run, readiness: refreshing } }));
    expect(result.run?.readiness).toEqual(refreshing);
    expect(libraryDerivativePreparationReadinessLabel(result.run!.readiness!)).toContain('Counts will return');
  });

  it('rejects inconsistent, private or incomplete photo-readiness data', async () => {
    const invalid = [
      null,
      { ...readiness, total: 8 },
      { ...readiness, initial_ready: 1 },
      { ...readiness, pending: 4 },
      { ...readiness, phase: 'invented' },
      { ...readiness, cohort_closed: 'yes' },
      { ...readiness, source_path: '/synthetic/private' },
      { ...readiness, state: 'refreshing' },
      { ...readiness, phase: 'completed', pending: 0, failed: 0, stale: 0 },
      { ...readiness, phase: 'completed_with_issues', final_ready: 9, initial_ready: 9, pending: 0, failed: 0, stale: 0 },
      { ...readiness, phase: 'completed', cohort_closed: false, initial_ready: 9, final_ready: 9, pending: 0, failed: 0, stale: 0 },
      { ...readiness, failed: undefined }
    ];
    for (const next of invalid) {
      await expect(getLibraryDerivativePreparation(libraryID, async () => response({ ...status, run: { ...status.run, readiness: next } }))).rejects.toMatchObject({ code: 'invalid_derivative_preparation_status' });
    }
  });

  it('finishes a captured cohort with accounted failures and stops active-readiness polling', () => {
    const completed = { ...readiness, phase: 'completed_with_issues' as const, initial_ready: 8, final_ready: 7, pending: 0 };
    expect(isLibraryDerivativePreparationReadinessActive(completed)).toBe(false);
    expect(libraryDerivativePreparationReadinessLabel(completed)).toContain('needing attention');
    expect(libraryDerivativePreparationReadinessLabel({ ...completed, phase: 'cancelled' })).toContain('Work already issued may finish');
  });

  it('requests only the safe aggregate status projection', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(String(input)).toBe(`/api/v1/libraries/${libraryID}/derivative-preparation`);
      expect(init?.cache).toBe('no-store');
      expect(init?.credentials).toBe('same-origin');
      expect(init?.headers).toEqual({ Accept: 'application/json' });
      return response(status);
    });
    await expect(getLibraryDerivativePreparation(libraryID, fetcher)).resolves.toEqual(status);
    expect(isLibraryDerivativePreparationActive(status.run)).toBe(true);
  });

  it('loads exact no-store observed measurements without converting decimal bytes', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(String(input)).toBe(`/api/v1/libraries/${libraryID}/derivative-preparation/measurements`);
      expect(init?.cache).toBe('no-store');
      expect(init?.credentials).toBe('same-origin');
      expect(init?.headers).toEqual({ Accept: 'application/json' });
      return response(observedMeasurements);
    });
    await expect(getLibraryDerivativePreparationMeasurements(libraryID, fetcher)).resolves.toEqual(observedMeasurements);
  });

  it('accepts unavailable measurements with failures but no completed evidence', async () => {
    await expect(getLibraryDerivativePreparationMeasurements(libraryID, async () => response({
      state: 'unavailable',
      completed_operations: 0,
      failed_operations: 3,
      published_output_bytes: '0'
    }))).resolves.toEqual({
      state: 'unavailable',
      completed_operations: 0,
      failed_operations: 3,
      published_output_bytes: '0'
    });
  });

  it('rejects malformed measurement states, private keys, bytes, and distributions', async () => {
    const invalidPayloads = [
      { ...observedMeasurements, private_id: 'secret' },
      { ...observedMeasurements, published_output_bytes: '0009' },
      { ...observedMeasurements, published_output_bytes: 9 },
      { ...observedMeasurements, completed_operations: 0 },
      { ...observedMeasurements, queue_wait: { ...observedMeasurements.queue_wait, samples: 1 } },
      { ...observedMeasurements, worker_elapsed: { ...observedMeasurements.worker_elapsed, p50_ms: 41 } },
      { ...observedMeasurements, queue_wait: { ...observedMeasurements.queue_wait, p95_ms: Number.MAX_SAFE_INTEGER + 1 } },
      { state: 'unavailable', completed_operations: 0, failed_operations: 0, published_output_bytes: '0', queue_wait: { samples: 0, p50_ms: 0, p95_ms: 0 } },
      { state: 'unavailable', completed_operations: 1, failed_operations: 0, published_output_bytes: '0' },
      { state: 'unavailable', completed_operations: 0, failed_operations: 0, published_output_bytes: '1' },
      { ...observedMeasurements, state: 'future' }
    ];
    for (const payload of invalidPayloads) {
      await expect(getLibraryDerivativePreparationMeasurements(libraryID, async () => response(payload))).rejects.toMatchObject({
        code: 'invalid_derivative_preparation_measurements'
      });
    }
    await expect(getLibraryDerivativePreparationMeasurements(libraryID.toUpperCase(), async () => response(observedMeasurements))).rejects.toMatchObject({
      code: 'invalid_library_id'
    });
  });

  it('allows the server to omit execution activity when no work was scheduled', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({
      generation: 4,
      run: {
        state: 'completed',
        progress: { ...progress, scheduled: 0, processed: 2, already_ready: 1, stale: 1 },
      }
    }));
    const result = await getLibraryDerivativePreparation(libraryID, fetcher);
    expect(result.run?.execution).toBeUndefined();
    expect(isLibraryDerivativePreparationExecutionActive(result.run?.execution)).toBe(false);
  });

  it('requires execution to be omitted when no work was scheduled', async () => {
    await expect(getLibraryDerivativePreparation(libraryID, async () => response({
      generation: 4,
      run: {
        state: 'completed',
        progress: { ...progress, scheduled: 0, processed: 2, already_ready: 1, stale: 1 },
        execution: { state: 'clean', queued: 0, running: 0, partial: 0, completed: 0, failed: 0, superseded: 0 }
      }
    }))).rejects.toMatchObject({ code: 'invalid_derivative_preparation_status' });
  });

  it('keeps bounded polling alive for rendering activity and stops at terminal execution', () => {
    vi.useFakeTimers();
    try {
      const poll = vi.fn();
      const executionActive = {
        ...status,
        run: { ...status.run, state: 'completed' as const }
      };
      if (shouldPollLibraryDerivativePreparation(executionActive)) setTimeout(poll, 2000);
      vi.advanceTimersByTime(1999);
      expect(poll).not.toHaveBeenCalled();
      vi.advanceTimersByTime(1);
      expect(poll).toHaveBeenCalledTimes(1);
      const refreshing = {
        ...executionActive,
        run: {
          ...executionActive.run,
          execution: { state: 'refreshing' as const, queued: 0, running: 0, partial: 0, completed: 0, failed: 0, superseded: 0 }
        }
      };
      expect(shouldPollLibraryDerivativePreparation(refreshing)).toBe(true);
      const terminal = {
        ...executionActive,
        run: {
          ...executionActive.run,
          execution: { state: 'clean' as const, queued: 0, running: 0, partial: 0, completed: 4, failed: 0, superseded: 0 }
        }
      };
      expect(shouldPollLibraryDerivativePreparation(terminal)).toBe(false);
      if (shouldPollLibraryDerivativePreparation(terminal)) setTimeout(poll, 2000);
      vi.advanceTimersByTime(2000);
      expect(poll).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('posts exact CAS input and caller-held idempotency keys for every command', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(String(input)).toBe(`/api/v1/libraries/${libraryID}/derivative-preparation/start`);
      expect(init?.method).toBe('POST');
      expect(init?.cache).toBe('no-store');
      expect(init?.body).toBe(JSON.stringify({ expected_generation: 4 }));
      expect(init?.headers).toEqual({
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': 'csrf-token',
        'Idempotency-Key': 'preparation-test-key'
      });
      return response(status);
    });
    await expect(startLibraryDerivativePreparation(libraryID, 4, 'csrf-token', {
      fetcher,
      idempotencyKey: 'preparation-test-key'
    })).resolves.toEqual(status);
  });

  it('keeps a command key reusable after an ambiguous response failure', async () => {
    let attempts = 0;
    const keys: unknown[] = [];
    const fetcher: Fetcher = async (_input, init) => {
      attempts += 1;
      keys.push((init?.headers as Record<string, string>)['Idempotency-Key']);
      if (attempts === 1) throw new TypeError('response lost');
      return response(status);
    };
    const options = { fetcher, idempotencyKey: 'stable-preparation-key' };
    await expect(startLibraryDerivativePreparation(libraryID, 4, 'csrf-token', options)).rejects.toThrow('response lost');
    await expect(startLibraryDerivativePreparation(libraryID, 4, 'csrf-token', options)).resolves.toEqual(status);
    expect(keys).toEqual(['stable-preparation-key', 'stable-preparation-key']);
  });

  it('supports cancellation and retry through their dedicated endpoints', async () => {
    const fetcher: Fetcher = vi.fn(async (input) => {
      expect(String(input)).toMatch(/derivative-preparation\/(cancel|retry)$/);
      return response({ generation: 5 });
    });
    await expect(cancelLibraryDerivativePreparation(libraryID, 4, 'csrf-token', {
      fetcher,
      idempotencyKey: 'cancel-preparation-key'
    })).resolves.toEqual({ generation: 5 });
    await expect(retryLibraryDerivativePreparation(libraryID, 5, 'csrf-token', {
      fetcher,
      idempotencyKey: 'retry-preparation-key'
    })).resolves.toEqual({ generation: 5 });
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it('rejects private fields, null runs, invalid counts, and malformed identifiers', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({ ...status, private_id: 'secret' }));
    await expect(getLibraryDerivativePreparation(libraryID, fetcher)).rejects.toMatchObject({
      code: 'invalid_derivative_preparation_status'
    });
    const nullRunFetcher: Fetcher = vi.fn(async () => response({ generation: 4, run: null }));
    await expect(getLibraryDerivativePreparation(libraryID, nullRunFetcher)).rejects.toMatchObject({
      code: 'invalid_derivative_preparation_status'
    });
    const invalidCountFetcher: Fetcher = vi.fn(async () => response({
      generation: 4,
      run: { state: 'scheduling', progress: { ...progress, processed: 4 } }
    }));
    await expect(getLibraryDerivativePreparation(libraryID, invalidCountFetcher)).rejects.toMatchObject({
      code: 'invalid_derivative_preparation_status'
    });
    const invalidFreezeCountFetcher: Fetcher = vi.fn(async () => response({
      generation: 4,
      run: { state: 'freezing', progress: { ...progress, frozen: 8 } }
    }));
    await expect(getLibraryDerivativePreparation(libraryID, invalidFreezeCountFetcher)).rejects.toMatchObject({
      code: 'invalid_derivative_preparation_status'
    });
    const missingExecutionFetcher: Fetcher = vi.fn(async () => response({
      generation: 4,
      run: { state: 'completed', progress }
    }));
    await expect(getLibraryDerivativePreparation(libraryID, missingExecutionFetcher)).rejects.toMatchObject({
      code: 'invalid_derivative_preparation_status'
    });
    const malformedExecutionFetcher: Fetcher = vi.fn(async () => response({
      generation: 4,
      run: { state: 'completed', progress, execution: { ...status.run.execution, private_id: 'secret' } }
    }));
    await expect(getLibraryDerivativePreparation(libraryID, malformedExecutionFetcher)).rejects.toMatchObject({
      code: 'invalid_derivative_preparation_status'
    });
    const mismatchedExecutionFetcher: Fetcher = vi.fn(async () => response({
      generation: 4,
      run: { state: 'completed', progress, execution: { ...status.run.execution, completed: 2 } }
    }));
    await expect(getLibraryDerivativePreparation(libraryID, mismatchedExecutionFetcher)).rejects.toMatchObject({
      code: 'invalid_derivative_preparation_status'
    });
    const unknownExecutionStateFetcher: Fetcher = vi.fn(async () => response({
      generation: 4,
      run: { state: 'completed', progress, execution: { ...status.run.execution, state: 'stale' } }
    }));
    await expect(getLibraryDerivativePreparation(libraryID, unknownExecutionStateFetcher)).rejects.toMatchObject({
      code: 'invalid_derivative_preparation_status'
    });
    await expect(getLibraryDerivativePreparation(libraryID.toUpperCase(), fetcher)).rejects.toMatchObject({
      code: 'invalid_library_id'
    });
  });

  it('keeps unavailable errors opaque', () => {
    expect(libraryDerivativePreparationErrorMessage(new APIError('private', 503, 'derivative_preparation_unavailable'))).toContain('temporarily unavailable');
    expect(libraryDerivativePreparationErrorMessage(new APIError('private', 500, 'private_path_leaked'))).not.toContain('private');
    expect(libraryDerivativePreparationMeasurementsErrorMessage(new APIError('private', 503, 'derivative_preparation_measurements_unavailable'))).toContain('temporarily unavailable');
    expect(libraryDerivativePreparationMeasurementsErrorMessage(new APIError('private', 500, 'private_path_leaked'))).not.toContain('private');
  });
});
