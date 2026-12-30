import { APIError } from '../auth';
import { folders } from '../folders/doing.svelte';
import { refreshLists } from '../photos/list.svelte';
import { send, statusOf, type Destination, type Destinations } from './api';

export type Problem = 'exists' | 'no_photo' | 'too_large' | 'not_allowed' | 'signed_out' | 'unknown';

/** One file on its way into the gallery. */
export class Upload {
  /** `reading` means that the file has arrived and the gallery looks into it. */
  state = $state<'waiting' | 'sending' | 'reading' | 'done' | 'failed'>('waiting');
  /** How much of it has been sent, from 0 to 1 */
  share = $state(0);
  problem = $state<Problem>();
  /** Stays the same when the file is sent again, so that it never arrives twice. */
  readonly key = Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, '0')).join('');
  id?: string;

  constructor(readonly file: File, readonly destination: Destination) {}
}

/** What can go better when somebody tries again. */
const mayPass: (Problem | undefined)[] = ['unknown', 'signed_out'];

const problems: Record<number, Problem> = { 401: 'signed_out', 403: 'not_allowed', 404: 'not_allowed', 409: 'exists', 413: 'too_large', 422: 'no_photo' };

/** What another try can help with: a connection that broke, too much to do, and trouble on the server. */
const passes = (error: unknown) => error instanceof APIError && (error.status === 0 || error.code === 'upload_interrupted' || error.status === 408 || error.status === 429 || error.status >= 500);

const pause = (milliseconds: number, signal: AbortSignal) => new Promise<void>((resolve, reject) => {
  const stop = () => { clearTimeout(ends); reject(signal.reason); };
  const ends = setTimeout(() => { signal.removeEventListener('abort', stop); resolve(); }, milliseconds);
  signal.addEventListener('abort', stop, { once: true });
});

/** All files that are being uploaded. They go on while somebody moves from page to page. */
class Uploads {
  all = $state.raw<Upload[]>([]);
  /** The window for choosing files is open: with these files, and for this destination if it is given. */
  asking = $state.raw<{ files: File[]; destination?: Destination }>();
  /** The days in UTC on which they have arrived, by which the gallery finds them again. It can be midnight in between. */
  days = $state.raw<string[]>([]);
  /** The folder that is open. Files that are dropped on its page go there. */
  here = $state.raw<Destination>();
  private sending = 0;
  private looking = false;
  private under = new AbortController();
  private person?: string;

  readonly done = $derived(this.all.filter(({ state }) => state === 'done').length);
  readonly failed = $derived(this.all.filter(({ state }) => state === 'failed'));
  /** Those of the failed ones for which another try makes sense */
  readonly unfinished = $derived(this.failed.filter(({ problem }) => mayPass.includes(problem)));
  readonly busy = $derived(this.done + this.failed.length < this.all.length);

  add(files: File[], destination: Destination, limits: Destinations['limits']) {
    if (!this.busy) this.days = [];
    this.note();
    const added = files.map((file) => new Upload(file, destination));
    for (const upload of added) if (upload.file.size > limits.max_bytes) this.fail(upload, 'too_large');
    this.all = [...this.all, ...added];
    this.next(limits.max_concurrency);
  }

  again(limit = 2) {
    for (const upload of this.unfinished) {
      upload.state = 'waiting';
      upload.problem = undefined;
    }
    this.next(limit);
  }

  /** Somebody has signed in. Files that another person has chosen do not go on in their name. */
  belongTo(person: string) {
    if (this.person && this.person !== person) {
      this.stop();
      this.clear();
      this.asking = undefined;
    }
    this.person = person;
  }

  /** Nothing more is sent. What has arrived stays in the gallery. */
  stop() {
    this.under.abort();
    this.under = new AbortController();
    this.all = this.all.filter(({ state }) => state === 'done' || state === 'reading');
  }

  clear() {
    this.all = [];
  }

  private note() {
    const today = new Date().toISOString().slice(0, 10);
    if (!this.days.includes(today)) this.days = [...this.days, today];
  }

  private fail(upload: Upload, problem: Problem) {
    upload.state = 'failed';
    upload.problem = problem;
  }

  private next(limit: number) {
    while (this.sending < limit) {
      const upload = this.all.find(({ state }) => state === 'waiting');
      if (!upload) return;
      this.sending++;
      upload.state = 'sending';
      void this.transfer(upload, this.under.signal).finally(() => {
        this.sending--;
        this.next(limit);
      });
    }
  }

  private async transfer(upload: Upload, signal: AbortSignal) {
    for (const wait of [2, 5, 15, 30, 0]) {
      try {
        upload.share = 0;
        const { upload_id } = await send(upload.file, upload.destination, upload.key, signal, (share) => (upload.share = share));
        upload.id = upload_id;
        upload.state = 'reading';
        this.note();
        void this.look();
        return;
      } catch (error) {
        if (signal.aborted) return;
        if (!wait || !passes(error)) return this.fail(upload, (error instanceof APIError && problems[error.status]) || 'unknown');
        await pause(wait * 1000, signal).catch(() => {});
        if (signal.aborted) return;
      }
    }
  }

  /** Asks what became of the files that have arrived, a few at a time, because a thousand may be waiting. */
  private async look() {
    if (this.looking) return;
    this.looking = true;
    let wait = 1500;
    while (this.reading().length) {
      await new Promise((resolve) => setTimeout(resolve, wait));
      const before = this.done;
      const asked = this.reading();
      await Promise.all(asked.map(async (upload) => {
        try {
          const { state, unreadable } = await statusOf(upload.id!);
          if (state === 'ready') {
            upload.state = 'done';
            this.note();
          }
          else if (state === 'conflict') this.fail(upload, 'exists');
          else if (state === 'failed' || state === 'cancelled') this.fail(upload, unreadable ? 'no_photo' : 'unknown');
        } catch (error) {
          if (error instanceof APIError && [403, 404].includes(error.status)) this.fail(upload, 'unknown');
        }
      }));
      if (this.done > before) {
        void refreshLists();
        // The page of a folder has no list as long as there are no photos in it.
        folders.changes++;
      }
      // While nothing happens, the server is busy or away.
      wait = asked.some(({ state }) => state !== 'reading') ? 1500 : Math.min(wait * 1.5, 10_000);
    }
    this.looking = false;
  }

  private reading = () => this.all.filter(({ state }) => state === 'reading').slice(0, 8);
}

export const uploads = new Uploads();
