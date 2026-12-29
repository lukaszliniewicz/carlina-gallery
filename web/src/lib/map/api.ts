import type { Photo, Selection } from '../photos/api';
import { ask } from '../request';

/** West, south, east and north. A box over the date line has a west that is larger than its east. */
export type Box = [west: number, south: number, east: number, north: number];

/** Photos that lie near each other on the map. */
export type Group = {
  photos: number;
  latitude: number;
  longitude: number;
  /** All of its photos are in this box. */
  box: Box;
  photo: Photo;
};

/** A place with photos. Whoever may only know rough places gets the region itself, which has no other one. */
export type Town = { id: number; name: string; region?: { id: number; name: string }; country: string; photos: number };

/** All places with photos, those with the most first. */
export const towns = async (signal?: AbortSignal) => (await ask<{ places: Town[] }>('/api/v1/photos/places', { signal })).places;

/** Without a box, this is the whole world. */
export function groupsIn(zoom: number, box?: Box, signal?: AbortSignal) {
  const query = new URLSearchParams({ zoom: String(zoom), ...(box && { box: box.join() }) });
  return ask<{ photos: number; groups: Group[] }>(`/api/v1/photos/map?${query}`, { signal });
}

/** Empty when nobody has chosen a map. */
export const chosenStyle = async (signal?: AbortSignal) => (await ask<{ style_url: string }>('/api/v1/maps/config', { signal })).style_url;

/** Four numbers of an address, if they are a box. */
export function boxOf(text: string): Box | undefined {
  const [west, south, east, north, ...more] = text.split(',').map((part) => (part.trim() ? Number(part) : NaN));
  const right = !more.length && [west, east].every((at) => Math.abs(at) <= 180) && [south, north].every((at) => Math.abs(at) <= 90);
  return right && south <= north ? [west, south, east, north] : undefined;
}

export function selectionIn([west, south, east, north]: Box): Selection {
  return { place: { west, south, east, north } };
}

/** What is on the screen. The map goes round the world more than once, and boxes do not. */
export function boxOnScreen(west: number, south: number, east: number, north: number): Box {
  const latitude = (at: number) => Math.min(90, Math.max(-90, at));
  const longitude = (at: number) => ((((at + 180) % 360) + 360) % 360) - 180;
  return east - west >= 360
    ? [-180, latitude(south), 180, latitude(north)]
    : [longitude(west), latitude(south), longitude(east), latitude(north)];
}

/** The smallest box around all groups. */
export const around = (groups: Group[]): Box | undefined => groups.length ? [
  Math.min(...groups.map(({ box }) => box[0])), Math.min(...groups.map(({ box }) => box[1])),
  Math.max(...groups.map(({ box }) => box[2])), Math.max(...groups.map(({ box }) => box[3]))
] : undefined;
