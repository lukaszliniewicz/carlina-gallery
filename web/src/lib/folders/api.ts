import { APIError } from '../auth';
import { ask } from '../request';

export type FolderName = { id: string; name: string };

/** What this person may do with the files in a folder. */
type Rights = {
  /** Make folders in it, and rename, move and delete it, unless it is a chosen one. */
  may_change?: boolean;
  /** Put photos into it. */
  may_receive?: boolean;
};

/** The number of photos has those in all folders below it as well. */
export type Subfolder = FolderName & { photos: number; /** Whether there are other folders in it. */ has_folders?: boolean };

/** The folder that somebody has chosen as a source of photos. */
export type SourceFolder = Subfolder & Rights & { library: string; kind: 'nextcloud' | 'server' };

export type Folder = FolderName & Rights & {
  library: string;
  /** The folders above, beginning with that of the source. */
  path: FolderName[];
  folders: Subfolder[];
  /** The photos directly in it. */
  photos: number;
  /** Where it belongs to, for somebody who may leave it out. */
  source?: string;
};

/** The photos in a folder and in all below it. */
export const allIn = (folder: Folder) => folder.folders.reduce((sum, { photos }) => sum + photos, folder.photos);

export const sourceFolders = async (signal?: AbortSignal) => (await ask<{ folders: SourceFolder[] }>('/api/v1/folders', { signal })).folders;

export const folderOf = (id: string, signal?: AbortSignal) => ask<Folder>(`/api/v1/folders/${encodeURIComponent(id)}`, { signal });

/** The folder after a change, and the entry of the log that leads back. */
type Changed = { folder: string; change: string };

export const createFolder = (inside: string, name: string) => ask<Changed>('/api/v1/folders', { method: 'POST', body: { in: inside, name } });

export const changeFolder = (id: string, to: { name: string } | { in: string }) =>
  ask<Changed>(`/api/v1/folders/${encodeURIComponent(id)}`, { method: 'PATCH', body: to });

/** What goes to the trash with a folder. `other_files` are not in the gallery. */
export type Contents = { photos: number; other_files: number; folders: number };

const trash = (id: string, body: object) => ask<{ change: string }>(`/api/v1/folders/${encodeURIComponent(id)}/trash`, { method: 'POST', body });

/** The folder only goes if this is still in it. */
export const trashFolder = (id: string, { photos, other_files }: Contents) => trash(id, { photos, other_files });

/** What is in the folder, if the error says that the person has to see it first. */
export const contentsIn = (error: unknown) => (error instanceof APIError && error.code === 'not_confirmed' ? (error.details as Contents) : undefined);

export async function contentsOf(id: string): Promise<Contents> {
  try {
    await trash(id, {});
  } catch (error) {
    const contents = contentsIn(error);
    if (contents) return contents;
    throw error;
  }
  throw new Error('The folder went to the trash without a question.');
}
