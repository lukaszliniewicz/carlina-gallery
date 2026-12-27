import { describe, expect, it } from 'vitest';

import { groupTimelineItems } from './timeline-grouping';
import type { TimelineItem } from './gallery';

function item(filename: string, capturedAt: string): TimelineItem {
  return {
    asset_id: `${filename.slice(0, 8).padEnd(8, 'a')}-aaaa-4aaa-8aaa-aaaaaaaaaaaa`,
    revision_id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb',
    library_id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc',
    library_name: 'Photos',
    filename,
    width: 100,
    height: 100,
    captured_local: capturedAt,
    capture_provenance: 'camera',
    capture_precision: 'second',
    created_at: '2026-08-01T00:00:00Z',
    date_basis: 'capture',
    previews: {}
  };
}

describe('Timeline grouping', () => {
  it('keeps filename-ordered Places results in one group across capture months', () => {
    const values = [
      item('alpha.jpg', '2025-01-02T00:00:00'),
      item('bravo.jpg', '2026-08-02T00:00:00'),
      item('charlie.jpg', '2025-02-02T00:00:00')
    ];

    const groups = groupTimelineItems(values, 'filename_ascending');

    expect(groups).toHaveLength(1);
    expect(groups[0]).toMatchObject({ key: 'filename', label: 'Filename' });
    expect(groups[0]?.items.map((entry) => entry.filename)).toEqual(['alpha.jpg', 'bravo.jpg', 'charlie.jpg']);
  });

  it('puts a photo of the last night of a month into that month, wherever the browser is', () => {
    const groups = groupTimelineItems([item('alpha.jpg', '2026-07-31T23:59:59'), item('bravo.jpg', '2026-08-01T00:00:00')], 'capture_newest');
    expect(groups.map((group) => group.key)).toEqual(['2026-07', '2026-08']);
  });
});
