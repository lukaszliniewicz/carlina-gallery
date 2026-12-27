import type { Anchor } from './lib/photos/places';

declare global {
  namespace App {
    interface PageState {
      /** Where a timeline begins, for the way from a photo that was opened by its address. */
      at?: Anchor;
    }
  }

  /** Hears the way back of a phone, and Escape. Safari and Firefox do not have it yet. */
  class CloseWatcher extends EventTarget {
    onclose: (() => void) | null;
    destroy(): void;
  }
}

export {};
