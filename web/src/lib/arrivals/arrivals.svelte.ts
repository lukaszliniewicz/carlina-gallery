import { session } from '../session.svelte';
import { listSources, type SourceBinding } from '../sources';
import { Pace } from './pace';

/** A few new photos are there before anybody has read about them. */
const worthSaying = 50;
const minute = 60_000;

/** What is still on its way into the gallery. */
export class Arrivals {
  #sources = $state.raw<SourceBinding[]>([]);
  readonly #pace = new Pace();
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
    const read = this.#moving.reduce((sum, { status }) => sum + status.photos + status.failed, 0);
    // The photos of another folder do not count as quick work.
    this.minutes = this.#pace.left(this.waiting, read, this.#moving.map(({ id }) => id).sort().join());
  }
}
