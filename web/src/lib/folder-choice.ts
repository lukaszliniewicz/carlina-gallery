import type { SourceSelectionDefinition } from './sources';

/**
 * Which folders below a chosen one come in. A folder that is not named goes by the nearest one above it that is, and in the
 * end by `all`. So a new folder comes in if the one it lies in does. Paths begin below the chosen folder: `/2024/Hel`.
 */
export type Choice = { all: boolean; folders: ReadonlyMap<string, boolean> };

export const everything: Choice = { all: true, folders: new Map() };

/** As many folders as the server takes. */
export const mostFolders = 128;

const above = (path: string) => path.slice(0, path.lastIndexOf('/'));
const lies = (path: string, folder: string) => folder === '' || path.startsWith(`${folder}/`);

/** The chosen folder itself has an empty path here. */
export function comesIn(choice: Choice, path: string): boolean {
  for (let folder = path; folder; folder = above(folder)) {
    const said = choice.folders.get(folder);
    if (said !== undefined) return said;
  }
  return choice.all;
}

/** Whether some folder below it is treated differently. */
export function isMixed(choice: Choice, path: string): boolean {
  const own = comesIn(choice, path);
  return [...choice.folders].some(([folder, said]) => said !== own && lies(folder, path));
}

/** Decides about a folder with everything in it. */
export function choose(choice: Choice, path: string, wanted: boolean): Choice {
  const folders = new Map([...choice.folders].filter(([folder]) => folder !== path && !lies(folder, path)));
  if (!path) return { all: wanted, folders };
  if (comesIn({ all: choice.all, folders }, path) !== wanted) folders.set(path, wanted);
  return { all: choice.all, folders };
}

/** `null` for rules that say more than ticks on folders can, such as patterns for names. */
export function choiceFrom(rules: Pick<SourceSelectionDefinition, 'default_action' | 'case_mode' | 'rules'>): Choice | null {
  if (rules.rules.some(({ matcher }) => matcher !== 'prefix') || (rules.rules.length && rules.case_mode !== 'sensitive')) return null;
  // The last rule that fits decides, also about folders that an earlier one names.
  const decide = (path: string) => {
    const last = rules.rules.findLast(({ pattern }) => pattern === '/' || path === pattern || lies(path, pattern));
    return (last?.action ?? rules.default_action) === 'include';
  };
  let choice: Choice = { all: decide('/'), folders: new Map() };
  const named = new Set(rules.rules.map(({ pattern }) => pattern).filter((pattern) => pattern !== '/'));
  for (const path of [...named].sort((a, b) => a.length - b.length)) choice = choose(choice, path, decide(path));
  return choice;
}

export function rulesFrom(choice: Choice): SourceSelectionDefinition {
  const action = (included: boolean) => (included ? 'include' : 'exclude') as 'include' | 'exclude';
  return {
    name: 'Folders',
    default_action: action(choice.all),
    case_mode: 'sensitive',
    rules: [...choice.folders]
      .sort(([a], [b]) => a.length - b.length || (a < b ? -1 : 1))
      .map(([pattern, included]) => ({ action: action(included), matcher: 'prefix', pattern }))
  };
}

/** Whether some folder that came in stays out from now on. */
export function takesAway(before: Choice, after: Choice): boolean {
  return ['', ...before.folders.keys(), ...after.folders.keys()].some((path) => comesIn(before, path) && !comesIn(after, path));
}

export const isSame = (one: Choice, other: Choice) => JSON.stringify(rulesFrom(one)) === JSON.stringify(rulesFrom(other));
