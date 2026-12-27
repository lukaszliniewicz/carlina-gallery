/**
 * The small, deliberately closed query language shared by Timeline, Folders,
 * and the safe root URL.  This module is the browser-side half of the
 * catalog-filter-v6 contract; callers should pass its canonical values to the
 * API clients instead of hand-normalizing each view independently.
 */

export const CATALOG_SORTS = [
  'capture_newest',
  'capture_oldest',
  'import_newest',
  'import_oldest',
  'filename_ascending'
] as const;

export type CatalogSort = (typeof CATALOG_SORTS)[number];

export const DEFAULT_CATALOG_SORT: CatalogSort = 'capture_newest';

/**
 * The first typed Boolean catalog successor. The browser keeps the public
 * shape in camelCase and lowers it to the opaque `expr` URL/API value only at
 * the boundary. Sort remains a top-level CatalogFilter field.
 */
export type CatalogExpressionClause = {
  filenameTerms?: string[];
  captureAfter?: string;
  captureBefore?: string;
  tagIDs?: string[];
  tagBranchIDs?: string[];
};

export type CatalogExpressionRoot = {
  anyOf: CatalogExpressionClause[];
};

export type CatalogExpression = {
  version: 1;
  root: CatalogExpressionRoot;
};

export type CatalogFilter = {
  /** Literal search over filenames and current published photo details. */
  text?: string;
  q?: string;
  captureAfter?: string;
  captureBefore?: string;
  sort?: CatalogSort;
  /** Stable taxonomy node IDs whose current accepted set must contain the asset. */
  tagIDs?: string[];
  /** Stable taxonomy node IDs whose descendants may satisfy the predicate. */
  tagBranchIDs?: string[];
  /** Current visible model-sourced tags, after human precedence and masks. */
  analysisTagIDs?: string[];
  analysisTagBranchIDs?: string[];
  /** Private current-user assertions; only true is serialized. */
  favorite?: true;
  /** Minimum private current-user rating, from one through five. */
  ratingMin?: 1 | 2 | 3 | 4 | 5;
  /** Current collaborative library assertion; only true is serialized. */
  libraryFavorite?: true;
  /** Minimum collaborative library rating, from one through five. */
  libraryRatingMin?: 1 | 2 | 3 | 4 | 5;
  /** Bounded typed Boolean expression; mutually exclusive with scalar leaves. */
  expression?: CatalogExpression;
};

/**
 * The v7 selector is the private wire document used by map authorities.  The
 * public filter stays camelCase; this type is already lowered to the strict
 * snake_case document accepted by the Go catalogpredicate package.
 */
export type CatalogSelectorScalar = {
  text_terms?: string[];
  filename_terms?: string[];
  capture_after?: string;
  capture_before?: string;
  album_id?: string;
  favorite?: true;
  rating_min?: 1 | 2 | 3 | 4 | 5;
  library_favorite?: true;
  library_rating_min?: 1 | 2 | 3 | 4 | 5;
  tag_ids?: string[];
  tag_branch_ids?: string[];
  analysis_tag_ids?: string[];
  analysis_tag_branch_ids?: string[];
};

export type CatalogSelectorExpressionClause = {
  filename_terms?: string[];
  capture_after?: string;
  capture_before?: string;
  tag_ids?: string[];
  tag_branch_ids?: string[];
};

export type CatalogSelectorExpression = {
  version: 1;
  root: { any_of: CatalogSelectorExpressionClause[] };
};

export type CatalogSelector = {
  version: 7 | 8 | 9;
  scalar?: CatalogSelectorScalar;
  expression?: CatalogSelectorExpression;
  sort: CatalogSort;
};

export type NormalizedCatalogSelector = {
  selector: CatalogSelector;
  /** Exact Go-compatible canonical JSON, suitable for an authority cache key. */
  canonicalJSON: string;
  key: string;
};

export type CatalogFilterInput = {
  text?: string;
  q: string;
  captureAfter: string;
  captureBefore: string;
  sort: CatalogSort;
  tagIDs: string[];
  tagBranchIDs: string[];
  analysisTagIDs?: string[];
  analysisTagBranchIDs?: string[];
  favorite: boolean;
  ratingMin: string;
  libraryFavorite: boolean;
  libraryRatingMin: string;
};

/** The only library identity the picker may render is this safe session projection. */
export type CatalogFilterLibrary = {
  library_id: string;
  library_name: string;
};

export type NormalizedCatalogFilter = {
  textTerms?: string[];
  filter: CatalogFilter;
  terms: string[];
};

type CatalogFilterLike = Partial<Omit<CatalogFilter, 'favorite' | 'ratingMin' | 'libraryFavorite' | 'libraryRatingMin'>> & {
  favorite?: unknown;
  ratingMin?: unknown;
  libraryFavorite?: unknown;
  libraryRatingMin?: unknown;
};

const MAX_TERMS = 4;
const MIN_TERM_CODE_POINTS = 3;
const MAX_TERM_CODE_POINTS = 64;
const MAX_QUERY_BYTES = 256;
export const MAX_TAG_PREDICATES = 8;
export const MAX_EXPRESSION_CLAUSES = 4;
export const MAX_EXPRESSION_TOTAL_LEAVES = 32;
export const MAX_EXPRESSION_JSON_BYTES = 4096;
// Match the Go decoder's generous raw-base64 bound, including the final
// partial quartet for a payload at the decoded JSON limit.
export const MAX_EXPRESSION_ENCODED_BYTES = ((MAX_EXPRESSION_JSON_BYTES + 2) / 3) * 4;
const MAX_EXPRESSION_JSON_DEPTH = 64;
const UTC_INSTANT =
  /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/;
const EXPRESSION_UTC_INSTANT =
  /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?Z$/;
const FORBIDDEN_TERM_CHARACTERS = /[/\\"'“”‘’*?[\]{}]/u;

export function isCatalogSort(value: unknown): value is CatalogSort {
  return typeof value === 'string' && (CATALOG_SORTS as readonly string[]).includes(value);
}

export function isCatalogFilterActive(filter: CatalogFilter | undefined | null): boolean {
  if (!filter) return false;
  return Boolean(filter.text || filter.q || filter.captureAfter || filter.captureBefore || filter.tagIDs?.length || filter.tagBranchIDs?.length || filter.analysisTagIDs?.length || filter.analysisTagBranchIDs?.length || filter.favorite || filter.ratingMin || filter.libraryFavorite || filter.libraryRatingMin || filter.expression?.root.anyOf.length);
}

/**
 * Normalize a query into its bounded literal filename terms and phrases.
 *
 * A phrase is represented canonically with ASCII double quotes in `q`, while
 * `terms` contains the unquoted literal value sent to callers that already
 * work with tokenized filename predicates.  This is the browser half of the
 * catalog-filter-v6 contract; Boolean syntax is intentionally not interpreted
 * here.
 */
export function normalizeFilenameQuery(value: unknown): { q?: string; terms: string[]; error?: string } {
  if (value === undefined || value === null || value === '') return { terms: [] };
  if (typeof value !== 'string') return { terms: [], error: 'Enter filename terms as text.' };
  if ([...value].some((character) => isControlCharacter(character))) {
    return { terms: [], error: 'Filename terms cannot contain control characters.' };
  }

  const parts = parseFilenameParts(value.normalize('NFC'));
  if ('error' in parts) return { terms: [], error: parts.error };
  if (!parts.length) return { terms: [] };
  if (parts.length > MAX_TERMS) return { terms: [], error: 'Use no more than four filename terms or phrases.' };

  const terms = parts.map((part) => part.value);
  for (const term of terms) {
    const codePoints = [...term].length;
    if (codePoints < MIN_TERM_CODE_POINTS || codePoints > MAX_TERM_CODE_POINTS) {
      return { terms: [], error: 'Each filename term must be between 3 and 64 characters.' };
    }
    if (FORBIDDEN_TERM_CHARACTERS.test(term)) {
      return { terms: [], error: 'Filename terms and phrases cannot contain slashes, quotes, glob patterns, or control characters.' };
    }
  }
  const q = parts.map((part) => part.quoted || part.value.includes(' ') ? `"${part.value}"` : part.value).join(' ');
  // The server's v6 byte bound is measured after removing phrase delimiters;
  // keep the client and API acceptance boundary identical.
  if (utf8ByteLength(terms.join(' ')) > MAX_QUERY_BYTES) {
    return { terms: [], error: 'Filename terms are too long.' };
  }
  return { q, terms };
}

type CatalogExpressionWireClause = {
  filename_terms?: string[];
  capture_after?: string;
  capture_before?: string;
  tag_ids?: string[];
  tag_branch_ids?: string[];
};

type CatalogExpressionWire = {
  version: 1;
  root: {
    any_of: CatalogExpressionWireClause[];
  };
};

/** Normalize the bounded Boolean expression before it can reach a URL/API. */
export function normalizeCatalogExpression(value: unknown): CatalogExpression | { error: string } {
  if (!isRecord(value) || value.version !== 1 || !isRecord(value.root) || Object.keys(value).some((key) => !['version', 'root'].includes(key)) || Object.keys(value.root).some((key) => key !== 'anyOf') || !Array.isArray(value.root.anyOf)) {
    return { error: 'Boolean catalog expressions must use version 1.' };
  }
  if (value.root.anyOf.length < 2 || value.root.anyOf.length > MAX_EXPRESSION_CLAUSES) {
    return { error: `Use between two and ${MAX_EXPRESSION_CLAUSES} OR clauses.` };
  }

  const canonical: Array<{ clause: CatalogExpressionClause; wire: CatalogExpressionWireClause; json: string }> = [];
  let totalLeaves = 0;
  for (const rawClause of value.root.anyOf) {
    if (!isRecord(rawClause)) return { error: 'Each OR clause must be an object.' };
    const allowed = ['filenameTerms', 'captureAfter', 'captureBefore', 'tagIDs', 'tagBranchIDs'];
    if (Object.keys(rawClause).some((key) => !allowed.includes(key))) {
      return { error: 'Boolean clauses contain an unsupported filter.' };
    }

    const filenameTermsResult = normalizeExpressionFilenameTerms(rawClause.filenameTerms);
    if ('error' in filenameTermsResult) return filenameTermsResult;
    const after = rawClause.captureAfter === undefined ? undefined : normalizeExpressionUTCInstant(rawClause.captureAfter);
    if (rawClause.captureAfter !== undefined && !after) return { error: 'Boolean clause capture dates must be valid UTC instants.' };
    const before = rawClause.captureBefore === undefined ? undefined : normalizeExpressionUTCInstant(rawClause.captureBefore);
    if (rawClause.captureBefore !== undefined && !before) return { error: 'Boolean clause capture dates must be valid UTC instants.' };
    if (after && before && compareExpressionUTCInstants(after, before) >= 0) {
      return { error: 'Boolean clause Captured Before must be later than Captured From.' };
    }
    const tags = normalizeTagFilter(rawClause.tagIDs, rawClause.tagBranchIDs);
    if ('error' in tags) return { error: tags.error };

    const clause: CatalogExpressionClause = {
      ...(filenameTermsResult.terms.length ? { filenameTerms: filenameTermsResult.terms } : {}),
      ...(after ? { captureAfter: after } : {}),
      ...(before ? { captureBefore: before } : {}),
      ...(tags.tagIDs.length ? { tagIDs: tags.tagIDs } : {}),
      ...(tags.tagBranchIDs.length ? { tagBranchIDs: tags.tagBranchIDs } : {})
    };
    const wire: CatalogExpressionWireClause = {
      ...(clause.filenameTerms ? { filename_terms: clause.filenameTerms } : {}),
      ...(clause.captureAfter ? { capture_after: clause.captureAfter } : {}),
      ...(clause.captureBefore ? { capture_before: clause.captureBefore } : {}),
      ...(clause.tagIDs ? { tag_ids: clause.tagIDs } : {}),
      ...(clause.tagBranchIDs ? { tag_branch_ids: clause.tagBranchIDs } : {})
    };
    const leaves = (clause.filenameTerms?.length ?? 0) + (clause.captureAfter ? 1 : 0) +
      (clause.captureBefore ? 1 : 0) + (clause.tagIDs?.length ?? 0) + (clause.tagBranchIDs?.length ?? 0);
    if (!leaves) return { error: 'OR clauses cannot be empty.' };
    totalLeaves += leaves;
    canonical.push({ clause, wire, json: canonicalExpressionJSON(wire) });
  }
  if (totalLeaves > MAX_EXPRESSION_TOTAL_LEAVES) {
    return { error: `Use no more than ${MAX_EXPRESSION_TOTAL_LEAVES} Boolean filter terms.` };
  }

  const unique = [...new Map(canonical.map((entry) => [entry.json, entry])).values()]
    .sort((left, right) => compareCanonicalExpressionJSON(left.json, right.json));
  if (unique.length < 2) return { error: 'OR needs at least two different clauses.' };
  const expression: CatalogExpression = { version: 1, root: { anyOf: unique.map((entry) => entry.clause) } };
  if (utf8ByteLength(canonicalExpressionJSON(toWireExpression(expression))) > MAX_EXPRESSION_JSON_BYTES) {
    return { error: 'Boolean catalog expression is too large.' };
  }
  return expression;
}

/** Encode the normalized expression as raw, unpadded base64url for `expr`. */
export function encodeCatalogExpression(value: CatalogExpression): string {
  const normalized = normalizeCatalogExpression(value);
  if ('error' in normalized) throw new Error(normalized.error);
  const json = canonicalExpressionJSON(toWireExpression(normalized));
  const bytes = new TextEncoder().encode(json);
  return encodeBase64URLBytes(bytes);
}

/** Decode and validate an opaque URL/API expression. */
export function decodeCatalogExpression(value: unknown): CatalogExpression | { error: string } {
  if (typeof value !== 'string' || value.length === 0 || value.length > MAX_EXPRESSION_ENCODED_BYTES || !/^[A-Za-z0-9_-]+$/u.test(value)) {
    return { error: 'Boolean catalog expression is malformed.' };
  }
  try {
    const padded = value.replace(/-/gu, '+').replace(/_/gu, '/') + '='.repeat((4 - value.length % 4) % 4);
    const binary = globalThis.atob(padded);
    const bytes = Uint8Array.from(binary, (character) => character.charCodeAt(0));
    if (encodeBase64URLBytes(bytes) !== value) return { error: 'Boolean catalog expression is malformed.' };
    if (bytes.byteLength > MAX_EXPRESSION_JSON_BYTES) return { error: 'Boolean catalog expression is too large.' };
    const decoded = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
    const parsed = parseStrictExpressionJSON(decoded);
    if (!isRecord(parsed) || parsed.version !== 1 || !isRecord(parsed.root) || Object.keys(parsed).some((key) => !['version', 'root'].includes(key)) || Object.keys(parsed.root).some((key) => key !== 'any_of') || !Array.isArray(parsed.root.any_of)) {
      return { error: 'Boolean catalog expression must use version 1.' };
    }
    const clauses = parsed.root.any_of.map((rawClause) => {
      if (!isRecord(rawClause)) return null;
      if (Object.keys(rawClause).some((key) => !['filename_terms', 'capture_after', 'capture_before', 'tag_ids', 'tag_branch_ids'].includes(key))) return null;
      return {
        ...(rawClause.filename_terms === undefined ? {} : { filenameTerms: rawClause.filename_terms }),
        ...(rawClause.capture_after === undefined ? {} : { captureAfter: rawClause.capture_after }),
        ...(rawClause.capture_before === undefined ? {} : { captureBefore: rawClause.capture_before }),
        ...(rawClause.tag_ids === undefined ? {} : { tagIDs: rawClause.tag_ids }),
        ...(rawClause.tag_branch_ids === undefined ? {} : { tagBranchIDs: rawClause.tag_branch_ids })
      };
    });
    if (clauses.some((clause) => clause === null)) return { error: 'Boolean catalog expression contains an invalid clause.' };
    return normalizeCatalogExpression({ version: 1, root: { anyOf: clauses } });
  } catch {
    return { error: 'Boolean catalog expression is malformed.' };
  }
}

function normalizeExpressionFilenameTerms(value: unknown): { terms: string[] } | { error: string } {
  if (value === undefined) return { terms: [] };
  if (!Array.isArray(value) || value.length > MAX_TERMS) return { error: 'Use no more than four filename terms per OR clause.' };
  const terms: string[] = [];
  for (const rawTerm of value) {
    if (typeof rawTerm !== 'string') return { error: 'Boolean filename terms must be text.' };
    if (hasUnpairedSurrogate(rawTerm)) return { error: 'Boolean filename terms must use valid Unicode.' };
    const candidate = rawTerm.normalize('NFC');
    if (!candidate || candidate.startsWith(' ') || candidate.endsWith(' ') || /[^\S ]/u.test(candidate) || candidate !== candidate.replace(/ +/gu, ' ')) {
      return { error: 'Boolean filename terms must use canonical whitespace.' };
    }
    const normalized = normalizeFilenameQuery(candidate.includes(' ') ? `"${candidate}"` : candidate);
    if (normalized.error || normalized.terms.length !== 1) return { error: normalized.error ?? 'Boolean filename terms are invalid.' };
    terms.push(normalized.terms[0]);
  }
  // Filename term order is already part of the v6 literal contract. Keep it
  // stable here; only taxonomy IDs and the OR clause sequence are canonical
  // commutative collections.
  return { terms };
}

function normalizeExpressionUTCInstant(value: unknown): string | undefined {
  if (typeof value !== 'string') return undefined;
  const match = EXPRESSION_UTC_INSTANT.exec(value);
  if (!match) return undefined;
  // Validate the calendar/date portion independently. Date is only used for
  // this validation; the original RFC3339Nano fraction is preserved below.
  const date = `${match[1]}Z`;
  const parsed = Date.parse(date);
  if (!Number.isFinite(parsed) || new Date(parsed).toISOString().slice(0, 19) !== match[1]) return undefined;
  const fraction = (match[2] ?? '').replace(/0+$/u, '');
  return `${match[1]}${fraction ? `.${fraction}` : ''}Z`;
}

function compareExpressionUTCInstants(left: string, right: string): number {
  const leftDate = left.slice(0, 19);
  const rightDate = right.slice(0, 19);
  if (leftDate < rightDate) return -1;
  if (leftDate > rightDate) return 1;
  const leftFraction = (left[19] === '.' ? left.slice(20, -1) : '').padEnd(9, '0');
  const rightFraction = (right[19] === '.' ? right.slice(20, -1) : '').padEnd(9, '0');
  return leftFraction < rightFraction ? -1 : leftFraction > rightFraction ? 1 : 0;
}

function canonicalExpressionJSON(value: unknown): string {
  // Go's encoding/json applies HTMLEscape to these five code points while
  // retaining its ordinary JSON string escaping for every other character.
  const encoded = JSON.stringify(value);
  if (encoded === undefined) throw new Error('Boolean catalog expression cannot be encoded.');
  return encoded.replace(/[<>&\u2028\u2029]/gu, (character) => {
    switch (character) {
      case '<': return '\\u003c';
      case '>': return '\\u003e';
      case '&': return '\\u0026';
      case '\u2028': return '\\u2028';
      case '\u2029': return '\\u2029';
      default: return character;
    }
  });
}

function compareCanonicalExpressionJSON(left: string, right: string): number {
  const leftBytes = new TextEncoder().encode(left);
  const rightBytes = new TextEncoder().encode(right);
  const sharedLength = Math.min(leftBytes.length, rightBytes.length);
  for (let index = 0; index < sharedLength; index += 1) {
    if (leftBytes[index] !== rightBytes[index]) return leftBytes[index] - rightBytes[index];
  }
  return leftBytes.length - rightBytes.length;
}

function hasUnpairedSurrogate(value: string): boolean {
  for (let index = 0; index < value.length; index += 1) {
    const codeUnit = value.charCodeAt(index);
    if (codeUnit >= 0xd800 && codeUnit <= 0xdbff) {
      const next = value.charCodeAt(index + 1);
      if (next < 0xdc00 || next > 0xdfff) return true;
      index += 1;
    } else if (codeUnit >= 0xdc00 && codeUnit <= 0xdfff) {
      return true;
    }
  }
  return false;
}

// JSON.parse cannot report duplicate members after it has collapsed them, so
// this small bounded parser tracks decoded object keys before assignment.
function parseStrictExpressionJSON(value: string): unknown {
  let index = 0;

  const fail = (): never => {
    throw new Error('Boolean catalog expression JSON is malformed.');
  };

  const skipWhitespace = (): void => {
    while (value[index] === ' ' || value[index] === '\t' || value[index] === '\n' || value[index] === '\r') index += 1;
  };

  const parseString = (): string => {
    const start = index;
    let pendingHighSurrogateEscape = false;
    if (value[index] !== '"') fail();
    index += 1;
    while (index < value.length) {
      const character = value[index];
      if (character === '"') {
        if (pendingHighSurrogateEscape) fail();
        index += 1;
        const raw = value.slice(start, index);
        const parsed: unknown = JSON.parse(raw);
        if (typeof parsed !== 'string') return fail();
        if (hasUnpairedSurrogate(parsed)) return fail();
        return parsed;
      }
      if (character === '\\') {
        index += 1;
        const escaped = value[index];
        if (escaped === 'u') {
          const digits = value.slice(index + 1, index + 5);
          if (!/^[0-9a-f]{4}$/iu.test(digits)) fail();
          const codeUnit = Number.parseInt(digits, 16);
          if (codeUnit >= 0xd800 && codeUnit <= 0xdbff) {
            if (pendingHighSurrogateEscape) fail();
            pendingHighSurrogateEscape = true;
          } else if (codeUnit >= 0xdc00 && codeUnit <= 0xdfff) {
            if (!pendingHighSurrogateEscape) fail();
            pendingHighSurrogateEscape = false;
          } else if (pendingHighSurrogateEscape) {
            fail();
          }
          index += 5;
          continue;
        }
        if (pendingHighSurrogateEscape) fail();
        if (!'"\\/bfnrt'.includes(escaped ?? '')) fail();
        index += 1;
        continue;
      }
      if (pendingHighSurrogateEscape) fail();
      if (character < ' ') fail();
      index += 1;
    }
    return fail();
  };

  const parseValue = (depth: number): unknown => {
    if (depth > MAX_EXPRESSION_JSON_DEPTH) fail();
    skipWhitespace();
    const character = value[index];
    if (character === '"') return parseString();
    if (character === '{') return parseObject(depth + 1);
    if (character === '[') return parseArray(depth + 1);
    if (value.startsWith('true', index)) {
      index += 4;
      return true;
    }
    if (value.startsWith('false', index)) {
      index += 5;
      return false;
    }
    if (value.startsWith('null', index)) {
      index += 4;
      return null;
    }
    const number = /^-?(?:0|[1-9]\d*)/u.exec(value.slice(index));
    if (number) {
      index += number[0].length;
      const parsed = Number(number[0]);
      if (!Number.isFinite(parsed)) fail();
      return parsed;
    }
    return fail();
  };

  const parseObject = (_depth: number): Record<string, unknown> => {
    const object = Object.create(null) as Record<string, unknown>;
    const keys = new Set<string>();
    index += 1;
    skipWhitespace();
    if (value[index] === '}') {
      index += 1;
      return object;
    }
    while (index < value.length) {
      skipWhitespace();
      if (value[index] !== '"') fail();
      const key = parseString();
      if (keys.has(key)) fail();
      keys.add(key);
      skipWhitespace();
      if (value[index] !== ':') fail();
      index += 1;
      object[key] = parseValue(_depth);
      skipWhitespace();
      if (value[index] === '}') {
        index += 1;
        return object;
      }
      if (value[index] !== ',') fail();
      index += 1;
    }
    return fail();
  };

  const parseArray = (depth: number): unknown[] => {
    const array: unknown[] = [];
    index += 1;
    skipWhitespace();
    if (value[index] === ']') {
      index += 1;
      return array;
    }
    while (index < value.length) {
      array.push(parseValue(depth));
      skipWhitespace();
      if (value[index] === ']') {
        index += 1;
        return array;
      }
      if (value[index] !== ',') fail();
      index += 1;
    }
    return fail();
  };

  const parsed = parseValue(0);
  skipWhitespace();
  if (index !== value.length) fail();
  return parsed;
}

function encodeBase64URLBytes(bytes: Uint8Array): string {
  let binary = '';
  for (let index = 0; index < bytes.length; index += 0x8000) {
    binary += String.fromCharCode(...bytes.subarray(index, index + 0x8000));
  }
  return globalThis.btoa(binary).replace(/\+/gu, '-').replace(/\//gu, '_').replace(/=+$/u, '');
}

function toWireExpression(expression: CatalogExpression): CatalogExpressionWire {
  return {
    version: 1,
    root: {
      any_of: expression.root.anyOf.map((clause) => ({
        ...(clause.filenameTerms ? { filename_terms: clause.filenameTerms } : {}),
        ...(clause.captureAfter ? { capture_after: clause.captureAfter } : {}),
        ...(clause.captureBefore ? { capture_before: clause.captureBefore } : {}),
        ...(clause.tagIDs ? { tag_ids: clause.tagIDs } : {}),
        ...(clause.tagBranchIDs ? { tag_branch_ids: clause.tagBranchIDs } : {})
      }))
    }
  };
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

type FilenamePart = { value: string; quoted: boolean };

function parseFilenameParts(value: string): FilenamePart[] | { error: string } {
  const parts: FilenamePart[] = [];
  let index = 0;
  while (index < value.length) {
    while (index < value.length && /\s/u.test(value[index])) index += 1;
    if (index >= value.length) break;
    if (value[index] === '"') {
      index += 1;
      const start = index;
      while (index < value.length && value[index] !== '"') index += 1;
      if (index >= value.length) return { error: 'Filename phrases must use closed ASCII double quotes.' };
      const rawPhrase = value.slice(start, index);
      if (!rawPhrase || /^\s/u.test(rawPhrase) || /\s$/u.test(rawPhrase)) {
        return { error: 'Filename phrases cannot start or end with whitespace.' };
      }
      const phrase = rawPhrase.replace(/\s+/gu, ' ');
      index += 1;
      if (index < value.length && !/\s/u.test(value[index])) {
        return { error: 'Filename phrases must be separated by spaces.' };
      }
      parts.push({ value: phrase, quoted: true });
      continue;
    }
    const start = index;
    while (index < value.length && !/\s/u.test(value[index])) {
      if (value[index] === '"') return { error: 'Filename phrases must use closed ASCII double quotes.' };
      index += 1;
    }
    const term = value.slice(start, index).normalize('NFC');
    if (term) parts.push({ value: term, quoted: false });
  }
  return parts;
}

export function normalizeUTCInstant(value: unknown): string | undefined {
  if (value === undefined || value === null || value === '') return undefined;
  if (typeof value !== 'string' || !UTC_INSTANT.test(value)) return undefined;
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) return undefined;
  if (new Date(parsed).toISOString().slice(0, 19) !== value.slice(0, 19)) return undefined;
  // The API accepts RFC3339 UTC. Millisecond precision is the stable URL form.
  return new Date(parsed).toISOString();
}

export function normalizeCatalogFilter(input: CatalogFilterLike | null | undefined):
  | NormalizedCatalogFilter
  | { error: string } {
  const expression = input?.expression === undefined ? undefined : normalizeCatalogExpression(input.expression);
  if (expression && 'error' in expression) return expression;
  const hasScalarExpressionConflict = Boolean(
    expression && (
      input?.text || input?.q || input?.captureAfter || input?.captureBefore || input?.tagIDs?.length || input?.tagBranchIDs?.length || input?.analysisTagIDs?.length || input?.analysisTagBranchIDs?.length ||
      input?.favorite || input?.ratingMin || input?.libraryFavorite || input?.libraryRatingMin
    )
  );
  if (hasScalarExpressionConflict) return { error: 'Boolean expressions cannot be combined with scalar filters.' };
  const q = normalizeFilenameQuery(input?.q);
  if (q.error) return { error: q.error };
  const fullText = normalizeFilenameQuery(input?.text);
  if (fullText.error) return { error: fullText.error.replace(/Filename/gu, 'Search').replace(/filename/gu, 'search') };

  const captureAfter = input?.captureAfter ? normalizeUTCInstant(input.captureAfter) : undefined;
  if (input?.captureAfter && !captureAfter) return { error: 'Enter a valid UTC Captured From value.' };
  const captureBefore = input?.captureBefore ? normalizeUTCInstant(input.captureBefore) : undefined;
  if (input?.captureBefore && !captureBefore) return { error: 'Enter a valid UTC Captured Before value.' };
  if (captureAfter && captureBefore && Date.parse(captureAfter) >= Date.parse(captureBefore)) {
    return { error: 'Captured Before must be later than Captured From.' };
  }
  const sort = input?.sort === undefined || (input?.sort as string) === '' ? DEFAULT_CATALOG_SORT : input?.sort;
  if (!isCatalogSort(sort)) return { error: 'Choose a valid catalogue order.' };
  const tags = normalizeTagFilter(input?.tagIDs, input?.tagBranchIDs);
  if ('error' in tags) return tags;
  const analysisTags = normalizeTagFilter(input?.analysisTagIDs, input?.analysisTagBranchIDs);
  if ('error' in analysisTags) return analysisTags;
  if (tags.tagIDs.length + tags.tagBranchIDs.length + analysisTags.tagIDs.length + analysisTags.tagBranchIDs.length > MAX_TAG_PREDICATES) return { error: `Choose up to ${MAX_TAG_PREDICATES} tag filters across your tags and AI tags.` };
  const favorite = normalizeFavorite(input?.favorite);
  if ('error' in favorite) return favorite;
  const ratingMin = normalizeRatingMin(input?.ratingMin);
  if ('error' in ratingMin) return ratingMin;
  const libraryFavorite = normalizeFavorite(input?.libraryFavorite);
  if ('error' in libraryFavorite) return libraryFavorite;
  const libraryRatingMin = normalizeRatingMin(input?.libraryRatingMin);
  if ('error' in libraryRatingMin) return libraryRatingMin;

  const filter: CatalogFilter = {
    ...(fullText.q ? { text: fullText.q } : {}),
    ...(q.q ? { q: q.q } : {}),
    ...(captureAfter ? { captureAfter } : {}),
    ...(captureBefore ? { captureBefore } : {}),
    ...(sort !== DEFAULT_CATALOG_SORT ? { sort } : {}),
    ...(tags.tagIDs.length ? { tagIDs: tags.tagIDs } : {}),
    ...(tags.tagBranchIDs.length ? { tagBranchIDs: tags.tagBranchIDs } : {}),
    ...(analysisTags.tagIDs.length ? { analysisTagIDs: analysisTags.tagIDs } : {}),
    ...(analysisTags.tagBranchIDs.length ? { analysisTagBranchIDs: analysisTags.tagBranchIDs } : {}),
    ...(favorite.value ? { favorite: true as const } : {}),
    ...(ratingMin.value === undefined ? {} : { ratingMin: ratingMin.value }),
    ...(libraryFavorite.value ? { libraryFavorite: true as const } : {}),
    ...(libraryRatingMin.value === undefined ? {} : { libraryRatingMin: libraryRatingMin.value }),
    ...(expression && !('error' in expression) ? { expression } : {})
  };
  return { filter, terms: q.terms, ...(fullText.terms.length ? { textTerms: fullText.terms } : {}) };
}

/**
 * Lower a public catalog filter into the strict catalog selector7/8/9
 * document.  Map authorities always bind the exact current sort, including
 * the otherwise omitted default.  An album remains a scalar predicate so a
 * Places token issued from an album cannot silently widen to the whole map.
 */
export function normalizeCatalogSelector(
  filter: CatalogFilter | null | undefined,
  albumID?: string | null
): NormalizedCatalogSelector | { error: string } {
  const normalized = normalizeCatalogFilter(filter);
  if ('error' in normalized) return normalized;
  const normalizedAlbumID = albumID === undefined || albumID === null || albumID === ''
    ? undefined
    : normalizeAlbumID(albumID);
  if (albumID !== undefined && albumID !== null && albumID !== '' && !normalizedAlbumID) {
    return { error: 'Album identity must be a valid UUID.' };
  }
  const sort = normalized.filter.sort ?? DEFAULT_CATALOG_SORT;
  if (normalized.filter.expression) {
    if (normalizedAlbumID) return { error: 'Boolean expression cannot be combined with an album context.' };
    const selector: CatalogSelector = {
      version: 7,
      expression: toSelectorExpressionWire(normalized.filter.expression),
      sort
    };
    const canonicalJSON = canonicalSelectorJSON(selector);
    return { selector, canonicalJSON, key: canonicalJSON };
  }

  const scalar: CatalogSelectorScalar = {
    ...(normalized.textTerms?.length ? { text_terms: normalized.textTerms } : {}),
    ...(normalized.terms.length ? { filename_terms: normalized.terms } : {}),
    ...(normalized.filter.captureAfter ? { capture_after: selectorInstant(normalized.filter.captureAfter) } : {}),
    ...(normalized.filter.captureBefore ? { capture_before: selectorInstant(normalized.filter.captureBefore) } : {}),
    ...(normalizedAlbumID ? { album_id: normalizedAlbumID } : {}),
    ...(normalized.filter.favorite ? { favorite: true as const } : {}),
    ...(normalized.filter.ratingMin === undefined ? {} : { rating_min: normalized.filter.ratingMin }),
    ...(normalized.filter.libraryFavorite ? { library_favorite: true as const } : {}),
    ...(normalized.filter.libraryRatingMin === undefined ? {} : { library_rating_min: normalized.filter.libraryRatingMin }),
    ...(normalized.filter.tagIDs?.length ? { tag_ids: normalized.filter.tagIDs } : {}),
    ...(normalized.filter.tagBranchIDs?.length ? { tag_branch_ids: normalized.filter.tagBranchIDs } : {}),
    ...(normalized.filter.analysisTagIDs?.length ? { analysis_tag_ids: normalized.filter.analysisTagIDs } : {}),
    ...(normalized.filter.analysisTagBranchIDs?.length ? { analysis_tag_branch_ids: normalized.filter.analysisTagBranchIDs } : {})
  };
  const selector: CatalogSelector = { version: normalized.filter.analysisTagIDs?.length || normalized.filter.analysisTagBranchIDs?.length ? 9 : normalized.textTerms?.length ? 8 : 7, scalar, sort };
  const canonicalJSON = canonicalSelectorJSON(selector);
  return { selector, canonicalJSON, key: canonicalJSON };
}

/** Encode a public filter as the v7 selector sent to the map authority API. */
export function encodeCatalogSelector(filter: CatalogFilter | null | undefined, albumID?: string | null): CatalogSelector {
  const normalized = normalizeCatalogSelector(filter, albumID);
  if ('error' in normalized) throw new Error(normalized.error);
  return normalized.selector;
}

function toSelectorExpressionWire(expression: CatalogExpression): CatalogSelectorExpression {
  return {
    version: 1,
    root: {
      any_of: expression.root.anyOf.map((clause) => ({
        ...(clause.filenameTerms ? { filename_terms: clause.filenameTerms } : {}),
        ...(clause.captureAfter ? { capture_after: selectorInstant(clause.captureAfter) } : {}),
        ...(clause.captureBefore ? { capture_before: selectorInstant(clause.captureBefore) } : {}),
        ...(clause.tagIDs ? { tag_ids: clause.tagIDs } : {}),
        ...(clause.tagBranchIDs ? { tag_branch_ids: clause.tagBranchIDs } : {})
      }))
    }
  };
}

function selectorInstant(value: string): string {
  const match = /^(.*)\.([0-9]+)Z$/u.exec(value);
  if (!match) return value;
  const fraction = match[2].replace(/0+$/u, '');
  return `${match[1]}${fraction ? `.${fraction}` : ''}Z`;
}

function canonicalSelectorJSON(value: CatalogSelector): string {
  const encoded = JSON.stringify(value);
  if (encoded === undefined) throw new Error('Catalog selector cannot be encoded.');
  // Go's encoding/json HTML-escapes these characters before hashing its
  // canonical selector document. JSON semantics remain identical on the wire.
  return encoded.replace(/[<>&\u2028\u2029]/gu, (character) => {
    switch (character) {
      case '<': return '\\u003c';
      case '>': return '\\u003e';
      case '&': return '\\u0026';
      case '\u2028': return '\\u2028';
      case '\u2029': return '\\u2029';
      default: return character;
    }
  });
}

export function catalogFilterInputFromFilter(filter: CatalogFilter | null | undefined): CatalogFilterInput {
  return {
    ...(filter?.text ? { text: filter.text } : {}),
    q: filter?.q ?? '',
    captureAfter: filter?.captureAfter ? rfc3339ToDatetimeLocal(filter.captureAfter) : '',
    captureBefore: filter?.captureBefore ? rfc3339ToDatetimeLocal(filter.captureBefore) : '',
    sort: filter?.sort ?? DEFAULT_CATALOG_SORT,
    tagIDs: filter?.tagIDs ? [...filter.tagIDs] : [],
    tagBranchIDs: filter?.tagBranchIDs ? [...filter.tagBranchIDs] : [],
    ...(filter?.analysisTagIDs?.length ? { analysisTagIDs: [...filter.analysisTagIDs] } : {}),
    ...(filter?.analysisTagBranchIDs?.length ? { analysisTagBranchIDs: [...filter.analysisTagBranchIDs] } : {}),
    favorite: filter?.favorite === true,
    ratingMin: filter?.ratingMin === undefined ? '' : String(filter.ratingMin),
    libraryFavorite: filter?.libraryFavorite === true,
    libraryRatingMin: filter?.libraryRatingMin === undefined ? '' : String(filter.libraryRatingMin)
  };
}

export function catalogFilterFromInput(input: Partial<CatalogFilterInput>):
  | NormalizedCatalogFilter
  | { error: string } {
  const after = input.captureAfter ? datetimeLocalToRFC3339(input.captureAfter) : '';
  if (input.captureAfter && !after) return { error: 'Enter a valid Captured From date and time.' };
  const before = input.captureBefore ? datetimeLocalToRFC3339(input.captureBefore) : '';
  if (input.captureBefore && !before) return { error: 'Enter a valid Captured Before date and time.' };
  return normalizeCatalogFilter({
    text: input.text,
    q: input.q,
    captureAfter: after || undefined,
    captureBefore: before || undefined,
    sort: input.sort,
    tagIDs: input.tagIDs,
    tagBranchIDs: input.tagBranchIDs,
    analysisTagIDs: input.analysisTagIDs,
    analysisTagBranchIDs: input.analysisTagBranchIDs,
    favorite: input.favorite,
    ratingMin: input.ratingMin,
    libraryFavorite: input.libraryFavorite,
    libraryRatingMin: input.libraryRatingMin
  });
}

export type CatalogURLView = 'timeline' | 'folders' | 'trash';

export type CatalogURLState = {
  view: CatalogURLView;
  filter: CatalogFilter;
  /** Opaque, authorization-scoped album predicate from the safe root URL. */
  albumID?: string;
  /** Opaque, short-lived Places result predicate from the safe root URL. */
  placeResultID?: string;
  /** Opaque, short-lived Search result predicate from the safe root URL. */
  searchResultID?: string;
};

export type ParsedCatalogURLState = {
  state: CatalogURLState;
  canonicalSearch: string;
  canonical: boolean;
};

export function serializeCatalogURLState(state: CatalogURLState): string {
  const parameters = new URLSearchParams();
  if (state.view === 'folders' || state.view === 'trash') parameters.set('view', state.view);
  const searchResultID = state.searchResultID === undefined ? undefined : normalizeSearchResultID(state.searchResultID);
  if (state.searchResultID !== undefined && !searchResultID) {
    throw new Error('Search result identity must be a valid UUID.');
  }
  if (searchResultID !== undefined && (state.view !== 'timeline' || state.albumID !== undefined || state.placeResultID !== undefined)) {
    throw new Error('Search result cannot be combined with this catalog context.');
  }
  if (state.view !== 'trash' && state.albumID !== undefined) {
    const albumID = normalizeAlbumID(state.albumID);
    if (!albumID) throw new Error('Album identity must be a valid UUID.');
    parameters.set('album', albumID);
  }
  if (state.placeResultID !== undefined && searchResultID === undefined) {
    if (state.view !== 'timeline' || state.albumID !== undefined) {
      throw new Error('Place result cannot be combined with this catalog context.');
    }
    const placeResultID = normalizePlaceResultID(state.placeResultID);
    if (!placeResultID) throw new Error('Place result identity must be a valid UUID.');
    parameters.set('place', placeResultID);
    // A Places result is a frozen private snapshot. Its selector, sort, and
    // album predicate were sealed when it was created and never travel in the
    // result URL or get replayed by a later Timeline request.
    return `?${parameters}`;
  }
  if (searchResultID !== undefined && state.filter.expression) {
    throw new Error('Boolean expression cannot be combined with this catalog context.');
  }
  if (searchResultID !== undefined) {
    parameters.set('search', searchResultID);
    return `?${parameters}`;
  }
  const normalized = normalizeCatalogFilter(state.filter);
  if ('filter' in normalized && normalized.filter.expression && (state.albumID !== undefined || state.placeResultID !== undefined)) {
    throw new Error('Boolean expression cannot be combined with this catalog context.');
  }
  if (state.view !== 'trash' && 'filter' in normalized) {
    if (normalized.filter.expression) parameters.set('expr', encodeCatalogExpression(normalized.filter.expression));
    if (normalized.filter.text) parameters.set('text', normalized.filter.text);
    if (normalized.filter.q) parameters.set('q', normalized.filter.q);
    if (normalized.filter.captureAfter) parameters.set('capture_after', normalized.filter.captureAfter);
    if (normalized.filter.captureBefore) parameters.set('capture_before', normalized.filter.captureBefore);
    if (normalized.filter.sort && normalized.filter.sort !== DEFAULT_CATALOG_SORT) {
      parameters.set('sort', normalized.filter.sort);
    }
    if (normalized.filter.tagIDs?.length) parameters.set('tag', normalized.filter.tagIDs.join(','));
    if (normalized.filter.tagBranchIDs?.length) parameters.set('tag_branch', normalized.filter.tagBranchIDs.join(','));
    if (normalized.filter.analysisTagIDs?.length) parameters.set('analysis_tag', normalized.filter.analysisTagIDs.join(','));
    if (normalized.filter.analysisTagBranchIDs?.length) parameters.set('analysis_tag_branch', normalized.filter.analysisTagBranchIDs.join(','));
    if (normalized.filter.favorite) parameters.set('favorite', '1');
    if (normalized.filter.ratingMin) parameters.set('rating_min', String(normalized.filter.ratingMin));
    if (normalized.filter.libraryFavorite) parameters.set('library_favorite', '1');
    if (normalized.filter.libraryRatingMin) parameters.set('library_rating_min', String(normalized.filter.libraryRatingMin));
  }
  const value = parameters.toString();
  return value ? `?${value}` : '';
}

export function parseCatalogURLState(search: string): ParsedCatalogURLState {
  const parameters = new URLSearchParams(search.startsWith('?') ? search.slice(1) : search);
  const viewParameter = parameters.get('view');
  const view = viewParameter === 'folders' || viewParameter === 'trash' ? viewParameter : 'timeline';
  const albumValues = parameters.getAll('album');
  const albumID = view === 'trash' ? undefined : albumValues.length === 1 ? normalizeAlbumID(albumValues[0]) : undefined;
  const placeValues = parameters.getAll('place');
  const placeResultID = view === 'timeline' && !albumID && placeValues.length === 1
    ? normalizePlaceResultID(placeValues[0])
    : undefined;
  const searchValues = parameters.getAll('search');
  const searchResultID = view === 'timeline' && !albumID && !placeResultID && searchValues.length === 1
    ? normalizeSearchResultID(searchValues[0])
    : undefined;
  const filter: CatalogFilter = {};
  const expressionParameter = uniqueParameter(parameters, 'expr');
  const expression = expressionParameter ? decodeCatalogExpression(expressionParameter) : undefined;
  const hasScalarPredicate = ['text', 'q', 'capture_after', 'capture_before', 'tag', 'tag_branch', 'analysis_tag', 'analysis_tag_branch', 'favorite', 'rating_min', 'library_favorite', 'library_rating_min']
    .some((key) => parameters.has(key));
  const fullText = normalizeFilenameQuery(searchResultID ? undefined : uniqueParameter(parameters, 'text'));
  if (!fullText.error && fullText.q) filter.text = fullText.q;
  const query = normalizeFilenameQuery(searchResultID ? undefined : uniqueParameter(parameters, 'q'));
  if (!query.error && query.q) filter.q = query.q;
  const captureAfter = normalizeUTCInstant(uniqueParameter(parameters, 'capture_after'));
  const captureBefore = normalizeUTCInstant(uniqueParameter(parameters, 'capture_before'));
  if (captureAfter && (!captureBefore || Date.parse(captureAfter) < Date.parse(captureBefore))) {
    filter.captureAfter = captureAfter;
  }
  if (captureBefore && (!captureAfter || Date.parse(captureAfter) < Date.parse(captureBefore))) {
    filter.captureBefore = captureBefore;
  }
  const sort = uniqueParameter(parameters, 'sort');
  if (isCatalogSort(sort) && sort !== DEFAULT_CATALOG_SORT) filter.sort = sort;
  const tags = normalizeTagFilterForURL(
    parameters.getAll('tag').flatMap((value) => value.split(',')),
    parameters.getAll('tag_branch').flatMap((value) => value.split(','))
  );
  if (tags.tagIDs.length) filter.tagIDs = tags.tagIDs;
  if (tags.tagBranchIDs.length) filter.tagBranchIDs = tags.tagBranchIDs;
  const analysisTags = normalizeTagFilterForURL(
    parameters.getAll('analysis_tag').flatMap((value) => value.split(',')),
    parameters.getAll('analysis_tag_branch').flatMap((value) => value.split(','))
  );
  const remaining = MAX_TAG_PREDICATES - tags.tagIDs.length - tags.tagBranchIDs.length;
  const exactAnalysisTags = analysisTags.tagIDs.slice(0, remaining);
  const branchAnalysisTags = analysisTags.tagBranchIDs.slice(0, remaining - exactAnalysisTags.length);
  if (exactAnalysisTags.length) filter.analysisTagIDs = exactAnalysisTags;
  if (branchAnalysisTags.length) filter.analysisTagBranchIDs = branchAnalysisTags;
  const favorite = uniqueParameter(parameters, 'favorite');
  if (favorite === '1') filter.favorite = true;
  const ratingMin = uniqueParameter(parameters, 'rating_min');
  const normalizedRatingMin = normalizeRatingMin(ratingMin);
  if (!('error' in normalizedRatingMin) && normalizedRatingMin.value !== undefined) filter.ratingMin = normalizedRatingMin.value;
  const libraryFavorite = uniqueParameter(parameters, 'library_favorite');
  if (libraryFavorite === '1') filter.libraryFavorite = true;
  const libraryRatingMin = uniqueParameter(parameters, 'library_rating_min');
  const normalizedLibraryRatingMin = normalizeRatingMin(libraryRatingMin);
  if (!('error' in normalizedLibraryRatingMin) && normalizedLibraryRatingMin.value !== undefined) filter.libraryRatingMin = normalizedLibraryRatingMin.value;
  if (expression && !('error' in expression) && !hasScalarPredicate && !albumID && !placeResultID && !searchResultID) {
    filter.expression = expression;
  }
  const state = {
    view,
    filter: view === 'trash' || searchResultID || placeResultID ? {} : filter,
    ...(albumID ? { albumID } : {}),
    ...(placeResultID ? { placeResultID } : {}),
    ...(searchResultID ? { searchResultID } : {})
  } satisfies CatalogURLState;
  const canonicalSearch = serializeCatalogURLState(state);
  return { state, canonicalSearch, canonical: canonicalSearch === (search ? (search.startsWith('?') ? search : `?${search}`) : '') };
}

/**
 * Normalize an opaque album identity for client requests and URL state. This
 * intentionally does not resolve the ID or learn whether it is authorized or
 * current; a syntactically valid stale ID is still a safe ordinary predicate.
 */
export function normalizeAlbumID(value: unknown): string | undefined {
  if (typeof value !== 'string' || value !== value.trim() || !UUID.test(value)) return undefined;
  return value.toLowerCase();
}

/** Normalize an opaque Places result identity without resolving its authority. */
export function normalizePlaceResultID(value: unknown): string | undefined {
  if (typeof value !== 'string' || value !== value.trim()) return undefined;
  const normalized = value.toLowerCase();
  return UUID.test(normalized) ? normalized : undefined;
}

/** Normalize an opaque Search result identity without resolving its authority. */
export function normalizeSearchResultID(value: unknown): string | undefined {
  if (typeof value !== 'string' || value !== value.trim()) return undefined;
  const normalized = value.toLowerCase();
  return UUID.test(normalized) ? normalized : undefined;
}

function uniqueParameter(parameters: URLSearchParams, key: string): string | undefined {
  const values = parameters.getAll(key);
  return values.length === 1 ? values[0] : undefined;
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;

function normalizeTagFilter(tagIDs: unknown, tagBranchIDs: unknown): { tagIDs: string[]; tagBranchIDs: string[] } | { error: string } {
  if (tagIDs !== undefined && !Array.isArray(tagIDs)) return { error: 'Tag filters must be lists.' };
  if (tagBranchIDs !== undefined && !Array.isArray(tagBranchIDs)) return { error: 'Tag filters must be lists.' };
  const exact = normalizeTagValues(tagIDs as unknown[] | undefined, false);
  const branches = normalizeTagValues(tagBranchIDs as unknown[] | undefined, false);
  if (!exact || !branches) return { error: 'Tag filters must contain UUIDs.' };
  const exactSet = new Set(exact);
  const filteredBranches = branches.filter((id) => !exactSet.has(id));
  if (exact.length + filteredBranches.length > MAX_TAG_PREDICATES) {
    return { error: `Choose no more than ${MAX_TAG_PREDICATES} tag filters.` };
  }
  return { tagIDs: exact, tagBranchIDs: filteredBranches };
}

function normalizeFavorite(value: unknown): { value: boolean } | { error: string } {
  if (value === undefined || value === null || value === '' || value === false) return { value: false };
  if (value === true || value === '1') return { value: true };
  return { error: 'Favorite filters must be exactly 1.' };
}

function normalizeRatingMin(value: unknown): { value?: 1 | 2 | 3 | 4 | 5 } | { error: string } {
  if (value === undefined || value === null || value === '') return {};
  const parsed = typeof value === 'number' ? value : typeof value === 'string' && /^[1-5]$/.test(value) ? Number(value) : NaN;
  if (parsed !== 1 && parsed !== 2 && parsed !== 3 && parsed !== 4 && parsed !== 5) {
    return { error: 'Rating minimum must be exactly 1 through 5.' };
  }
  return { value: parsed };
}

function normalizeTagFilterForURL(tagIDs: string[], tagBranchIDs: string[]): { tagIDs: string[]; tagBranchIDs: string[] } {
  const exact = normalizeTagValues(tagIDs, true) ?? [];
  const branches = normalizeTagValues(tagBranchIDs, true) ?? [];
  const exactSet = new Set(exact);
  return {
    tagIDs: exact.slice(0, MAX_TAG_PREDICATES),
    tagBranchIDs: branches.filter((id) => !exactSet.has(id)).slice(0, Math.max(0, MAX_TAG_PREDICATES - exact.length))
  };
}

function normalizeTagValues(values: unknown[] | undefined, tolerateMalformed: boolean): string[] | null {
  if (!values) return [];
  const normalized = new Set<string>();
  for (const value of values) {
    if (typeof value !== 'string' || !UUID.test(value)) {
      if (tolerateMalformed) continue;
      return null;
    }
    normalized.add(value.toLowerCase());
  }
  return [...normalized].sort();
}

export function datetimeLocalToRFC3339(value: string): string | null {
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?$/.exec(value);
  if (!match) return null;
  const [, yearText, monthText, dayText, hourText, minuteText, secondText] = match;
  const year = Number(yearText);
  const month = Number(monthText);
  const day = Number(dayText);
  const hour = Number(hourText);
  const minute = Number(minuteText);
  const second = Number(secondText ?? '0');
  const local = new Date(year, month - 1, day, hour, minute, second, 0);
  if (
    local.getFullYear() !== year ||
    local.getMonth() !== month - 1 ||
    local.getDate() !== day ||
    local.getHours() !== hour ||
    local.getMinutes() !== minute ||
    local.getSeconds() !== second
  ) return null;
  return local.toISOString();
}

export function rfc3339ToDatetimeLocal(value: string): string {
  const date = new Date(value);
  if (!Number.isFinite(date.valueOf())) return '';
  return `${date.getFullYear().toString().padStart(4, '0')}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}T${String(date.getHours()).padStart(2, '0')}:${String(date.getMinutes()).padStart(2, '0')}`;
}

function utf8ByteLength(value: string): number {
  return new TextEncoder().encode(value).byteLength;
}

function isControlCharacter(value: string): boolean {
  const codePoint = value.codePointAt(0) ?? 0;
  return (codePoint >= 0 && codePoint <= 0x1f) || (codePoint >= 0x7f && codePoint <= 0x9f);
}
