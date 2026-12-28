import { requestJSON, type Fetcher } from './auth';
import { isRecord, isUUID } from './gallery';

export type FolderName = { id: string; name: string };

/** The number of photos has those in all folders below it as well. */
export type Subfolder = FolderName & { photos: number };

/** The folder that somebody has chosen as a source of photos. */
export type SourceFolder = Subfolder & { library: string; kind: 'nextcloud' | 'server' };

export type Folder = FolderName & {
  library: string;
  /** The folders above, beginning with that of the source. */
  path: FolderName[];
  folders: Subfolder[];
  /** The photos directly in it. */
  photos: number;
};

export async function getFolders(fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<SourceFolder[]> {
  const answer = await requestJSON(fetcher, '/api/v1/folders', { signal });
  if (!isRecord(answer) || !Array.isArray(answer.folders) || !answer.folders.every(isSourceFolder)) {
    throw new Error('The gallery returned an invalid list of folders.');
  }
  return answer.folders;
}

export async function getFolder(id: string, fetcher: Fetcher = fetch, signal?: AbortSignal): Promise<Folder> {
  const answer = await requestJSON(fetcher, `/api/v1/folders/${encodeURIComponent(id)}`, { signal });
  if (!isSubfolder(answer) || !isFolder(answer) || answer.id !== id) throw new Error('The gallery returned an invalid folder.');
  return answer;
}

// A folder may have any name that a file system allows.
const isFolderName = (value: unknown): value is FolderName =>
  isRecord(value) && isUUID(value.id) && typeof value.name === 'string' && value.name !== '';

const isSubfolder = (value: unknown): value is Subfolder =>
  isFolderName(value) && 'photos' in value && Number.isSafeInteger(value.photos) && Number(value.photos) >= 0;

const isSourceFolder = (value: unknown): value is SourceFolder =>
  isSubfolder(value) && 'library' in value && isUUID(value.library) && 'kind' in value && (value.kind === 'nextcloud' || value.kind === 'server');

const isFolder = (value: Subfolder): value is Folder =>
  'library' in value && isUUID(value.library) && 'path' in value && Array.isArray(value.path) && value.path.every(isFolderName) &&
  'folders' in value && Array.isArray(value.folders) && value.folders.every(isSubfolder);
