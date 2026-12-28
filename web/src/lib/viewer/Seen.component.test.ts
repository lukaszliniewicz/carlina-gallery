import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it } from 'vitest';
import { fakeServer } from '../../test/fake-server';
import { session as signedIn, uuid } from '../../test/fixtures';
import { monthOfPhotos } from '../../test/photos';
import { session } from '../session.svelte';
import Seen from './Seen.svelte';

const photo = { ...monthOfPhotos('2026-07', 1)[0], id: uuid(5), version: uuid(6) };
const by = { model: 'Some Model', at: '2026-12-20T10:00:00Z' };
const details = (change: boolean) => ({
  photo, file: { type: 'image/jpeg', size: 1000 }, tags: [], albums: [], may: { change, correct: false, trash: false, download: true },
  description: { text: 'Two boats', ...by },
  text: { text: 'HEL 24', ...by },
  landmarks: { names: ['Hel Lighthouse', 'Pier'], ...by }
});
const address = `GET /api/v1/photos/${photo.id}`;
const changes = 'POST /api/v1/photos/changes';
const outcome = (changed: number) => ({ changed, unchanged: 0, refused: [], refused_total: 1 - changed, pending: false });

beforeEach(() => session.signedIn(signedIn()));

describe('what a model has seen', () => {
  it('asks only when somebody opens it, and takes corrections', async () => {
    const server = fakeServer({ [address]: details(true), [changes]: outcome(1) });
    const user = userEvent.setup();
    render(Seen, { photo, description: 'Two boats', readonly: false });
    expect(server.requests).toEqual([]);
    await user.click(screen.getByText('Description by AI'));
    expect(await screen.findByText('Some Model, 20 December 2026')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Remove Hel Lighthouse' }));
    await waitFor(() => expect(server.calls(address)).toHaveLength(2));
    expect(server.calls(changes)[0].body).toEqual({ photos: [photo.id], change: { landmarks: ['Pier'] } });

    await user.click(screen.getByRole('button', { name: 'Change the text in the photo' }));
    await user.clear(screen.getByLabelText('Text in the photo'));
    await user.type(screen.getByLabelText('Text in the photo'), 'HEL 42');
    server.on(changes, outcome(0));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toBe('This could not be saved. Try again.');
    expect(screen.getByLabelText<HTMLTextAreaElement>('Text in the photo').value).toBe('HEL 42');
    expect(server.calls(changes)[1].body).toEqual({ photos: [photo.id], change: { text: 'HEL 42' } });
  });

  it('only shows it to somebody who may not change it', async () => {
    fakeServer({ [address]: details(false) });
    render(Seen, { photo, description: 'Two boats', readonly: false });
    await userEvent.setup().click(screen.getByText('Description by AI'));
    expect(await screen.findByText('HEL 24')).toBeTruthy();
    expect(screen.queryByRole('button')).toBeNull();
  });
});
