import { describe, expect, it, vi } from 'vitest';

import {
  CaptureDateCorrectionError,
  captureDateCorrectionErrorMessage,
  formatUTCOffset,
  getCaptureDateCorrection,
  isCaptureDateCorrection,
  isCaptureDateCorrectionStatus,
  isCaptureDateCorrectionConflict,
  isCaptureDateCorrectionCommand,
  parseUTCOffset,
  updateCaptureDateCorrection,
  type Fetcher
} from './capture-date-correction';

const assetID = '00000000-0000-4000-8000-000000000001';
const revisionID = '00000000-0000-4000-8000-000000000002';
const correctionID = '00000000-0000-4000-8000-000000000003';
const status = {
  asset_id: assetID,
  revision_id: revisionID,
  generation: 2,
  active: {
    correction_revision_id: correctionID,
    generation: 2,
    operation: 'restore',
    observed_revision_id: revisionID,
    created_at: '2026-08-20T10:00:00Z',
    created_by: 'Carlina reviewer',
    captured_local: '2026-08-04T13:00:00',
    captured_at: '2026-08-04T11:00:00Z',
    offset_minutes: 120
  },
  history: [
    {
      correction_revision_id: correctionID,
      generation: 2,
      operation: 'restore',
      observed_revision_id: revisionID,
      created_at: '2026-08-20T10:00:00Z',
      created_by: 'Carlina reviewer',
      captured_local: '2026-08-04T13:00:00',
      captured_at: '2026-08-04T11:00:00Z',
      offset_minutes: 120
    },
    {
      correction_revision_id: '00000000-0000-4000-8000-000000000004',
      generation: 1,
      operation: 'clear',
      observed_revision_id: revisionID,
      created_at: '2026-08-19T10:00:00Z',
      created_by: 'Carlina reviewer'
    }
  ]
};

function response(payload: unknown, statusCode = 200) {
  return new Response(JSON.stringify(payload), {
    status: statusCode,
    headers: { 'Content-Type': 'application/json' }
  });
}

describe('capture-date correction client', () => {
  it('strictly validates safe status and history shapes', () => {
    expect(isCaptureDateCorrectionStatus(status, assetID)).toBe(true);
    expect(isCaptureDateCorrection(status.active)).toBe(true);
    expect(isCaptureDateCorrectionStatus({ ...status, private_path: '/srv/photos' }, assetID)).toBe(false);
    expect(isCaptureDateCorrectionStatus({ ...status, history: Array.from({ length: 51 }, () => status.history[0]) }, assetID)).toBe(false);
    expect(isCaptureDateCorrectionStatus({ ...status, active: { ...status.active, operation: 'other' } }, assetID)).toBe(false);
  });

  it('requires correction fields for set/restore and none for clear', () => {
    expect(isCaptureDateCorrection({ ...status.active, operation: 'set' })).toBe(true);
    expect(isCaptureDateCorrection({ ...status.active, operation: 'clear', captured_local: undefined })).toBe(false);
    expect(isCaptureDateCorrection({ ...status.active, operation: 'clear' })).toBe(false);
    expect(isCaptureDateCorrectionCommand({ revision_id: revisionID, expected_generation: 0, operation: 'clear' })).toBe(true);
    expect(isCaptureDateCorrectionCommand({ revision_id: revisionID, expected_generation: 1, operation: 'set', captured_local: '2026-02-29T12:00:00', offset_minutes: 60 })).toBe(false);
  });

  it('parses explicit UTC offsets without consulting the browser timezone', () => {
    expect(parseUTCOffset('+02:00')).toBe(120);
    expect(parseUTCOffset('-05:30')).toBe(-330);
    expect(parseUTCOffset('+14:01')).toBeNull();
    expect(parseUTCOffset('2026-08-04T13:00')).toBeNull();
    expect(formatUTCOffset(-330)).toBe('-05:30');
  });

  it('sends the exact status request and discards unknown response fields', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(status));
    await expect(getCaptureDateCorrection(assetID, fetcher)).resolves.toEqual(status);
    expect(fetcher).toHaveBeenCalledWith(
      `/api/v1/gallery/assets/${assetID}/capture-date-correction`,
      expect.objectContaining({ credentials: 'same-origin', cache: 'no-store', headers: { Accept: 'application/json' } })
    );
  });

  it('sends CSRF, idempotency, revision and generation fences on every mutation', async () => {
    const fetcher: Fetcher = vi.fn(async () => response(status));
    await updateCaptureDateCorrection(
      assetID,
      { revision_id: revisionID, expected_generation: 2, operation: 'set', captured_local: '2026-08-04T13:00:00', offset_minutes: 120 },
      'csrf-token',
      fetcher,
      undefined,
      'request-key'
    );
    const [, init] = vi.mocked(fetcher).mock.calls[0];
    expect(init).toEqual(expect.objectContaining({
      method: 'PUT',
      headers: expect.objectContaining({
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': 'csrf-token',
        'Idempotency-Key': 'request-key'
      }),
      body: JSON.stringify({ revision_id: revisionID, expected_generation: 2, operation: 'set', captured_local: '2026-08-04T13:00:00', offset_minutes: 120 })
    }));
  });

  it('redacts server messages and identifies CAS conflicts', async () => {
    const fetcher: Fetcher = vi.fn(async () => response({ error: { code: 'capture_date_correction_conflict', message: 'private database detail' } }, 409));
    const error = await getCaptureDateCorrection(assetID, fetcher).catch((value) => value);
    expect(error).toBeInstanceOf(CaptureDateCorrectionError);
    expect(isCaptureDateCorrectionConflict(error)).toBe(true);
    expect(String(error)).not.toContain('private database detail');
    expect(captureDateCorrectionErrorMessage(error)).toContain('changed');
  });

  it('aborts stale status loads through the caller signal', async () => {
    const signalController = new AbortController();
    let seenSignal: AbortSignal | undefined;
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      seenSignal = init?.signal as AbortSignal;
      return await new Promise<Response>((resolve) => {
        init?.signal?.addEventListener('abort', () => resolve(response(status)), { once: true });
      });
    });
    const pending = getCaptureDateCorrection(assetID, fetcher, signalController.signal);
    signalController.abort();
    await pending.catch(() => undefined);
    expect(seenSignal?.aborted).toBe(true);
  });
});
