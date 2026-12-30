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
      [`POST ${base}/selection/preview`]: { evaluation: { hidden: 812 }, leaving: [{ path: '/Work/plan.jpg' }, { path: '/Work/Party/cake.jpg' }], coming: [] },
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
    expect(within(question.getByRole('list', { name: 'Some of these photos' })).getAllByRole('listitem').map((item) => item.textContent)).toEqual(['Work/plan.jpg', 'Work/Party/cake.jpg']);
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

  it('leaves out by name', async () => {
    const camera = rule('exclude', '(?i).*/Camera(/.*)?', 'regex');
    const server = serve({
      [`GET ${base}/selection`]: present(policy('include', rule('exclude', '/Work'))),
      [`POST ${base}/selection/preview`]: { evaluation: { hidden: 0 }, leaving: [], coming: [] },
      [`POST ${base}/selection`]: { policy: policy('include', rule('exclude', '/Work'), camera), created: true },
      [`POST ${base}/selection/${uuid(500)}/activate`]: { state: present(policy('include', rule('exclude', '/Work'), camera)), activated: true }
    });
    const person = userEvent.setup();
    show();
    const field = await screen.findByRole<HTMLInputElement>('textbox', { name: 'Leave out by name' });
    await person.type(field, 'Work/Party');
    await person.click(screen.getByRole('button', { name: 'Leave out' }));
    expect(field.validationMessage).toBe('Type only a name, without a slash.');
    await person.clear(field);
    await person.type(field, 'hel{Enter}');
    await person.type(field, 'Camera{Enter}');
    expect(field.value).toBe('');
    await person.click(await screen.findByRole('button', { name: 'Folders in 2024' }));
    expect((await box('Hel')).disabled).toBe(true);
    expect((await box('Hel')).checked).toBe(false);
    await person.click(screen.getByRole('button', { name: 'Let hel in again' }));
    expect((await box('Hel')).checked).toBe(true);
    await person.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('The folders are saved.');
    expect(server.calls(`POST ${base}/selection`)[0].body).toMatchObject({ definition: { rules: [rule('exclude', '/Work'), camera] } });
  });

  it('writes, sorts and tries rules under “Advanced”', async () => {
    const pictures = rule('exclude', '/**/*.png', 'glob');
    const server = serve({
      [`GET ${base}/selection`]: present(policy('include', rule('include', '/2024'))),
      [`POST ${base}/selection/preview`]: { evaluation: { hidden: 0 }, leaving: [], coming: [], caller_decisions: [{ path: '/2024/a.png', action: 'include', included: true, winning_rule: { ...rule('include', '/2024'), ordinal: 1 } }] },
      [`POST ${base}/selection`]: () => status(400, { error: { code: 'invalid_source_input', message: 'source input is invalid: rule 1: selection glob is invalid' } })
    });
    const person = userEvent.setup();
    show();
    await person.click(await screen.findByText('Advanced'));
    expect(within(screen.getByRole('list', { name: 'Rules' })).getAllByRole('listitem')).toHaveLength(1);
    await person.click(await box('Work'));
    await person.type(screen.getByRole('textbox', { name: 'Pattern' }), '*.png{Enter}');
    // Ticks cannot show a pattern.
    expect(screen.queryByRole('checkbox')).toBeNull();
    expect(screen.getByText('The rules under “Advanced” say more than ticks can show.')).toBeTruthy();
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Move rule 2 down' }).disabled).toBe(true);
    await person.click(screen.getByRole('button', { name: 'Move rule 2 up' }));
    const listed = within(screen.getByRole('list', { name: 'Rules' })).getAllByRole('listitem').map((item) => item.textContent!.trim());
    expect(listed).toEqual(['Stay out Pattern /**/*.png', 'Stay out Folder /Work']);

    await person.type(screen.getByRole('textbox', { name: 'Try a path' }), '2024/a.png');
    await person.click(screen.getByRole('button', { name: 'Try' }));
    expect(await screen.findByText('This file comes in, because of rule 2.')).toBeTruthy();
    expect(server.calls(`POST ${base}/selection/preview`)[0].body).toMatchObject({ definition: { rules: [pictures, rule('exclude', '/Work')] }, samples: ['/2024/a.png'] });

    await person.click(screen.getByRole('button', { name: 'Remove rule 2' }));
    await person.selectOptions(screen.getByRole('combobox', { name: 'Files that no rule fits' }), 'exclude');
    await person.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toContain('The gallery does not understand one of the rules: rule 1: selection glob is invalid');
    expect(server.calls(`POST ${base}/selection`)[0].body).toMatchObject({ definition: { default_action: 'exclude', rules: [pictures] } });
  });

  it('says only what is true of the path and the rules that one sees', async () => {
    const decision = (path: string, included: boolean) => ({ evaluation: {}, leaving: [], coming: [], caller_decisions: [{ path, action: 'include', included }] });
    const answers: Record<string, (answer: object) => void> = {};
    serve({
      [`GET ${base}/selection`]: present(policy('include', rule('exclude', '/Work', 'exact'))),
      [`POST ${base}/selection/preview`]: ({ body }: RecordedRequest) => new Promise((resolve) => { answers[(body as { samples: string[] }).samples[0]] = resolve; })
    });
    const person = userEvent.setup();
    show();
    await person.click(await screen.findByText('Advanced'));
    const field = screen.getByRole('textbox', { name: 'Try a path' });
    const ask = async (path: string) => {
      await person.clear(field);
      await person.type(field, `${path}{Enter}`);
      await vi.waitFor(() => expect(answers[path]).toBeTruthy());
    };
    await ask('/a.jpg');
    await ask('/b.jpg');
    answers['/b.jpg'](decision('/b.jpg', false));
    expect(await screen.findByText('This file stays out. No rule fits it.')).toBeTruthy();
    answers['/a.jpg'](decision('/a.jpg', true));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.getByText('This file stays out. No rule fits it.')).toBeTruthy();

    await ask('/c.jpg');
    expect(screen.queryByText(/^This file/)).toBeNull();
    await person.click(screen.getByRole('button', { name: 'Remove rule 1' }));
    answers['/c.jpg'](decision('/c.jpg', true));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByText(/^This file/)).toBeNull();
  });

  it('leaves finer rules alone until somebody starts again with ticks', async () => {
    serve({ [`GET ${base}/selection`]: present(policy('include', rule('exclude', '**/*.tmp', 'glob'))) });
    const person = userEvent.setup();
    show();
    expect(await screen.findByText(/^The rules under “Advanced” say more/)).toBeTruthy();
    expect(screen.queryByRole('checkbox')).toBeNull();
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true);
    await person.click(screen.getByRole('button', { name: 'Start again with ticks' }));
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
      [`POST ${ai}/preview`]: { evaluation: {}, leaving: [], coming: [], caller_decisions: [{ path: '/Work/a.jpg', action: 'include', included: false, general_included: false, purpose_included: true, winning_rule: { ...rule('include', '/Work'), ordinal: 0 } }] },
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
    await person.click(screen.getByText('Advanced'));
    await person.type(screen.getByRole('textbox', { name: 'Try a path' }), '/Work/a.jpg{Enter}');
    expect(await screen.findByText('This file stays out, because it is left out of the whole gallery.')).toBeTruthy();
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

  it('knows that it was too late to stop, and does not say that this was somebody else', async () => {
    const activation = { id: uuid(600), policy_id: uuid(500), state: 'running' };
    const after = present(policy('include'), { activation: { ...activation, state: 'completed' } });
    let next: unknown = after;
    const server = serve({ [`POST ${base}/selection/activations/${uuid(600)}/cancel`]: () => {
      server.on(`GET ${base}/selection`, next);
      return status(409, { error: { code: 'source_conflict', message: 'x' } });
    } });
    const person = userEvent.setup();
    for (next of [after, status(503)]) {
      server.on(`GET ${base}/selection`, present(policy('exclude'), { activation }));
      const { unmount } = show();
      await person.click(await screen.findByRole('button', { name: 'Stop' }));
      if (next === after) {
        await screen.findByText('The folders are saved.');
        expect((await box('Photos')).checked).toBe(true);
        expect(onchanged).toHaveBeenCalledOnce();
        expect(screen.queryByRole('alert')).toBeNull();
      } else expect((await screen.findByRole('alert')).textContent).toBe('This could not be loaded. Try again');
      unmount();
    }
  });

  it('asks how far it is only once at a time, so that no late answer undoes a new choice', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const activation = { id: uuid(600), policy_id: uuid(500), state: 'running' };
    const server = serve({ [`GET ${base}/selection`]: present(policy('exclude'), { activation }) });
    const person = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    show();
    expect(await screen.findByText(/^The gallery is going through the photos/)).toBeTruthy();
    const answers: ((state: object) => void)[] = [];
    server.on(`GET ${base}/selection`, () => new Promise((resolve) => answers.push(resolve)));
    await vi.advanceTimersByTimeAsync(8_000);
    expect(answers).toHaveLength(1);
    answers[0](present(policy('include'), { activation: { ...activation, state: 'completed' } }));
    await person.click(await box('Photos'));
    await vi.advanceTimersByTimeAsync(5_000);
    expect((await box('Photos')).checked).toBe(false);
    vi.useRealTimers();
  });

  it('leaves a folder closed that somebody has closed before its folders came', async () => {
    let answer = (_: object) => {};
    const server = serve({ [`GET ${base}/selection`]: present(policy('include')) });
    const person = userEvent.setup();
    show();
    const work = await screen.findByRole('button', { name: 'Folders in Work' });
    server.on(`POST /api/v1/connectors/nextcloud/${uuid(300)}/directories`, () => new Promise((resolve) => (answer = resolve)));
    await person.click(work);
    await person.click(work);
    answer({ path: '/Photos/Work', directories: [{ name: 'Party', path: '/Photos/Work/Party' }] });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(work.getAttribute('aria-expanded')).toBe('false');
    expect(screen.queryByRole('checkbox', { name: 'Party' })).toBeNull();
  });

  it('tells the server which rules somebody has seen', async () => {
    const server = serve({
      [`GET ${base}/selection`]: present(policy('exclude')),
      [`POST ${base}/selection`]: { policy: policy('exclude', rule('include', '/Work')), created: true },
      [`POST ${base}/selection/${uuid(500)}/activate`]: () => status(409, { error: { code: 'source_conflict', message: 'x' } })
    });
    const person = userEvent.setup();
    show();
    await person.click(await box('Work'));
    await person.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Somebody else has just changed the folders.');
    expect(server.calls(`POST ${base}/selection/${uuid(500)}/activate`)[0].body).toEqual({ expected_generation: 7 });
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

  it('does not call an old choice the present one', async () => {
    const server = serve({
      [`GET ${base}/selection`]: present(policy('exclude')),
      [`POST ${base}/selection`]: () => {
        server.on(`GET ${base}/selection`, status(503));
        return status(409, { error: { code: 'source_conflict', message: 'x' } });
      }
    });
    const person = userEvent.setup();
    show();
    await person.click(await box('Work'));
    await person.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toBe('Somebody else has just changed the folders. How they are now could not be loaded. Try again');
    server.on(`GET ${base}/selection`, present(policy('exclude', rule('include', '/2024'))));
    await person.click(screen.getByRole('button', { name: 'Try again' }));
    expect((await box('2024')).checked).toBe(true);
    expect(screen.getByRole('alert').textContent!.trim()).toBe('Somebody else has just changed the folders. This is how they are now.');
  });
});
