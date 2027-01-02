import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, type RecordedRequest } from '../../test/fake-server';
import Search from './Search.svelte';
import { keepUsual, usual } from './usual';

const goto = vi.hoisted(() => vi.fn());
vi.mock('$app/navigation', async (original) => ({ ...(await original()), goto }));

beforeEach(() => {
  goto.mockReset();
  localStorage.clear();
  history.pushState({}, '', '/');
});

const home = { key: 'home', name: 'd1-2b', loading_seconds: 4, levels: [{ photos: 20, seconds: 5 }, { photos: 60, seconds: 15 }, { photos: 170, seconds: 40 }], fits: 0.7 };
const other = { ...home, key: 'attic', name: 'd3-mini' };

function serve({ models = [home], knowing = true } = {}) {
  return fakeServer({
    'GET /api/v1/photos/looks': { models },
    'GET /api/v1/photos/labels': { labels: [{ kind: 'album', label: 'Summer', condition: { album: 'a' } }] },
    'GET /api/v1/photos/suggestions': ({ query }: RecordedRequest) => ({ suggestions: query.get('kind') === 'meaning'
      ? (knowing ? [{ kind: 'meaning', label: 'photo', condition: { meaning: 'photo' } }] : [])
      : [
          { kind: 'person', label: 'Anna', condition: { person: 'p' }, photos: 12 }, { kind: 'album', label: 'Summer', condition: { album: 'a' }, photos: 3 },
          ...(query.get('text') ? [{ kind: 'meaning', label: query.get('text'), condition: { meaning: query.get('text') } }] : [])
        ].filter(({ label }) => label!.toLowerCase().includes(query.get('text')!.toLowerCase())) })
  });
}

async function open() {
  const user = userEvent.setup();
  render(Search);
  await user.click(screen.getByRole('button', { name: 'Search with more choices' }));
  const dialog = await screen.findByRole('dialog', { name: 'Search' });
  return { user, dialog, go: () => user.click(screen.getByRole('button', { name: 'Search' })) };
}

describe('the window for a search', () => {
  it('puts a text and everything else into one address', async () => {
    const server = serve();
    const { user, go } = await open();
    await user.type(screen.getByLabelText('Look for'), 'a boat');
    await user.selectOptions(await screen.findByLabelText('How thoroughly'), 'Look again at the best 60, 15 seconds');
    await user.click(await screen.findByRole('button', { name: 'Anna' }));
    await user.type(screen.getByLabelText('Person, place, tag, album, folder or camera'), 'summ');
    // What a photo shows is no condition of this kind.
    await waitFor(() => expect(screen.queryByRole('button', { name: /^Photos that show/ })).toBeNull());
    await waitFor(() => expect(server.requests.some(({ query }) => query.get('text') === 'summ')).toBe(true));
    await user.keyboard('{Enter}');
    expect(goto).not.toHaveBeenCalled();
    expect(await screen.findByRole('button', { name: 'Remove Summer' })).toBeTruthy();
    await user.type(screen.getByLabelText('Taken from'), '2024-07-01');
    await user.selectOptions(screen.getByLabelText('Stars'), '3 or more');
    await user.selectOptions(screen.getByLabelText('Kind of file'), 'RAW');
    await user.click(screen.getByRole('checkbox', { name: 'Favourites' }));
    await user.click(screen.getByRole('checkbox', { name: 'Without a place' }));
    await waitFor(() => expect(JSON.parse(server.requests.at(-1)!.query.get('selection')!)).toEqual({ all: [
      { favourite: 'mine' }, { person: 'p' }, { album: 'a' }, { taken: { from: '2024-07-01' } }, { rating: { min: 3 } }, { type: 'raw' }, { not: { located: true } }
    ] }));
    await go();
    expect(goto).toHaveBeenLastCalledWith('/favourites?meaning=a+boat&person=p&in-album=a&taken=2024-07-01..&is=three-stars&is=raw&is=no-place&look=60');
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(usual()).toBeUndefined();
  });

  it('begins with what the page has, and can take it away', async () => {
    serve({ models: [home, other] });
    history.pushState({}, '', '/?meaning=boats&area=1,2,3,4&in-album=a&taken=2024-07-01..2024-07-14&type=jpg&is=two-stars&is=recent&order=newest&look=50&with=attic');
    const { user, go } = await open();
    const value = (label: string) => screen.getByLabelText<HTMLInputElement>(label).value;
    expect(['Look for', 'Taken from', 'Until', 'Stars', 'Kind of file'].map(value)).toEqual(['boats', '2024-07-01', '2024-07-14', 'two-stars', 'jpg']);
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Added in the last 30 days' }).checked).toBe(true);
    expect(await screen.findByRole('button', { name: 'Remove Summer' })).toBeTruthy();
    // 50 is near to 60, and the address has the model.
    await waitFor(() => expect(value('How thoroughly')).toBe('60'));
    expect(value('Model for that')).toBe('attic');
    await user.click(screen.getByRole('button', { name: 'Remove Part of the map' }));
    await go();
    expect(goto).toHaveBeenLastCalledWith('/?meaning=boats&in-album=a&taken=2024-07-01..2024-07-14&is=two-stars&type=jpg&is=recent&order=newest&look=60&with=attic');
  });

  it('leaves out what somebody turns round', async () => {
    serve();
    history.pushState({}, '', '/?in-album=a&-type=jpg&-is=two-stars');
    const { user, go } = await open();
    // The fields are for what the photos have.
    expect([screen.getByLabelText<HTMLSelectElement>('Kind of file').value, screen.getByLabelText<HTMLSelectElement>('Stars').value]).toEqual(['', '']);
    expect(screen.getByRole('button', { name: 'Not JPEG files' }).title).toBe('Show only these photos');
    const summer = await screen.findByRole('button', { name: 'Summer' });
    expect(summer.title).toBe('Leave these photos out');
    await user.click(summer);
    await user.click(screen.getByRole('button', { name: 'Remove Not Two stars or more' }));
    expect(screen.getByRole('button', { name: 'Not Summer' })).toBeTruthy();
    await go();
    expect(goto).toHaveBeenLastCalledWith('/?-in-album=a&-type=jpg');
  });

  it('keeps the other one when one of two things is gone', async () => {
    serve();
    history.pushState({}, '', '/?in-album=a.or.gone');
    const { user, go } = await open();
    await user.click(await screen.findByRole('button', { name: 'Summer or No longer there' }));
    await go();
    expect(goto).toHaveBeenLastCalledWith('/?-in-album=a.or.gone');
  });

  it('empties everything', async () => {
    serve();
    history.pushState({}, '', '/favourites?words=boats&tag=t&type=jpg');
    const { user, go } = await open();
    expect(screen.getByLabelText<HTMLSelectElement>('Where to look').value).toBe('words');
    await user.click(screen.getByRole('button', { name: 'Clear' }));
    await go();
    expect(goto).toHaveBeenLastCalledWith('/');
  });

  it('offers only what this gallery can do', async () => {
    serve({ models: [], knowing: false });
    const { user, go } = await open();
    await waitFor(() => expect(screen.queryByLabelText('Where to look')).toBeNull());
    await user.type(screen.getByLabelText('Look for'), 'boats');
    await go();
    expect(goto).toHaveBeenLastCalledWith('/?words=boats');
  });

  it('remembers how somebody always searches, and Enter follows that', async () => {
    serve();
    const { user, go } = await open();
    await user.type(screen.getByLabelText('Look for'), 'boats');
    await user.selectOptions(await screen.findByLabelText('How thoroughly'), 'Look again at the best 20, 5 seconds');
    await user.click(screen.getByRole('checkbox', { name: /^Always search like this/ }));
    await go();
    expect(usual()).toEqual({ in: 'meaning', look: 20 });
    const field = screen.getByRole('combobox', { name: 'Search' });
    await user.type(field, 'sunset{Enter}');
    expect(goto).toHaveBeenLastCalledWith('/?meaning=sunset&look=20');
    await user.type(field, 'sunset');
    await waitFor(() => expect(screen.getAllByRole('option').slice(0, 2).map(({ textContent }) => textContent?.trim())).toEqual(['Photos that show “sunset”', 'Everything with “sunset”']));

    await user.click(screen.getByRole('button', { name: 'Search with more choices' }));
    expect((await screen.findByLabelText<HTMLInputElement>('Look for')).value).toBe('sunset');
    await user.click(screen.getByRole('checkbox', { name: /^Always search like this/ }));
    await go();
    expect(usual()).toBeUndefined();
  });

  it('forgets what it cannot read', () => {
    localStorage.setItem('usual-search', 'in=nowhere&look=20');
    expect(usual()).toBeUndefined();
    localStorage.setItem('usual-search', 'in=meaning&look=many&with=x');
    expect(usual()).toEqual({ in: 'meaning' });
    keepUsual({ in: 'words' });
    expect(usual()).toEqual({ in: 'words' });
  });
});
