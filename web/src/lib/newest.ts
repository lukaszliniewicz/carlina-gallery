import type { BeforeNavigate } from '$app/navigation';
import { updated } from '$app/state';
import { uploads } from './uploads/uploads.svelte';

/**
 * After an update of the gallery, the next page comes from the server, because the pages that are open know only
 * the server as it was before. Uploads would not survive that, so they are finished first. A photo that opens above
 * a list is not another page: what is chosen in the list has to stay.
 */
export function newest(
  { from, to, shallow, willUnload }: Pick<BeforeNavigate, 'from' | 'to' | 'shallow' | 'willUnload'>,
  load = (address: string) => { location.href = address; }
) {
  if (!updated.current || shallow || willUnload || uploads.busy) return;
  if (to && to.url.pathname !== from?.url.pathname) load(to.url.href);
}
