import { APIError } from '../auth';
import { BrokenOff, Stopped } from '../request';
import { folders } from '../folders/doing.svelte';
import { t } from '../text';
import { message, type Action } from '../ui/message.svelte';
import { session } from '../session.svelte';
import { detailsOf, type Photo } from './api';
import { archive, isOtherNumber, leaves, most, send, takeBack, type Change, type Outcome, type Refusal, type Step, type Which } from './changes';
import { refreshLists, type PhotoList } from './list.svelte';
import { refusalWords } from './refusals';

/** The photos with which something is to be done. */
export type Target = {
  which: () => Which;
  /** Says of each loaded photo whether it is one of them now, whatever somebody chooses later. */
  meant: () => (id: string) => boolean;
  /** The photos are about to leave the list, so a page that shows one of them can go on to the next. */
  leave?: () => void;
  /** They are there again. */
  back?: () => void;
  /** The folders above the one into which the photos move. */
  above?: string[];
};

export const only = (photo: Photo): Target => ({ which: () => ({ photos: [photo.id] }), meant: () => (id) => id === photo.id });

function tooMany(which: Which) {
  if (!('photos' in which) || which.photos.length <= most) return false;
  message.say(t.done.tooMany(t.photos.count(most)));
  return true;
}

/** Nobody knows how much of the change has been made. */
const isHalf = (error: unknown) => error instanceof BrokenOff || error instanceof Stopped;

function explain(error: unknown) {
  if (isHalf(error) || isOtherNumber(error)) void refreshLists();
  message.say(isOtherNumber(error) ? t.done.otherNumber
    : error instanceof BrokenOff ? t.done.brokenOff
    : error instanceof Stopped ? t.done.stopped
    : error instanceof APIError && error.code === 'archive_running' ? t.done.stillDownloading
    : t.done.problem);
}

const working = (done: number, all: number) => message.work(t.done.working(done, all), done / all);

/**
 * Changes photos, shows it in their list and says what came of it, with the way back.
 * Without words for it, only problems are said. Returns false if nothing has come of it.
 */
export async function act(
  list: PhotoList, target: Target, changes: Change[], said?: (photos: string, along: number) => string, ...more: Action[]
): Promise<boolean> {
  const which = target.which();
  if (tooMany(which)) return false;
  // While the server works, somebody can choose other photos. These are not meant.
  const meant = target.meant();
  const months = new Set<string>();
  const undo: Back[] = [];
  let changed = 0;
  let along = 0;
  let told = false;
  /** The folders have other numbers then. */
  const moves = changes.some((change) => 'move' in change || 'trash' in change || 'restore' in change);
  const refused = new Map<string, Refusal>();
  let refusals = 0;
  const back = () => (undo.length ? [{ label: t.common.undo, run: () => void goBack(undo, [...months]).then((complete) => complete && target.back?.()) }] : []);
  try {
    for (const change of changes) {
      const outcome: Outcome = await send({ ...which, change }, (done, all) => {
        told = true;
        working(done, all);
      });
      changed = Math.max(changed, outcome.changed);
      refusals = Math.max(refusals, outcome.refused_total);
      for (const { id, reason } of outcome.refused) refused.set(id, reason);
      along += outcome.along ?? 0;
      undo.unshift(...(outcome.undo ?? []));
      if (outcome.id && outcome.changed) undo.unshift({ entry: outcome.id, photos: outcome.changed });
      if (outcome.changed && leaves(change, list.question, target.above)) target.leave?.();
      for (const month of list.show(change, (id) => meant(id) && !refused.has(id), target.above)) months.add(month);
    }
  } catch (error) {
    // The changes before this one stay, so there has to be a way back from them.
    if (undo.length && !isHalf(error)) message.say(t.done.partly, ...back());
    else explain(error);
    // Some of the photos may have changed all the same.
    void refreshLists([...months, ...list.monthsWith(meant)]);
    if (moves) folders.changes++;
    return false;
  }
  void refreshLists([...months]);
  if (changed && moves) folders.changes++;

  const words: string[] = [];
  if (changed && said) words.push(said(t.photos.count(changed), along));
  if (refusals) words.push(refusalWords([...refused.values()], refusals));
  if (!changed && !refusals && said) words.push(t.done.nothing);
  if (words.length) message.say(words.join('. ').replace('..', '.'), ...(changed ? [...more, ...back()] : []));
  // Without words, nothing else would end what was said on the way.
  else if (told && message.share !== undefined) message.close();
  return changed > 0 || !refusals;
}

/** One thing that leads back. An entry of the log is undone as a whole. */
type Back = Step | { entry: string; photos: number };

/** Returns whether everything is as it was. */
async function goBack(steps: Back[], months: string[]): Promise<boolean> {
  // There can be a step for each photo, for example if all had other dates.
  const sizes = steps.map((step) => ('entry' in step ? step.photos : 'photos' in step ? step.photos.length : step.expected));
  const all = sizes.reduce((sum, size) => sum + size, 0);
  const started = Date.now();
  let before = 0;
  let complete = true;
  try {
    for (const [index, step] of steps.entries()) {
      const outcome = 'entry' in step ? await takeBack(step.entry) : await send(step, (done) => working(before + done, all));
      complete = !outcome.refused_total && complete;
      before += sizes[index];
      if (Date.now() - started > 700) working(before, all);
    }
  } catch {
    complete = false;
  }
  message.say(complete ? t.done.undone : t.done.undoProblem);
  folders.changes++;
  await refreshLists(months);
  return complete;
}

/** A download that fails must not take the place of the page. */
function fetchFile(address: string) {
  const link = document.createElement('a');
  link.href = address;
  link.download = '';
  link.click();
}

/** Lets the browser save the originals: one file as it is, several in a ZIP file. */
export async function download(target: Target) {
  const which = target.which();
  if (tooMany(which)) return;
  try {
    if ('photos' in which && which.photos.length === 1) {
      const [id] = which.photos;
      if (session.seesAllPlaces() || (await detailsOf(id)).may.download) fetchFile(originalOf(id));
      else message.say(t.photo.noDownload);
      return;
    }
    const { address, photos, unavailable = 0, place_withheld: withheld = 0 } = await archive(which);
    if (address) {
      fetchFile(address);
      const missing = [unavailable && t.done.incomplete(unavailable, photos), withheld && t.done.withoutPlaces(withheld, photos)].filter(Boolean);
      if (missing.length) message.say(missing.join(' '));
    } else if (photos) message.say(unavailable && withheld ? t.done.noneToDownload(unavailable, withheld) : unavailable ? t.done.outOfReach : t.done.allPlaces);
  } catch (error) {
    explain(error);
  }
}

export const originalOf = (id: string) => `/api/v1/gallery/assets/${id}/original`;
