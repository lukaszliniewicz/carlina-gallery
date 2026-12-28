import { SvelteMap } from 'svelte/reactivity';
import type { ThumbnailSize } from './GalleryDisplayControls.svelte';

/** A finished picture of a photo: always the whole photo, as a JPEG. */
export type Preview = { id: string; width: number; height: number };

export type Previews = {
  /** 360 pixels on the shorter side. */
  small?: Preview;
  /** 768 pixels on the longer side. */
  medium?: Preview;
  /** 2,560 pixels on the longer side, made when somebody opens the photo. */
  large?: Preview;
  /** The server gave up on this photo, for example because the file is damaged. */
  failed?: boolean;
};

export type PreviewedPhoto = { asset_id: string; revision_id: string; previews: Previews };

/** `card` needs any picture, `viewer` the large one, and `next` the large one after everybody else's. */
export type PreviewNeed = 'card' | 'viewer' | 'next';

const SIZES = ['small', 'medium', 'large'] as const;
type Size = (typeof SIZES)[number];

const PHOTOS_PER_REQUEST = 100;
const FIRST_WAIT = 600;
const LONGEST_WAIT = 5_000;
const REPLACEMENTS_PER_PHOTO = 3;

export function previewURL(preview: Preview): string {
  return `/api/v1/previews/${encodeURIComponent(preview.id)}`;
}

/** The pictures that suit a place on the page, smallest first, so that the browser can pick by screen and width. */
export function pictureChoices(previews: Previews, need: PreviewNeed): Preview[] {
  const { small, medium, large } = previews;
  // Long and narrow photos have a small picture that is larger than the medium one.
  const useful = small && medium && medium.width <= small.width ? undefined : medium;
  const suitable = need === 'card' ? [small, useful] : [medium, large];
  const found = suitable.filter((preview) => preview !== undefined);
  const other = small ?? medium ?? large;
  return found.length || !other ? found : [other];
}

type Want = { photo: PreviewedPhoto; need: PreviewNeed };

/**
 * Knows the pictures of the photos on screen, whichever view shows them, and asks the server for missing ones: many
 * photos in one request, repeated until they are ready.
 */
export class PreviewStore {
  private made = new SvelteMap<string, Previews>();
  // Only the finished pictures concern the page. What is wanted and how often a picture was replaced do not.
  /* eslint-disable svelte/prefer-svelte-reactivity */
  private wants = new Set<Want>();
  private replaced = new Map<string, number>();
  private lost = new Set<string>();
  /* eslint-enable svelte/prefer-svelte-reactivity */
  private csrfToken = '';
  private timer?: ReturnType<typeof setTimeout>;
  private wait = FIRST_WAIT;
  private asking = false;

  /** Starts after signing in. An empty token stops everything and forgets what was seen. */
  signedIn(csrfToken: string) {
    if (csrfToken === this.csrfToken) return;
    this.csrfToken = csrfToken;
    if (csrfToken) this.askSoon();
    else {
      clearTimeout(this.timer);
      this.made.clear();
      this.replaced.clear();
      this.lost.clear();
    }
  }

  of(photo: PreviewedPhoto): Previews {
    const known = this.made.get(photo.revision_id);
    // A list that was loaded after a failure can have pictures that were made since then.
    const isNew = (size: Size) => photo.previews[size] && photo.previews[size].id !== known?.[size]?.id && !this.lost.has(photo.previews[size].id);
    if (!known) return photo.previews;
    if (!known.failed || !SIZES.some(isNew)) return known;
    const found: Previews = { ...photo.previews };
    for (const size of SIZES) if (found[size] && this.lost.has(found[size].id)) delete found[size];
    return found;
  }

  /** Asks for a photo until its picture is there. The returned function ends the interest. */
  want(photo: PreviewedPhoto, need: PreviewNeed): () => void {
    const want = { photo, need };
    this.wants.add(want);
    this.wait = FIRST_WAIT;
    this.askSoon();
    return () => this.wants.delete(want);
  }

  /** A picture could not be loaded. The server makes it again when its file is gone. */
  broken(photo: PreviewedPhoto, preview: Preview) {
    const known = this.of(photo);
    const kept: Previews = { ...known };
    for (const size of SIZES) if (known[size]?.id === preview.id) delete kept[size];
    this.lost.add(preview.id);
    const times = (this.replaced.get(photo.revision_id) ?? 0) + 1;
    this.replaced.set(photo.revision_id, times);
    if (times > REPLACEMENTS_PER_PHOTO) kept.failed = true;
    this.made.set(photo.revision_id, kept);
    this.wait = FIRST_WAIT;
    this.askSoon();
  }

  private isOpen({ photo, need }: Want): boolean {
    const known = this.of(photo);
    if (known.failed) return false;
    return need === 'card' ? !known.small && !known.medium : !known.large;
  }

  private askSoon(delay = 50) {
    clearTimeout(this.timer);
    this.timer = setTimeout(() => void this.ask(), delay);
  }

  private async ask() {
    if (this.asking || !this.csrfToken) return;
    const open = [...this.wants].filter((want) => this.isOpen(want));
    if (!open.length) return;
    if (document.visibilityState === 'hidden') return this.askSoon(LONGEST_WAIT);
    this.asking = true;
    const token = this.csrfToken;
    try {
      for (const need of ['card', 'viewer', 'next'] as const) {
        const wanted = open.filter((want) => want.need === need);
        // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Only removes repeated photos.
        const photos = [...new Map(wanted.map(({ photo }) => [photo.asset_id, photo])).values()].slice(0, PHOTOS_PER_REQUEST);
        // The others are first next time, in case the server has no answer for some of these.
        for (const want of wanted) if (photos.includes(want.photo) && this.wants.delete(want)) this.wants.add(want);
        if (photos.length) await this.request(photos, need, token);
      }
    } catch {
      // The next round tries again, later each time.
    } finally {
      this.asking = false;
      this.askSoon(this.wait);
      this.wait = Math.min(this.wait * 1.5, LONGEST_WAIT);
    }
  }

  private async request(photos: PreviewedPhoto[], need: PreviewNeed, csrfToken: string) {
    const response = await fetch('/api/v1/previews/requests', {
      method: 'POST',
      headers: { Accept: 'application/json', 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken },
      body: JSON.stringify({ asset_ids: photos.map((photo) => photo.asset_id), large: need !== 'card', next: need === 'next' })
    });
    if (!response.ok) throw new Error(`previews: ${response.status}`);
    const answer = (await response.json()) as { photos: PreviewedPhoto[] };
    if (csrfToken !== this.csrfToken) return;
    for (const photo of answer.photos) this.made.set(photo.revision_id, photo.previews);
  }
}

export const previewStore = new PreviewStore();

/** How wide a card is, by layout and chosen size, for the browser's choice between the pictures. */
export function cardSizes(layout: 'mosaic' | 'grid', thumbnailSize: ThumbnailSize): string {
  const columns =
    layout === 'grid'
      ? { compact: [3, 4, 5, 6], comfortable: [3, 3, 4, 5], spacious: [2, 2, 3, 4] }
      : { compact: [3, 3, 4, 5], comfortable: [2, 2, 3, 4], spacious: [2, 2, 3, 3] };
  const [narrow, medium, wide, desktop] = columns[thumbnailSize].map((count) => `${Math.round(100 / count)}vw`);
  return `auto, (max-width: 620px) ${narrow}, (max-width: 850px) ${medium}, (max-width: 1180px) ${wide}, ${desktop}`;
}
