import { SvelteMap } from 'svelte/reactivity';
import type { Photo } from './api';
import { summaryOf, within, type Which } from './changes';
import type { PhotoList } from './list.svelte';

/** The photos of a list that somebody has chosen to do something with them. */
export class Chosen {
  private readonly list: PhotoList;
  /** The chosen ones, or the exceptions while everything is chosen, each with the `turn` in which somebody marked it. */
  private readonly marked = new SvelteMap<string, number>();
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

  /** The same for the photos in `which` now, also when somebody has chosen others or the list has others. */
  meant() {
    const which = this.which();
    const named = 'photos' in which;
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- It must not change any more.
    const then = new Set(named ? which.photos : this.marked.keys());
    return (id: string) => named === then.has(id);
  }

  mark(photos: Photo[], on: boolean) {
    this.turn += 1;
    for (const { id } of photos) {
      if (on === this.everything) this.marked.delete(id);
      else this.marked.set(id, this.turn);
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

  /** What lets go of the photos that are chosen now. Those that somebody chooses before it is called stay. */
  release() {
    const { turn, everything } = this;
    const exceptions = everything ? [...this.marked.keys()] : [];
    return () => {
      if (!this.everything) {
        for (const [id, since] of [...this.marked]) if (since <= turn) this.marked.delete(id);
        if (!this.count) this.clear();
      } else if (everything) {
        const since = exceptions.filter((id) => this.has(id));
        this.clear();
        for (const id of since) this.marked.set(id, this.turn);
      }
    };
  }

  /** After a change, some of them may not belong to this page any more. Nobody should go on with photos that they do not see. */
  async settle() {
    const { selection } = this.list.question;
    if (!selection || !this.count) return;
    const { turn } = this;
    const which = this.which();
    // Without an answer, they stay chosen.
    if ('photos' in which) {
      // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Nothing on the page looks at it.
      const here = new Set(await within(which.photos, selection).catch(() => which.photos));
      const gone = which.photos.filter((id) => !here.has(id));
      if (!gone.length) return;
      if (!this.everything) {
        // Whoever has marked one again since then has seen it again.
        for (const id of gone) if ((this.marked.get(id) ?? 0) <= turn) this.marked.delete(id);
      }
      else if (turn === this.turn) this.clear();
      if (!this.count) this.clear();
    } else {
      const { photos } = await summaryOf({ selection: which.selection }).catch(() => ({ photos: which.expected }));
      if (turn === this.turn && photos !== which.expected) this.clear();
    }
  }

  /** The chosen photos, as the server takes them. */
  which(): Which {
    if (!this.everything) return { photos: [...this.marked.keys()] };
    const { selection, sort } = this.list.question;
    // All of these are loaded. Without some of the best ones, the server would take the next best instead.
    if (sort === 'meaning') return { photos: this.known().map(({ id }) => id) };
    const all = [...(selection ? [selection] : []), ...(this.marked.size ? [{ not: { photos: [...this.marked.keys()] } }] : [])];
    return { selection: all.length === 1 ? all[0] : { all }, expected: this.count };
  }

  /** One of them, also if it is not loaded any more. */
  one(): string | undefined {
    return this.everything ? this.known()[0]?.id : [...this.marked.keys()][0];
  }

  /** Those of them that are loaded. */
  known(): Photo[] {
    return this.everything ? this.list.present.filter(({ id }) => this.has(id)) : [...this.marked.keys()].flatMap((id) => this.list.known(id) ?? []);
  }
}
