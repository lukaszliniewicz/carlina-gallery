import { render, screen } from '@testing-library/svelte';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { monthOfPhotos } from '../../test/photos';
import { page } from '$app/state';
import type { Group } from './api';
import PhotoMap from './PhotoMap.svelte';
import Places from './Places.svelte';

/** What the page has told the map to listen to */
const heard = new Map<string, () => void>();
vi.mock('maplibre-gl', () => {
  class World {
    touchZoomRotate = { disableRotation() {} };
    getBounds = () => ({ getWest: () => 18, getSouth: () => 54, getEast: () => 19, getNorth: () => 55 });
    getCenter = () => ({ lng: 18.5, lat: 54.5 });
    getZoom = () => 9;
    on = (event: string, listener: () => void) => heard.set(event, listener);
    addControl() {}
    remove() {}
  }
  class Marker {
    element: HTMLElement;
    constructor({ element }: { element: HTMLElement }) { this.element = element; }
    setLngLat() { return this; }
    addTo() { document.body.append(this.element); return this; }
    remove() { this.element.remove(); }
  }
  return { Map: World, Marker, NavigationControl: class {}, setWorkerUrl() {} };
});
vi.mock('maplibre-gl/dist/maplibre-gl.css', () => ({}));

const [photo] = monthOfPhotos('2026-07', 1);
const group: Group = { photos: 3, latitude: 54.7, longitude: 18.7, box: [18.6, 54.6, 18.8, 54.8], photo: { ...photo, place: 'Hel' } };
const style = 'https://tiles.example/style.json';
let server: ReturnType<typeof fakeServer>;

beforeEach(() => {
  vi.stubGlobal('matchMedia', () => ({ matches: true }));
  HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  sessionStorage.clear();
  heard.clear();
  server = fakeServer({ 'GET /api/v1/photos/map': { photos: 3, groups: [group] }, 'POST /api/v1/previews/requests': { photos: [] } });
});
afterEach(() => { Object.assign(page, { shallow: null }); });

async function open() {
  const onseen = vi.fn();
  render(PhotoMap, { style, onopen: () => {}, onseen });
  await vi.waitFor(() => expect(onseen).toHaveBeenLastCalledWith({ photos: 3, box: [18, 54, 19, 55] }));
  return onseen;
}

it('says nothing about another part of the map until its photos are known', async () => {
  const onseen = await open();
  server.on('GET /api/v1/photos/map', status(503));
  heard.get('moveend')!();
  expect(onseen).toHaveBeenLastCalledWith();
  expect(await screen.findByText('This could not be loaded.', { exact: false })).toBeTruthy();
  expect(onseen).toHaveBeenLastCalledWith();
});

it('keeps saying that the map does not answer, until it does', async () => {
  const onseen = await open();
  heard.get('error')!();
  expect(await screen.findByText(/^The map does not answer/)).toBeTruthy();
  heard.get('moveend')!();
  await vi.waitFor(() => expect(onseen).toHaveBeenLastCalledWith(expect.anything()));
  expect(screen.getByText(/^The map does not answer/)).toBeTruthy();
  heard.get('load')!();
  await vi.waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
});

it('draws a group again only when something about it has changed', async () => {
  await open();
  const pin = await screen.findByRole('button', { name: /Hel/ });
  heard.get('moveend')!();
  await vi.waitFor(() => expect(server.calls('GET /api/v1/photos/map').length).toBeGreaterThan(2));
  expect(screen.getByRole('button', { name: /Hel/ })).toBe(pin);
  server.on('GET /api/v1/photos/map', { photos: 3, groups: [{ ...group, photo: { ...group.photo, place: 'Jastarnia' } }] });
  heard.get('moveend')!();
  expect(await screen.findByRole('button', { name: /Jastarnia/ })).toBeTruthy();
  expect(screen.queryByRole('button', { name: /Hel/ })).toBeNull();
});

it('loads the page again for a map that the browser may not ask, but only once', async () => {
  const reload = vi.fn();
  vi.stubGlobal('location', { ...window.location, reload });
  await open();
  const forbidden = (blockedURI = 'https://tiles.example/7/1/2.pbf') => document.dispatchEvent(Object.assign(new Event('securitypolicyviolation'), { blockedURI }));
  // Another try would not help with these.
  for (const other of ['https://tiles.example:8443/sprite.png', 'https://tiles.example.org/7/1/2.pbf', 'inline']) forbidden(other);
  expect(reload).not.toHaveBeenCalled();
  forbidden();
  expect(reload).toHaveBeenCalledTimes(1);
  forbidden();
  expect(reload).toHaveBeenCalledTimes(1);
  expect(await screen.findByText(/^The map does not answer/)).toBeTruthy();
});

it('opens a photo again when somebody goes forward to it', async () => {
  server.on('GET /api/v1/maps/config', { style_url: '' });
  server.on('GET /api/v1/photos/places', { places: [] });
  server.on('GET /api/v1/photos/months', { months: [{ month: '2026-07', photos: 1, days: 1, width: 1 }], undated: { photos: 0, width: 0 } });
  server.on('GET /api/v1/photos', { photos: [photo], next: null });
  server.on(`GET /api/v1/photos/${encodeURIComponent(photo.id)}`, {
    photo, file: { type: 'image/jpeg', size: 1000 }, tags: [], albums: [], may: { change: false, correct: false, trash: false, download: true }
  });
  Object.assign(page, { shallow: { url: new URL(`http://gallery.test/photo/${photo.id}?area=18.7,54.7,18.7,54.7`), params: { id: photo.id } } });
  render(Places);
  await vi.waitFor(() => expect(server.calls('GET /api/v1/photos/months')[0]?.query.get('selection')).toBe('{"place":{"west":18.7,"south":54.7,"east":18.7,"north":54.7}}'));
  await vi.waitFor(() => expect(document.querySelector('.stage')).toBeTruthy());
});
