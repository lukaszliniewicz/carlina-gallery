import { requestJSON, type Fetcher, type Membership, type SystemRole } from './auth';

export type SourceKind = 'nextcloud_dav' | 'local_readonly';
export type SourceMembershipRole = Membership['role'];

/** What is going on with a source. The reasons are short codes. */
export type SourceStatus = {
  checking?: { folders_left: number };
  checked_at?: string;
  /** How long a change by others can go unnoticed. It is 0 if the system tells the gallery. */
  changes_after_seconds?: number;
  unavailable?: { since: string; reason: string };
  /** The account of whoever added it is switched off. */
  paused?: boolean;
  photos: number;
  waiting: number;
  failed: number;
  /** Only for the owner of the source. */
  skipped?: { reason: string; count: number; examples: string[] }[];
};

type SourceBindingBase = {
  id: string;
  source_binding_id: string;
  library_id: string;
  library_key: string;
  library_name: string;
  state: 'active' | 'revoked';
  status: SourceStatus;
  /** Added by the signed-in person. Only they see names of files that were left out or failed. */
  yours: boolean;
  /** From the top of the Nextcloud account, or from the folder that the operator offers. */
  root_path: string;
  revision: number;
  authority_revision: number;
  created_at: string;
  updated_at: string;
};

export type NextcloudDAVSource = SourceBindingBase & {
  kind: 'nextcloud_dav';
  connector_account_id: string;
  connector_display_name: string;
  connector_login_name: string;
  root_reference: string;
  /** Where the gallery finds the same files on this server. Only for those who may change that. */
  disk_copy?: { root_label: string; path: string };
};

export type LocalReadonlySource = SourceBindingBase & {
  kind: 'local_readonly';
  root_reference: string;
  root_label?: string;
  /** The gallery may put photos into it and move them to the trash. */
  may_change?: boolean;
  /** The names of other libraries that show photos from this folder. */
  also_in?: string[];
  /** Nextcloud shows the same folder and hears of changes. */
  nextcloud_folder?: { connector_account_id: string; account: string; path: string; worked_at?: string; problem?: string };
};

export type SourceBinding = NextcloudDAVSource | LocalReadonlySource;


export type LocalSourceRoot = {
  id: string;
  label: string;
};

/** Folders below one folder. A long list comes in parts, and `next_cursor` leads to the next one. */
export type FolderList = {
  path: string;
  directories: { name: string; path: string }[];
  next_cursor?: string;
};

/** Where folders are looked up: in a connected Nextcloud account, or in a folder that this server offers. */
export type FolderOrigin = { account: string } | { server: string };

export type CreateSourceInput =
  | {
      kind: 'nextcloud_dav';
      connector_account_id: string;
      library_id: string;
      root_path: string;
      /** What of it comes in. Without this, everything does. */
      selection?: SourceSelectionDefinition;
    }
  | {
      kind: 'local_readonly';
      library_id: string;
      root_id: string;
      root_path: string;
      selection?: SourceSelectionDefinition;
    };

export type CreateSourceResult =
  | { created: boolean; grant: NextcloudDAVSource; binding?: never }
  | { created: boolean; binding: LocalReadonlySource; grant?: never };

export type SourcePermissions = {
  canManageSelection: boolean;
  canRevoke: boolean;
  canScan: boolean;
  /** Read a folder from Nextcloud from the disk of the server */
  canUseDisk: boolean;
};

type SourcePermissionInput = {
  kind: SourceKind;
  membershipRole?: SourceMembershipRole;
  systemRole: SystemRole;
  connectorOwned?: boolean;
};

// The UI mirrors the current server checks. Server-side authorization remains
// authoritative; connectorOwned is true only for a connector returned for the
// current session.
export function sourcePermissions({
  kind,
  membershipRole,
  systemRole,
  connectorOwned = false
}: SourcePermissionInput): SourcePermissions {
  const canContribute =
    membershipRole === 'owner' || membershipRole === 'manager' || membershipRole === 'contributor';
  const canManageSelection = membershipRole === 'owner' || membershipRole === 'manager';
  // Only an administrator may look into the folders of the server.
  const mayUseServer = systemRole === 'admin' && canManageSelection;
  const localAdministrator = kind === 'local_readonly' && mayUseServer;
  const providerOwner = kind === 'local_readonly' || connectorOwned;

  return {
    canManageSelection: kind === 'local_readonly' ? localAdministrator : canManageSelection && providerOwner,
    canRevoke: kind === 'local_readonly' ? localAdministrator : connectorOwned,
    canScan: canContribute && providerOwner,
    canUseDisk: kind === 'nextcloud_dav' && mayUseServer
  };
}

/** A file whose present content could not be imported. The reason is a short code. */
export type FailedPhoto = { id: string; name: string; path: string; reason: string; failed_at: string };

export type SourceSelectionAction = 'include' | 'exclude';
export type SourceSelectionCaseMode = 'sensitive' | 'folded';
export type SourceSelectionMatcher = 'exact' | 'prefix' | 'glob' | 'regex';
export type SourceProcessingPurpose = 'embedding' | 'visual_analysis';
export type SourceSelectionRequestOptions = { purpose?: SourceProcessingPurpose; signal?: AbortSignal };

export type SourceSelectionActivationWork = {
  id: string;
  policy_id: string;
  state: 'queued' | 'running' | 'completed' | 'cancelled' | 'failed';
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
};

/** A file for which other rules would decide differently. `photo` is there if it has been imported. */
export type SourceSelectionExample = { photo?: string; path: string };

export type SourceSelectionPreviewInput =
  | { definition: SourceSelectionDefinition; policy_id?: never; samples: string[] }
  | { policy_id: string; definition?: never; samples: string[] };

export type SourceSelectionPreview = {
  policy_id?: string;
  definition: SourceSelectionDefinition;
  digest: string;
  caller_decisions: SourceSelectionDecision[];
  evaluation: SourceSelectionEvaluation;
  leaving: SourceSelectionExample[];
  coming: SourceSelectionExample[];
};

export type SourceSelectionActivationResult = {
  state: SourceSelectionState;
  activated: boolean;
  previous_policy_id?: string;
  evaluation?: SourceSelectionEvaluation;
  activation?: SourceSelectionActivationWork;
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

export async function listFolders(
  origin: FolderOrigin,
  from: { path: string } | { cursor: string },
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<FolderList> {
  const place = 'account' in origin
    ? `connectors/nextcloud/${encodeURIComponent(origin.account)}`
    : `sources/local-roots/${encodeURIComponent(origin.server)}`;
  return requestJSON(fetcher, `/api/v1/${place}/directories`, {
    ...mutation('POST', csrfToken),
    body: JSON.stringify(from)
  });
}

export async function scanSource(
  sourceID: string,
  csrfToken: string,
  fetcher: Fetcher = fetch
): Promise<void> {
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

/** Before the gallery begins, it tries in the folder whether it can. */
export async function setMayChange(sourceID: string, mayChange: boolean, csrfToken: string, fetcher: Fetcher = fetch): Promise<LocalReadonlySource> {
  return requestJSON(fetcher, `/api/v1/sources/${encodeURIComponent(sourceID)}`, {
    ...mutation('PATCH', csrfToken), body: JSON.stringify({ may_change: mayChange })
  });
}

/** The gallery compares some files first, so that it is the same folder. */
export async function setNextcloudFolder(sourceID: string, account: string, path: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<LocalReadonlySource> {
  return requestJSON(fetcher, `/api/v1/sources/${encodeURIComponent(sourceID)}/nextcloud-folder`, {
    ...mutation('PUT', csrfToken), body: JSON.stringify({ connector_account_id: account, path })
  });
}

export async function forgetNextcloudFolder(sourceID: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<void> {
  return requestJSON(fetcher, `/api/v1/sources/${encodeURIComponent(sourceID)}/nextcloud-folder`, mutation('DELETE', csrfToken));
}

export type Comparison = { looked_at: number; same: number; missing: number; different: number };

const onDisk = (sourceID: string, what: 'disk-copy' | 'change-over') => `/api/v1/sources/${encodeURIComponent(sourceID)}/${what}`;

/** Compares a folder from Nextcloud with one on the disk of the server. Nothing changes. */
export async function compareWithDisk(sourceID: string, root: string, path: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<Comparison> {
  return requestJSON(fetcher, onDisk(sourceID, 'disk-copy'), { ...mutation('PUT', csrfToken), body: JSON.stringify({ root_id: root, path, only_look: true }) });
}

/** Reads the originals of a folder from Nextcloud from the disk from now on. Everything else still goes through Nextcloud. */
export async function useDiskCopy(sourceID: string, root: string, path: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<NextcloudDAVSource> {
  return requestJSON(fetcher, onDisk(sourceID, 'disk-copy'), { ...mutation('PUT', csrfToken), body: JSON.stringify({ root_id: root, path }) });
}

export async function forgetDiskCopy(sourceID: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<NextcloudDAVSource> {
  return requestJSON(fetcher, onDisk(sourceID, 'disk-copy'), mutation('DELETE', csrfToken));
}

/** Makes a folder from Nextcloud one on the disk of the server, with the same photos. There is no way back. */
export async function changeOver(sourceID: string, root: string, path: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<LocalReadonlySource> {
  return requestJSON(fetcher, onDisk(sourceID, 'change-over'), { ...mutation('POST', csrfToken), body: JSON.stringify({ root_id: root, path }) });
}

/** The last ones first. Only the owner of a source may see them. */
export async function listFailedPhotos(sourceID: string, fetcher: Fetcher = fetch): Promise<{ failed: FailedPhoto[] }> {
  return requestJSON(fetcher, `/api/v1/sources/${encodeURIComponent(sourceID)}/failed`);
}

export async function retryFailedPhotos(sourceID: string, csrfToken: string, fetcher: Fetcher = fetch): Promise<void> {
  await requestJSON(fetcher, `/api/v1/sources/${encodeURIComponent(sourceID)}/retry`, mutation('POST', csrfToken));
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

function mutation(method: string, csrfToken: string): RequestInit {
  return {
    method,
    headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken }
  };
}
