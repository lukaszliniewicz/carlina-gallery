import { requestDerivatives, type GalleryDerivative, type OrdinaryGalleryRecipe, type TimelineItem } from './gallery';
import { initialRequestFormats } from './derivative-renditions';

export type VisiblePreview = { item: TimelineItem; recipe: OrdinaryGalleryRecipe; ready: boolean };
type Entry = { node: HTMLElement; value: VisiblePreview; visible: boolean; attempts: number; due: number; done: boolean; controller?: AbortController };
const identity = ({ item, recipe }: VisiblePreview) => `${item.asset_id}\0${item.revision_id}\0${item.library_id}\0${recipe}`;

// One owner per browsing view. Only missing, visible previews request work;
// ready responses update exact revisions without replacing catalogue pages.
export class VisiblePreviewController {
  private entries = new Set<Entry>();
  private observer?: IntersectionObserver;
  private timer?: ReturnType<typeof setTimeout>;
  private active = 0;
  private paused = false;
  private closed = false;
  private listening = false;
  private visibilityChanged = () => this.pump();

  constructor(
    private csrf: () => string,
    private onready: (item: TimelineItem, ready: GalleryDerivative[]) => void,
    private request = requestDerivatives
  ) {}

  register(node: HTMLElement, value: VisiblePreview) {
    if (!this.listening && !this.closed) {
      this.listening = true;
      document.addEventListener('visibilitychange', this.visibilityChanged);
      this.observer = new IntersectionObserver((changes) => {
        for (const change of changes) {
          const entry = [...this.entries].find((candidate) => candidate.node === change.target);
          if (entry) {
            entry.visible = change.isIntersecting;
            if (!entry.visible) this.abort(entry);
          }
        }
        this.pump();
      });
    }
    const entry: Entry = { node, value, visible: false, attempts: 0, due: 0, done: false };
    this.entries.add(entry);
    this.observer?.observe(node);
    return {
      update: (next: VisiblePreview) => {
        if (identity(next) !== identity(entry.value)) {
          this.abort(entry);
          entry.attempts = 0;
          entry.due = 0;
          entry.done = false;
        }
        entry.value = next;
        if (next.ready) this.abort(entry);
        this.pump();
      },
      destroy: () => {
        this.abort(entry);
        this.entries.delete(entry);
        this.observer?.unobserve(node);
        this.pump();
      }
    };
  }

  setPaused(paused: boolean) {
    this.paused = paused;
    this.pump();
  }

  close() {
    this.closed = true;
    if (this.timer) clearTimeout(this.timer);
    this.observer?.disconnect();
    if (this.listening) document.removeEventListener('visibilitychange', this.visibilityChanged);
    for (const entry of this.entries) this.abort(entry);
    this.entries.clear();
  }

  private abort(entry: Entry) {
    entry.controller?.abort();
    entry.controller = undefined;
  }

  private pump() {
    if (this.timer) clearTimeout(this.timer);
    this.timer = undefined;
    if (this.closed) return;
    if (this.paused || document.visibilityState === 'hidden') {
      for (const entry of this.entries) this.abort(entry);
      return;
    }
    const waiting = [...this.entries].filter((entry) =>
      entry.visible && !entry.value.ready && !entry.done && !entry.controller && entry.attempts < 24
    );
    for (const entry of waiting) {
      if (this.active >= 2) break;
      if (entry.due <= Date.now()) void this.fetch(entry);
    }
    const next = waiting.filter((entry) => !entry.controller).map((entry) => entry.due);
    if (next.length && this.active < 2) {
      this.timer = setTimeout(() => this.pump(), Math.max(1, Math.min(...next) - Date.now()));
    }
  }

  private async fetch(entry: Entry) {
    const value = entry.value;
    const controller = new AbortController();
    entry.controller = controller;
    entry.attempts += 1;
    this.active += 1;
    const current = () => !this.closed && !controller.signal.aborted &&
      this.entries.has(entry) && entry.controller === controller && identity(entry.value) === identity(value);
    try {
      const result = await this.request(value.item.asset_id, value.recipe,
        initialRequestFormats(value.item, value.recipe), this.csrf(), fetch, { signal: controller.signal });
      if (!current()) return;
      if (result.asset_id !== value.item.asset_id || result.revision_id !== value.item.revision_id || result.recipe !== value.recipe) {
        entry.done = true;
        return;
      }
      const ready = result.items.flatMap((candidate) => candidate.derivative ? [candidate.derivative] : []);
      entry.done = ready.length > 0 || !result.items.some((candidate) => candidate.state === 'queued' || candidate.state === 'processing');
      entry.due = Date.now() + Math.min(5_000, 1_000 * entry.attempts);
      if (ready.length) this.onready(value.item, ready);
    } catch {
      // Authentication/authority/network errors stop this card's automatic
      // requests. A deliberate catalogue refresh can retry it.
      if (current()) entry.done = true;
    } finally {
      if (entry.controller === controller) entry.controller = undefined;
      this.active -= 1;
      this.pump();
    }
  }
}
