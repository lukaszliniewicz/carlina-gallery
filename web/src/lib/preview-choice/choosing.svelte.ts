import { LiveSetting } from '../live-setting.svelte';
import { t } from '../text';
import { getMeanings, same, type Choice, type Meanings } from './api';

/**
 * `waiting` counts the photos that lack a picture, `failed` those whose file cannot be read, and `others` those with
 * pictures that were made after another choice. `photos` are all of them.
 */
type Status = Choice & { waiting: number; failed: number; others: number; photos: number };

const choiceOf = ({ format, quality, large_in_advance }: Choice): Choice => ({ format, quality, large_in_advance });

/** The previews of the gallery: what applies, what somebody is choosing, and what that means. */
export class Previews {
  choice = $state<Choice>({ format: 'jpeg', quality: 'balanced', large_in_advance: false });
  /** What applies at present */
  now = $state.raw<Choice>();
  meanings = $state.raw<Meanings>();
  readonly changed = $derived(!!this.now && !same(this.choice, this.now));

  // The page asks again every few seconds, which must not undo what somebody has just chosen.
  readonly #setting = new LiveSetting<Status>('previews', t.previewSettings.loadProblem, (current) => {
    if (!this.now || same(this.choice, this.now)) this.choice = choiceOf(current);
    this.now = choiceOf(current);
    // Photos arrive, and the disk gets full, while the page is open.
    if (this.#answered === this.#turns && (Date.now() - this.#explained > 60_000 || (current.photos && this.meanings?.photos === 0))) void this.#explain();
  });

  /** When the page last asked for the numbers. */
  #explained = 0;
  #turns = 0;
  /** The last turn with an answer. Until then, the page does not ask again by itself. */
  #answered = 0;

  get status() {
    return this.#setting.status;
  }
  get busy() {
    return this.#setting.busy;
  }
  get problem() {
    return this.#setting.problem;
  }

  meaningOf(choice: Choice) {
    return this.meanings?.choices.find((one) => same(one, choice));
  }

  /** Keeps up with the work until the returned function is called. */
  follow(): () => void {
    void this.#explain();
    return this.#setting.follow(5);
  }

  // Without these numbers one can choose all the same.
  async #explain() {
    const turn = ++this.#turns;
    this.#explained = Date.now();
    const found = await getMeanings().catch(() => this.meanings);
    if (turn !== this.#turns) return;
    this.meanings = found;
    this.#answered = turn;
  }

  async save(csrfToken: string) {
    const saved = await this.#setting.change(csrfToken, 'PUT', '', t.previewSettings.problem, { body: choiceOf(this.choice) });
    if (saved) void this.#explain();
    return saved;
  }

  retry = (csrfToken: string) => this.#setting.change(csrfToken, 'POST', '/retry', t.previewSettings.retryProblem);
  /** Makes those again that come from another choice, or all if there are none. */
  remake = (csrfToken: string) => this.#setting.change(csrfToken, 'POST', '/remake', t.previewSettings.againProblem);
}
