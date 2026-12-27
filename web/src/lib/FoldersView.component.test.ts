import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import FoldersView from './FoldersView.svelte';
import { fakeServer } from '../test/fake-server';
import { library, photo, timeline, uuid } from '../test/fixtures';

const [top, year] = [{ id: uuid(1), name: 'Photos' }, { id: uuid(2), name: '2024' }];
const place = { library: library.library_id };

function open(properties = {}) {
  const server = fakeServer({
    'GET /api/v1/folders': { folders: [{ ...top, ...place, photos: 3, kind: 'server' }] },
    [`GET /api/v1/folders/${top.id}`]: { ...top, ...place, path: [], folders: [{ ...year, photos: 2 }], photos: 1 },
    [`GET /api/v1/folders/${year.id}`]: { ...year, ...place, path: [top], folders: [], photos: 2 },
    'GET /api/v1/photos': ({ query }: { query: URLSearchParams }) => {
      const page = timeline(photo(query.has('after') ? 2 : 1));
      return { ...page, next: query.has('after') ? null : 'further' };
    }
  });
  const ontimelinefolder = vi.fn();
  render(FoldersView, { csrfToken: 'test-csrf-token', taxonomyLibraries: [library], ontimelinefolder, ...properties });
  const asked = () => server.calls('GET /api/v1/photos').map(({ query }) =>
    ({ ...Object.fromEntries(query), selection: JSON.parse(query.get('selection')!) }));
  return { asked, ontimelinefolder, user: userEvent.setup() };
}

describe('folders view', () => {
  it('goes down into a folder, pages through its photos and goes up again', async () => {
    const { asked, ontimelinefolder, user } = open();
    await user.click(await screen.findByRole('button', { name: 'Open Photos in My photos' }));
    await user.click(await screen.findByRole('button', { name: 'Open folder 2024' }));
    await user.click(await screen.findByRole('button', { name: 'Load more' }));
    await screen.findByRole('button', { name: 'Open photo-2.jpg' });
    screen.getByRole('button', { name: 'Open photo-1.jpg' });
    expect(asked()).toEqual([
      { selection: { folder: top.id, subfolders: false }, sort: 'name', limit: '60' },
      { selection: { folder: year.id, subfolders: false }, sort: 'name', limit: '60' },
      { selection: { folder: year.id, subfolders: false }, sort: 'name', limit: '60', after: 'further' }
    ]);

    await user.click(screen.getByRole('button', { name: 'Folder options' }));
    await user.click(screen.getByRole('button', { name: 'Open this folder in Timeline' }));
    expect(ontimelinefolder).toHaveBeenCalledWith({ folderID: year.id, sourceKind: 'local_readonly', path: 'Photos/2024' }, {});

    const path = within(screen.getByRole('navigation', { name: 'Folder breadcrumbs' }));
    expect(path.getByText('2024').getAttribute('aria-current')).toBe('page');
    await user.click(path.getByRole('button', { name: 'Photos' }));
    await screen.findByRole('button', { name: 'Open folder 2024' });
  });

  it('looks for photos below the folder as well when there is a filter', async () => {
    const { asked, user } = open({ initialFilter: { favorite: true } });
    await user.click(await screen.findByRole('button', { name: 'Open Photos in My photos' }));
    await waitFor(() => expect(asked()[0]!.selection).toEqual({ all: [{ folder: top.id, subfolders: true }, { favourite: 'mine' }] }));
  });
});
