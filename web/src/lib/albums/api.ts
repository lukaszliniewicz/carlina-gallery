import type { Photo } from '../photos/api';
import { ask } from '../request';

export type Album = {
  id: string;
  name: string;
  description?: string;
  library: string;
  /** Only its owner sees it. */
  private: boolean;
  /** Its photos follow from a selection, so nobody puts them there one by one. */
  smart: boolean;
  photos: number;
  /** The days of its first and last photo. */
  from?: string;
  until?: string;
  /** Up to three photos */
  cover: Photo[];
  may: { change: boolean };
};

export const albums = async (signal?: AbortSignal) => (await ask<{ albums: Album[] }>('/api/v1/albums', { signal })).albums;

export const createAlbum = (album: { name: string; library: string; private: boolean }) =>
  ask<Album>('/api/v1/albums', { method: 'POST', body: album });
