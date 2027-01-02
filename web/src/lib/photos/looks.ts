import { ask, lines } from '../request';
import type { Selection } from './api';

const at = '/api/v1/photos/looks';

/** How many photos a model looks at, and about how long that takes. */
export type Level = { photos: number; seconds: number };

/** A model that can look again at the photos that fit some words best. */
export type LookingModel = {
  key: string;
  name: string;
  /** How much longer it takes when the model has to be loaded first. */
  loading_seconds: number;
  levels: Level[];
  /** From this number on, most photos are what somebody means. */
  fits: number;
};

export const lookingModels = async (signal?: AbortSignal) => (await ask<{ models: LookingModel[] }>(at, { signal })).models;

/** A model that gets photos or words of this person for the search, and where it works. */
export type UsedModel = { for: 'search' | 'second_look'; name: string; where: 'here' | 'network' | 'outside'; service?: string };

export const usedModels = async (signal?: AbortSignal) => (await ask<{ models: UsedModel[] }>('/api/v1/photos/models', { signal })).models;

type Said =
  | { model: string; photos: number }
  /** From 0 to 1, how likely the photo is what somebody means. */
  | { photo: string; version: string; likely: number }
  | { looked: number; left_out: number; problem?: string }
  /** Only says that it goes on. */
  | Record<string, never>;

export type Answers = { numbers: Map<string, number>; leftOut: number; problem?: string };

/** Lets a model look at the best photos, and says how far it is. */
export async function lookAgain(
  selection: Selection | undefined, model: string, photos: number, signal: AbortSignal, onprogress: (done: number, all: number) => void
): Promise<Answers> {
  const numbers = new Map<string, number>();
  let all = photos;
  for await (const said of lines<Said>(at, { selection, model, photos }, signal)) {
    if ('likely' in said) onprogress(numbers.set(said.version, said.likely).size, all);
    else if ('looked' in said) return { numbers, leftOut: said.left_out, problem: said.problem };
    else if ('photos' in said) onprogress(0, (all = said.photos));
  }
  return { numbers, leftOut: 0, problem: 'broken_off' };
}
