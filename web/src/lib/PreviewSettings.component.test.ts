import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import PreviewSettings from './PreviewSettings.svelte';
import type { Meanings } from './preview-choice/api';
import { fakeServer, status, type RecordedRequest } from '../test/fake-server';
import { session } from '../test/fixtures';

const path = '/api/v1/admin/settings/previews';
const usual = { format: 'jpeg', quality: 'balanced', large_in_advance: false, waiting: 0, failed: 0, others: 0, photos: 100_000 };

const meanings = (more: Partial<Meanings> = {}): Meanings => ({
  photos: 100_000, ready: 100_000, measured: false, free_bytes: 200e9,
  choices: [
    { format: 'jpeg', quality: 'balanced', large_in_advance: false, bytes: 15.2e9, more_bytes: 0, again_bytes: 18e9, seconds: 70_000, opens_ms: 330, first_opens_ms: 1350 },
    { format: 'jpeg', quality: 'balanced', large_in_advance: true, bytes: 75.4e9, more_bytes: 60.2e9, again_bytes: 75.4e9, seconds: 130_000, opens_ms: 330, first_opens_ms: 330 },
    { format: 'jxl', quality: 'balanced', large_in_advance: false, bytes: 12.1e9, more_bytes: 0, again_bytes: 14e9, seconds: 70_000, opens_ms: 310, first_opens_ms: 1350 }
  ],
  ...more
});

async function show(current: Partial<typeof usual> = {}, more?: Partial<Meanings>) {
  const state = { ...usual, ...current };
  const server = fakeServer({
    [`GET ${path}`]: () => ({ ...state }),
    [`GET ${path}/choices`]: meanings(more),
    [`PUT ${path}`]: ({ body }: RecordedRequest) => Object.assign(state, body, { others: 1200 }),
    [`POST ${path}/retry`]: { ...state, waiting: state.failed, failed: 0 },
    [`POST ${path}/remake`]: { ...state, waiting: 900 }
  });
  render(PreviewSettings, { auth: session() });
  const advance = screen.getByRole<HTMLInputElement>('checkbox', { name: /large previews in advance/ });
  await waitFor(() => expect(advance.closest('fieldset')?.disabled).toBe(false));
  return { server, advance, user: userEvent.setup() };
}

const save = () => screen.getByRole<HTMLButtonElement>('button', { name: 'Save' });
const fact = (name: string) => screen.getByText(name).nextElementSibling?.textContent?.trim();

describe('preview settings', () => {
  it('says what a choice means before it is saved, and what becomes of the previews from before', async () => {
    const { server, advance, user } = await show();
    expect(await screen.findByText('For your 100,000 photos')).toBeTruthy();
    expect(fact('Disk space')).toBe('about 15 GB');
    expect(fact('Opening a photo')).toBe('0.3 seconds, the first time 1.4 seconds');
    expect(save().disabled).toBe(true);

    await user.click(advance);
    expect(fact('Disk space')).toBe('about 75 GB, 60 GB more than now');
    expect(fact('Making all of them')).toBe('about 2 days');
    expect(fact('Opening a photo')).toBe('0.3 seconds');
    expect(server.calls(`PUT ${path}`)).toHaveLength(0);

    await user.click(save());
    expect(await screen.findByText(/^Saved/)).toBeTruthy();
    expect(server.calls(`PUT ${path}`).map((request) => request.body)).toEqual([{ format: 'jpeg', quality: 'balanced', large_in_advance: true }]);
    expect(screen.getByText(/^1,200 photos have previews from another choice/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Make these again' }));
    expect(await screen.findByText('900 photos are waiting for previews.')).toBeTruthy();
  });

  it('keeps an open choice while the page follows the work, and when saving fails', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = await show();
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const jxl = screen.getByRole<HTMLInputElement>('radio', { name: /^JPEG XL/ });
    await user.click(jxl);
    await vi.advanceTimersByTimeAsync(5_100);
    expect(server.calls(`GET ${path}`).length).toBeGreaterThan(1);
    expect(jxl.checked).toBe(true);
    server.on(`PUT ${path}`, status(503));
    await user.click(save());
    expect((await screen.findByRole('alert')).textContent).toContain('could not be saved');
    expect(jxl.checked).toBe(true);
    vi.useRealTimers();
  });

  it('warns when there is not enough space, and does without the numbers if they are not there', async () => {
    // Less is free than all previews take, but they are there already.
    const { advance, user } = await show({}, { free_bytes: 10e9 });
    await screen.findByText('For your 100,000 photos');
    expect(screen.queryByText(/are free where/)).toBeNull();
    await user.click(advance);
    expect(screen.getByText('Only 10 GB are free where the previews are kept.')).toBeTruthy();
  });

  it('warns when the files from before leave no space to make them again', async () => {
    const { user } = await show({}, { free_bytes: 10e9 });
    const warning = await screen.findByText(/for another week, so this takes about 18 GB more for a while\. Only 10 GB are free\./);
    // Another choice has to be saved first, and has a warning of its own.
    await user.click(screen.getByRole('radio', { name: /^JPEG XL/ }));
    expect(warning.isConnected).toBe(false);
  });

  it('counts only the previews from another choice if only these are made again', async () => {
    await show({ others: 50_000 }, { free_bytes: 7e9 });
    expect(await screen.findByText(/this takes about 9 GB more for a while/)).toBeTruthy();
  });

  it('warns also when the photos have come, or the disk has got full, since the page was opened', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = await show({ photos: 0 }, { photos: 0, ready: 0, free_bytes: 10e9, choices: meanings().choices.map((one) => ({ ...one, bytes: 0, again_bytes: 0 })) });
    await vi.advanceTimersByTimeAsync(5_100);
    expect(server.calls(`GET ${path}/choices`)).toHaveLength(1);
    server.on(`GET ${path}`, usual);
    server.on(`GET ${path}/choices`, meanings({ free_bytes: 17e9 }));
    await vi.advanceTimersByTimeAsync(5_100);
    expect(await screen.findByText(/Only 17 GB are free\./)).toBeTruthy();
    server.on(`GET ${path}/choices`, meanings({ free_bytes: 6e9 }));
    await vi.advanceTimersByTimeAsync(5_100);
    expect(server.calls(`GET ${path}/choices`)).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(await screen.findByText(/Only 6 GB are free\./)).toBeTruthy();
    vi.useRealTimers();
  });

  it('waits for slow numbers before it asks for them again', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = await show({}, { photos: 0, ready: 0 });
    await vi.advanceTimersByTimeAsync(10);
    const { promise, resolve } = Promise.withResolvers<Meanings>();
    server.on(`GET ${path}/choices`, () => promise);
    await vi.advanceTimersByTimeAsync(90_000);
    expect(server.calls(`GET ${path}/choices`)).toHaveLength(2);
    resolve(meanings());
    expect(await screen.findByText('For your 100,000 photos')).toBeTruthy();
    vi.useRealTimers();
  });

  it('does not warn when there is space for both', async () => {
    await show({ others: 50_000 }, { free_bytes: 10e9 });
    await screen.findByText('For your 100,000 photos');
    expect(screen.queryByText(/are free/)).toBeNull();
  });

  it('can be used without the numbers', async () => {
    const server = fakeServer({ [`GET ${path}`]: usual, [`GET ${path}/choices`]: status(503), [`PUT ${path}`]: ({ body }: RecordedRequest) => ({ ...usual, ...(body as object) }) });
    render(PreviewSettings, { auth: session() });
    const user = userEvent.setup();
    await waitFor(() => expect(screen.getByRole<HTMLInputElement>('radio', { name: /^Balanced/ }).checked).toBe(true));
    await user.click(screen.getByRole('radio', { name: /^Finest/ }));
    await user.click(save());
    await screen.findByText(/^Saved/);
    expect(server.calls(`PUT ${path}`)[0].body).toMatchObject({ quality: 'fine' });
  });

  it('no longer asks to reload the page once the setting has arrived', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = fakeServer({ [`GET ${path}`]: status(503), [`GET ${path}/choices`]: meanings() });
    render(PreviewSettings, { auth: session() });
    expect((await screen.findByRole('alert')).textContent).toContain('could not be loaded');
    server.on(`GET ${path}`, usual);
    await vi.advanceTimersByTimeAsync(5_100);
    expect(await screen.findByText('All previews are ready.')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
    vi.useRealTimers();
  });

  it('tries photos again that could not be read', async () => {
    const { user } = await show({ failed: 1 });
    expect(screen.getByText('One photo could not be read.')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText('One photo is waiting for previews.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
  });

  it('makes everything again', async () => {
    const { user } = await show();
    await user.click(screen.getByRole('button', { name: 'Make all previews again' }));
    expect(await screen.findByText('900 photos are waiting for previews.')).toBeTruthy();
  });
});

describe('comparing previews on a photo', () => {
  const samples = (asset_id: string) => ({
    asset_id, width: 2560, height: 1707, original: { address: `/${asset_id}/original`, bytes: 9e6 },
    samples: [{ quality: 'compact', address: `/${asset_id}/compact`, bytes: 402_000 }, { quality: 'balanced', address: `/${asset_id}/balanced`, bytes: 554_000 }]
  });
  const none = status(404, { error: { code: 'no_photos', message: '' } });
  const visible = () => screen.getByRole('img').getAttribute('src');

  it('shows one after the other in the same place, and the same photo in another format', async () => {
    const { server, user } = await show();
    server.on(`POST ${path}/samples`, samples('a'));
    await user.click(screen.getByRole('button', { name: 'Compare them on a photo' }));
    const part = await screen.findByRole('group', { name: 'Part of the photo at full size' });
    expect(within(part).getByRole('img').getAttribute('alt')).toBe('Original');
    await user.click(screen.getByRole('radio', { name: /Smaller files.*402 kB/ }));
    expect(visible()).toBe('/a/compact');

    await user.click(screen.getByRole('radio', { name: /^JPEG XL/ }));
    await waitFor(() => expect(server.calls(`POST ${path}/samples`)).toHaveLength(2));
    expect(server.calls(`POST ${path}/samples`).map((request) => request.body)).toEqual([{ format: 'jpeg' }, { format: 'jxl', asset_id: 'a' }]);
    expect(visible()).toBe('/a/compact');
  });

  it('waits for the pictures of one format before it asks for another', async () => {
    const { server, user } = await show();
    const { promise, resolve } = Promise.withResolvers<void>();
    let making = false;
    server.on(`POST ${path}/samples`, async ({ body }: RecordedRequest) => {
      if (making) return status(409, { error: { code: 'busy', message: '' } });
      const { format } = body as { format: string };
      making = format === 'jpeg';
      if (making) await promise;
      making = false;
      return samples(format);
    });
    await user.click(screen.getByRole('button', { name: 'Compare them on a photo' }));
    await user.click(screen.getByRole('radio', { name: /^JPEG XL/ }));
    resolve();
    await screen.findByRole('group', { name: 'Part of the photo at full size' });
    expect(visible()).toBe('/jxl/original');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('goes from photo to photo, and starts again after the last one', async () => {
    const { server, user } = await show();
    server.on(`POST ${path}/samples`, ({ body }: RecordedRequest) => {
      const { not = [] } = body as { not?: string[] };
      return not.includes('b') ? none : samples(not.includes('a') ? 'b' : 'a');
    });
    await user.click(screen.getByRole('button', { name: 'Compare them on a photo' }));
    const another = await screen.findByRole('button', { name: 'Take another photo' });
    await user.click(another);
    await waitFor(() => expect(visible()).toBe('/b/original'));
    await user.click(another);
    await waitFor(() => expect(visible()).toBe('/a/original'));
  });

  it('says so if there is no photo yet', async () => {
    const { server, user } = await show();
    server.on(`POST ${path}/samples`, none);
    await user.click(screen.getByRole('button', { name: 'Compare them on a photo' }));
    expect((await screen.findByRole('alert')).textContent).toBe('There is no photo here yet.');
  });
});
