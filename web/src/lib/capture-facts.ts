import type { TimelineItem } from './gallery';

// This presentation helper deliberately never parses `captured_local`. A local
// camera clock is not an instant until someone supplies a timezone.
export function formatCaptureMetadata(item: TimelineItem): string {
  if (item.date_basis !== 'import' && item.captured_local) {
    const local = formatLocalCameraTimestamp(item.captured_local);
    switch (item.capture_provenance) {
      case 'exif_local_unresolved':
        return `Captured ${local} · timezone unknown`;
      case 'exif_timezone_ambiguous':
        return `Captured ${local} · ambiguous local time`;
      case 'exif_timezone_nonexistent':
        return `Captured ${local} · nonexistent local time`;
      case 'filename_local_unresolved':
        return `Date from filename ${item.capture_precision === 'day' ? local.slice(0, 10) : local} · timezone unknown`;
      case 'user_correction':
        return `Captured ${local} · corrected date`;
    }
  }

  const captureInstant = item.date_basis === 'capture' ? item.captured_at : undefined;
  const hasResolvedCapture = captureInstant !== undefined;
  const instant = captureInstant ?? item.created_at;
  const timestamp = new Intl.DateTimeFormat(undefined, { hour: '2-digit', minute: '2-digit' }).format(
    new Date(instant)
  );
  if (hasResolvedCapture && item.capture_provenance === 'source_modified') {
    return `Source modified ${timestamp}`;
  }
  if (hasResolvedCapture && item.capture_provenance === 'filename_timezone_resolved') {
    const filenameDate = item.capture_precision === 'day' && item.captured_local
      ? item.captured_local.slice(0, 10)
      : timestamp;
    return `Date from filename ${filenameDate}`;
  }
  const legacyHint = hasResolvedCapture && item.capture_provenance === 'legacy_resolved' ? ' · legacy date' : '';
  return `${hasResolvedCapture ? 'Captured' : 'Added'} ${timestamp}${legacyHint}`;
}

export function formatLocalCameraTimestamp(capturedLocal: string): string {
  return capturedLocal.replace('T', ' ');
}
