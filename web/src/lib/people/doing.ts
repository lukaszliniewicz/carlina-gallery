import { APIError } from '../auth';
import { refreshLists } from '../photos/list.svelte';
import { t } from '../text';
import { message } from '../ui/message.svelte';
import { takeBack, type Done } from './api';

/** Does something about a person and says what came of it, with the way back. `then` brings the page up to date. */
export async function make(work: () => Promise<Done>, said: string, then: () => unknown = () => {}): Promise<boolean> {
  const after = () => Promise.all([then(), refreshLists()]);
  try {
    const { undo } = await work();
    message.say(said, {
      label: t.common.undo,
      run: () => void takeBack(undo)
        .then(() => message.say(t.done.undone), (error: unknown) =>
          message.say(error instanceof APIError && error.code === 'changed_since' ? t.people.changedSince : t.done.problem))
        .then(after)
    });
  } catch (error) {
    message.say(error instanceof APIError && error.code === 'somebody_there' ? t.people.somebodyThere : t.done.problem);
    return false;
  }
  void after();
  return true;
}

export const alike = (one: string, other: string) => one.localeCompare(other, undefined, { sensitivity: 'accent' }) === 0;
