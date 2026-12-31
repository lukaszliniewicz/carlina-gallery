import { roughly } from '../arrivals/duration';
import { listUsers } from '../auth';
import { fileSize } from '../photos/facts';
import { getMeanings, same, type Choice } from '../preview-choice/api';
import { ask } from '../request';
import { session } from '../session.svelte';
import { settingsRequest } from '../settings-api';
import { t } from '../text';

/** What makes a new gallery better, in the order in which it is offered. */
const steps = ['previews', 'search', 'faces', 'family'] as const;
export type Step = (typeof steps)[number];

const key = 'steps-behind';

/** Steps that are done, or that somebody does not want. They are not looked up again on this device. */
function behind(): string[] {
  try {
    return [...(localStorage.getItem(key) ?? '').split(' '), ...untilNextTime];
  } catch {
    return untilNextTime;
  }
}

/** What the browser does not store is offered again when the gallery is opened anew. */
let untilNextTime: Step[] = [];

export function leaveBehind(...done: Step[]) {
  try {
    const before = behind();
    localStorage.setItem(key, [...before, ...done.filter((step) => !before.includes(step))].filter(Boolean).join(' '));
  } catch {
    untilNextTime = [...untilNextTime, ...done];
  }
}

/** Offers one step at a time to the person who runs the gallery. */
export class NextStep {
  step = $state<Step>();
  /** Where it is done, and why it is worth it. */
  to = $state('');
  help = $state('');
  /** How often somebody has looked for a step. Only the latest answer counts. */
  #asked = 0;

  async find() {
    const turn = ++this.#asked;
    const person = session.current;
    const library = person?.memberships.find(({ role }) => role === 'owner' || role === 'manager');
    if (person?.user.system_role !== 'admin' || !library) return;
    /** Where a step is done, or nothing if it has been done. */
    const open: Record<Step, () => Promise<{ to: string; help: string } | undefined>> = {
      // This is worth a question only while most previews are still to be made, and as long as there are many.
      previews: async () => {
        const meanings = await getMeanings();
        if (meanings.ready > meanings.photos / 2 && meanings.ready > 1000) return undefined;
        if (meanings.photos < 2000) throw new Error('more photos may still be found');
        const now = await settingsRequest<Choice>('previews');
        const meaning = meanings.choices.find((one) => same(one, now));
        if (!meaning) return undefined;
        return { to: '/settings/previews', help: t.steps.previews.help(fileSize(Number(meaning.bytes.toPrecision(2))), roughly(meaning.seconds / 60)) };
      },
      search: async () => {
        const { enabled, models } = await ask<{ enabled: boolean; models: unknown[] }>(`/api/v1/libraries/${library.library_id}/search`);
        return enabled ? undefined : { to: models.length ? '/settings/library' : '/settings/ai', help: t.steps.search.help };
      },
      faces: async () => {
        const { enabled } = await ask<{ enabled: boolean }>('/api/v1/admin/settings/faces');
        return enabled ? undefined : { to: '/settings/faces', help: t.steps.faces.help };
      },
      family: async () => ((await listUsers()).users.length > 1 ? undefined : { to: '/settings/accounts', help: t.steps.family.help })
    };
    const known = behind();
    for (const step of steps.filter((name) => !known.includes(name))) {
      let found;
      try {
        found = await open[step]();
      } catch {
        continue; // It cannot be told now, so the next one has its turn.
      }
      if (turn !== this.#asked) return;
      if (found) {
        ({ to: this.to, help: this.help } = found);
        this.step = step;
        return;
      }
      leaveBehind(step);
    }
    if (turn === this.#asked) this.step = undefined;
  }

  async notNow() {
    if (this.step) leaveBehind(this.step);
    await this.find();
  }
}
