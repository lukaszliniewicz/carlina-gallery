import type { SourceBinding } from './sources';

type Text = (count: number) => string;

const many = (one: string, other: string): Text => (count) => (count === 1 ? one : `${count.toLocaleString('en-GB')} ${other}`);

export const photos = many('One photo', 'photos');

export function moment(value: string) {
  const date = new Date(value);
  const time = date.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit' });
  if (date.toDateString() === new Date().toDateString()) return `today at ${time}`;
  const day = date.toLocaleDateString('en-GB', { day: 'numeric', month: 'long', ...(date.getFullYear() === new Date().getFullYear() ? {} : { year: 'numeric' }) });
  return `on ${day} at ${time}`;
}

/** The name that people know a folder by, and where it is. */
export function describeSource(source: SourceBinding) {
  const path = source.root_path.replace(/^\//, '');
  if (source.kind === 'local_readonly') {
    return { name: path || source.root_label || 'Folder', place: `This server${path && source.root_label ? `, ${source.root_label}` : ''}` };
  }
  return { name: path || 'All files', place: `Nextcloud, ${source.connector_display_name || source.connector_login_name}` };
}

const unavailable: Record<string, string> = {
  not_reachable: 'It does not answer.',
  not_found: 'The folder does not exist any more.',
  not_permitted: 'Carlina may not read the folder.',
  folder_empty: 'The folder is empty. Perhaps a drive is not connected.',
  other_folder: 'Something else is in its place. Perhaps another drive is connected.',
  password_refused: 'Nextcloud does not accept the password any more. Connect the account again.',
  nextcloud_off: 'An administrator has switched Nextcloud off.',
  not_offered: 'The folder is no longer available to Carlina on this server.'
};

export const whyUnavailable = (reason: string) => unavailable[reason] ?? 'It cannot be read.';

const failures: Record<string, string> = {
  not_found: 'The file was not found.',
  not_permitted: 'Carlina may not read the file.',
  changed: 'The file changed again and again.',
  unreadable: 'The file could not be read.',
  broken: 'The file is damaged, or of an unusual kind.'
};

export const whyFailed = (reason: string) => failures[reason] ?? 'The file could not be read.';

const skipped: Record<string, Text> = {
  empty: many('One empty file', 'empty files'),
  link: many('One link to another place', 'links to other places'),
  name: many('One name that is too long or cannot be read', 'names that are too long or cannot be read'),
  not_found: many('One folder that Nextcloud lists but does not find', 'folders that Nextcloud lists but does not find'),
  not_permitted: many('One file or folder that Carlina may not read', 'files or folders that Carlina may not read'),
  other_drive: many('One folder on another drive. Add it as a folder of its own.', 'folders on other drives. Add them as folders of their own.'),
  special_file: many('One system file', 'system files'),
  storage_away: many('One external storage that is not connected', 'external storages that are not connected'),
  too_large: many('One photo above the size limit', 'photos above the size limit'),
  unreadable: many('One file or folder that cannot be read', 'files or folders that cannot be read'),
  unsupported: many('One file that is no photo, or of a kind that Carlina does not know', 'files that are no photos, or of a kind that Carlina does not know, such as videos')
};

export const whatIsSkipped = (reason: string, count: number) => (skipped[reason] ?? many('One other file', 'other files'))(count);
