import {
  APIError,
  requestJSON,
  type DerivativeOutputFormat,
  type DerivativePolicySelection,
  type Fetcher
} from './auth';

import { summarizeDerivativePolicy } from './onboarding-preview';

export type LibraryDerivativePolicyStatus =
  | { state: 'legacy'; generation: number }
  | {
      state: 'pending_activation' | 'active';
      generation: number;
      selection: DerivativePolicySelection;
      future_automatic_outputs_max: number;
      future_storage_estimate: 'media_required';
      future_duration_estimate: 'measurements_required';
    };

export type LibraryDerivativePolicyActivationInput = {
  expected_generation: number;
  derivative_policy: DerivativePolicySelection;
};

export type LibraryDerivativePolicyRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  idempotencyKey?: string;
};

const outputFormats: DerivativeOutputFormat[] = ['jxl', 'avif', 'jpeg'];

export async function getLibraryDerivativePolicy(
  libraryID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<LibraryDerivativePolicyStatus> {
  if (!isUUID(libraryID) || libraryID !== libraryID.toLowerCase()) {
    throw new APIError('The library identifier is invalid.', 400, 'invalid_library_id');
  }
  const payload = await requestJSON<unknown>(
    fetcher,
    `/api/v1/libraries/${encodeURIComponent(libraryID)}/derivative-policy`,
    { cache: 'no-store', signal }
  );
  if (!isLibraryDerivativePolicyStatus(payload)) {
    throw new APIError('The library image-preparation status is invalid.', 200, 'invalid_derivative_policy_status');
  }
  return payload;
}

export async function activateLibraryDerivativePolicy(
  libraryID: string,
  input: LibraryDerivativePolicyActivationInput,
  csrfToken: string,
  options: LibraryDerivativePolicyRequestOptions = {}
): Promise<LibraryDerivativePolicyStatus> {
  assertLibraryID(libraryID);
  if (!isLibraryDerivativePolicyActivationInput(input)) {
    throw new APIError('The library image-preparation activation is invalid.', 400, 'invalid_derivative_policy_input');
  }
  const idempotencyKey = options.idempotencyKey ?? createDerivativePolicyIdempotencyKey();
  if (!isDerivativePolicyIdempotencyKey(idempotencyKey)) {
    throw new APIError('The activation request key is invalid.', 400, 'invalid_idempotency_key');
  }
  const payload = await requestJSON<unknown>(
    options.fetcher ?? fetch,
    `/api/v1/libraries/${encodeURIComponent(libraryID)}/derivative-policy/activations`,
    {
      method: 'POST',
      cache: 'no-store',
      signal: options.signal,
      headers: {
        'Content-Type': 'application/json',
        'X-CSRF-Token': csrfToken,
        'Idempotency-Key': idempotencyKey
      },
      body: JSON.stringify(input)
    }
  );
  if (!isLibraryDerivativePolicyStatus(payload)) {
    throw new APIError('The library image-preparation status is invalid.', 200, 'invalid_derivative_policy_status');
  }
  return payload;
}

export function isLibraryDerivativePolicyStatus(value: unknown): value is LibraryDerivativePolicyStatus {
  if (!isRecord(value)) return false;
  if (value.state === 'legacy') {
    return hasExactKeys(value, ['state', 'generation']) && isPositiveSafeInteger(value.generation);
  }
  if (value.state !== 'pending_activation' && value.state !== 'active') return false;
  if (!hasExactKeys(value, [
    'state',
    'generation',
    'selection',
    'future_automatic_outputs_max',
    'future_storage_estimate',
    'future_duration_estimate'
  ])) {
    return false;
  }
  return isPositiveSafeInteger(value.generation) &&
    isDerivativePolicySelection(value.selection) &&
    isSafeOutputMaximum(value.future_automatic_outputs_max) &&
    value.future_storage_estimate === 'media_required' &&
    value.future_duration_estimate === 'measurements_required';
}

export function isLibraryDerivativePolicyActivationInput(value: unknown): value is LibraryDerivativePolicyActivationInput {
  return hasExactKeys(value, ['expected_generation', 'derivative_policy']) &&
    isPositiveSafeInteger(value.expected_generation) &&
    isDerivativePolicySelection(value.derivative_policy);
}

export function isDerivativePolicySelection(value: unknown): value is DerivativePolicySelection {
  if (!isRecord(value)) return false;
  if (value.mode === 'recommended') return hasExactKeys(value, ['mode']);
  if (value.mode !== 'advanced' || !hasExactKeys(value, [
    'mode',
    'preferred_format',
    'jpeg_compatibility',
    'fallback_formats',
    'quality'
  ])) {
    return false;
  }
  const policy = value as Record<string, unknown>;
  if (!isOutputFormat(policy.preferred_format) ||
      (policy.jpeg_compatibility !== 'catalogue' && policy.jpeg_compatibility !== 'on_demand') ||
      typeof policy.quality !== 'string' ||
      (policy.quality !== 'balanced' && policy.quality !== 'maximum') ||
      !Array.isArray(policy.fallback_formats) ||
      policy.fallback_formats.length > 2 ||
      !policy.fallback_formats.every(isOutputFormat)) {
    return false;
  }
  const fallbacks = policy.fallback_formats as DerivativeOutputFormat[];
  if (new Set(fallbacks).size !== fallbacks.length) return false;
  if (fallbacks.includes(policy.preferred_format as DerivativeOutputFormat)) return false;
  if (policy.preferred_format !== 'jpeg' && !fallbacks.includes('jpeg')) return false;
  return isCanonicalFallbackOrder(fallbacks);
}

export function summarizeLibraryDerivativePolicy(status: LibraryDerivativePolicyStatus): string {
  if (status.state === 'legacy') return 'Legacy image preparation';
  return summarizeDerivativePolicy(status.selection);
}

export function createDerivativePolicyIdempotencyKey(): string {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  throw new Error('Secure idempotency keys are unavailable.');
}

function isCanonicalFallbackOrder(formats: DerivativeOutputFormat[]): boolean {
  let previous = -1;
  for (const format of formats) {
    const index = outputFormats.indexOf(format);
    if (index <= previous) return false;
    previous = index;
  }
  return true;
}

function isOutputFormat(value: unknown): value is DerivativeOutputFormat {
  return value === 'jxl' || value === 'avif' || value === 'jpeg';
}

function isSafeOutputMaximum(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0 && value <= 8;
}

function isPositiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 1;
}

function isDerivativePolicyIdempotencyKey(value: unknown): value is string {
  return typeof value === 'string' && /^[A-Za-z0-9._~-]{1,512}$/.test(value);
}

function assertLibraryID(value: string): void {
  if (!isUUID(value) || value !== value.toLowerCase()) {
    throw new APIError('The library identifier is invalid.', 400, 'invalid_library_id');
  }
}

function hasExactKeys(value: unknown, keys: string[], optional: string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const actual = Object.keys(value);
  return keys.every((key) => Object.hasOwn(value, key)) &&
    actual.every((key) => keys.includes(key) || optional.includes(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value);
}
