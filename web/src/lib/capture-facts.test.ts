import { describe, expect, it } from 'vitest';

import { formatCaptureMetadata, formatLocalCameraTimestamp } from './capture-facts';
import type { TimelineItem } from './gallery';

const item = {
  asset_id: '00000000-0000-4000-8000-000000000001',
  revision_id: '00000000-0000-4000-8000-000000000002',
  library_id: '00000000-0000-4000-8000-000000000003',
  library_name: 'Carlina',
  filename: 'camera.jpg',
  width: 1200,
  height: 800,
  created_at: '2026-08-04T12:00:00Z',
  date_basis: 'import_fallback' as const,
  focal_x: 0.5,
  focal_y: 0.5,
  derivatives: []
} satisfies Omit<TimelineItem, 'captured_at' | 'captured_local' | 'capture_provenance'>;

describe('capture fact presentation', () => {
  it('shows unresolved camera time as an exact wall timestamp without UTC conversion', () => {
    const unresolved: TimelineItem = {
      ...item,
      captured_local: '2026-08-04T11:07:09.125',
      capture_provenance: 'exif_local_unresolved'
    };

    expect(formatCaptureMetadata(unresolved)).toBe('Captured 2026-08-04 11:07:09.125 · timezone unknown');
    expect(formatLocalCameraTimestamp('2026-08-04T11:07:09')).toBe('2026-08-04 11:07:09');
  });

  it('keeps resolved capture labels and marks legacy resolution compactly', () => {
    const resolved: TimelineItem = {
      ...item,
      captured_at: '2026-08-04T11:07:09Z',
      captured_local: '2026-08-04T13:07:09',
      capture_provenance: 'exif_offset',
      date_basis: 'capture'
    };
    const legacy: TimelineItem = { ...resolved, capture_provenance: 'legacy_resolved' };

    expect(formatCaptureMetadata(resolved)).toMatch(/^Captured /);
    expect(formatCaptureMetadata(resolved)).not.toContain('timezone unknown');
    expect(formatCaptureMetadata(legacy)).toMatch(/^Captured .* · legacy date$/);
  });

  it('identifies a resolved source-modified fallback instead of claiming camera capture', () => {
    // v3 selects only the winning date: unresolved EXIF is not also projected.
    const sourceModified: TimelineItem = {
      ...item,
      captured_at: '2026-10-03T12:00:00Z',
      capture_provenance: 'source_modified',
      date_basis: 'capture'
    };
    expect(formatCaptureMetadata(sourceModified)).toMatch(/^Source modified /);
    expect(formatCaptureMetadata(sourceModified)).not.toContain('Captured');
    expect(formatCaptureMetadata({ ...sourceModified, date_basis: 'import' })).toMatch(/^Added /);
  });

  it('identifies filename evidence and preserves day precision', () => {
    const filename: TimelineItem = {
      ...item,
      captured_at: '2026-08-03T22:00:00Z',
      captured_local: '2026-08-04T00:00:00',
      capture_provenance: 'filename_timezone_resolved',
      capture_precision: 'day',
      date_basis: 'capture'
    };
    expect(formatCaptureMetadata(filename)).toBe('Date from filename 2026-08-04');
    expect(formatCaptureMetadata({
      ...filename, captured_at: undefined, date_basis: 'import_fallback',
      capture_provenance: 'filename_local_unresolved'
    })).toBe('Date from filename 2026-08-04 · timezone unknown');
  });

  it.each([
    ['exif_timezone_ambiguous', 'ambiguous local time'],
    ['exif_timezone_nonexistent', 'nonexistent local time']
  ] as const)('retains unresolved camera-wall evidence for %s', (provenance, hint) => {
    const unresolved: TimelineItem = {
      ...item,
      captured_local: '2026-08-04T11:07:09.125',
      capture_provenance: provenance
    };
    expect(formatCaptureMetadata(unresolved)).toBe(`Captured 2026-08-04 11:07:09.125 · ${hint}`);
    expect(formatCaptureMetadata({ ...unresolved, date_basis: 'import' })).toMatch(/^Added /);
  });

  it('labels a user correction without treating the local wall time as a browser instant', () => {
    const corrected: TimelineItem = {
      ...item,
      captured_at: '2026-08-04T11:07:09Z',
      captured_local: '2026-08-04T13:07:09',
      capture_provenance: 'user_correction',
      capture_offset_minutes: 120,
      date_basis: 'capture'
    };
    expect(formatCaptureMetadata(corrected)).toBe('Captured 2026-08-04 13:07:09 · corrected date');
    expect(formatCaptureMetadata({ ...corrected, date_basis: 'import' })).toMatch(/^Added /);
  });

  it('preserves Added captions when an import-basis query also projects capture provenance', () => {
    const importBasis: TimelineItem = {
      ...item,
      captured_at: '2026-08-04T11:07:09Z',
      captured_local: '2026-08-04T13:07:09',
      capture_provenance: 'exif_offset',
      date_basis: 'import'
    };
    const legacy: TimelineItem = { ...importBasis, capture_provenance: 'legacy_resolved' };

    expect(formatCaptureMetadata(importBasis)).toMatch(/^Added /);
    expect(formatCaptureMetadata(importBasis)).not.toContain('Captured');
    expect(formatCaptureMetadata(legacy)).toMatch(/^Added /);
    expect(formatCaptureMetadata(legacy)).not.toContain('legacy date');
    expect(formatCaptureMetadata({
      ...importBasis, captured_at: undefined, capture_provenance: 'exif_local_unresolved'
    })).toMatch(/^Added /);
  });
});
