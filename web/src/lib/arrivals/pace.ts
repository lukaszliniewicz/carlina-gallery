const minute = 60_000;

/** Tells from the last ten minutes how long some work still takes. */
export class Pace {
  #seen: { at: number; done: number }[] = [];
  #of = '';

  /** In minutes, once that can be told. `of` says what is counted: for something else, the pace has to be found out again. */
  left(waiting: number, done: number, of = ''): number | undefined {
    const now = Date.now();
    // The same goes for less than before, as after a new start of the work.
    if (!waiting || of !== this.#of || done < (this.#seen.at(-1)?.done ?? 0)) this.#seen = [];
    this.#of = of;
    this.#seen = [...this.#seen.filter(({ at }) => now - at <= 10 * minute), { at: now, done }];
    const [first] = this.#seen;
    return now - first.at >= minute && done - first.done >= 5 ? (waiting * (now - first.at)) / (done - first.done) / minute : undefined;
  }
}
