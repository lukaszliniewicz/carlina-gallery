import { requestJSON, type Fetcher } from './auth';

export type AnalysisRecipe = 'catalogue' | 'screen';
export type MediaResolution = 'low' | 'medium' | 'high';
export type AnalysisOptions = {
  library_id: string;
  providers: { provider_key: string; display_name: string }[];
  sources: { source_binding_id: string; kind: string; display_name: string }[];
  default_model: string;
  max_run_items: number;
};
export type AnalysisRun = {
  run: {
    run_id: string; library_id: string; state: string; recipe: AnalysisRecipe;
    created_at: string; components: string[];
    counts: { total: number; queued: number; running: number; succeeded: number; failed: number; cancelled: number; partial: number };
  };
  provider_key: string; model_id: string; media_resolution: MediaResolution;
  max_output_tokens: number; last_error_code?: string;
  usage: { observed_calls: number; known_responses: number; prompt_tokens: number; output_tokens: number; total_tokens: number; elapsed_ms: number; model_versions: string[] };
};
export type AnalysisResult = {
  item_id: string; asset_id: string; revision_id: string;
  components: Record<string, { status: string; source: string; code?: string; data?: Record<string, unknown> }>;
};
export type AnalysisResults = { items: AnalysisResult[]; next_cursor?: string };
export type AnalysisSearch = { hits: { item_id: string; asset_id: string; revision_id: string; snippet: string }[]; next_cursor?: string };
export type AnalysisManifest = { hash: string; allowed_nodes: { node_id: string; label: string; key: string }[] };
export type AnalysisCreate = {
  request_key: string; asset_ids: string[]; provider_key: string; model_id: string;
  recipe: AnalysisRecipe; media_resolution: MediaResolution; max_output_tokens: number;
  components: string[]; approve_external_processing: boolean; allow_managed: boolean;
  source_binding_ids: string[]; instructions?: string;
};

export async function getAnalysisEligibility(libraryID: string, input: { asset_ids: string[]; source_binding_ids: string[]; allow_managed: boolean }, csrfToken: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<string[]> {
  if (!uuid.test(libraryID) || input.asset_ids.length > 100 || new Set(input.asset_ids).size !== input.asset_ids.length || !input.asset_ids.every((id) => uuid.test(id)) || input.source_binding_ids.length > 64 || new Set(input.source_binding_ids).size !== input.source_binding_ids.length || !input.source_binding_ids.every((id) => uuid.test(id)) || typeof input.allow_managed !== 'boolean') throw new Error('Choose valid photos and source folders.');
  const value = await requestJSON<unknown>(fetcher, `${base(libraryID)}/eligible-assets`, {
    ...mutation(csrfToken, input), signal
  });
  if (!record(value) || !Array.isArray(value.eligible_asset_ids) || value.eligible_asset_ids.length > input.asset_ids.length || !value.eligible_asset_ids.every((id) => typeof id === 'string' && input.asset_ids.includes(id)) || new Set(value.eligible_asset_ids).size !== value.eligible_asset_ids.length) invalid();
  return value.eligible_asset_ids as string[];
}

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
function record(value: unknown): value is Record<string, unknown> { return typeof value === 'object' && value !== null && !Array.isArray(value); }
function integer(value: unknown): value is number { return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0; }
function base(libraryID: string): string { if (!uuid.test(libraryID)) throw new Error('Choose a library.'); return `/api/v1/libraries/${libraryID}/analysis`; }
function runPath(libraryID: string, runID: string): string { if (!uuid.test(runID)) throw new Error('Choose an analysis run.'); return `${base(libraryID)}/runs/${runID}`; }
function mutation(csrf: string, body: unknown): RequestInit {
  if (!csrf) throw new Error('Refresh your session before making changes.');
  return { method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf }, body: JSON.stringify(body) };
}
function invalid(): never { throw new Error('The analysis response could not be read.'); }
function projectRun(value: unknown): AnalysisRun {
  if (!record(value) || !record(value.run) || !record(value.run.counts) || !record(value.usage)) invalid();
  const run = value.run;
  if (typeof run.run_id !== 'string' || !uuid.test(run.run_id) || typeof run.library_id !== 'string' || !uuid.test(run.library_id) || typeof run.state !== 'string' || !['catalogue', 'screen'].includes(String(run.recipe)) || typeof run.created_at !== 'string' || !Array.isArray(run.components)) invalid();
  const counts = run.counts as Record<string, unknown>;
  if (!['total', 'queued', 'running', 'succeeded', 'failed', 'cancelled', 'partial'].every((key) => integer(counts[key]))) invalid();
  if (!['provider_key', 'model_id', 'media_resolution'].every((key) => typeof value[key] === 'string') || !integer(value.max_output_tokens)) invalid();
  if (!['observed_calls', 'known_responses', 'prompt_tokens', 'output_tokens', 'total_tokens', 'elapsed_ms'].every((key) => integer((value.usage as Record<string, unknown>)[key]))) invalid();
  if (!Array.isArray(value.usage.model_versions) || !value.usage.model_versions.every((v) => typeof v === 'string')) invalid();
  return value as unknown as AnalysisRun;
}
export async function getAnalysisOptions(libraryID: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<AnalysisOptions> {
  const value = await requestJSON<unknown>(fetcher, `${base(libraryID)}/options`, { signal });
  if (!record(value) || value.library_id !== libraryID || !Array.isArray(value.providers) || !Array.isArray(value.sources) || typeof value.default_model !== 'string' || !integer(value.max_run_items) || value.max_run_items > 1000) invalid();
  if (!value.providers.every((v) => record(v) && typeof v.provider_key === 'string' && typeof v.display_name === 'string') || !value.sources.every((v) => record(v) && typeof v.source_binding_id === 'string' && uuid.test(v.source_binding_id) && typeof v.kind === 'string' && typeof v.display_name === 'string')) invalid();
  return value as unknown as AnalysisOptions;
}
export async function listAnalysisRuns(libraryID: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<AnalysisRun[]> {
  const value = await requestJSON<unknown>(fetcher, `${base(libraryID)}/runs?limit=20`, { signal });
  if (!record(value) || !Array.isArray(value.items) || value.items.length > 20) invalid();
  return value.items.map(projectRun);
}
export async function getAnalysisRun(libraryID: string, runID: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<AnalysisRun> {
  return projectRun(await requestJSON<unknown>(fetcher, runPath(libraryID, runID), { signal }));
}
export async function createAnalysisRun(libraryID: string, input: AnalysisCreate, csrf: string, fetcher: Fetcher = fetch): Promise<AnalysisRun> {
  if (!input.approve_external_processing) throw new Error('Approve Google Cloud processing for the selected previews.');
  if (input.asset_ids.length < 1 || input.asset_ids.length > 1000 || input.asset_ids.some((v) => !uuid.test(v)) || new Set(input.asset_ids).size !== input.asset_ids.length) throw new Error('Select between one and 1,000 distinct photos.');
  if (!input.allow_managed && input.source_binding_ids.length === 0) throw new Error('Choose the permitted photo sources.');
  return projectRun(await requestJSON<unknown>(fetcher, `${base(libraryID)}/runs`, mutation(csrf, input)));
}
export async function cancelAnalysisRun(libraryID: string, runID: string, csrf: string, fetcher: Fetcher = fetch): Promise<AnalysisRun> {
  return projectRun(await requestJSON<unknown>(fetcher, `${runPath(libraryID, runID)}/cancel`, mutation(csrf, {})));
}
export async function getAnalysisResults(libraryID: string, runID: string, cursor = '', fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<AnalysisResults> {
  const query = new URLSearchParams({ limit: '20' }); if (cursor) query.set('cursor', cursor);
  const value = await requestJSON<unknown>(fetcher, `${runPath(libraryID, runID)}/results?${query}`, { signal });
  if (!record(value) || !Array.isArray(value.items) || value.items.length > 20 || (value.next_cursor !== undefined && typeof value.next_cursor !== 'string')) invalid();
  if (!value.items.every((v) => record(v) && typeof v.item_id === 'string' && uuid.test(v.item_id) && typeof v.asset_id === 'string' && uuid.test(v.asset_id) && typeof v.revision_id === 'string' && uuid.test(v.revision_id) && record(v.components) && Object.values(v.components).every((c) => record(c) && typeof c.status === 'string' && typeof c.source === 'string' && (c.data === undefined || record(c.data))))) invalid();
  return value as unknown as AnalysisResults;
}
export async function getAnalysisManifest(libraryID: string, runID: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<AnalysisManifest> {
  const value = await requestJSON<unknown>(fetcher, `${runPath(libraryID, runID)}/manifest`, { signal });
  if (!record(value) || typeof value.hash !== 'string' || !Array.isArray(value.allowed_nodes) || value.allowed_nodes.length > 64 || !value.allowed_nodes.every((v) => record(v) && typeof v.node_id === 'string' && uuid.test(v.node_id) && typeof v.label === 'string' && typeof v.key === 'string')) invalid();
  return value as unknown as AnalysisManifest;
}
export async function searchAnalysisRun(libraryID: string, runID: string, query: string, cursor = '', fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<AnalysisSearch> {
  if (!query.trim() || Array.from(query).length > 256) throw new Error('Enter up to 256 characters to search this run.');
  const params = new URLSearchParams({ query, limit: '20' }); if (cursor) params.set('cursor', cursor);
  const value = await requestJSON<unknown>(fetcher, `${runPath(libraryID, runID)}/search?${params}`, { signal });
  if (!record(value) || !Array.isArray(value.hits) || value.hits.length > 20 || (value.next_cursor !== undefined && typeof value.next_cursor !== 'string')) invalid();
  if (!value.hits.every((v) => record(v) && typeof v.item_id === 'string' && uuid.test(v.item_id) && typeof v.asset_id === 'string' && uuid.test(v.asset_id) && typeof v.revision_id === 'string' && uuid.test(v.revision_id) && typeof v.snippet === 'string')) invalid();
  return value as unknown as AnalysisSearch;
}
export function analysisText(result: AnalysisResult, component: 'caption' | 'ocr'): string {
  const entry = result.components[component]; return entry?.status === 'ok' && typeof entry.data?.text === 'string' ? entry.data.text : '';
}
export function analysisOCRStatus(result: AnalysisResult): string {
  const entry = result.components.ocr;
  if (!entry) return '';
  if (entry.status === 'suppressed') return 'Hidden by review';
  if (entry.status !== 'ok') return entry.status === 'failed' ? 'Unavailable' : 'Not assessed';
  if (entry.data?.truncated === true) return 'Truncated transcription';
  switch (entry.data?.assessment) {
    case 'none_detected': return 'No text detected';
    case 'unreadable': return 'Text was unreadable';
    case 'partially_readable': return 'Partially readable';
    default: return 'Transcription';
  }
}
export function analysisTags(result: AnalysisResult, manifest: AnalysisManifest | null): string[] {
  const entry = result.components.tags; if (entry?.status !== 'ok' || !Array.isArray(entry.data?.assertions)) return [];
  const labels = new Map(manifest?.allowed_nodes.map((n) => [n.node_id, n.label]) ?? []);
  return entry.data.assertions.flatMap((v) => {
    const label = record(v) && typeof v.node_id === 'string' ? labels.get(v.node_id) : undefined;
    return label ? [label] : [];
  });
}
export function analysisLandmarks(result: AnalysisResult): string[] {
  const entry = result.components.landmarks; if (entry?.status !== 'ok' || !Array.isArray(entry.data?.candidates)) return [];
  return entry.data.candidates.flatMap((v) => record(v) && typeof v.name === 'string' ? [v.name + (v.context === 'depiction' ? ' (depicted)' : v.context === 'uncertain' ? ' (uncertain)' : '')] : []);
}
