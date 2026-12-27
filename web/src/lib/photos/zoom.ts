import type { Photo } from './api';

/** Where a photo lies in the room it is shown in, in pixels of the page. */
export type Box = { left: number; top: number; width: number; height: number };
export type Room = { width: number; height: number };
export type Point = { x: number; y: number };

const middle = (room: number, size: number) => (room - size) / 2;

/** The whole photo, as large as possible, but a small one not larger than it is. */
export function fit({ width, height }: Photo, room: Room): Box {
  const proportion = width > 0 && height > 0 ? width / height : 1.5;
  const wide = Math.max(1, Math.min(room.width, room.height * proportion, width || Infinity));
  const tall = wide / proportion;
  return { left: middle(room.width, wide), top: middle(room.height, tall), width: wide, height: tall };
}

/** Moves a box so that no more empty room is on one side than necessary. */
export function keepInside(box: Box, room: Room): Box {
  const place = (start: number, size: number, space: number) =>
    size <= space ? middle(space, size) : Math.min(0, Math.max(space - size, start));
  return { ...box, left: place(box.left, box.width, room.width), top: place(box.top, box.height, room.height) };
}

/** Enlarges or reduces around a point, which stays where it is. From the whole photo up to twice its real size. */
export function zoom(box: Box, factor: number, at: Point, photo: Photo, room: Room): Box {
  const whole = fit(photo, room);
  const width = Math.max(whole.width, Math.min(box.width * factor, Math.max(whole.width, photo.width * 2)));
  const change = width / box.width;
  return keepInside(
    { left: at.x - (at.x - box.left) * change, top: at.y - (at.y - box.top) * change, width, height: box.height * change },
    room
  );
}

export type Tile = Box & { address: string };

const tileSize = 512;

/**
 * The pieces of the original that are on the screen, in shares of the photo. Each level has half the pixels of the one
 * before. The server knows only these pieces, so their addresses have to be exact.
 */
export function tiles({ id, width, height }: Photo, box: Box, room: Room, density: number): Tile[] {
  let level = 1;
  while (width / (level * 2) >= box.width * density) level *= 2;
  const step = tileSize * level;
  const ratio = width / box.width;
  const first = (start: number) => Math.max(0, Math.floor((-start * ratio) / step));
  const last = (start: number, space: number, size: number) => Math.min(Math.ceil(size / step), Math.ceil(((space - start) * ratio) / step));
  const found: Tile[] = [];
  for (let row = first(box.top); row < last(box.top, room.height, height); row += 1) {
    for (let column = first(box.left); column < last(box.left, room.width, width); column += 1) {
      const [x, y] = [column * step, row * step];
      const [w, h] = [Math.min(step, width - x), Math.min(step, height - y)];
      const region = w === width && h === height ? 'full' : `${x},${y},${w},${h}`;
      found.push({
        address: `/api/v1/gallery/assets/${id}/deep-zoom/${region}/${Math.ceil(w / level)},${Math.ceil(h / level)}/0/default.jpg`,
        left: x / width, top: y / height, width: w / width, height: h / height
      });
    }
  }
  return found;
}
