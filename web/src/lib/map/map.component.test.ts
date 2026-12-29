import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos } from '../../test/photos';
import { questionIn } from '../photos/question';
import { conditionsIn } from '../search/labels';
import { session } from '../session.svelte';
import { snapshots } from '../../test/app-navigation';
import { around, boxOf, boxOnScreen, type Group } from './api';
import Places from './Places.svelte';

describe('boxes on the map', () => {
  it.each([
    ['18.5,54.6,18.9,54.8', [18.5, 54.6, 18.9, 54.8]], ['170,-20,-170,-10', [170, -20, -170, -10]], ['1,2,3', undefined], ['1,2,3,4,5', undefined],
    ['1,,3,4', undefined], ['1,5,3,4', undefined], ['181,2,3,4', undefined], ['a,2,3,4', undefined]
  ])('reads %s', (text, box) => expect(boxOf(text)).toEqual(box));

  it('are conditions of a search, unless they make no sense', () => {
    expect(questionIn('?area=18.5,54.6,18.9,54.8')).toEqual({ selection: { place: { west: 18.5, south: 54.6, east: 18.9, north: 54.8 } } });
    expect(conditionsIn('?area=nowhere&place=Hel')).toEqual([]);
  });

  it('stay on the one world that there is', () => {
    expect(boxOnScreen(170, -10, 190, 10)).toEqual([170, -10, -170, 10]);
    expect(boxOnScreen(-541, -95, -500, 10)).toEqual([179, -90, -140, 10]);
    expect(boxOnScreen(-250, -80, 300, 80)).toEqual([-180, -80, 180, 80]);
  });

  it('hold all groups', () => {
    const [photo] = monthOfPhotos('2026-07', 1);
    const group = (...box: Group['box']): Group => ({ photos: 1, latitude: box[1], longitude: box[0], box, photo });
    expect(around([group(18, 54, 19, 55), group(12, 41, 13, 42)])).toEqual([12, 41, 19, 55]);
    expect(around([])).toBeUndefined();
  });
});

describe('places', () => {
  let server: ReturnType<typeof fakeServer>;

  beforeEach(() => {
    server = fakeServer({
      'GET /api/v1/maps/config': { style_url: '' },
      'GET /api/v1/photos/places': { places: [
        { id: 7, name: 'Hel', region: { id: 1, name: 'Pomorskie' }, country: 'PL', photos: 1204 }, { id: 9, name: 'Lazio', country: 'IT', photos: 900 },
        ...Array.from({ length: 20 }, (_, index) => ({ id: 100 + index, name: `Village ${index}`, region: { id: 1, name: 'Pomorskie' }, country: 'PL', photos: 1 }))
      ] }
    });
  });

  it('have names without a map, and an administrator can choose one', async () => {
    session.signedIn(signedIn());
    render(Places);
    expect((await screen.findByRole('link', { name: 'Hel' })).getAttribute('href')).toBe('/?place=7');
    expect(screen.getAllByRole('heading').map(({ textContent }) => textContent)).toEqual(expect.arrayContaining(['Poland 1,224', 'Pomorskie 1,224', 'Italy 900', 'Lazio 900']));
    expect(screen.getByRole('link', { name: 'Poland' }).getAttribute('href')).toBe('/?country=PL');
    expect(await screen.findByRole('link', { name: 'Choose a map' })).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Village 19' })).toBeNull();
    await userEvent.setup().click(screen.getByRole('button', { name: 'and 9 more' }));
    expect(screen.getByRole('link', { name: 'Village 19' })).toBeTruthy();
  });

  it('are all there again on the way back from one of them', async () => {
    const first = render(Places);
    await userEvent.setup().click(await screen.findByRole('button', { name: 'and 9 more' }));
    const before = snapshots.get('map')!.capture();
    first.unmount();
    render(Places);
    snapshots.get('map')!.restore(before);
    expect(await screen.findByRole('link', { name: 'Village 19' })).toBeTruthy();
  });

  it('appear by themselves when the connection is back', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    server.on('GET /api/v1/photos/places', status(503));
    render(Places);
    expect((await screen.findByRole('alert')).textContent).toContain('tries again by itself');
    server.on('GET /api/v1/photos/places', { places: [{ id: 7, name: 'Hel', country: 'PL', photos: 1 }] });
    await vi.advanceTimersByTimeAsync(5100);
    expect(await screen.findByRole('link', { name: 'Hel' })).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
    vi.useRealTimers();
  });

  it('have names even while nobody knows whether there is a map', async () => {
    server.on('GET /api/v1/maps/config', status(503));
    render(Places);
    expect(await screen.findByRole('link', { name: 'Hel' })).toBeTruthy();
    expect(screen.getByRole('alert').textContent).toContain('tries again by itself');
  });

  it('do not send anybody else to a page that is not for them', async () => {
    const other = signedIn();
    session.signedIn({ ...other, user: { ...other.user, system_role: 'user' } });
    render(Places);
    expect(await screen.findByText(/An administrator can choose one in the settings\.$/)).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Choose a map' })).toBeNull();
  });
});
