import { t } from '../text';
import type { Deed } from './api';

/** What a program has done, in the words that a person reads after doing the same. */
export function sentence(deed: Deed): string {
  if (deed.about === 'setting') return t.programs.setting[deed.change.of](deed.change.name, deed.change.what);
  if (deed.about === 'person' && !deed.change.name) return t.programs.nameless;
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
  return 'trash' in change ? t.done.trash(photos) : t.done.restore(photos);
}
