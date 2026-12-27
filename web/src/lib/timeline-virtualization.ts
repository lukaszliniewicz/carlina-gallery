export const TIMELINE_VIRTUAL_MAX_CARDS = 384;
export const TIMELINE_VIRTUAL_MAX_GROUPS = 96;

export type TimelineCardIdentity = Readonly<{ assetID: string; revisionID: string }>;

export type TimelineVirtualItem<T> = Readonly<{
  item: T;
  identity: TimelineCardIdentity;
  width: number;
  height: number;
}>;

export type TimelineVirtualGroup<T> = Readonly<{
  key: string;
  label: string;
  items: readonly TimelineVirtualItem<T>[];
}>;

export type TimelineVirtualLayoutOptions = Readonly<{
  mode: 'grid' | 'mosaic';
  width: number;
  columns: number;
  gap: number;
  showDetails: boolean;
  headingHeight?: number;
  groupGap?: number;
  captionHeight?: number;
  selectionControlHeight?: number;
  showSelectionControl?: boolean;
}>;

export type TimelineVirtualCard<T> = Readonly<{
  item: T;
  identity: TimelineCardIdentity;
  groupKey: string;
  index: number;
  x: number;
  y: number;
  width: number;
  height: number;
}>;

export type TimelineVirtualGroupLayout<T> = Readonly<{
  key: string;
  label: string;
  count: number;
  y: number;
  height: number;
  cards: readonly TimelineVirtualCard<T>[];
}>;

export type TimelineVirtualLayout<T> = Readonly<{
  width: number;
  height: number;
  cards: readonly TimelineVirtualCard<T>[];
  groups: readonly TimelineVirtualGroupLayout<T>[];
}>;

export type TimelineVirtualWindow<T> = Readonly<{
  cards: readonly TimelineVirtualCard<T>[];
  groups: readonly (TimelineVirtualGroupLayout<T> & { cards: readonly TimelineVirtualCard<T>[] })[];
  visibleCardCount: number;
  clamped: boolean;
}>;

export type TimelineScrollAnchor = Readonly<{ identity: TimelineCardIdentity; offset: number }>;

const DEFAULT_HEADING_HEIGHT = 42;
const DEFAULT_GROUP_GAP = 54;
const DEFAULT_GAP = 12;
const DEFAULT_WIDTH = 320;
const DEFAULT_COLUMNS = 1;
const DEFAULT_CAPTION_HEIGHT = 45;
const DEFAULT_SELECTION_CONTROL_HEIGHT = 38;

export function timelineIdentity(item: Readonly<{ asset_id: string; revision_id: string }>): TimelineCardIdentity {
  return { assetID: item.asset_id, revisionID: item.revision_id };
}

export function timelineIdentityKey(identity: TimelineCardIdentity): string {
  return `${identity.assetID}:${identity.revisionID}`;
}

export function sameTimelineIdentity(left: TimelineCardIdentity | null | undefined, right: TimelineCardIdentity | null | undefined): boolean {
  return !!left && !!right && left.assetID === right.assetID && left.revisionID === right.revisionID;
}

function finite(value: number, fallback: number, minimum = 0): number {
  return Number.isFinite(value) && value >= minimum ? value : fallback;
}

function positive(value: number, fallback: number): number {
  return finite(value, fallback, Number.EPSILON);
}

function nearestFirst<T>(cards: readonly TimelineVirtualCard<T>[], viewportStart: number, viewportEnd: number) {
  const midpoint = (viewportStart + viewportEnd) / 2;
  return [...cards].sort((left, right) => {
    const leftVisible = left.y < viewportEnd && left.y + left.height > viewportStart;
    const rightVisible = right.y < viewportEnd && right.y + right.height > viewportStart;
    if (leftVisible !== rightVisible) return leftVisible ? -1 : 1;
    const leftDistance = Math.abs(left.y + left.height / 2 - midpoint);
    const rightDistance = Math.abs(right.y + right.height / 2 - midpoint);
    return leftDistance - rightDistance || left.index - right.index;
  });
}

export function buildTimelineVirtualLayout<T>(
  groups: readonly TimelineVirtualGroup<T>[],
  options: TimelineVirtualLayoutOptions
): TimelineVirtualLayout<T> {
  const width = positive(options.width, DEFAULT_WIDTH);
  const columns = Math.max(1, Math.floor(positive(options.columns, DEFAULT_COLUMNS)));
  const gap = finite(options.gap, DEFAULT_GAP);
  const headingHeight = positive(options.headingHeight ?? DEFAULT_HEADING_HEIGHT, DEFAULT_HEADING_HEIGHT);
  const groupGap = finite(options.groupGap ?? DEFAULT_GROUP_GAP, DEFAULT_GROUP_GAP);
  const cardWidth = Math.max(1, (width - Math.max(0, columns - 1) * gap) / columns);
  const captionHeight = options.showDetails ? positive(options.captionHeight ?? DEFAULT_CAPTION_HEIGHT, DEFAULT_CAPTION_HEIGHT) : 0;
  const selectionControlHeight = options.showSelectionControl
    ? positive(options.selectionControlHeight ?? DEFAULT_SELECTION_CONTROL_HEIGHT, DEFAULT_SELECTION_CONTROL_HEIGHT)
    : 0;
  const layouts: TimelineVirtualGroupLayout<T>[] = [];
  const cards: TimelineVirtualCard<T>[] = [];
  let y = 0;
  let index = 0;

  for (const group of groups) {
    const groupY = y;
    const columnHeights = Array.from({ length: columns }, () => headingHeight);
    const groupCards: TimelineVirtualCard<T>[] = [];
    for (const [groupIndex, entry] of group.items.entries()) {
      const aspect = positive(entry.width, 1) / positive(entry.height, 1);
      const cardHeight = options.mode === 'grid' ? cardWidth : cardWidth / aspect;
      const column = options.mode === 'grid' ? groupIndex % columns : columnHeights.indexOf(Math.min(...columnHeights));
      const cardY = options.mode === 'grid'
        ? headingHeight + Math.floor(groupIndex / columns) * (selectionControlHeight + cardWidth + captionHeight + gap)
        : columnHeights[column];
      const card: TimelineVirtualCard<T> = {
        item: entry.item,
        identity: entry.identity,
        groupKey: group.key,
        index,
        x: column * (cardWidth + gap),
        y: groupY + cardY,
        width: cardWidth,
        height: selectionControlHeight + cardHeight + captionHeight
      };
      groupCards.push(card);
      cards.push(card);
      columnHeights[column] = cardY + selectionControlHeight + cardHeight + captionHeight + gap;
      index += 1;
    }
    const groupBottom = groupCards.length
      ? Math.max(...groupCards.map((card) => card.y + card.height - groupY))
      : headingHeight;
    const groupHeight = Math.max(headingHeight, groupBottom);
    layouts.push({ key: group.key, label: group.label, count: group.items.length, y: groupY, height: groupHeight, cards: groupCards });
    y += groupHeight + groupGap;
  }
  return { width, height: groups.length ? Math.max(0, y - groupGap) : 0, cards, groups: layouts };
}

export function calculateTimelineVirtualWindow<T>(
  layout: TimelineVirtualLayout<T>,
  viewportTop: number,
  viewportHeight: number,
  pinnedIdentity: TimelineCardIdentity | null = null,
  maximumCards = TIMELINE_VIRTUAL_MAX_CARDS,
  maximumGroups = TIMELINE_VIRTUAL_MAX_GROUPS
): TimelineVirtualWindow<T> {
  const start = finite(viewportTop, 0);
  const height = positive(viewportHeight, 1);
  const end = start + height;
  const overscanStart = Math.max(0, start - height);
  const overscanEnd = end + height;
  const cardCap = Math.max(1, Math.floor(positive(maximumCards, TIMELINE_VIRTUAL_MAX_CARDS)));
  const groupCap = Math.max(1, Math.floor(positive(maximumGroups, TIMELINE_VIRTUAL_MAX_GROUPS)));
  const candidates = layout.cards.filter((card) => card.y < overscanEnd && card.y + card.height > overscanStart);
  const visible = layout.cards.filter((card) => card.y < end && card.y + card.height > start);
  const pinned = pinnedIdentity ? layout.cards.find((card) => sameTimelineIdentity(card.identity, pinnedIdentity)) : undefined;
  const selected = nearestFirst(candidates, start, end).slice(0, cardCap);
  let clamped = candidates.length > selected.length;
  if (pinned && !selected.some((card) => sameTimelineIdentity(card.identity, pinned.identity))) {
    if (selected.length >= cardCap) selected.pop();
    selected.push(pinned);
    clamped = true;
  }
  const selectedKeys = new Set(selected.map((card) => timelineIdentityKey(card.identity)));
  const byGroup = new Map<string, TimelineVirtualCard<T>[]>();
  for (const card of layout.cards) {
    if (!selectedKeys.has(timelineIdentityKey(card.identity))) continue;
    const cards = byGroup.get(card.groupKey) ?? [];
    cards.push(card);
    byGroup.set(card.groupKey, cards);
  }
  const groupCandidates = layout.groups.filter((group) => byGroup.has(group.key));
  const selectedGroups = [...groupCandidates].sort((left, right) => {
    const leftDistance = Math.abs(left.y + left.height / 2 - (start + end) / 2);
    const rightDistance = Math.abs(right.y + right.height / 2 - (start + end) / 2);
    return leftDistance - rightDistance || left.y - right.y;
  }).slice(0, groupCap);
  if (groupCandidates.length > selectedGroups.length) clamped = true;
  const pinnedGroup = pinned ? layout.groups.find((group) => group.key === pinned.groupKey) : undefined;
  if (pinnedGroup && !selectedGroups.some((group) => group.key === pinnedGroup.key)) {
    if (selectedGroups.length >= groupCap) selectedGroups.pop();
    selectedGroups.push(pinnedGroup);
    clamped = true;
  }
  const allowedGroups = new Set(selectedGroups.map((group) => group.key));
  const renderedCards = selected.filter((card) => allowedGroups.has(card.groupKey)).sort((left, right) => left.index - right.index);
  return {
    cards: renderedCards,
    groups: layout.groups
      .filter((group) => allowedGroups.has(group.key))
      .map((group) => ({ ...group, cards: (byGroup.get(group.key) ?? []).sort((left, right) => left.index - right.index) })),
    visibleCardCount: visible.length,
    clamped
  };
}

export function findTimelineScrollAnchor<T>(layout: TimelineVirtualLayout<T>, viewportTop: number): TimelineScrollAnchor | null {
  const top = finite(viewportTop, 0);
  const card = [...layout.cards]
    .filter((candidate) => candidate.y + candidate.height > top)
    .sort((left, right) => left.y - right.y || left.index - right.index)[0];
  return card ? { identity: card.identity, offset: top - card.y } : null;
}

export function scrollTopForTimelineAnchor<T>(layout: TimelineVirtualLayout<T>, anchor: TimelineScrollAnchor): number | null {
  const card = layout.cards.find((candidate) => sameTimelineIdentity(candidate.identity, anchor.identity));
  return card ? Math.max(0, card.y + anchor.offset) : null;
}

export function sameTimelineVirtualLayout<T>(
  left: TimelineVirtualLayout<T> | null | undefined,
  right: TimelineVirtualLayout<T> | null | undefined
): boolean {
  if (!left || !right || left.width !== right.width || left.height !== right.height || left.cards.length !== right.cards.length) return false;
  return left.cards.every((card, index) => {
    const candidate = right.cards[index];
    return !!candidate && sameTimelineIdentity(card.identity, candidate.identity) && card.x === candidate.x && card.y === candidate.y && card.width === candidate.width && card.height === candidate.height;
  });
}

export function findTimelineVirtualCard<T>(layout: TimelineVirtualLayout<T>, identity: TimelineCardIdentity): TimelineVirtualCard<T> | null {
  return layout.cards.find((card) => sameTimelineIdentity(card.identity, identity)) ?? null;
}
