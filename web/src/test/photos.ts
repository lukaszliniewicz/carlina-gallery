import type { Month, Photo } from '../lib/photos/api';
import { proportion } from '../lib/photos/wall';

const shapes = [[4000, 3000], [3000, 4000], [6000, 4000], [9000, 2000]];

/** Photos of one month, several on each day, the newest first. */
export function monthOfPhotos(month: string, count: number, perDay = 4): Photo[] {
  return Array.from({ length: count }, (_, index) => {
    const [width, height] = shapes[index % shapes.length];
    const day = Math.max(1, 28 - Math.floor(index / perDay));
    return {
      id: `${month}/${index}`, version: `${month}/${index}/1`, library: 'photos', name: `${month}-${index}.jpg`, kind: 'photo',
      width, height, taken: month === 'none' ? null : `${month}-${String(day).padStart(2, '0')}T12:00:00`, offset: null, day_only: false,
      added: '2026-12-01T10:00:00Z', favourite: false, previews: {}
    };
  });
}

/** What the server says about these photos before it sends them. */
export const summary = (month: string, photos: Photo[]): Month => ({
  month, photos: photos.length, days: new Set(photos.map(({ taken }) => taken?.slice(0, 10))).size,
  width: photos.reduce((total, photo) => total + proportion(photo), 0)
});
