import type { Month, Photo } from './api';

/** The measures of a wall of photos, by the room that there is. */
export type Frame = {
  width: number;
  /** The usual height of a row. Rows are stretched and shrunk a little so that they fill the width. */
  row: number;
  /** Between photos. */
  gap: number;
  /** Between days that share a row. */
  apart: number;
  /** The date above a day, and the room below it. */
  head: number;
  below: number;
};

export type Tile = { photo: Photo; left: number; top: number; width: number; height: number };
export type Day = {
  /** Such as 2024-07-19, or nothing for photos without a date. */
  date: string;
  left: number;
  top: number;
  width: number;
  height: number;
  /** Placed within the day, from top to bottom. */
  tiles: Tile[];
};
export type Wall = { height: number; days: Day[] };

const mostStretched = 1.12;

export function frameFor(width: number): Frame {
  const small = width < 600;
  return {
    width,
    row: small ? 116 : width < 1000 ? 160 : 196,
    gap: small ? 2 : 4,
    apart: small ? 14 : 24,
    head: 34,
    below: 16
  };
}

/** Width divided by height. Very long and very narrow photos are cut off in the wall, as in the sums of the server. */
export function proportion({ width, height }: Photo): number {
  return width > 0 && height > 0 ? Math.min(2.5, Math.max(0.5, width / height)) : 1;
}

const sum = (photos: Photo[]) => photos.reduce((total, photo) => total + proportion(photo), 0);

function rowOf(photos: Photo[], top: number, height: number, gap: number): Tile[] {
  let left = 0;
  return photos.map((photo) => {
    const tile = { photo, left, top, width: proportion(photo) * height, height };
    left += tile.width + gap;
    return tile;
  });
}

/** Breaks a long day into rows that fill the width, so that all of them together are as close as possible to the usual height. */
function breakRows(photos: Photo[], { width, row, gap }: Frame): { photos: Photo[]; height: number }[] {
  // For every number of photos: how good the best rows for them are, and where the last of these rows begins.
  const best = [{ cost: 0, from: 0, height: 0 }];
  for (let end = 1; end <= photos.length; end += 1) {
    let choice = { cost: Infinity, from: end - 1, height: 0 };
    let proportions = 0;
    for (let from = end - 1; from >= 0; from -= 1) {
      proportions += proportion(photos[from]);
      const full = (width - gap * (end - from - 1)) / proportions;
      // The last row may end early.
      const open = end === photos.length && full > row * mostStretched;
      const height = open ? row * mostStretched : full;
      const cost = best[from].cost + (open ? 0.05 : Math.log(height / row) ** 2);
      if (cost < choice.cost) choice = { cost, from, height };
      if (full < row * 0.5) break;
    }
    best.push(choice);
  }
  const rows: { photos: Photo[]; height: number }[] = [];
  for (let end = photos.length; end > 0; end = best[end].from) rows.push({ photos: photos.slice(best[end].from, end), height: best[end].height });
  return rows.reverse();
}

/** Days flow like words in a text: short ones share a row, and a long one has rows of its own. */
export function layOut(photos: Photo[], frame: Frame, dateOf: (photo: Photo) => string): Wall {
  const { width, row, gap, apart, head, below } = frame;
  const groups: { date: string; photos: Photo[] }[] = [];
  for (const photo of photos) {
    const date = dateOf(photo);
    if (groups.at(-1)?.date === date) groups.at(-1)!.photos.push(photo);
    else groups.push({ date, photos: [photo] });
  }

  const natural = (day: Photo[]) => sum(day) * row + gap * (day.length - 1);
  const days: Day[] = [];
  let top = 0;
  let line: typeof groups = [];

  function finishLine() {
    if (!line.length) return;
    const gaps = apart * (line.length - 1) + gap * line.reduce((count, day) => count + day.photos.length - 1, 0);
    const proportions = line.reduce((total, day) => total + sum(day.photos), 0);
    const height = Math.min(row * mostStretched, (width - gaps) / proportions);
    let left = 0;
    for (const day of line) {
      const tiles = rowOf(day.photos, head, height, gap);
      const wide = tiles.at(-1)!.left + tiles.at(-1)!.width;
      days.push({ date: day.date, left, top, width: wide, height: head + height, tiles });
      left += wide + apart;
    }
    top += head + height + below;
    line = [];
  }

  for (const group of groups) {
    const needs = natural(group.photos);
    if (needs <= width * 0.8) {
      const taken = line.reduce((total, day) => total + natural(day.photos) + apart, 0);
      if (line.length && taken + needs > width * mostStretched) finishLine();
      line.push(group);
      continue;
    }
    finishLine();
    const tiles: Tile[] = [];
    let bottom = head;
    for (const { photos: some, height } of breakRows(group.photos, frame)) {
      tiles.push(...rowOf(some, bottom, height, gap));
      bottom += height + gap;
    }
    days.push({ date: group.date, left: 0, top, width, height: bottom - gap, tiles });
    top += bottom - gap + below;
  }
  finishLine();
  return { height: top, days };
}

/** About how tall photos will be that have not been loaded yet. */
export function guess({ photos, days, width: proportions }: Omit<Month, 'month'>, frame: Frame): number {
  const { width, row, gap, head, below } = frame;
  const rows = Math.max(1, (proportions * row + gap * photos) / width);
  return Math.round(rows * (row + gap) + Math.min(days, Math.ceil(rows)) * (head + below));
}

/** The one or two places where most photos of a day were taken. */
export function whereabouts({ tiles }: Day): string {
  const counts = new Map<string, number>();
  for (const { photo } of tiles) if (photo.place) counts.set(photo.place, (counts.get(photo.place) ?? 0) + 1);
  return [...counts].sort((a, b) => b[1] - a[1]).slice(0, 2).map(([place]) => place).join(', ');
}
