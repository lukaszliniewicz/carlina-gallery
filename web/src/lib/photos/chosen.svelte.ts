import { SvelteSet } from 'svelte/reactivity';
import type { Photo } from './api';
import type { Which } from './changes';
import type { PhotoList } from './list.svelte';

/** The photos of a list that somebody has chosen to do something with them. */
export class Chosen {
  private readonly list: PhotoList;
  /** The chosen ones, or the exceptions while everything is chosen. */
  private readonly marked = new SvelteSet<string>();
  /** Also the photos that are not loaded. */
  everything = $state(false);
  readonly count = $derived.by(() => (this.everything ? this.list.total - this.marked.size : this.marked.size));
  /** Where a stretch of photos begins. */
  private last?: Photo;

  constructor(list: PhotoList) {
    this.list = list;
  }

  has(id: string) {
    return this.everything !== this.marked.has(id);
  }

  mark(photos: Photo[], on: boolean) {
    for (const { id } of photos) {
      if (on === this.everything) this.marked.delete(id);
      else this.marked.add(id);
    }
    this.last = photos.at(-1);
    if (this.count <= 0) this.clear();
  }

  /** Marks a photo or takes the mark away. With `stretch`, marks everything from the last one to this one. */
  async pick(photo: Photo, stretch = false) {
    if (stretch && this.last && this.count) this.mark([...(await this.list.stretch(this.last, photo)), photo], true);
    else this.mark([photo], !this.has(photo.id));
  }

  all() {
    this.marked.clear();
    this.everything = true;
  }

  clear() {
    this.marked.clear();
    this.everything = false;
    this.last = undefined;
  }

  /** The chosen photos, as the server takes them. */
  which(): Which {
    if (!this.everything) return { photos: [...this.marked] };
    const { selection } = this.list.question;
    const all = [...(selection ? [selection] : []), ...(this.marked.size ? [{ not: { photos: [...this.marked] } }] : [])];
    return { selection: all.length === 1 ? all[0] : { all }, expected: this.count };
  }

  /** Those of them that are loaded. */
  known(): Photo[] {
    return this.everything ? this.list.present.filter(({ id }) => this.has(id)) : [...this.marked].flatMap((id) => this.list.known(id) ?? []);
  }
}
