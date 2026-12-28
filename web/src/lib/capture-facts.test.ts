import { describe, expect, it } from 'vitest';

import { formatCaptureMetadata } from './capture-facts';
import type { TimelineItem } from './gallery';

const item: TimelineItem = {
  asset_id: '00000000-0000-4000-8000-000000000001',
  revision_id: '00000000-0000-4000-8000-000000000002',
  library_id: '00000000-0000-4000-8000-000000000003',
  library_name: 'Carlina',
  filename: 'camera.jpg',
  width: 1200,
  height: 800,
  captured_local: '2026-08-04T11:07:09.125',
  capture_provenance: 'camera',
  capture_precision: 'second',
  created_at: '2026-08-04T12:00:00Z',
  date_basis: 'capture',
  previews: {}
};

describe('caption with the date of a photo', () => {
  it.each([
    ['camera', 'second', 'Captured 11:07'],
    ['correction', 'second', 'Captured 2026-08-04 11:07:09 · corrected date'],
    ['name', 'second', 'Date from filename 11:07'],
    ['name', 'day', 'Date from filename 2026-08-04'],
    ['file', 'second', 'Source modified 11:07'],
    [undefined, 'second', 'Captured 11:07'],
    [undefined, 'day', 'Captured 2026-08-04']
  ] as const)('says where it comes from: %s, %s', (capture_provenance, capture_precision, caption) => {
    expect(formatCaptureMetadata({ ...item, capture_provenance, capture_precision })).toBe(caption);
  });

  it('says when a photo was added if it has no date, or if that is the order', () => {
    expect(formatCaptureMetadata({ ...item, date_basis: 'import' })).toMatch(/^Added /);
    const { captured_local: _local, capture_provenance: _from, capture_precision: _precision, ...undated } = item;
    expect(formatCaptureMetadata({ ...undated, date_basis: 'import_fallback' })).toMatch(/^Added /);
  });
});
