import { session } from '../session.svelte';
import { listSources, type SourceBinding } from '../sources';

/** A few new photos are there before anybody has read about them. */
const worthSaying = 50;
const minute = 60_000;

/** What is still on its way into the gallery. */
export class Arrivals {
  #sources = $state.raw<SourceBinding[]>([]);
  /** From the last minutes, to tell how fast it goes. */
  #seen: { at: number; read: number }[] = [];
  /** The folders for which that is counted */
  #from = '';
  #announced = $state(false);
  /** About how long it takes, once that can be told. */
  minutes = $state<number>();

  // Nothing comes from a folder that is out of reach.
  readonly #moving = $derived(this.#sources.filter(({ status }) => !status.unavailable && !status.paused));
  /** Looking through a folder for the first time takes a while, and until then nobody knows how many photos there are. */
  readonly looking = $derived(this.#moving.some(({ status }) => !status.checked_at));
  readonly waiting = $derived(this.#moving.reduce((sum, { status }) => sum + status.waiting, 0));
  readonly photos = $derived(this.#sources.reduce((sum, { status }) => sum + status.photos, 0));
  readonly outOfReach = $derived(this.#sources.length > this.#moving.length);
  /** Whether photos are coming, however few. */
  readonly some = $derived(this.looking || this.waiting > 0);
  /** Whether that is worth a line above the photos. It stays until all of them are there. */
  readonly many = $derived(this.some && this.#announced);

  /** Looks again and again until the returned function is called. */
  follow(): () => void {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let left = false;
    const look = async () => {
      if (document.visibilityState !== 'hidden' && session.config?.source_management_enabled) {
        const sources = await listSources().then((answer) => answer.sources, () => undefined);
        if (sources && !left) this.#take(sources);
      }
      if (!left) timer = setTimeout(look, this.some ? 5_000 : minute);
    };
    void look();
    return () => {
      left = true;
      clearTimeout(timer);
    };
  }

  #take(sources: SourceBinding[]) {
    this.#sources = sources;
    this.#announced = this.some && (this.#announced || this.looking || this.waiting >= worthSaying);
    const now = Date.now();
    const read = this.#moving.reduce((sum, { status }) => sum + status.photos + status.failed, 0);
    const from = this.#moving.map(({ id }) => id).sort().join();
    // Without some photos, with fewer than before or with those of another folder, the pace has to be found out again.
    if (!this.waiting || from !== this.#from || read < (this.#seen.at(-1)?.read ?? 0)) this.#seen = [];
    this.#from = from;
    this.#seen = [...this.#seen.filter(({ at }) => now - at <= 10 * minute), { at: now, read }];
    const [first] = this.#seen;
    this.minutes = now - first.at >= minute && read - first.read >= 5
      ? (this.waiting * (now - first.at)) / (read - first.read) / minute
      : undefined;
  }
}
