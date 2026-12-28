import { SvelteMap } from 'svelte/reactivity';
import { months, photosOfMonth, undated, type Month, type Photo, type Question } from './api';

/** One or several months that are loaded and laid out together, so that months with few photos do not leave gaps. */
export type Block = Omit<Month, 'month'> & { key: string; months: Month[] };

const enoughPhotos = 40;
const mostMonths = 12;

/** Begins with the oldest month, so that new photos leave the blocks of earlier years as they are. */
export function blocksOf(months: Month[]): Block[] {
  const blocks: Block[] = [];
  for (const month of months.toReversed()) {
    const last = blocks.at(-1);
    if (last && last.key !== undated && last.photos < enoughPhotos && last.months.length < mostMonths) {
      blocks[blocks.length - 1] = {
        key: last.key,
        months: [month, ...last.months],
        photos: last.photos + month.photos,
        days: last.days + month.days,
        width: last.width + month.width
      };
    } else blocks.push({ ...month, key: month.month, months: [month] });
  }
  return blocks.reverse();
}

/** All photos that belong to a question. The numbers of all months come first, and the photos when they are wanted. */
export class PhotoList {
  readonly question: Question;
  /** Nothing until the first answer. */
  months = $state.raw<Month[]>();
  /** The last question got no answer. */
  problem = $state(false);
  readonly blocks = $derived(blocksOf(this.months ?? []));
  readonly total = $derived((this.months ?? []).reduce((total, { photos }) => total + photos, 0));

  private loaded = new SvelteMap<string, Photo[]>();
  // What is under way does not concern the page.
  /* eslint-disable svelte/prefer-svelte-reactivity */
  private loading = new Map<string, AbortController>();
  private joined = new Map<string, { parts: Photo[][]; photos: Photo[] }>();
  /* eslint-enable svelte/prefer-svelte-reactivity */
  private wanted: string[] = [];
  private again?: ReturnType<typeof setTimeout>;

  constructor(question: Question) {
    this.question = question;
  }

  /** Asks what there is, for the first time or again. Months that have changed are loaded anew if they were loaded. */
  async refresh() {
    try {
      const now = await months(this.question);
      const known = (this.months ?? []).map((month) => JSON.stringify(month));
      const changed = now.filter((month) => this.loaded.has(month.month) && !known.includes(JSON.stringify(month)));
      for (const month of [...this.loaded.keys()]) if (!now.some((other) => other.month === month)) this.loaded.delete(month);
      if (JSON.stringify(now) !== JSON.stringify(this.months)) this.months = now;
      this.problem = false;
      await Promise.all(changed.map(({ month }) => this.load(month)));
    } catch {
      this.problem = true;
    }
  }

  /** The photos of a block, as soon as all its months are there. */
  photosOf({ key, months }: Block): Photo[] | undefined {
    const parts: Photo[][] = [];
    for (const { month } of months) {
      const photos = this.loaded.get(month);
      if (!photos) return undefined;
      parts.push(photos);
    }
    const before = this.joined.get(key);
    if (before && before.parts.length === parts.length && before.parts.every((part, index) => part === parts[index])) return before.photos;
    const photos = parts.length === 1 ? parts[0] : parts.flat();
    this.joined.set(key, { parts, photos });
    return photos;
  }

  /** Loads these blocks, the first ones first, and gives up what is not wanted any more. */
  want(blocks: Block[]) {
    this.wanted = blocks.flatMap(({ months }) => months.map(({ month }) => month));
    for (const [month, under] of this.loading) if (!this.wanted.includes(month)) under.abort();
    for (const month of this.wanted) if (!this.loaded.has(month) && !this.loading.has(month)) void this.load(month);
  }

  /** Stops everything. The list is not needed any more. */
  close() {
    this.want([]);
    clearTimeout(this.again);
  }

  private async load(month: string) {
    this.loading.get(month)?.abort();
    const under = new AbortController();
    this.loading.set(month, under);
    try {
      this.loaded.set(month, await photosOfMonth(this.question, month, under.signal));
      this.problem = false;
    } catch {
      if (under.signal.aborted) return;
      this.problem = true;
      clearTimeout(this.again);
      this.again = setTimeout(() => this.wantAgain(), 5000);
    } finally {
      if (this.loading.get(month) === under) this.loading.delete(month);
    }
  }

  private wantAgain() {
    for (const month of this.wanted) if (!this.loaded.has(month) && !this.loading.has(month)) void this.load(month);
  }
}
