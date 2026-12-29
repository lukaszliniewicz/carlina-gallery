import { endingOf } from '../photos/changes';
import { t } from '../text';
import type { Deed } from './api';

/** What has been done, in the words that a person reads after doing the same. */
export function sentence(deed: Deed): string {
  if (deed.about === 'setting') return t.programs.setting[deed.change.of](deed.change.name, deed.change.what);
  if (deed.about === 'person' && !deed.change.name) return t.programs.nameless;
  if (deed.about === 'folder') {
    const { what, name, to = '', new_name } = deed.change;
    if (what === 'renamed') return t.files.renamed(name, to);
    if (what === 'moved') return t.files.movedFolder(name, to, new_name);
    return what === 'created' ? t.files.created(name) : t.files.trashed(name);
  }
  if (deed.about !== 'photos') return t.programs.deed(deed.about, deed.change.what, deed.change.name);
  const { change, names } = deed;
  const photos = t.photos.count(deed.photos);
  if ('favourite' in change) return t.done.favourite(photos, change.favourite);
  if ('rating' in change) return t.done.stars(photos);
  if ('add_tags' in change || 'remove_tags' in change) return t.done.tags(photos);
  if ('add_to_album' in change) return t.done.album(photos, names[change.add_to_album] ?? t.actions.album);
  if ('remove_from_album' in change) return t.done.outOfAlbum(photos);
  if ('taken' in change) return t.done.date(photos);
  if ('location' in change) return t.done.place(photos);
  if ('caption' in change) return t.done.caption(photos);
  if ('text' in change) return t.done.text(photos);
  if ('landmarks' in change) return t.done.landmarks(photos);
  if ('move' in change) return t.done.move(photos, names[change.move.to] ?? t.picker.folder, 0);
  // The log has the name without its ending, which stays the same.
  if ('rename' in change) return t.done.rename(change.rename.name + endingOf(deed.sample[0]?.name ?? ''));
  return 'trash' in change ? t.done.trash(photos) : t.done.restore(photos);
}
