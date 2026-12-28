import { ask } from '../request';

export type Tag = {
  id: string;
  parent_id?: string | null;
  label: string;
  /** Whether a photo can have several tags of this kind */
  cardinality: 'single' | 'multiple';
  /** Photos keep it, but it is not offered any more. */
  deprecated?: boolean;
  /** What it means, for models and programs that choose tags */
  description?: string;
  /** It is a part of the one above it. Photos that have it show the name of that one. */
  merged?: boolean;
};

export type Tags = {
  /** Goes up with every change. A change is only made to the tags that somebody has seen. */
  generation: number;
  nodes: Tag[];
  history: { version_id: string; generation: number; operation: string; created_at: string; created_by: string }[];
};

export type Step =
  | { operation: 'create'; parent_node_id: string; label: string }
  | { operation: 'rename'; node_id: string; label: string }
  | { operation: 'move'; node_id: string; parent_node_id: string }
  | { operation: 'describe'; node_id: string; description: string }
  /** Makes a tag a part of another one, or a tag of its own again */
  | { operation: 'merge'; node_id: string; into_node_id: string }
  | { operation: 'deprecate' | 'reactivate'; node_id: string }
  | { operation: 'restore'; restore_version_id: string };

const address = (library: string) => `/api/v1/libraries/${encodeURIComponent(library)}/taxonomy`;

export const tagsOf = (library: string) => ask<Tags>(address(library));

export const changeTags = (library: string, generation: number, step: Step) =>
  ask<Tags>(`${address(library)}/commands`, { method: 'POST', body: { ...step, expected_generation: generation }, once: crypto.randomUUID() });
