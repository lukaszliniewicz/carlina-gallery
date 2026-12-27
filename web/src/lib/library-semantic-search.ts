import { APIError, requestJSON, type Fetcher } from './auth';

export type SearchSpace = {
  id: string;
  provider_id: string;
  provider_key: string;
  provider_kind: 'openclip' | 'vertex' | 'llama_cpp' | 'openai_multimodal';
  key: string;
  version: number;
  display_name: string;
  model_id: string;
  model_revision: string;
  dimension: number;
  adapter_contract: string;
  input_recipe_key: string;
  input_format_key: string;
  state: string;
};

export type SearchProvider = { id: string; state: string; requires_disclosure: boolean };
export type CPUMaintenanceState = 'off' | 'paused' | 'watching' | 'batching' | 'building' | 'waiting';
export type CPUMaintenanceReason = 'provider_unavailable' | 'source_changed' | 'authorization_lost' | 'index_changed' | 'build_failed' | 'build_cancelled' | 'manual_control' | 'user_paused';
export type CPUMaintenance = {
  library_id: string;
  generation: number;
  enabled: boolean;
  state: CPUMaintenanceState;
  reason?: CPUMaintenanceReason;
  space_id?: string;
  current_run_id?: string;
  next_update_at?: string;
};
export type EmbeddingProcessingChoice = { allowManaged: boolean; sourceBindingIDs?: string[]; approveExternalProcessing: boolean };
export type EmbeddingProcessingSource = { id: string; kind: 'local_readonly' | 'nextcloud_dav'; name: string };
export type SearchIndexState = 'building' | 'ready' | 'ready_partial' | 'failed' | 'cancelled' | 'purging' | 'purged';
export type SearchIndexRun = {
  id: string;
  library_id: string;
  space: SearchSpace;
  generation: number;
  state: SearchIndexState;
  activate_when_ready: boolean;
  enumeration_complete: boolean;
  total_items: number;
  succeeded_items: number;
  reused_items: number;
  failed_items: number;
  skipped_items: number;
  active: boolean;
};

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const runStates = new Set<SearchIndexState>(['building', 'ready', 'ready_partial', 'failed', 'cancelled', 'purging', 'purged']);
const maintenanceStates = new Set<CPUMaintenanceState>(['off', 'paused', 'watching', 'batching', 'building', 'waiting']);
const maintenanceReasons = new Set<CPUMaintenanceReason>(['provider_unavailable', 'source_changed', 'authorization_lost', 'index_changed', 'build_failed', 'build_cancelled', 'manual_control', 'user_paused']);

export function isRecommendedCPUSpace(space: SearchSpace): boolean {
  return space.provider_kind === 'openclip' && space.provider_key === 'openclip-siglip2-local' &&
    space.key === 'siglip2-b-webli' && space.version === 1 &&
    space.model_id === 'timm/ViT-B-16-SigLIP2' &&
    space.model_revision === 'sha256:3e9eb87df51fda673f6c59a3f9df4283dc208aba10eb0de1c05168eaeb9c7ba6' &&
    space.dimension === 768 && space.adapter_contract === 'carlina-openclip-v1' &&
    space.input_recipe_key === 'catalogue' && space.input_format_key === 'jpeg';
}

export function isVertexEmbeddingSpace(space: SearchSpace): boolean {
  return space.provider_kind === 'vertex' && space.provider_key === 'vertex-gemini-embedding-2-global' &&
    space.key === 'gemini-embedding-2-global-768-raw' && space.version === 1 &&
    space.model_id === 'gemini-embedding-2' &&
    space.model_revision === 'sha256:a9a344f657797f237751b317b5a913b00791ef56ad23aa86052b4add11430025' &&
    space.dimension === 768 && space.adapter_contract === 'vertex-gemini-embedding-2-v1' &&
    space.input_recipe_key === 'catalogue' && space.input_format_key === 'jpeg';
}

export function isBrowserSearchSpace(space: SearchSpace): boolean {
  return isRecommendedCPUSpace(space) || isVertexEmbeddingSpace(space) ||
    (space.input_recipe_key === 'catalogue' && space.input_format_key === 'jpeg' &&
      ((space.provider_kind === 'llama_cpp' && space.adapter_contract === 'carlina-llamacpp-v1') ||
       (space.provider_kind === 'openai_multimodal' && space.adapter_contract === 'carlina-openai-multimodal-v1')));
}

export function preferredBrowserSearchSpace(spaces: SearchSpace[]): SearchSpace | undefined {
  // Availability must never silently change the user's processing destination.
  return spaces.find(isRecommendedCPUSpace) ?? spaces.find(isVertexEmbeddingSpace) ?? spaces.find(isBrowserSearchSpace);
}

export function searchSpaceLabel(space: SearchSpace): string {
  if (isRecommendedCPUSpace(space)) return 'Local CPU · recommended';
  if (isVertexEmbeddingSpace(space)) return 'Google Cloud · Gemini Embedding 2';
  return `${space.display_name} · ${space.dimension.toLocaleString()} dimensions`;
}

// Vector payload only: table rows, metadata and database index overhead are
// deliberately excluded. This is an estimate, never a storage reservation.
export function vectorPayloadEstimate(count: number, dimension: number): string {
  const bytes = count * dimension * 4;
  return bytes < 1_000_000_000 ? `${(bytes / 1_000_000).toFixed(1)} MB` : `${(bytes / 1_000_000_000).toFixed(2)} GB`;
}

export async function loadLibrarySearch(
  libraryID: string,
  signal: AbortSignal,
  fetcher: Fetcher = fetch
): Promise<{ providers: SearchProvider[]; spaces: SearchSpace[]; runs: SearchIndexRun[] }> {
  requireUUID(libraryID);
  const [providerPayload, spacePayload, runPayload] = await Promise.all([
    requestJSON<unknown>(fetcher, '/api/v1/embeddings/providers', readOptions(signal)),
    requestJSON<unknown>(fetcher, '/api/v1/embeddings/spaces', readOptions(signal)),
    requestJSON<unknown>(fetcher, `/api/v1/libraries/${libraryID}/embedding-runs`, readOptions(signal))
  ]);
  const providers = arrayPayload(providerPayload, 'providers', 32).map((value) => {
    if (!record(value) || !isUUID(value.id) || !shortText(value.state, 32)) throw invalidResponse();
    return { id: value.id, state: value.state, requires_disclosure: value.requires_disclosure !== false };
  });
  const spaces = arrayPayload(spacePayload, 'spaces', 1024).map(projectSpace);
  const runs = arrayPayload(runPayload, 'runs', 100).map((value) => projectRun(value, libraryID));
  if (new Set(runs.map((run) => run.id)).size !== runs.length || runs.filter((run) => run.active).length > 1) throw invalidResponse();
  return { providers, spaces, runs: runs.sort((a, b) => b.generation - a.generation || a.id.localeCompare(b.id)) };
}

export async function loadEmbeddingProcessingSources(libraryID: string, signal: AbortSignal, fetcher: Fetcher = fetch): Promise<EmbeddingProcessingSource[]> {
  requireUUID(libraryID);
  const value = await requestJSON<unknown>(fetcher, '/api/v1/sources', readOptions(signal));
  return arrayPayload(value, 'sources', 4096).filter((value) => record(value) && value.library_id === libraryID && value.state === 'active' && (value.kind !== 'local_readonly' || value.runtime_available === true)).map((value) => {
    if (!record(value) || !isUUID(value.source_binding_id) || !['local_readonly', 'nextcloud_dav'].includes(String(value.kind))) throw invalidResponse();
    if (value.kind === 'local_readonly') return { id: value.source_binding_id, kind: 'local_readonly' as const, name: shortText(value.root_label, 200) ? value.root_label : 'Local source folders' };
    const connector = shortText(value.connector_display_name, 200) ? value.connector_display_name : 'Nextcloud';
    const root = typeof value.root_path === 'string' ? value.root_path.split('/').filter(Boolean).at(-1) : undefined;
    return { id: value.source_binding_id, kind: 'nextcloud_dav' as const, name: `${connector} · ${root || 'All files'}` };
  }).filter((value, index, all) => all.findIndex((other) => other.id === value.id) === index);
}

export async function loadCPUMaintenance(libraryID: string, signal: AbortSignal, fetcher: Fetcher = fetch): Promise<CPUMaintenance> {
  requireUUID(libraryID);
  return projectCPUMaintenance(await requestJSON<unknown>(fetcher,
    `/api/v1/libraries/${libraryID}/embedding-maintenance`, readOptions(signal)), libraryID);
}

export async function setCPUMaintenance(
  libraryID: string, expectedGeneration: number, enabled: boolean, fromRunID: string | undefined,
  csrfToken: string, signal: AbortSignal, fetcher: Fetcher = fetch
): Promise<CPUMaintenance> {
  requireUUID(libraryID);
  if (!count(expectedGeneration) || typeof enabled !== 'boolean') throw new Error('Refresh automatic search status before changing it.');
  if (enabled) requireUUID(fromRunID ?? '');
  const status = projectCPUMaintenance(await requestJSON<unknown>(fetcher,
    `/api/v1/libraries/${libraryID}/embedding-maintenance`, {
      ...writeOptions(csrfToken, signal),
      body: JSON.stringify({ expected_generation: expectedGeneration, enabled, ...(enabled ? { from_run_id: fromRunID } : {}) })
    }), libraryID);
  if (status.generation <= expectedGeneration || status.enabled !== enabled) throw invalidResponse();
  return status;
}

export function cpuMaintenanceStatus(status: CPUMaintenance): string {
  if (status.reason === 'source_changed') return 'Paused · source access or folder choices changed. Update the CPU index, then enable automatic updates again.';
  if (status.reason === 'authorization_lost') return 'Paused · the manager who enabled updates no longer has access. A current manager can enable them again.';
  if (status.reason === 'index_changed' || status.reason === 'manual_control') return 'Paused · a manual index action took control.';
  if (status.reason === 'build_failed') return 'Paused · the last automatic build failed. Check recent builds before enabling updates again.';
  if (status.reason === 'build_cancelled') return 'Paused · the automatic build was cancelled.';
  if (status.reason === 'provider_unavailable') return 'Waiting for the local CPU service. Updates will resume when it is available.';
  return ({ off: 'Off · updates are started manually', paused: 'Paused', watching: 'On · watching for photo changes', batching: 'On · batching photo changes', building: 'On · updating the CPU index', waiting: 'On · waiting to update' })[status.state];
}

export async function startLibrarySearch(
  libraryID: string,
  spaceID: string,
  activateWhenReady: boolean,
  csrfToken: string,
  signal: AbortSignal,
  fetcher: Fetcher = fetch,
  processing: EmbeddingProcessingChoice = { allowManaged: false, approveExternalProcessing: false }
): Promise<SearchIndexRun> {
  requireUUID(libraryID);
  requireUUID(spaceID);
  if (typeof activateWhenReady !== 'boolean') throw new Error('Choose when to use the new index.');
  if (typeof processing.allowManaged !== 'boolean' || typeof processing.approveExternalProcessing !== 'boolean') throw new Error('Choose the photos and processing destination.');
  if (processing.sourceBindingIDs !== undefined) {
    if (!Array.isArray(processing.sourceBindingIDs) || processing.sourceBindingIDs.length > 256 || new Set(processing.sourceBindingIDs).size !== processing.sourceBindingIDs.length) throw new Error('Choose up to 256 distinct source folders.');
    processing.sourceBindingIDs.forEach(requireUUID);
  }
  const run = projectRun(await requestJSON<unknown>(fetcher, `/api/v1/libraries/${libraryID}/embedding-runs`, {
    ...writeOptions(csrfToken, signal),
    body: JSON.stringify({ space_id: spaceID, activate_when_ready: activateWhenReady, allow_managed: processing.allowManaged,
      ...(processing.sourceBindingIDs !== undefined ? { source_binding_ids: processing.sourceBindingIDs } : {}),
      approve_external_processing: processing.approveExternalProcessing })
  }), libraryID);
  if (run.space.id !== spaceID) throw invalidResponse();
  return run;
}

export async function controlLibrarySearch(
  libraryID: string,
  runID: string,
  action: 'cancel' | 'activate' | 'purge',
  csrfToken: string,
  signal: AbortSignal,
  fetcher: Fetcher = fetch
): Promise<SearchIndexRun> {
  requireUUID(libraryID);
  requireUUID(runID);
  if (action !== 'cancel' && action !== 'activate' && action !== 'purge') throw new Error('Choose a supported index action.');
  const run = projectRun(await requestJSON<unknown>(fetcher, `/api/v1/embedding-runs/${runID}${action === 'purge' ? '' : `/${action}`}`, {
    ...writeOptions(csrfToken, signal), method: action === 'purge' ? 'DELETE' : 'POST', body: action === 'purge' ? '{"inactive_only":true}' : '{}'
  }), libraryID);
  if (run.id !== runID) throw invalidResponse();
  return run;
}

export function searchIndexProgress(run: SearchIndexRun): string {
  const reuse = run.reused_items > 0 ? ` · ${run.reused_items} reused` : '';
  if (!run.enumeration_complete && run.state === 'building') return `Finding photos · ${run.succeeded_items} indexed so far${reuse}`;
  return `${run.succeeded_items} of ${run.total_items} indexed${reuse} · ${run.failed_items} failed · ${run.skipped_items} skipped`;
}

export function librarySearchError(error: unknown): string {
  if (error instanceof APIError) {
    if (error.status === 401) return 'Sign in again to manage photo search.';
    if (error.status === 403 || error.status === 404) return 'Your access to this library has changed. Reload your account before continuing.';
    if (error.status === 409) return 'The index or image policy has changed. Refresh the library settings before trying again.';
    if (error.status === 503) return 'The search service is unavailable. Check the provider and refresh; ordinary browsing remains available.';
  }
  return 'Photo search could not be updated. Refresh its status before trying again.';
}

function projectCPUMaintenance(value: unknown, libraryID: string): CPUMaintenance {
  if (!record(value) || value.library_id !== libraryID || !count(value.generation) ||
    typeof value.enabled !== 'boolean' || !maintenanceStates.has(value.state as CPUMaintenanceState) ||
    value.enabled === ['off', 'paused'].includes(String(value.state)) ||
    (value.generation === 0 && value.state !== 'off') || (value.generation > 0 && value.state === 'off') ||
    (value.enabled && !isUUID(value.space_id)) || (value.state === 'building' && !isUUID(value.current_run_id)) ||
    (value.reason !== undefined && !maintenanceReasons.has(value.reason as CPUMaintenanceReason)) ||
    (value.space_id !== undefined && !isUUID(value.space_id)) ||
    (value.current_run_id !== undefined && !isUUID(value.current_run_id)) ||
    (value.next_update_at !== undefined && (typeof value.next_update_at !== 'string' ||
      !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value.next_update_at) ||
      value.next_update_at.length > 64 || !Number.isFinite(Date.parse(value.next_update_at))))) throw invalidResponse();
  return {
    library_id: libraryID, generation: value.generation, enabled: value.enabled,
    state: value.state as CPUMaintenanceState,
    ...(value.reason !== undefined ? { reason: value.reason as CPUMaintenanceReason } : {}),
    ...(value.space_id !== undefined ? { space_id: value.space_id as string } : {}),
    ...(value.current_run_id !== undefined ? { current_run_id: value.current_run_id as string } : {}),
    ...(value.next_update_at !== undefined ? { next_update_at: value.next_update_at as string } : {})
  };
}

function projectSpace(value: unknown): SearchSpace {
  if (!record(value) || !isUUID(value.id) || !isUUID(value.provider_id) ||
    !['openclip', 'vertex', 'llama_cpp', 'openai_multimodal'].includes(String(value.provider_kind)) ||
    !shortText(value.provider_key, 200) || !shortText(value.key, 200) || !positive(value.version) ||
    !shortText(value.display_name, 200) || !shortText(value.model_id, 300) || !shortText(value.model_revision, 300) ||
    !positive(value.dimension) || value.dimension > 65536 || !shortText(value.adapter_contract, 200) ||
    !shortText(value.input_recipe_key, 100) || !shortText(value.input_format_key, 100) || !shortText(value.state, 32)) throw invalidResponse();
  return {
    id: value.id, provider_id: value.provider_id, provider_key: value.provider_key,
    provider_kind: value.provider_kind as SearchSpace['provider_kind'], key: value.key, version: value.version,
    display_name: value.display_name, model_id: value.model_id, model_revision: value.model_revision,
    dimension: value.dimension, adapter_contract: value.adapter_contract,
    input_recipe_key: value.input_recipe_key, input_format_key: value.input_format_key, state: value.state
  };
}

function projectRun(value: unknown, libraryID: string): SearchIndexRun {
  if (!record(value) || !isUUID(value.id) || value.library_id !== libraryID || !positive(value.generation) ||
    !runStates.has(value.state as SearchIndexState) || typeof value.active !== 'boolean' ||
    typeof value.activate_when_ready !== 'boolean' || typeof value.enumeration_complete !== 'boolean' ||
    !count(value.total_items) || !count(value.succeeded_items) || !count(value.reused_items) || value.reused_items > value.succeeded_items || !count(value.failed_items) || !count(value.skipped_items) ||
    value.succeeded_items + value.failed_items + value.skipped_items > value.total_items) throw invalidResponse();
  return {
    id: value.id, library_id: libraryID, space: projectSpace(value.space), generation: value.generation,
    state: value.state as SearchIndexState, activate_when_ready: value.activate_when_ready,
    enumeration_complete: value.enumeration_complete, total_items: value.total_items,
    succeeded_items: value.succeeded_items, reused_items: value.reused_items, failed_items: value.failed_items, skipped_items: value.skipped_items,
    active: value.active
  };
}

function arrayPayload(value: unknown, key: string, maximum: number): unknown[] {
  if (!record(value) || !Array.isArray(value[key]) || value[key].length > maximum) throw invalidResponse();
  return value[key];
}

function readOptions(signal: AbortSignal): RequestInit { return { cache: 'no-store', signal }; }
function writeOptions(csrfToken: string, signal: AbortSignal): RequestInit {
  return { method: 'POST', cache: 'no-store', signal, headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken } };
}
function invalidResponse(): APIError { return new APIError('The search status is invalid.', 200, 'invalid_search_status'); }
function record(value: unknown): value is Record<string, unknown> { return typeof value === 'object' && value !== null && !Array.isArray(value); }
function count(value: unknown): value is number { return Number.isSafeInteger(value) && Number(value) >= 0; }
function positive(value: unknown): value is number { return count(value) && value > 0; }
function shortText(value: unknown, limit: number): value is string { return typeof value === 'string' && value.length > 0 && value.length <= limit; }
function isUUID(value: unknown): value is string { return typeof value === 'string' && uuid.test(value); }
function requireUUID(value: string) { if (!isUUID(value)) throw new Error('Reload the library settings before continuing.'); }
