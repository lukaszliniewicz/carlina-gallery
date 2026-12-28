import { requestJSON, type Fetcher } from './auth';

export type LibraryTimeZone = { time_zone: string; choices: string[] };

export async function getTimeZone(libraryID: string, fetcher: Fetcher = fetch): Promise<LibraryTimeZone> {
  return requestJSON<LibraryTimeZone>(fetcher, path(libraryID));
}

export async function setTimeZone(libraryID: string, zone: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<void> {
  await requestJSON<unknown>(fetcher, path(libraryID), {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken },
    body: JSON.stringify({ time_zone: zone })
  });
}

function path(libraryID: string): string {
  return `/api/v1/libraries/${encodeURIComponent(libraryID)}/time-zone`;
}
