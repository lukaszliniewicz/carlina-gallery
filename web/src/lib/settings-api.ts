import { APIError } from './auth';

/**
 * Sends one request about a setting and returns the answer, or throws an `APIError` with the server's code.
 * A path without a slash in front belongs to the settings of the installation.
 */
export async function settingsRequest<T>(path: string, change?: { method: 'PUT' | 'POST' | 'DELETE'; csrfToken: string; body?: unknown }): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' };
  if (change) headers['X-CSRF-Token'] = change.csrfToken;
  if (change?.body !== undefined) headers['Content-Type'] = 'application/json';
  const response = await fetch(path.startsWith('/') ? path : `/api/v1/admin/settings/${path}`, {
    method: change?.method ?? 'GET',
    headers,
    body: change?.body === undefined ? undefined : JSON.stringify(change.body)
  });
  const payload = (await response.json().catch(() => undefined)) as T & { error?: { code?: string; message?: string } };
  if (!response.ok) {
    throw new APIError(payload?.error?.message ?? 'The request failed.', response.status, payload?.error?.code ?? 'request_failed');
  }
  return payload;
}

/** What to tell a person when a request about a setting failed. */
export function settingsProblem(error: unknown, texts: Record<string, string>, fallback: string): string {
  if (!(error instanceof APIError)) return fallback;
  if (error.status === 401) return 'You have been signed out. Sign in again and repeat the change.';
  return texts[error.code] ?? fallback;
}
