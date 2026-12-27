import { requestJSON, type Fetcher, type Membership, type SystemRole } from './auth';

export type SourceKind = 'nextcloud_dav' | 'local_readonly';
export type SourceMembershipRole = Membership['role'];

export type SourceScan = {
  id: string;
  grant_id?: string;
  source_binding_id: string;
  state: 'running' | 'completed' | 'failed' | 'cancelled';
  pending_directories: number;
  directories_processed: number;
  objects_seen: number;
  ignored_seen: number;
  created_at: string;
  updated_at: string;
  completed_at?: string;
  failure_code?: string;
};

type SourceBindingBase = {
  id: string;
  source_binding_id: string;
  library_id: string;
  library_key: string;
  library_name: string;
  state: 'active' | 'inaccessible' | 'revoked';
  runtime_available: boolean;
  revision: number;
  authority_revision: number;
  created_at: string;
  updated_at: string;
  next_reconcile_at: string;
  reconcile_generation: number;
  reconcile_job_state?: 'queued' | 'running' | 'succeeded' | 'cancelled' | 'dead';
  latest_scan?: SourceScan;
};

export type NextcloudDAVSource = SourceBindingBase & {
  kind: 'nextcloud_dav';
  connector_account_id: string;
  connector_display_name: string;
  connector_login_name: string;
  root_path: string;
  root_reference: string;
};

export type LocalReadonlySource = SourceBindingBase & {
  kind: 'local_readonly';
  root_reference: string;
  root_label?: string;
};

export type SourceBinding = NextcloudDAVSource | LocalReadonlySource;


export type LocalSourceRoot = {
  id: string;
  label: string;
};

// This is the browser-safe projection of a directory below an operator-
// configured local root. Paths are canonical root-relative values; the
// server never returns the configured host path.
export type ConfiguredLocalDirectory = {
  name: string;
  path: string;
};

export type ConfiguredLocalDirectoryListing = {
  path: string;
  directories: ConfiguredLocalDirectory[];
  next_cursor?: string;
  previous_cursor?: string;
};

// This deliberately contains only the browser-safe DAV directory contract.
// Connector credentials, remote metadata, and server URLs remain server-side.
export type NextcloudDirectory = {
  name: string;
  path: string;
};

export type NextcloudDirectoryListing = {
  path: string;
  directories: NextcloudDirectory[];
  next_cursor?: string;
  previous_cursor?: string;
};

export type CreateSourceInput =
  | {
      kind: 'nextcloud_dav';
      connector_account_id: string;
      library_id: string;
      root_path: string;
    }
  | {
      kind: 'local_readonly';
      library_id: string;
      root_id: string;
      root_path: string;
    };

export type CreateSourceResult =
  | { created: boolean; grant: NextcloudDAVSource; binding?: never }
  | { created: boolean; binding: LocalReadonlySource; grant?: never };

export type SourcePermissions = {
  canBrowse: boolean;
  canCreate: boolean;
  canManageSelection: boolean;
  canMaterialize: boolean;
  canRevoke: boolean;
  canScan: boolean;
};

type SourcePermissionInput = {
  kind: SourceKind;
  membershipRole?: SourceMembershipRole;
  systemRole: SystemRole;
  connectorOwned?: boolean;
  runtimeAvailable?: boolean;
  state?: SourceBinding['state'];
};

// The UI mirrors the current server checks. Server-side authorization remains
// authoritative; connectorOwned is true only for a connector returned for the
// current session.
export function sourcePermissions({
  kind,
  membershipRole,
  systemRole,
  connectorOwned = false,
  runtimeAvailable = true,
  state = 'active'
}: SourcePermissionInput): SourcePermissions {
  const canContribute =
    membershipRole === 'owner' || membershipRole === 'manager' || membershipRole === 'contributor';
  const canManageSelection = membershipRole === 'owner' || membershipRole === 'manager';
  const localAdministrator =
    kind === 'local_readonly' &&
    systemRole === 'admin' &&
    (membershipRole === 'owner' || membershipRole === 'manager');
  const providerOwner = kind === 'local_readonly' || connectorOwned;
  const providerAvailable = kind === 'nextcloud_dav' || runtimeAvailable;

  return {
    canBrowse: state === 'active' && membershipRole !== undefined && providerOwner && providerAvailable,
    canCreate: kind === 'local_readonly' ? localAdministrator : canContribute,
    canManageSelection: canManageSelection && providerOwner && providerAvailable,
    canMaterialize: state === 'active' && canContribute && providerOwner && providerAvailable,
    canRevoke: kind === 'local_readonly' ? localAdministrator : connectorOwned,
    canScan: canContribute && providerOwner && providerAvailable
  };
}

export type SourceObject = {
  id: string;
  grant_id?: string;
  source_binding_id: string;
  library_id: string;
  external_id: string;
  identity_kind: 'fileid' | 'path' | 'local_statx';
  path: string;
  name: string;
  media_type?: string;
  etag?: string;
  content_length?: number;
  modified_at?: string;
  permissions?: string;
  state: 'active' | 'missing';
  materialization?: SourceMaterialization;
};

export type SourceMaterialization = {
  id: string;
  source_object_id: string;
  asset_id: string;
  library_id: string;
  job_id: string;
  request_revision: number;
  bytes: number;
  media_type: string;
  state: 'requested' | 'cached' | 'failed';
  blob_id?: string;
  revision_id?: string;
  inspection_job_id?: string;
  inspection_state?: 'queued' | 'running' | 'succeeded' | 'cancelled' | 'dead';
  failure_code?: string;
  created_at: string;
  updated_at: string;
  completed_at?: string;
};

export type SourceMaterializationResult = {
  materialization: SourceMaterialization;
  created: boolean;
  requeued: boolean;
};

// Preparation intentionally exposes aggregate counters only. Object IDs,
// paths, provider metadata, and the durable cursor remain server-side.
export type SourcePreparation = {
  id: string;
  scan_id: string;
  state: 'queued' | 'running' | 'enqueued' | 'cancelled' | 'failed';
  eligible_count: number;
  processed_count: number;
  enqueued_count: number;
  replayed_count: number;
  skipped_count: number;
  run_revision: number;
  created_at: string;
  updated_at: string;
  started_at?: string;
  completed_at?: string;
  failure_code?: string;
};

export type SourcePreparationResult = {
  preparation: SourcePreparation;
  created: boolean;
};

export type SourcePreparationStages = {
  preparation: SourcePreparation;
  projection_state: 'refreshing' | 'clean';
  queued: number;
  cached: number;
  inspecting: number;
  catalogue_ready: number;
  failed: number;
};

export type SourcePreparationStagesRequestOptions = Pick<RequestInit, 'signal'>;

// This is a deliberately identifier-free Timeline projection. It says nothing
// about a particular source, path, count, failure, or derivative; `limited`
// is used when a collaborator's source cannot safely be represented here.
export type SourceIntakeActivityState =
  | 'no_source'
  | 'discovery'
  | 'discovered_not_started'
  | 'caching'
  | 'inspecting'
  | 'partial_ready'
  | 'complete'
  | 'failed'
  | 'reauthorization_required'
  | 'limited';

export type SourceIntakeActivity = { state: SourceIntakeActivityState };

export async function getSourceIntakeActivity(
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<SourceIntakeActivity> {
  return requestJSON(fetcher, '/api/v1/source-intake-activity', { cache: 'no-store', signal });
}

export type SourceSelectionAction = 'include' | 'exclude';
export type SourceSelectionCaseMode = 'sensitive' | 'folded';
export type SourceSelectionMatcher = 'exact' | 'prefix' | 'glob' | 'regex';
export type SourceProcessingPurpose = 'embedding' | 'visual_analysis';
export type SourceSelectionScope = 'general' | SourceProcessingPurpose;
export type SourceSelectionRequestOptions = { purpose?: SourceProcessingPurpose; signal?: AbortSignal };

export type SourceSelectionActivationWork = {
  id: string;
  policy_id: string;
  state: 'queued' | 'running' | 'cleaning' | 'completed' | 'cancelled' | 'failed';
  checks_completed: number;
  passes: number;
  created_at: string;
  updated_at: string;
  failure_code?: string;
};

export type SourceSelectionRule = {
  action: SourceSelectionAction;
  matcher: SourceSelectionMatcher;
  pattern: string;
};

export type SourceSelectionPolicyRule = SourceSelectionRule & {
  ordinal: number;
};

export type SourceSelectionDefinition = {
  name: string;
  default_action: SourceSelectionAction;
  case_mode: SourceSelectionCaseMode;
  rules: SourceSelectionRule[];
};

// Decode only the editable proposal. The server remains the authority for
// canonical paths, matching semantics and activation of a saved version.
export function sourceSelectionDefinitionFromJSON(encoded: string): SourceSelectionDefinition {
  if (new TextEncoder().encode(encoded).length > 128 * 1024) throw new Error('The folder policy must be smaller than 128 KB.');
  const value: unknown = JSON.parse(encoded);
  if (typeof value !== 'object' || value === null || Array.isArray(value)) throw new Error('Expected a folder policy object.');
  const record = value as Record<string, unknown>;
  if (Object.keys(record).some((key) => !['name', 'default_action', 'case_mode', 'rules'].includes(key)) ||
      typeof record.name !== 'string' || !['include', 'exclude'].includes(String(record.default_action)) ||
      !['sensitive', 'folded'].includes(String(record.case_mode)) || !Array.isArray(record.rules) || record.rules.length > 128) throw new Error('The folder policy definition is invalid.');
  const rules = record.rules.map((value): SourceSelectionRule => {
    if (typeof value !== 'object' || value === null || Array.isArray(value)) throw new Error('Expected a folder rule object.');
    const rule = value as Record<string, unknown>;
    if (Object.keys(rule).some((key) => !['action', 'matcher', 'pattern'].includes(key)) ||
        !['include', 'exclude'].includes(String(rule.action)) || !['exact', 'prefix', 'glob', 'regex'].includes(String(rule.matcher)) || typeof rule.pattern !== 'string') throw new Error('The folder rule is invalid.');
    return { action: rule.action as SourceSelectionAction, matcher: rule.matcher as SourceSelectionMatcher, pattern: rule.pattern };
  });
  return { name: record.name, default_action: record.default_action as SourceSelectionAction, case_mode: record.case_mode as SourceSelectionCaseMode, rules };
}

export type SourceSelectionPolicy = {
  id: string;
  source_binding_id: string;
  version: number;
  name: string;
  default_action: SourceSelectionAction;
  case_mode: SourceSelectionCaseMode;
  digest: string;
  rules: SourceSelectionPolicyRule[];
  created_by: string;
  created_at: string;
};


export type SourceSelectionState = {
  grant_id?: string;
  source_binding_id: string;
  state: string;
  selection_generation: number;
  purpose?: SourceProcessingPurpose;
  active_policy: SourceSelectionPolicy | null;
  policies: SourceSelectionPolicy[];
  activated_at?: string;
  activation?: SourceSelectionActivationWork;
};

export type SourceSelectionDecision = {
  path: string;
  action: SourceSelectionAction;
  included: boolean;
  general_included?: boolean;
  purpose_included?: boolean;
  winning_rule?: SourceSelectionPolicyRule;
};

export type SourceSelectionEvaluation = {
  included: number;
  excluded: number;
  changed: number;
  hidden: number;
  reactivated: number;
  evaluated: number;
  truncated: boolean;
};

export type SourceSelectionInventorySample = {
  source_object_id?: string;
  decision: SourceSelectionDecision;
  previous_action?: SourceSelectionAction;
};

export type SourceSelectionPreviewInput =
  | { definition: SourceSelectionDefinition; policy_id?: never; samples: string[] }
  | { policy_id: string; definition?: never; samples: string[] };

export type SourceSelectionPreview = {
  policy_id?: string;
  definition: SourceSelectionDefinition;
  digest: string;
  caller_decisions: SourceSelectionDecision[];
  inventory_samples: SourceSelectionInventorySample[];
  evaluation: SourceSelectionEvaluation;
  inventory_total?: number;
  affected_runs?: number;
  affected_items?: number;
};

export type SourceSelectionActivationResult = {
  state: SourceSelectionState;
  activated: boolean;
  previous_policy_id?: string;
  evaluation?: SourceSelectionEvaluation;
  activation?: SourceSelectionActivationWork;
  affected_runs?: number;
  affected_items?: number;
};

export async function listSources(fetcher: Fetcher = fetch): Promise<{ sources: SourceBinding[] }> {
  return requestJSON(fetcher, '/api/v1/sources');
}

export async function createSource(
  input: CreateSourceInput,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<CreateSourceResult> {
  return requestJSON(fetcher, '/api/v1/sources', {
    ...mutation('POST', csrfToken),
    body: JSON.stringify(input)
  });
}

export async function listConfiguredLocalRoots(
  fetcher: Fetcher = fetch
): Promise<{ roots: LocalSourceRoot[] }> {
  const response = await requestJSON<{ roots: Array<LocalSourceRoot> }>(
    fetcher,
    '/api/v1/sources/local-roots'
  );
  // Do not retain future server fields such as a fingerprint. A root ID and a
  // display label are the entire browser-facing local-root contract.
  return { roots: response.roots.map(({ id, label }) => ({ id, label })) };
}

export async function browseConfiguredLocalDirectories(
  rootID: string,
  path: string,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  options: Pick<RequestInit, 'signal'> = {}
): Promise<ConfiguredLocalDirectoryListing> {
  const response = await requestJSON<ConfiguredLocalDirectoryListing>(
    fetcher,
    `/api/v1/sources/local-roots/${encodeURIComponent(rootID)}/directories`,
    {
      ...mutation('POST', csrfToken),
      body: JSON.stringify({ path }),
      signal: options.signal
    }
  );
  return normalizeConfiguredLocalDirectoryListing(response);
}

export async function continueConfiguredLocalDirectories(
  rootID: string,
  cursor: string,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  options: Pick<RequestInit, 'signal'> = {}
): Promise<ConfiguredLocalDirectoryListing> {
  const response = await requestJSON<ConfiguredLocalDirectoryListing>(
    fetcher,
    `/api/v1/sources/local-roots/${encodeURIComponent(rootID)}/directories`,
    {
      ...mutation('POST', csrfToken),
      body: JSON.stringify({ cursor }),
      signal: options.signal
    }
  );
  return normalizeConfiguredLocalDirectoryListing(response);
}

function normalizeConfiguredLocalDirectoryListing(
  response: ConfiguredLocalDirectoryListing
): ConfiguredLocalDirectoryListing {
  // Do not retain future server fields or any host-path metadata in browser
  // state. The picker needs only canonical relative paths and display names.
  return {
    path: response.path,
    directories: response.directories.map(({ name, path: directoryPath }) => ({
      name,
      path: directoryPath
    })),
    ...(response.next_cursor ? { next_cursor: response.next_cursor } : {}),
    ...(response.previous_cursor ? { previous_cursor: response.previous_cursor } : {})
  };
}

export async function browseNextcloudDirectories(
  connectorID: string,
  path: string,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  options: Pick<RequestInit, 'signal'> = {}
): Promise<NextcloudDirectoryListing> {
  const response = await requestJSON<NextcloudDirectoryListing>(
    fetcher,
    `/api/v1/connectors/nextcloud/${encodeURIComponent(connectorID)}/directories`,
    {
      ...mutation('POST', csrfToken),
      body: JSON.stringify({ path }),
      signal: options.signal
    }
  );
  // Do not retain future DAV response fields in the browser state. The picker
  // needs only canonical paths and immediate child names for navigation.
  return {
    path: response.path,
    directories: response.directories.map(({ name, path: directoryPath }) => ({
      name,
      path: directoryPath
    })),
    ...(response.next_cursor ? { next_cursor: response.next_cursor } : {}),
    ...(response.previous_cursor ? { previous_cursor: response.previous_cursor } : {})
  };
}

export async function continueNextcloudDirectories(
  connectorID: string,
  cursor: string,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  options: Pick<RequestInit, 'signal'> = {}
): Promise<NextcloudDirectoryListing> {
  const response = await requestJSON<NextcloudDirectoryListing>(
    fetcher,
    `/api/v1/connectors/nextcloud/${encodeURIComponent(connectorID)}/directories`,
    {
      ...mutation('POST', csrfToken),
      body: JSON.stringify({ cursor }),
      signal: options.signal
    }
  );
  return {
    path: response.path,
    directories: response.directories.map(({ name, path: directoryPath }) => ({
      name,
      path: directoryPath
    })),
    ...(response.next_cursor ? { next_cursor: response.next_cursor } : {}),
    ...(response.previous_cursor ? { previous_cursor: response.previous_cursor } : {})
  };
}

export async function scanSource(
  sourceID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<SourceScan> {
  return requestJSON(
    fetcher,
    `/api/v1/sources/${encodeURIComponent(sourceID)}/scan`,
    mutation('POST', csrfToken)
  );
}

export async function removeSource(
  sourceID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<void> {
  await requestJSON(
    fetcher,
    `/api/v1/sources/${encodeURIComponent(sourceID)}`,
    mutation('DELETE', csrfToken)
  );
}

export async function listSourceObjects(
  sourceID: string,
  limit = 100,
  fetcher: Fetcher = fetch
): Promise<{ objects: SourceObject[] }> {
  return requestJSON(
    fetcher,
    `/api/v1/sources/${encodeURIComponent(sourceID)}/objects?limit=${encodeURIComponent(limit)}`
  );
}

export async function listSourceMaterializations(
  sourceID: string,
  objectID: string,
  limit = 20,
  fetcher: Fetcher = fetch
): Promise<{ materializations: SourceMaterialization[] }> {
  return requestJSON(
    fetcher,
    `/api/v1/sources/${encodeURIComponent(sourceID)}/objects/${encodeURIComponent(objectID)}/materializations?limit=${encodeURIComponent(limit)}`
  );
}

export async function requestSourceMaterialization(
  sourceID: string,
  objectID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<SourceMaterializationResult> {
  return requestJSON(
    fetcher,
    `/api/v1/sources/${encodeURIComponent(sourceID)}/objects/${encodeURIComponent(objectID)}/materializations`,
    mutation('POST', csrfToken)
  );
}

export async function startSourcePreparation(
  sourceID: string,
  scanID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<SourcePreparationResult> {
  return requestJSON(
    fetcher,
    sourcePreparationURL(sourceID),
    {
      ...mutation('POST', csrfToken),
      body: JSON.stringify({ scan_id: scanID })
    }
  );
}

export async function getSourcePreparation(
  sourceID: string,
  preparationID: string,
  fetcher: Fetcher = fetch
): Promise<SourcePreparation> {
  return requestJSON(
    fetcher,
    `${sourcePreparationURL(sourceID)}/${encodeURIComponent(preparationID)}`
  );
}

export async function getLatestSourcePreparation(
  sourceID: string,
  fetcher: Fetcher = fetch
): Promise<SourcePreparation> {
  return requestJSON(fetcher, `${sourcePreparationURL(sourceID)}/latest`);
}

export async function getSourcePreparationStages(
  sourceID: string,
  preparationID: string,
  fetcher: Fetcher = fetch,
  options: SourcePreparationStagesRequestOptions = {}
): Promise<SourcePreparationStages> {
  return requestJSON(
    fetcher,
    `${sourcePreparationURL(sourceID)}/${encodeURIComponent(preparationID)}/stages`,
    { cache: 'no-store', signal: options.signal }
  );
}

export async function cancelSourcePreparation(
  sourceID: string,
  preparationID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<SourcePreparation> {
  return requestJSON(
    fetcher,
    `${sourcePreparationURL(sourceID)}/${encodeURIComponent(preparationID)}/cancel`,
    mutation('POST', csrfToken)
  );
}

export async function retrySourcePreparation(
  sourceID: string,
  preparationID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<SourcePreparation> {
  return requestJSON(
    fetcher,
    `${sourcePreparationURL(sourceID)}/${encodeURIComponent(preparationID)}/retry`,
    mutation('POST', csrfToken)
  );
}

export async function getSourceSelectionState(
  sourceID: string,
  fetcher: Fetcher = fetch,
  options: SourceSelectionRequestOptions = {}
): Promise<SourceSelectionState> {
  return requestJSON(fetcher, sourceSelectionURL(sourceID, options.purpose), { cache: 'no-store', signal: options.signal });
}

export async function createSourceSelectionPolicy(
  sourceID: string,
  definition: SourceSelectionDefinition,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  options: SourceSelectionRequestOptions = {}
): Promise<{ policy: SourceSelectionPolicy; created: boolean }> {
  return requestJSON(fetcher, sourceSelectionURL(sourceID, options.purpose), {
    ...mutation('POST', csrfToken),
    body: JSON.stringify({ definition }), signal: options.signal
  });
}

export async function previewSourceSelection(
  sourceID: string,
  input: SourceSelectionPreviewInput,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  options: SourceSelectionRequestOptions = {}
): Promise<SourceSelectionPreview> {
  return requestJSON(fetcher, `${sourceSelectionURL(sourceID, options.purpose)}/preview`, {
    ...mutation('POST', csrfToken),
    body: JSON.stringify(input), signal: options.signal
  });
}

export async function activateSourceSelectionPolicy(
  sourceID: string,
  policyID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch,
  options: SourceSelectionRequestOptions & { expectedGeneration?: number } = {}
): Promise<SourceSelectionActivationResult> {
  if (options.purpose && (!Number.isSafeInteger(options.expectedGeneration) || (options.expectedGeneration ?? -1) < 0)) {
    throw new Error('Refresh the processing rules before activation.');
  }
  return requestJSON(
    fetcher,
    options.purpose ? `${sourceSelectionURL(sourceID, options.purpose)}/activate` : `${sourceSelectionURL(sourceID)}/${encodeURIComponent(policyID)}/activate`,
    { ...mutation('POST', csrfToken), signal: options.signal,
      ...(options.purpose ? { body: JSON.stringify({ policy_id: policyID, expected_generation: options.expectedGeneration }) } : {}) }
  );
}

export async function followGeneralSourceSelection(sourceID: string, purpose: SourceProcessingPurpose, expectedGeneration: number, csrfToken: string, fetcher: Fetcher = fetch, options: Pick<RequestInit, 'signal'> = {}): Promise<SourceSelectionActivationResult> {
  if (!Number.isSafeInteger(expectedGeneration) || expectedGeneration < 0) throw new Error('Refresh the processing rules before activation.');
  return requestJSON(fetcher, `${sourceSelectionURL(sourceID, purpose)}/activate`, {
    ...mutation('POST', csrfToken), signal: options.signal,
    body: JSON.stringify({ follow_general: true, expected_generation: expectedGeneration })
  });
}

export async function cancelSourceSelectionActivation(sourceID: string, workID: string, csrfToken: string, fetcher: Fetcher = fetch, options: Pick<RequestInit, 'signal'> = {}): Promise<SourceSelectionState> {
  return requestJSON(fetcher, `${sourceSelectionURL(sourceID)}/activations/${encodeURIComponent(workID)}/cancel`, {
    ...mutation('POST', csrfToken), signal: options.signal
  });
}

function sourceSelectionURL(sourceID: string, purpose?: SourceProcessingPurpose) {
  if (purpose) return `/api/v1/sources/${encodeURIComponent(sourceID)}/processing/${purpose}/selection`;
  return `/api/v1/sources/${encodeURIComponent(sourceID)}/selection`;
}

function sourcePreparationURL(sourceID: string) {
  return `/api/v1/sources/${encodeURIComponent(sourceID)}/preparations`;
}

function mutation(method: string, csrfToken: string): RequestInit {
  return {
    method,
    headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken }
  };
}
