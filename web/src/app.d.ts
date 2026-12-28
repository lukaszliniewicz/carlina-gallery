import type { Anchor } from './lib/photos/places';

declare global {
  namespace App {
    interface PageState {
      /** Where a timeline begins, for the way from a photo that was opened by its address. */
      at?: Anchor;
    }
  }
}

export {};
