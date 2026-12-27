import { APIError, requestJSON, type Fetcher, type SystemRole } from './auth';

export type MapProfileName = 'disabled' | 'open-vector';
export type MapProfileCandidateValidationState = '' | 'succeeded' | 'failed';
export type MapProfileActiveValidationState = 'genesis' | 'succeeded';

export type MapProfileOpenVector = {
  style_path: string;
  attribution: string;
  attribution_url?: string;
  center: [number, number];
  initial_zoom: number;
  bounds?: [number, number, number, number];
  min_zoom?: number;
  max_zoom?: number;
};

export type MapProfileStatus =
  | {
      state: 'inactive';
      activation_generation: 0;
      can_activate: boolean;
    }
  | {
      state: 'active';
      activation_generation: number;
      document_id: string;
      profile: MapProfileName;
      validation_state: MapProfileActiveValidationState;
      validation_id?: number;
      can_activate: boolean;
    };

export type MapProfileCandidate = {
  document_id: string;
  profile: MapProfileName;
  open_vector?: MapProfileOpenVector;
  validation_id: number;
  validation_state: MapProfileCandidateValidationState;
  activation_allowed: boolean;
};

export type MapProfileSettings = {
  status: MapProfileStatus;
  candidates: MapProfileCandidate[];
};

export type MapProfileDocument = {
  document_id: string;
  profile: MapProfileName;
  open_vector?: MapProfileOpenVector;
};

export type MapProfileValidationResult = {
  document_id: string;
  validation_id: number;
  state: 'succeeded' | 'failed';
};

export type MapProfileActivationResult = {
  activation_generation: number;
  document_id: string;
  profile: MapProfileName;
  validation_id: number;
};

export type MapProfileStageInput =
  | { profile: 'disabled' }
  | { profile: 'open-vector'; open_vector: MapProfileOpenVector };

export type MapProfileActivationInput = {
  expected_activation_generation: number;
  validation_id: number;
};

export type MapProfileRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
  /** Keep this value unchanged only when deliberately retrying one command. */
  idempotencyKey?: string;
};


const profiles = new Set<MapProfileName>(['disabled', 'open-vector']);
const candidateValidationStates = new Set<MapProfileCandidateValidationState>(['', 'succeeded', 'failed']);
const activeValidationStates = new Set<MapProfileActiveValidationState>(['genesis', 'succeeded']);
const identifierPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const mapStylePathPattern = /^\/[A-Za-z0-9._~!$&()*+,;=:@/-]+$/;

export function canViewMapProfileSettings(role: SystemRole, enabled: boolean): boolean {
  return role === 'admin' && enabled;
}

/** Generate a fresh header-safe key for one logical map-profile command. */
export function newMapProfileIdempotencyKey(): string {
  const bytes = new Uint8Array(32);
  if (globalThis.crypto?.getRandomValues) {
    globalThis.crypto.getRandomValues(bytes);
  } else {
    for (let index = 0; index < bytes.length; index += 1) {
      bytes[index] = Math.floor(Math.random() * 256);
    }
  }
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
}

/**
 * Browser fetch rejects transport failures with TypeError.  JSON decoding
 * failures and AbortError happen after a response or deliberate cancellation
 * and must never be offered as an idempotent command retry.
 */
export function isIndeterminateMapProfileTransportError(error: unknown): boolean {
  if (error instanceof APIError) return false;
  if (error instanceof Error && (error.name === 'AbortError' || error.name === 'SyntaxError')) return false;
  return error instanceof TypeError || (error instanceof Error && error.name === 'NetworkError');
}

export async function getMapProfileSettings(
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<MapProfileSettings> {
  return projectMapProfileSettings(
    await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/map-profile', { signal })
  );
}

export async function stageMapProfile(
  input: MapProfileStageInput,
  csrfToken: string,
  options: MapProfileRequestOptions = {}
): Promise<MapProfileDocument> {
  const payload = mapProfileStageRequest(input);
  return projectMapProfileDocument(
    await requestJSON<unknown>(
      fetcherOf(options),
      '/api/v1/admin/settings/map-profile',
      mutation(csrfToken, options, payload)
    )
  );
}

export async function validateMapProfile(
  documentID: string,
  csrfToken: string,
  options: MapProfileRequestOptions = {}
): Promise<MapProfileValidationResult> {
  if (!safeIdentifier(documentID)) throw invalidRequest('The map profile document is invalid.');
  return projectMapProfileValidation(
    await requestJSON<unknown>(
      fetcherOf(options),
      `/api/v1/admin/settings/map-profile/${encodeURIComponent(documentID)}/validation`,
      bodylessMutation(csrfToken, options)
    )
  );
}

export async function activateMapProfile(
  documentID: string,
  input: MapProfileActivationInput,
  csrfToken: string,
  options: MapProfileRequestOptions = {}
): Promise<MapProfileActivationResult> {
  if (!isRecord(input) || !safeIdentifier(documentID) || !safePositiveSafeInteger(input.expected_activation_generation) || !safePositiveSafeInteger(input.validation_id)) {
    throw invalidRequest('The map profile activation request is invalid.');
  }
  return projectMapProfileActivation(
    await requestJSON<unknown>(
      fetcherOf(options),
      `/api/v1/admin/settings/map-profile/${encodeURIComponent(documentID)}/activate`,
      mutation(csrfToken, options, input)
    )
  );
}

/** Return a friendly, server-matching validation message for the editable form. */
export function mapProfileStageIssue(input: MapProfileStageInput): string {
  if (input.profile === 'disabled') {
    return isRecord(input) && Object.hasOwn(input, 'open_vector')
      ? 'Disabled profiles cannot include an open-vector configuration.'
      : '';
  }
  if (input.profile !== 'open-vector' || !isRecord(input.open_vector)) {
    return 'Enter the open-vector map settings.';
  }
  const profile = input.open_vector;
  if (!safeMapStylePath(profile.style_path)) {
    return 'Style path must be a same-origin absolute path without a query, fragment, or traversal.';
  }
  if (!safeAttribution(profile.attribution)) {
    return 'Attribution is required and must be at most 256 characters.';
  }
  if (profile.attribution_url !== undefined && profile.attribution_url !== '' && !safeAttributionURL(profile.attribution_url)) {
    return 'Attribution URL must be an absolute HTTPS URL of at most 2048 characters.';
  }
  if (!safeNumberTuple(profile.center, 2) || !validCoordinate(profile.center[0], profile.center[1])) {
    return 'Center longitude must be between -180 and 180 and latitude between -85.05112878 and 85.05112878.';
  }
  if (!safeNumber(profile.initial_zoom) || !validZoom(profile.initial_zoom)) {
    return 'Initial zoom must be between 0 and 22.';
  }
  if (profile.bounds !== undefined) {
    if (!safeNumberTuple(profile.bounds, 4) || !validBounds(profile.bounds)) {
      return 'Bounds must contain ordered longitude and latitude coordinates.';
    }
    if (!pointWithinBounds(profile.center, profile.bounds)) {
      return 'Center must be inside the selected bounds.';
    }
  }
  if (profile.min_zoom !== undefined && (!safeNumber(profile.min_zoom) || !validZoom(profile.min_zoom))) {
    return 'Minimum zoom must be between 0 and 22.';
  }
  if (profile.max_zoom !== undefined && (!safeNumber(profile.max_zoom) || !validZoom(profile.max_zoom))) {
    return 'Maximum zoom must be between 0 and 22.';
  }
  if (profile.min_zoom !== undefined && profile.max_zoom !== undefined && profile.min_zoom > profile.max_zoom) {
    return 'Minimum zoom must not exceed maximum zoom.';
  }
  if (profile.min_zoom !== undefined && profile.initial_zoom < profile.min_zoom) {
    return 'Initial zoom must not be below minimum zoom.';
  }
  if (profile.max_zoom !== undefined && profile.initial_zoom > profile.max_zoom) {
    return 'Initial zoom must not exceed maximum zoom.';
  }
  return '';
}

export function mapProfileStageRequest(input: MapProfileStageInput): MapProfileStageInput {
  const issue = mapProfileStageIssue(input);
  if (issue) throw new Error(issue);
  if (input.profile === 'disabled') return { profile: 'disabled' };
  const openVector = input.open_vector;
  return {
    profile: 'open-vector',
    open_vector: {
      style_path: openVector.style_path,
      attribution: openVector.attribution,
      ...(openVector.attribution_url ? { attribution_url: openVector.attribution_url } : {}),
      center: [openVector.center[0], openVector.center[1]],
      initial_zoom: openVector.initial_zoom,
      ...(openVector.bounds ? { bounds: [...openVector.bounds] as [number, number, number, number] } : {}),
      ...(openVector.min_zoom !== undefined ? { min_zoom: openVector.min_zoom } : {}),
      ...(openVector.max_zoom !== undefined ? { max_zoom: openVector.max_zoom } : {})
    }
  };
}

function mutation(csrfToken: string, options: MapProfileRequestOptions, body: unknown): RequestInit {
  return {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken,
      'Idempotency-Key': options.idempotencyKey ?? newMapProfileIdempotencyKey()
    },
    body: JSON.stringify(body),
    signal: options.signal
  };
}

function bodylessMutation(csrfToken: string, options: MapProfileRequestOptions): RequestInit {
  return {
    method: 'POST',
    headers: {
      'X-CSRF-Token': csrfToken,
      'Idempotency-Key': options.idempotencyKey ?? newMapProfileIdempotencyKey()
    },
    signal: options.signal
  };
}

function fetcherOf(options: MapProfileRequestOptions): Fetcher {
  return options.fetcher ?? fetch;
}

function projectMapProfileSettings(value: unknown): MapProfileSettings {
  if (!isRecord(value) || !hasExactKeys(value, ['status', 'candidates']) || !Array.isArray(value.candidates)) {
    throw invalidResponse('The map profile settings response is invalid.');
  }
  if (value.candidates.length > 64) throw invalidResponse('The map profile settings response is too large.');
  return {
    status: projectMapProfileStatus(value.status),
    candidates: value.candidates.map(projectMapProfileCandidate)
  };
}

function projectMapProfileStatus(value: unknown): MapProfileStatus {
  if (!isRecord(value) || typeof value.state !== 'string' || typeof value.can_activate !== 'boolean') {
    throw invalidResponse('The map profile status response is invalid.');
  }
  if (value.state === 'inactive') {
    if (!hasExactKeys(value, ['state', 'activation_generation', 'can_activate']) || value.activation_generation !== 0) {
      throw invalidResponse('The map profile status response is invalid.');
    }
    return { state: 'inactive', activation_generation: 0, can_activate: value.can_activate };
  }
  if (
    value.state !== 'active' ||
    !hasExactKeys(value, ['state', 'activation_generation', 'document_id', 'profile', 'validation_state', 'can_activate'], ['validation_id']) ||
    !safePositiveSafeInteger(value.activation_generation) ||
    !safeIdentifier(value.document_id) ||
    !profiles.has(value.profile as MapProfileName) ||
    !activeValidationStates.has(value.validation_state as MapProfileActiveValidationState)
  ) {
    throw invalidResponse('The map profile status response is invalid.');
  }
  if (value.activation_generation === 1) {
    if (value.validation_state !== 'genesis' || Object.hasOwn(value, 'validation_id')) {
      throw invalidResponse('The map profile status response is invalid.');
    }
    return {
      state: 'active', activation_generation: 1, document_id: value.document_id,
      profile: value.profile as MapProfileName, validation_state: 'genesis', can_activate: value.can_activate
    };
  }
  if (value.validation_state !== 'succeeded' || !safePositiveSafeInteger(value.validation_id)) {
    throw invalidResponse('The map profile status response is invalid.');
  }
  return {
    state: 'active', activation_generation: value.activation_generation, document_id: value.document_id,
    profile: value.profile as MapProfileName, validation_state: 'succeeded', validation_id: value.validation_id,
    can_activate: value.can_activate
  };
}

function projectMapProfileCandidate(value: unknown): MapProfileCandidate {
  if (
    !isRecord(value) ||
    !hasExactKeys(value, ['document_id', 'profile', 'validation_id', 'validation_state', 'activation_allowed'], ['open_vector']) ||
    !safeIdentifier(value.document_id) ||
    !profiles.has(value.profile as MapProfileName) ||
    !safeNonNegativeSafeInteger(value.validation_id) ||
    !candidateValidationStates.has(value.validation_state as MapProfileCandidateValidationState) ||
    typeof value.activation_allowed !== 'boolean'
  ) {
    throw invalidResponse('The map profile candidate response is invalid.');
  }
  const state = value.validation_state as MapProfileCandidateValidationState;
  if ((state === '' && value.validation_id !== 0) || (state !== '' && value.validation_id < 1)) {
    throw invalidResponse('The map profile candidate response is invalid.');
  }
  if (value.activation_allowed !== (state === 'succeeded' && value.validation_id > 0)) {
    throw invalidResponse('The map profile candidate response is invalid.');
  }
  if (value.profile === 'disabled') {
    if (Object.hasOwn(value, 'open_vector')) throw invalidResponse('The map profile candidate response is invalid.');
    return {
      document_id: value.document_id, profile: 'disabled', validation_id: value.validation_id,
      validation_state: state, activation_allowed: value.activation_allowed
    };
  }
  if (!Object.hasOwn(value, 'open_vector')) throw invalidResponse('The map profile candidate response is invalid.');
  return {
    document_id: value.document_id, profile: 'open-vector', open_vector: projectMapProfileOpenVector(value.open_vector),
    validation_id: value.validation_id, validation_state: state, activation_allowed: value.activation_allowed
  };
}

function projectMapProfileDocument(value: unknown): MapProfileDocument {
  if (!isRecord(value) || !hasExactKeys(value, ['document_id', 'profile'], ['open_vector']) || !safeIdentifier(value.document_id) || !profiles.has(value.profile as MapProfileName)) {
    throw invalidResponse('The staged map profile response is invalid.');
  }
  if (value.profile === 'disabled') {
    if (Object.hasOwn(value, 'open_vector')) throw invalidResponse('The staged map profile response is invalid.');
    return { document_id: value.document_id, profile: 'disabled' };
  }
  if (!Object.hasOwn(value, 'open_vector')) throw invalidResponse('The staged map profile response is invalid.');
  return { document_id: value.document_id, profile: 'open-vector', open_vector: projectMapProfileOpenVector(value.open_vector) };
}

function projectMapProfileValidation(value: unknown): MapProfileValidationResult {
  if (
    !isRecord(value) || !hasExactKeys(value, ['document_id', 'validation_id', 'state']) ||
    !safeIdentifier(value.document_id) || !safePositiveSafeInteger(value.validation_id) ||
    (value.state !== 'succeeded' && value.state !== 'failed')
  ) throw invalidResponse('The map profile validation response is invalid.');
  return { document_id: value.document_id, validation_id: value.validation_id, state: value.state };
}

function projectMapProfileActivation(value: unknown): MapProfileActivationResult {
  if (
    !isRecord(value) || !hasExactKeys(value, ['activation_generation', 'document_id', 'profile', 'validation_id']) ||
    !safePositiveSafeInteger(value.activation_generation) || !safeIdentifier(value.document_id) ||
    !profiles.has(value.profile as MapProfileName) || !safePositiveSafeInteger(value.validation_id)
  ) throw invalidResponse('The map profile activation response is invalid.');
  return {
    activation_generation: value.activation_generation, document_id: value.document_id,
    profile: value.profile as MapProfileName, validation_id: value.validation_id
  };
}

function projectMapProfileOpenVector(value: unknown): MapProfileOpenVector {
  if (!isRecord(value) || !hasExactKeys(value, ['style_path', 'attribution', 'center', 'initial_zoom'], ['attribution_url', 'bounds', 'min_zoom', 'max_zoom'])) {
    throw invalidResponse('The open-vector map profile response is invalid.');
  }
  const candidate: MapProfileOpenVector = {
    style_path: value.style_path as string,
    attribution: value.attribution as string,
    center: value.center as [number, number],
    initial_zoom: value.initial_zoom as number
  };
  if (value.attribution_url !== undefined) candidate.attribution_url = value.attribution_url as string;
  if (value.bounds !== undefined) candidate.bounds = value.bounds as [number, number, number, number];
  if (value.min_zoom !== undefined) candidate.min_zoom = value.min_zoom as number;
  if (value.max_zoom !== undefined) candidate.max_zoom = value.max_zoom as number;
  if (mapProfileStageIssue({ profile: 'open-vector', open_vector: candidate })) {
    throw invalidResponse('The open-vector map profile response is invalid.');
  }
  return {
    style_path: candidate.style_path,
    attribution: candidate.attribution,
    ...(candidate.attribution_url ? { attribution_url: candidate.attribution_url } : {}),
    center: [candidate.center[0], candidate.center[1]],
    initial_zoom: candidate.initial_zoom,
    ...(candidate.bounds ? { bounds: [...candidate.bounds] as [number, number, number, number] } : {}),
    ...(candidate.min_zoom !== undefined ? { min_zoom: candidate.min_zoom } : {}),
    ...(candidate.max_zoom !== undefined ? { max_zoom: candidate.max_zoom } : {})
  };
}

function invalidResponse(message: string): APIError {
  return new APIError(message, 200, 'invalid_map_profile_settings');
}

function invalidRequest(message: string): Error {
  return new Error(message);
}

function hasExactKeys(value: Record<string, unknown>, required: string[], optional: string[] = []): boolean {
  const allowed = new Set([...required, ...optional]);
  return required.every((key) => Object.hasOwn(value, key)) && Object.keys(value).every((key) => allowed.has(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function safeIdentifier(value: unknown): value is string {
  return typeof value === 'string' && identifierPattern.test(value);
}

function safePositiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function safeNonNegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function safeNumber(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value);
}

function safeNumberTuple(value: unknown, length: number): value is number[] {
  return Array.isArray(value) && value.length === length && value.every(safeNumber);
}

function safeMapStylePath(value: unknown): value is string {
  if (typeof value !== 'string' || value.length === 0 || value.length > 1024 || value.trim() !== value || !mapStylePathPattern.test(value) || value.includes('//')) return false;
  const segments = value.slice(1).split('/');
  if (segments.some((segment) => segment === '' || segment === '.' || segment === '..')) return false;
  try {
    const parsed = new URL(value, 'https://carlina.invalid');
    return parsed.origin === 'https://carlina.invalid' && parsed.pathname === value && parsed.search === '' && parsed.hash === '';
  } catch {
    return false;
  }
}

function safeAttribution(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && validMapUnicode(value) && utf8ByteLength(value) <= 256 && Array.from(value).length <= 256 && value.trim() === value && !containsMapControl(value) && !containsMapEnvironmentRune(value) && !/[<>\\"']/.test(value);
}

function safeAttributionURL(value: unknown): value is string {
  if (value === '') return true;
  if (typeof value !== 'string' || !validMapUnicode(value) || utf8ByteLength(value) > 2048 || value.trim() !== value || containsMapControl(value) || containsMapEnvironmentRune(value) || value.includes(' ') || value.endsWith('#') || /[\\"']/.test(value)) return false;
  if (!value.startsWith('https://')) return false;
  const remainder = value.slice('https://'.length);
  const authorityEnd = remainder.search(/[/?#]/);
  const authority = authorityEnd < 0 ? remainder : remainder.slice(0, authorityEnd);
  if (!validMapHTTPSAuthority(authority)) return false;
  const authorityLength = 'https://'.length + authority.length;
  const fragmentIndex = value.indexOf('#', authorityLength);
  const beforeFragmentEnd = fragmentIndex < 0 ? value.length : fragmentIndex;
  const queryIndex = value.indexOf('?', authorityLength);
  const pathEnd = queryIndex >= 0 && queryIndex < beforeFragmentEnd ? queryIndex : beforeFragmentEnd;
  if (!validMapURLComponent(value.slice(authorityLength, pathEnd), false) ||
    (fragmentIndex >= 0 && !validMapURLComponent(value.slice(fragmentIndex + 1), true))) return false;
  try {
    const parsed = new URL(value);
    return parsed.protocol === 'https:' && parsed.hostname.length > 0 && !parsed.username && !parsed.password && parsed.host.length > 0;
  } catch {
    return false;
  }
}

function validMapURLComponent(value: string, fragment: boolean): boolean {
  for (let index = 0; index < value.length; index += 1) {
    if (value[index] === '%' && !/^[0-9A-Fa-f]{2}$/.test(value.slice(index + 1, index + 3))) return false;
    if (value[index] === '%') {
      index += 2;
      continue;
    }
    if (value[index] === '/') continue;
    if (value[index] === '?' && fragment) continue;
    if (!/[A-Za-z0-9\-._~!$&()*+,;=:@[\]]/.test(value[index])) return false;
  }
  return true;
}

function validMapUnicode(value: string): boolean {
  for (let index = 0; index < value.length; index += 1) {
    const code = value.charCodeAt(index);
    if (code >= 0xd800 && code <= 0xdfff) {
      if (code > 0xdbff || index + 1 >= value.length) return false;
      const next = value.charCodeAt(index + 1);
      if (next < 0xdc00 || next > 0xdfff) return false;
      index += 1;
    }
  }
  return true;
}

function utf8ByteLength(value: string): number {
  return new TextEncoder().encode(value).length;
}

function containsMapControl(value: string): boolean {
  for (const character of value) {
    const code = character.codePointAt(0) ?? 0;
    if ((code >= 0 && code <= 0x1f) || (code >= 0x7f && code <= 0x9f)) return true;
  }
  return false;
}

function containsMapEnvironmentRune(value: string): boolean {
  for (const character of value) {
    const code = character.codePointAt(0) ?? 0;
    if (code === 0xfeff || (code >= 0xfdd0 && code <= 0xfdef) || (code & 0xffff) === 0xfffe || (code & 0xffff) === 0xffff ||
      code === 0x85 || code === 0xa0 || code === 0x1680 || (code >= 0x2000 && code <= 0x200a) || code === 0x2028 || code === 0x2029 ||
      code === 0x202f || code === 0x205f || code === 0x3000) return true;
  }
  return false;
}

function validMapHTTPSAuthority(authority: string): boolean {
  if (authority.startsWith('[')) {
    const end = authority.indexOf(']');
    if (end <= 1 || !authority.slice(1, end).includes(':') || !validMapIPv6Literal(authority.slice(1, end))) return false;
    return validMapPortSuffix(authority.slice(end + 1));
  }
  if ((authority.match(/:/g) ?? []).length > 1) return false;
  const cut = authority.lastIndexOf(':');
  const host = cut >= 0 ? authority.slice(0, cut) : authority;
  const port = cut >= 0 ? authority.slice(cut) : '';
  return host.length <= 253 && /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$/.test(host) && validMapPortSuffix(port);
}

function validMapPortSuffix(value: string): boolean {
  if (value === '') return true;
  if (!/^:\d+$/.test(value)) return false;
  const port = Number(value.slice(1));
  return Number.isSafeInteger(port) && port > 0 && port <= 65535;
}

function validMapIPv6Literal(value: string): boolean {
  if (!/^[0-9A-Fa-f:.]+$/.test(value)) return false;
  try {
    return new URL(`https://[${value}]`).hostname.length > 0;
  } catch {
    return false;
  }
}

function validCoordinate(longitude: number, latitude: number): boolean {
  return longitude >= -180 && longitude <= 180 && latitude >= -85.05112878 && latitude <= 85.05112878;
}

function validZoom(value: number): boolean {
  return value >= 0 && value <= 22;
}

function validBounds(bounds: [number, number, number, number]): boolean {
  return validCoordinate(bounds[0], bounds[1]) && validCoordinate(bounds[2], bounds[3]) && bounds[0] < bounds[2] && bounds[1] < bounds[3];
}

function pointWithinBounds(center: [number, number], bounds: [number, number, number, number]): boolean {
  return center[0] >= bounds[0] && center[0] <= bounds[2] && center[1] >= bounds[1] && center[1] <= bounds[3];
}
