import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { config, library, session as signedIn, uuid } from '../../test/fixtures';
import { session } from '../session.svelte';
import AISettings from './AISettings.svelte';
import { change, check, connect, extraOf, testSpeed } from './api';

const path = '/api/v1/admin/settings/ai';
const local = {
  key: 'local', kind: 'openai_multimodal', name: 'Search service', endpoint: 'http://search.home:8096', has_credential: true, timeout_seconds: 60, can_describe: false,
  models: [{ space_id: uuid(1), name: 'SigLIP2', dimension: 768, state: 'ready', problem: '' }]
};
const google = {
  key: 'google', kind: 'vertex', name: 'Google Cloud', endpoint: '', has_credential: true, timeout_seconds: 60, can_describe: true,
  models: [{ space_id: uuid(2), name: 'Gemini Embedding 2', dimension: 768, state: 'ready', problem: '' }]
};
const cellar = {
  key: 'cellar', kind: 'openai_compatible', name: 'qwen', endpoint: 'http://ollama.home:11434/v1', has_credential: false, timeout_seconds: 600, can_describe: true,
  models: [], describes: { model: 'qwen', at_once: 1, answer_tokens: 8192, extra: { seed: 1 }, problem: '' }
};
const second = {
  key: 'second', kind: 'second_look', name: 'd1-2b', endpoint: 'http://192.168.1.20:8331/v1', has_credential: true, timeout_seconds: 60, can_describe: false,
  models: [], judges: { model: 'd1-2b', at_once: 2, problem: '' }, speed: { per_second: 3.44, loading_seconds: 4.2, measured_at: '2027-01-01T19:27:11Z' }
};
const siglip = {
  key: 'own-siglip2', kind: 'own', name: 'SigLIP 2', endpoint: '', has_credential: false, timeout_seconds: 60, can_describe: false,
  models: [{ space_id: uuid(1), name: 'SigLIP2 ViT-B/16', state: 'ready', problem: '' }]
};
const own = { state: 'absent', bytes: 384_116_210, fetched_bytes: 0, free_bytes: 8e11, problem: '', photos: 100_000, seconds: 25_000 };
const search = { space_id: uuid(1), next_space_id: '', ready: 0, waiting: 0, failed: 0, libraries_to_allow: 0 };

function show(providers: unknown[], routes: Record<string, unknown> = {}) {
  const server = fakeServer({ [`GET ${path}`]: { providers }, [`GET ${path}/search`]: search, [`GET ${path}/search/own`]: own, ...routes });
  render(AISettings);
  return { server, user: userEvent.setup() };
}

const field = (name: string | RegExp) => screen.getByRole<HTMLInputElement>('textbox', { name });

describe('AI providers', () => {
  beforeEach(() => {
    session.current = signedIn();
    session.config = config;
  });

  it('sets up the search on this computer with one button', async () => {
    const { server, user } = show([], { [`POST ${path}/search/own`]: { ...own, state: 'fetching' } });
    expect(await screen.findByText(/from GitHub once, 384 MB\..*100,000 photos takes about 7 hours/s)).toBeTruthy();
    // With one library there is nothing to choose, and nobody has to fill in a form first.
    expect([screen.queryByRole('checkbox'), screen.queryByRole('textbox')]).toEqual([null, null]);

    server.on(`GET ${path}`, { providers: [siglip] });
    server.on(`GET ${path}/search/own`, { ...own, state: 'fetching', fetched_bytes: 96e6 });
    await user.click(screen.getByRole('button', { name: 'Set up this search' }));
    expect(server.calls(`POST ${path}/search/own`)[0].body).toEqual({ library_ids: [library.library_id] });
    expect((await screen.findByRole('status')).textContent).toContain('You can close this page');
    // It has a card of its own, and does not appear among the providers as well.
    expect(await screen.findByRole('link', { name: 'Search settings of the libraries' })).toBeTruthy();
    expect(screen.queryByRole('heading', { name: 'SigLIP 2' })).toBeNull();
  });

  it('connects a model for a second look and says how fast it is', async () => {
    const { server, user } = show([], { [`POST ${path}/providers`]: second });
    await user.click(await screen.findByRole('button', { name: 'Connect a provider' }));
    await user.click(screen.getByRole('radio', { name: /^A model for a second look/ }));
    expect(screen.getByRole('link', { name: 'How to set one up' }).getAttribute('href')).toContain('docs/second-look.md');
    await user.type(field('Address'), 'http://192.168.1.20:8331/');
    await user.type(screen.getByLabelText('Name of the model'), 'd1-2b');
    await user.click(screen.getByRole('button', { name: 'Connect' }));
    expect(server.calls(`POST ${path}/providers`)[0].body).toEqual({ kind: 'second_look', endpoint: 'http://192.168.1.20:8331', model: { id: 'd1-2b' } });
    const card = await screen.findByRole('article', { name: 'd1-2b' });
    expect(card.textContent).toMatch(/It looks at 3\.4 photos a second\. That makes about 130 in 40 seconds\.\s+It needs about 4 seconds more/);

    server.on(`POST ${path}/providers/second/speed`, { ...second, speed: { ...second.speed, per_second: 30, loading_seconds: 0 } });
    await user.click(within(card).getByRole('button', { name: 'Test the speed' }));
    expect(await within(card).findByText('It looks at 30 photos a second. That makes about 1,200 in 40 seconds.')).toBeTruthy();

    server.on(`POST ${path}/providers/second/speed`, { ...second, speed: { ...second.speed, per_second: 0.26, loading_seconds: 0 } });
    await user.click(within(card).getByRole('button', { name: 'Test the speed' }));
    expect(await within(card).findByText('It looks at one photo in 3.8 seconds. That makes about 10 in 40 seconds.')).toBeTruthy();

    server.on(`POST ${path}/providers/second/speed`, { ...second, speed: undefined });
    await user.click(within(card).getByRole('button', { name: 'Test the speed' }));
    expect(await within(card).findByText(/^How fast it is could not be tested\./)).toBeTruthy();

    server.on(`PUT ${path}/providers/second`, { ...second, judges: { ...second.judges, at_once: 8 } });
    await user.click(within(card).getByRole('button', { name: 'Change' }));
    const atOnce = screen.getByRole('spinbutton', { name: 'Photos at once' });
    await user.clear(atOnce);
    await user.type(atOnce, '8');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(server.calls(`PUT ${path}/providers/second`)[0].body).toEqual({ name: 'd1-2b', endpoint: 'http://192.168.1.20:8331/v1', timeout_seconds: 60, at_once: 8 });
  });

  it('switches search on only where somebody wants it', async () => {
    session.current = signedIn({ memberships: [library, { ...library, library_id: uuid(101), library_name: 'Archive' }, { ...library, library_id: uuid(102), role: 'viewer' }] });
    const { server, user } = show([google], { [`GET ${path}/search`]: { ...search, space_id: uuid(2) }, [`POST ${path}/search/own`]: { ...own, problem: 'not_possible' } });
    expect(await screen.findByText(/Searches go on with Google Cloud until/)).toBeTruthy();
    expect(screen.getAllByRole('checkbox')).toHaveLength(2);
    await user.click(screen.getByRole('checkbox', { name: 'Archive' }));
    await user.click(screen.getByRole('button', { name: 'Set up this search' }));
    expect((await screen.findByRole('alert')).textContent).toContain('does not run on this computer');
    expect(server.calls(`POST ${path}/search/own`)[0].body).toEqual({ library_ids: [library.library_id] });
  });

  it('says why the model does not come, and goes on or gives up', async () => {
    const { server, user } = show([siglip], {
      [`GET ${path}/search/own`]: { ...own, state: 'fetching', fetched_bytes: 96e6, problem: 'no_room' },
      [`POST ${path}/search/own`]: { ...own, state: 'fetching', fetched_bytes: 96e6 },
      [`DELETE ${path}/search/own`]: own
    });
    expect(await screen.findByText(/not enough space/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText('The model is on its way: 96 of 384 MB are here.')).toBeTruthy();
    // Nobody is asked about the libraries here, so nothing changes for them.
    expect(server.calls(`POST ${path}/search/own`)[0].body).toEqual({ library_ids: [] });
    expect(screen.getByRole<HTMLProgressElement>('progressbar').position).toBeCloseTo(0.25, 1);

    server.on(`GET ${path}`, { providers: [] });
    server.on(`GET ${path}/search/own`, own);
    await user.click(screen.getByRole('button', { name: 'Stop' }));
    expect(await screen.findByRole('button', { name: 'Set up this search' })).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole('link', { name: 'Search settings of the libraries' })).toBeNull());
  });

  it('does not blame the computer when the files cannot be saved', async () => {
    show([siglip], { [`GET ${path}/search/own`]: { ...own, state: 'fetching', problem: 'not_possible' } });
    expect(await screen.findByText(/Its folder for models has to be writable/)).toBeTruthy();
    expect(screen.queryByText(/does not run on this computer/)).toBeNull();
  });

  it('asks before it removes the model of the gallery', async () => {
    const { server, user } = show([siglip], { [`GET ${path}/search/own`]: { ...own, state: 'ready' }, [`DELETE ${path}/search/own`]: own });
    await user.click(await screen.findByRole('button', { name: 'Remove' }));
    const question = within(screen.getByRole('group', { name: 'Remove SigLIP 2?' }));
    expect(question.getByText(/Nobody can search by meaning/)).toBeTruthy();
    server.on(`GET ${path}`, { providers: [] });
    await user.click(question.getByRole('button', { name: 'Remove' }));
    expect(await screen.findByRole('button', { name: 'Set up this search' })).toBeTruthy();
    expect(server.calls(`DELETE ${path}/search/own`)).toHaveLength(1);
  });

  it('connects a model that describes photos, and names the models that there are', async () => {
    const { server, user } = show([], {
      [`POST ${path}/providers`]: status(422, { error: { code: 'provider_model_not_found', message: 'no', models: ['qwen', 'gemma'] } })
    });
    await user.click(await screen.findByRole('button', { name: 'Connect a provider' }));
    await user.type(field('Address'), 'http://ollama.home:11434/v1/');
    await user.type(screen.getByRole('combobox', { name: 'Name of the model' }), 'quen');
    await user.click(screen.getByText('More settings'));
    await user.click(field(/Extra fields/));
    await user.paste('[1]');
    await user.click(screen.getByRole('button', { name: 'Connect' }));
    expect((await screen.findByRole('alert')).textContent).toContain('JSON object');
    expect(server.calls(`POST ${path}/providers`)).toHaveLength(0);

    await user.clear(field(/Extra fields/));
    await user.paste('{"seed": 1}');
    await user.click(screen.getByRole('button', { name: 'Connect' }));
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('The provider has no model with this name. It has qwen and gemma.'));

    server.on(`POST ${path}/providers`, cellar);
    const name = screen.getByRole<HTMLInputElement>('combobox', { name: 'Name of the model' });
    expect(name.value).toBe('quen');
    await user.clear(name);
    await user.type(name, 'qwen');
    await user.click(screen.getByRole('button', { name: 'Connect' }));
    expect(await screen.findByText('qwen, for descriptions')).toBeTruthy();
    expect(server.calls(`POST ${path}/providers`)[1].body).toEqual({
      kind: 'openai_compatible', endpoint: 'http://ollama.home:11434/v1', model: { id: 'qwen' }, at_once: 1, timeout_seconds: 600, answer_tokens: 8192, extra: { seed: 1 }
    });
    expect(screen.getByRole('link', { name: 'Have photos described' })).toBeTruthy();
  });

  it('says why a model could not be connected and keeps what was typed', async () => {
    const refused = status(422, { error: { code: 'provider_no_images', message: 'text only' } });
    const { user } = show([], { [`POST ${path}/providers`]: refused });
    await user.click(await screen.findByRole('button', { name: 'Connect a provider' }));
    await user.click(screen.getByRole('radio', { name: /Another model/ }));
    await user.type(field('Address'), 'https://models.example.com');
    await user.type(screen.getByRole('combobox', { name: 'Name of the model' }), 'text-only');
    await user.click(screen.getByRole('button', { name: 'Connect' }));

    expect((await screen.findByRole('alert')).textContent).toContain('cannot see pictures');
    expect(screen.getByRole<HTMLInputElement>('combobox', { name: 'Name of the model' }).value).toBe('text-only');
  });

  it('changes an address and sends the key only when it was entered again', async () => {
    const { server, user } = show([local], { [`PUT ${path}/providers/local`]: { ...local, endpoint: 'http://new.home:8096' } });
    await user.click(await screen.findByRole('button', { name: 'Change' }));
    await user.clear(field('Address'));
    await user.type(field('Address'), 'http://new.home:8096');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('http://new.home:8096')).toBeTruthy();
    expect(server.calls(`PUT ${path}/providers/local`)[0].body).toEqual({ name: 'Search service', endpoint: 'http://new.home:8096', timeout_seconds: 60 });
  });

  it('changes how a model that describes photos is asked', async () => {
    const { server, user } = show([cellar], { [`PUT ${path}/providers/cellar`]: { ...cellar, describes: { ...cellar.describes, at_once: 4, extra: undefined } } });
    await user.click(await screen.findByRole('button', { name: 'Change' }));
    await user.click(screen.getByText('More settings'));
    expect(field(/Extra fields/).value).toBe('{"seed":1}');
    await user.clear(field(/Extra fields/));
    const atOnce = screen.getByRole('spinbutton', { name: 'Photos at once' });
    await user.clear(atOnce);
    await user.type(atOnce, '4');
    const tokens = screen.getByRole('spinbutton', { name: 'Longest answer, in tokens' });
    await user.clear(tokens);
    await user.type(tokens, '20000');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(server.calls(`PUT ${path}/providers/cellar`)).toHaveLength(1));
    expect(server.calls(`PUT ${path}/providers/cellar`)[0].body).toEqual({
      name: 'qwen', endpoint: 'http://ollama.home:11434/v1', timeout_seconds: 600, at_once: 4, answer_tokens: 20000, extra: {}
    });
  });

  it('shows what a check has found', async () => {
    const { user } = show([cellar], {
      [`POST ${path}/providers/cellar/check`]: { ...cellar, describes: { ...cellar.describes, problem: 'provider_unusable_answers' } }
    });
    await user.click(await screen.findByRole('button', { name: 'Check again' }));
    expect(await screen.findByText(/not in a form that the gallery can use/)).toBeTruthy();
    expect(screen.getByText('Not available')).toBeTruthy();
    expect(screen.queryByText('qwen works.')).toBeNull();
  });

  it('asks before it removes a provider', async () => {
    const { server, user } = show([local], { [`DELETE ${path}/providers/local`]: status(204) });
    await user.click(await screen.findByRole('button', { name: 'Remove' }));
    const question = within(screen.getByRole('group', { name: 'Remove Search service?' }));
    expect(question.getByText(/Nobody can search by meaning/)).toBeTruthy();
    await user.click(question.getByRole('button', { name: 'Cancel' }));
    expect(server.calls(`DELETE ${path}/providers/local`)).toHaveLength(0);

    await user.click(screen.getByRole('button', { name: 'Remove' }));
    await user.click(within(screen.getByRole('group', { name: 'Remove Search service?' })).getByRole('button', { name: 'Remove' }));
    expect((await screen.findByRole('status')).textContent).toBe('Search service has been removed.');
    expect(screen.getByRole('button', { name: 'Connect a provider' })).toBeTruthy();
  });

  it('does not bring back a provider that somebody has removed meanwhile', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    onTestFinished(() => void vi.useRealTimers());
    const { server } = show([siglip, google], {
      [`GET ${path}/search/own`]: { ...own, state: 'fetching' }, [`DELETE ${path}/providers/google`]: status(204)
    });
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    await screen.findByRole('heading', { name: 'Google Cloud' });
    // The model is there now, so the page asks for the providers again. The answer is a slow one.
    const { promise, resolve } = Promise.withResolvers<void>();
    server.on(`GET ${path}`, async () => { await promise; return { providers: [siglip, google] }; });
    server.on(`GET ${path}/search/own`, { ...own, state: 'ready' });
    await vi.advanceTimersByTimeAsync(3_100);
    expect(server.calls(`GET ${path}`)).toHaveLength(2);
    server.on(`GET ${path}`, { providers: [siglip] });
    const card = within(screen.getByRole('heading', { name: 'Google Cloud' }).closest('article')!);
    await user.click(card.getByRole('button', { name: 'Remove' }));
    await user.click(within(card.getByRole('group', { name: 'Remove Google Cloud?' })).getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(screen.queryByRole('heading', { name: 'Google Cloud' })).toBeNull());
    resolve();
    await waitFor(() => expect(server.calls(`GET ${path}`)).toHaveLength(3));
    await vi.advanceTimersByTimeAsync(100);
    expect(screen.queryByRole('heading', { name: 'Google Cloud' })).toBeNull();
  });

  it('changes the model for search and shows how far it is', async () => {
    const changing = { ...search, next_space_id: uuid(2), ready: 1200, waiting: 300, libraries_to_allow: 1 };
    const { server, user } = show([local, google], { [`PUT ${path}/search`]: changing });
    const present = await screen.findByRole<HTMLInputElement>('radio', { name: /Search service.*in use now/ });
    const button = screen.getByRole<HTMLButtonElement>('button', { name: 'Change the model' });
    expect([present.checked, button.disabled]).toEqual([true, true]);

    server.on(`GET ${path}/search`, changing);
    await user.click(screen.getByRole('radio', { name: /Google Cloud/ }));
    await user.click(button);
    expect(await screen.findByText(/Google Cloud is looking at the photos: 1,200 done, 300 to go\./)).toBeTruthy();
    expect(screen.getByText(/One library has not allowed it/)).toBeTruthy();
    expect(server.calls(`PUT ${path}/search`)[0].body).toEqual({ space_id: uuid(2) });

    server.on(`PUT ${path}/search`, search);
    server.on(`GET ${path}/search`, search);
    await user.click(screen.getByRole('button', { name: 'Stay with Search service' }));
    await waitFor(() => expect(screen.queryByText(/is looking at the photos/)).toBeNull());
    expect(server.calls(`PUT ${path}/search`)[1].body).toEqual({ space_id: uuid(1) });
    expect(present.checked).toBe(true);
  });

  it('offers the only model that is left after the one for search was removed', async () => {
    const { server, user } = show([google], { [`PUT ${path}/search`]: { ...search, space_id: uuid(2) } });
    const only = await screen.findByRole<HTMLInputElement>('radio', { name: /Google Cloud/ });
    expect(only.checked).toBe(false);
    await user.click(only);
    await user.click(screen.getByRole('button', { name: 'Change the model' }));
    await waitFor(() => expect(screen.queryByRole('radio', { name: /Google Cloud/ })).toBeNull());
    expect(server.calls(`PUT ${path}/search`)[0].body).toEqual({ space_id: uuid(2) });
  });

  it('looks again if the model for search could not be loaded', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const { server } = show([local, google], { [`GET ${path}/search`]: status(503, { error: { code: 'unavailable', message: '' } }) });
      expect(await screen.findByRole('heading', { name: 'Google Cloud' })).toBeTruthy();
      expect(screen.queryByRole('radio')).toBeNull();
      server.on(`GET ${path}/search`, search);
      await vi.advanceTimersByTimeAsync(10_000);
      expect(await screen.findByRole('radio', { name: /Google Cloud/ })).toBeTruthy();
    } finally {
      vi.useRealTimers();
    }
  });

  it('offers no choice between one model', async () => {
    show([local]);
    expect(await screen.findByRole('heading', { name: 'Search service' })).toBeTruthy();
    expect(screen.queryByText('Which model should search use?')).toBeNull();
  });

  it('takes signs of life from every test of a provider, and an error after them', async () => {
    const lines = (...said: unknown[]) => () => new Response(said.map((line) => `${JSON.stringify(line)}\n`).join(''), { headers: { 'Content-Type': 'application/x-ndjson' } });
    const working = { done: 0, of: 0 };
    const one = `${path}/providers/second`;
    const routes = [`POST ${path}/providers`, `PUT ${one}`, `POST ${one}/check`, `POST ${one}/speed`];
    const server = fakeServer(Object.fromEntries(routes.map((route) => [route, lines(working, working, second)])));
    const ask = () => [connect({ kind: 'second_look' }), change('second', { name: 'd1-2b', endpoint: '', timeout_seconds: 60 }), check('second'), testSpeed('second')];
    expect(await Promise.all(ask())).toEqual([second, second, second, second]);
    // Without them, Firefox gives up a model that has to be loaded first.
    expect(routes.map((route) => server.calls(route)[0]?.headers.get('Accept'))).toEqual(routes.map(() => 'application/x-ndjson'));
    for (const route of routes) server.on(route, lines(working, { error: { code: 'model_not_found', message: 'No', models: ['d3-mini'] } }));
    for (const asked of ask()) await expect(asked).rejects.toMatchObject({ code: 'model_not_found', details: { models: ['d3-mini'] } });
  });

  it('takes only a JSON object as extra fields', () => {
    expect(['', ' {"a": 1} ', '[1]', '1', 'null', '{'].map(extraOf)).toEqual([{}, { a: 1 }, undefined, undefined, undefined, undefined]);
  });
});
