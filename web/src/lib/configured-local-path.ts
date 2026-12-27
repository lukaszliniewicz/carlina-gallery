export const MAX_CONFIGURED_LOCAL_PATH_BYTES = 4096;
export const MAX_CONFIGURED_LOCAL_PATH_DEPTH = 64;

const controlCharacterPattern = /[\u0000-\u001f\u007f-\u009f]/u;

/**
 * Normalize the browser-facing path for a configured local root.
 *
 * This intentionally returns null for non-NFC input instead of silently
 * changing a path the user entered. The server's byte limit is authoritative;
 * the code-unit maxlength on the input is only a generous browser affordance.
 */
export function normalizeConfiguredLocalPath(value: string): string | null {
  const trimmed = value.trim();
  if (trimmed === '' || trimmed === '/') return '/';
  if (
    trimmed.normalize('NFC') !== trimmed ||
    new TextEncoder().encode(trimmed).byteLength > MAX_CONFIGURED_LOCAL_PATH_BYTES ||
    !trimmed.startsWith('/') ||
    trimmed.startsWith('//') ||
    trimmed.endsWith('/') ||
    trimmed.includes('\\') ||
    controlCharacterPattern.test(trimmed)
  ) {
    return null;
  }
  const segments = trimmed.slice(1).split('/');
  if (
    segments.length > MAX_CONFIGURED_LOCAL_PATH_DEPTH ||
    segments.some((segment) => segment === '' || segment === '.' || segment === '..')
  ) {
    return null;
  }
  return trimmed;
}
