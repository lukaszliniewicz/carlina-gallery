import { APIError } from './auth';
import { isTimelineItem, type TimelineItem } from './gallery';
import { CATALOG_SORTS, DEFAULT_CATALOG_SORT, normalizeFilenameQuery, normalizeUTCInstant, type CatalogSort } from './catalog-query';

/**
 * The browser stores the expression, never its resolved member set.  The
 * server re-evaluates each predicate against its current authorization and
 * projection generations when the smart album is opened.
 */
export type SmartAlbumExpression = {
  filename_terms: string[];
  capture_after?: string;
  capture_before?: string;
  exact_tag_node_ids: string[];
  tag_branch_node_ids: string[];
  static_album_id?: string;
  sort: CatalogSort;
};

export type SmartAlbum = {
  id: string;
  library_id: string;
  name: string;
  archived?: boolean;
  generation: number;
  head_revision_id: string;
  created_at: string;
  expression: SmartAlbumExpression;
};

export type SmartAlbumHistoryEntry = {
  revision_id: string;
  generation: number;
  operation: 'create' | 'rename' | 'update_expression' | 'archive' | 'reactivate' | 'restore_expression';
  name: string;
  expression: SmartAlbumExpression;
  archived?: boolean;
  created_at: string;
  created_by: string;
};

export type SmartAlbumStatus = {
  album: SmartAlbum;
  library_generation: number;
  history: SmartAlbumHistoryEntry[];
  replayed?: boolean;
};

export type SmartAlbumPage = {
  albums: SmartAlbum[];
  library_generation: number;
  next_cursor?: string;
};

export type SmartAlbumItemPage = {
  album: SmartAlbum;
  items: TimelineItem[];
  next_cursor?: string;
};

export type CreateSmartAlbumCommand = {
  operation: 'create';
  expected_generation: 0;
  name: string;
  expression: SmartAlbumExpression;
};

export type ExistingSmartAlbumCommand =
  | { operation: 'rename'; expected_generation: number; name: string }
  | { operation: 'update_expression'; expected_generation: number; expression: SmartAlbumExpression }
  | { operation: 'archive' | 'reactivate'; expected_generation: number }
  | { operation: 'restore_expression'; expected_generation: number; restore_revision_id: string };

export type SmartAlbumRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

export type SmartAlbumRequestWitness = {
  generation: number;
  libraryID: string;
  smartAlbumID?: string;
};

export type Fetcher = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const SAFE_TEXT = /^[^\u0000-\u001f\u007f]+$/u;
const MAX_NAME_CODE_POINTS = 160;
const MAX_TERM_CODE_POINTS = 64;
const MAX_TERMS = 4;
const MAX_TAG_PREDICATES = 8;

export async function listSmartAlbums(
  libraryID: string,
  cursor = '',
  limit = 60,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<SmartAlbumPage> {
  const query = new URLSearchParams();
  if (cursor) query.set('cursor', cursor);
  query.set('limit', String(limit));
  const payload = await smartAlbumRequest(
    fetcher,
    `/api/v1/libraries/${encodeURIComponent(libraryID)}/smart-albums?${query}`,
    { method: 'GET' },
    signal
  );
  if (!isSmartAlbumPage(payload)) throw new Error('The smart albums response is invalid.');
  return payload;
}

export async function getSmartAlbumStatus(
  smartAlbumID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<SmartAlbumStatus> {
  const payload = await smartAlbumRequest(
    fetcher,
    `/api/v1/smart-albums/${encodeURIComponent(smartAlbumID)}`,
    { method: 'GET' },
    signal
  );
  if (!isSmartAlbumStatus(payload)) throw new Error('The smart album status response is invalid.');
  return payload;
}

export async function getSmartAlbumItems(
  smartAlbumID: string,
  cursor = '',
  limit = 60,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<SmartAlbumItemPage> {
  const query = new URLSearchParams();
  if (cursor) query.set('cursor', cursor);
  query.set('limit', String(limit));
  const payload = await smartAlbumRequest(
    fetcher,
    `/api/v1/smart-albums/${encodeURIComponent(smartAlbumID)}/items?${query}`,
    { method: 'GET' },
    signal
  );
  if (!isSmartAlbumItemPage(payload)) throw new Error('The smart album items response is invalid.');
  return payload;
}

export async function createSmartAlbum(
  libraryID: string,
  name: string,
  expression: SmartAlbumExpression,
  csrfToken: string,
  options: SmartAlbumRequestOptions = {}
): Promise<SmartAlbumStatus> {
  return sendSmartAlbumCommand(
    `/api/v1/libraries/${encodeURIComponent(libraryID)}/smart-albums/commands`,
    { operation: 'create', expected_generation: 0, name, expression },
    csrfToken,
    options
  );
}

export async function updateSmartAlbum(
  smartAlbumID: string,
  command: ExistingSmartAlbumCommand,
  csrfToken: string,
  options: SmartAlbumRequestOptions = {}
): Promise<SmartAlbumStatus> {
  return sendSmartAlbumCommand(
    `/api/v1/smart-albums/${encodeURIComponent(smartAlbumID)}/commands`,
    command,
    csrfToken,
    options
  );
}

async function sendSmartAlbumCommand(
  input: RequestInfo | URL,
  command: CreateSmartAlbumCommand | ExistingSmartAlbumCommand,
  csrfToken: string,
  options: SmartAlbumRequestOptions
): Promise<SmartAlbumStatus> {
  if (!isSmartAlbumCommand(command)) throw new APIError('The smart album command is invalid.', 400, 'invalid_smart_album_input');
  const payload = await smartAlbumRequest(
    options.fetcher ?? fetch,
    input,
    {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'X-CSRF-Token': csrfToken,
        'Idempotency-Key': options.idempotencyKey ?? newIdempotencyKey()
      },
      body: JSON.stringify(command)
    },
    options.signal
  );
  if (!isSmartAlbumStatus(payload)) throw new Error('The smart album command response is invalid.');
  return payload;
}

async function smartAlbumRequest(
  fetcher: Fetcher,
  input: RequestInfo | URL,
  init: RequestInit,
  signal?: AbortSignal
): Promise<unknown> {
  const controller = new AbortController();
  const abortFromCaller = () => controller.abort();
  signal?.addEventListener('abort', abortFromCaller, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), 15_000);
  try {
    const response = await fetcher(input, {
      credentials: 'same-origin',
      cache: 'no-store',
      ...init,
      headers: { Accept: 'application/json', ...init.headers },
      signal: controller.signal
    });
    if (!response.ok) throw smartAlbumAPIError(response.status, await response.json().catch(() => undefined));
    const payload: unknown = await response.json();
    return hydrateSmartAlbumPayload(payload);
  } finally {
    globalThis.clearTimeout(timeout);
    signal?.removeEventListener('abort', abortFromCaller);
  }
}

export function isSmartAlbumPage(value: unknown): value is SmartAlbumPage {
  return isRecord(value) && hasExactKeys(value, ['albums', 'library_generation'], ['next_cursor']) &&
    isGeneration(value.library_generation) && Array.isArray(value.albums) &&
    value.albums.every((album) => isSmartAlbum(album)) && optionalCursor(value.next_cursor);
}

export function isSmartAlbumStatus(value: unknown): value is SmartAlbumStatus {
  return isRecord(value) && hasExactKeys(value, ['album', 'library_generation', 'history'], ['replayed']) &&
    isSmartAlbum(value.album) && isGeneration(value.library_generation) &&
    Array.isArray(value.history) && value.history.every(isSmartAlbumHistoryEntry) &&
    (value.replayed === undefined || typeof value.replayed === 'boolean');
}

export function isSmartAlbumItemPage(value: unknown): value is SmartAlbumItemPage {
  return isRecord(value) && hasExactKeys(value, ['album', 'items'], ['next_cursor']) &&
    isSmartAlbum(value.album) && Array.isArray(value.items) && value.items.every(isTimelineItem) &&
    optionalCursor(value.next_cursor);
}

export function isSmartAlbumExpression(value: unknown): value is SmartAlbumExpression {
  if (!isRecord(value) || !hasExactKeys(value, ['sort'], ['filename_terms', 'capture_after', 'capture_before', 'exact_tag_node_ids', 'tag_branch_node_ids', 'static_album_id'])) return false;
  const filenameTerms = value.filename_terms === undefined ? [] : value.filename_terms;
  const exactTags = value.exact_tag_node_ids === undefined ? [] : value.exact_tag_node_ids;
  const branchTags = value.tag_branch_node_ids === undefined ? [] : value.tag_branch_node_ids;
  if (!Array.isArray(filenameTerms) || filenameTerms.length > MAX_TERMS || !filenameTerms.every(isFilenameTerm)) return false;
  if (!isUUIDArray(exactTags) || !isUUIDArray(branchTags)) return false;
  if (exactTags.length + branchTags.length > MAX_TAG_PREDICATES) return false;
  if (!(CATALOG_SORTS as readonly string[]).includes(String(value.sort))) return false;
  if (value.capture_after !== undefined && !isUTCInstant(value.capture_after)) return false;
  if (value.capture_before !== undefined && !isUTCInstant(value.capture_before)) return false;
  if (value.capture_after !== undefined && value.capture_before !== undefined && Date.parse(value.capture_after) >= Date.parse(value.capture_before)) return false;
  return value.static_album_id === undefined || isUUID(value.static_album_id);
}

export function isSmartAlbum(value: unknown): value is SmartAlbum {
  return isRecord(value) && hasExactKeys(value, ['id', 'library_id', 'name', 'generation', 'head_revision_id', 'created_at', 'expression'], ['archived']) &&
    isUUID(value.id) && isUUID(value.library_id) && isName(value.name) && isPositiveGeneration(value.generation) &&
    isUUID(value.head_revision_id) && isCanonicalRFC3339(value.created_at) &&
    (value.archived === undefined || typeof value.archived === 'boolean') && isSmartAlbumExpression(value.expression);
}

export function isSmartAlbumHistoryEntry(value: unknown): value is SmartAlbumHistoryEntry {
  return isRecord(value) && hasExactKeys(value, ['revision_id', 'generation', 'operation', 'name', 'expression', 'created_at', 'created_by'], ['archived']) &&
    isUUID(value.revision_id) && isPositiveGeneration(value.generation) &&
    ['create', 'rename', 'update_expression', 'archive', 'reactivate', 'restore_expression'].includes(String(value.operation)) &&
    isName(value.name) && isSmartAlbumExpression(value.expression) && isCanonicalRFC3339(value.created_at) &&
    isSafeText(value.created_by, 200) && (value.archived === undefined || typeof value.archived === 'boolean');
}

function isSmartAlbumCommand(value: unknown): value is CreateSmartAlbumCommand | ExistingSmartAlbumCommand {
  if (!isRecord(value) || !isGeneration(value.expected_generation) || typeof value.operation !== 'string') return false;
  if (value.operation === 'create') return hasExactKeys(value, ['operation', 'expected_generation', 'name', 'expression']) && value.expected_generation === 0 && isName(value.name) && isSmartAlbumExpression(value.expression);
  if (value.operation === 'rename') return hasExactKeys(value, ['operation', 'expected_generation', 'name']) && isName(value.name);
  if (value.operation === 'update_expression') return hasExactKeys(value, ['operation', 'expected_generation', 'expression']) && isSmartAlbumExpression(value.expression);
  if (value.operation === 'archive' || value.operation === 'reactivate') return hasExactKeys(value, ['operation', 'expected_generation']);
  return value.operation === 'restore_expression' && hasExactKeys(value, ['operation', 'expected_generation', 'restore_revision_id']) && isUUID(value.restore_revision_id);
}

export function smartAlbumExpressionFromCatalogValues(values: {
  filename_terms?: string[];
  capture_after?: string;
  capture_before?: string;
  exact_tag_node_ids?: string[];
  tag_branch_node_ids?: string[];
  static_album_id?: string;
  sort?: CatalogSort;
}): SmartAlbumExpression | { error: string } {
  const filenameTerms = values.filename_terms ?? [];
  if (!Array.isArray(filenameTerms) || filenameTerms.length > MAX_TERMS || !filenameTerms.every(isFilenameTerm)) return { error: 'Use no more than four literal filename terms, each between 3 and 64 characters.' };
  const exact = uniqueUUIDs(values.exact_tag_node_ids ?? []);
  const branchValues = uniqueUUIDs(values.tag_branch_node_ids ?? []);
  if (!exact || !branchValues) return { error: 'Choose authorized tag predicates.' };
  const branch = branchValues.filter((id) => !exact.includes(id));
  if (exact.length + branch.length > MAX_TAG_PREDICATES) return { error: 'Choose no more than eight authorized tag predicates.' };
  const after = values.capture_after ? normalizeUTCInstant(values.capture_after) : undefined;
  const before = values.capture_before ? normalizeUTCInstant(values.capture_before) : undefined;
  if (values.capture_after && !after) return { error: 'Enter a valid UTC Captured From value.' };
  if (values.capture_before && !before) return { error: 'Enter a valid UTC Captured Before value.' };
  if (after && before && Date.parse(after) >= Date.parse(before)) return { error: 'Captured Before must be later than Captured From.' };
  const sort = values.sort ?? DEFAULT_CATALOG_SORT;
  if (!(CATALOG_SORTS as readonly string[]).includes(sort)) return { error: 'Choose a valid catalogue order.' };
  if (values.static_album_id !== undefined && !isUUID(values.static_album_id)) return { error: 'Choose an authorized static album.' };
  return {
    filename_terms: [...new Set(filenameTerms.map((term) => term.toLowerCase()))].sort(),
    ...(after ? { capture_after: after } : {}),
    ...(before ? { capture_before: before } : {}),
    exact_tag_node_ids: exact,
    tag_branch_node_ids: branch,
    ...(values.static_album_id ? { static_album_id: values.static_album_id.toLowerCase() } : {}),
    sort
  };
}

export function smartAlbumExpressionIsMeaningful(expression: SmartAlbumExpression): boolean {
  return expression.filename_terms.length > 0 || Boolean(expression.capture_after || expression.capture_before) ||
    expression.exact_tag_node_ids.length > 0 || expression.tag_branch_node_ids.length > 0 || expression.static_album_id !== undefined || expression.sort !== DEFAULT_CATALOG_SORT;
}

/** Compares definitions after applying the same canonicalization as writes. */
export function smartAlbumExpressionsEqual(left: SmartAlbumExpression, right: SmartAlbumExpression): boolean {
  return JSON.stringify(canonicalExpressionForComparison(left)) === JSON.stringify(canonicalExpressionForComparison(right));
}

export function smartAlbumDefinitionChanges(
  current: SmartAlbum,
  nextName: string,
  nextExpression: SmartAlbumExpression
): { nameChanged: boolean; expressionChanged: boolean; changed: boolean } {
  const nameChanged = nextName.trim() !== current.name;
  const expressionChanged = !smartAlbumExpressionsEqual(current.expression, nextExpression);
  return { nameChanged, expressionChanged, changed: nameChanged || expressionChanged };
}

/** Only an earlier, materially different expression is a useful restore target. */
export function smartAlbumCanRestore(current: SmartAlbum, entry: SmartAlbumHistoryEntry): boolean {
  return entry.revision_id !== current.head_revision_id && !smartAlbumExpressionsEqual(entry.expression, current.expression);
}

/** Shared generation/library/selection fence for late list, status, and item responses. */
export function smartAlbumRequestIsCurrent(
  request: SmartAlbumRequestWitness,
  current: SmartAlbumRequestWitness,
  aborted = false
): boolean {
  return !aborted && request.generation === current.generation && request.libraryID.toLowerCase() === current.libraryID.toLowerCase() &&
    (request.smartAlbumID === undefined || request.smartAlbumID.toLowerCase() === (current.smartAlbumID ?? '').toLowerCase());
}

export function smartAlbumExpressionSummary(expression: SmartAlbumExpression, staticAlbumName?: string): string {
  const parts: string[] = [];
  if (expression.filename_terms.length) parts.push(`Filename: ${expression.filename_terms.join(' · ')}`);
  if (expression.capture_after) parts.push(`From ${formatUTC(expression.capture_after)}`);
  if (expression.capture_before) parts.push(`Before ${formatUTC(expression.capture_before)}`);
  if (expression.exact_tag_node_ids.length) parts.push(`${expression.exact_tag_node_ids.length} exact tag${expression.exact_tag_node_ids.length === 1 ? '' : 's'}`);
  if (expression.tag_branch_node_ids.length) parts.push(`${expression.tag_branch_node_ids.length} tag branch${expression.tag_branch_node_ids.length === 1 ? '' : 'es'}`);
  if (expression.static_album_id) parts.push(`Static album: ${staticAlbumName ?? 'Unavailable album dependency'}`);
  parts.push(sortLabel(expression.sort));
  return parts.join(' · ');
}

export function smartAlbumErrorMessage(error: unknown): string {
  if (error instanceof APIError) {
    if (error.status === 401) return 'Your session has expired. Sign in again to manage smart albums.';
    if (error.status === 403) return 'Your current library role cannot perform that smart album action.';
    if (error.status === 404) return 'That smart album or photograph is no longer available.';
    if (error.status === 409) return 'This smart album changed elsewhere. Reloading its current state…';
    if (error.status === 503) return 'Smart albums are temporarily unavailable. Try again shortly.';
  }
  if (error instanceof DOMException && error.name === 'AbortError') return '';
  return 'The smart album request could not be completed. Try again.';
}

function sortLabel(sort: CatalogSort): string {
  return {
    capture_newest: 'Captured — newest first',
    capture_oldest: 'Captured — oldest first',
    import_newest: 'Added — newest first',
    import_oldest: 'Added — oldest first',
    filename_ascending: 'Filename — A to Z'
  }[sort];
}

function canonicalExpressionForComparison(expression: SmartAlbumExpression): SmartAlbumExpression {
  const normalized = smartAlbumExpressionFromCatalogValues({
    filename_terms: expression.filename_terms,
    capture_after: expression.capture_after,
    capture_before: expression.capture_before,
    exact_tag_node_ids: expression.exact_tag_node_ids,
    tag_branch_node_ids: expression.tag_branch_node_ids,
    static_album_id: expression.static_album_id,
    sort: expression.sort
  });
  return 'error' in normalized ? expression : normalized;
}

function formatUTC(value: string): string {
  return value.replace('T', ' ').replace(/\.000Z$/, ' UTC').replace(/Z$/, ' UTC');
}

function uniqueUUIDs(values: string[]): string[] | null {
  if (!Array.isArray(values) || !values.every(isUUID)) return null;
  return [...new Set(values.map((value) => value.toLowerCase()))].sort();
}

function isFilenameTerm(value: unknown): value is string {
  if (typeof value !== 'string' || value.length === 0 || [...value].length > MAX_TERM_CODE_POINTS || !SAFE_TEXT.test(value) || /\s/u.test(value) || value.includes('"')) return false;
  const normalized = normalizeFilenameQuery(value);
  return !normalized.error && normalized.terms.length === 1;
}

function isUTCInstant(value: unknown): value is string {
  return typeof value === 'string' && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{3})?Z$/.test(value) && !Number.isNaN(Date.parse(value));
}

function isCanonicalRFC3339(value: unknown): value is string {
  return typeof value === 'string' && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value) && !Number.isNaN(Date.parse(value));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && UUID.test(value);
}

function isUUIDArray(value: unknown): value is string[] {
  return Array.isArray(value) && value.every(isUUID);
}

function isName(value: unknown): value is string {
  return isSafeText(value, MAX_NAME_CODE_POINTS) && [...value].length <= MAX_NAME_CODE_POINTS && value.trim().length > 0;
}

function isSafeText(value: unknown, maximum: number): value is string {
  return typeof value === 'string' && value.length > 0 && [...value].length <= maximum && SAFE_TEXT.test(value);
}

function isGeneration(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isPositiveGeneration(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 1;
}

function optionalCursor(value: unknown): boolean {
  return value === undefined || (typeof value === 'string' && value.length > 0 && value.length <= 4096 && SAFE_TEXT.test(value));
}

function hasExactKeys(value: unknown, required: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return required.every((key) => Object.hasOwn(value, key)) && keys.every((key) => required.includes(key) || optional.includes(key));
}

function newIdempotencyKey(): string {
  if (typeof globalThis.crypto?.randomUUID === 'function') return globalThis.crypto.randomUUID();
  return `smart-album-${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

function smartAlbumAPIError(status: number, payload: unknown): APIError {
  if (isRecord(payload) && isRecord(payload.error)) {
    const code = typeof payload.error.code === 'string' ? payload.error.code : 'request_failed';
    const message = typeof payload.error.message === 'string' ? payload.error.message : 'The smart album request failed.';
    return new APIError(message, status, code);
  }
  return new APIError('The smart album request failed.', status, 'request_failed');
}

/** Go's public projection omits empty expression slices; keep the browser
 * model total while retaining strict rejection of every unknown field. */
function hydrateSmartAlbumPayload(value: unknown): unknown {
  if (!isRecord(value)) return value;
  if (Object.hasOwn(value, 'albums') && Array.isArray(value.albums)) {
    return { ...value, albums: value.albums.map(hydrateSmartAlbum) };
  }
  if (Object.hasOwn(value, 'album')) {
    return {
      ...value,
      album: hydrateSmartAlbum(value.album),
      ...(Array.isArray(value.history) ? { history: value.history.map(hydrateSmartAlbumHistory) } : {})
    };
  }
  if (Object.hasOwn(value, 'items') && Array.isArray(value.items)) return value;
  return value;
}

function hydrateSmartAlbum(value: unknown): unknown {
  if (!isRecord(value)) return value;
  return { ...value, expression: hydrateSmartAlbumExpression(value.expression) };
}

function hydrateSmartAlbumHistory(value: unknown): unknown {
  if (!isRecord(value)) return value;
  return { ...value, expression: hydrateSmartAlbumExpression(value.expression) };
}

function hydrateSmartAlbumExpression(value: unknown): unknown {
  if (!isRecord(value)) return value;
  const captureAfter = value.capture_after === undefined ? undefined : normalizeUTCInstant(value.capture_after);
  const captureBefore = value.capture_before === undefined ? undefined : normalizeUTCInstant(value.capture_before);
  return {
    ...value,
    filename_terms: value.filename_terms ?? [],
    exact_tag_node_ids: value.exact_tag_node_ids ?? [],
    tag_branch_node_ids: value.tag_branch_node_ids ?? [],
    ...(value.capture_after === undefined ? {} : { capture_after: captureAfter ?? value.capture_after }),
    ...(value.capture_before === undefined ? {} : { capture_before: captureBefore ?? value.capture_before })
  };
}
