import { APIError, requestJSON, type Fetcher } from './auth';

export type RuntimeProviderKind = 'openclip' | 'vertex' | 'llama_cpp' | 'openai_multimodal';
export type RuntimeCredentialAction = 'unchanged' | 'set' | 'rotate' | 'clear';
export type RuntimeCredentialActionOption = {
  value: RuntimeCredentialAction;
  label: string;
};
export type RuntimeValidationStatus = 'ok' | 'error' | 'unvalidated' | 'adapter_unavailable';
export type RuntimeInitialPreset = 'siglip2_cpu' | 'vertex_gemini_embedding_2_global_768_raw';

export type RuntimeValidation = {
  validation_id?: number;
  status: RuntimeValidationStatus;
  code?: string;
  created_at?: string;
};

export type RuntimeRevisionSummary = {
  revision_id: string;
  creation_sequence: number;
  created_at: string;
  validation: RuntimeValidation;
  active: boolean;
  latest: boolean;
};

export type RuntimeStatus = {
  activation_generation: number;
  active_revision_id?: string;
  latest_revision_id?: string;
  adapter_available: boolean;
  managed_cpu?: boolean;
  revisions: RuntimeRevisionSummary[];
};

export type RuntimeSpace = {
  key: string;
  version: number;
  display_name: string;
  model_id: string;
  model_revision: string;
  dimension: number;
  native_dimension: number;
  adapter_contract: string;
  input_recipe_key: string;
  input_format_key: string;
};

// This is deliberately a narrower projection than the API DTO. In particular,
// preprocessing digests and any future server fields do not enter UI state.
export type RuntimeProvider = {
  key: string;
  kind: RuntimeProviderKind;
  display_name: string;
  endpoint?: string;
  location?: string;
  request_timeout: string;
  max_image_bytes: number;
  credential_state: 'set' | 'unset';
  credential_fingerprint?: string;
  credential_created_at?: string;
  spaces: RuntimeSpace[];
};

export type RuntimeRevision = {
  revision_id: string;
  creation_sequence: number;
  created_at: string;
  supersedes_id?: string;
  adapter_available: boolean;
  validation: RuntimeValidation;
  providers: RuntimeProvider[];
};

export type RuntimeProviderDraft = {
  key: string;
  display_name: string;
  endpoint: string;
  request_timeout: string;
  max_image_bytes: number;
  credential_action: RuntimeCredentialAction;
};

export type RuntimeDraft = {
  base_revision_id: string;
  providers: RuntimeProviderDraft[];
};

export type RuntimeLatestDraftTransition = {
  adopt_latest: boolean;
  next_draft: RuntimeDraft;
  next_draft_baseline: string;
  preserved_conflict_draft: RuntimeDraft | null;
  conflict_server_reloaded: boolean;
  clear_credentials: boolean;
};

export type RuntimeStageRequest = {
  expected_activation_generation: number;
  expected_base_revision_id: string;
  providers: Array<
    Omit<RuntimeProviderDraft, 'endpoint'> & {
      endpoint?: string;
      credential?: string;
    }
  >;
};

export type RuntimeActivationRequest = {
  expected_activation_generation: number;
  revision_id: string;
  validation_id: number;
  reason?: string;
};

export type RuntimeValidationResult = {
  validation_id: number;
  revision_id: string;
  status: 'ok' | 'error';
  code: string;
};

export type RuntimeActivationResult = {
  activation_generation: number;
  revision_id: string;
};

export const runtimeStagedRevisionFocusID = 'runtime-revision-title';

const providerKinds = new Set<RuntimeProviderKind>(['openclip', 'vertex', 'llama_cpp', 'openai_multimodal']);
const credentialActions = new Set<RuntimeCredentialAction>(['unchanged', 'set', 'rotate', 'clear']);
const validationStatuses = new Set<RuntimeValidationStatus>([
  'ok',
  'error',
  'unvalidated',
  'adapter_unavailable'
]);

export async function getRuntimeStatus(fetcher: Fetcher = fetch): Promise<RuntimeStatus> {
  return projectRuntimeStatus(
    await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/runtime')
  );
}

export async function getRuntimeRevision(
  revisionID: string,
  fetcher: Fetcher = fetch
): Promise<RuntimeRevision> {
  return projectRuntimeRevision(
    await requestJSON<unknown>(
      fetcher,
      `/api/v1/admin/settings/runtime/revisions/${encodeURIComponent(revisionID)}`
    )
  );
}

export async function stageRuntimeRevision(
  status: RuntimeStatus,
  baseRevision: RuntimeRevision,
  draft: RuntimeDraft,
  credentials: Readonly<Record<string, string>>,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<RuntimeRevision> {
  const payload = runtimeStageRequest(status, baseRevision, draft, credentials);
  return projectRuntimeRevision(
    await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/runtime/revisions', {
      ...mutation('POST', csrfToken),
      body: JSON.stringify(payload)
    })
  );
}

// Only the preset and write-only credential come from the browser. Provider,
// endpoint, model, preprocessing and canaries remain server-owned.
export async function stageInitialRuntimeRevision(
  preset: RuntimeInitialPreset,
  credential: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<RuntimeRevision> {
  const issue = initialRuntimeCredentialIssue(preset, credential);
  if (issue) throw new Error(issue);
  return projectRuntimeRevision(
    await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/runtime/initial', {
      ...mutation('POST', csrfToken),
      body: JSON.stringify({ preset, credential })
    })
  );
}

export async function stageVertexRuntimeProvider(
  expectedActivationGeneration: number, expectedBaseRevisionID: string, credential: string,
  csrfToken: string, fetcher: Fetcher = fetch
): Promise<RuntimeRevision> {
  const issue = initialRuntimeCredentialIssue('vertex_gemini_embedding_2_global_768_raw', credential);
  if (issue) throw new Error(issue);
  return projectRuntimeRevision(await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/runtime/providers/vertex', {
    ...mutation('POST', csrfToken),
    body: JSON.stringify({ expected_activation_generation: expectedActivationGeneration, expected_base_revision_id: expectedBaseRevisionID, credential })
  }));
}

export type EmbeddingProfilePreview = { name: string; model: string; dimensions: number; kind: 'llama_cpp' | 'openai_multimodal' };

export function embeddingProfilePreview(definitionJSON: string): EmbeddingProfilePreview {
  if (new TextEncoder().encode(definitionJSON).length > 64 * 1024) throw new Error('Choose a model profile smaller than 64 KB.');
  let profile: Record<string, unknown>;
  try { profile = asRecord(JSON.parse(definitionJSON), 'model profile'); }
  catch { throw new Error('Choose a model profile containing one JSON object.'); }
  const allowed = new Set(['key', 'kind', 'display_name', 'endpoint', 'request_timeout', 'max_image_bytes', 'spaces']);
  if (Object.keys(profile).some((key) => !allowed.has(key))) throw new Error('Use a path-free model profile. Enter the optional service key separately.');
  if ((profile.kind !== 'llama_cpp' && profile.kind !== 'openai_multimodal') || !Array.isArray(profile.spaces) || profile.spaces.length !== 1) throw new Error('Choose one llama.cpp or typed image-embedding profile.');
  const space = asRecord(profile.spaces[0], 'model space');
  const endpoint = new URL(requiredText(profile.endpoint, 'service endpoint'));
  if (!['http:', 'https:'].includes(endpoint.protocol) || endpoint.username || endpoint.password || endpoint.search || endpoint.hash || endpoint.pathname !== '/') throw new Error('Use an HTTP(S) origin without credentials, a path, query or fragment.');
  if (!/^127\.(?:\d{1,3}\.){2}\d{1,3}$/.test(endpoint.hostname) && endpoint.hostname !== '[::1]') throw new Error('Use a literal loopback address, such as 127.0.0.1, or a private tunnel. Remote custom profiles need library disclosure approvals first.');
  const dimensions = safeInteger(space.dimension, 'model dimensions');
  if (dimensions < 128 || dimensions > 4096) throw new Error('The profile dimensions must be between 128 and 4,096.');
  return { name: requiredText(profile.display_name, 'profile name'), model: requiredText(space.model_id, 'model ID'), dimensions, kind: profile.kind };
}

export async function stageEmbeddingRuntimeProvider(
  expectedActivationGeneration: number, expectedBaseRevisionID: string, definitionJSON: string, credential: string,
  csrfToken: string, fetcher: Fetcher = fetch
): Promise<RuntimeRevision> {
  embeddingProfilePreview(definitionJSON);
  if (credential.length > 4096 || /[\r\n\0]/.test(credential)) throw new Error('The optional service key must be a single line smaller than 4 KB.');
  return projectRuntimeRevision(await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/runtime/providers/embedding', {
    ...mutation('POST', csrfToken),
    body: JSON.stringify({ expected_activation_generation: expectedActivationGeneration, expected_base_revision_id: expectedBaseRevisionID, profile: JSON.parse(definitionJSON), ...(credential ? { credential } : {}) })
  }));
}

// The installed local credential stays on the server. This action selects the
// same closed CPU preset without putting secret material in browser state.
export async function stageManagedCPURuntimeRevision(
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<RuntimeRevision> {
  return projectRuntimeRevision(
    await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/runtime/initial', {
      ...mutation('POST', csrfToken),
      body: JSON.stringify({ preset: 'siglip2_cpu', use_managed_credential: true })
    })
  );
}

export function initialRuntimeCredentialIssue(preset: RuntimeInitialPreset, credential: string): string {
  const bytes = new TextEncoder().encode(credential).byteLength;
  if (preset === 'siglip2_cpu') {
    if (new TextEncoder().encode(credential.trim()).byteLength < 32 || bytes > 4096 || /[\r\n\0]/.test(credential)) {
      return 'Enter the full local CPU service key. The supplied key is incomplete or invalid.';
    }
    return '';
  }
  if (preset !== 'vertex_gemini_embedding_2_global_768_raw') return 'Choose a supported provider profile.';
  return !credential.trim() || bytes > 16_368 ? 'Enter the Google Cloud service-account credential JSON.' : '';
}

// A connection request is explicit activation intent. Failed validation never
// reaches activation, and the generation is the one captured by that request.
export async function connectRuntimeRevision(
  revisionID: string,
  expectedGeneration: number,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<RuntimeActivationResult> {
  if (!Number.isSafeInteger(expectedGeneration) || expectedGeneration < 0) throw new Error('Reload the current provider status before connecting.');
  const validation = await validateRuntimeRevision(revisionID, csrfToken, fetcher);
  if (validation.status !== 'ok' || validation.revision_id !== revisionID) throw new APIError('The provider connection check failed.', 422, 'runtime_validation_failed');
  return activateRuntimeRevision({
    expected_activation_generation: expectedGeneration,
    revision_id: revisionID,
    validation_id: validation.validation_id,
    reason: 'Connect selected provider'
  }, csrfToken, fetcher);
}

export async function validateRuntimeRevision(
  revisionID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<RuntimeValidationResult> {
  return projectRuntimeValidationResult(
    await requestJSON<unknown>(
      fetcher,
      `/api/v1/admin/settings/runtime/revisions/${encodeURIComponent(revisionID)}/validate`,
      mutation('POST', csrfToken)
    )
  );
}

export async function activateRuntimeRevision(
  input: RuntimeActivationRequest,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<RuntimeActivationResult> {
  if (!Number.isSafeInteger(input.expected_activation_generation) || input.expected_activation_generation < 0) {
    throw new Error('The activation generation is invalid. Reload the server version.');
  }
  if (!input.revision_id || !Number.isSafeInteger(input.validation_id) || input.validation_id < 1) {
    throw new Error('A current successful validation is required before activation.');
  }
  return projectRuntimeActivationResult(
    await requestJSON<unknown>(fetcher, '/api/v1/admin/settings/runtime/activate', {
      ...mutation('POST', csrfToken),
      body: JSON.stringify(input)
    })
  );
}

export function runtimeDraftFromRevision(revision: RuntimeRevision): RuntimeDraft {
  return {
    base_revision_id: revision.revision_id,
    providers: revision.providers.map((provider) => ({
      key: provider.key,
      display_name: provider.display_name,
      endpoint: provider.endpoint ?? '',
      request_timeout: provider.request_timeout,
      max_image_bytes: provider.max_image_bytes,
      credential_action: defaultCredentialAction(provider)
    }))
  };
}

// Svelte state is a deep proxy and cannot be passed to structuredClone in every
// supported browser. Copy the closed draft shape explicitly before an async
// request or conflict handoff so later UI mutations cannot alter the snapshot.
export function copyRuntimeDraft(draft: RuntimeDraft): RuntimeDraft {
  return {
    base_revision_id: draft.base_revision_id,
    providers: draft.providers.map((provider) => ({ ...provider }))
  };
}

// Reapply only browser-editable fields to a freshly fetched full provider list.
// This preserves new server-only/immutable facts and never tries to copy them.
export function reapplyRuntimeDraft(revision: RuntimeRevision, prior: RuntimeDraft): RuntimeDraft {
  const priorByKey = new Map(prior.providers.map((provider) => [provider.key, provider]));
  const fresh = runtimeDraftFromRevision(revision);
  return {
    ...fresh,
    providers: fresh.providers.map((provider) => {
      const base = revision.providers.find((candidate) => candidate.key === provider.key);
      const previous = priorByKey.get(provider.key);
      if (!base || !previous) return provider;
      return {
        ...provider,
        ...previous,
        key: provider.key,
        credential_action: isCredentialActionAllowed(base, previous.credential_action)
          ? previous.credential_action
          : defaultCredentialAction(base)
      };
    })
  };
}

// A refresh always switches the editor to the server's full latest revision.
// A local draft contains no credential values, so it is safe to retain solely
// for explicit reapplication after the new baseline is fetched.
export function transitionRuntimeLatestDraft(
  nextRevision: RuntimeRevision,
  currentLatestRevision: RuntimeRevision | null,
  currentDraft: RuntimeDraft | null,
  draftIsDirty: boolean,
  conflictDraft: RuntimeDraft | null,
  forceBaseline = false
): RuntimeLatestDraftTransition {
  const latestChanged = currentLatestRevision?.revision_id !== nextRevision.revision_id;
  const adoptLatest = forceBaseline || latestChanged || currentDraft === null;
  const nextDraft = runtimeDraftFromRevision(nextRevision);

  if (!adoptLatest) {
    return {
      adopt_latest: false,
      next_draft: nextDraft,
      next_draft_baseline: JSON.stringify(nextDraft),
      preserved_conflict_draft: conflictDraft,
      conflict_server_reloaded: false,
      clear_credentials: false
    };
  }

  const preservedConflictDraft = conflictDraft
    ? copyRuntimeDraft(conflictDraft)
    : draftIsDirty && currentDraft
      ? copyRuntimeDraft(currentDraft)
      : null;
  return {
    adopt_latest: true,
    next_draft: nextDraft,
    next_draft_baseline: JSON.stringify(nextDraft),
    preserved_conflict_draft: preservedConflictDraft,
    conflict_server_reloaded: preservedConflictDraft !== null,
    clear_credentials: true
  };
}

export function runtimeStageRequest(
  status: RuntimeStatus,
  baseRevision: RuntimeRevision,
  draft: RuntimeDraft,
  credentials: Readonly<Record<string, string>>
): RuntimeStageRequest {
  if (draft.base_revision_id !== baseRevision.revision_id) {
    throw new Error('The server version changed. Reload it before staging edits.');
  }
  if (!Number.isSafeInteger(status.activation_generation) || status.activation_generation < 0) {
    throw new Error('The activation generation is invalid. Reload the server version.');
  }
  if (draft.providers.length !== baseRevision.providers.length || draft.providers.length === 0) {
    throw new Error('Every provider in the latest server version must be included.');
  }

  const draftsByKey = new Map(draft.providers.map((provider) => [provider.key, provider]));
  if (draftsByKey.size !== draft.providers.length) {
    throw new Error('Each provider can be edited only once.');
  }

  return {
    expected_activation_generation: status.activation_generation,
    expected_base_revision_id: baseRevision.revision_id,
    providers: baseRevision.providers.map((base) => {
      const provider = draftsByKey.get(base.key);
      if (!provider) throw new Error('Every provider in the latest server version must be included.');
      if (!providerKinds.has(base.kind) || provider.key !== base.key) {
        throw new Error('The provider identity is invalid. Reload the server version.');
      }
      if (!provider.display_name.trim() || !provider.request_timeout.trim()) {
        throw new Error('Each provider needs a display name and request timeout.');
      }
      if (!Number.isSafeInteger(provider.max_image_bytes) || provider.max_image_bytes < 1) {
        throw new Error('Maximum image bytes must be a whole number greater than zero.');
      }
      if (!credentialActions.has(provider.credential_action)) {
        throw new Error('Choose a valid credential action.');
      }
      if (!isCredentialActionAllowed(base, provider.credential_action)) {
        throw new Error(invalidCredentialActionMessage(base, provider.credential_action));
      }
      if (base.kind === 'vertex' && provider.endpoint !== (base.endpoint ?? '')) {
        throw new Error('Vertex endpoints are fixed by their location and cannot be changed here.');
      }

      const endpointChanged = provider.endpoint !== (base.endpoint ?? '');
      if (
        endpointChanged &&
        base.credential_state === 'set' &&
        provider.credential_action === 'unchanged'
      ) {
        throw new Error('Changing an endpoint with a set credential requires rotate or clear.');
      }

      const credential = credentials[base.key] ?? '';
      if (
        (provider.credential_action === 'set' || provider.credential_action === 'rotate') &&
        !credential.trim()
      ) {
        throw new Error('Enter a replacement credential before staging.');
      }
      if (
        (provider.credential_action === 'unchanged' || provider.credential_action === 'clear') &&
        credential
      ) {
        throw new Error('A credential value is allowed only when setting or rotating it.');
      }

      return {
        ...provider,
        display_name: provider.display_name.trim(),
        endpoint: provider.endpoint || undefined,
        request_timeout: provider.request_timeout.trim(),
        ...(credential ? { credential } : {})
      };
    })
  };
}

export function endpointChangeNeedsCredentialAction(
  provider: RuntimeProvider,
  draft: RuntimeProviderDraft
): boolean {
  return (
    provider.credential_state === 'set' &&
    provider.endpoint !== draft.endpoint &&
    draft.credential_action === 'unchanged'
  );
}

export function endpointIsEditable(kind: RuntimeProviderKind): boolean {
  return kind !== 'vertex';
}

export function credentialActionOptions(provider: RuntimeProvider): RuntimeCredentialActionOption[] {
  return (['unchanged', 'set', 'rotate', 'clear'] as const)
    .filter((action) => isCredentialActionAllowed(provider, action))
    .map((value) => ({ value, label: credentialActionLabel(value) }));
}

export function credentialActionExplanation(provider: RuntimeProvider): string {
  if (provider.kind === 'vertex' && provider.credential_state === 'unset') {
    return 'Vertex credentials are mandatory and currently unset. Set a credential before staging.';
  }
  if (provider.kind === 'vertex') {
    return 'Vertex credentials are mandatory. Leave the current credential unchanged or rotate it; clearing is unavailable.';
  }
  if (provider.credential_state === 'set') {
    return 'This HTTP API credential is set. Leave it unchanged, rotate it, or clear it from the successor revision.';
  }
  return 'This HTTP API credential is unset. Leave it unset or set a credential for the successor revision.';
}

export function isCredentialActionAllowed(
  provider: Pick<RuntimeProvider, 'kind' | 'credential_state'>,
  action: RuntimeCredentialAction
): boolean {
  if (action === 'set') return provider.credential_state === 'unset';
  if (action === 'rotate') return provider.credential_state === 'set';
  if (action === 'clear') {
    return provider.credential_state === 'set' && isOptionalHTTPAPIKeyProvider(provider);
  }
  return provider.credential_state === 'set' || provider.kind !== 'vertex';
}

export function canReapplyConflictDraft(
  serverReloaded: boolean,
  latestRevision: RuntimeRevision | null,
  conflictDraft: RuntimeDraft | null
): boolean {
  return serverReloaded && latestRevision !== null && conflictDraft !== null;
}

// This mirrors the browser's discoverability gate only. Every runtime endpoint
// still independently requires a current administrator session on the server.
export function canViewRuntimeSettings(
  systemRole: 'admin' | 'user',
  runtimeSettingsEnabled: boolean
): boolean {
  return systemRole === 'admin' && runtimeSettingsEnabled;
}

function defaultCredentialAction(provider: RuntimeProvider): RuntimeCredentialAction {
  return provider.credential_state === 'unset' && provider.kind === 'vertex' ? 'set' : 'unchanged';
}

function isOptionalHTTPAPIKeyProvider(
  provider: Pick<RuntimeProvider, 'kind'>
): boolean {
  return provider.kind === 'openclip' || provider.kind === 'llama_cpp' || provider.kind === 'openai_multimodal';
}

function credentialActionLabel(action: RuntimeCredentialAction): string {
  if (action === 'set') return 'Set a credential';
  if (action === 'rotate') return 'Rotate credential';
  if (action === 'clear') return 'Clear credential';
  return 'Leave unchanged';
}

function invalidCredentialActionMessage(
  provider: Pick<RuntimeProvider, 'kind' | 'credential_state'>,
  action: RuntimeCredentialAction
): string {
  if (action === 'set') return 'Set is available only when a credential is unset.';
  if (action === 'rotate') return 'Rotate is available only when a credential is set.';
  if (action === 'clear') {
    return 'Clear is available only for a set HTTP API credential; Vertex credentials cannot be cleared.';
  }
  if (provider.kind === 'vertex') {
    return 'An unset mandatory Vertex credential must be set before staging.';
  }
  return 'This credential action is not available for the current provider state.';
}

function mutation(method: string, csrfToken: string): RequestInit {
  return {
    method,
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrfToken
    }
  };
}

function projectRuntimeStatus(value: unknown): RuntimeStatus {
  const record = asRecord(value, 'runtime settings status');
  return {
    activation_generation: safeInteger(record.activation_generation, 'activation generation'),
    ...(optionalText(record.active_revision_id, 'active revision ID')
      ? { active_revision_id: optionalText(record.active_revision_id, 'active revision ID') }
      : {}),
    ...(optionalText(record.latest_revision_id, 'latest revision ID')
      ? { latest_revision_id: optionalText(record.latest_revision_id, 'latest revision ID') }
      : {}),
    adapter_available: booleanValue(record.adapter_available, 'adapter availability'),
    managed_cpu: record.managed_cpu === undefined ? false : booleanValue(record.managed_cpu, 'managed CPU availability'),
    revisions: arrayValue(record.revisions).map(projectRuntimeRevisionSummary)
  };
}

function projectRuntimeRevisionSummary(value: unknown): RuntimeRevisionSummary {
  const record = asRecord(value, 'runtime revision summary');
  return {
    revision_id: requiredText(record.revision_id, 'revision ID'),
    creation_sequence: safeInteger(record.creation_sequence, 'creation sequence'),
    created_at: requiredText(record.created_at, 'revision creation time'),
    validation: projectRuntimeValidation(record.validation),
    active: booleanValue(record.active, 'revision active state'),
    latest: booleanValue(record.latest, 'revision latest state')
  };
}

function projectRuntimeRevision(value: unknown): RuntimeRevision {
  const record = asRecord(value, 'runtime revision');
  return {
    revision_id: requiredText(record.revision_id, 'revision ID'),
    creation_sequence: safeInteger(record.creation_sequence, 'creation sequence'),
    created_at: requiredText(record.created_at, 'revision creation time'),
    ...(optionalText(record.supersedes_id, 'superseded revision ID')
      ? { supersedes_id: optionalText(record.supersedes_id, 'superseded revision ID') }
      : {}),
    adapter_available: booleanValue(record.adapter_available, 'adapter availability'),
    validation: projectRuntimeValidation(record.validation),
    providers: arrayValue(record.providers).map(projectRuntimeProvider)
  };
}

function projectRuntimeProvider(value: unknown): RuntimeProvider {
  const record = asRecord(value, 'runtime provider');
  const kind = requiredText(record.kind, 'provider kind') as RuntimeProviderKind;
  if (!providerKinds.has(kind)) throw new Error('Unexpected runtime provider kind.');
  const credentialState = requiredText(record.credential_state, 'credential state');
  if (credentialState !== 'set' && credentialState !== 'unset') {
    throw new Error('Unexpected runtime credential state.');
  }
  return {
    key: requiredText(record.key, 'provider key'),
    kind,
    display_name: requiredText(record.display_name, 'provider display name'),
    ...(optionalText(record.endpoint, 'provider endpoint')
      ? { endpoint: optionalText(record.endpoint, 'provider endpoint') }
      : {}),
    ...(optionalText(record.location, 'provider location')
      ? { location: optionalText(record.location, 'provider location') }
      : {}),
    request_timeout: requiredText(record.request_timeout, 'request timeout'),
    max_image_bytes: safeInteger(record.max_image_bytes, 'maximum image bytes'),
    credential_state: credentialState,
    ...(optionalText(record.credential_fingerprint, 'credential fingerprint')
      ? { credential_fingerprint: optionalText(record.credential_fingerprint, 'credential fingerprint') }
      : {}),
    ...(optionalText(record.credential_created_at, 'credential creation time')
      ? { credential_created_at: optionalText(record.credential_created_at, 'credential creation time') }
      : {}),
    spaces: arrayValue(record.spaces).map(projectRuntimeSpace)
  };
}

function projectRuntimeSpace(value: unknown): RuntimeSpace {
  const record = asRecord(value, 'runtime space');
  return {
    key: requiredText(record.key, 'space key'),
    version: safeInteger(record.version, 'space version'),
    display_name: requiredText(record.display_name, 'space display name'),
    model_id: requiredText(record.model_id, 'model ID'),
    model_revision: requiredText(record.model_revision, 'model revision'),
    dimension: safeInteger(record.dimension, 'space dimension'),
    native_dimension: safeInteger(record.native_dimension, 'native space dimension'),
    adapter_contract: requiredText(record.adapter_contract, 'adapter contract'),
    input_recipe_key: requiredText(record.input_recipe_key, 'input recipe key'),
    input_format_key: requiredText(record.input_format_key, 'input format key')
  };
}

function projectRuntimeValidation(value: unknown): RuntimeValidation {
  const record = asRecord(value, 'runtime validation');
  const status = requiredText(record.status, 'validation status') as RuntimeValidationStatus;
  if (!validationStatuses.has(status)) throw new Error('Unexpected runtime validation status.');
  const validationID = record.validation_id === undefined ? undefined : safeInteger(record.validation_id, 'validation ID');
  return {
    ...(validationID ? { validation_id: validationID } : {}),
    status,
    ...(optionalText(record.code, 'validation code') ? { code: optionalText(record.code, 'validation code') } : {}),
    ...(optionalText(record.created_at, 'validation creation time')
      ? { created_at: optionalText(record.created_at, 'validation creation time') }
      : {})
  };
}

function projectRuntimeValidationResult(value: unknown): RuntimeValidationResult {
  const record = asRecord(value, 'runtime validation result');
  const status = requiredText(record.status, 'validation result status');
  if (status !== 'ok' && status !== 'error') throw new Error('Unexpected runtime validation result.');
  return {
    validation_id: safeInteger(record.validation_id, 'validation ID'),
    revision_id: requiredText(record.revision_id, 'revision ID'),
    status,
    code: requiredText(record.code, 'validation code')
  };
}

function projectRuntimeActivationResult(value: unknown): RuntimeActivationResult {
  const record = asRecord(value, 'runtime activation result');
  return {
    activation_generation: safeInteger(record.activation_generation, 'activation generation'),
    revision_id: requiredText(record.revision_id, 'revision ID')
  };
}

function asRecord(value: unknown, name: string): Record<string, unknown> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    throw new Error(`Unexpected ${name} response.`);
  }
  return value as Record<string, unknown>;
}

function arrayValue(value: unknown): unknown[] {
  if (value === undefined || value === null) return [];
  if (!Array.isArray(value)) throw new Error('Unexpected runtime settings list.');
  return value;
}

function requiredText(value: unknown, name: string): string {
  if (typeof value !== 'string' || !value.trim()) throw new Error(`Unexpected ${name}.`);
  return value;
}

function optionalText(value: unknown, name: string): string | undefined {
  if (value === undefined || value === null || value === '') return undefined;
  return requiredText(value, name);
}

function safeInteger(value: unknown, name: string): number {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 0) {
    throw new Error(`Unexpected ${name}.`);
  }
  return value;
}

function booleanValue(value: unknown, name: string): boolean {
  if (typeof value !== 'boolean') throw new Error(`Unexpected ${name}.`);
  return value;
}
