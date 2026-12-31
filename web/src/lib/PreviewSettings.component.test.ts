import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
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
    { format: 'jpeg', quality: 'balanced', large_in_advance: false, score: 75, encoder_quality: 79, bytes: 15.2e9, more_bytes: 0, again_bytes: 18e9, seconds: 70_000, opens_ms: 330, first_opens_ms: 1350 },
    { format: 'jpeg', quality: 'balanced', large_in_advance: true, score: 75, encoder_quality: 79, bytes: 75.4e9, more_bytes: 60.2e9, again_bytes: 75.4e9, seconds: 130_000, opens_ms: 330, first_opens_ms: 330 },
    { format: 'jxl', quality: 'balanced', large_in_advance: false, score: 75, encoder_quality: 76, bytes: 12.1e9, more_bytes: 0, again_bytes: 14e9, seconds: 70_000, opens_ms: 310, first_opens_ms: 1350 }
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

  it('takes a number of its own, and says at once what it means', async () => {
    const own = (encoder_quality: number, score: number, bytes: number) => ({ ...meanings().choices[0], quality: `q${encoder_quality}` as const, encoder_quality, score, bytes });
    const named = [{ ...meanings().choices[0], quality: 'compact' as const, encoder_quality: 68 }, { ...meanings().choices[0], quality: 'fine' as const, encoder_quality: 88 }];
    const { server, user } = await show({}, { choices: [...meanings().choices, ...named, own(84, 78, 17e9), { ...own(84, 78, 82e9), large_in_advance: true }, own(95, 0, 26e9)] });
    await screen.findByText('For your 100,000 photos');
    await user.click(screen.getByText('Advanced'));
    const slider = screen.getByRole<HTMLInputElement>('slider', { name: 'Number for the quality' });
    const mine = screen.getByRole<HTMLInputElement>('radio', { name: /^A number of your own/ });
    // It starts at the number behind the name that applies.
    expect([slider.value, mine.checked]).toEqual(['79', false]);
    expect(screen.getByText('For JPEG, “Smaller files” stands for 68, “Balanced” for 79 and “Finest” for 88.')).toBeTruthy();

    await fireEvent.input(slider, { target: { value: '95' } });
    expect(screen.getByText(/^No score was measured/)).toBeTruthy();
    await fireEvent.input(slider, { target: { value: '84' } });
    expect(mine.checked).toBe(true);
    expect(screen.getByRole<HTMLInputElement>('radio', { name: /^Balanced/ }).checked).toBe(false);
    expect(screen.getByText(/^That is a score of about 78\.\s+A large preview takes about 650 kB\.$/)).toBeTruthy();
    expect(fact('Disk space')).toBe('about 17 GB, 1.8 GB more than now');
    await user.click(save());
    await screen.findByText(/^Saved/);
    expect(server.calls(`PUT ${path}`)[0].body).toEqual({ format: 'jpeg', quality: 'q84', large_in_advance: false });
  });

  it('shows the own number that applies', async () => {
    await show({ quality: 'q84' });
    await waitFor(() => expect(screen.getByRole<HTMLInputElement>('slider', { name: 'Number for the quality' }).value).toBe('84'));
    expect(screen.getByRole('slider').closest('details')?.open).toBe(true);
  });

  it('keeps the own number closed for somebody who has closed it', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { server } = await show({ quality: 'q84' });
    const details = await waitFor(() => screen.getByRole('slider').closest('details')!);
    await waitFor(() => expect(details.open).toBe(true));
    details.open = false;
    await fireEvent(details, new Event('toggle'));
    const before = server.calls(`GET ${path}`).length;
    await vi.advanceTimersByTimeAsync(5_100);
    expect(server.calls(`GET ${path}`).length).toBeGreaterThan(before);
    expect(details.open).toBe(false);
    vi.useRealTimers();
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
  const sizes = { compact: 402_000, balanced: 554_000, fine: 780_000 };
  const samples = (asset_id: string, format: string, version = '1') => ({
    asset_id, version, width: 2560, height: 1707, original: { address: `/${asset_id}/original`, bytes: 9e6 },
    samples: Object.entries(sizes).map(([quality, bytes]) => ({ quality, address: `/${asset_id}/${format}/${quality}`, bytes }))
  });
  type Wanted = { format: string; asset_id?: string; not?: string[] };
  const none = status(404, { error: { code: 'no_photos', message: '' } });
  const visible = () => screen.getAllByRole('img').map((picture) => picture.getAttribute('src')).sort();
  const side = (name: 'left' | 'right') => screen.getByRole<HTMLSelectElement>('combobox', { name: `Picture on the ${name}` });

  async function compare(answer: (wanted: Wanted) => unknown, current?: Partial<typeof usual>) {
    const shown = await show(current);
    shown.server.on(`POST ${path}/samples`, ({ body }: RecordedRequest) => answer(body as Wanted));
    await shown.user.click(screen.getByRole('button', { name: 'Compare them on a photo' }));
    return { ...shown, asked: () => shown.server.calls(`POST ${path}/samples`).map((request) => request.body) };
  }

  it('shows the present choice beside the original, and has both formats after asking once for each', async () => {
    const { user, asked } = await compare(({ format, asset_id = 'a' }) => samples(asset_id, format), { quality: 'fine' });
    await waitFor(() => expect(visible()).toEqual(['/a/jpeg/fine', '/a/original']));
    await waitFor(() => expect(asked()).toEqual([{ format: 'jpeg' }, { format: 'jxl', asset_id: 'a' }]));

    await user.selectOptions(side('left'), 'jxl compact');
    expect(visible()).toEqual(['/a/jpeg/fine', '/a/jxl/compact']);
    await user.click(screen.getByRole('button', { name: 'Side by side' }));
    expect(screen.queryByRole('slider', { name: 'Line between the two pictures' })).toBeNull();
    expect(visible()).toEqual(['/a/jpeg/fine', '/a/jxl/compact']);
    expect(asked()).toHaveLength(2);
  });

  it('shows a number of its own beside the names', async () => {
    const { user, asked } = await compare(({ format, asset_id = 'a' }) => {
      const made = samples(asset_id, format);
      return { ...made, samples: [...made.samples, { quality: 'q84', address: `/${asset_id}/${format}/q84`, bytes: 650_000 }] };
    }, { quality: 'q84' });
    await waitFor(() => expect(visible()).toEqual(['/a/jpeg/q84', '/a/original']));
    await waitFor(() => expect(asked()).toEqual([{ format: 'jpeg', quality: 'q84' }, { format: 'jxl', asset_id: 'a', quality: 'q84' }]));
    expect(within(side('left')).getByRole('option', { name: 'Quality 84, JPEG XL, 650 kB' })).toBeTruthy();
    await user.selectOptions(side('left'), 'jpeg fine');
    expect(visible()).toEqual(['/a/jpeg/fine', '/a/jpeg/q84']);
  });

  it('changes places instead of showing one picture twice', async () => {
    const { user } = await compare(({ format, asset_id = 'a' }) => samples(asset_id, format));
    await waitFor(() => expect(visible()).toEqual(['/a/jpeg/balanced', '/a/original']));
    await user.selectOptions(side('left'), 'jpeg balanced');
    expect([side('left').value, side('right').value]).toEqual(['jpeg balanced', 'original']);
  });

  it('takes over a picture as the choice, which is saved as usual', async () => {
    const { server, user, asked } = await compare(({ format, asset_id = 'a' }) => samples(asset_id, format));
    await waitFor(() => expect(asked()).toHaveLength(2));
    await user.selectOptions(side('right'), 'jxl balanced');
    await user.click(screen.getByRole('button', { name: 'Use this one' }));
    expect(screen.getByRole<HTMLInputElement>('radio', { name: /^JPEG XL/ }).checked).toBe(true);
    expect(server.calls(`PUT ${path}`)).toHaveLength(0);
    await user.click(save());
    await screen.findByText(/^Saved/);
    expect(server.calls(`PUT ${path}`)[0].body).toMatchObject({ format: 'jxl', quality: 'balanced' });
  });

  it('moves the line with the keyboard', async () => {
    const { user } = await compare(({ format, asset_id = 'a' }) => samples(asset_id, format));
    const line = await screen.findByRole('slider', { name: 'Line between the two pictures' });
    line.focus();
    await user.keyboard('{ArrowRight}{ArrowRight}{ArrowLeft}');
    expect(line.getAttribute('aria-valuenow')).toBe('52');
  });

  it('goes from photo to photo, and starts again after the last one', async () => {
    const { user } = await compare(({ format, asset_id, not = [] }) =>
      asset_id ? samples(asset_id, format) : not.includes('b') ? none : samples(not.includes('a') ? 'b' : 'a', format));
    const another = await screen.findByRole('button', { name: 'Take another photo' });
    await user.click(another);
    await waitFor(() => expect(visible()).toEqual(['/b/jpeg/balanced', '/b/original']));
    await user.click(screen.getByRole('button', { name: 'Take another photo' }));
    await waitFor(() => expect(visible()).toEqual(['/a/jpeg/balanced', '/a/original']));
  });

  it('starts again when the file has changed between the two formats', async () => {
    let version = 1;
    const { asked } = await compare(({ format, asset_id = 'a' }) => {
      if (format === 'jxl' && version === 1) version = 2;
      return samples(asset_id, format, String(version));
    });
    await waitFor(() => expect(asked()).toEqual([
      { format: 'jpeg' }, { format: 'jxl', asset_id: 'a' }, { format: 'jpeg', asset_id: 'a' }, { format: 'jxl', asset_id: 'a' }
    ]));
    await waitFor(() => expect(side('left').querySelector<HTMLOptionElement>('[value="jxl fine"]')?.disabled).toBe(false));
  });

  it('asks for nothing more once it is closed', async () => {
    let finish = () => {};
    const slow = new Promise<void>((resolve) => (finish = resolve));
    const { user, asked } = await compare(async ({ format, asset_id = 'a' }) => {
      if (format === 'jxl') await slow;
      return samples(asset_id, format);
    });
    await waitFor(() => expect(asked()).toHaveLength(2));
    await user.click(await screen.findByRole('button', { name: 'Take another photo' }));
    screen.getByRole('dialog').dispatchEvent(new Event('close'));
    finish();
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(asked()).toHaveLength(2);
  });

  it('reaches 100% and at most 200% also on a screen with small pixels', async () => {
    vi.stubGlobal('devicePixelRatio', 4);
    vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(1000);
    const { user } = await compare(({ format, asset_id = 'a' }) => samples(asset_id, format));
    const pressed = (name: string) => screen.getByRole('button', { name }).getAttribute('aria-pressed');
    await waitFor(() => expect(visible()).toHaveLength(2));
    await user.click(screen.getByRole('button', { name: '200%' }));
    expect(pressed('200%')).toBe('true');
    screen.getByRole('group', { name: 'The photo in both qualities' }).focus();
    await user.keyboard('++++');
    expect(pressed('200%')).toBe('true');
    await user.click(screen.getByRole('button', { name: '100%' }));
    expect(pressed('100%')).toBe('true');
  });

  it('says so if there is no photo yet', async () => {
    await compare(() => none);
    expect((await screen.findByRole('alert')).textContent).toBe('There is no photo here yet.');
  });

  it('explains what is behind the names, and how much space large previews add', async () => {
    const { user } = await show();
    expect(await screen.findByText(/For your 100,000 photos, that is about 60 GB more\./)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: /what the three qualities mean/ }));
    const row = screen.getByRole('row', { name: /^Balanced/ });
    expect(within(row).getAllByRole('cell').map((cell) => cell.textContent)).toEqual(['75', '79', '']);
  });
});
