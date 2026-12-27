import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import GalleryView from './GalleryView.svelte';
import { fakeServer } from '../test/fake-server';
import { library, photo, viewerRoutes, timeline } from '../test/fixtures';

const first = photo(1, 'meadow.jpg');

function show(...pages: ReturnType<typeof timeline>[]) {
  let page = 0;
  const server = fakeServer({
    'GET /api/v1/gallery/timeline': () => pages[Math.min(page++, pages.length - 1)],
    'GET /api/v1/source-intake-activity': { state: 'no_source' },
    ...viewerRoutes(first)
  });
  const view = render(GalleryView, {
    libraryIDs: [library.library_id],
    editableLibraryIDs: [library.library_id],
    sourceMutationEnabled: true,
    sourceMutationBatchesEnabled: true,
    csrfToken: 'test-csrf-token',
    uploadedPhotoCount: 0
  });
  const loads = () => server.calls('GET /api/v1/gallery/timeline').length;
  return { server, view, loads, user: userEvent.setup() };
}

const uploaded = () => timeline(photo(2, 'harbour.jpg'), first);

describe('finished uploads', () => {
  it('leave the open photo and the list alone until asked for', async () => {
    const { view, loads, user } = show(timeline(first), uploaded());
    await user.click(await screen.findByRole('button', { name: 'Open meadow.jpg' }));

    await view.rerender({ uploadedPhotoCount: 2 });

    expect(screen.getByRole('dialog', { name: 'meadow.jpg' })).toBeTruthy();
    expect(screen.getByText('2 uploaded photographs are ready.')).toBeTruthy();
    expect(loads()).toBe(1);
    await user.click(screen.getByRole('button', { name: 'Close review workspace' }));
    await user.click(screen.getByRole('button', { name: 'Show them' }));
    expect(await screen.findByRole('button', { name: 'Open harbour.jpg' })).toBeTruthy();
  });

  it('keep a selection until the person shows them', async () => {
    const { view, loads, user } = show(timeline(first), uploaded());
    await screen.findByRole('button', { name: 'Open meadow.jpg' });
    await user.click(screen.getByRole('button', { name: 'Select photographs' }));
    await user.click(screen.getByRole('checkbox', { name: 'Select meadow.jpg' }));

    await view.rerender({ uploadedPhotoCount: 1 });

    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Select meadow.jpg' }).checked).toBe(true);
    expect(screen.getByText(/Showing them clears your selection/)).toBeTruthy();
    expect(loads()).toBe(1);
    await user.click(screen.getByRole('button', { name: 'Show it' }));
    expect(await screen.findByRole('button', { name: 'Open harbour.jpg' })).toBeTruthy();
    expect(loads()).toBe(2);
  });

  it('appear when the upload window closes', async () => {
    const { view, loads } = show(timeline(first), uploaded());
    await screen.findByRole('button', { name: 'Open meadow.jpg' });
    await view.rerender({ uploadOpen: true });
    await view.rerender({ uploadedPhotoCount: 1 });
    expect(loads()).toBe(1);

    await view.rerender({ uploadOpen: false });

    expect(await screen.findByRole('button', { name: 'Open harbour.jpg' })).toBeTruthy();
    expect(loads()).toBe(2);
  });

  it('keep a selection when the upload window closes', async () => {
    const { view, loads, user } = show(timeline(first), uploaded());
    await screen.findByRole('button', { name: 'Open meadow.jpg' });
    await user.click(screen.getByRole('button', { name: 'Select photographs' }));
    await user.click(screen.getByRole('checkbox', { name: 'Select meadow.jpg' }));
    await view.rerender({ uploadOpen: true });
    await view.rerender({ uploadedPhotoCount: 1 });

    await view.rerender({ uploadOpen: false });

    expect(await screen.findByRole('button', { name: 'Show it' })).toBeTruthy();
    expect(loads()).toBe(1);
  });

  it('appear by themselves in an empty timeline', async () => {
    const { view, loads } = show(timeline(), uploaded());
    await screen.findByText('No ready photographs yet');

    await view.rerender({ uploadedPhotoCount: 2 });

    expect(await screen.findByRole('button', { name: 'Open harbour.jpg' })).toBeTruthy();
    expect(loads()).toBe(2);
  });
});

describe('moving several photos to trash', () => {
  it('asks first, and Cancel sends nothing', async () => {
    const { server, user } = show(timeline(first));
    await screen.findByRole('button', { name: 'Open meadow.jpg' });
    await user.click(screen.getByRole('button', { name: 'Select photographs' }));
    await user.click(screen.getByRole('checkbox', { name: 'Select meadow.jpg' }));

    await user.click(screen.getByRole('button', { name: 'Move selected to Trash' }));
    const question = screen.getByText('Move 1 selected photographs to Trash?');
    await user.click(within(question.parentElement!).getByRole('button', { name: 'Cancel' }));

    await waitFor(() => expect(screen.queryByText('Move 1 selected photographs to Trash?')).toBeNull());
    expect(server.requests.filter((request) => request.method !== 'GET')).toEqual([]);
  });
});
