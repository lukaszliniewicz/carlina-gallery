import type { Fetcher } from './auth';

export type { Fetcher } from './auth';

export type TaxonomyCardinality = 'single' | 'multiple';
export type TaxonomyNode = {
  id: string;
  parent_id?: string | null;
  label: string;
  slug: string;
  cardinality: TaxonomyCardinality;
  deprecated?: boolean;
};

export type TaxonomyHistoryEntry = {
  version_id: string;
  generation: number;
  operation: 'seed' | 'create' | 'rename' | 'move' | 'deprecate' | 'reactivate' | 'restore';
  created_at: string;
  created_by: string;
};

export type TaxonomyStatus = {
  library_id: string;
  generation: number;
  version_id: string;
  nodes: TaxonomyNode[];
  history: TaxonomyHistoryEntry[];
  replayed?: boolean;
};

export type TaxonomyCommand =
  | {
      operation: 'create';
      expected_generation: number;
      parent_node_id: string;
      label: string;
    }
  | {
      operation: 'rename';
      expected_generation: number;
      node_id: string;
      label: string;
    }
  | {
      operation: 'move';
      expected_generation: number;
      node_id: string;
      parent_node_id: string;
    }
  | {
      operation: 'deprecate' | 'reactivate';
      expected_generation: number;
      node_id: string;
    }
  | {
      operation: 'restore';
      expected_generation: number;
      restore_version_id: string;
    };

export type UserTag = {
  node_id: string;
  label: string;
  slug: string;
  path: string;
  ancestors: TaxonomyNode[];
  deprecated?: boolean;
};

export type UserTagHistoryEntry = {
  revision_id: string;
  generation: number;
  operation: 'set' | 'restore';
  node_ids: string[];
  created_at: string;
  created_by: string;
};

export type UserTagStatus = {
  asset_id: string;
  revision_id: string;
  library_id: string;
  generation: number;
  taxonomy_generation: number;
  taxonomy_version_id: string;
  tags: UserTag[];
  history: UserTagHistoryEntry[];
  replayed?: boolean;
};

export type UserTagCommand = {
  revision_id: string;
  expected_generation: number;
  expected_taxonomy_generation: number;
  operation: 'set';
  node_ids: string[];
} | {
  revision_id: string;
  expected_generation: number;
  expected_taxonomy_generation: number;
  operation: 'restore';
  restore_revision_id: string;
};

export class TaxonomyTagError extends Error {
  constructor(
    public readonly status: number,
    public readonly code: string,
    message = 'The taxonomy or tag request could not be completed.'
  ) {
    super(message);
    this.name = 'TaxonomyTagError';
  }
}

export function taxonomyTagErrorMessage(error: unknown): string {
  if (!(error instanceof TaxonomyTagError)) {
    return 'The taxonomy or tags could not be updated. Please try again.';
  }
  if (error.status === 401) return 'Your session has expired. Sign in again, then try again.';
  if (error.status === 403) return 'Your current library role cannot perform this action.';
  if (error.status === 404) return 'This library or photograph is no longer available.';
  if (error.status === 409 || error.code === 'taxonomy_conflict' || error.code === 'user_tags_conflict') {
    return 'This changed elsewhere. Reload the authoritative state before saving again.';
  }
  if (error.status === 400) return 'The submitted taxonomy or tag selection is not valid.';
  return 'The taxonomy or tags could not be updated. Please try again.';
}

export function isTaxonomyStatus(value: unknown, expectedLibraryID?: string): value is TaxonomyStatus {
  if (!hasExactKeys(value, ['library_id', 'generation', 'version_id', 'nodes', 'history'], ['replayed'])) return false;
  if (
    !isUUID(value.library_id) ||
    (expectedLibraryID !== undefined && value.library_id !== expectedLibraryID) ||
    !isPositiveSafeInteger(value.generation) ||
    !isUUID(value.version_id) ||
    !Array.isArray(value.nodes) || value.nodes.length < 5 || value.nodes.length > 512 ||
    !value.nodes.every((node) => isTaxonomyNode(node)) ||
    !Array.isArray(value.history) || value.history.length > 50 ||
    !value.history.every((entry) => isTaxonomyHistoryEntry(entry)) ||
    (value.replayed !== undefined && typeof value.replayed !== 'boolean')
  ) return false;

  const ids = new Set(value.nodes.map((node) => node.id));
  const roots = value.nodes.filter((node) => node.parent_id == null);
  const siblingSlugs = value.nodes.filter((node) => node.deprecated !== true).map((node) => `${node.parent_id ?? ''}\u0000${node.slug}`);
  if (roots.length !== 5 || new Set(siblingSlugs).size !== siblingSlugs.length) return false;
  if (value.nodes.some((node) => node.parent_id != null && !ids.has(node.parent_id))) return false;
  if (value.nodes.some((node) => node.parent_id === node.id)) return false;
  // A bounded walk rejects cycles without trusting an arbitrary graph supplied by
  // a compromised proxy. Every node must reach one of the five roots.
  for (const node of value.nodes) {
    const seen = new Set<string>();
    let current: TaxonomyNode | undefined = node;
    while (current.parent_id != null) {
      if (seen.has(current.id)) return false;
      seen.add(current.id);
      current = value.nodes.find((candidate) => candidate.id === current!.parent_id);
      if (!current || seen.size > 8) return false;
    }
  }
  const generation = value.generation;
  return value.history.every((entry) => entry.generation <= generation);
}

export function isTaxonomyNode(value: unknown): value is TaxonomyNode {
  if (!hasExactKeys(value, ['id', 'label', 'slug', 'cardinality'], ['parent_id', 'deprecated'])) return false;
  return (
    isUUID(value.id) &&
    (value.parent_id === undefined || value.parent_id === null || isUUID(value.parent_id)) &&
    isSafeDisplayText(value.label, 1, 160) &&
    isSafeSlug(value.slug) &&
    (value.cardinality === 'single' || value.cardinality === 'multiple') &&
    (value.deprecated === undefined || typeof value.deprecated === 'boolean')
  );
}

/**
 * Returns a safe human-readable path from the already-authorized taxonomy
 * projection. Stable IDs are used only for the in-memory parent walk; only
 * bounded taxonomy labels are returned to the UI.
 */
export function taxonomyDisplayPath(nodeOrID: TaxonomyNode | string, nodes: TaxonomyNode[]): string {
  const byID = new Map(nodes.map((node) => [node.id.toLowerCase(), node]));
  let current = typeof nodeOrID === 'string' ? byID.get(nodeOrID.toLowerCase()) : nodeOrID;
  const labels: string[] = [];
  const visited = new Set<string>();
  while (current && !visited.has(current.id.toLowerCase()) && labels.length < 8) {
    visited.add(current.id.toLowerCase());
    if (!isSafeTaxonomyDisplayLabel(current.label)) return 'Unavailable tag filter';
    labels.push(current.label);
    current = current.parent_id ? byID.get(current.parent_id.toLowerCase()) : undefined;
  }
  return labels.reverse().join(' / ') || 'Unavailable tag filter';
}

function isSafeTaxonomyDisplayLabel(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 160 &&
    value.normalize('NFC') === value && !/[\u0000-\u001f\u007f-\u009f]/u.test(value) &&
    !value.includes('/') && !value.includes('\\') &&
    !/^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(value);
}

export function isTaxonomyHistoryEntry(value: unknown): value is TaxonomyHistoryEntry {
  if (!hasExactKeys(value, ['version_id', 'generation', 'operation', 'created_at', 'created_by'])) return false;
  return (
    isUUID(value.version_id) &&
    isPositiveSafeInteger(value.generation) &&
    (value.operation === 'seed' || value.operation === 'create' || value.operation === 'rename' || value.operation === 'move' ||
      value.operation === 'deprecate' || value.operation === 'reactivate' || value.operation === 'restore') &&
    isRFC3339Instant(value.created_at) &&
    isSafeActorText(value.created_by)
  );
}

export function isUserTagStatus(value: unknown, expectedAssetID?: string): value is UserTagStatus {
  if (!hasExactKeys(value, ['asset_id', 'revision_id', 'library_id', 'generation', 'taxonomy_generation', 'taxonomy_version_id', 'tags', 'history'], ['replayed'])) return false;
  if (
    !isUUID(value.asset_id) ||
    (expectedAssetID !== undefined && value.asset_id !== expectedAssetID) ||
    !isUUID(value.revision_id) ||
    !isUUID(value.library_id) ||
    !isNonnegativeSafeInteger(value.generation) ||
    !isPositiveSafeInteger(value.taxonomy_generation) ||
    !isUUID(value.taxonomy_version_id) ||
    !Array.isArray(value.tags) || value.tags.length > 64 || !value.tags.every((tag) => isUserTag(tag)) ||
    !unique(value.tags.map((tag) => tag.node_id)) ||
    !Array.isArray(value.history) || value.history.length > 50 || !value.history.every((entry) => isUserTagHistoryEntry(entry)) ||
    (value.replayed !== undefined && typeof value.replayed !== 'boolean')
  ) return false;
  const generation = value.generation;
  return value.history.every((entry) => entry.generation <= generation);
}

export function isUserTag(value: unknown): value is UserTag {
  if (!hasExactKeys(value, ['node_id', 'label', 'slug', 'path', 'ancestors'], ['deprecated'])) return false;
  return (
    isUUID(value.node_id) &&
    isSafeDisplayText(value.label, 1, 160) &&
    isSafeSlug(value.slug) &&
    isSafeDisplayText(value.path, 1, 1_536) &&
    Array.isArray(value.ancestors) && value.ancestors.length <= 32 && value.ancestors.every((ancestor) => isTaxonomyNode(ancestor)) &&
    (value.deprecated === undefined || typeof value.deprecated === 'boolean')
  );
}

export function isUserTagHistoryEntry(value: unknown): value is UserTagHistoryEntry {
  if (!hasExactKeys(value, ['revision_id', 'generation', 'operation', 'node_ids', 'created_at', 'created_by'])) return false;
  return (
    isUUID(value.revision_id) && isPositiveSafeInteger(value.generation) &&
    (value.operation === 'set' || value.operation === 'restore') &&
    Array.isArray(value.node_ids) && value.node_ids.length <= 64 && value.node_ids.every((id) => isUUID(id)) && unique(value.node_ids) &&
    isRFC3339Instant(value.created_at) && isSafeActorText(value.created_by)
  );
}

export function isTaxonomyCommand(value: unknown): value is TaxonomyCommand {
  if (!isRecord(value) || !isPositiveSafeInteger(value.expected_generation) || typeof value.operation !== 'string') return false;
  if (value.operation === 'create') {
    return hasExactKeys(value, ['operation', 'expected_generation', 'parent_node_id', 'label']) &&
      isUUID(value.parent_node_id) && isSafeDisplayText(value.label, 1, 160);
  }
  if (value.operation === 'rename') {
    return hasExactKeys(value, ['operation', 'expected_generation', 'node_id', 'label']) &&
      isUUID(value.node_id) && isSafeDisplayText(value.label, 1, 160);
  }
  if (value.operation === 'move') {
    return hasExactKeys(value, ['operation', 'expected_generation', 'node_id', 'parent_node_id']) &&
      isUUID(value.node_id) && isUUID(value.parent_node_id) && value.node_id !== value.parent_node_id;
  }
  if (value.operation === 'deprecate' || value.operation === 'reactivate') {
    return hasExactKeys(value, ['operation', 'expected_generation', 'node_id']) && isUUID(value.node_id);
  }
  return value.operation === 'restore' && hasExactKeys(value, ['operation', 'expected_generation', 'restore_version_id']) && isUUID(value.restore_version_id);
}

export function isUserTagCommand(value: unknown): value is UserTagCommand {
  if (!isRecord(value) || !isUUID(value.revision_id) || !isNonnegativeSafeInteger(value.expected_generation) || !isPositiveSafeInteger(value.expected_taxonomy_generation) || typeof value.operation !== 'string') return false;
  if (value.operation === 'set') return hasExactKeys(value, ['revision_id', 'expected_generation', 'expected_taxonomy_generation', 'operation', 'node_ids']) && Array.isArray(value.node_ids) && value.node_ids.length <= 64 && value.node_ids.every((id) => isUUID(id)) && unique(value.node_ids);
  return value.operation === 'restore' && hasExactKeys(value, ['revision_id', 'expected_generation', 'expected_taxonomy_generation', 'operation', 'restore_revision_id']) && isUUID(value.restore_revision_id);
}

export async function getTaxonomy(
  libraryID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  timeoutMS = 10_000
): Promise<TaxonomyStatus> {
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(`/api/v1/libraries/${encodeURIComponent(libraryID)}/taxonomy`, {
      headers: { Accept: 'application/json' }, credentials: 'same-origin', cache: 'no-store', signal: controller.signal
    });
    const payload = await readJSON(response);
    if (!response.ok) throw taxonomyTagError(response.status, payload);
    if (!isTaxonomyStatus(payload, libraryID)) throw new TaxonomyTagError(response.status, 'invalid_taxonomy_response');
    return payload;
  } finally { controller.dispose(); }
}

export async function updateTaxonomy(
  libraryID: string,
  command: TaxonomyCommand,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  idempotencyKey = createIdempotencyKey(),
  timeoutMS = 10_000
): Promise<TaxonomyStatus> {
  if (!isTaxonomyCommand(command)) throw new TaxonomyTagError(400, 'invalid_taxonomy_command');
  return sendTaxonomyMutation(`/api/v1/libraries/${encodeURIComponent(libraryID)}/taxonomy/commands`, command, csrfToken, fetcher, signal, idempotencyKey, timeoutMS, (payload) => isTaxonomyStatus(payload, libraryID), 'invalid_taxonomy_response');
}

export async function getUserTags(
  assetID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  timeoutMS = 10_000
): Promise<UserTagStatus> {
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(`/api/v1/gallery/assets/${encodeURIComponent(assetID)}/user-tags`, {
      headers: { Accept: 'application/json' }, credentials: 'same-origin', cache: 'no-store', signal: controller.signal
    });
    const payload = await readJSON(response);
    if (!response.ok) throw taxonomyTagError(response.status, payload);
    if (!isUserTagStatus(payload, assetID)) throw new TaxonomyTagError(response.status, 'invalid_user_tags_response');
    return payload;
  } finally { controller.dispose(); }
}

export async function updateUserTags(
  assetID: string,
  command: UserTagCommand,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal,
  idempotencyKey = createIdempotencyKey(),
  timeoutMS = 10_000
): Promise<UserTagStatus> {
  if (!isUserTagCommand(command)) throw new TaxonomyTagError(400, 'invalid_user_tags_command');
  return sendTaxonomyMutation(`/api/v1/gallery/assets/${encodeURIComponent(assetID)}/user-tags`, command, csrfToken, fetcher, signal, idempotencyKey, timeoutMS, (payload) => isUserTagStatus(payload, assetID), 'invalid_user_tags_response');
}

async function sendTaxonomyMutation<T, R>(path: string, command: T, csrfToken: string, fetcher: Fetcher, signal: AbortSignal | undefined, idempotencyKey: string, timeoutMS: number, isPayload: (payload: unknown) => payload is R, invalidCode: string): Promise<R> {
  if (!isSafeDisplayText(idempotencyKey, 1, 200)) throw new TaxonomyTagError(400, 'invalid_idempotency_key');
  const controller = withTimeout(signal, timeoutMS);
  try {
    const response = await fetcher(path, {
      method: path.endsWith('/commands') ? 'POST' : 'PUT',
      headers: { Accept: 'application/json', 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken, 'Idempotency-Key': idempotencyKey },
      credentials: 'same-origin', cache: 'no-store', body: JSON.stringify(command), signal: controller.signal
    });
    const payload = await readJSON(response);
    if (!response.ok) throw taxonomyTagError(response.status, payload);
    if (!isPayload(payload)) throw new TaxonomyTagError(response.status, invalidCode);
    return payload;
  } finally { controller.dispose(); }
}

export function createIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  throw new Error('Secure idempotency keys are unavailable.');
}

function taxonomyTagError(status: number, payload: unknown): TaxonomyTagError {
  const code = isRecord(payload) && isRecord(payload.error) && typeof payload.error.code === 'string' ? payload.error.code : 'request_failed';
  return new TaxonomyTagError(status, code);
}

function hasExactKeys(value: unknown, required: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const allowed = new Set([...required, ...optional]);
  return required.every((key) => key in value) && Object.keys(value).every((key) => allowed.has(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value);
}

function isPositiveSafeInteger(value: unknown): value is number { return typeof value === 'number' && Number.isSafeInteger(value) && value > 0; }
function isNonnegativeSafeInteger(value: unknown): value is number { return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0; }

export function isSafeDisplayText(value: unknown, min = 1, max = 120): value is string {
  if (typeof value !== 'string' || value.normalize('NFC') !== value || value.trim() !== value) return false;
  const length = [...value].length;
  return length >= min && length <= max && !/[\u0000-\u001f\u007f-\u009f]/u.test(value) && new TextEncoder().encode(value).length <= max * 4;
}

function isSafeActorText(value: unknown): value is string {
  if (typeof value !== 'string' || value.trim() !== value) return false;
  const length = [...value].length;
  return length >= 1 && length <= 200 && new TextEncoder().encode(value).length <= 800;
}

export function isSafeSlug(value: unknown): value is string {
  return typeof value === 'string' && value.length >= 1 && value.length <= 80 && /^[a-z0-9]+(?:-[a-z0-9]+){0,15}$/.test(value);
}

function isRFC3339Instant(value: unknown): value is string {
  return typeof value === 'string' && value.length <= 40 && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value) && !Number.isNaN(Date.parse(value));
}

function unique(values: string[]) { return new Set(values).size === values.length; }

function withTimeout(signal: AbortSignal | undefined, timeoutMS: number) {
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener('abort', abort, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = globalThis.setTimeout(() => controller.abort(), timeoutMS);
  return { signal: controller.signal, dispose: () => { globalThis.clearTimeout(timeout); signal?.removeEventListener('abort', abort); } };
}

async function readJSON(response: Response): Promise<unknown> {
  try { return await response.json(); } catch { return undefined; }
}
