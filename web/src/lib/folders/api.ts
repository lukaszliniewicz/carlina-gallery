import { ask } from '../request';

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

export const sourceFolders = async (signal?: AbortSignal) => (await ask<{ folders: SourceFolder[] }>('/api/v1/folders', { signal })).folders;

export const folderOf = (id: string, signal?: AbortSignal) => ask<Folder>(`/api/v1/folders/${encodeURIComponent(id)}`, { signal });
