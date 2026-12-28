import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { expect, it, vi } from 'vitest';
import { fakeServer } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos } from '../../test/photos';
import { session } from '../session.svelte';
import Moves from './Moves.svelte';

it('says what could not be moved, and tries it again', async () => {
  session.signedIn(signedIn());
  const [first, second] = monthOfPhotos('2026-07', 2);
  const server = fakeServer({
    'GET /api/v1/photos/trash/problems': { pending: 1, problems: [
      { photo: first, tried: 'trash', reason: 'refused', at: '2026-12-27T10:00:00Z' }, { photo: second, tried: 'restore', reason: 'unknown', at: '2026-12-27T09:00:00Z' }
    ] },
    'POST /api/v1/previews/requests': { photos: [] },
    'POST /api/v1/photos/changes': { changed: 1, unchanged: 0, refused: [], refused_total: 0, pending: true }
  });
  render(Moves);
  expect(await screen.findByText('1 photo is still being moved.')).toBeTruthy();
  const [one, other] = screen.getAllByRole('listitem').map(({ textContent }) => textContent);
  expect(one).toMatch(/It is not in the trash\. Nextcloud refused\./);
  expect(other).toMatch(/It is still in the trash\. The gallery could not find out what became of its file\./);
  server.on('GET /api/v1/photos/trash/problems', { pending: 2, problems: [] });
  await userEvent.setup().click(screen.getByRole('button', { name: 'Try again' }));
  await vi.waitFor(() => expect(server.calls('POST /api/v1/photos/changes').map(({ body }) => body)).toEqual([
    { photos: [first.id], change: { trash: true } }, { photos: [second.id], change: { restore: true } }
  ]));
  expect(await screen.findByText('2 photos are still being moved.')).toBeTruthy();
  expect(screen.queryByRole('listitem')).toBeNull();
});
