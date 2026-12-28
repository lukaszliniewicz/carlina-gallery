import { undated, type Photo } from './api';
import type { Block, PhotoList } from './list.svelte';
import { guess, layOut, type Day, type Frame, type Wall } from './wall';

/** Where a block lies in the whole timeline, in pixels. */
export type Place = { block: Block; top: number; height: number; wall?: Wall };

/** A point in the timeline that can be found again after photos have been loaded, added or laid out anew. */
export type Anchor = {
  month: string;
  /** How far into the month, from 0 to 1. */
  share: number;
  /** The photo at that point, and how far below its upper edge. */
  photo?: string;
  below?: number;
};

const walls = new WeakMap<Photo[], { frame: Frame; wall: Wall }>();

function wallOf(photos: Photo[], frame: Frame, dateOf: (photo: Photo) => string): Wall {
  const known = walls.get(photos);
  if (known?.frame === frame) return known.wall;
  const wall = layOut(photos, frame, dateOf);
  walls.set(photos, { frame, wall });
  return wall;
}

/** Puts all blocks below each other, with a guess for those that are not loaded. */
export function arrange(list: PhotoList, frame: Frame, dateOf: (photo: Photo) => string): Place[] {
  let top = 0;
  return list.blocks.map((block) => {
    const photos = list.photosOf(block);
    const wall = photos && wallOf(photos, frame, dateOf);
    const place = { block, top, wall, height: wall?.height ?? guess(block, frame) };
    top += place.height;
    return place;
  });
}

const last = <T>(items: T[], fits: (item: T) => boolean): T | undefined => items.findLast(fits) ?? items[0];
const monthOf = (day: Day) => day.date.slice(0, 7) || undated;

/** Every month of a block with the part of it that it takes. */
export function spans({ block, top, height, wall }: Place): { month: string; top: number; height: number }[] {
  const starts: { month: string; top: number }[] = [];
  let photos = 0;
  for (const { month, photos: count } of block.months) {
    const day = wall?.days.find((candidate) => monthOf(candidate) === month);
    starts.push({ month, top: top + (day ? day.top : (height * photos) / block.photos) });
    photos += count;
  }
  return starts.map((start, index) => ({ ...start, height: Math.max(0, (starts[index + 1]?.top ?? top + height) - start.top) }));
}

export const isLoaded = (places: Place[], month: string) =>
  places.every(({ block, wall }) => wall || block.months.every((known) => known.month !== month));

export function monthAt(places: Place[], at: number): string | undefined {
  const place = last(places, (candidate) => candidate.top <= at);
  return place && last(spans(place), (span) => span.top <= at)?.month;
}

export function anchorAt(places: Place[], at: number): Anchor | undefined {
  const place = last(places, (candidate) => candidate.top <= at);
  if (!place) return undefined;
  const months = spans(place);
  const within = ({ month, top, height }: (typeof months)[number]): Anchor => ({ month, share: height ? Math.min(1, Math.max(0, (at - top) / height)) : 0 });
  const usual = last(months, (candidate) => candidate.top <= at)!;
  for (const day of place.wall?.days ?? []) {
    const above = place.top + day.top;
    if (above + day.height <= at) continue;
    const tile = day.tiles.find((candidate) => above + candidate.top + candidate.height > at);
    // Short days share a row, also those of two months.
    if (tile) return { ...within(months.find(({ month }) => month === monthOf(day)) ?? usual), photo: tile.photo.id, below: at - above - tile.top };
  }
  return within(usual);
}

/** The place of one photo, if it is loaded. */
export function topOf(places: Place[], photo: string): { top: number; height: number } | undefined {
  for (const place of places) {
    for (const day of place.wall?.days ?? []) {
      const tile = day.tiles.find((candidate) => candidate.photo.id === photo);
      if (tile) return { top: place.top + day.top + tile.top, height: tile.height };
    }
  }
  return undefined;
}

export function find(places: Place[], anchor: Anchor): number {
  const near = places.filter(({ block }) => block.months.some(({ month }) => month === anchor.month));
  const photo = anchor.photo ? topOf(near, anchor.photo) : undefined;
  if (photo) return photo.top + Math.min(anchor.below ?? 0, photo.height);
  const all = (near.length ? near : places).flatMap(spans);
  // If the month is gone, the next one takes its place.
  const oldestFirst = all.length > 1 && all[0].month < all[1].month;
  const span = all.find(({ month }) => month === anchor.month)
    ?? all.find(({ month }) => month === undated || (oldestFirst ? month > anchor.month : month < anchor.month)) ?? all.at(-1);
  return span ? span.top + anchor.share * span.height : 0;
}

/** What has to be on the page: the blocks, days and photos between two heights. */
export function between(places: Place[], from: number, until: number): { place: Place; days: Day[] }[] {
  const shown: { place: Place; days: Day[] }[] = [];
  for (const place of places) {
    if (place.top + place.height < from) continue;
    if (place.top > until) break;
    const days: Day[] = [];
    for (const day of place.wall?.days ?? []) {
      const top = place.top + day.top;
      if (top + day.height < from || top > until) continue;
      const tiles = day.tiles.filter((tile) => top + tile.top + tile.height >= from && top + tile.top <= until);
      days.push(tiles.length === day.tiles.length ? day : { ...day, tiles });
    }
    shown.push({ place, days });
  }
  return shown;
}
