import type { Photo } from '../photos/api';
import { ask } from '../request';

/** What people have said about the answers of a model. `null` leaves the answer as it is, and an empty text hides it. */
export type Corrections = {
  blocked_node_ids: string[] | null;
  blocked_landmark_names: string[] | null;
  caption_override: string | null;
  text_override: string | null;
  landmark_override: string[] | null;
};

type Part<Data> = { status: 'ok' | 'failed' | 'not_assessed' | 'suppressed'; data?: Data };

/** What a model has seen in a photo, with the corrections. */
export type Seen = {
  asset_id: string;
  revision_id: string;
  components: { ocr?: Part<{ text: string }>; landmarks?: Part<{ candidates: { name: string }[] }> };
  provenance: { caption?: { model: string; published_at: string } };
  review: { generation: number; input: Corrections };
  can_review: boolean;
};

const address = ({ id }: { id: string }) => `/api/v1/gallery/assets/${encodeURIComponent(id)}`;

export const seenIn = (photo: Photo, signal?: AbortSignal) =>
  ask<Seen>(`${address(photo)}/analysis?revision_id=${encodeURIComponent(photo.version)}`, { signal });

export const correct = (photo: Photo, { revision_id, review }: Seen, what: Partial<Corrections>) =>
  ask(`${address(photo)}/analysis-review`, {
    method: 'PUT',
    body: { ...review.input, ...what, asset_id: photo.id, revision_id, expected_generation: review.generation, request_key: crypto.randomUUID() }
  });
