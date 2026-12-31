import { Pace } from '../arrivals/pace';
import type { PublicConfig, AuthenticatedSession } from '../auth';
import { isTried, queue } from '../descriptions/api';
import { ask } from '../request';
import { describeSource, momentOf } from '../source-status';
import type { SourceBinding } from '../sources';
import { t } from '../text';

/** Something that the gallery does with many photos. */
export type Work = {
  key: string;
  title: string;
  /** Where the folder is, or which model is at work */
  note?: string;
  /** The page on which somebody can change it */
  to: string;
  done: number;
  all: number;
  /** How long it still takes, once that can be told */
  minutes?: number;
  /** What there is to say when nothing waits, or besides the numbers */
  says?: string;
  /** Why it does not go on */
  stopped?: string;
  /** How many photos did not work */
  failed?: string;
};

type Kind = 'photos' | 'previews' | 'faces' | 'search' | 'descriptions';
type Faces = { enabled: boolean; photos: number; waiting: number; failed: number; model: { state: string; bytes: number; fetched_bytes: number; problem: string } };
type Search = { enabled: boolean; paused: boolean; models: { space_id: string; name: string; works: boolean; fetching: boolean; ready: number; waiting: number; failed: number }[] };

/** What the gallery is doing, as far as this person may know. */
export class Works {
  #found = $state<Partial<Record<Kind, Work[]>>>({});
  /** What has not been found out yet, because the server did not answer */
  readonly #late = $state<Partial<Record<Kind, boolean>>>({});
  readonly #paces: Record<string, Pace> = {};
  readonly #asks: Partial<Record<Kind, (signal: AbortSignal) => Promise<Work[]>>>;

  constructor(person: AuthenticatedSession, config: PublicConfig) {
    const administrator = person.user.system_role === 'admin';
    const managed = person.memberships.filter(({ role }) => role === 'owner' || role === 'manager');
    this.#asks = {
      ...(config.source_management_enabled && { photos: (signal) => this.#photos(signal) }),
      ...(administrator && { previews: (signal) => this.#previews(signal), faces: (signal) => this.#faces(signal) }),
      ...(managed.length && { search: async (signal) => (await Promise.all(managed.map((library) => this.#search(library, signal)))).flat() }),
      ...(person.memberships.some(({ role }) => role !== 'viewer') && { descriptions: (signal) => this.#descriptions(signal) })
    };
  }

  get all() {
    return (['photos', 'previews', 'faces', 'search', 'descriptions'] as const).flatMap((kind) => this.#found[kind] ?? []);
  }

  /** Whether each part has answered once. */
  get known() {
    return Object.keys(this.#asks).every((kind) => this.#found[kind as Kind]);
  }

  get problem() {
    return Object.values(this.#late).some(Boolean);
  }

  /** Looks again and again until the returned function is called. No part waits for another one. */
  follow(): () => void {
    const under = new AbortController();
    for (const [key, find] of Object.entries(this.#asks)) {
      const kind = key as Kind;
      const look = async () => {
        if (document.visibilityState !== 'hidden') {
          // Without an answer, the last one stays.
          const works = await find(under.signal).catch(() => this.#found[kind]);
          if (under.signal.aborted) return;
          this.#found[kind] = works;
          this.#late[kind] = !works;
        }
        const timer = setTimeout(look, 5_000);
        under.signal.addEventListener('abort', () => clearTimeout(timer), { once: true });
      };
      void look();
    }
    return () => under.abort();
  }

  #left = (key: string, waiting: number, done: number) => (this.#paces[key] ??= new Pace()).left(waiting, done);

  async #photos(signal: AbortSignal): Promise<Work[]> {
    return (await ask<{ sources: SourceBinding[] }>('/api/v1/sources', { signal })).sources.map((source) => {
      const { status, id } = source;
      const { name, place } = describeSource(source);
      const stopped = status.paused ? t.sources.paused : status.unavailable && t.sources.unavailableSince(momentOf(status.unavailable.since));
      const looking = status.checking && (status.checking.folders_left > 1 ? t.sources.lookingLeft(status.checking.folders_left) : t.sources.looking);
      return {
        key: id, title: t.progress.photosFrom(name), note: place, to: '/settings/folders', stopped,
        done: status.photos, all: status.photos + status.waiting,
        // Nobody knows how many there are before the gallery has been through the folder once.
        minutes: stopped || !status.checked_at ? undefined : this.#left(id, status.waiting, status.photos + status.failed),
        says: stopped ? undefined : looking ?? (status.waiting ? undefined : status.checked_at ? t.progress.allHere : t.sources.looksSoon),
        failed: status.failed ? t.sources.failed(status.failed) : undefined
      };
    });
  }

  async #previews(signal: AbortSignal): Promise<Work[]> {
    const { photos, waiting, failed } = await ask<{ photos: number; waiting: number; failed: number }>('/api/v1/admin/settings/previews', { signal });
    if (!photos) return [];
    return [{
      key: 'previews', title: t.settings.previews, to: '/settings/previews', done: photos - waiting, all: photos,
      minutes: this.#left('previews', waiting, photos - waiting), says: waiting ? undefined : t.previewSettings.ready,
      failed: failed ? t.previewSettings.failed(failed) : undefined
    }];
  }

  async #faces(signal: AbortSignal): Promise<Work[]> {
    const { enabled, photos, waiting, failed, model } = await ask<Faces>('/api/v1/admin/settings/faces', { signal });
    if (!enabled) return [];
    const megabytes = (bytes: number) => Math.round(bytes / 1000 ** 2);
    return [{
      key: 'faces', title: t.settings.faces, to: '/settings/faces', done: photos - waiting, all: photos,
      minutes: this.#left('faces', waiting, photos - waiting),
      says: model.state === 'fetching' && !model.problem ? t.ai.own.onTheWay(megabytes(model.fetched_bytes), megabytes(model.bytes))
        : waiting ? undefined : t.faceSettings.ready,
      stopped: model.problem ? t.progress.look : undefined,
      failed: failed ? t.faceSettings.failed(failed) : undefined
    }];
  }

  async #search({ library_id, library_name }: { library_id: string; library_name: string }, signal: AbortSignal): Promise<Work[]> {
    const { enabled, paused, models } = await ask<Search>(`/api/v1/libraries/${library_id}/search`, { signal });
    if (!enabled) return [];
    // A second model is going to replace the first.
    return models.map(({ space_id, name, works, fetching, ready, waiting, failed }) => {
      const stopped = paused ? t.searchSettings.paused : fetching ? t.searchSettings.fetching(name) : works ? undefined : t.searchSettings.noAnswer(name);
      return {
        key: library_id + space_id, title: t.searchSettings.title(library_name), note: models.length > 1 ? name : undefined, to: '/settings/library',
        done: ready, all: ready + waiting, stopped,
        minutes: stopped ? undefined : this.#left(library_id + space_id, waiting, ready + failed),
        says: waiting || stopped ? undefined : t.searchSettings.ready(ready),
        failed: failed ? t.searchSettings.failed(failed) : undefined
      };
    });
  }

  async #descriptions(signal: AbortSignal): Promise<Work[]> {
    return (await queue(signal)).entries.filter(({ state }) => state !== 'finished').map((entry) => {
      const over = entry.done + entry.skipped + entry.failed;
      const tried = isTried(entry);
      return {
        key: entry.id, title: t.progress.descriptions(entry.name), to: '/settings/descriptions', done: over, all: entry.photos,
        minutes: entry.state === 'running' ? entry.minutes_left : undefined,
        says: !tried && entry.state === 'waiting' && entry.writer === 'programs' ? t.progress.program : undefined,
        stopped: tried ? t.descriptions.tried(t.photos.count(entry.photos - over)) : entry.problem ? t.descriptions.problems[entry.problem.code] : entry.state === 'paused' ? t.descriptions.paused : undefined,
        failed: entry.failed ? t.descriptions.failed(entry.failed) : undefined
      };
    });
  }
}
