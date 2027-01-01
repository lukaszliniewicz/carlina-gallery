import { goto } from '$app/navigation';
import { APIError } from '../auth';
import type { Folder } from './api';
import { takeBack } from '../photos/changes';
import { refreshLists } from '../photos/list.svelte';
import { refusalWords } from '../photos/refusals';
import { t } from '../text';
import { message } from '../ui/message.svelte';

/** Another number means that folders have changed, so a page with one asks for it again. */
class Folders {
  changes = $state(0);
  /** The one whose page is open. */
  here = $state.raw<Folder>();
}

export const folders = new Folders();

/** Brings the page up to date on which somebody is. */
async function refresh() {
  folders.changes++;
  await refreshLists();
}

/** Shows the page of a folder as it is now. */
async function show(id: string) {
  const page = `/folders/${id}`;
  if (location.pathname === page) return refresh();
  // The folder that one leaves may be in the trash by now, so its page does not ask for it again.
  await Promise.all([goto(page), refreshLists()]);
}

/** Why something about a folder did not work. */
export function folderProblem(error: unknown): string {
  if (!(error instanceof APIError)) return t.done.problem;
  return t.files.problems[error.code] ?? t.mayChange.problems[error.code] ?? (error.status === 400 ? t.files.badName : t.done.problem);
}

async function undo(change: string, before: string) {
  try {
    const { refused, refused_total } = await takeBack(change);
    message.say(refused_total ? refusalWords(refused.map(({ reason }) => reason), refused_total) : t.done.undone);
    await show(before);
  } catch (error) {
    // The folder from before may still be in the trash, so this page stays.
    message.say(folderProblem(error));
    await refresh();
  }
}

/**
 * For a dialog that changes a folder. The change goes on when somebody closes it. Then the end of the change neither closes
 * the next dialog nor leads to another page.
 */
export function changing(close: () => void) {
  let open = true;
  $effect(() => () => void (open = false));
  return {
    /** Shows the folder in which one is after the change, and says what has been done. The way back ends at the folder `before`. */
    async done(words: string, change: string, now: string, before: string) {
      const follow = open;
      if (follow) close();
      await (follow ? show(now) : refresh());
      message.say(words, { label: t.common.undo, run: () => void undo(change, before) });
    },
    /** What the dialog says about an error. */
    problem(error: unknown): string {
      const words = folderProblem(error);
      if (!open) message.say(words);
      return words;
    }
  };
}
