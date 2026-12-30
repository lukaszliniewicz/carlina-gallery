import { APIError } from '../auth';
import { keepTrying } from '../keep-trying';
import { refreshLists } from '../photos/list.svelte';
import { t } from '../text';
import { message } from '../ui/message.svelte';
import { takeBack, type Done } from './api';

const pages = new Set<() => unknown>();

/** Calls `refresh` after each change of a person. The way back may be taken on another page than the change itself. */
export function whenPeopleChange(refresh: () => unknown): () => void {
  pages.add(refresh);
  return () => void pages.delete(refresh);
}

/** Like `keepTrying`, and loads again after each change of a person. */
export function keepUp<T>(...what: Parameters<typeof keepTrying<T>>): () => void {
  let stop = keepTrying(...what);
  const forget = whenPeopleChange(() => {
    stop();
    stop = keepTrying(...what);
  });
  return () => {
    forget();
    stop();
  };
}

/** Does something about a person and says what came of it, with the way back. */
export async function make(work: () => Promise<Done>, said: string): Promise<boolean> {
  const after = () => {
    for (const refresh of pages) refresh();
    return refreshLists();
  };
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
