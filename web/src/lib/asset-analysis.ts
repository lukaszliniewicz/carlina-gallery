import { APIError, requestJSON, type Fetcher } from './auth';

export type AssetAnalysisComponent = {
  status: 'ok' | 'failed' | 'not_assessed' | 'suppressed';
  source: 'model' | 'user';
  code?: string;
  data?: Record<string, unknown>;
};
export type AssetAnalysisField = 'tags' | 'caption' | 'ocr' | 'landmarks';
export type AssetAnalysisTag = { node_id: string; label: string; facet: string; ancestors: string[]; source: 'model' | 'user' | 'file'; deprecated: boolean; path?: string[] };
export type AssetAnalysisReviewInput = {
  asset_id: string; revision_id: string; expected_generation: number; request_key: string;
  blocked_node_ids: string[]; blocked_landmark_names: string[];
  caption_override: string | null; text_override: string | null; landmark_override: string[] | null;
};
export type AssetAnalysisReview = { generation: number; input: AssetAnalysisReviewInput };
export type AssetAnalysis = {
  asset_id: string; revision_id: string; library_id: string; generation: number;
  components: Partial<Record<AssetAnalysisField, AssetAnalysisComponent>>;
  provenance: Partial<Record<AssetAnalysisField, { run_id: string; model: string; executor: string; published_at: string; taxonomy_version_id: string; picture: string }>>;
  tags: AssetAnalysisTag[]; blocked_tags: { node_id: string; label: string }[];
  review: AssetAnalysisReview; can_review: boolean;
};

const fields = new Set(['tags', 'caption', 'ocr', 'landmarks']);
const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
const record = (value: unknown): value is Record<string, unknown> => typeof value === 'object' && value !== null && !Array.isArray(value);
const integer = (value: unknown): value is number => Number.isSafeInteger(value) && Number(value) >= 0;
const text = (value: unknown, maximum: number): value is string => typeof value === 'string' && Array.from(value).length <= maximum;
const ids = (value: unknown, maximum = 1024): value is string[] => Array.isArray(value) && value.length <= maximum && value.every((entry) => typeof entry === 'string' && uuid.test(entry)) && new Set(value).size === value.length;
const texts = (value: unknown, maximum: number, length: number): value is string[] => Array.isArray(value) && value.length <= maximum && value.every((entry) => text(entry, length));
function invalid(): never { throw new Error('The photo details response could not be read.'); }
function path(assetID: string): string { if (!uuid.test(assetID)) throw new Error('Choose a valid photo.'); return `/api/v1/gallery/assets/${assetID}`; }
function review(value: unknown, assetID: string, revisionID: string): AssetAnalysisReview {
  if (!record(value) || !integer(value.generation) || !record(value.input)) invalid();
  // Existing review snapshots encode empty masks as null. They mean an empty
  // mask; nullable overrides retain their separate inherit/suppress meaning.
  const input: Record<string, unknown> = { ...value.input,
    blocked_node_ids: value.input.blocked_node_ids === null ? [] : value.input.blocked_node_ids,
    blocked_landmark_names: value.input.blocked_landmark_names === null ? [] : value.input.blocked_landmark_names
  };
  if (input.asset_id !== assetID || input.revision_id !== revisionID || !integer(input.expected_generation) || !text(input.request_key, 100) || !ids(input.blocked_node_ids, 64) || !texts(input.blocked_landmark_names, 64, 128) || (input.caption_override !== null && !text(input.caption_override, 2048)) || (input.text_override !== null && !text(input.text_override, 8192)) || (input.landmark_override !== null && !texts(input.landmark_override, 8, 128))) invalid();
  return { generation: value.generation, input } as unknown as AssetAnalysisReview;
}
function project(value: unknown, assetID: string, revisionID: string): AssetAnalysis {
  if (!record(value) || value.asset_id !== assetID || value.revision_id !== revisionID || typeof value.library_id !== 'string' || !uuid.test(value.library_id) || !integer(value.generation) || !record(value.components) || !record(value.provenance) || typeof value.can_review !== 'boolean') invalid();
  for (const [key, entry] of Object.entries(value.components)) {
    if (!fields.has(key) || !record(entry) || !['ok', 'failed', 'not_assessed', 'suppressed'].includes(String(entry.status)) || !['model', 'user'].includes(String(entry.source)) || (entry.code !== undefined && !text(entry.code, 128)) || (entry.data !== undefined && !record(entry.data))) invalid();
    if (entry.status !== 'ok') continue;
    if (!record(entry.data)) invalid();
    if (key === 'caption' && !text(entry.data.text, 2048)) invalid();
    if (key === 'ocr' && (!text(entry.data.text, 8192) || !text(entry.data.assessment, 32) || !texts(entry.data.languages, 8, 64) || typeof entry.data.truncated !== 'boolean')) invalid();
    if (key === 'tags' && (!Array.isArray(entry.data.assertions) || entry.data.assertions.length > 64 || !entry.data.assertions.every((tag) => record(tag) && typeof tag.node_id === 'string' && uuid.test(tag.node_id)))) invalid();
    if (key === 'landmarks' && (!Array.isArray(entry.data.candidates) || entry.data.candidates.length > 8 || !entry.data.candidates.every((place) => record(place) && text(place.name, 128) && ['direct', 'depiction', 'uncertain'].includes(String(place.context))))) invalid();
  }
  for (const [key, entry] of Object.entries(value.provenance)) {
    if (!fields.has(key) || !record(entry) || typeof entry.run_id !== 'string' || !uuid.test(entry.run_id) || !text(entry.model, 128) || !text(entry.executor, 64) || typeof entry.published_at !== 'string' || !Number.isFinite(Date.parse(entry.published_at)) || typeof entry.taxonomy_version_id !== 'string' || !uuid.test(entry.taxonomy_version_id) || !text(entry.picture, 64)) invalid();
  }
  if (!Array.isArray(value.tags) || value.tags.length > 1024 || !value.tags.every((tag) => record(tag) && typeof tag.node_id === 'string' && uuid.test(tag.node_id) && text(tag.label, 200) && text(tag.facet, 128) && ids(tag.ancestors, 128) && ['model', 'user', 'file'].includes(String(tag.source)) && typeof tag.deprecated === 'boolean') || !Array.isArray(value.blocked_tags) || value.blocked_tags.length > 64 || !value.blocked_tags.every((tag) => record(tag) && typeof tag.node_id === 'string' && uuid.test(tag.node_id) && text(tag.label, 200))) invalid();
  const normalizedReview = review(value.review, assetID, revisionID);
  return { ...value, review: normalizedReview } as unknown as AssetAnalysis;
}

export async function getAssetAnalysis(assetID: string, revisionID: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<AssetAnalysis> {
  if (!uuid.test(revisionID)) throw new Error('Choose a valid photo revision.');
  return project(await requestJSON<unknown>(fetcher, `${path(assetID)}/analysis?revision_id=${revisionID}`, { signal, cache: 'no-store' }), assetID, revisionID);
}
export async function putAssetAnalysisReview(input: AssetAnalysisReviewInput, csrf: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<AssetAnalysisReview> {
  review({ generation: input.expected_generation, input }, input.asset_id, input.revision_id);
  if (!uuid.test(input.revision_id) || !input.request_key || !csrf) throw new Error('Refresh the photo details before saving a correction.');
  return review(await requestJSON<unknown>(fetcher, `${path(input.asset_id)}/analysis-review`, { method: 'PUT', headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf }, body: JSON.stringify(input), signal }), input.asset_id, input.revision_id);
}
export function assetAnalysisError(error: unknown, action: 'refresh' | 'save' = 'refresh'): string {
  if (error instanceof APIError) {
    if ([401, 403, 404].includes(error.status)) return 'These photo details are no longer available with your current access.';
    if (error.status === 409) return 'The photo or its corrections changed. Reload the details before saving again.';
  }
  return action === 'save' ? 'The correction could not be saved. Try again.' : 'Photo details could not be refreshed. Try again.';
}
