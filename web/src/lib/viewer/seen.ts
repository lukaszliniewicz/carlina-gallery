import { detailsOf, type Details, type Photo } from '../photos/api';
import type { Outcome } from '../photos/changes';
import { follow } from '../request';

/** The model that has looked at the photo, and when. `corrected` means that a person has said what is shown. */
type By = { model?: string; at?: string; corrected?: boolean };

/** What is in a photo. A part is missing if nobody has looked for it, and empty if there is nothing of the kind. */
export type Seen = Details & {
  description?: { text: string } & By;
  text?: { text: string } & By;
  landmarks?: { names: string[] } & By;
};

/** Takes the place of what a model has seen. */
export type Correction = { text: string } | { landmarks: string[] };

export const seenIn = (photo: Photo, signal?: AbortSignal): Promise<Seen> => detailsOf(photo.id, signal);

export async function correct(photo: Photo, change: Correction) {
  const { refused_total } = await follow<Outcome>('/api/v1/photos/changes', { photos: [photo.id], change }, () => {});
  if (refused_total) throw new Error('This photo cannot be changed.');
}
