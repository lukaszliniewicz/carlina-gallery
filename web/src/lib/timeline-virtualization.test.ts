import { describe, expect, it } from 'vitest';

import {
  buildTimelineVirtualLayout,
  calculateTimelineVirtualWindow,
  findTimelineScrollAnchor,
  findTimelineVirtualCard,
  scrollTopForTimelineAnchor,
  sameTimelineVirtualLayout,
  TIMELINE_VIRTUAL_MAX_CARDS,
  TIMELINE_VIRTUAL_MAX_GROUPS,
  timelineIdentity,
  type TimelineVirtualGroup
} from './timeline-virtualization';

type Item = { asset_id: string; revision_id: string; width: number; height: number };

function groups(groupCount = 10, perGroup = 100): TimelineVirtualGroup<Item>[] {
  let index = 0;
  return Array.from({ length: groupCount }, (_, group) => ({
    key: `g-${group}`,
    label: `Group ${group}`,
    items: Array.from({ length: perGroup }, () => {
      const item = {
        asset_id: `asset-${index}`,
        revision_id: `revision-${index}`,
        width: [3, 4, 16, 9, 1][index % 5],
        height: [2, 3, 9, 16, 1][index % 5]
      };
      index += 1;
      return { item, identity: timelineIdentity(item), width: item.width, height: item.height };
    })
  }));
}

describe('Timeline virtual layout', () => {
  it('keeps complete loaded identity order while rendering only a bounded mixed-aspect window', () => {
    const source = groups();
    const layout = buildTimelineVirtualLayout(source, { mode: 'mosaic', width: 1200, columns: 5, gap: 16, showDetails: true });
    const window = calculateTimelineVirtualWindow(layout, layout.height / 2, 900);
    expect(layout.cards).toHaveLength(1000);
    expect(layout.cards.map((card) => card.identity.assetID)).toEqual(Array.from({ length: 1000 }, (_, index) => `asset-${index}`));
    expect(window.cards.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_CARDS);
    expect(window.groups.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_GROUPS);
  });

  it.each(['grid', 'mosaic'] as const)('handles initial, middle, and end windows in %s mode across compact-like column counts', (mode) => {
    const layout = buildTimelineVirtualLayout(groups(), { mode, width: 720, columns: mode === 'grid' ? 6 : 5, gap: 8, showDetails: false });
    for (const top of [0, layout.height / 2, Math.max(0, layout.height - 600)]) {
      const window = calculateTimelineVirtualWindow(layout, top, 600);
      expect(window.cards.length).toBeGreaterThan(0);
      expect(window.cards.length).toBeLessThanOrEqual(TIMELINE_VIRTUAL_MAX_CARDS);
    }
  });

  it('trims overscan before visible cards and deterministically clamps extreme visible sets', () => {
    const layout = buildTimelineVirtualLayout(groups(1, 1000), { mode: 'grid', width: 100000, columns: 1000, gap: 0, showDetails: false });
    const window = calculateTimelineVirtualWindow(layout, 0, 1000);
    expect(window.visibleCardCount).toBeGreaterThan(TIMELINE_VIRTUAL_MAX_CARDS);
    expect(window.cards).toHaveLength(TIMELINE_VIRTUAL_MAX_CARDS);
    expect(window.clamped).toBe(true);
    expect(window.cards.map((card) => card.index)).toEqual(Array.from({ length: TIMELINE_VIRTUAL_MAX_CARDS }, (_, index) => index));
  });

  it('keeps one disjoint focused card mounted and reveals its exact revision', () => {
    const layout = buildTimelineVirtualLayout(groups(), { mode: 'mosaic', width: 1000, columns: 4, gap: 12, showDetails: true });
    const pinned = layout.cards.at(-1)!;
    const window = calculateTimelineVirtualWindow(layout, 0, 700, pinned.identity, 20, 4);
    expect(window.cards.some((card) => card.identity.revisionID === pinned.identity.revisionID)).toBe(true);
    expect(findTimelineVirtualCard(layout, pinned.identity)).toEqual(pinned);
    expect(window.cards.length).toBeLessThanOrEqual(20);
  });

  it('preserves a first-visible identity anchor across deterministic reflow arithmetic', () => {
    const source = groups(3, 100);
    const before = buildTimelineVirtualLayout(source, { mode: 'mosaic', width: 1000, columns: 4, gap: 12, showDetails: true });
    const anchor = findTimelineScrollAnchor(before, before.height / 2);
    expect(anchor).not.toBeNull();
    const after = buildTimelineVirtualLayout(source, { mode: 'mosaic', width: 700, columns: 3, gap: 8, showDetails: false });
    const top = scrollTopForTimelineAnchor(after, anchor!);
    const card = findTimelineVirtualCard(after, anchor!.identity)!;
    expect(top).toBe(card.y + anchor!.offset);
  });

  it('caps date-group projection independently from complete loaded groups', () => {
    const layout = buildTimelineVirtualLayout(groups(120, 1), { mode: 'grid', width: 320, columns: 1, gap: 8, showDetails: false });
    const window = calculateTimelineVirtualWindow(layout, 0, layout.height, null, 384, 96);
    expect(layout.groups).toHaveLength(120);
    expect(window.groups).toHaveLength(TIMELINE_VIRTUAL_MAX_GROUPS);
    expect(window.clamped).toBe(true);
  });

  it('restarts Grid columns for every date group instead of carrying the global loaded index', () => {
    const layout = buildTimelineVirtualLayout(groups(2, 3), { mode: 'grid', width: 300, columns: 2, gap: 0, showDetails: false });
    expect(layout.groups[0].cards.map((card) => card.x)).toEqual([0, 150, 0]);
    expect(layout.groups[1].cards.map((card) => card.x)).toEqual([0, 150, 0]);
  });

  it('retains a negative anchor offset in the heading gap while clamping only impossible document scroll', () => {
    const layout = buildTimelineVirtualLayout(groups(1, 2), { mode: 'grid', width: 300, columns: 2, gap: 8, showDetails: false, headingHeight: 56 });
    const anchor = findTimelineScrollAnchor(layout, 20)!;
    expect(anchor.offset).toBe(-36);
    expect(scrollTopForTimelineAnchor(layout, anchor)).toBe(20);
  });

  it('distinguishes an initial/same geometry snapshot from a true successor before anchoring', () => {
    const source = groups(1, 12);
    const initial = buildTimelineVirtualLayout(source, { mode: 'mosaic', width: 600, columns: 3, gap: 12, showDetails: true });
    const same = buildTimelineVirtualLayout(source, { mode: 'mosaic', width: 600, columns: 3, gap: 12, showDetails: true });
    const successor = buildTimelineVirtualLayout(source, { mode: 'mosaic', width: 500, columns: 2, gap: 12, showDetails: true });
    expect(sameTimelineVirtualLayout(null, initial)).toBe(false);
    expect(sameTimelineVirtualLayout(initial, same)).toBe(true);
    expect(sameTimelineVirtualLayout(initial, successor)).toBe(false);
  });

  it.each(['grid', 'mosaic'] as const)('uses a measured horizontal gap and reserves the batch control in %s geometry', (mode) => {
    const source = groups(1, 6);
    const withoutSelection = buildTimelineVirtualLayout(source, {
      mode,
      width: 320,
      columns: 2,
      gap: 20,
      showDetails: false,
      headingHeight: 56,
      showSelectionControl: false
    });
    const withSelection = buildTimelineVirtualLayout(source, {
      mode,
      width: 320,
      columns: 2,
      gap: 20,
      showDetails: false,
      headingHeight: 56,
      selectionControlHeight: 38,
      showSelectionControl: true
    });
    expect(withSelection.cards[0].width).toBe(150);
    expect(withSelection.cards[1].x).toBe(170);
    expect(withSelection.cards[0].height - withoutSelection.cards[0].height).toBe(38);
    if (mode === 'grid') expect(withSelection.cards[2].y - withoutSelection.cards[2].y).toBe(38);
    else expect(withSelection.cards.some((card, index) => card.y - withoutSelection.cards[index].y === 38)).toBe(true);
  });
});
