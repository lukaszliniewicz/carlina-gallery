import type { Photo, Selection } from '../photos/api';
import type { NamedCondition } from '../search/labels';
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
  /** What a smart album is made of. Only one album has it, and only for those who may change it. */
  fills?: NamedCondition[];
  created: string;
  photos: number;
  /** It is made from what photos show, and the model for that does not answer. */
  unavailable?: boolean;
  /** The days of its first and last photo. */
  from?: string;
  until?: string;
  /** Oldest first, or as somebody has put them */
  order: 'date' | 'hand';
  /** Up to three photos, the chosen one first */
  cover: Photo[];
  may: { change: boolean; /** Take a shared album back, which only its maker can */ hide: boolean };
};

export const albums = async (signal?: AbortSignal) => (await ask<{ albums: Album[] }>('/api/v1/albums', { signal })).albums;

export const albumOf = (id: string, signal?: AbortSignal) => ask<Album>(`/api/v1/albums/${encodeURIComponent(id)}`, { signal });

export const changeAlbum = (id: string, change: Partial<Pick<Album, 'name' | 'description' | 'order' | 'private'>> & { cover?: string }) =>
  ask<Album>(`/api/v1/albums/${encodeURIComponent(id)}`, { method: 'PATCH', body: change });

/** The photos stay where they are. */
export const deleteAlbum = (id: string) => ask<void>(`/api/v1/albums/${encodeURIComponent(id)}`, { method: 'DELETE' });

/** Puts photos in front of another one, or at the end. */
export const arrange = (id: string, photos: string[], before?: string) =>
  ask<void>(`/api/v1/albums/${encodeURIComponent(id)}/order`, { method: 'POST', body: { photos, before } });

/** With a selection, the album fills itself. */
export const createAlbum = (album: { name: string; library: string; private: boolean; selection?: Selection }) =>
  ask<Album>('/api/v1/albums', { method: 'POST', body: album });
