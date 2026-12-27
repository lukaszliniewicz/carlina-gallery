import { describe, expect, it } from 'vitest';
import { monthOfPhotos } from '../../test/photos';
import type { Photo } from './api';
import { fit, keepInside, tiles, zoom } from './zoom';

const photo = (width: number, height: number): Photo => ({ ...monthOfPhotos('2024-07', 1)[0], id: 'p', width, height });
const room = { width: 1200, height: 800 };

describe('a photo in its room', () => {
  it('shows the whole photo in the middle, and a small one not larger than it is', () => {
    expect(fit(photo(6000, 4000), room)).toEqual({ left: 0, top: 0, width: 1200, height: 800 });
    expect(fit(photo(3000, 4000), room)).toEqual({ left: 300, top: 0, width: 600, height: 800 });
    expect(fit(photo(200, 100), room)).toEqual({ left: 500, top: 350, width: 200, height: 100 });
  });

  it('enlarges around a point that stays where it is', () => {
    const large = photo(6000, 4000);
    const point = { x: 900, y: 200 };
    let box = fit(large, room);
    for (let step = 0; step < 4; step += 1) box = zoom(box, 1.4, point, large, room);
    expect(box.width).toBeCloseTo(1200 * 1.4 ** 4);
    expect((point.x - box.left) / box.width).toBeCloseTo(0.75);
    expect((point.y - box.top) / box.height).toBeCloseTo(0.25);
  });

  it('stops at the whole photo and at twice its real size, and never leaves needless room at a side', () => {
    const large = photo(6000, 4000);
    expect(zoom(fit(large, room), 0.2, { x: 0, y: 0 }, large, room)).toEqual(fit(large, room));
    expect(zoom(fit(large, room), 100, { x: 0, y: 0 }, large, room).width).toBe(12000);
    expect(keepInside({ left: 300, top: -9000, width: 2400, height: 1600 }, room)).toMatchObject({ left: 0, top: -800 });
    expect(keepInside({ left: 300, top: 0, width: 600, height: 1600 }, room).left).toBe(300);
  });
});

describe('pieces of an original', () => {
  const large = photo(6000, 4000);
  const path = '/api/v1/gallery/assets/p/deep-zoom';

  it('has the addresses that the server knows, with smaller pieces at the edges', () => {
    const corner = keepInside({ left: -6000, top: -4000, width: 6000, height: 4000 }, room);
    const found = tiles(large, corner, room, 1);
    expect(found.at(-1)).toEqual({
      address: `${path}/5632,3584,368,416/368,416/0/default.jpg`, left: 5632 / 6000, top: 3584 / 4000, width: 368 / 6000, height: 416 / 4000
    });
    expect(found).toHaveLength(3 * 2);
  });

  it('takes the level with enough pixels for the screen', () => {
    const box = { left: 0, top: 0, width: 1500, height: 1000 };
    expect(tiles(large, box, room, 1)[0].address).toBe(`${path}/0,0,2048,2048/512,512/0/default.jpg`);
    expect(tiles(large, box, room, 2)[0].address).toBe(`${path}/0,0,1024,1024/512,512/0/default.jpg`);
    expect(tiles(photo(401, 301), { left: 0, top: 0, width: 200, height: 150 }, room, 1)).toMatchObject([
      { address: `${path}/full/201,151/0/default.jpg` }
    ]);
  });

  it('covers the whole room without gaps', () => {
    for (const width of [2700, 4100, 9000]) {
      const box = keepInside({ left: -777, top: -333, width, height: (width * 2) / 3 }, room);
      const found = tiles(large, box, room, 1);
      for (const [x, y] of [[0, 0], [1199, 0], [0, 799], [1199, 799], [600, 400]]) {
        const [across, down] = [(x - box.left) / box.width, (y - box.top) / box.height];
        expect(found.filter((tile) =>
          tile.left <= across && across < tile.left + tile.width && tile.top <= down && down < tile.top + tile.height
        )).toHaveLength(1);
      }
    }
  });
});
