import { settingsProblem, settingsRequest } from './settings-api';

/**
 * A setting whose page also shows how far the gallery is with the work that follows from it. `shown` hears about each
 * state, also about the present one when a change has failed, so that a switch goes back.
 */
export class LiveSetting<T> {
  status = $state.raw<T>();
  busy = $state(false);
  problem = $state('');
  readonly #path: string;
  readonly #loadProblem: string;
  readonly #shown: (status: T) => void;
  // An answer that was already under way when something changed is out of date.
  #changes = 0;

  constructor(path: string, loadProblem: string, shown: (status: T) => void) {
    this.#path = path;
    this.#loadProblem = loadProblem;
    this.#shown = shown;
  }

  /** Loads the state again and again until the returned function is called. */
  follow(seconds: number): () => void {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let left = false;
    const refresh = async () => {
      try {
        if (document.visibilityState !== 'hidden') {
          const before = this.#changes;
          const current = await settingsRequest<T>(this.#path);
          if (before === this.#changes && !left) {
            if (!this.status) this.problem = '';
            this.#show(current);
          }
        }
      } catch {
        if (!this.status) this.problem = this.#loadProblem;
      }
      if (!left) timer = setTimeout(refresh, seconds * 1000);
    };
    void refresh();
    return () => {
      left = true;
      clearTimeout(timer);
    };
  }

  /** `below` is the rest of the address. Says whether it worked. */
  async change(
    csrfToken: string, method: 'PUT' | 'POST' | 'DELETE', below: string, failure: string,
    { body, texts = {} }: { body?: unknown; texts?: Record<string, string> } = {}
  ): Promise<boolean> {
    this.busy = true;
    this.#changes += 1;
    this.problem = '';
    try {
      this.#show(await settingsRequest<T>(this.#path + below, { method, csrfToken, body }));
      return true;
    } catch (error) {
      if (this.status) this.#shown(this.status);
      this.problem = settingsProblem(error, texts, failure);
      return false;
    } finally {
      this.#changes += 1;
      this.busy = false;
    }
  }

  #show(status: T) {
    this.status = status;
    this.#shown(status);
  }
}
