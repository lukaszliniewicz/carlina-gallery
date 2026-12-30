import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { uuid } from '../../test/fixtures';
import { monthOfPhotos } from '../../test/photos';
import type { Details } from '../photos/api';
import Seen from './Seen.svelte';

const by = { model: 'Some Model', at: '2026-12-20T10:00:00Z' };
const details: Details = {
  photo: { ...monthOfPhotos('2026-07', 1)[0], id: uuid(5), version: uuid(6) },
  file: { type: 'image/jpeg', size: 1000 }, tags: [], albums: [], may: { change: true, correct: false, trash: false, download: true },
  description: { text: 'Two boats', ...by },
  text: { text: 'HEL 24', model: 'Another Model', at: '2026-12-21T10:00:00Z' },
  landmarks: { names: ['Hel Lighthouse', 'Pier'], ...by }
};

describe('what a model has seen', () => {
  it('takes corrections', async () => {
    const user = userEvent.setup();
    const onchange = vi.fn(async () => true);
    render(Seen, { details, may: true, onchange });
    await user.click(screen.getByText('Description by AI'));
    expect(screen.getByText('Two boats')).toBeTruthy();
    expect(screen.getByText('Another Model, 21 December 2026')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Remove Hel Lighthouse' }));
    expect(onchange).toHaveBeenLastCalledWith({ landmarks: ['Pier'] });

    await user.click(screen.getByRole('button', { name: 'Change the text in the photo' }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByLabelText('Text in the photo')).toBeNull());
    expect(onchange).toHaveBeenCalledTimes(1);

    await user.click(screen.getByRole('button', { name: 'Change the text in the photo' }));
    await user.clear(screen.getByLabelText('Text in the photo'));
    await user.type(screen.getByLabelText('Text in the photo'), 'HEL 42');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(onchange).toHaveBeenLastCalledWith({ text: 'HEL 42' });
  });

  it('does not bring back what somebody has just removed or written', async () => {
    const user = userEvent.setup();
    const onchange = vi.fn(async () => true);
    const page = render(Seen, { details: { ...details, landmarks: { names: ['Hel Lighthouse', 'Pier', 'Church'], ...by } }, may: true, onchange });
    await user.click(screen.getByText('Description by AI'));
    // The details are not read again between these.
    await user.click(screen.getByRole('button', { name: 'Remove Hel Lighthouse' }));
    await user.click(screen.getByRole('button', { name: 'Remove Pier' }));
    expect(onchange).toHaveBeenLastCalledWith({ landmarks: ['Church'] });
    await user.click(screen.getByRole('button', { name: 'Change the text in the photo' }));
    await user.type(screen.getByLabelText('Text in the photo'), '0');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('HEL 240')).toBeTruthy();
    // Somebody takes the last one back.
    await page.rerender({ details: { ...details, landmarks: { names: ['Pier', 'Church'], ...by } } });
    expect(screen.getByRole('button', { name: 'Remove Pier' })).toBeTruthy();
    expect(screen.getByText('HEL 24')).toBeTruthy();
  });

  it('keeps what could not be removed', async () => {
    const user = userEvent.setup();
    render(Seen, { details, may: true, onchange: async () => false });
    await user.click(screen.getByText('Description by AI'));
    await user.click(screen.getByRole('button', { name: 'Remove Pier' }));
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Remove Pier' }).disabled).toBe(false);
  });

  it('names the model that was last, to a part of a second', () => {
    render(Seen, { details: { ...details, description: { text: 'Two boats', model: 'Quick Model', at: '2026-12-21T10:00:00.5Z' } }, may: true, onchange: async () => true });
    expect(screen.getByText('Quick Model, 21 December 2026')).toBeTruthy();
  });

  it('can get a text again after somebody has emptied it', async () => {
    const user = userEvent.setup();
    const onchange = vi.fn(async () => true);
    render(Seen, { details: { ...details, text: { text: '', corrected: true } }, may: true, onchange });
    await user.click(screen.getByText('Description by AI'));
    await user.click(screen.getByRole('button', { name: 'Change the text in the photo' }));
    await user.type(screen.getByLabelText('Text in the photo'), 'HEL 42');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(onchange).toHaveBeenLastCalledWith({ text: 'HEL 42' });
  });

  it('only shows it to somebody who may not change it, also without a description', async () => {
    render(Seen, { details: { ...details, description: undefined, text: { text: 'HEL 24', corrected: true } }, may: false, onchange: async () => true });
    await userEvent.setup().click(screen.getByText('Description by AI'));
    expect(screen.getByText('HEL 24')).toBeTruthy();
    expect(screen.queryByRole('button')).toBeNull();
  });
});
