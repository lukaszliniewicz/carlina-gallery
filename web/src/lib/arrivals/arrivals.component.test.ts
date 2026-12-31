import { render, screen } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer } from '../../test/fake-server';
import { appRoutes, library, session as signedIn, uuid } from '../../test/fixtures';
import { monthOfPhotos, summary } from '../../test/photos';
import type { PublicConfig } from '../auth';
import Photos from '../photos/Photos.svelte';
import { session } from '../session.svelte';
import type { SourceStatus } from '../sources';
import { Arrivals } from './arrivals.svelte';
import { roughly } from './duration';

const looked = '2026-08-04T12:00:00Z';
const folder = (status: Partial<SourceStatus>) => ({
  id: uuid(400), kind: 'local_readonly', library_id: library.library_id, root_path: '/', status: { checked_at: looked, photos: 0, waiting: 0, failed: 0, ...status }
});
const months = 'GET /api/v1/photos/months';
const nothing = { months: [], undated: { photos: 0, width: 0 } };

function open(sources: unknown[], some = false) {
  const photos = monthOfPhotos('2024-07', 4);
  const server = fakeServer({
    'GET /api/v1/sources': { sources },
    [months]: some ? { months: [summary('2024-07', photos)], undated: { photos: 0, width: 0 } } : nothing,
    'GET /api/v1/photos': { photos, next: null, previous: null },
    'POST /api/v1/previews/requests': { photos: [] }
  });
  const arrivals = new Arrivals();
  const leave = arrivals.follow();
  render(Photos, { arrivals });
  return { server, arrivals, leave };
}

beforeEach(() => {
  session.config = { ...(appRoutes()['GET /api/v1/config/public'] as PublicConfig), source_management_enabled: true };
  session.signedIn(signedIn({ user: { system_role: 'user' } }));
  Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => 1100 });
  vi.useFakeTimers({ shouldAdvanceTime: true });
  return () => {
    vi.useRealTimers();
    delete (HTMLElement.prototype as { clientWidth?: number }).clientWidth;
  };
});

describe('photos on their way', () => {
  it('says how many there are, and how long it takes once that can be told', async () => {
    const { server, leave } = open([folder({ photos: 1000, waiting: 14000 })], true);
    const line = await screen.findByText(/^14,000 photos are on the way, the newest first\./);
    expect(line.textContent).not.toContain('It takes');
    expect(screen.getByRole<HTMLProgressElement>('progressbar').max).toBe(15000);

    // 230 photos in a minute.
    server.on('GET /api/v1/sources', { sources: [folder({ photos: 1220, failed: 10, waiting: 13770 })] });
    await vi.advanceTimersByTimeAsync(65_000);
    expect(line.textContent).toMatch(/^13,770 photos are on the way, the newest first\. It takes about 65 minutes until all of them are here\./);

    // The line stays for the last ones, and goes with them.
    server.on('GET /api/v1/sources', { sources: [folder({ photos: 14970, failed: 10, waiting: 20 })] });
    await vi.advanceTimersByTimeAsync(5_000);
    expect(line.textContent).toMatch(/^20 photos are on the way/);
    server.on('GET /api/v1/sources', { sources: [folder({ photos: 14990, failed: 10 })] });
    await vi.advanceTimersByTimeAsync(5_000);
    expect(screen.queryByText(/on the way/)).toBeNull();
    leave();
  });

  it('does not count the photos of a folder that comes back as quick work', async () => {
    const other = { ...folder({ photos: 1000 }), id: uuid(401) };
    const away = { ...other, status: { ...other.status, unavailable: { since: looked, reason: 'folder_missing' } } };
    const { server, arrivals, leave } = open([folder({ photos: 100, waiting: 10_000 }), away], true);
    await vi.waitFor(() => expect(arrivals.waiting).toBe(10_000));
    server.on('GET /api/v1/sources', { sources: [folder({ photos: 110, waiting: 9990 }), other] });
    await vi.advanceTimersByTimeAsync(65_000);
    expect(arrivals.minutes).toBeUndefined();
    server.on('GET /api/v1/sources', { sources: [folder({ photos: 120, waiting: 9980 }), other] });
    await vi.advanceTimersByTimeAsync(65_000);
    expect(arrivals.minutes).toBeGreaterThan(900);
    leave();
  });

  it('is quiet about a few new photos, and about those that cannot come', async () => {
    const { arrivals, leave } = open([
      folder({ photos: 1000, waiting: 3 }),
      folder({ waiting: 9000, unavailable: { since: looked, reason: 'folder_missing' } }),
      folder({ waiting: 9000, paused: true })
    ], true);
    expect(await screen.findAllByRole('link', { name: /^Photo/ })).toHaveLength(4);
    await vi.waitFor(() => expect(arrivals.waiting).toBe(3));
    expect(screen.queryByText(/on the way/)).toBeNull();
    leave();
  });

  it('does not call a gallery empty that is about to fill', async () => {
    const { server, leave } = open([folder({ checked_at: undefined, checking: { folders_left: 12 } })]);
    expect(await screen.findByRole('heading', { name: 'The photos are on the way' })).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Add a folder with photos' })).toBeNull();
    const photos = monthOfPhotos('2024-07', 4);
    server.on(months, { months: [summary('2024-07', photos)], undated: { photos: 0, width: 0 } });
    await vi.advanceTimersByTimeAsync(6_000);
    expect(await screen.findAllByRole('link', { name: /^Photo/ })).toHaveLength(4);
    expect(screen.getByText(/^The gallery is still looking through the folders\./)).toBeTruthy();
    leave();
  });

  it('leads from an empty gallery to the choice of a folder', async () => {
    const { leave } = open([]);
    expect(await screen.findByText(/^Choose a folder on the server or in Nextcloud\./)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Add a folder with photos' }).getAttribute('href')).toBe('/setup');
    leave();
  });

  it('says why there is nothing when the only folder is out of reach', async () => {
    const { leave } = open([folder({ checked_at: undefined, unavailable: { since: looked, reason: 'folder_missing' } })]);
    expect(await screen.findByText(/^The gallery cannot reach a folder at the moment\./)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Folders with photos' }).getAttribute('href')).toBe('/settings/folders');
    leave();
  });

  it('tells a time that is easy to remember', () => {
    expect([1, 2.2, 13, 88, 100, 9.4 * 60, 40 * 60].map(roughly)).toEqual([undefined, '2 minutes', '15 minutes', '90 minutes', '2 hours', '9 hours', '2 days']);
  });
});
