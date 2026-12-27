import type {
  SourceIntakeActivity,
  SourceIntakeActivityState
} from './sources';

const states = new Set<SourceIntakeActivityState>([
  'no_source',
  'discovery',
  'discovered_not_started',
  'caching',
  'inspecting',
  'partial_ready',
  'complete',
  'failed',
  'reauthorization_required',
  'limited'
]);

export function isSourceIntakeActivity(
  value: unknown
): value is SourceIntakeActivity {
  return (
    !!value &&
    typeof value === 'object' &&
    Object.keys(value).length === 1 &&
    Object.hasOwn(value, 'state') &&
    states.has(
      (value as { state?: unknown }).state as SourceIntakeActivityState
    )
  );
}

// Only states whose evidence can change without a new navigation are polled.
// The bounded delay prevents a quiet Timeline from becoming a second worker.
export function sourceIntakeActivityIsTransient(
  state: SourceIntakeActivityState
): boolean {
  return (
    state === 'discovery' ||
    state === 'discovered_not_started' ||
    state === 'caching' ||
    state === 'inspecting' ||
    state === 'partial_ready'
  );
}

export function sourceIntakeActivityDelay(attempt: number): number {
  const bounded = Math.max(0, Math.min(5, Math.floor(attempt)));
  return 1_500 * 2 ** bounded;
}

export function sourceIntakeMessage(
  state: SourceIntakeActivityState | 'unavailable',
  hasPhotographs = false
): string {
  const arrivalMessage = hasPhotographs
    ? 'Refresh to see newly ready photographs.'
    : 'Ready photographs will appear here automatically.';
  switch (state) {
    case 'no_source':
      return 'Connect a source or add managed originals; inspected images will appear here automatically.';
    case 'discovery':
      return `Source discovery is in progress. ${arrivalMessage}`;
    case 'discovered_not_started':
      return hasPhotographs
        ? `Discovery is complete. Photo preparation will start automatically. ${arrivalMessage}`
        : 'Discovery is complete. Photo preparation will start automatically.';
    case 'caching':
      return `Photographs are being read for inspection. ${arrivalMessage}`;
    case 'inspecting':
    case 'partial_ready':
      return `More photographs are being inspected. ${arrivalMessage}`;
    case 'complete':
      return 'No authorized ready photographs are available yet.';
    case 'failed':
      return 'Source intake needs attention. Ready photographs will remain available here.';
    case 'reauthorization_required':
      return 'A connected source needs to be authorized again before intake can continue.';
    case 'limited':
      return 'Source activity is not available for this library view.';
    default:
      return 'Source activity is temporarily unavailable. Refresh to check for newly ready photographs.';
  }
}
