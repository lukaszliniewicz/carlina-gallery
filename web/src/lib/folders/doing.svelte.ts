import { goto } from '$app/navigation';
import { APIError } from '../auth';
import { takeBack } from '../photos/changes';
import { refreshLists } from '../photos/list.svelte';
import { refusalWords } from '../photos/refusals';
import { t } from '../text';
import { message } from '../ui/message.svelte';

/** Another number means that folders have changed, so a page with one asks for it again. */
class Folders {
  changes = $state(0);
}

export const folders = new Folders();

/** Shows the page of a folder as it is now. */
async function show(id: string) {
  const page = `/folders/${id}`;
  // The folder that one leaves may be in the trash by now, so its page does not ask for it again.
  const leaving = location.pathname !== page;
  if (!leaving) folders.changes++;
  await Promise.all([leaving && goto(page), refreshLists()]);
}

/** Why something about a folder did not work. */
export function folderProblem(error: unknown): string {
  if (!(error instanceof APIError)) return t.done.problem;
  return t.files.problems[error.code] ?? t.mayChange.problems[error.code] ?? (error.status === 400 ? t.files.badName : t.done.problem);
}

/** Shows the folder in which one is after a change, and says what has been done. The way back ends at the folder `before`. */
export async function done(words: string, change: string, now: string, before: string) {
  await show(now);
  message.say(words, {
    label: t.common.undo,
    run: () => void takeBack(change).then(
      ({ refused, refused_total }) => message.say(refused_total ? refusalWords(refused.map(({ reason }) => reason), refused_total) : t.done.undone),
      (error: unknown) => message.say(folderProblem(error))
    ).then(() => show(before))
  });
}
