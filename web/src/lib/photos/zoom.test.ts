import { describe, expect, it } from 'vitest';
import { monthOfPhotos } from '../../test/photos';
import type { Photo } from './api';
import { areaUnder, fit, frameOf, keepInside, keepUnder, squareAround, zoom, zoomUnder } from './zoom';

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

describe('a photo under the frame for a face', () => {
  const large = photo(6000, 4000);
  const middle = { x: 600, y: 400 };

  it('says which part is in the frame, in shares of the photo', () => {
    expect(frameOf(room)).toEqual({ left: 400, top: 200, width: 400, height: 400 });
    const area = areaUnder(fit(large, room), room);
    expect(area.x).toBeCloseTo(1 / 3);
    expect(area.width).toBeCloseTo(1 / 3);
    expect(area).toMatchObject({ y: 0.25, height: 0.5 });
    const closer = areaUnder(zoomUnder(fit(large, room), 4, middle, room), room);
    expect(closer.width).toBeCloseTo(1 / 12);
    expect(closer.x + closer.width / 2).toBeCloseTo(0.5);
  });

  it('brings each corner of the photo to the middle, and leaves out what lies beside the photo', () => {
    const corner = keepUnder({ left: 9000, top: 9000, width: 1200, height: 800 }, room);
    expect(corner).toMatchObject({ left: 600, top: 400 });
    const area = areaUnder(corner, room);
    expect(area).toMatchObject({ x: 0, y: 0, height: 0.25 });
    expect(area.width).toBeCloseTo(1 / 6);
    expect(keepUnder({ left: -9000, top: -9000, width: 1200, height: 800 }, room)).toMatchObject({ left: -600, top: -400 });
  });

  it('takes a face that fills the photo, and one that is tiny', () => {
    const smallest = zoomUnder(fit(large, room), 0.01, middle, room);
    expect(areaUnder(smallest, room).height).toBeCloseTo(1);
    const largest = zoomUnder(fit(photo(900, 600), room), 1000, middle, room);
    expect(areaUnder(largest, room).height).toBeCloseTo(1 / 60);
  });

  it('shows the square around a face, also at the edge of the photo', () => {
    const small = photo(600, 400);
    const square = (x: number, y: number, width: number, height: number) => {
      const found = squareAround({ x, y, width, height }, small);
      return [found.x * 600, found.y * 400, found.width * 600, found.height * 400].map(Math.round);
    };
    expect(square(0.5, 0.25, 1 / 3, 0.5)).toEqual([300, 100, 200, 200]);
    expect(square(0, 0.25, 1 / 6, 0.5)).toEqual([0, 100, 200, 200]);
    expect(square(5 / 6, 0.75, 1 / 6, 0.25)).toEqual([500, 300, 100, 100]);
    expect(square(0.5, 0.875, 1 / 3, 0.125)).toEqual([300, 200, 200, 200]);
  });
});
