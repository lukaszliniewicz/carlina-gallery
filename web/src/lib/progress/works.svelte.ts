import { Pace } from '../arrivals/pace';
import type { PublicConfig, AuthenticatedSession } from '../auth';
import { queue } from '../descriptions/api';
import { ask } from '../request';
import { settingsRequest } from '../settings-api';
import { describeSource, momentOf } from '../source-status';
import { listSources } from '../sources';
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
type Faces = { enabled: boolean; searched: number; waiting: number; failed: number; model: { state: string; bytes: number; fetched_bytes: number; problem: string } };
type Search = { enabled: boolean; paused: boolean; models: { space_id: string; name: string; works: boolean; fetching: boolean; ready: number; waiting: number; failed: number }[] };

/** What the gallery is doing, as far as this person may know. */
export class Works {
  #found = $state<Partial<Record<Kind, Work[]>>>({});
  /** Something has not been found out yet, because the server did not answer. */
  problem = $state(false);
  readonly #paces: Record<string, Pace> = {};
  readonly #asks: Partial<Record<Kind, () => Promise<Work[]>>>;

  constructor(person: AuthenticatedSession, config: PublicConfig) {
    const administrator = person.user.system_role === 'admin';
    const managed = person.memberships.filter(({ role }) => role === 'owner' || role === 'manager');
    this.#asks = {
      ...(config.source_management_enabled && { photos: () => this.#photos() }),
      ...(administrator && { previews: () => this.#previews(), faces: () => this.#faces() }),
      ...(managed.length && { search: async () => (await Promise.all(managed.map((library) => this.#search(library)))).flat() }),
      ...(person.memberships.some(({ role }) => role !== 'viewer') && { descriptions: () => this.#descriptions() })
    };
  }

  get all() {
    return (['photos', 'previews', 'faces', 'search', 'descriptions'] as const).flatMap((kind) => this.#found[kind] ?? []);
  }

  /** Whether each part has answered once. */
  get known() {
    return Object.keys(this.#asks).every((kind) => this.#found[kind as Kind]);
  }

  /** Looks again and again until the returned function is called. */
  follow(): () => void {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let left = false;
    const look = async () => {
      if (document.visibilityState !== 'hidden') {
        await Promise.all(Object.entries(this.#asks).map(async ([kind, find]) => {
          // Without an answer, the last one stays.
          const works = await find().catch(() => undefined);
          if (works && !left) this.#found[kind as Kind] = works;
        }));
        this.problem = !this.known;
      }
      if (!left) timer = setTimeout(look, 5_000);
    };
    void look();
    return () => {
      left = true;
      clearTimeout(timer);
    };
  }

  #left = (key: string, waiting: number, done: number) => (this.#paces[key] ??= new Pace()).left(waiting, done);

  async #photos(): Promise<Work[]> {
    return (await listSources()).sources.map((source) => {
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

  async #previews(): Promise<Work[]> {
    const { photos, waiting, failed } = await settingsRequest<{ photos: number; waiting: number; failed: number }>('previews');
    if (!photos) return [];
    return [{
      key: 'previews', title: t.settings.previews, to: '/settings/previews', done: photos - waiting, all: photos,
      minutes: this.#left('previews', waiting, photos - waiting), says: waiting ? undefined : t.previewSettings.ready,
      failed: failed ? t.previewSettings.failed(failed) : undefined
    }];
  }

  async #faces(): Promise<Work[]> {
    const { enabled, searched, waiting, failed, model } = await settingsRequest<Faces>('faces');
    if (!enabled) return [];
    const megabytes = (bytes: number) => Math.round(bytes / 1000 ** 2);
    return [{
      key: 'faces', title: t.settings.faces, to: '/settings/faces', done: searched, all: searched + waiting,
      minutes: this.#left('faces', waiting, searched + failed),
      says: model.state === 'fetching' && !model.problem ? t.ai.own.onTheWay(megabytes(model.fetched_bytes), megabytes(model.bytes))
        : waiting ? undefined : t.faceSettings.ready,
      stopped: model.problem ? t.progress.look : undefined,
      failed: failed ? t.faceSettings.failed(failed) : undefined
    }];
  }

  async #search({ library_id, library_name }: { library_id: string; library_name: string }): Promise<Work[]> {
    const { enabled, paused, models } = await ask<Search>(`/api/v1/libraries/${library_id}/search`);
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

  async #descriptions(): Promise<Work[]> {
    return (await queue()).entries.filter(({ state }) => state !== 'finished').map((entry) => {
      const over = entry.done + entry.skipped + entry.failed;
      return {
        key: entry.id, title: t.progress.descriptions(entry.name), to: '/settings/descriptions', done: over, all: entry.photos,
        minutes: entry.state === 'running' ? entry.minutes_left : undefined,
        says: entry.state === 'waiting' && entry.writer === 'programs' ? t.progress.program : undefined,
        stopped: entry.problem ? t.descriptions.problems[entry.problem.code] : entry.state === 'paused' ? t.descriptions.paused : undefined,
        failed: entry.failed ? t.descriptions.failed(entry.failed) : undefined
      };
    });
  }
}
