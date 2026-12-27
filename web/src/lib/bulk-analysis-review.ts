import { APIError, type Fetcher } from './auth';
import { getAssetAnalysis, putAssetAnalysisReview, type AssetAnalysisReviewInput } from './asset-analysis';

export const MAX_ANALYSIS_REVIEW_ITEMS = 100;
export type AnalysisReviewTarget = { asset_id: string; revision_id: string; library_id: string; label: string; library_label?: string };
export type BulkAnalysisEdit =
  | { field: 'caption'; value: string | null }
  | { field: 'ocr'; value: string | null }
  | { field: 'landmarks'; value: string[] | null }
  | { field: 'tag'; mode: 'hide' | 'restore'; nodeID: string; libraryID: string };
export type PreparedAnalysisReview = {
  target: AnalysisReviewTarget;
  state: 'ready' | 'unchanged' | 'unavailable' | 'failed' | 'saving' | 'saved' | 'conflict' | 'uncertain' | 'stopped';
  message: string;
  previous?: string;
  input?: AssetAnalysisReviewInput;
};
type Options = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  onprogress?: (items: PreparedAnalysisReview[]) => void;
  shouldStop?: () => boolean;
};
const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
const safeText = (value: string, limit: number) => typeof value === 'string' && !value.includes('\0') && Array.from(value).length <= limit;

function validateEdit(edit: BulkAnalysisEdit) {
  if (edit.field === 'tag') {
    if (!uuid.test(edit.nodeID) || !uuid.test(edit.libraryID) || !['hide', 'restore'].includes(edit.mode)) throw new Error('Choose an authorized tag.');
  } else if (edit.field === 'landmarks') {
    if (edit.value !== null && (!Array.isArray(edit.value) || edit.value.length > 8 || edit.value.some((name) => !safeText(name, 128) || !name.trim()))) throw new Error('Use up to eight landmark names, each up to 128 characters.');
  } else if (edit.value !== null && !safeText(edit.value, edit.field === 'caption' ? 2048 : 8192)) {
    throw new Error(edit.field === 'caption' ? 'Use up to 2,048 characters for the description.' : 'Use up to 8,192 characters for visible text.');
  }
}
function snapshot(input: AssetAnalysisReviewInput): string {
  return JSON.stringify([input.blocked_node_ids, input.blocked_landmark_names, input.caption_override, input.text_override, input.landmark_override]);
}
function copyInput(input: AssetAnalysisReviewInput): AssetAnalysisReviewInput {
  // Svelte state is a readable Proxy, which structuredClone rejects. These
  // bounded JSON DTOs need copies of their arrays, not a framework-specific unwrap.
  return { ...input, blocked_node_ids: [...input.blocked_node_ids],
    blocked_landmark_names: [...input.blocked_landmark_names],
    landmark_override: input.landmark_override === null ? null : [...input.landmark_override] };
}
async function bounded<T>(operation: (signal: AbortSignal) => Promise<T>, signal?: AbortSignal): Promise<T> {
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener('abort', abort, { once: true });
  if (signal?.aborted) controller.abort();
  const timeout = setTimeout(abort, 20_000);
  try { return await operation(controller.signal); }
  finally { clearTimeout(timeout); signal?.removeEventListener('abort', abort); }
}
async function eachBounded(items: PreparedAnalysisReview[], options: Options, operation: (item: PreparedAnalysisReview) => Promise<PreparedAnalysisReview>) {
  let next = 0;
  const publish = () => options.onprogress?.(items.slice());
  await Promise.all([0, 1].map(async () => {
    while (next < items.length) {
      const index = next++;
      if (options.signal?.aborted || options.shouldStop?.()) {
        if (items[index].state === 'ready') items[index] = { ...items[index], state: 'stopped', message: 'Not started.' };
      } else {
        items[index] = await operation(items[index]);
      }
      publish();
    }
  }));
  return items;
}

// Preview captures one complete immutable command per photo. Saving never
// rebases a correction automatically after a concurrent human edit.
export async function prepareAnalysisReviews(targets: AnalysisReviewTarget[], edit: BulkAnalysisEdit, options: Options = {}): Promise<PreparedAnalysisReview[]> {
  validateEdit(edit);
  if (!targets.length || targets.length > MAX_ANALYSIS_REVIEW_ITEMS || new Set(targets.map((target) => target.asset_id)).size !== targets.length || targets.some((target) => !uuid.test(target.asset_id) || !uuid.test(target.revision_id) || !uuid.test(target.library_id))) throw new Error('Choose up to 100 distinct photographs.');
  // Copy caller-owned values before the first await, including nullable arrays.
  const operation: BulkAnalysisEdit = edit.field === 'landmarks'
    ? { ...edit, value: edit.value === null ? null : [...edit.value] } : { ...edit };
  const items: PreparedAnalysisReview[] = targets.map((target) => ({ target: { ...target }, state: 'ready', message: 'Waiting for preview.' }));
  return eachBounded(items, options, async (item) => {
    try {
      const details = await bounded((signal) => getAssetAnalysis(item.target.asset_id, item.target.revision_id, options.fetcher, signal), options.signal);
      if (!details.can_review || details.library_id !== item.target.library_id) return { ...item, state: 'unavailable', message: 'Current access does not allow a correction.' };
      const original = details.review.input;
      const component = operation.field === 'tag' ? undefined : details.components[operation.field];
      const previous = operation.field === 'tag'
        ? details.tags.filter((tag) => tag.source === 'model').map((tag) => tag.label).join(', ')
        : operation.field === 'landmarks'
        ? (Array.isArray(component?.data?.candidates) ? component.data.candidates.map((candidate) => typeof candidate === 'object' && candidate !== null && 'name' in candidate ? String(candidate.name) : '').join(', ') : '')
        : typeof component?.data?.text === 'string' ? component.data.text : '';
      item = { ...item, previous: Array.from(previous).slice(0, 240).join('') || 'No visible value.' };
      const input: AssetAnalysisReviewInput = {
        ...copyInput(original), asset_id: item.target.asset_id, revision_id: item.target.revision_id,
        expected_generation: details.review.generation, request_key: `bulk-review-${crypto.randomUUID()}`
      };
      if (operation.field === 'caption') input.caption_override = operation.value;
      else if (operation.field === 'ocr') input.text_override = operation.value;
      else if (operation.field === 'landmarks') input.landmark_override = operation.value === null ? null : operation.value.map((name) => name.trim().normalize('NFC'));
      else {
        if (details.library_id !== operation.libraryID) return { ...item, state: 'unchanged', message: 'The chosen tag belongs to another library.' };
        const nodeID = operation.nodeID.toLowerCase();
        if (operation.mode === 'hide') {
          if (!details.tags.some((tag) => tag.source === 'model' && (tag.node_id === nodeID || tag.ancestors.includes(nodeID)))) return { ...item, state: 'unchanged', message: 'No matching visible AI tag.' };
          input.blocked_node_ids = [...new Set([...input.blocked_node_ids, nodeID])].sort();
          if (input.blocked_node_ids.length > 64) return { ...item, state: 'failed', message: 'This photo already has the maximum number of hidden tag rules.' };
        } else input.blocked_node_ids = input.blocked_node_ids.filter((id) => id !== nodeID);
      }
      if (snapshot(input) === snapshot(original)) return { ...item, state: 'unchanged', message: 'Already uses this correction rule.' };
      return { ...item, input, state: 'ready', message: 'Will update this field; other corrections are preserved.' };
    } catch (error) {
      return { ...item, state: 'unavailable', message: error instanceof APIError && [401, 403, 404].includes(error.status) ? 'Photo or current access is no longer available.' : 'Preview could not be read. No correction will be sent.' };
    }
  });
}

// Retry uses the exact captured body and key only for unconfirmed requests.
// A conflict requires a new explicit preview; completed items are never resent.
export async function applyAnalysisReviews(prepared: PreparedAnalysisReview[], csrf: string, options: Options = {}): Promise<PreparedAnalysisReview[]> {
  if (!csrf || !prepared.length || prepared.length > MAX_ANALYSIS_REVIEW_ITEMS) throw new Error('Reload the selection before saving.');
  const items = prepared.map((item) => ({ ...item, target: { ...item.target }, input: item.input ? copyInput(item.input) : undefined }));
  return eachBounded(items, options, async (item) => {
    if (!item.input || !['ready', 'uncertain'].includes(item.state)) return item;
    const input = item.input;
    try {
      const result = await bounded((signal) => putAssetAnalysisReview(input, csrf, options.fetcher, signal), options.signal);
      if (result.generation !== input.expected_generation + 1 || snapshot(result.input) !== snapshot(input) || result.input.request_key !== input.request_key) throw new Error('Unconfirmed review response.');
      return { ...item, state: 'saved', message: 'Correction accepted.' };
    } catch (error) {
      if (error instanceof APIError && error.status === 409) return { ...item, state: 'conflict', message: 'Corrections changed since preview. Reload the preview to review the newer values.' };
      if (error instanceof APIError && [401, 403, 404].includes(error.status)) return { ...item, state: 'unavailable', message: 'Photo or current access is no longer available.' };
      if (error instanceof APIError && [400, 422].includes(error.status)) return { ...item, state: 'failed', message: 'The correction was rejected. Reload the preview and check the chosen field.' };
      // An interrupted response can follow a committed write. Confirm its key
      // against the current head before offering the identical request again.
      try {
        const current = await bounded((signal) => getAssetAnalysis(item.target.asset_id, item.target.revision_id, options.fetcher, signal), options.signal);
        if (current.review.input.request_key === input.request_key && snapshot(current.review.input) === snapshot(input)) return { ...item, state: 'saved', message: 'Saved; confirmed after the interrupted response.' };
        if (current.review.generation !== input.expected_generation) return { ...item, state: 'conflict', message: 'A newer correction is active. Reload the preview before applying again.' };
      } catch { /* Keep an uncertain request uncertain when readback fails. */ }
      return { ...item, state: 'uncertain', message: 'Save could not be confirmed. Retry this exact request or reload the preview.' };
    }
  });
}
