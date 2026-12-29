import type { SourceBinding } from './sources';
import { locale, t } from './text';

/** When something happened, for a sentence. The day is missing when it was today. */
export function momentOf(value: string) {
  const date = new Date(value);
  const now = new Date();
  const time = date.toLocaleTimeString(locale, { hour: '2-digit', minute: '2-digit' });
  if (date.toDateString() === now.toDateString()) return { time };
  const year = date.getFullYear() === now.getFullYear() ? undefined : 'numeric';
  return { time, day: date.toLocaleDateString(locale, { day: 'numeric', month: 'long', year }) };
}

/** The name that people know a folder by, and where it is. */
export function describeSource(source: SourceBinding) {
  const path = source.root_path.replace(/^\//, '');
  return source.kind === 'local_readonly'
    ? { name: path || source.root_label || t.sources.folder, place: t.sources.onServer(path ? source.root_label : undefined) }
    : { name: path || t.sources.allFiles, place: t.sources.inNextcloud(source.connector_display_name || source.connector_login_name || '') };
}
