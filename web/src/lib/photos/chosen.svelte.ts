import { SvelteSet } from 'svelte/reactivity';
import type { Photo } from './api';
import { summaryOf, type Which } from './changes';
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
  /** Counts what somebody has chosen, so that a stretch that has to be loaded first does not come too late. */
  private turn = 0;

  constructor(list: PhotoList) {
    this.list = list;
  }

  has(id: string) {
    return this.everything !== this.marked.has(id);
  }

  /** The same for the photos that are chosen now, also when somebody has chosen others. */
  meant() {
    const { everything, marked } = this;
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- It must not change any more.
    const then = new Set(marked);
    return (id: string) => everything !== then.has(id);
  }

  mark(photos: Photo[], on: boolean) {
    this.turn += 1;
    for (const { id } of photos) {
      if (on === this.everything) this.marked.delete(id);
      else this.marked.add(id);
    }
    this.last = photos.at(-1);
    if (this.count <= 0) this.clear();
  }

  /** Marks a photo or takes the mark away. With `stretch`, marks everything from the last one to this one. */
  async pick(photo: Photo, stretch = false) {
    if (!stretch || !this.last || !this.count) return this.mark([photo], !this.has(photo.id));
    const turn = (this.turn += 1);
    const photos = await this.list.stretch(this.last, photo);
    if (turn === this.turn) this.mark([...photos, photo], true);
  }

  all() {
    this.turn += 1;
    this.marked.clear();
    this.everything = true;
  }

  clear() {
    this.turn += 1;
    this.marked.clear();
    this.everything = false;
    this.last = undefined;
  }

  /** After a change, some of them may not belong to this page any more. Nobody should go on with photos that they do not see. */
  async settle() {
    const { selection } = this.list.question;
    if (!selection || !this.count) return;
    const { turn } = this;
    const which = this.which();
    const [here, before] = 'photos' in which ? [{ all: [selection, { photos: which.photos }] }, which.photos.length] : [which.selection, which.expected];
    const photos = await summaryOf({ selection: here }).then((found) => found.photos, () => before);
    if (turn !== this.turn || photos === before) return;
    if (this.everything) return this.clear();
    await this.list.refresh(this.list.monthsWith((id) => this.marked.has(id)));
    if (turn !== this.turn) return;
    for (const id of [...this.marked]) if (!this.list.known(id)) this.marked.delete(id);
    if (!this.marked.size) this.clear();
  }

  /** The chosen photos, as the server takes them. */
  which(): Which {
    if (!this.everything) return { photos: [...this.marked] };
    const { selection, sort } = this.list.question;
    // All of these are loaded. Without some of the best ones, the server would take the next best instead.
    if (sort === 'meaning') return { photos: this.known().map(({ id }) => id) };
    const all = [...(selection ? [selection] : []), ...(this.marked.size ? [{ not: { photos: [...this.marked] } }] : [])];
    return { selection: all.length === 1 ? all[0] : { all }, expected: this.count };
  }

  /** One of them, also if it is not loaded any more. */
  one(): string | undefined {
    return this.everything ? this.known()[0]?.id : [...this.marked][0];
  }

  /** Those of them that are loaded. */
  known(): Photo[] {
    return this.everything ? this.list.present.filter(({ id }) => this.has(id)) : [...this.marked].flatMap((id) => this.list.known(id) ?? []);
  }
}
