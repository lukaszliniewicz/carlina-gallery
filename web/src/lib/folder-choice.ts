import { APIError } from './auth';
import type { SourceSelectionDefinition, SourceSelectionRule } from './sources';
import { t } from './text';

/**
 * Which folders below a chosen one come in. A folder that is not named goes by the nearest one above it that is, and in the
 * end by `all`. So a new folder comes in if the one it lies in does. Paths begin below the chosen folder: `/2024/Hel`.
 * What has one of the `names` stays out wherever it is, a folder with everything in it. In a name, `*` is anything.
 */
export type Choice = { all: boolean; folders: ReadonlyMap<string, boolean>; names: readonly string[] };

export type Rules = Pick<SourceSelectionDefinition, 'default_action' | 'case_mode' | 'rules'>;

export const everything: Choice = { all: true, folders: new Map(), names: [] };

/** As many rules as the server takes. */
export const mostRules = 128;

// A name is a regular expression for the server, because no other rule takes capital and small letters alike.
const anywhere = '(?i).*/';
const andBelow = '(/.*)?';

const ruleOf = (name: string) =>
  anywhere + name.replace(/[\\^$.|+()[\]{}]/g, '\\$&').replaceAll('?', '[^/]').replaceAll('*', '[^/]*') + andBelow;

/** The name that a rule leaves out, if it does that and nothing else. A name is that of one folder or file, so it has no slash. */
export function nameOf({ action, matcher, pattern }: SourceSelectionRule): string | undefined {
  if (action !== 'exclude' || matcher !== 'regex' || !pattern.startsWith(anywhere) || !pattern.endsWith(andBelow)) return undefined;
  const name = pattern.slice(anywhere.length, -andBelow.length).replaceAll('[^/]*', '*').replaceAll('[^/]', '?').replace(/\\(.)/g, '$1');
  return name && !name.includes('/') && ruleOf(name) === pattern ? name : undefined;
}

/** Letter by letter, as the server takes capital and small ones alike. The `ı` of Turkish is another letter than `i` there. */
const letters = (text: string) => Array.from(text, (letter) => (letter === 'ı' ? letter : letter.toLowerCase().toUpperCase()));

/** Whether a name with `*` and `?` in it is this one. A regular expression could take for ever to find out. */
function fits(name: string[], given: string[]): boolean {
  let [at, wanted, star, from] = [0, 0, -1, 0];
  while (at < given.length) {
    if (name[wanted] === '*') [star, from] = [wanted++, at];
    else if (name[wanted] === '?' || name[wanted] === given[at]) [at, wanted] = [at + 1, wanted + 1];
    else if (star < 0) return false;
    // The last star takes one letter more.
    else [at, wanted] = [++from, star + 1];
  }
  return name.slice(wanted).every((letter) => letter === '*');
}

/** Whether a folder, or one that it lies in, has one of the names. */
export function hasName({ names }: Choice, path: string): boolean {
  const given = path.split('/').slice(1).map(letters);
  return names.map(letters).some((name) => given.some((one) => fits(name, one)));
}

/** Somebody has typed a name. The accents are written as the server compares them. */
export function leaveOut(choice: Choice, typed: string): Choice {
  const name = typed.trim().normalize('NFC');
  const known = choice.names.some((one) => one.toLowerCase() === name.toLowerCase());
  return name && !known ? { ...choice, names: [...choice.names, name] } : choice;
}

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
  if (!path) return { ...choice, all: wanted, folders };
  if (comesIn({ ...choice, folders }, path) !== wanted) folders.set(path, wanted);
  return { ...choice, folders };
}

/** `null` for rules that say more than ticks on folders and names can. */
export function choiceFrom(all: Rules): Choice | null {
  if (all.rules.length && all.case_mode !== 'sensitive') return null;
  const end = all.rules.findLastIndex((rule) => nameOf(rule) === undefined) + 1;
  const names = [...new Set(all.rules.slice(end).map((rule) => nameOf(rule)!))];
  const rules = { ...all, rules: all.rules.slice(0, end) };
  if (rules.rules.some(({ matcher }) => matcher !== 'prefix')) return null;
  // The last rule that fits decides, also about folders that an earlier one names.
  const decide = (path: string) => {
    const last = rules.rules.findLast(({ pattern }) => pattern === '/' || path === pattern || lies(path, pattern));
    return (last?.action ?? rules.default_action) === 'include';
  };
  let choice: Choice = { all: decide('/'), folders: new Map(), names };
  const named = new Set(rules.rules.map(({ pattern }) => pattern).filter((pattern) => pattern !== '/'));
  for (const path of [...named].sort((a, b) => a.length - b.length)) choice = choose(choice, path, decide(path));
  return choice;
}

/** The rules as the server takes them. */
export const definitionOf = ({ default_action, case_mode, rules }: Rules): SourceSelectionDefinition => ({ name: 'Folders', default_action, case_mode, rules });

export function rulesFrom(choice: Choice): Rules {
  const action = (included: boolean) => (included ? 'include' : 'exclude') as 'include' | 'exclude';
  return {
    default_action: action(choice.all),
    case_mode: 'sensitive',
    rules: [
      ...[...choice.folders]
        .sort(([a], [b]) => a.length - b.length || (a < b ? -1 : 1))
        .map(([pattern, included]) => ({ action: action(included), matcher: 'prefix', pattern }) as const),
      ...choice.names.map((name) => ({ action: 'exclude', matcher: 'regex', pattern: ruleOf(name) }) as const)
    ]
  };
}

/** Whether something that came in stays out from now on. */
export function takesAway(before: Choice, after: Choice): boolean {
  return after.names.some((name) => !before.names.includes(name)) || ['', ...before.folders.keys(), ...after.folders.keys()].some((path) => comesIn(before, path) && !comesIn(after, path));
}

/** The same rules, except that a folder stays out with everything in it. */
export function without(rules: Rules, path: string): Rules {
  const choice = choiceFrom(rules);
  if (choice) return rulesFrom(choose(choice, path, false));
  return { ...rules, rules: [...rules.rules, { action: 'exclude', matcher: 'prefix', pattern: path }] };
}

/** What to tell somebody whose rules the server does not accept. */
export function ruleProblem(error: unknown): string | undefined {
  if (!(error instanceof APIError) || error.code !== 'invalid_source_input' || !/selection|glob|regex/.test(error.message)) return undefined;
  return t.rules.invalid(error.message.slice(error.message.indexOf(': ') + 2));
}

const meaning = ({ default_action, case_mode, rules }: Rules) =>
  JSON.stringify([default_action, rules.length ? case_mode : '', rules.map(({ action, matcher, pattern }) => [action, matcher, pattern])]);

/** Whether two lists of rules say the same. Of rules that ticks can say, the order may differ. */
export function isSame(one: Rules, other: Rules): boolean {
  const [first, second] = [choiceFrom(one), choiceFrom(other)];
  return meaning(first ? rulesFrom(first) : one) === meaning(second ? rulesFrom(second) : other);
}
