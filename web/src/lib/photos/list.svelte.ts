import { SvelteMap } from 'svelte/reactivity';
import { APIError } from '../auth';
import { bestPhotos, dayOf, fitting, monthOf, months, photosOfMonth, undated, type Month, type Photo, type Question } from './api';
import { applied, type Change } from './changes';
import { proportion } from './wall';

/** One or several months that are loaded and laid out together, so that months with few photos do not leave gaps. */
export type Block = Omit<Month, 'month'> & { key: string; months: Month[] };

const enoughPhotos = 40;
const mostMonths = 12;

/** Search by meaning needs a model, which can be away while everything else works. */
const why = (error: unknown) => (error instanceof APIError && error.code === 'search_unavailable' ? 'meaning' : 'load');

/** Begins with the oldest month, so that new photos leave the blocks of earlier years as they are. */
export function blocksOf(months: Month[], oldestFirst = false): Block[] {
  if (oldestFirst) return blocksOf(months.toReversed()).reverse().map((block) => ({ ...block, months: block.months.toReversed() }));
  const blocks: Block[] = [];
  for (const month of months.toReversed()) {
    const last = blocks.at(-1);
    if (last && last.key !== undated && month.month !== undated && last.photos < enoughPhotos && last.months.length < mostMonths) {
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

/** What a model has said about photos: how likely each is what somebody means, by its version, and from where on it fits. */
export type Looked = { model: string; numbers: ReadonlyMap<string, number>; fits: number };

// Which lists are open does not concern the page.
// eslint-disable-next-line svelte/prefer-svelte-reactivity
const lists = new Set<PhotoList>();

/** The way back may be taken on another page than the one where something was changed. */
export const refreshLists = (months?: string[]) => Promise.all([...lists].map((list) => list.refresh(months)));

/** All photos that belong to a question. The numbers of all months come first, and the photos when they are wanted. */
export class PhotoList {
  question = $state.raw<Question>({});
  /** The question with the order that somebody wants now. It becomes the one above together with its photos. */
  private wished: Question;
  /** Nothing until the first answer. */
  months = $state.raw<Month[]>();
  /** The last question got no answer. */
  problem = $state<'' | 'load' | 'meaning'>('');
  /** Photos that search by meaning does not know yet. */
  unprepared = $state(0);
  readonly blocks = $derived.by(() => blocksOf(this.months ?? [], this.question.oldestFirst));
  readonly total = $derived((this.months ?? []).reduce((total, { photos }) => total + photos, 0));

  private loaded = new SvelteMap<string, Photo[]>();
  // What is under way does not concern the page, nor does what only decides about the order.
  /* eslint-disable svelte/prefer-svelte-reactivity */
  private loading = new Map<string, { under: AbortController; done: Promise<void> }>();
  /** The photos that fit best, as the server has put them in order. */
  private found?: Photo[];
  /** What a model has said after a second look. */
  private looked = $state.raw<Looked>();
  /** Months whose photos have changed since they were loaded. */
  private outdated = new Set<string>();
  private joined = new Map<string, { parts: Photo[][]; photos: Photo[] }>();
  /* eslint-enable svelte/prefer-svelte-reactivity */
  /** The months that the timeline needs, those that an opened photo needs, and those over which somebody chooses photos. */
  private wanted = { page: [] as string[], photo: [] as string[], stretch: [] as string[] };
  private again?: ReturnType<typeof setTimeout>;
  private asking?: AbortController;

  constructor(question: Question) {
    this.question = this.wished = question;
    lists.add(this);
  }

  /**
   * Asks what there is, for the first time or again. Months with other numbers than before are loaded anew, and those
   * in which something else has changed.
   */
  async refresh(again: string[] = []) {
    try {
      if (this.question.sort === 'meaning') return await this.best();
      const now = await months(this.question);
      const known = (this.months ?? []).map((month) => JSON.stringify(month));
      const same = now.filter((month) => !again.includes(month.month) && known.includes(JSON.stringify(month)));
      const old = [...this.loaded.keys()].filter((month) => !same.some((other) => other.month === month));
      if (JSON.stringify(now) !== JSON.stringify(this.months)) this.months = now;
      this.problem = '';
      const wanted = this.allWanted();
      await Promise.all(old.map((month) => {
        // What is on the screen stays there until the new photos have come.
        if (wanted.includes(month) && now.some((other) => other.month === month)) {
          this.outdated.add(month);
          return this.load(month);
        }
        this.loaded.delete(month);
        this.outdated.delete(month);
        return undefined;
      }));
    } catch (error) {
      this.problem = why(error);
    }
  }

  /** Asks for the photos that fit best in another order. Until they come, the page stays as it is. */
  async reorder(question: Question) {
    this.wished = question;
    await this.refresh();
  }

  /** The model whose judgement decides about the photos here, if one has looked at them. */
  get judge(): string | undefined {
    return this.looked?.model;
  }

  /** The photos that fit best come in one answer, which also says how many there are. */
  private async best() {
    this.asking?.abort();
    const { signal } = (this.asking = new AbortController());
    const { wished } = this;
    // A model that has looked at the best ones knows better which of them fit.
    const asked = wished.byDate && !this.looked ? { ...wished, selection: fitting(wished.selection) } : wished;
    const found = await bestPhotos(asked, signal).catch((error: unknown) => {
      if (!signal.aborted) throw error;
    });
    // A later question knows more than this one.
    if (!found || signal.aborted) return;
    this.unprepared = found.unprepared;
    this.found = found.photos;
    this.question = wished;
    this.lay();
    this.problem = '';
  }

  /** Puts the photos that fit best in the order of a second look, or back in the first one. */
  arrange(looked?: Looked) {
    this.looked = looked;
    if (this.wished.byDate) void this.refresh();
    else this.lay();
  }

  /** Lays out the photos that fit best: by month, or all together. */
  private lay() {
    if (!this.found) return;
    const photos = this.question.byDate ? this.inTime(this.found) : this.inOrder(this.found);
    const byMonth = Map.groupBy(photos, (photo) => monthOf(photo, this.question));
    for (const month of this.loaded.keys()) if (!byMonth.has(month)) this.loaded.delete(month);
    for (const [month, those] of byMonth) this.loaded.set(month, those);
    const day = (photo: Photo) => dayOf(photo, this.question);
    this.months = [...byMonth].map(([month, those]) => ({
      month, photos: those.length, days: those.filter((photo, index) => !index || day(photo) !== day(those[index - 1])).length,
      width: those.reduce((sum, photo) => sum + proportion(photo), 0)
    }));
  }

  /** In the order of a second look. Photos without a number keep their places. */
  private inOrder(photos: Photo[]) {
    const number = ({ version }: Photo) => this.looked?.numbers.get(version);
    const seen = photos.filter((photo) => number(photo) !== undefined).sort((one, other) => number(other)! - number(one)!);
    let next = 0;
    return photos.map((photo) => (number(photo) === undefined ? photo : seen[next++]));
  }

  /** In the order of time. After a second look these are only the photos that fit in the eyes of that model. */
  private inTime(photos: Photo[]) {
    const { looked } = this;
    const direction = this.question.oldestFirst ? 1 : -1;
    return photos.filter(({ version }) => !looked || (looked.numbers.get(version) ?? 0) >= looked.fits)
      // Those without a date come last either way.
      .sort(({ taken: one }, { taken: other }) => (one && other ? direction * (one < other ? -1 : one > other ? 1 : 0) : Number(!one) - Number(!other)));
  }

  /** The loaded months with some of these photos */
  monthsWith(touches: (id: string) => boolean): string[] {
    return [...this.loaded].filter(([, photos]) => photos.some(({ id }) => touches(id))).map(([month]) => month);
  }

  /** Shows what has happened to photos, and returns the months they were in. */
  show(change: Change, touches: (id: string) => boolean, above?: string[]): string[] {
    const touched = this.monthsWith(touches);
    this.found = this.found?.flatMap((photo) => (touches(photo.id) ? (applied(photo, change, this.question, above) ?? []) : photo));
    for (const month of touched) {
      this.loaded.set(month, this.loaded.get(month)!.flatMap((photo) => (touches(photo.id) ? (applied(photo, change, this.question, above) ?? []) : photo)));
    }
    return touched;
  }

  /** All photos that are loaded. */
  get present(): Photo[] {
    return [...this.loaded.values()].flat();
  }

  /** A photo by its ID, if it is loaded. */
  known(id: string): Photo | undefined {
    for (const photos of this.loaded.values()) {
      const photo = photos.find((candidate) => candidate.id === id);
      if (photo) return photo;
    }
    return undefined;
  }

  /** All photos from one to another, as they follow each other here, or none if they could not be loaded. */
  async stretch(one: Photo, other: Photo): Promise<Photo[]> {
    const order = (this.months ?? []).map(({ month }) => month);
    const [from, to] = [one, other].map((photo) => order.indexOf(monthOf(photo, this.question))).sort((a, b) => a - b);
    const stretch = order.slice(from, to + 1);
    this.wanted.stretch = stretch;
    this.loadWanted();
    await Promise.all(stretch.map((month) => this.loading.get(month)?.done));
    if (this.wanted.stretch === stretch) this.wanted.stretch = [];
    if (!stretch.every((month) => this.loaded.has(month))) return [];
    const photos = stretch.flatMap((month) => this.loaded.get(month)!);
    const [first, last] = [one, other].map(({ id }) => photos.findIndex((photo) => photo.id === id)).sort((a, b) => a - b);
    return first < 0 ? [] : photos.slice(first, last + 1);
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
    this.wanted.page = blocks.flatMap(({ months }) => months.map(({ month }) => month));
    this.loadWanted();
  }

  /** The same for months around an opened photo, which lies above the timeline. */
  wantMonths(months: string[]) {
    this.wanted.photo = months.filter((month) => this.months?.some((known) => known.month === month));
    this.loadWanted();
  }

  /** A photo with its neighbours, as far as they are loaded, and the next months to load on both sides. */
  around(id: string, most: number): { photo: Photo; before: Photo[]; after: Photo[]; needs: string[] } | undefined {
    const months = (this.months ?? []).map(({ month }) => month);
    const at = months.findIndex((month) => this.loaded.get(month)?.some((photo) => photo.id === id));
    if (at < 0) return undefined;
    const photos = this.loaded.get(months[at])!;
    const index = photos.findIndex((photo) => photo.id === id);
    const before = photos.slice(Math.max(0, index - most), index);
    const after = photos.slice(index + 1, index + 1 + most);
    const needs: string[] = [];
    for (let earlier = at - 1; earlier >= 0 && before.length < most; earlier -= 1) {
      const more = this.loaded.get(months[earlier]);
      if (!more) {
        needs.push(months[earlier]);
        break;
      }
      before.unshift(...more.slice(before.length - most));
    }
    for (let later = at + 1; later < months.length && after.length < most; later += 1) {
      const more = this.loaded.get(months[later]);
      if (!more) {
        needs.push(months[later]);
        break;
      }
      after.push(...more.slice(0, most - after.length));
    }
    return { photo: photos[index], before, after, needs };
  }

  /** Stops everything. The list is not needed any more. */
  close() {
    lists.delete(this);
    this.asking?.abort();
    this.wanted = { page: [], photo: [], stretch: [] };
    this.loadWanted();
    clearTimeout(this.again);
  }

  private load(month: string) {
    this.loading.get(month)?.under.abort();
    const under = new AbortController();
    const done = this.fetch(month, under);
    this.loading.set(month, { under, done });
    return done;
  }

  private async fetch(month: string, under: AbortController) {
    try {
      this.loaded.set(month, await photosOfMonth(this.question, month, under.signal));
      this.outdated.delete(month);
      this.problem = '';
    } catch (error) {
      if (under.signal.aborted) return;
      this.problem = why(error);
      clearTimeout(this.again);
      this.again = setTimeout(() => this.loadWanted(), 5000);
    } finally {
      if (this.loading.get(month)?.under === under) this.loading.delete(month);
    }
  }

  private allWanted() {
    return [...this.wanted.photo, ...this.wanted.stretch, ...this.wanted.page];
  }

  private loadWanted() {
    const wanted = this.allWanted();
    for (const [month, { under }] of this.loading) if (!wanted.includes(month)) under.abort();
    for (const month of wanted) if ((!this.loaded.has(month) || this.outdated.has(month)) && !this.loading.has(month)) void this.load(month);
  }
}
