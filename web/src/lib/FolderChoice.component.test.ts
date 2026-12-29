import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import FolderChoice from './FolderChoice.svelte';
import type { SourceBinding, SourceSelectionRule } from './sources';
import { fakeServer, status, type RecordedRequest } from '../test/fake-server';
import { library, uuid } from '../test/fixtures';

const source = {
  id: uuid(400), kind: 'nextcloud_dav', library_id: library.library_id, connector_account_id: uuid(300), state: 'active',
  status: { photos: 10, waiting: 0, failed: 0 }, yours: true, root_path: '/Photos', root_reference: '/Photos'
} as unknown as SourceBinding;
const base = `/api/v1/sources/${source.id}`;
const rule = (action: 'include' | 'exclude', pattern: string, matcher = 'prefix') => ({ action, matcher, pattern }) as SourceSelectionRule;
const policy = (default_action: 'include' | 'exclude', ...rules: SourceSelectionRule[]) => ({ id: uuid(500), version: 1, name: 'x', default_action, case_mode: 'sensitive', rules });
const present = (active_policy: unknown, more = {}) => ({ source_binding_id: source.id, state: 'active', selection_generation: 7, active_policy, policies: [], ...more });

const tree: Record<string, string[]> = { '/Photos': ['2024', 'Work'], '/Photos/2024': ['Hel'], '/Photos/Work': ['Party'], '/Photos/2024/Hel': [] };
const folders = ({ body }: RecordedRequest) => {
  const { path } = body as { path: string };
  return tree[path] ? { path, directories: tree[path].map((name) => ({ name, path: `${path}/${name}` })) } : status(404);
};

const onchanged = vi.fn();
const serve = (routes: Record<string, unknown>) => fakeServer({ [`POST /api/v1/connectors/nextcloud/${uuid(300)}/directories`]: folders, ...routes });
const show = () => render(FolderChoice, { source, name: 'Photos', csrfToken: 'csrf', onchanged });
const box = (name: string) => screen.findByRole<HTMLInputElement>('checkbox', { name });

beforeEach(() => void onchanged.mockReset());

describe('choosing folders', () => {
  it('asks before photos leave the gallery, and saves the folders', async () => {
    const after = policy('include', rule('exclude', '/Work'));
    const server = serve({
      [`GET ${base}/selection`]: present(policy('include')),
      [`POST ${base}/selection/preview`]: { evaluation: { hidden: 812, truncated: false } },
      [`POST ${base}/selection`]: { policy: after, created: true },
      [`POST ${base}/selection/${uuid(500)}/activate`]: { state: present(after), activated: true }
    });
    const person = userEvent.setup();
    show();
    expect((await box('Work')).checked).toBe(true);
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true);
    await person.click(await box('Work'));
    expect((await box('Photos')).indeterminate).toBe(true);
    await person.click(screen.getByRole('button', { name: 'Save' }));

    const question = within(await screen.findByRole('dialog', { name: 'Take photos out of the gallery?' }));
    expect(question.getByText(/^812 photos will leave the gallery, for everybody\./)).toBeTruthy();
    expect(server.calls(`POST ${base}/selection`)).toHaveLength(0);
    await person.click(question.getByRole('button', { name: 'Take them out' }));

    await screen.findByText('The folders are saved.');
    expect(server.calls(`POST ${base}/selection`)[0].body).toEqual({
      definition: { name: 'Folders', default_action: 'include', case_mode: 'sensitive', rules: [rule('exclude', '/Work')] }
    });
    expect(onchanged).toHaveBeenCalledOnce();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect((await box('Work')).checked).toBe(false);
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true);
  });

  it('opens folders one by one, and lets one in below another that stays out', async () => {
    const server = serve({
      [`GET ${base}/selection`]: present(policy('include', rule('exclude', '/Work'))),
      [`POST ${base}/selection`]: { policy: policy('include'), created: true },
      [`POST ${base}/selection/${uuid(500)}/activate`]: { state: present(policy('include')), activated: true }
    });
    const person = userEvent.setup();
    show();
    await person.click(await screen.findByRole('button', { name: 'Folders in Work' }));
    expect((await box('Party')).checked).toBe(false);
    await person.click(await box('Party'));
    expect((await box('Work')).indeterminate).toBe(true);
    await person.click(await screen.findByRole('button', { name: 'Folders in 2024' }));
    await person.click(await screen.findByRole('button', { name: 'Folders in Hel' }));
    expect(await screen.findByText('There are no folders in it.')).toBeTruthy();

    // Nothing leaves, so there is no question.
    await person.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('The folders are saved.');
    expect(server.calls(`POST ${base}/selection`)[0].body).toMatchObject({ definition: { rules: [rule('exclude', '/Work'), rule('include', '/Work/Party')] } });
  });

  it('leaves finer rules alone until somebody chooses folders', async () => {
    serve({ [`GET ${base}/selection`]: present(policy('include', rule('exclude', '**/*.tmp', 'glob'))) });
    const person = userEvent.setup();
    show();
    expect(await screen.findByText(/^A program has set finer rules here/)).toBeTruthy();
    expect(screen.queryByRole('checkbox')).toBeNull();
    await person.click(screen.getByRole('button', { name: 'Choose folders instead' }));
    expect((await box('Photos')).checked).toBe(true);
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(false);
  });

  it('chooses fewer folders for AI, of those that are in the gallery', async () => {
    const ai = `${base}/processing/visual_analysis/selection`;
    const chosen = policy('exclude', rule('include', '/2024'));
    const server = serve({
      [`GET ${base}/selection`]: present(policy('include', rule('exclude', '/Work'))),
      [`GET ${ai}`]: present(null, { selection_generation: 3 }),
      [`POST ${ai}`]: { policy: chosen, created: true },
      [`POST ${ai}/activate`]: ({ body }: RecordedRequest) => ({ state: present((body as { follow_general?: boolean }).follow_general ? null : chosen, { selection_generation: 4 }), activated: true })
    });
    const person = userEvent.setup();
    show();
    await person.click(await screen.findByRole('button', { name: 'AI descriptions' }));
    const follow = await box('All folders that are in the gallery');
    expect(follow.checked).toBe(true);
    await person.click(follow);
    expect((await box('Work')).disabled).toBe(true);
    await person.click(await box('Photos'));
    await person.click(await box('Photos'));
    await person.click(await box('Photos'));
    await person.click(await box('2024'));
    await person.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('The folders are saved.');
    expect(server.calls(`POST ${ai}`)[0].body).toMatchObject({ definition: { default_action: 'exclude', rules: [rule('include', '/2024')] } });
    expect(server.calls(`POST ${ai}/activate`)[0].body).toEqual({ policy_id: uuid(500), expected_generation: 3 });

    await person.click(await box('All folders that are in the gallery'));
    await person.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(server.calls(`POST ${ai}/activate`)[1]?.body).toEqual({ follow_general: true, expected_generation: 4 }));
    expect(server.calls(`POST ${base}/selection/preview`)).toHaveLength(0);
  });

  it('waits while many photos are gone through, and can stop', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const running = { id: uuid(600), policy_id: uuid(500), state: 'running' };
    const server = serve({
      [`GET ${base}/selection`]: present(policy('exclude')),
      [`POST ${base}/selection`]: { policy: policy('include'), created: true },
      [`POST ${base}/selection/${uuid(500)}/activate`]: () => status(202, { state: present(policy('exclude')), activated: false, activation: running }),
      [`POST ${base}/selection/activations/${uuid(600)}/cancel`]: present(policy('exclude'), { activation: { ...running, state: 'cancelled' } })
    });
    const person = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    show();
    await person.click(await box('Photos'));
    await person.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText(/^The gallery is going through the photos/)).toBeTruthy();
    await person.click(screen.getByRole('button', { name: 'Stop' }));
    await screen.findByText('Nothing was changed.');
    expect((await box('Photos')).checked).toBe(false);

    await person.click(await box('Photos'));
    await person.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText(/^The gallery is going through the photos/)).toBeTruthy();
    server.on(`GET ${base}/selection`, present(policy('include'), { activation: { ...running, state: 'completed' } }));
    await vi.advanceTimersByTimeAsync(3_000);
    await screen.findByText('The folders are saved.');
    expect(onchanged).toHaveBeenCalledOnce();
    expect((await box('Photos')).checked).toBe(true);
    vi.useRealTimers();
  });

  it('shows what somebody else has saved in the meantime', async () => {
    const server = serve({
      [`GET ${base}/selection`]: present(policy('exclude')),
      [`POST ${base}/selection`]: () => {
        server.on(`GET ${base}/selection`, present(policy('exclude', rule('include', '/2024'))));
        return status(409, { error: { code: 'source_conflict', message: 'x' } });
      }
    });
    const person = userEvent.setup();
    show();
    await person.click(await box('Work'));
    await person.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Somebody else has just changed the folders.');
    expect((await box('2024')).checked).toBe(true);
    expect((await box('Work')).checked).toBe(false);
  });
});
