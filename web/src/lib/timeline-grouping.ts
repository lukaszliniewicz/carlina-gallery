import type { CatalogSort } from './catalog-query';
import type { TimelineItem } from './gallery';

export type TimelineGroup = { key: string; label: string; items: TimelineItem[] };

/** Group a loaded Timeline page without changing the server's item order. */
export function groupTimelineItems(values: readonly TimelineItem[], sort: CatalogSort | undefined): TimelineGroup[] {
  if (sort === 'filename_ascending') {
    return [{ key: 'filename', label: 'Filename', items: [...values] }];
  }
  const groups = new Map<string, TimelineGroup>();
  for (const item of values) {
    const date = timelineItemDate(item, sort);
    const key = `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}`;
    let group = groups.get(key);
    if (!group) {
      group = {
        key,
        label: new Intl.DateTimeFormat(undefined, { month: 'long', year: 'numeric' }).format(date),
        items: []
      };
      groups.set(key, group);
    }
    group.items.push(item);
  }
  return [...groups.values()];
}

function timelineItemDate(item: TimelineItem, sort: CatalogSort | undefined): Date {
  if (sort?.startsWith('import_')) return new Date(item.created_at);
  return new Date(item.date_basis === 'capture' ? item.captured_at! : item.created_at);
}
