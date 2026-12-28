import type { TimelineItem } from './gallery';

export function formatCaptureMetadata(item: TimelineItem): string {
  if (item.date_basis !== 'capture' || !item.captured_local) {
    const time = new Intl.DateTimeFormat(undefined, { hour: '2-digit', minute: '2-digit' }).format(new Date(item.created_at));
    return `Added ${time}`;
  }
  const time = item.captured_local.slice(11, 16);
  switch (item.capture_provenance) {
    case 'correction':
      return `Captured ${item.captured_local.slice(0, 19).replace('T', ' ')} · corrected date`;
    case 'name':
      return `Date from filename ${item.capture_precision === 'day' ? item.captured_local.slice(0, 10) : time}`;
    case 'file':
      return `Source modified ${time}`;
    default:
      return `Captured ${time}`;
  }
}
