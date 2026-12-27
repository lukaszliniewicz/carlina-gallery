import {
  normalizeFilenameQuery,
  type CatalogSort
} from './catalog-query';
import type { TaxonomyNode } from './taxonomy-tags';

/** The intentionally small command vocabulary exposed by the gallery search box. */
export const STRUCTURED_FIELDS = ['after', 'before', 'name', 'tag', 'under', 'sort'] as const;
type StructuredField = (typeof STRUCTURED_FIELDS)[number];

/**
 * Closed aliases keep the command bar discoverable without making sort a
 * second query language.  The canonical values are the existing CatalogSort
 * values sent to Timeline and Folders.
 */
export const STRUCTURED_SORT_ALIASES: Readonly<Record<string, CatalogSort>> = {
  newest: 'capture_newest',
  oldest: 'capture_oldest',
  'capture-newest': 'capture_newest',
  capture_newest: 'capture_newest',
  'captured-newest': 'capture_newest',
  captured_newest: 'capture_newest',
  'capture-oldest': 'capture_oldest',
  capture_oldest: 'capture_oldest',
  'captured-oldest': 'capture_oldest',
  captured_oldest: 'capture_oldest',
  'import-newest': 'import_newest',
  import_newest: 'import_newest',
  'import-oldest': 'import_oldest',
  import_oldest: 'import_oldest',
  filename: 'filename_ascending',
  name: 'filename_ascending',
  'filename-ascending': 'filename_ascending',
  filename_ascending: 'filename_ascending',
  alpha: 'filename_ascending',
  'a-z': 'filename_ascending'
};

export type StructuredCommand = {
  /** Canonical v6 quoted filename query, when name/literal terms are present. */
  filenameQuery?: string;
  /** Literal values without command syntax; phrases retain their spaces. */
  filenameTerms: string[];
  after?: string;
  before?: string;
  tagQueries: string[];
  underQueries: string[];
  sort?: CatalogSort;
  /** Present only for the typed Boolean successor; sort remains global. */
  orClauses?: StructuredClauseCommand[];
};

export type StructuredClauseCommand = Omit<StructuredCommand, 'sort' | 'orClauses'>;

export type StructuredQueryResult =
  | { mode: 'semantic'; query: string }
  | { mode: 'command'; command: StructuredCommand }
  | { mode: 'error'; error: string };

export type ResolvedStructuredTags = {
  tagIDs: string[];
  tagBranchIDs: string[];
};

type Lexeme =
  | { kind: 'field'; name: string }
  | { kind: 'word' | 'phrase'; value: string }
  | { kind: 'symbol'; value: '(' | ')' };

const DATE = /^(\d{4})-(\d{2})-(\d{2})$/u;
const IDENTIFIER = /^[A-Za-z][A-Za-z0-9_-]{0,31}$/u;
const FIELD_PATTERN = /(?:^|[\s(])([A-Za-z][A-Za-z0-9_-]{0,31})\s*:/u;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/u;
const UNSAFE_TAG_VALUE = /[\\"'“”‘’*?[\]{}]/u;
const MAX_FILENAME_TERMS = 4;
const MAX_TAG_PREDICATES = 8;

/**
 * Select command mode only when the user has clearly asked for it. Plain
 * unqualified text is left untouched for the existing semantic Search scope.
 */
export function parseStructuredQuery(value: unknown, now = new Date()): StructuredQueryResult {
  if (typeof value !== 'string') return { mode: 'error', error: 'Search commands must be entered as text.' };
  if (CONTROL.test(value)) return { mode: 'error', error: 'Search commands cannot contain control characters.' };
  const input = value.normalize('NFC').trim();
  if (!input) return { mode: 'semantic', query: '' };
  if (!looksLikeCommand(input)) return { mode: 'semantic', query: value.trim() };

  const lexed = lex(input);
  if ('error' in lexed) return { mode: 'error', error: lexed.error };

  const groups: Lexeme[][] = [[]];
  for (const token of lexed) {
    if (token.kind === 'word' && token.value === 'OR') groups.push([]);
    else groups.at(-1)!.push(token);
  }
  if (groups.length > 1 && groups.some((group) => group.length === 0)) {
    return { mode: 'error', error: 'OR must join two command clauses.' };
  }
  const clauses: StructuredClauseCommand[] = [];
  let sort: CatalogSort | undefined;
  for (const group of groups) {
    const parsed = parseStructuredClause(group, now);
    if ('error' in parsed) return { mode: 'error', error: parsed.error };
    if (parsed.sort) {
      if (sort && sort !== parsed.sort) return { mode: 'error', error: 'Use sort only once in a command.' };
      if (sort) return { mode: 'error', error: 'Use sort only once in a command.' };
      sort = parsed.sort;
    }
    clauses.push(parsed.clause);
  }
  if (groups.length > 1) {
    if (clauses.some((clause) => !hasStructuredClauseLeaf(clause))) {
      return { mode: 'error', error: 'OR clauses cannot be empty.' };
    }
    return {
      mode: 'command',
      command: {
        filenameTerms: [],
        tagQueries: [],
        underQueries: [],
        ...(sort ? { sort } : {}),
        orClauses: clauses
      }
    };
  }
  return { mode: 'command', command: { ...clauses[0], ...(sort ? { sort } : {}) } };
}

function parseStructuredClause(tokens: Lexeme[], now: Date): { clause: StructuredClauseCommand; sort?: CatalogSort } | { error: string } {
  const filenameParts: Array<{ value: string; quoted: boolean }> = [];
  const tagQueries: string[] = [];
  const underQueries: string[] = [];
  const seenScalars = new Set<string>();
  let sawOperand = false;
  let conjunctionPending = false;
  let after: string | undefined;
  let before: string | undefined;
  let sort: CatalogSort | undefined;

  for (let index = 0; index < tokens.length; index += 1) {
    const token = tokens[index];
    if (token.kind === 'symbol') return { error: 'Parentheses are not supported in command search yet.' };
    if (token.kind === 'word' || token.kind === 'phrase') {
      if (token.kind === 'word' && token.value === 'OR') return { error: 'OR must join two command clauses.' };
      if (token.kind === 'word' && token.value === 'or') {
        return { error: 'Use uppercase OR for Boolean command search; lowercase “or” is not an operator.' };
      }
      const upper = token.value.toUpperCase();
      if (upper === 'NOT' || token.value.startsWith('-') || token.value.startsWith('!')) {
        return { error: 'Negation is not supported in command search yet.' };
      }
      if (upper === 'AND') {
        if (!sawOperand || conjunctionPending) return { error: 'AND must join two command terms.' };
        conjunctionPending = true;
        continue;
      }
      filenameParts.push({ value: token.value, quoted: token.kind === 'phrase' });
      sawOperand = true;
      conjunctionPending = false;
      continue;
    }
    if (token.kind !== 'field') continue;
    const field = token.name;
    if (!isStructuredField(field)) return { error: 'Unknown command field. Use after, before, name, tag, under, or sort.' };
    const next = tokens[index + 1];
    if (!next || next.kind === 'field' || next.kind === 'symbol') return { error: `The ${field} command needs a value.` };
    if (next.kind === 'word') {
      if (next.value === 'OR') return { error: 'OR must join two command clauses.' };
      if (next.value === 'or') return { error: 'Use uppercase OR for Boolean command search; lowercase “or” is not an operator.' };
      const upper = next.value.toUpperCase();
      if (upper === 'NOT' || next.value.startsWith('-') || next.value.startsWith('!')) return { error: 'Negation is not supported in command search yet.' };
      if (upper === 'AND') return { error: `The ${field} command needs a value.` };
    }
    index += 1;
    if (field === 'tag' || field === 'under') {
      const normalized = normalizeTagQuery(next.value);
      if ('error' in normalized) return normalized;
      (field === 'tag' ? tagQueries : underQueries).push(normalized.value);
      if (tagQueries.length + underQueries.length > MAX_TAG_PREDICATES) return { error: 'Use no more than eight tag or under predicates.' };
      sawOperand = true;
      conjunctionPending = false;
      continue;
    }
    if (field === 'name') {
      filenameParts.push({ value: next.value, quoted: next.kind === 'phrase' });
      sawOperand = true;
      conjunctionPending = false;
      continue;
    }
    if (seenScalars.has(field)) return { error: `Use ${field} only once in a command.` };
    seenScalars.add(field);
    if (field === 'sort') {
      const alias = STRUCTURED_SORT_ALIASES[next.value.toLowerCase()];
      if (!alias) return { error: 'Choose a supported sort: newest, oldest, import-newest, import-oldest, or filename.' };
      sort = alias;
      sawOperand = true;
      conjunctionPending = false;
      continue;
    }
    const date = localDateMidnightISO(next.value, field, now);
    if ('error' in date) return date;
    if (field === 'after') after = date.value;
    else before = date.value;
    sawOperand = true;
    conjunctionPending = false;
  }

  if (conjunctionPending) return { error: 'AND must join two command terms.' };
  if (after && before && Date.parse(after) >= Date.parse(before)) return { error: 'The before date must be later than the after date.' };
  const filename = filenameParts.length
    ? normalizeFilenameQuery(filenameParts.map((part) => part.quoted || part.value.includes(' ') ? `"${part.value}"` : part.value).join(' '))
    : { terms: [] };
  if (filename.error) return { error: filename.error };
  if (filename.terms.length > MAX_FILENAME_TERMS) return { error: 'Use no more than four filename terms or phrases.' };
  return {
    clause: {
      ...(filename.q ? { filenameQuery: filename.q } : {}),
      filenameTerms: filename.terms,
      ...(after ? { after } : {}),
      ...(before ? { before } : {}),
      tagQueries,
      underQueries
    },
    ...(sort ? { sort } : {})
  };
}

function hasStructuredClauseLeaf(clause: StructuredClauseCommand): boolean {
  return Boolean(clause.filenameTerms.length || clause.after || clause.before || clause.tagQueries.length || clause.underQueries.length);
}

/** Resolve only the already-authorized, current, non-deprecated taxonomy. */
export function resolveStructuredTags(command: Pick<StructuredCommand, 'tagQueries' | 'underQueries'>, nodes: TaxonomyNode[]): ResolvedStructuredTags | { error: string } {
  const active = nodes.filter((node) => node.deprecated !== true);
  const byID = new Map(active.map((node) => [node.id.toLowerCase(), node]));
  const paths = new Map<string, string>();
  for (const node of active) {
    const path = activeTaxonomyPath(node, byID);
    if (path) paths.set(node.id.toLowerCase(), path);
  }
  const exact: string[] = [];
  const branches: string[] = [];
  for (const query of command.tagQueries) {
    const resolved = resolveOneStructuredTag(query, paths, active, 'tag');
    if ('error' in resolved) return resolved;
    exact.push(resolved.id);
  }
  for (const query of command.underQueries) {
    const resolved = resolveOneStructuredTag(query, paths, active, 'under');
    if ('error' in resolved) return resolved;
    branches.push(resolved.id);
  }
  return { tagIDs: uniqueIDs(exact), tagBranchIDs: uniqueIDs(branches) };
}

function looksLikeCommand(input: string): boolean {
  return FIELD_PATTERN.test(input) || /(?:^|\s)(?:AND|OR|NOT)(?:$|\s)/u.test(input) || /[()]/u.test(input) || /(?:^|\s)[-!](?=\S)/u.test(input) || input.includes('"');
}

function lex(input: string): Lexeme[] | { error: string } {
  const result: Lexeme[] = [];
  let index = 0;
  while (index < input.length) {
    while (index < input.length && /\s/u.test(input[index])) index += 1;
    if (index >= input.length) break;
    if (input[index] === '(' || input[index] === ')') {
      result.push({ kind: 'symbol', value: input[index] as '(' | ')' });
      index += 1;
      continue;
    }
    if (input[index] === '"') {
      const phrase = readPhrase(input, index);
      if ('error' in phrase) return phrase;
      result.push({ kind: 'phrase', value: phrase.value });
      index = phrase.next;
      continue;
    }
    const start = index;
    while (index < input.length && !/\s/u.test(input[index]) && input[index] !== '(' && input[index] !== ')') {
      if (input[index] === '"') {
        if (input.slice(start, index).endsWith(':')) break;
        return { error: 'Quoted values must start after a space or command colon.' };
      }
      index += 1;
    }
    const raw = input.slice(start, index);
    let colonLookahead = index;
    while (colonLookahead < input.length && /\s/u.test(input[colonLookahead])) colonLookahead += 1;
    if (colonLookahead < input.length && input[colonLookahead] === ':' && IDENTIFIER.test(raw)) {
      result.push({ kind: 'field', name: raw.toLowerCase() });
      index = colonLookahead + 1;
      continue;
    }
    const colon = raw.indexOf(':');
    if (colon > 0 && IDENTIFIER.test(raw.slice(0, colon))) {
      result.push({ kind: 'field', name: raw.slice(0, colon).toLowerCase() });
      if (colon + 1 < raw.length) result.push({ kind: 'word', value: raw.slice(colon + 1) });
    } else {
      result.push({ kind: 'word', value: raw });
    }
  }
  return result;
}

function readPhrase(input: string, start: number): { value: string; next: number } | { error: string } {
  let index = start + 1;
  const valueStart = index;
  while (index < input.length && input[index] !== '"') index += 1;
  if (index >= input.length) return { error: 'Quoted values must use closed ASCII double quotes.' };
  const rawValue = input.slice(valueStart, index);
  if (!rawValue || /^\s/u.test(rawValue) || /\s$/u.test(rawValue)) return { error: 'Quoted values cannot start or end with whitespace.' };
  const value = rawValue.replace(/\s+/gu, ' ');
  index += 1;
  if (index < input.length && !/\s/u.test(input[index])) return { error: 'Quoted values must be separated by spaces.' };
  return { value, next: index };
}

function isStructuredField(value: string): value is StructuredField {
  return (STRUCTURED_FIELDS as readonly string[]).includes(value);
}

function normalizeTagQuery(value: string): { value: string } | { error: string } {
  const normalized = value.normalize('NFC').trim().replace(/\s+/gu, ' ').replace(/\s*\/\s*/gu, ' / ');
  if (!normalized) return { error: 'Tag and under predicates need a value.' };
  if (CONTROL.test(normalized) || UNSAFE_TAG_VALUE.test(normalized)) return { error: 'Tag and under predicates contain unsupported characters.' };
  if ([...normalized].length > 1_536) return { error: 'Tag and under predicates are too long.' };
  return { value: normalized };
}

function localDateMidnightISO(value: string, field: 'after' | 'before', _now: Date): { value: string } | { error: string } {
  const match = DATE.exec(value);
  if (!match) return { error: `The ${field} command must use YYYY-MM-DD.` };
  const year = Number(match[1]);
  const month = Number(match[2]);
  const day = Number(match[3]);
  if (year < 1 || year > 9_999 || month < 1 || month > 12 || day < 1 || day > 31) {
    return { error: `The ${field} command must use a real calendar date.` };
  }
  const local = new Date(0);
  local.setFullYear(year, month - 1, day);
  local.setHours(0, 0, 0, 0);
  if (local.getFullYear() !== year || local.getMonth() !== month - 1 || local.getDate() !== day || local.getHours() !== 0 || local.getMinutes() !== 0) {
    return { error: `The ${field} command must use a real calendar date.` };
  }
  return { value: local.toISOString() };
}

function activeTaxonomyPath(node: TaxonomyNode, byID: Map<string, TaxonomyNode>): string | undefined {
  const labels: string[] = [];
  const visited = new Set<string>();
  let current: TaxonomyNode | undefined = node;
  while (current) {
    const id = current.id.toLowerCase();
    if (visited.has(id)) return undefined;
    visited.add(id);
    if (current.deprecated === true) return undefined;
    labels.push(current.label.normalize('NFC').replace(/\s+/gu, ' '));
    if (!current.parent_id) {
      current = undefined;
      continue;
    }
    const parent = byID.get(current.parent_id.toLowerCase());
    if (!parent) return undefined;
    current = parent;
  }
  return labels.reverse().join(' / ');
}

function resolveOneStructuredTag(query: string, paths: Map<string, string>, nodes: TaxonomyNode[], kind: 'tag' | 'under'): { id: string } | { error: string } {
  const needle = matchKey(query);
  const pathMatches = [...paths.entries()].filter(([, path]) => matchKey(path) === needle);
  if (pathMatches.length === 1) return { id: pathMatches[0][0] };
  if (pathMatches.length > 1) return { error: `That ${kind} path is ambiguous; use a more specific path.` };
  const labelMatches = nodes.filter((node) => matchKey(node.label) === needle && paths.has(node.id.toLowerCase()));
  if (labelMatches.length === 1) return { id: labelMatches[0].id.toLowerCase() };
  if (labelMatches.length > 1) return { error: `That ${kind} label is ambiguous; use its full path.` };
  return { error: `No active taxonomy node matched that ${kind} predicate.` };
}

function matchKey(value: string): string {
  return value.normalize('NFC').replace(/\s+/gu, ' ').trim().toLowerCase();
}

function uniqueIDs(values: string[]): string[] {
  return [...new Set(values.map((value) => value.toLowerCase()))];
}
