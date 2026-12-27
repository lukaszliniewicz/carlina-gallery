import { t } from '../text';
import { message, type Action } from '../ui/message.svelte';
import type { Photo } from './api';
import { archive, isOtherNumber, most, send, type Change, type Outcome, type Refusal, type Step, type Which } from './changes';
import { refreshLists, type PhotoList } from './list.svelte';

/** The photos with which something is to be done. */
export type Target = {
  which: () => Which;
  has: (id: string) => boolean;
  /** The photos are about to leave the list, so a page that shows one of them can go on to the next. */
  leave?: () => void;
};

export const only = (photo: Photo): Target => ({ which: () => ({ photos: [photo.id] }), has: (id) => id === photo.id });

function tooMany(which: Which) {
  if (!('photos' in which) || which.photos.length <= most) return false;
  message.say(t.done.tooMany(t.photos.count(most)));
  return true;
}

function explain(error: unknown) {
  if (isOtherNumber(error)) void refreshLists();
  message.say(isOtherNumber(error) ? t.done.otherNumber : t.done.problem);
}

/**
 * Changes photos, shows it in their list and says what came of it, with the way back.
 * Without words for it, only problems are said.
 */
export async function act(
  list: PhotoList, target: Target, changes: Change[], said?: (photos: string) => string, ...more: Action[]
): Promise<boolean> {
  const which = target.which();
  if (tooMany(which)) return false;
  const months = new Set<string>();
  const undo: Step[] = [];
  let changed = 0;
  const refused = new Map<string, Refusal>();
  let refusals = 0;
  try {
    for (const change of changes) {
      const outcome: Outcome = await send({ ...which, change });
      changed = Math.max(changed, outcome.changed);
      refusals = Math.max(refusals, outcome.refused_total);
      for (const { id, reason } of outcome.refused) refused.set(id, reason);
      undo.unshift(...(outcome.undo ?? []));
      if (outcome.changed && ('trash' in change || 'restore' in change)) target.leave?.();
      for (const month of list.show(change, (id) => target.has(id) && !refused.has(id))) months.add(month);
    }
  } catch (error) {
    explain(error);
    void refreshLists([...months]);
    return false;
  }
  void refreshLists([...months]);

  const words: string[] = [];
  if (changed && said) words.push(said(t.photos.count(changed)));
  if (refusals) words.push(t.done.refused[mostFrequent([...refused.values()])](t.photos.count(refusals)));
  if (!changed && !refusals && said) words.push(t.done.nothing);
  const back = undo.length ? [{ label: t.common.undo, run: () => void takeBack(undo, [...months]) }] : [];
  if (words.length) message.say(words.join('. ').replace('..', '.'), ...(changed ? [...more, ...back] : []));
  return true;
}

function mostFrequent(reasons: Refusal[]): Refusal {
  const count = (reason: Refusal) => reasons.filter((other) => other === reason).length;
  return reasons.toSorted((a, b) => count(b) - count(a))[0] ?? 'not_allowed';
}

async function takeBack(steps: Step[], months: string[]) {
  try {
    let complete = true;
    for (const step of steps) complete = !(await send(step)).refused_total && complete;
    message.say(complete ? t.done.undone : t.done.undoProblem);
  } catch {
    message.say(t.done.undoProblem);
  }
  await refreshLists(months);
}

/** Lets the browser save the originals: one file as it is, several in a ZIP file. */
export async function download(target: Target) {
  const which = target.which();
  if (tooMany(which)) return;
  if ('photos' in which && which.photos.length === 1) {
    location.assign(originalOf(which.photos[0]));
    return;
  }
  try {
    location.assign((await archive(which)).address);
  } catch (error) {
    explain(error);
  }
}

export const originalOf = (id: string) => `/api/v1/gallery/assets/${id}/original`;
