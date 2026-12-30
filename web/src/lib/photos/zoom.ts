import type { Area } from '../people/api';
import type { Photo } from './api';

/** Where a photo lies in the room it is shown in, in pixels of the page. */
export type Box = { left: number; top: number; width: number; height: number };
export type Room = { width: number; height: number };
export type Point = { x: number; y: number };

const middle = (room: number, size: number) => (room - size) / 2;
const between = (least: number, value: number, most: number) => Math.min(most, Math.max(least, value));

/** Another size around a point, which stays where it is. */
function resize(box: Box, factor: number, at: Point): Box {
  return { left: at.x - (at.x - box.left) * factor, top: at.y - (at.y - box.top) * factor, width: box.width * factor, height: box.height * factor };
}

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
  const width = between(whole.width, box.width * factor, Math.max(whole.width, photo.width * 2));
  return keepInside(resize(box, width / box.width, at), room);
}

/** The square in the middle into which somebody puts a face. The photo moves under it. */
export function frameOf({ width, height }: Room): Box {
  const size = Math.min(width, height) / 2;
  return { left: middle(width, size), top: middle(height, size), width: size, height: size };
}

/** Moves a box so that the middle of the room is on the photo. Then a face at its edge gets into the frame too. */
export function keepUnder(box: Box, { width, height }: Room): Box {
  return { ...box, left: between(width / 2 - box.width, box.left, width / 2), top: between(height / 2 - box.height, box.top, height / 2) };
}

/** Enlarges or reduces a photo under the frame. A face can fill the photo, or be a sixtieth of it. */
export function zoomUnder(box: Box, factor: number, at: Point, room: Room): Box {
  const [frame, short] = [Math.max(1, frameOf(room).width), Math.min(box.width, box.height)];
  return keepUnder(resize(box, between(frame, short * factor, frame * 60) / short, at), room);
}

/** The part of the photo that is in the frame. */
export function areaUnder(box: Box, room: Room): Area {
  const frame = frameOf(room);
  const part = (start: number, size: number, from: number, all: number) => {
    const first = between(0, (start - from) / all, 1);
    return [first, between(0, (start + size - from) / all, 1) - first];
  };
  const [x, width] = part(frame.left, frame.width, box.left, box.width);
  const [y, height] = part(frame.top, frame.height, box.top, box.height);
  return { x, y, width, height };
}

/** The square of a photo that shows an area. At the edge of the photo the area itself is no square. */
export function squareAround({ x, y, width, height }: Area, photo: Photo): Area {
  const side = Math.min(photo.width, photo.height, Math.max(width * photo.width, height * photo.height));
  const part = (start: number, size: number, all: number) => between(0, start + (size - side / all) / 2, 1 - side / all);
  return { x: part(x, width, photo.width), y: part(y, height, photo.height), width: side / photo.width, height: side / photo.height };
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
