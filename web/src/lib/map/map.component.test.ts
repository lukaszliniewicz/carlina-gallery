import { render, screen } from '@testing-library/svelte';
import { beforeEach, describe, expect, it } from 'vitest';
import { fakeServer } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { monthOfPhotos } from '../../test/photos';
import { questionIn } from '../photos/question';
import { conditionsIn } from '../search/labels';
import { session } from '../session.svelte';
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
  beforeEach(() => {
    fakeServer({
      'GET /api/v1/maps/config': { style_url: '' },
      'GET /api/v1/photos/suggestions': { suggestions: [{ kind: 'place', label: 'Hel', condition: { place: 7 }, photos: 1204 }] }
    });
  });

  it('have names without a map, and an owner can choose one', async () => {
    session.signedIn(signedIn());
    render(Places);
    expect((await screen.findByRole('link', { name: /^Hel/ })).getAttribute('href')).toBe('/photos?place=7');
    expect(await screen.findByRole('link', { name: 'Choose a map' })).toBeTruthy();
  });

  it('do not send anybody else to a page that is not for them', async () => {
    const other = signedIn();
    session.signedIn({ ...other, memberships: other.memberships.map((membership) => ({ ...membership, role: 'viewer' as const })) });
    render(Places);
    expect(await screen.findByText('The owner of the gallery can choose one in the settings.')).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Choose a map' })).toBeNull();
  });
});
