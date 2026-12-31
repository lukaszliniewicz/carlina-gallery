import { render, screen, waitFor, within } from '@testing-library/svelte';
import { describe, expect, it, onTestFinished, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { appRoutes, library, session, uuid } from '../../test/fixtures';
import type { PublicConfig } from '../auth';
import type { SourceStatus } from '../sources';
import Progress from './Progress.svelte';

const config = { ...(appRoutes()['GET /api/v1/config/public'] as PublicConfig), source_management_enabled: true };
const folder = (number: number, path: string, now: Partial<SourceStatus>) => ({
  id: uuid(number), kind: 'local_readonly', root_path: path, root_label: 'Photos', library_name: library.library_name,
  status: { photos: 0, waiting: 0, failed: 0, checked_at: '2026-07-01T10:00:00Z', ...now }
});
const faces = { enabled: true, photos: 1000, waiting: 400, failed: 2, model: { state: 'in_use', bytes: 1, fetched_bytes: 0, problem: '' } };
const model = { space_id: 's', name: 'SigLIP', works: true, fetching: false, ready: 30, waiting: 0, failed: 0 };
const entry = { id: 'e', name: 'Holidays', writer: 'programs', state: 'waiting', trial: null, photos: 40, done: 10, skipped: 0, failed: 0, working: [] };
const answers = {
  'GET /api/v1/sources': { sources: [folder(401, 'archive', { photos: 1000, waiting: 9000 }), folder(402, 'phone', { photos: 7, waiting: 3, unavailable: { since: '2026-07-01T10:00:00Z', reason: 'not_reachable' } })] },
  'GET /api/v1/admin/settings/previews': { photos: 1007, waiting: 0, failed: 1 },
  'GET /api/v1/admin/settings/faces': faces,
  [`GET /api/v1/libraries/${library.library_id}/search`]: { enabled: true, paused: false, models: [model] },
  'GET /api/v1/queue': { entries: [entry, { ...entry, id: 'f', name: 'Old ones', state: 'finished' }], writers: [] }
};
const part = (name: string) => screen.getByRole('link', { name }).closest('li')!;

describe('progress', () => {
  it('shows all that is going on, and where somebody can change it', async () => {
    fakeServer(answers);
    render(Progress, { auth: session(), config });
    const archive = await waitFor(() => part('Photos from “archive”'));
    expect(archive.textContent).toContain('1,000 of 10,000');
    expect(within(archive).getByRole<HTMLProgressElement>('progressbar', { name: 'Photos from “archive”' }).max).toBe(10_000);
    // What does not go on says so.
    expect(part('Photos from “phone”').textContent).toMatch(/Not available since/);
    await waitFor(() => expect(part('Faces').textContent).toContain('600 of 1,000'));
    expect(part('Faces').textContent).toContain('2 photos could not be searched.');
    expect(screen.getByRole('link', { name: 'Faces' }).getAttribute('href')).toBe('/settings/faces');
    expect(within(part('Previews')).queryByRole('progressbar')).toBeNull();
    expect(part('Previews').textContent).toContain('All previews are ready.');
    expect(part(`Search by meaning in ${library.library_name}`).textContent).toContain('30 photos can be found.');
    expect(part('Descriptions: Holidays').textContent).toContain('Waiting for a connected program.');
    expect(screen.queryByText(/Old ones/)).toBeNull();
  });

  it('tells how long it takes, and keeps the last numbers while the server does not answer', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    onTestFinished(() => void vi.useRealTimers());
    const server = fakeServer({ ...answers, 'GET /api/v1/admin/settings/faces': status(503) });
    render(Progress, { auth: session(), config });
    expect((await screen.findByRole('alert')).textContent).toContain('tries again by itself');
    server.on('GET /api/v1/admin/settings/faces', faces);
    await vi.advanceTimersByTimeAsync(5_100);
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
    server.on('GET /api/v1/admin/settings/faces', { ...faces, waiting: 390 });
    await vi.advanceTimersByTimeAsync(70_000);
    await waitFor(() => expect(part('Faces').textContent).toMatch(/610 of 1,000.*About \d+ minutes to go/));
    server.on('GET /api/v1/admin/settings/faces', status(503));
    await vi.advanceTimersByTimeAsync(5_100);
    expect(part('Faces').textContent).toContain('610 of 1,000');
  });

  it('says that the results of a trial wait for somebody', async () => {
    const tried = { ...entry, trial: 10 };
    fakeServer({ ...answers, 'GET /api/v1/queue': { entries: [tried, { ...tried, id: 'g', name: 'Sea', done: 9 }], writers: [] } });
    render(Progress, { auth: session(), config });
    const holidays = await waitFor(() => part('Descriptions: Holidays'));
    expect(holidays.textContent).toContain('The trial is finished. Look at the results, and then let the other 30 photos follow.');
    expect(holidays.textContent).not.toContain('Waiting for a connected program.');
    expect(part('Descriptions: Sea').textContent).toContain('Waiting for a connected program.');
  });

  it('goes on with the rest while one part gets no answer', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    onTestFinished(() => void vi.useRealTimers());
    const server = fakeServer({ ...answers, 'GET /api/v1/admin/settings/previews': () => new Promise(() => {}) });
    render(Progress, { auth: session(), config });
    await waitFor(() => expect(part('Faces').textContent).toContain('600 of 1,000'));
    server.on('GET /api/v1/admin/settings/faces', { ...faces, waiting: 390 });
    await vi.advanceTimersByTimeAsync(5_100);
    await waitFor(() => expect(part('Faces').textContent).toContain('610 of 1,000'));
  });

  it('asks only for what this person may know', async () => {
    const server = fakeServer({ 'GET /api/v1/sources': { sources: [] } });
    render(Progress, { auth: session({ user: { system_role: 'user' }, memberships: [{ ...library, role: 'viewer' }] }), config });
    expect(await screen.findByText(/^Nothing is going on\./)).toBeTruthy();
    expect(server.requests.map(({ path }) => path)).toEqual(['/api/v1/sources']);
  });
});
