import { listUsers } from '../auth';
import { ask } from '../request';
import { session } from '../session.svelte';

/** What makes a new gallery better, in the order in which it is offered. */
const steps = ['search', 'faces', 'family'] as const;
export type Step = (typeof steps)[number];

const key = 'steps-behind';

/** Steps that are done, or that somebody does not want. They are not looked up again on this device. */
function behind(): string[] {
  try {
    return (localStorage.getItem(key) ?? '').split(' ');
  } catch {
    return [];
  }
}

function leaveBehind(step: Step) {
  try {
    localStorage.setItem(key, [...new Set([...behind(), step])].filter(Boolean).join(' '));
  } catch {
    // Without storage it is offered again next time.
  }
}

/** Offers one step at a time to the person who runs the gallery. */
export class NextStep {
  step = $state<Step>();
  /** Where it is done. */
  to = $state('');

  async find() {
    const person = session.current;
    const library = person?.memberships.find(({ role }) => role === 'owner' || role === 'manager');
    if (person?.user.system_role !== 'admin' || !library) return;
    /** Where a step is done, or nothing if it has been done. */
    const open: Record<Step, () => Promise<string | undefined>> = {
      search: async () => {
        const { enabled, models } = await ask<{ enabled: boolean; models: unknown[] }>(`/api/v1/libraries/${library.library_id}/search`);
        return enabled ? undefined : models.length ? '/settings/library' : '/settings/ai';
      },
      faces: async () => {
        const { enabled } = await ask<{ enabled: boolean }>('/api/v1/admin/settings/faces');
        return enabled ? undefined : '/settings/faces';
      },
      family: async () => ((await listUsers()).users.length > 1 ? undefined : '/settings/accounts')
    };
    const known = behind();
    for (const step of steps.filter((name) => !known.includes(name))) {
      try {
        const to = await open[step]();
        if (to) {
          this.to = to;
          this.step = step;
          return;
        }
        leaveBehind(step);
      } catch {
        // It cannot be told now, so the next one has its turn.
      }
    }
    this.step = undefined;
  }

  async notNow() {
    if (this.step) leaveBehind(this.step);
    await this.find();
  }
}
