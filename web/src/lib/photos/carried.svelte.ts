import type { Attachment } from 'svelte/attachments';

/** A folder in which photos can be let go. `above` has the folders in which it lies. */
export type Goal = { id: string; name: string; above: string[] };

/** The photos that somebody is dragging to another folder. */
class Carried {
  /** None while nobody drags any */
  count = $state(0);
  #drop?: (goal: Goal) => void;

  /** Begins with the event of the browser. `picture` is what moves along with the pointer. */
  start(event: DragEvent, count: number, picture: HTMLElement, drop: (goal: Goal) => void) {
    if (!event.dataTransfer) return;
    event.dataTransfer.effectAllowed = 'move';
    // Other programs would take the link of the photo. Without anything, Firefox does not begin at all.
    event.dataTransfer.clearData();
    event.dataTransfer.setData('application/x-carlina-photos', String(count));
    event.dataTransfer.setDragImage(picture, -14, -10);
    this.#drop = drop;
    this.count = count;
    // The photo can leave the page while somebody drags it, and then does not hear of the end. The pointer moves only after it.
    const under = new AbortController();
    const end = () => {
      under.abort();
      this.count = 0;
      this.#drop = undefined;
    };
    for (const name of ['dragend', 'drop', 'pointermove']) window.addEventListener(name, end, { signal: under.signal });
  }

  drop(goal: Goal) {
    this.#drop?.(goal);
  }
}

export const carried = new Carried();

/**
 * A place for photos that somebody drags. It has the class "over" while they are above it. After a moment there, `onstay`
 * is called, also if the photos cannot go into it.
 */
export const takesPhotos = (goal: Goal | undefined, onstay?: () => void): Attachment<HTMLElement> => (place) => {
  let inside = 0;
  let stay: ReturnType<typeof setTimeout> | undefined;
  const leave = () => {
    inside = 0;
    clearTimeout(stay);
    place.classList.remove('over');
  };
  const listeners: [string, (event: DragEvent) => void][] = [
    ['dragenter', (event) => {
      // Each part of the place says so as well.
      if (!carried.count || ++inside > 1) return;
      if (onstay) stay = setTimeout(onstay, 700);
      if (!goal) return;
      event.preventDefault();
      place.classList.add('over');
    }],
    ['dragover', (event) => {
      if (!carried.count || !goal) return;
      event.preventDefault();
      if (event.dataTransfer) event.dataTransfer.dropEffect = 'move';
    }],
    ['dragleave', () => {
      if (inside && --inside === 0) leave();
    }],
    ['drop', (event) => {
      leave();
      if (!carried.count || !goal) return;
      event.preventDefault();
      carried.drop(goal);
    }]
  ];
  for (const [name, listen] of listeners) place.addEventListener(name, listen as EventListener);
  return () => {
    leave();
    for (const [name, listen] of listeners) place.removeEventListener(name, listen as EventListener);
  };
};
